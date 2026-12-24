package main

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"os/signal"
	"server/internal/activity"
	"server/internal/akismet"
	"server/internal/auth"
	"server/internal/cdnpurge"
	"server/internal/database"
	"server/internal/embeddings"
	"server/internal/handlers"
	"server/internal/imaging"
	"server/internal/mailer"
	"server/internal/middleware"
	"server/internal/newsletter"
	"server/internal/routes"
	"server/internal/scraper"
	"server/internal/slack"
	"server/internal/telemetry"

	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/joho/godotenv"

	_ "server/docs"
)

const (
	certFilePath           = "./certs/localhost.crt"
	keyFilePath            = "./certs/localhost.key"
	certFileEnv            = "TLS_CERT_FILE"
	keyFileEnv             = "TLS_KEY_FILE"
	serverModeEnv          = "CMS_SERVER_MODE"
	serverModeHTTPS        = "https"
	serverModeInternalHTTP = "internal-http"
	akismetAPIKeyEnv       = "AKISMET_API_KEY"
	akismetBlogURLEnv      = "AKISMET_BLOG_URL"
	slackWebhookURLEnv     = "SLACK_WEBHOOK_URL"
	slackSigningSecretEnv  = "SLACK_SIGNING_SECRET"
	slackQueueURLEnv       = "SLACK_CLASSIFIEDS_QUEUE_URL"
	newsletterSMTPAddrEnv  = "NEWSLETTER_SMTP_ADDR"
	newsletterGmailIDEnv   = "NEWSLETTER_GMAIL_CLIENT_ID"
	newsletterGmailKeyEnv  = "NEWSLETTER_GMAIL_CLIENT_SECRET"
	newsletterGmailTokEnv  = "NEWSLETTER_GMAIL_REFRESH_TOKEN"
	newsletterFromEnv      = "NEWSLETTER_FROM"
	newsletterReplyToEnv   = "NEWSLETTER_REPLY_TO"
	newsletterPublicURLEnv = "NEWSLETTER_PUBLIC_URL"
	newsletterLinkURLEnv   = "NEWSLETTER_LINK_URL"
	newsletterSiteURLEnv   = "NEWSLETTER_SITE_URL"
	newsletterSendRateEnv  = "NEWSLETTER_SEND_RATE"
	newsletterDailyCapEnv  = "NEWSLETTER_DAILY_CAP"
	// Cloudflare cache purge; see cdnPurgerFromEnv.
	cloudflareZoneIDEnv     = "CLOUDFLARE_ZONE_ID"
	cloudflarePurgeTokenEnv = "CLOUDFLARE_PURGE_TOKEN"
	cdnPurgeSiteURLEnv      = "CDN_PURGE_SITE_URL"
	// The backend's own slot, and the deploy scripts' marker naming the live
	// one. Only the live slot sends newsletters; see newsletter.SlotGate.
	cmsSlotEnv            = "CMS_SLOT"
	cmsActiveSlotFileEnv  = "CMS_ACTIVE_SLOT_FILE"
	defaultNewsletterFrom = "The Triangle <notify@thetriangle.org>"
	// Where WordPress's issues sent replies to the question of the day.
	defaultNewsletterReply = "newsletter@thetriangle.org"
	defaultShutdownTimeout = 10 * time.Second
)

type httpsServer interface {
	ListenAndServe() error
	ListenAndServeTLS(certFile, keyFile string) error
	Shutdown(ctx context.Context) error
	Close() error
}

type stdHTTPServer struct {
	*http.Server
}

type runDeps struct {
	loadX509KeyPair func(certFile, keyFile string) (tls.Certificate, error)
	newServer       func(cert *tls.Certificate, mux *http.ServeMux, logger *slog.Logger) httpsServer
	signalCh        <-chan os.Signal
	signalNotify    func(c chan<- os.Signal, sig ...os.Signal)
	signalStop      func(c chan<- os.Signal)
	shutdownTimeout time.Duration
	oidcVerifier    *oidc.IDTokenVerifier
	oidcCfg         auth.OIDCConfig
	spamChecker     akismet.Checker
	slackNotifier   slack.Notifier
	newsletterMail  *handlers.NewsletterMail
}

// @title Triangle CMS API
// @version 1.0
// @description REST API for The Triangle newspaper CMS
// @host localhost:8080
// @BasePath /
// @schemes https
// @tag.name homepage
// @tag.name health
// @tag.name authors
// @tag.name articles
// @tag.name activity
// @securityDefinitions.apikey BearerAuth
// @in header
// @name Authorization
// @description Enter: Bearer <your-token>

func main() {
	godotenv.Load(".env")

	// Opt-in tracing, set up before anything opens the database or builds an
	// HTTP client so those pick it up. Without OTEL_EXPORTER_OTLP_ENDPOINT this
	// installs nothing. A bad tracing config is logged, never fatal.
	shutdownTelemetry, err := telemetry.Init(context.Background())
	if err != nil {
		slog.Error("tracing disabled: invalid OpenTelemetry configuration", "error", err)
	} else if telemetry.Enabled() {
		slog.Info("cms startup", "event", "startup", "stage", "tracing", "enabled", true)
	}

	dbName, user, password, host, port, err := dbConfigFromEnv()
	if err != nil {
		slog.Error("invalid database configuration", "error", err)
		os.Exit(1)
	}

	db, err := database.InitializeConnection(context.Background(), dbName, user, password, host, port)
	if err != nil {
		slog.Error("database initialization failed", "error", err, "host", host, "port", port, "db_name", dbName)
		os.Exit(1)
	}

	// Activity/audit log is stored in the shared MariaDB database (not an embedded
	// on-disk store), so multiple CMS instances can record and read the same
	// history without holding an exclusive directory lock.
	activityStore, err := activity.NewSQLStore(context.Background(), db)
	if err != nil {
		slog.Error("failed to initialize activity store", "error", err)
		os.Exit(1)
	}
	defer activityStore.Close()
	activity.SetDefaultStore(activityStore)

	slog.SetDefault(newRootLogger(os.Stdout, activity.NewStoreHandler(activityStore, nil)))

	if err := database.EnsureArticlesSchema(context.Background(), db); err != nil {
		slog.Error("failed to migrate articles schema", "error", err)
		os.Exit(1)
	}

	// Non-fatal: the public listing sorts correctly without this index, it just
	// filesorts the corpus to do it.
	if err := database.EnsureArticlesPublishedIndex(context.Background(), db); err != nil {
		slog.Error("failed to build article pub_date index; public listings filesort", "error", err)
	}

	// Non-fatal for the same reason as the pub_date index: the lookups are
	// correct without it, only slower.
	if err := database.EnsureArticlesSlugIndex(context.Background(), db); err != nil {
		slog.Error("failed to index article slugs; article lookups scan the table", "error", err)
	}
	if err := database.EnsureArticleAuthorsIndex(context.Background(), db); err != nil {
		slog.Error("failed to index article authors; byline lookups scan the join table", "error", err)
	}
	if err := database.EnsureArticlesBreakingNewsIndex(context.Background(), db); err != nil {
		slog.Error("failed to index breaking-news articles; the homepage banner lookup scans the table", "error", err)
	}

	// Deliberately not fatal, and deliberately after the column migration: the
	// first FULLTEXT index on `articles` rebuilds the table, which on the
	// migrated corpus is slow enough that failing the boot over it would trade a
	// degraded search box for a down newsroom. SearchArticles falls back to LIKE
	// until this succeeds.
	if err := database.EnsureArticlesSearchIndex(context.Background(), db); err != nil {
		slog.Error("failed to build article search index; search falls back to LIKE", "error", err)
	}

	// Also non-fatal: VECTOR columns need MariaDB 11.7+, and a CMS pointed at an
	// older database should lose semantic search rather than refuse to boot.
	if err := database.EnsureArticleEmbeddingsTable(context.Background(), db); err != nil {
		slog.Error("failed to create article embeddings table; search stays lexical", "error", err)
	}

	if err := database.EnsureAuthorsSchema(context.Background(), db); err != nil {
		slog.Error("failed to migrate authors schema", "error", err)
		os.Exit(1)
	}
	if err := database.EnsureCommentsTable(context.Background(), db); err != nil {
		slog.Error("failed to create comments table", "error", err)
		os.Exit(1)
	}
	if err := database.EnsureMediaTable(context.Background(), db); err != nil {
		slog.Error("failed to create media table", "error", err)
		os.Exit(1)
	}
	// Non-fatal: without it the site serves original images, as it always has.
	if err := database.EnsureMediaRenditionsTable(context.Background(), db); err != nil {
		slog.Error("failed to create media renditions table; images are served unresized", "error", err)
	}
	// Non-fatal: without it the editor's Preview button fails and nothing else.
	if err := database.EnsureArticlePreviewsTable(context.Background(), db); err != nil {
		slog.Error("failed to create article previews table; previews are unavailable", "error", err)
	}

	// Surface a missing media mount at boot rather than on the first failed
	// upload. Deliberately not fatal: the rest of the CMS works fine without the
	// media tree, and taking the whole newsroom down over it would be worse than
	// refusing uploads (which the handlers do on their own).
	if err := handlers.CheckMediaStorage(); err != nil {
		slog.Error("media storage check failed; uploads will be refused", "error", err)
	}

	if err := database.EnsureUsersTable(context.Background(), db); err != nil {
		slog.Error("failed to create users table", "error", err)
		os.Exit(1)
	}
	if err := database.EnsurePollsTable(context.Background(), db); err != nil {
		slog.Error("failed to create poll table", "error", err)
		os.Exit(1)
	}
	if err := database.EnsurePollsSchema(context.Background(), db); err != nil {
		slog.Error("failed to create poll archive tables", "error", err)
		os.Exit(1)
	}
	if err := database.EnsureQuizzesSchema(context.Background(), db); err != nil {
		slog.Error("failed to create quiz tables", "error", err)
		os.Exit(1)
	}

	if err := database.EnsureSessionsTable(context.Background(), db); err != nil {
		slog.Error("failed to create sessions table", "error", err)
		os.Exit(1)
	}
	if err := database.EnsureSettingsTable(context.Background(), db); err != nil {
		slog.Error("failed to create settings table", "error", err)
		os.Exit(1)
	}
	// One-time backfill of the new SEO columns from the WordPress Yoast export so
	// imported articles keep their original focus keyphrase / meta description /
	// SEO title. No-op when the export table is absent or already applied.
	if err := database.BackfillArticleSEOFromYoast(context.Background(), db); err != nil {
		slog.Error("failed to backfill article SEO from Yoast export", "error", err)
		os.Exit(1)
	}
	// What that backfill copies is a Yoast *template* ("%%title%% %%page%%"),
	// which WordPress substituted at render time and nothing substitutes now, so
	// the tokens reached the public site's <title> and og:title verbatim. Runs
	// on every start rather than behind the backfill's one-time flag: a database
	// seeded before this existed already holds the templates. Idempotent.
	if expanded, err := database.ExpandYoastTitleTemplates(context.Background(), db); err != nil {
		slog.Error("failed to expand Yoast SEO title templates", "error", err)
		os.Exit(1)
	} else if expanded > 0 {
		slog.Info("expanded Yoast SEO title templates", "articles", expanded)
	}
	if err := database.EnsureTaxonomyTable(context.Background(), db); err != nil {
		slog.Error("failed to create taxonomy table", "error", err)
		os.Exit(1)
	}
	if err := database.EnsureClassifiedsTable(context.Background(), db); err != nil {
		slog.Error("failed to create classifieds table", "error", err)
		os.Exit(1)
	}
	if err := database.EnsureLegacyRedirectsTable(context.Background(), db); err != nil {
		slog.Error("failed to create legacy redirects table", "error", err)
		os.Exit(1)
	}
	if err := database.EnsureNewsletterTables(context.Background(), db); err != nil {
		slog.Error("failed to create newsletter tables", "error", err)
		os.Exit(1)
	}
	if err := database.EnsureWordangleTable(context.Background(), db); err != nil {
		slog.Error("failed to create wordangle table", "error", err)
		os.Exit(1)
	}

	// Fatal, unlike the index migrations above, because this one is not an
	// optimization the queries can do without: every section page, homepage
	// block and taxonomy count now reads article_categories, and a CMS that
	// booted without it would serve empty sections rather than slow ones.
	//
	// Rebuilt unconditionally, and deliberately not behind
	// CMS_REBUILD_TAXONOMY_COUNTS_ON_STARTUP. The table is derived from
	// `articles`, which the WordPress ETL replaces wholesale and renumbers; a
	// rebuild that an operator has to remember to ask for is one that will be
	// forgotten on the reseed that needs it most. It costs a single scan of a
	// ten-thousand-row table.
	if err := database.EnsureArticleCategoriesTable(context.Background(), db); err != nil {
		slog.Error("failed to create article categories index", "error", err)
		os.Exit(1)
	}
	if err := database.RebuildArticleCategories(context.Background(), db); err != nil {
		slog.Error("failed to rebuild article categories index", "error", err)
		os.Exit(1)
	}

	if strings.EqualFold(strings.TrimSpace(os.Getenv("CMS_REBUILD_TAXONOMY_COUNTS_ON_STARTUP")), "true") {
		if err := database.RebuildTaxonomyArticleCounts(context.Background(), db); err != nil {
			slog.Error("failed to rebuild taxonomy article counts", "error", err)
			os.Exit(1)
		}
		slog.Info("rebuilt taxonomy article counts at startup")

		// Diagnostic, so a failure here must not keep the server down.
		if err := database.ReportOrphanedArticles(context.Background(), db); err != nil {
			slog.Error("failed to check for articles matching no section", "error", err)
		}
	}
	if err := database.EnsurePollSettings(context.Background(), db); err != nil {
		slog.Error("failed to seed poll settings", "error", err)
		os.Exit(1)
	}
	// Runs after the settings table exists, since the legacy poll question lives
	// in cms_settings. No-op once cms_polls has any row.
	if err := database.MigrateLegacyPoll(context.Background(), db); err != nil {
		slog.Error("failed to migrate legacy poll", "error", err)
		os.Exit(1)
	}

	row := db.QueryRow("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = ?", dbName)
	var tableCount int
	if err := row.Scan(&tableCount); err != nil {
		slog.Error("cms startup", "event", "startup", "stage", "db_table_count", "error", err)
	} else {
		slog.Info("cms startup", "event", "startup", "stage", "db_table_count", "table_count", tableCount)
	}

	// Migrate-and-exit. Everything above this point is schema work; everything
	// below needs OIDC and TLS, which a provisioning run has no use for. Lets a
	// build/seed tool point the real binary at a fresh database and get exactly
	// the schema this version expects, instead of a second copy of the DDL that
	// can drift from these Ensure* calls.
	if strings.TrimSpace(os.Getenv("CMS_MIGRATE_ONLY")) == "1" {
		slog.Info("cms startup", "event", "startup", "stage", "migrate_only_complete", "table_count", tableCount)
		return
	}

	var verifier *oidc.IDTokenVerifier
	var oidcCfg auth.OIDCConfig
	if issuerURL := strings.TrimSpace(os.Getenv("OIDC_ISSUER_URL")); issuerURL != "" {
		provider, err := oidc.NewProvider(context.Background(), issuerURL)
		if err != nil {
			slog.Error("failed to initialize OIDC provider", "error", err)
			os.Exit(1)
		}
		clientID := strings.TrimSpace(os.Getenv("OIDC_CLIENT_ID"))
		verifier = provider.Verifier(&oidc.Config{
			ClientID:          clientID,
			SkipClientIDCheck: clientID == "",
		})
		frontendURL := getenvOrDefault("FRONTEND_ORIGIN", "http://localhost:5173")
		redirectURL := getenvOrDefault("OIDC_REDIRECT_URI", frontendURL+"/auth/callback")
		oidcCfg = auth.OIDCConfig{
			ClientID:     clientID,
			ClientSecret: os.Getenv("OIDC_CLIENT_SECRET"),
			AuthURL:      provider.Endpoint().AuthURL,
			TokenURL:     provider.Endpoint().TokenURL,
			RedirectURL:  redirectURL,
			FrontendURL:  frontendURL,
		}
		slog.Info("OIDC authentication enabled", "issuer", issuerURL)
	} else {
		slog.Warn("AUTH DISABLED: OIDC_ISSUER_URL not set")
		slog.Warn("AUTH DISABLED: protected routes are NOT registered; only public read routes are available")
	}

	spamChecker, err := akismetCheckerFromEnv()
	if err != nil {
		slog.Error("invalid Akismet configuration", "error", err)
		os.Exit(1)
	}
	slackNotifier, err := slackNotifierFromEnv()
	if err != nil {
		slog.Error("invalid Slack configuration", "error", err)
		os.Exit(1)
	}
	logSlackModerationState(slackNotifier)
	newsletterMail, err := newsletterMailFromEnv()
	if err != nil {
		slog.Error("invalid newsletter mail configuration", "error", err)
		os.Exit(1)
	}

	if spamChecker == nil {
		slog.Warn("Akismet comment spam filtering disabled: AKISMET_API_KEY not set")
	} else {
		slog.Info("Akismet comment spam filtering enabled")
	}

	runErr := run(defaultRunDeps(verifier, oidcCfg, spamChecker, slackNotifier, newsletterMail), db)
	flushTelemetry(shutdownTelemetry)
	if runErr != nil {
		slog.Error("server terminated", "error", runErr)
		os.Exit(1)
	}
}

// flushTelemetry exports the spans still buffered at shutdown. It is a no-op
// when tracing is off.
func flushTelemetry(shutdown telemetry.ShutdownFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := shutdown(ctx); err != nil {
		slog.Warn("tracing did not flush before shutdown", "error", err)
	}
}

func dbConfigFromEnv() (dbName, user, password, host string, port int, err error) {
	dbName = strings.TrimSpace(os.Getenv("DB_NAME"))
	user = strings.TrimSpace(os.Getenv("DB_USER"))
	password = os.Getenv("DB_PASSWORD")
	host = strings.TrimSpace(os.Getenv("DB_HOST"))
	portStr := strings.TrimSpace(os.Getenv("DB_PORT"))

	if dbName == "" {
		return "", "", "", "", 0, fmt.Errorf("DB_NAME is required")
	}
	if user == "" {
		return "", "", "", "", 0, fmt.Errorf("DB_USER is required")
	}
	if host == "" {
		host = "127.0.0.1"
	}
	if portStr == "" {
		port = 3306
		return dbName, user, password, host, port, nil
	}
	port, err = strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return "", "", "", "", 0, fmt.Errorf("DB_PORT must be a valid TCP port, got %q", portStr)
	}
	return dbName, user, password, host, port, nil
}

func defaultRunDeps(verifier *oidc.IDTokenVerifier, oidcCfg auth.OIDCConfig, spamChecker akismet.Checker, slackNotifier slack.Notifier, newsletterMail *handlers.NewsletterMail) runDeps {
	return runDeps{
		loadX509KeyPair: tls.LoadX509KeyPair,
		newServer:       newDefaultServer,
		signalNotify:    signal.Notify,
		signalStop:      signal.Stop,
		shutdownTimeout: defaultShutdownTimeout,
		oidcVerifier:    verifier,
		oidcCfg:         oidcCfg,
		spamChecker:     spamChecker,
		slackNotifier:   slackNotifier,
		newsletterMail:  newsletterMail,
	}
}

func newDefaultServer(cert *tls.Certificate, mux *http.ServeMux, logger *slog.Logger) httpsServer {
	tlsConfig := (*tls.Config)(nil)
	if cert != nil {
		tlsConfig = &tls.Config{Certificates: []tls.Certificate{*cert}}
	}
	return &stdHTTPServer{
		Server: &http.Server{
			Addr: ":8080",
			// Metrics is outermost: Chain applies in reverse, so it wraps
			// Recovery and therefore records the 500 a panic turns into rather
			// than losing the request entirely. Compression sits just inside
			// Logging and just outside Recovery; see middleware.Compression
			// for why that position is the only correct one.
			// telemetry.Middleware (identity unless tracing is on) wraps all
			// of it, so the request log line and a panic both carry trace ids.
			Handler:   serverHandler(mux),
			TLSConfig: tlsConfig,
			ErrorLog:  slog.NewLogLogger(logger.Handler(), slog.LevelError),
		},
	}
}

// serverHandler is the middleware stack every request passes through.
func serverHandler(mux *http.ServeMux) http.Handler {
	return telemetry.Middleware(
		middleware.Chain(mux, middleware.Metrics, middleware.Logging, middleware.Compression, middleware.Recovery))
}

func run(deps runDeps, conn *sql.DB) error {
	if deps.loadX509KeyPair == nil {
		deps.loadX509KeyPair = tls.LoadX509KeyPair
	}
	if deps.newServer == nil {
		deps.newServer = newDefaultServer
	}
	if deps.signalNotify == nil {
		deps.signalNotify = signal.Notify
	}
	if deps.signalStop == nil {
		deps.signalStop = signal.Stop
	}
	if deps.shutdownTimeout <= 0 {
		deps.shutdownTimeout = defaultShutdownTimeout
	}

	mode := strings.TrimSpace(os.Getenv(serverModeEnv))
	if mode == "" {
		mode = serverModeHTTPS
	}
	if mode != serverModeHTTPS && mode != serverModeInternalHTTP {
		return fmt.Errorf("%s must be %q or %q, got %q", serverModeEnv, serverModeHTTPS, serverModeInternalHTTP, mode)
	}

	var cert *tls.Certificate
	if mode == serverModeHTTPS {
		certPath := getenvOrDefault(certFileEnv, certFilePath)
		keyPath := getenvOrDefault(keyFileEnv, keyFilePath)

		loadedCert, err := deps.loadX509KeyPair(certPath, keyPath)
		if err != nil {
			return fmt.Errorf("tls certificate load failed: %w", err)
		}
		cert = &loadedCert
	}

	// An unset EMBEDDINGS_URL yields a disabled client, which is the supported
	// way to run without the sidecar: search stays lexical and the reconciler
	// returns immediately. The timeout is short because this client sits on the
	// public search path, where waiting is worse than a slightly worse ranking.
	embedder := embeddings.New(os.Getenv("EMBEDDINGS_URL"), 2*time.Second)

	variantIndex := imaging.NewIndex(conn, os.Getenv("MEDIA_BASE_URL"))
	handlers.SetImageVariants(variantIndex)

	purger, err := cdnPurgerFromEnv()
	if err != nil {
		return err
	}
	handlers.SetCDNPurger(purger)
	if purger.Enabled() {
		slog.Info("cms startup", "event", "startup", "stage", "cdn_purge", "enabled", true)
	}

	mux := http.NewServeMux()
	// Instagram image import. An unset SCRAPER_URL disables the route with a
	// clear message in the editor; the rest of the embeds keep working.
	instagramScraper := scraper.New(os.Getenv("SCRAPER_URL"), 45*time.Second)
	routes.Register(mux, conn, deps.oidcVerifier, deps.oidcCfg, deps.spamChecker, deps.slackNotifier, embedder, deps.newsletterMail,
		// Where the unsubscribe page's "Go to The Triangle" link points.
		getenvOrDefault(newsletterSiteURLEnv, "https://www.thetriangle.org"),
		instagramScraper)
	server := deps.newServer(cert, mux, slog.Default())

	schedulerCtx, stopScheduler := context.WithCancel(context.Background())
	defer stopScheduler()
	go database.RunScheduler(schedulerCtx, conn, database.DefaultScheduleInterval, slog.Default(),
		func(ids []int64) { handlers.PurgePublishedArticles(conn, ids) })

	// The purger outlives the scheduler and the HTTP server, so a save that
	// lands during shutdown is still flushed; Run sends what is queued when its
	// context ends.
	purgeCtx, stopPurger := context.WithCancel(context.Background())
	defer stopPurger()
	purgerDone := make(chan struct{})
	go func() {
		defer close(purgerDone)
		purger.Run(purgeCtx)
	}()

	// Scheduled newsletter issues. Every slot runs a sender, but only the one
	// Nginx is serving sends; the issue's lease keeps two from sending the same
	// copy across a switch. Shutdown waits for the message in hand to be sent
	// and recorded, so a deploy can't double-send it.
	slotGate, err := newsletterSlotGateFromEnv()
	if err != nil {
		return err
	}
	newsletterDone := make(chan struct{})
	if m := deps.newsletterMail; m != nil {
		worker := &newsletter.Worker{Conn: conn, Composer: m.Composer, Sender: m.Sender, Rate: m.SendRate, DailyCap: m.DailyCap,
			Active: slotGate.Active}
		go func() {
			defer close(newsletterDone)
			worker.Run(schedulerCtx)
		}()
	} else {
		close(newsletterDone)
	}

	// The reconciler embeds articles in the background. It gets its own client
	// with a far longer timeout: batches of article bodies take much longer than
	// a query, and unlike search it has no reason to give up quickly.
	go embeddings.NewReconciler(conn, embeddings.New(os.Getenv("EMBEDDINGS_URL"), 2*time.Minute)).Run(schedulerCtx)

	// Resized copies of library images. The reconciler renders them in the
	// background through the imaging sidecar; the index tells article responses
	// which ones exist. Its long timeout covers one large original, not a batch.
	// An unset IMAGING_URL disables rendering, and responses carry whatever
	// renditions were made before, which is none on a fresh install.
	go variantIndex.Run(schedulerCtx)
	go imaging.NewReconciler(conn, imaging.New(os.Getenv("IMAGING_URL"), 2*time.Minute), os.Getenv("MEDIA_ROOT"), handlers.CheckMediaStorage).Run(schedulerCtx)

	serverErr := make(chan error, 1)
	go func() {
		var err error
		if mode == serverModeInternalHTTP {
			err = server.ListenAndServe()
		} else {
			err = server.ListenAndServeTLS("", "")
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
			return
		}
		serverErr <- nil
	}()

	stop := deps.signalCh
	if stop == nil {
		ch := make(chan os.Signal, 1)
		deps.signalNotify(ch, syscall.SIGINT, syscall.SIGTERM)
		defer deps.signalStop(ch)
		stop = ch
	}

	select {
	case err := <-serverErr:
		if err != nil {
			return fmt.Errorf("https server exited with error: %w", err)
		}
		return nil
	case <-stop:
	}

	ctx, cancel := context.WithTimeout(context.Background(), deps.shutdownTimeout)
	defer cancel()

	stopScheduler()
	select {
	case <-newsletterDone:
	case <-ctx.Done():
		slog.Error("newsletter sender did not stop before the shutdown timeout")
	}

	if err := server.Shutdown(ctx); err != nil {
		if closeErr := server.Close(); closeErr != nil {
			slog.Error("forced close failed", "error", closeErr)
		}
		return fmt.Errorf("graceful shutdown failed: %w", err)
	}

	stopPurger()
	select {
	case <-purgerDone:
	case <-ctx.Done():
		slog.Warn("cdn purger did not flush before the shutdown timeout")
	}

	if err := <-serverErr; err != nil {
		return fmt.Errorf("https server exited with error: %w", err)
	}

	return nil
}

// cdnPurgerFromEnv builds the Cloudflare purger. Neither variable set disables
// purging (nil purger); exactly one set is a misconfiguration and stops the
// backend, so a half-edited cms.env fails the deploy instead of silently never
// purging.
func cdnPurgerFromEnv() (*cdnpurge.Purger, error) {
	zone := strings.TrimSpace(os.Getenv(cloudflareZoneIDEnv))
	token := strings.TrimSpace(os.Getenv(cloudflarePurgeTokenEnv))
	if zone == "" && token == "" {
		return nil, nil
	}
	if zone == "" || token == "" {
		return nil, fmt.Errorf("%s and %s must be set together", cloudflareZoneIDEnv, cloudflarePurgeTokenEnv)
	}
	site := strings.TrimSpace(os.Getenv(cdnPurgeSiteURLEnv))
	if site == "" {
		site = "https://www.thetriangle.org"
	}
	return cdnpurge.New(cdnpurge.Config{
		ZoneID:      zone,
		APIToken:    token,
		SiteURL:     site,
		BeforeFlush: handlers.InvalidateHomepageCaches,
	})
}

func getenvOrDefault(key, fallback string) string {
	value := os.Getenv(key)
	if value == "" {
		return fallback
	}
	return value
}

func akismetCheckerFromEnv() (akismet.Checker, error) {
	apiKey := strings.TrimSpace(os.Getenv(akismetAPIKeyEnv))
	if apiKey == "" {
		return nil, nil
	}

	blogURL := strings.TrimSpace(os.Getenv(akismetBlogURLEnv))
	if blogURL == "" {
		return nil, fmt.Errorf("%s is required when %s is set", akismetBlogURLEnv, akismetAPIKeyEnv)
	}

	return akismet.NewClient(akismet.Config{
		APIKey:  apiKey,
		BlogURL: blogURL,
	})
}

// slackNotifierFromEnv builds the classified notifier, or returns nil when no
// webhook is configured — which is a supported way to run: submissions still
// land in the CMS queue, they just do not announce themselves. A webhook that
// is set but malformed is an error, because it would fail silently on every
// submission otherwise.
func slackNotifierFromEnv() (slack.Notifier, error) {
	webhookURL := strings.TrimSpace(os.Getenv(slackWebhookURLEnv))
	if webhookURL == "" {
		return nil, nil
	}

	client, err := slack.NewClient(slack.Config{
		WebhookURL: webhookURL,
		QueueURL:   strings.TrimSpace(os.Getenv(slackQueueURLEnv)),
	})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", slackWebhookURLEnv, err)
	}
	return client, nil
}

// newsletterMailFromEnv builds the newsletter sender, or returns nil when none
// is configured, which leaves every send answering 501. Production sends
// through the Gmail API (the three NEWSLETTER_GMAIL_* variables); the laptop
// sandbox sets NEWSLETTER_SMTP_ADDR to Mailpit. Setting both is refused, so a
// sandbox can't quietly start mailing real subscribers.
func newsletterMailFromEnv() (*handlers.NewsletterMail, error) {
	sender, err := newsletterSenderFromEnv()
	if err != nil || sender == nil {
		return nil, err
	}
	from, err := mail.ParseAddress(getenvOrDefault(newsletterFromEnv, defaultNewsletterFrom))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", newsletterFromEnv, err)
	}
	replyTo, err := mail.ParseAddress(getenvOrDefault(newsletterReplyToEnv, defaultNewsletterReply))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", newsletterReplyToEnv, err)
	}
	publicURL := strings.TrimSpace(os.Getenv(newsletterPublicURLEnv))
	if parsed, err := url.Parse(publicURL); err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" ||
		strings.Trim(parsed.Path, "/") != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("%s must be the http(s) origin readers reach the API on", newsletterPublicURLEnv)
	}
	// Optional: the public site's proxy of /v1/newsletter, so the links
	// readers see say www.thetriangle.org rather than the CMS.
	linkURL := strings.TrimSpace(os.Getenv(newsletterLinkURLEnv))
	if linkURL != "" {
		if parsed, err := url.Parse(linkURL); err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" ||
			parsed.RawQuery != "" || parsed.Fragment != "" {
			return nil, fmt.Errorf("%s must be an http(s) URL with no query, e.g. https://www.thetriangle.org/newsletter", newsletterLinkURLEnv)
		}
	}
	rate := newsletter.DefaultRate
	if raw := strings.TrimSpace(os.Getenv(newsletterSendRateEnv)); raw != "" {
		if rate, err = strconv.ParseFloat(raw, 64); err != nil || rate <= 0 || rate > 50 {
			return nil, fmt.Errorf("%s must be messages per second, above 0 and at most 50", newsletterSendRateEnv)
		}
	}
	dailyCap := newsletter.DefaultDailyCap
	if raw := strings.TrimSpace(os.Getenv(newsletterDailyCapEnv)); raw != "" {
		if dailyCap, err = strconv.Atoi(raw); err != nil || dailyCap <= 0 {
			return nil, fmt.Errorf("%s must be a positive number of messages", newsletterDailyCapEnv)
		}
	}
	slog.Info("newsletter sending enabled", "from", from.Address, "rate", rate, "daily_cap", dailyCap)
	return &handlers.NewsletterMail{
		Composer: &mailer.Newsletter{From: from, ReplyTo: replyTo, PublicURL: publicURL, LinkURL: linkURL},
		Sender:   sender,
		SendRate: rate,
		DailyCap: dailyCap,
	}, nil
}

// newsletterSlotGateFromEnv reads which slot this backend is. Unset means a
// lone backend (development, tests), which always sends; anything but blue or
// green stops the backend, so a typo fails the deploy instead of silently
// leaving no slot that sends.
func newsletterSlotGateFromEnv() (newsletter.SlotGate, error) {
	slot := strings.TrimSpace(os.Getenv(cmsSlotEnv))
	if slot != "" && !newsletter.ValidSlot(slot) {
		return newsletter.SlotGate{}, fmt.Errorf("%s must be blue, green or empty, got %q", cmsSlotEnv, slot)
	}
	gate := newsletter.SlotGate{Slot: slot, File: strings.TrimSpace(os.Getenv(cmsActiveSlotFileEnv))}
	if slot != "" {
		slog.Info("newsletter sending limited to the live slot", "slot", slot)
	}
	return gate, nil
}

func newsletterSenderFromEnv() (mailer.Sender, error) {
	smtpAddr := strings.TrimSpace(os.Getenv(newsletterSMTPAddrEnv))
	gmail := &mailer.GmailSender{
		ClientID:     strings.TrimSpace(os.Getenv(newsletterGmailIDEnv)),
		ClientSecret: strings.TrimSpace(os.Getenv(newsletterGmailKeyEnv)),
		RefreshToken: strings.TrimSpace(os.Getenv(newsletterGmailTokEnv)),
	}
	gmailSet := gmail.ClientID != "" || gmail.ClientSecret != "" || gmail.RefreshToken != ""

	switch {
	case gmailSet && smtpAddr != "":
		return nil, fmt.Errorf("set either %s or the NEWSLETTER_GMAIL_* variables, not both", newsletterSMTPAddrEnv)
	case gmailSet:
		if gmail.ClientID == "" || gmail.ClientSecret == "" || gmail.RefreshToken == "" {
			return nil, fmt.Errorf("gmail sending needs all of %s, %s and %s", newsletterGmailIDEnv, newsletterGmailKeyEnv, newsletterGmailTokEnv)
		}
		slog.Info("newsletter sending through the Gmail API")
		return gmail, nil
	case smtpAddr != "":
		if _, _, err := net.SplitHostPort(smtpAddr); err != nil {
			return nil, fmt.Errorf("%s must be host:port: %w", newsletterSMTPAddrEnv, err)
		}
		slog.Info("newsletter sending through SMTP", "addr", smtpAddr)
		return &mailer.SMTPSender{Addr: smtpAddr}, nil
	default:
		slog.Warn("newsletter sending disabled: neither " + newsletterSMTPAddrEnv + " nor the NEWSLETTER_GMAIL_* variables are set")
		return nil, nil
	}
}

// The two halves of Slack moderation are configured separately and half of it
// is worse than none: a webhook with no signing secret puts buttons in the
// channel that the callback will refuse, and a signing secret with no webhook
// means no message is ever posted for anyone to click. Both are worth a
// startup line naming the missing variable.
func logSlackModerationState(notifier slack.Notifier) {
	hasSecret := strings.TrimSpace(os.Getenv(slackSigningSecretEnv)) != ""

	switch {
	case notifier != nil && hasSecret:
		slog.Info("Slack classified moderation enabled")
	case notifier != nil:
		slog.Warn("Slack classified moderation half-configured: " + slackSigningSecretEnv +
			" not set; notifications will be posted but the Approve/Reject buttons will be refused")
	case hasSecret:
		slog.Warn("Slack classified moderation half-configured: " + slackWebhookURLEnv +
			" not set; no notification is posted, so the interactivity endpoint will never be called")
	default:
		slog.Warn("Slack classified moderation disabled: neither " + slackWebhookURLEnv + " nor " +
			slackSigningSecretEnv + " is set; submissions wait in the CMS queue")
	}
}

// newRootLogger is the process logger: JSON lines on stdout carrying trace_id
// and span_id when the record's context has a span, teed to store (the
// activity store), whose rows deliberately get no trace ids.
func newRootLogger(stdout io.Writer, store slog.Handler) *slog.Logger {
	return slog.New(activity.NewTeeHandler(
		telemetry.NewLogHandler(slog.NewJSONHandler(stdout, nil)),
		store,
	)).With("service", "cms")
}
