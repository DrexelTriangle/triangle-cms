package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"server/internal/activity"
	"server/internal/akismet"
	db "server/internal/database"
	"server/internal/middleware"
	"server/internal/models"
)

// @Summary Liveness check
// @Tags health
// @Produce json
// @Success 200 {object} models.HealthResponse
// @Router /v1/health [get]
func HealthCheck(w http.ResponseWriter, r *http.Request) {

	writeJSON(w, http.StatusOK, models.HealthResponse{Status: "Ok"})
}

// @Summary Readiness check
// @Tags health
// @Produce json
// @Success 200 {object} models.HealthResponse
// @Failure 503 {object} models.ErrorResponse
// @Router /v1/health/db [get]
func HealthReady(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := conn.PingContext(r.Context()); err != nil {
			writeError(w, http.StatusServiceUnavailable, "Database unreachable")
			return
		}
		writeJSON(w, http.StatusOK, models.HealthResponse{Status: "Ok"})
	}
}

func intParam(r *http.Request, key string, fallback int) int {
	v := r.URL.Query().Get(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, models.ErrorResponse{Error: msg})
}

type articleTarget struct {
	slug  string
	id    int64
	hasID bool
}

func articleTargetFromRequest(r *http.Request) (articleTarget, error) {
	slug := strings.TrimSpace(r.PathValue("slug"))
	if !isValidCanonicalSlug(slug) {
		return articleTarget{}, fmt.Errorf("slug must be canonical")
	}
	rawID := strings.TrimSpace(r.URL.Query().Get("id"))
	if rawID == "" {
		return articleTarget{slug: slug}, nil
	}
	id, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil || id <= 0 {
		return articleTarget{}, fmt.Errorf("id must be a positive integer")
	}
	return articleTarget{slug: slug, id: id, hasID: true}, nil
}

// resolveArticleTarget pins a slug-only request to one row before anything reads
// or locks. Slugs are not unique, so without this the same request could lock
// one duplicate, read a second and write a third; the legacy /articles/:slug
// links that predate the id-qualified routes all arrive this way. The archived
// flag says which state the caller works in, so a restore resolves the archived
// twin and a save resolves the live one.
//
// A slug matching no row leaves the target unresolved. The handler's own query
// then reports the 404 on its row count, which is the same answer it gave before.
func resolveArticleTarget(ctx context.Context, conn *sql.DB, target articleTarget, archived bool) (articleTarget, error) {
	if target.hasID {
		return target, nil
	}
	id, err := db.ResolveArticleIDBySlug(ctx, conn, target.slug, archived)
	if err != nil {
		return target, err
	}
	if id == 0 {
		return target, nil
	}
	target.id = id
	target.hasID = true
	return target, nil
}

func (target articleTarget) lockKey() string {
	if target.hasID {
		return fmt.Sprintf("id:%d", target.id)
	}
	return "slug:" + target.slug
}

func (target articleTarget) articleWhere() (string, []any) {
	if target.hasID {
		return "`id` = ? AND `slug` = ?", []any{target.id, target.slug}
	}
	return "`slug` = ?", []any{target.slug}
}

func (target articleTarget) articleWhereArchived(archived bool) (string, []any) {
	where, args := target.articleWhere()
	if archived {
		return where + " AND `archived_at` IS NOT NULL", args
	}
	return where + " AND `archived_at` IS NULL", args
}

// errArticleSlugLockBusy separates "another create holds this slug" from a
// broken database, so the caller can answer 503 and invite a retry instead of
// reporting a server fault.
var errArticleSlugLockBusy = errors.New("timed out waiting for the article slug lock")

// errArticleNotFound is how an article write transaction reports that its
// target row is gone, so the transaction rolls back and the handler answers 404.
var errArticleNotFound = errors.New("article not found")

var (
	errArticleArchived  = errors.New("article is in the trash; restore it before editing")
	errArticleSlugTaken = errors.New("slug is already taken by another article")
)

// writeArticleWriteError answers for a failed article write transaction and
// reports whether it wrote anything.
func writeArticleWriteError(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, errArticleNotFound):
		writeError(w, http.StatusNotFound, "article not found")
	case errors.Is(err, errArticleArchived), errors.Is(err, errArticleSlugTaken):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, errArticleSlugLockBusy):
		writeError(w, http.StatusServiceUnavailable, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
	return true
}

// checkArticleEditable refuses an article that is missing or archived. An
// archived article can be opened and restored but not edited: restoring it
// would publish whatever was changed while it was out of sight.
func checkArticleEditable(ctx context.Context, conn interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, target articleTarget, forUpdate bool) error {
	where, args := target.articleWhere()
	query := "SELECT `archived_at` IS NOT NULL FROM `articles` WHERE " + where + " LIMIT 1"
	if forUpdate {
		query += " FOR UPDATE"
	}
	var archived bool
	err := conn.QueryRowContext(ctx, query, args...).Scan(&archived)
	if errors.Is(err, sql.ErrNoRows) {
		return errArticleNotFound
	}
	if err != nil {
		return err
	}
	if archived {
		return errArticleArchived
	}
	return nil
}

// updateArticleTx runs an edit of one article in one transaction, holding the
// row so it cannot be archived part way.
//
// A rename also holds the lock that create takes on a slug, until after the
// commit, so no other create or rename can take the slug between the check and
// the write. A taken slug is refused rather than deduped as create does: the
// editor typed this one, and storing a different one would leave them looking
// at a permalink the site does not serve.
func updateArticleTx(ctx context.Context, conn *sql.DB, target articleTarget, newSlug string, update func(tx *sql.Tx) error) error {
	if newSlug == "" || newSlug == target.slug {
		return db.RunArticleWriteTx(ctx, conn, func(tx *sql.Tx) error {
			if err := checkArticleEditable(ctx, tx, target, true); err != nil {
				return err
			}
			return update(tx)
		})
	}

	// One connection throughout, as in insertArticleWithUniqueSlug.
	lockedConn, err := conn.Conn(ctx)
	if err != nil {
		return err
	}
	defer lockedConn.Close()
	release, err := acquireArticleCreateDBLock(ctx, lockedConn, newSlug)
	if err != nil {
		return err
	}
	defer release()
	return db.RunArticleWriteTx(ctx, lockedConn, func(tx *sql.Tx) error {
		if err := checkArticleEditable(ctx, tx, target, true); err != nil {
			return err
		}
		taken, err := db.ArticleSlugTakenByOther(ctx, tx, newSlug, target.id)
		if err != nil {
			return err
		}
		if taken {
			return errArticleSlugTaken
		}
		return update(tx)
	})
}

func articleCreateDBLockName(candidate string) string {
	// MySQL caps a lock name at 64 characters and slugs in the corpus run to
	// 154, so the name is a hash rather than the slug itself. A collision only
	// serializes two unrelated creates, which is the behaviour we want anyway.
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(candidate))
	return "article-create:" + strconv.FormatUint(hash.Sum64(), 36)
}

func acquireArticleCreateDBLock(ctx context.Context, conn *sql.Conn, candidate string) (func(), error) {
	lockName := articleCreateDBLockName(candidate)
	var acquired sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 10)", lockName).Scan(&acquired); err != nil {
		return nil, err
	}
	if !acquired.Valid || acquired.Int64 != 1 {
		return nil, errArticleSlugLockBusy
	}
	return func() {
		var released sql.NullInt64
		_ = conn.QueryRowContext(context.Background(), "SELECT RELEASE_LOCK(?)", lockName).Scan(&released)
	}, nil
}

// reserveArticleSlug returns a free slug and the lock that keeps it free until
// the insert lands.
//
// The lock is held on the CANDIDATE, not on the stem it was derived from. Two
// creates can reach the same candidate from different stems (one titled "Foo"
// whose slug becomes foo-2, one whose slug is literally foo-2) and a lock on
// the stem would let those two run concurrently and both insert foo-2. The
// candidate is the thing that has to be unique, so the candidate is the thing
// that is locked.
func reserveArticleSlug(ctx context.Context, conn *sql.Conn, requested, title string) (string, func(), error) {
	base := db.ArticleSlugBase(requested, title)
	for suffix := 1; suffix <= 100; suffix++ {
		candidate := base
		if suffix > 1 {
			candidate = fmt.Sprintf("%s-%d", base, suffix)
		}
		release, err := acquireArticleCreateDBLock(ctx, conn, candidate)
		if err != nil {
			return "", nil, err
		}
		taken, err := db.ArticleSlugExists(ctx, conn, candidate)
		if err != nil {
			release()
			return "", nil, err
		}
		if !taken {
			return candidate, release, nil
		}
		release()
	}
	return "", nil, fmt.Errorf("every slug from %q to %q is already taken", base, fmt.Sprintf("%s-%d", base, 100))
}

// insertArticleWithUniqueSlug reserves a slug and creates the article in one
// transaction: the row, then whatever `rest` writes (byline, categories,
// taxonomy counts). Either all of it commits or none of it does, so a failure
// part way cannot leave an article with no byline or categories, which the
// client's retry would then duplicate.
//
// Everything runs on one dedicated connection: GET_LOCK is scoped to a
// connection, the transaction is begun on that same connection, and the slug
// lock is released only after the commit, so no other create can see the slug
// as free before this row is visible. Nothing here goes back to the pool while
// holding the connection, which would deadlock once the pool is the single
// connection the integration tests use.
func insertArticleWithUniqueSlug(ctx context.Context, conn *sql.DB, body *models.ArticleInput, rest func(tx *sql.Tx, articleID int64) error) (int64, error) {
	lockedConn, err := conn.Conn(ctx)
	if err != nil {
		return 0, err
	}
	defer lockedConn.Close()

	slug, releaseSlug, err := reserveArticleSlug(ctx, lockedConn, body.Slug, body.Title)
	if err != nil {
		return 0, err
	}
	defer releaseSlug()
	body.Slug = slug

	var articleID int64
	err = db.RunArticleWriteTx(ctx, lockedConn, func(tx *sql.Tx) error {
		result, err := db.Insert(ctx, tx, "articles",
			[]string{"title", "slug", "description", "text", "excerpt", "categories", "pub_date", "mod_date", "priority", "breaking_news", "comment_status", "photo_url", "tags", "metadata", "focus_keyword", "meta_description", "seo_title", "creation_date", "scheduled_pub_date", "canonical_url", "noindex", "photo_alt"},
			db.ArticleInputToDBFields(*body)...,
		)
		if err != nil {
			return err
		}
		if articleID, err = result.LastInsertId(); err != nil {
			return err
		}
		return rest(tx, articleID)
	})
	if err != nil {
		return 0, err
	}
	return articleID, nil
}

// publicReadCacheControl bounds how stale a public read may be.
//
// Without a Cache-Control header every intermediary picks its own heuristic,
// and Scalene's fetch cache has no expiry to respect at all, so an edit could
// take an unbounded time to appear on the site. 60s is short enough that an
// editor who fixes a headline sees it on the next reload rather than wondering
// whether the save worked, and long enough that a page is not re-rendered per
// visitor. stale-while-revalidate keeps that bound cheap: a traffic spike is
// still served from cache while one request refreshes it behind the scenes.
const publicReadCacheControl = "public, max-age=60, stale-while-revalidate=300"

// The two lifetimes in publicReadCacheControl, for homepageCacheControl to
// shorten. TestHomepageCacheControl_NeverExtendsTheOriginBound fails if they
// stop matching the string.
const (
	publicReadMaxAge               = 60
	publicReadStaleWhileRevalidate = 300
)

// uncacheableCacheControl is what an editor's copy of a public read gets.
const uncacheableCacheControl = "private, no-store"

// setPublicReadCache marks a GET cacheable, and is the only correct way to do
// it on a route behind OptionalAuth.
//
// Those routes answer two different audiences at one URL: anonymously they are
// the published, non-archived view, and to a signed-in editor they also carry
// drafts and soft-deleted rows. Marking an editor's copy `public` would let a
// shared cache hand unpublished headlines to a reader, so a request that
// carries credentials is marked uncacheable instead.
//
// Vary names what distinguishes the two, since auth arrives either as the
// `sid` cookie or as a bearer token. It is added rather than set so the
// compression middleware's own Vary: Accept-Encoding survives. Note that
// Cloudflare honours Vary only for Accept-Encoding, so the Vary here protects
// standards-compliant caches and Scalene's fetch cache; a CDN rule that caches
// this API must bypass on cookie rather than rely on it.
func setPublicReadCache(w http.ResponseWriter, r *http.Request) {
	w.Header().Add("Vary", "Cookie")
	w.Header().Add("Vary", "Authorization")
	if _, isEditor := middleware.UserFromContext(r.Context()); isEditor {
		w.Header().Set("Cache-Control", uncacheableCacheControl)
		return
	}
	w.Header().Set("Cache-Control", publicReadCacheControl)
}

// setAlwaysPublicCache is setPublicReadCache for the reads that have no
// authenticated form at all: no auth middleware is registered on them, so
// every caller gets the same bytes and there is nothing to Vary on.
func setAlwaysPublicCache(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", publicReadCacheControl)
}

func requireArticleWriteRole(w http.ResponseWriter, r *http.Request) bool {
	user, ok := middleware.UserFromContext(r.Context())
	if !ok || (user.Role != models.RoleAdmin && user.Role != models.RoleEditor) {
		writeError(w, http.StatusForbidden, "forbidden")
		return false
	}
	return true
}

func clientIP(r *http.Request) string {
	xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For"))
	if xff != "" {
		parts := strings.Split(xff, ",")
		if len(parts) > 0 {
			candidate := strings.TrimSpace(parts[0])
			if candidate != "" {
				return candidate
			}
		}
	}

	ip, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && ip != "" {
		return ip
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func titleFromSlug(slug string) string {
	parts := strings.Split(strings.TrimSpace(slug), "-")
	words := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			continue
		}
		runes := []rune(strings.ToLower(part))
		runes[0] = []rune(strings.ToUpper(string(runes[0])))[0]
		words = append(words, string(runes))
	}
	return strings.Join(words, " ")
}

func excerptWordLimit(r *http.Request, fallback int) int {
	limit := intParam(r, "excerpt_words", fallback)
	if limit < 0 {
		return 0
	}
	return limit
}

func truncateWords(s string, maxWords int) string {
	if maxWords <= 0 {
		return ""
	}

	words := strings.Fields(strings.TrimSpace(s))
	if len(words) <= maxWords {
		return strings.TrimSpace(s)
	}
	return strings.Join(words[:maxWords], " ")
}

func canonicalTitleForTaxonomy(ctx context.Context, conn *sql.DB, kind, slug string) (string, error) {
	trimmedSlug := strings.TrimSpace(slug)
	if trimmedSlug == "" {
		return "", nil
	}

	var canonical sql.NullString
	err := conn.QueryRowContext(
		ctx,
		"SELECT canonical_title FROM site_taxonomy WHERE kind = ? AND slug = ? LIMIT 1",
		kind,
		trimmedSlug,
	).Scan(&canonical)
	if err == sql.ErrNoRows {
		return titleFromSlug(trimmedSlug), nil
	}
	if err != nil {
		return "", err
	}

	title := strings.TrimSpace(canonical.String)
	if title == "" {
		return titleFromSlug(trimmedSlug), nil
	}
	return title, nil
}

// subsectionsForSection is the subsection strip on a section page: the links a
// reader gets offered, not every subsection that exists.
//
// Hidden rows are left out on purpose. Most of the WordPress sub-categories are
// subsections in every structural sense (their articles roll up to the
// section, and /v1/subsections/{slug}/articles answers for them) but a strip
// of 30 links is not navigation. The desk decides which ones are worth a link
// on the sections screen; everything else stays reachable by URL and by the
// category chip on an article.
// visibleSubsectionsOf returns the link strip for a page: the DIRECT children of
// a slug that the desk has left visible.
//
// Direct children only, at every level. On A&E that now means Food rather than
// the three review categories folded underneath it, which is the point of the
// nesting, since the strip existed to stay short. Food's own page gets its own
// strip from the same call.
func visibleSubsectionsOf(ctx context.Context, conn *sql.DB, parentSlug string) ([]models.TaxonomySummary, error) {
	trimmedSection := strings.TrimSpace(parentSlug)
	if trimmedSection == "" {
		return []models.TaxonomySummary{}, nil
	}

	rows, err := conn.QueryContext(
		ctx,
		"SELECT slug, canonical_title FROM site_taxonomy WHERE kind = 'subsection' AND parent_slug = ? AND is_visible = 1 ORDER BY id ASC",
		trimmedSection,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	subsections := make([]models.TaxonomySummary, 0)
	for rows.Next() {
		var slug string
		var canonicalTitle sql.NullString
		if err := rows.Scan(&slug, &canonicalTitle); err != nil {
			return nil, err
		}

		canonical := strings.TrimSpace(canonicalTitle.String)
		if canonical == "" {
			canonical = titleFromSlug(slug)
		}

		subsections = append(subsections, models.TaxonomySummary{
			Slug:           slug,
			Name:           canonical,
			CanonicalTitle: canonical,
		})
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return subsections, nil
}

func taxonomyCountSlugs(categories []string) []string {
	uniqueSlugs := make([]string, 0, len(categories))
	seen := make(map[string]struct{}, len(categories))
	for _, category := range categories {
		slug := db.CanonicalizeSlug(category)
		if slug == "" {
			continue
		}
		if _, ok := seen[slug]; ok {
			continue
		}
		seen[slug] = struct{}{}
		uniqueSlugs = append(uniqueSlugs, slug)
	}
	return uniqueSlugs
}

// articleExecer is a *sql.DB, or the *sql.Tx an article write runs in.
type articleExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func adjustTaxonomyArticleCounts(ctx context.Context, conn articleExecer, categories []string, delta int64) error {
	if conn == nil || len(categories) == 0 || delta == 0 {
		return nil
	}

	uniqueSlugs := taxonomyCountSlugs(categories)
	if len(uniqueSlugs) == 0 {
		return nil
	}

	placeholders := make([]string, 0, len(uniqueSlugs))
	args := make([]any, 0, len(uniqueSlugs)+2)
	args = append(args, string(models.TaxonomyTypeSection), string(models.TaxonomyTypeSubsection))
	for _, slug := range uniqueSlugs {
		placeholders = append(placeholders, "?")
		args = append(args, slug)
	}

	query := "UPDATE site_taxonomy SET article_count = GREATEST(0, article_count + ?) WHERE kind IN (?, ?) AND slug IN (" + strings.Join(placeholders, ", ") + ")"
	args = append([]any{delta}, args...)
	_, err := conn.ExecContext(ctx, query, args...)
	return err
}

func incrementTaxonomyArticleCounts(ctx context.Context, conn articleExecer, categories []string) error {
	return adjustTaxonomyArticleCounts(ctx, conn, categories, 1)
}

func decrementTaxonomyArticleCounts(ctx context.Context, conn articleExecer, categories []string) error {
	return adjustTaxonomyArticleCounts(ctx, conn, categories, -1)
}

func parseArticleCategoryValue(raw sql.NullString) []string {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return nil
	}
	var categories []string
	if err := json.Unmarshal([]byte(raw.String), &categories); err != nil {
		return strings.Split(raw.String, ",")
	}
	return categories
}

func reconcileTaxonomyArticleCounts(ctx context.Context, conn articleExecer, oldCategories, newCategories []string) error {
	oldSlugs := taxonomyCountSlugs(oldCategories)
	newSlugs := taxonomyCountSlugs(newCategories)

	oldSet := make(map[string]struct{}, len(oldSlugs))
	for _, slug := range oldSlugs {
		oldSet[slug] = struct{}{}
	}
	newSet := make(map[string]struct{}, len(newSlugs))
	for _, slug := range newSlugs {
		newSet[slug] = struct{}{}
	}

	toDecrement := make([]string, 0)
	for _, slug := range oldSlugs {
		if _, ok := newSet[slug]; !ok {
			toDecrement = append(toDecrement, slug)
		}
	}

	toIncrement := make([]string, 0)
	for _, slug := range newSlugs {
		if _, ok := oldSet[slug]; !ok {
			toIncrement = append(toIncrement, slug)
		}
	}

	if err := decrementTaxonomyArticleCounts(ctx, conn, toDecrement); err != nil {
		return err
	}
	if err := incrementTaxonomyArticleCounts(ctx, conn, toIncrement); err != nil {
		return err
	}
	return nil
}

func loadArticleCategoriesByArchiveState(ctx context.Context, conn *sql.DB, target articleTarget, archived bool) ([]string, bool, error) {
	where, args := target.articleWhereArchived(archived)
	query := "SELECT categories FROM articles WHERE " + where + " LIMIT 1"

	var raw sql.NullString
	err := conn.QueryRowContext(ctx, query, args...).Scan(&raw)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return parseArticleCategoryValue(raw), true, nil
}

// last_pub_date remembers the publish date an article had before it was pulled
// back to draft, so re-publishing restores the original date instead of stamping
// today's. See articlePatchDateColumns.
func loadArticlePublishDate(ctx context.Context, conn *sql.DB, target articleTarget) (publishedAt, lastPublishedAt sql.NullTime, err error) {
	where, args := target.articleWhereArchived(false)
	err = conn.QueryRowContext(ctx,
		"SELECT pub_date, last_pub_date FROM articles WHERE "+where+" LIMIT 1",
		args...,
	).Scan(&publishedAt, &lastPublishedAt)
	if err == sql.ErrNoRows {
		return sql.NullTime{}, sql.NullTime{}, nil
	}
	return publishedAt, lastPublishedAt, err
}

func formatArticleDate(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05")
}

// Saving an article must never move its publish date on its own: the editor
// sends the whole form on every save and every autosave, so any date the handler
// invents here would silently overwrite the real one.
//   - An explicit published_date always wins.
//   - Going to draft clears the live date but parks it in last_pub_date.
//   - Publishing without a date reuses the article's own date, current first
//     and then the parked one, and only falls back to now for something that has
//     genuinely never been published.
func articlePatchDateColumns(statusSet bool, status models.ArticleStatus, publishedDateSet bool, publishedDateValue, scheduledDateValue any, currentPublishedAt, lastPublishedAt sql.NullTime, now time.Time) ([]string, []any) {
	if statusSet && status == models.ArticleStatusDraft {
		cols := []string{"pub_date", "scheduled_pub_date"}
		args := []any{nil, nil}
		if currentPublishedAt.Valid {
			cols = append(cols, "last_pub_date")
			args = append(args, formatArticleDate(currentPublishedAt.Time))
		}
		return cols, args
	}
	if publishedDateSet {
		return []string{"pub_date", "scheduled_pub_date"}, []any{publishedDateValue, scheduledDateValue}
	}
	if statusSet && status == models.ArticleStatusPublished {
		cols := []string{"scheduled_pub_date"}
		args := []any{nil}
		if !currentPublishedAt.Valid {
			restored := formatArticleDate(now)
			if lastPublishedAt.Valid {
				restored = formatArticleDate(lastPublishedAt.Time)
			}
			cols = append([]string{"pub_date"}, cols...)
			args = append([]any{restored}, args...)
		}
		return cols, args
	}
	return nil, nil
}

func isValidCanonicalSlug(slug string) bool {
	return db.IsCanonicalSlug(strings.TrimSpace(slug))
}

func listParams(r *http.Request, defaultLimit int) (page, limit, offset int) {
	limit = intParam(r, "limit", defaultLimit)
	if limit <= 0 {
		limit = defaultLimit
	}

	page = intParam(r, "page", 0)
	if page > 0 {
		offset = (page - 1) * limit
	} else {
		offset = intParam(r, "offset", 0)
		if offset < 0 {
			offset = 0
		}
		page = (offset / limit) + 1
	}
	return page, limit, offset
}

// orderCategoriesForSection moves the categories belonging to the section being
// rendered to the front, so the first one is the one that explains why this
// article is in this list.
//
// The card shows a single category as its kicker and takes the first. Without
// this it takes whichever the article happens to list first, which is how the
// Columns block came to label a column "MEN'S LACROSSE": the article is
// ["Men's Lacrosse", "From the Playbook", "Sports"], it is in Columns because
// of From the Playbook, and it announced itself as a sport. Ordering here
// rather than in the card fixes every surface at once, and it is the only place
// that knows which section was asked for.
//
// A stable partition, so the article's own order still decides between two
// categories that are both in the section.
func orderCategoriesForSection(categories []models.CategorySummary, preferSlugs []string) {
	if len(preferSlugs) == 0 || len(categories) < 2 {
		return
	}
	preferred := make(map[string]struct{}, len(preferSlugs))
	for _, slug := range preferSlugs {
		if normalized := strings.ToLower(strings.TrimSpace(slug)); normalized != "" {
			preferred[normalized] = struct{}{}
		}
	}
	sort.SliceStable(categories, func(i, j int) bool {
		_, iPreferred := preferred[strings.ToLower(categories[i].Slug)]
		_, jPreferred := preferred[strings.ToLower(categories[j].Slug)]
		return iPreferred && !jPreferred
	})
}

// categoryPreferenceSlugs is which slugs explain a listing, for ordering each
// article's categories. A subsection stands on its own: on a subsection page
// the subsection is the reason the article is there, not the parent section it
// also carries. Empty when the listing has no section context at all.
func categoryPreferenceSlugs(params ArticleParams) []string {
	if params.Subsection != "" {
		return params.subsectionMatch()
	}
	return params.SectionMatchSlugs
}

// articleListItems converts articles for a listing. preferSlugs is the section
// and subsections the listing was asked for, empty when there is no section
// context (an author page or an unfiltered listing) where no category is
// more relevant than another and the article's own order stands.
func articleListItems(articles []models.Article, excerptWords int, preferSlugs ...string) []models.ArticleListItem {
	items := make([]models.ArticleListItem, 0, len(articles))
	for _, article := range articles {
		categories := make([]models.CategorySummary, 0, len(article.Categories))
		for _, category := range article.Categories {
			name := strings.TrimSpace(category)
			if name == "" {
				continue
			}
			categories = append(categories, models.CategorySummary{Name: name, Slug: db.CategoryLinkSlug(name)})
		}
		orderCategoriesForSection(categories, preferSlugs)

		authors := make([]models.AuthorSummary, 0, len(article.Authors))
		for _, author := range article.Authors {
			authors = append(authors, models.AuthorSummary{ID: author.ID, Name: author.DisplayName, Slug: author.Slug})
		}

		item := models.ArticleListItem{
			Title:                 article.Title,
			ID:                    article.ID,
			Authors:               authors,
			Categories:            categories,
			Excerpt:               truncateWords(article.Excerpt, excerptWords),
			Slug:                  article.Slug,
			Status:                article.Status,
			CommentStatus:         article.CommentStatus,
			FeaturedImage:         article.PhotoURL,
			FeaturedImageVariants: imageVariants.ForURL(article.PhotoURL),
			IsFeatured:            article.IsFeatured,
			BreakingNews:          article.BreakingNews,
		}
		item.PublishedDate = article.PublishedAt
		item.CreationDate = article.CreatedAt
		items = append(items, item)
	}
	return items
}

func paginationResponse(page, limit, offset int, hasMore bool, totalCount int) models.Pagination {
	return models.Pagination{
		Page:       page,
		Limit:      limit,
		Offset:     offset,
		HasMore:    hasMore,
		TotalCount: totalCount,
	}
}

// authorArchiveCondition honours ?archived only for an identified editor.
// /v1/authors is public, and soft-deleted authors are not public information.
func authorArchiveCondition(q url.Values, isEditor bool) string {
	if _, archivedProvided := q["archived"]; archivedProvided && isEditor {
		archivedRaw := strings.ToLower(strings.TrimSpace(q.Get("archived")))
		switch archivedRaw {
		case "", "1", "true", "yes":
			return "a.`archived_at` IS NOT NULL"
		case "0", "false", "no":
			return "a.`archived_at` IS NULL"
		default:
			return "a.`archived_at` IS NOT NULL"
		}
	}
	return "a.`archived_at` IS NULL"
}

func authorIDsFromOverviews(authors []models.AuthorOverview) []int64 {
	ids := make([]int64, 0, len(authors))
	for _, author := range authors {
		ids = append(ids, author.ID)
	}
	return ids
}

func parseAuthorIDs(raw any) ([]int64, error) {
	arr, ok := raw.([]any)
	if !ok {
		return nil, strconv.ErrSyntax
	}

	authorIDs := make([]int64, 0, len(arr))
	for _, item := range arr {
		switch v := item.(type) {
		case float64:
			if v != float64(int64(v)) {
				return nil, strconv.ErrSyntax
			}
			authorIDs = append(authorIDs, int64(v))
		case int64:
			authorIDs = append(authorIDs, v)
		default:
			return nil, strconv.ErrSyntax
		}
	}

	return authorIDs, nil
}

// @Summary List authors
// @Tags authors
// @Produce json
// @Param limit query int false "Max results" default(20)
// @Param offset query int false "Offset"
// @Param article_id query int false "Filter by article ID"
// @Param search query string false "Filter by display name, login, or email (substring match)"
// @Param archived query bool false "When true, return only soft-deleted authors. Ignored for unauthenticated callers."
// @Param sort_by query string false "Sort field (id sorts by creation order)" Enums(display_name,id)
// @Param sort_direction query string false "Sort direction" Enums(asc,desc)
// @Success 200 {object} models.AuthorsResponse
// @Failure 500 {object} models.ErrorResponse
// @Router /v1/authors [get]
func GetAuthors(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		limit := intParam(r, "limit", 20)
		offset := intParam(r, "offset", 0)
		page := intParam(r, "page", 0)
		if page <= 0 {
			page = 1
			if limit > 0 {
				page = (offset / limit) + 1
			}
		}
		articleID := intParam(r, "article_id", 0)
		sortBy := q.Get("sort_by")
		if _, ok := db.AuthorSortByColumn[sortBy]; !ok {
			sortBy = ""
		}

		var conditions []string
		var args []any

		if articleID > 0 {
			conditions = append(conditions, "a.`id` IN (SELECT `author_id` FROM `articles_authors` WHERE `articles_id` = ?)")
			args = append(args, articleID)
		}

		if search := strings.TrimSpace(q.Get("search")); search != "" {
			like := "%" + search + "%"
			conditions = append(conditions, "(a.`display_name` LIKE ? OR a.`login` LIKE ? OR a.`email` LIKE ?)")
			args = append(args, like, like, like)
		}

		_, isEditor := middleware.UserFromContext(r.Context())
		conditions = append(conditions, authorArchiveCondition(q, isEditor))

		countQuery := "SELECT COUNT(*) FROM `authors` a"
		if len(conditions) > 0 {
			countQuery += " WHERE " + strings.Join(conditions, " AND ")
		}
		var totalCount int
		if err := conn.QueryRowContext(r.Context(), countQuery, args...).Scan(&totalCount); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}

		query := "SELECT a.`id`, a.`display_name`, a.`login`, a.`email`, COUNT(aa.`articles_id`) AS `article_count`, a.`archived_at` FROM `authors` a LEFT JOIN `articles_authors` aa ON a.`id` = aa.`author_id`"
		if len(conditions) > 0 {
			query += " WHERE " + strings.Join(conditions, " AND ")
		}
		query += " GROUP BY a.`id`, a.`display_name`, a.`login`, a.`email`, a.`archived_at`"
		if sortBy == "" {
			query += " ORDER BY a.`id` DESC"
		}
		query = db.BuildOrderLimit(query, sortBy, q.Get("sort_direction"), db.AuthorSortByColumn, limit, offset)

		rows, err := conn.QueryContext(r.Context(), query, args...)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer rows.Close()

		authors := make([]models.AuthorOverview, 0)
		for rows.Next() {
			a, err := db.ScanAuthorOverview(rows)
			if err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			authors = append(authors, a)
		}
		if err := rows.Err(); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		hasMore := offset+len(authors) < totalCount
		writeJSON(w, http.StatusOK, models.AuthorsResponse{
			Authors:    authors,
			Pagination: paginationResponse(page, limit, offset, hasMore, totalCount),
		})
	}
}

// @Summary Create an author
// @Tags authors
// @Accept json
// @Param body body models.AuthorInput true "Author"
// @Success 201
// @Failure 400 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Security BearerAuth
// @Router /v1/authors [post]
func PostAuthors(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body models.AuthorInput
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		slug := strings.TrimSpace(body.Slug)
		if slug == "" {
			writeError(w, http.StatusBadRequest, "slug is required")
			return
		}
		if !isValidCanonicalSlug(slug) {
			writeError(w, http.StatusBadRequest, "slug must be canonical")
			return
		}
		_, err := db.Insert(r.Context(), conn, "authors",
			[]string{"display_name", "first_name", "last_name", "email", "login"},
			body.DisplayName, body.FirstName, body.LastName, body.Email, slug,
		)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		activity.LogRequest(r, "author_created", body.DisplayName, "slug", slug)
		w.WriteHeader(http.StatusCreated)
	}
}

// @Summary Get an author by slug
// @Tags authors
// @Produce json
// @Param slug path string true "Author slug"
// @Success 200 {object} models.Author
// @Failure 400 {object} models.ErrorResponse
// @Failure 404 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Router /v1/authors/{slug} [get]
func GetAuthor(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := strings.TrimSpace(r.PathValue("slug"))
		if !isValidCanonicalSlug(slug) {
			writeError(w, http.StatusBadRequest, "slug must be canonical")
			return
		}
		rows, err := db.Select(r.Context(), conn, "authors", db.AuthorColumns, "`login` = ? AND `archived_at` IS NULL", slug)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer rows.Close()
		if !rows.Next() {
			writeError(w, http.StatusNotFound, "author not found")
			return
		}
		a, err := db.ScanAuthor(rows)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, a)
	}
}

// @Summary Replace an author
// @Tags authors
// @Accept json
// @Param slug path string true "Author slug"
// @Param body body models.AuthorInput true "Author"
// @Success 204
// @Failure 400 {object} models.ErrorResponse
// @Failure 404 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Security BearerAuth
// @Router /v1/authors/{slug} [put]
func PutAuthor(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := strings.TrimSpace(r.PathValue("slug"))
		if !isValidCanonicalSlug(slug) {
			writeError(w, http.StatusBadRequest, "slug must be canonical")
			return
		}
		var body models.AuthorInput
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		nextSlug := slug
		if body.Slug != "" {
			nextSlug = strings.TrimSpace(body.Slug)
			if !isValidCanonicalSlug(nextSlug) {
				writeError(w, http.StatusBadRequest, "slug must be canonical")
				return
			}
		}
		result, err := db.Update(r.Context(), conn, "authors",
			[]string{"display_name", "first_name", "last_name", "email", "login"},
			"`login` = ? AND `archived_at` IS NULL",
			body.DisplayName, body.FirstName, body.LastName, body.Email, nextSlug, slug,
		)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		rowsAffected, err := result.RowsAffected()
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if rowsAffected == 0 {
			writeError(w, http.StatusNotFound, "author not found")
			return
		}
		purgeAuthorPages(conn, slug, nextSlug)
		activity.LogRequest(r, "author_updated", body.DisplayName, "old_slug", slug, "new_slug", nextSlug)
		w.WriteHeader(http.StatusNoContent)
	}
}

// @Summary Partially update an author
// @Tags authors
// @Accept json
// @Param slug path string true "Author slug"
// @Param body body models.AuthorPatch true "Fields to update"
// @Success 204
// @Failure 400 {object} models.ErrorResponse
// @Failure 404 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Security BearerAuth
// @Router /v1/authors/{slug} [patch]
func PatchAuthor(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := strings.TrimSpace(r.PathValue("slug"))
		if !isValidCanonicalSlug(slug) {
			writeError(w, http.StatusBadRequest, "slug must be canonical")
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		var setCols []string
		var setArgs []any
		for _, col := range []string{"display_name", "first_name", "last_name", "email"} {
			if v, ok := body[col]; ok {
				setCols = append(setCols, col)
				setArgs = append(setArgs, v)
			}
		}
		if v, ok := body["slug"]; ok {
			rawSlug, ok := v.(string)
			if !ok {
				writeError(w, http.StatusBadRequest, "slug must be a string")
				return
			}
			trimmed := strings.TrimSpace(rawSlug)
			if !isValidCanonicalSlug(trimmed) {
				writeError(w, http.StatusBadRequest, "slug must be canonical")
				return
			}
			setCols = append(setCols, "login")
			setArgs = append(setArgs, trimmed)
		}
		if len(setCols) == 0 {
			writeError(w, http.StatusBadRequest, "no valid fields to update")
			return
		}
		result, err := db.Update(r.Context(), conn, "authors", setCols, "`login` = ? AND `archived_at` IS NULL", append(setArgs, slug)...)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		rowsAffected, err := result.RowsAffected()
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if rowsAffected == 0 {
			writeError(w, http.StatusNotFound, "author not found")
			return
		}
		target := slug
		if rawSlug, ok := body["slug"].(string); ok && strings.TrimSpace(rawSlug) != "" {
			target = strings.TrimSpace(rawSlug)
		}
		// target is the slug the row has now; it is overwritten with the
		// display name below only for the activity log.
		purgeAuthorPages(conn, slug, target)
		if displayName, ok := body["display_name"].(string); ok && strings.TrimSpace(displayName) != "" {
			target = strings.TrimSpace(displayName)
		}
		activity.LogRequest(r, "author_updated", target, "slug", slug)
		w.WriteHeader(http.StatusNoContent)
	}
}

// @Summary Delete an author
// @Tags authors
// @Param slug path string true "Author slug"
// @Success 204
// @Failure 400 {object} models.ErrorResponse
// @Failure 404 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Security BearerAuth
// @Router /v1/authors/{slug} [delete]
func DeleteAuthor(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := strings.TrimSpace(r.PathValue("slug"))
		if !isValidCanonicalSlug(slug) {
			writeError(w, http.StatusBadRequest, "slug must be canonical")
			return
		}
		result, err := conn.ExecContext(r.Context(), "UPDATE `authors` SET `archived_at` = NOW() WHERE `login` = ? AND `archived_at` IS NULL", slug)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		rowsAffected, err := result.RowsAffected()
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if rowsAffected == 0 {
			writeError(w, http.StatusNotFound, "author not found")
			return
		}
		purgeAuthorPages(conn, slug)
		activity.LogRequest(r, "author_deleted", slug)
		w.WriteHeader(http.StatusNoContent)
	}
}

// @Summary Restore an archived author
// @Tags authors
// @Param slug path string true "Author slug"
// @Success 204
// @Failure 400 {object} models.ErrorResponse
// @Failure 404 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Security BearerAuth
// @Router /v1/authors/{slug}/restore [patch]
func RestoreAuthor(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := strings.TrimSpace(r.PathValue("slug"))
		if !isValidCanonicalSlug(slug) {
			writeError(w, http.StatusBadRequest, "slug must be canonical")
			return
		}
		result, err := conn.ExecContext(r.Context(), "UPDATE `authors` SET `archived_at` = NULL WHERE `login` = ? AND `archived_at` IS NOT NULL", slug)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		rowsAffected, err := result.RowsAffected()
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if rowsAffected == 0 {
			writeError(w, http.StatusNotFound, "author not found")
			return
		}
		purgeAuthorPages(conn, slug)
		activity.LogRequest(r, "author_restored", slug)
		w.WriteHeader(http.StatusNoContent)
	}
}

// @Summary List articles by author
// @Tags authors
// @Produce json
// @Param slug path string true "Author slug"
// @Param page query int false "Page number"
// @Param limit query int false "Max results" default(20)
// @Param offset query int false "Offset"
// @Param excerpt_words query int false "Max words in excerpt" default(50)
// @Param section_slug query string false "Filter by section"
// @Param subsection_slug query string false "Filter by subsection"
// @Success 200 {object} models.AuthorArticlesResponse
// @Failure 400 {object} models.ErrorResponse
// @Failure 404 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Router /v1/authors/{slug}/articles [get]
func GetAuthorArticles(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("slug")
		if !isValidCanonicalSlug(slug) {
			writeError(w, http.StatusBadRequest, "slug must be canonical")
			return
		}

		authorRows, err := db.Select(r.Context(), conn, "authors", db.AuthorColumns, "`login` = ? AND `archived_at` IS NULL", slug)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer authorRows.Close()
		if !authorRows.Next() {
			writeError(w, http.StatusNotFound, "author not found")
			return
		}
		author, err := db.ScanAuthor(authorRows)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}

		params, err := normalizeAndValidateArticleParams(r.Context(), conn, ArticleParams{
			AuthorSlug: slug,
			Section:    r.URL.Query().Get("section_slug"),
			Subsection: r.URL.Query().Get("subsection_slug"),
		})
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}

		page, limit, offset := listParams(r, 20)
		excerptWords := excerptWordLimit(r, 50)
		totalCount, err := countArticles(r, conn, params)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		rows, err := queryArticles(r, conn, params, limit+1, offset)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer rows.Close()
		articles, err := db.CollectArticles(rows)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if err := db.PopulateArticleAuthors(r.Context(), conn, articles); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		hasMore := len(articles) > limit
		if hasMore {
			articles = articles[:limit]
		}

		setPublicReadCache(w, r)
		writeJSON(w, http.StatusOK, models.AuthorArticlesResponse{
			Author: models.AuthorArticlesAuthor{
				ID:          author.ID,
				Slug:        author.Slug,
				DisplayName: author.DisplayName,
			},
			Articles:   articleListItems(articles, excerptWords),
			Pagination: paginationResponse(page, limit, offset, hasMore, totalCount),
		})
	}
}

// @Summary List articles
// @Tags articles
// @Produce json
// @Param page query int false "Page number"
// @Param limit query int false "Max results" default(20)
// @Param offset query int false "Offset"
// @Param excerpt_words query int false "Max words in excerpt" default(50)
// @Param author_slug query string false "Filter by author slug"
// @Param author query string false "Filter by author display name or slug (partial match)"
// @Param section_slug query string false "Filter by section slug"
// @Param subsection_slug query string false "Filter by subsection slug"
// @Param status query string false "Filter by status. Ignored for unauthenticated callers, who always get published only." Enums(draft,published)
// @Param archived query bool false "When true, return only soft-deleted articles. Ignored for unauthenticated callers."
// @Param title query string false "Filter by title (partial match)"
// @Param slug query string false "Filter by slug (partial match)"
// @Param breaking query bool false "When true, return only articles flagged as breaking news. Any other value does not filter."
// @Param featured query bool false "When true, return only featured (pinned) articles. Any other value does not filter."
// @Param sort_by query string false "Sort field" Enums(title,slug,creation_date,published_date,status,comment_status)
// @Param sort_direction query string false "Sort direction" Enums(asc,desc)
// @Success 200 {object} models.ArticlesResponse
// @Failure 400 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Router /v1/articles [get]
func GetArticles(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		params, err := normalizeAndValidateArticleParams(r.Context(), conn, ArticleParams{
			AuthorSlug:   r.URL.Query().Get("author_slug"),
			AuthorSearch: r.URL.Query().Get("author"),
			Section:      r.URL.Query().Get("section_slug"),
			Subsection:   r.URL.Query().Get("subsection_slug"),
		})
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		page, limit, offset := listParams(r, 20)
		excerptWords := excerptWordLimit(r, 50)
		totalCount, err := countArticles(r, conn, params)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		rows, err := queryArticles(r, conn, params, limit+1, offset)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer rows.Close()
		articles, err := db.CollectArticles(rows)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if err := db.PopulateArticleAuthors(r.Context(), conn, articles); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		hasMore := len(articles) > limit
		if hasMore {
			articles = articles[:limit]
		}

		setPublicReadCache(w, r)
		writeJSON(w, http.StatusOK, models.ArticlesResponse{
			Articles:   articleListItems(articles, excerptWords, categoryPreferenceSlugs(params)...),
			Pagination: paginationResponse(page, limit, offset, hasMore, totalCount),
		})
	}
}

// @Summary List articles by section
// @Tags articles
// @Produce json
// @Param section_slug path string true "Section slug"
// @Param page query int false "Page number"
// @Param limit query int false "Max results" default(20)
// @Param offset query int false "Offset"
// @Param excerpt_words query int false "Max words in excerpt" default(50)
// @Success 200 {object} models.SectionArticlesResponse
// @Failure 400 {object} models.ErrorResponse
// @Failure 404 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Router /v1/sections/{section_slug}/articles [get]
func GetSectionArticles(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		params, err := normalizeAndValidateArticleParams(r.Context(), conn, ArticleParams{
			AuthorSlug: r.URL.Query().Get("author_slug"),
			Section:    r.PathValue("section_slug"),
			Subsection: r.URL.Query().Get("subsection_slug"),
		})
		if err != nil {
			writeError(w, articleParamsStatus(err, errSectionNotFound), err.Error())
			return
		}
		page, limit, offset := listParams(r, 20)
		excerptWords := excerptWordLimit(r, 50)
		totalCount, err := countArticles(r, conn, params)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		rows, err := queryArticles(r, conn, params, limit+1, offset)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer rows.Close()
		articles, err := db.CollectArticles(rows)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if err := db.PopulateArticleAuthors(r.Context(), conn, articles); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		hasMore := len(articles) > limit
		if hasMore {
			articles = articles[:limit]
		}

		sectionCanonicalTitle, err := canonicalTitleForTaxonomy(r.Context(), conn, "section", params.Section)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		subsections, err := visibleSubsectionsOf(r.Context(), conn, params.Section)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}

		setPublicReadCache(w, r)
		writeJSON(w, http.StatusOK, models.SectionArticlesResponse{
			Section: models.TaxonomySummary{
				Slug:           params.Section,
				Name:           sectionCanonicalTitle,
				CanonicalTitle: sectionCanonicalTitle,
			},
			Subsections: subsections,
			Articles:    articleListItems(articles, excerptWords, categoryPreferenceSlugs(params)...),
			Pagination:  paginationResponse(page, limit, offset, hasMore, totalCount),
		})
	}
}

// @Summary List articles by subsection
// @Tags articles
// @Produce json
// @Param subsection_slug path string true "Subsection slug"
// @Param section_slug query string false "Parent section slug"
// @Param page query int false "Page number"
// @Param limit query int false "Max results" default(20)
// @Param offset query int false "Offset"
// @Param excerpt_words query int false "Max words in excerpt" default(50)
// @Success 200 {object} models.SubsectionArticlesResponse
// @Failure 400 {object} models.ErrorResponse
// @Failure 404 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Router /v1/subsections/{subsection_slug}/articles [get]
func GetSubsectionArticles(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		params, err := normalizeAndValidateArticleParams(r.Context(), conn, ArticleParams{
			AuthorSlug: r.URL.Query().Get("author_slug"),
			Section:    r.URL.Query().Get("section_slug"),
			Subsection: r.PathValue("subsection_slug"),
		})
		if err != nil {
			writeError(w, articleParamsStatus(err, errSubsectionNotFound), err.Error())
			return
		}
		page, limit, offset := listParams(r, 20)
		excerptWords := excerptWordLimit(r, 50)
		totalCount, err := countArticles(r, conn, params)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		rows, err := queryArticles(r, conn, params, limit+1, offset)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer rows.Close()
		articles, err := db.CollectArticles(rows)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if err := db.PopulateArticleAuthors(r.Context(), conn, articles); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		hasMore := len(articles) > limit
		if hasMore {
			articles = articles[:limit]
		}

		sectionCanonicalTitle, err := canonicalTitleForTaxonomy(r.Context(), conn, "section", params.Section)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		subsectionCanonicalTitle, err := canonicalTitleForTaxonomy(r.Context(), conn, "subsection", params.Subsection)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		children, err := visibleSubsectionsOf(r.Context(), conn, params.Subsection)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}

		setPublicReadCache(w, r)
		writeJSON(w, http.StatusOK, models.SubsectionArticlesResponse{
			Section: models.TaxonomySummary{
				Slug:           params.Section,
				Name:           sectionCanonicalTitle,
				CanonicalTitle: sectionCanonicalTitle,
			},
			Subsection: models.TaxonomySummary{
				Slug:           params.Subsection,
				Name:           subsectionCanonicalTitle,
				CanonicalTitle: subsectionCanonicalTitle,
			},
			Subsections: children,
			Articles:    articleListItems(articles, excerptWords, categoryPreferenceSlugs(params)...),
			Pagination:  paginationResponse(page, limit, offset, hasMore, totalCount),
		})
	}
}

type ArticleParams struct {
	AuthorSlug   string
	AuthorSearch string
	Section      string
	Subsection   string
	// SectionMatchSlugs is the section plus every subsection below it, resolved
	// during validation because the filter builder has no database handle. A
	// section with no matching category of its own is still populated by its
	// children.
	SectionMatchSlugs []string
	// SubsectionMatchSlugs is the same for a subsection that has children of its
	// own. Food is a container in exactly the way a section can be: its articles
	// are filed under Beer Reviews and Restaurant Reviews, so matching "food"
	// alone renders its page empty. Holds just the subsection itself for a leaf.
	SubsectionMatchSlugs []string
}

// subsectionMatch is the slug set a subsection listing filters on, falling back
// to the subsection itself when nothing resolved it.
//
// The fallback is not cosmetic. An empty slug list makes
// appendCategorySlugCondition add no condition at all, so a filter that failed
// to resolve would not narrow the listing: it would return every article on
// the site under a subsection's name. Callers that build ArticleParams without
// going through normalizeAndValidateArticleParams reach exactly that state.
func (p ArticleParams) subsectionMatch() []string {
	if len(p.SubsectionMatchSlugs) > 0 {
		return p.SubsectionMatchSlugs
	}
	if strings.TrimSpace(p.Subsection) == "" {
		return nil
	}
	return []string{p.Subsection}
}

func queryArticles(r *http.Request, conn *sql.DB, params ArticleParams, limit, offset int) (*sql.Rows, error) {
	q := r.URL.Query()
	conditions, args := articleQueryFilters(r, params)
	query := "SELECT " + db.ArticleSummarySelectList + " FROM `articles`"
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	sortBy := q.Get("sort_by")
	if sortBy == "" {
		query += defaultArticleOrderBy(r)
	}
	if clause := articleOrderByClause(r, sortBy, q.Get("sort_direction")); clause != "" {
		// Editor date sort is handled here; hand BuildOrderLimit an empty sort_by
		// so it only appends LIMIT/OFFSET and can't emit a second ORDER BY.
		query += clause
		sortBy = ""
	}
	query = db.BuildOrderLimit(query, sortBy, q.Get("sort_direction"), db.ArticleSortByColumn, limit, offset)

	return conn.QueryContext(r.Context(), query, args...)
}

// defaultArticleOrderBy is the ORDER BY for a listing that asked for no
// particular sort, which is every public read: the homepage blocks, the section
// pages and an unadorned /v1/articles.
//
// Public callers get newest-published-first. Ordering on `id` made placement
// depend on insert order instead, so an article drafted before an ETL reseed --
// which loads the legacy archive at ids far above anything the CMS has issued --
// sorted below ten thousand archive rows and never reached the homepage despite
// being published that morning. `id` stays on as the tiebreak, because a whole
// issue is published on one timestamp and needs a stable order within it.
//
// Editors keep `id` DESC. Their listing includes drafts, whose `pub_date` is
// NULL and would sort to the very end, burying a new draft on the last page of
// a 10k-article list, the same reason articleOrderByClause exists for their
// explicit date sorts.
func defaultArticleOrderBy(r *http.Request) string {
	if _, isEditor := middleware.UserFromContext(r.Context()); isEditor {
		return " ORDER BY `id` DESC"
	}
	return " ORDER BY `pub_date` DESC, `id` DESC"
}

// articleOrderByClause returns the editor-only ORDER BY for date sorts, or ""
// to let BuildOrderLimit handle it. Sorting the CMS listing on `pub_date` puts
// drafts (NULL pub_date) at the very end, so a new draft lands on the last page
// of a 9k-article list instead of at the top. Editors sort on the date the row
// actually has — published date, else creation date — which interleaves drafts
// with published articles.
func articleOrderByClause(r *http.Request, sortBy, sortDir string) string {
	if _, isEditor := middleware.UserFromContext(r.Context()); !isEditor {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(sortBy)) {
	case string(models.ArticleSortByPublishedAt), string(models.ArticleSortByCreatedAt):
	default:
		return ""
	}

	dir := "ASC"
	if strings.EqualFold(strings.TrimSpace(sortDir), string(models.SortDirectionDescending)) {
		dir = "DESC"
	}
	return " ORDER BY COALESCE(`pub_date`, `creation_date`) " + dir + ", `id` " + dir
}

func countArticles(r *http.Request, conn *sql.DB, params ArticleParams) (int, error) {
	conditions, args := articleQueryFilters(r, params)
	query := "SELECT COUNT(*) FROM `articles`"
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}

	var totalCount int
	if err := conn.QueryRowContext(r.Context(), query, args...).Scan(&totalCount); err != nil {
		return 0, err
	}
	return totalCount, nil
}

func articleQueryFilters(r *http.Request, params ArticleParams) ([]string, []any) {
	q := r.URL.Query()
	var conditions []string
	var args []any

	_, isEditor := middleware.UserFromContext(r.Context())

	// Exclude media/import artifacts that have neither authors nor categories.
	// A brand-new CMS draft looks exactly like one of those until an author or a
	// category is attached, so editors keep unpublished rows regardless — without
	// the exemption a draft is invisible in the CMS listing until it is filed.
	//
	// Kept as a predicate over the columns rather than over the derived
	// article_categories / articles_authors indexes. Rewriting it as two EXISTS
	// was measured: it saves 3.8ms on the paging COUNT and costs 0.1ms on the
	// listing itself, and in exchange the definition of "filed" would move from
	// the columns to two indexes that agree with them by data rather than by
	// construction. Four milliseconds does not buy that: the failure mode is
	// articles silently vanishing from every listing while still resolving by
	// direct link.
	artifactFilter := "((TRIM(COALESCE(`authors`, '')) <> '' AND TRIM(`authors`) <> '[]') OR (TRIM(COALESCE(`categories`, '')) <> '' AND TRIM(`categories`) <> '[]'))"
	if isEditor {
		artifactFilter = "(" + artifactFilter + " OR `pub_date` IS NULL)"
	}
	conditions = append(conditions, artifactFilter)

	// /v1/articles is public, so an anonymous caller is pinned to the published,
	// non-archived view and the `archived`/`status` query params are ignored for
	// them. Without this, anyone could enumerate unpublished drafts
	// (?status=draft) or soft-deleted articles (?archived=true) — the listing is
	// excerpt-only, but unpublished headlines still must not leak. Editors are
	// identified by OptionalAuth on the route and keep the full filter set.
	if !isEditor {
		conditions = append(conditions, "`pub_date` IS NOT NULL", "`pub_date` <= UTC_TIMESTAMP()", "`archived_at` IS NULL")
	} else if _, archivedProvided := q["archived"]; archivedProvided {
		archivedRaw := strings.ToLower(strings.TrimSpace(q.Get("archived")))
		switch archivedRaw {
		case "", "1", "true", "yes":
			conditions = append(conditions, "`archived_at` IS NOT NULL")
		case "0", "false", "no":
			conditions = append(conditions, "`archived_at` IS NULL")
		default:
			conditions = append(conditions, "`archived_at` IS NOT NULL")
		}
	} else {
		conditions = append(conditions, "`archived_at` IS NULL")
	}

	if params.AuthorSlug != "" {
		conditions = append(conditions, "`id` IN (SELECT aa.`articles_id` FROM `articles_authors` aa JOIN `authors` au ON au.`id` = aa.`author_id` WHERE au.`login` = ? AND au.`archived_at` IS NULL)")
		args = append(args, params.AuthorSlug)
	} else if params.AuthorSearch != "" {
		like := "%" + strings.ToLower(params.AuthorSearch) + "%"
		conditions = append(conditions, "`id` IN (SELECT aa.`articles_id` FROM `articles_authors` aa JOIN `authors` au ON au.`id` = aa.`author_id` WHERE au.`archived_at` IS NULL AND (LOWER(au.`display_name`) LIKE ? OR LOWER(au.`login`) LIKE ?))")
		args = append(args, like, like)
	}

	// A subsection stands on its own: ANDing it with its parent returns the
	// intersection, which is empty whenever the parent slug is not itself a
	// real category. That is how /special-editions/welcome-week served 0
	// articles while 30 were filed under "Welcome Week".
	if params.Subsection != "" {
		appendCategorySlugCondition(&conditions, &args, params.subsectionMatch()...)
	} else if params.Section != "" {
		appendCategorySlugCondition(&conditions, &args, params.SectionMatchSlugs...)
	}

	if status := strings.TrimSpace(q.Get("status")); status != "" && isEditor {
		switch strings.ToLower(status) {
		case string(models.ArticleStatusDraft):
			conditions = append(conditions, "`pub_date` IS NULL", "`scheduled_pub_date` IS NULL")
		case string(models.ArticleStatusScheduled):
			conditions = append(conditions, "`pub_date` IS NULL", "`scheduled_pub_date` IS NOT NULL")
		case string(models.ArticleStatusPublished):
			conditions = append(conditions, "`pub_date` IS NOT NULL")
		}
	}

	// Oldest-first on pub_date would otherwise lead with the NULL block. Editors
	// sort on COALESCE(pub_date, creation_date) (see articleOrderByClause), so
	// their drafts are already placed by date and must not be filtered out here.
	if !isEditor &&
		strings.EqualFold(strings.TrimSpace(q.Get("sort_by")), string(models.ArticleSortByPublishedAt)) &&
		strings.EqualFold(strings.TrimSpace(q.Get("sort_direction")), string(models.SortDirectionAscending)) {
		conditions = append(conditions, "`pub_date` IS NOT NULL")
	}

	if title := strings.TrimSpace(q.Get("title")); title != "" {
		conditions = append(conditions, "`title` LIKE ?")
		args = append(args, "%"+title+"%")
	}

	if articleType := strings.TrimSpace(q.Get("type")); articleType != "" {
		appendArticleTypeCondition(&conditions, &args, articleType)
	}
	if excludedType := strings.TrimSpace(q.Get("exclude_type")); excludedType != "" {
		appendArticleTypeCondition(&conditions, &args, excludedType, true)
	}

	if pub_date := db.ParsePublishedAt(q.Get("published_date")); pub_date != nil {
		conditions = append(conditions, "`pub_date` >= ?")
		args = append(args, pub_date.UTC().Format("2006-01-02 15:04:05"))
	}

	if creation_date := db.ParsePublishedAt(q.Get("creation_date")); creation_date != nil {
		conditions = append(conditions, "`creation_date` >= ?")
		args = append(args, creation_date.UTC().Format("2006-01-02 15:04:05"))
	}

	if slug := strings.TrimSpace(q.Get("slug")); slug != "" {
		conditions = append(conditions, "`slug` LIKE ?")
		args = append(args, "%"+slug+"%")
	}

	// Both flags narrow to the articles that carry them. `priority` is the
	// featured/pinned column; is_featured is the name it goes by over the wire,
	// and GetFeaturedArticles reads the same one.
	if flagFilterOn(q, "breaking") {
		conditions = append(conditions, "`breaking_news` = 1")
	}
	if flagFilterOn(q, "featured") {
		conditions = append(conditions, "`priority` = 1")
	}

	return conditions, args
}

// flagFilterOn reports whether a flag filter is switched on. Absent, false and
// unparseable all mean "do not filter", which is the whole of the contract: the
// parameter is a switch, and a switch cannot ask for the unflagged half.
//
// `= 1` rather than a truthiness test because both columns are nullable, and
// NULL is what the WordPress archive holds -- it must read as unflagged, not as
// unknown.
func flagFilterOn(q url.Values, key string) bool {
	if _, provided := q[key]; !provided {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(q.Get(key))) {
	// Bare ?breaking is the HTML-form spelling of true.
	case "", "1", "true", "yes":
		return true
	default:
		return false
	}
}

// appendCategorySlugCondition narrows to articles filed under any of the given
// slugs. Patterns come from db.CategoryMatchPatterns so the listing and the
// taxonomy counts can never drift apart.
func appendCategorySlugCondition(conditions *[]string, args *[]any, slugs ...string) {
	condition, condArgs := db.TaxonomyCountCondition(slugs)
	if condition == "" {
		return
	}
	*conditions = append(*conditions, condition)
	*args = append(*args, condArgs...)
}

func appendArticleTypeCondition(conditions *[]string, args *[]any, rawType string, negate ...bool) {
	normalized := strings.ToLower(strings.TrimSpace(rawType))
	if normalized == "" {
		return
	}

	patterns := make([]string, 0, 4)
	addPattern := func(value string) {
		if strings.TrimSpace(value) == "" {
			return
		}
		for _, existing := range patterns {
			if existing == value {
				return
			}
		}
		patterns = append(patterns, value)
	}

	addPattern("%" + normalized + "%")
	addPattern("%" + strings.ReplaceAll(normalized, "-", " ") + "%")
	addPattern("%" + strings.ReplaceAll(normalized, "_", " ") + "%")

	clauseParts := make([]string, 0, len(patterns)*3)
	for _, pattern := range patterns {
		clauseParts = append(clauseParts, "LOWER(`categories`) LIKE ?")
		*args = append(*args, pattern)
		clauseParts = append(clauseParts, "LOWER(`tags`) LIKE ?")
		*args = append(*args, pattern)
		clauseParts = append(clauseParts, "LOWER(COALESCE(`metadata`, '')) LIKE ?")
		*args = append(*args, pattern)
	}

	clause := "(" + strings.Join(clauseParts, " OR ") + ")"
	if len(negate) > 0 && negate[0] {
		clause = "NOT " + clause
	}
	*conditions = append(*conditions, clause)
}

// @Summary Search articles
// @Tags articles
// @Produce json
// @Param q query string true "Search term"
// @Param limit query int false "Max results" default(20)
// @Param offset query int false "Offset"
// @Success 200 {array} models.ArticleListItem
// @Failure 500 {object} models.ErrorResponse
// @Router /v1/search [get]
// QueryEmbedder turns a search query into a vector. It is an interface, and a
// nil one is valid: a deployment without the embedding sidecar serves lexical
// search through the same handler.
type QueryEmbedder interface {
	EmbedQuery(ctx context.Context, query string) ([]float32, error)
}

func GetSearch(conn *sql.DB, embedder QueryEmbedder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		if q == "" {
			writeJSON(w, http.StatusOK, []any{})
			return
		}

		limit := intParam(r, "limit", 20)
		offset := intParam(r, "offset", 0)

		// The sidecar is on the request path here, so its failures must not be.
		// A timeout, a cold model, or no sidecar at all costs the semantic half of
		// the ranking; it never costs the reader their results.
		var queryVector []float32
		if embedder != nil {
			vector, err := embedder.EmbedQuery(r.Context(), q)
			if err != nil {
				slog.WarnContext(r.Context(), "query embedding unavailable; serving lexical search", "error", err)
			} else {
				queryVector = vector
			}
		}

		articles, err := db.SearchArticlesHybrid(r.Context(), conn, q, queryVector, limit, offset)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if err := db.PopulateArticleAuthors(r.Context(), conn, articles); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}

		resp := make([]models.ArticleListItem, 0, len(articles))
		for _, article := range articles {
			categories := make([]models.CategorySummary, 0, len(article.Categories))
			for _, category := range article.Categories {
				name := strings.TrimSpace(category)
				if name == "" {
					continue
				}
				categories = append(categories, models.CategorySummary{Name: name, Slug: db.CategoryLinkSlug(name)})
			}

			authors := make([]models.AuthorSummary, 0, len(article.Authors))
			for _, author := range article.Authors {
				authors = append(authors, models.AuthorSummary{ID: author.ID, Name: author.DisplayName, Slug: author.Slug})
			}

			item := models.ArticleListItem{
				Title:                 article.Title,
				ID:                    article.ID,
				Authors:               authors,
				Categories:            categories,
				Excerpt:               article.Excerpt,
				Slug:                  article.Slug,
				Status:                article.Status,
				CommentStatus:         article.CommentStatus,
				FeaturedImage:         article.PhotoURL,
				FeaturedImageVariants: imageVariants.ForURL(article.PhotoURL),
				IsFeatured:            article.IsFeatured,
				BreakingNews:          article.BreakingNews,
			}
			item.PublishedDate = article.PublishedAt
			resp = append(resp, item)
		}

		writeJSON(w, http.StatusOK, resp)
	}
}

// scanOneArticle reads the first row of a single-article query and releases the
// connection before returning, so the caller is free to make its follow-up
// queries. It takes the (rows, err) pair straight from the query call.
func scanOneArticle(rows *sql.Rows, queryErr error) (models.Article, bool, error) {
	if queryErr != nil {
		return models.Article{}, false, queryErr
	}
	defer rows.Close()
	if !rows.Next() {
		return models.Article{}, false, rows.Err()
	}
	a, err := db.ScanArticle(rows)
	if err != nil {
		return models.Article{}, false, err
	}
	return a, true, rows.Close()
}

// articleDetailCondition builds the WHERE clause for a single-article lookup.
// The endpoint is public and returns the FULL article body, so an anonymous
// caller is restricted to live content: knowing or guessing a slug must not
// hand out an unpublished draft or a soft-deleted article. A miss falls through
// to the same 404 as a nonexistent slug, so the response never reveals that the
// article exists. Editors are identified by OptionalAuth on the route and still
// see everything.
//
// The ORDER BY is not decoration. Slugs are not unique, so without it a slug
// carried by two published articles answers with whichever row the scan reached
// first, which can differ between two requests for the same URL, and puts
// whichever one won into a shared cache. Lowest id is the same rule the editor
// paths resolve by, so the public page and the editor agree on which article a
// duplicated slug means.
func articleDetailCondition(r *http.Request) string {
	if _, isEditor := middleware.UserFromContext(r.Context()); isEditor {
		return "`slug` = ? ORDER BY `id` LIMIT 1"
	}
	return "`slug` = ? AND `pub_date` IS NOT NULL AND `pub_date` <= UTC_TIMESTAMP() AND `archived_at` IS NULL ORDER BY `id` LIMIT 1"
}

// @Summary Get an article by slug
// @Description Public. Unauthenticated callers only see published, non-archived articles; anything else answers 404, the same as an unknown slug. An authenticated editor sees drafts and archived articles too.
// @Tags articles
// @Produce json
// @Param slug path string true "Article slug"
// @Success 200 {object} models.ArticleDetailResponse
// @Failure 400 {object} models.ErrorResponse
// @Failure 404 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Router /v1/articles/{slug} [get]
func GetArticle(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		target, err := articleTargetFromRequest(r)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		// This endpoint is public and returns the FULL article body, so an
		// anonymous caller is restricted to live content: knowing or guessing a
		// slug must not hand out an unpublished draft or a soft-deleted article.
		// The miss falls through to the same 404 as a nonexistent slug, so the
		// response does not reveal that the article exists at all. Editors are
		// identified by OptionalAuth on the route and still see everything.
		where := articleDetailCondition(r)
		args := []any{target.slug}
		if _, isEditor := middleware.UserFromContext(r.Context()); isEditor {
			// Resolve even without an ?id=: an editor who followed a legacy
			// /articles/:slug link must load the row a later save will write,
			// and "whichever duplicate the scan reached first" is not that row.
			target, err = resolveArticleTarget(r.Context(), conn, target, false)
			if err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			if target.hasID {
				where, args = target.articleWhere()
				where += " LIMIT 1"
			}
		}
		// Scanned and closed in one step, before anything else queries. An open
		// *sql.Rows holds its pooled connection, and the author lookup below
		// wants a second one. A handler that kept both would be waiting on a
		// pool it is itself holding, which stalls outright once the pool is the
		// single connection the integration tests use.
		a, found, err := scanOneArticle(db.Select(r.Context(), conn, "articles", db.ArticleColumns, where, args...))
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !found {
			writeError(w, http.StatusNotFound, "article not found")
			return
		}
		articles := []models.Article{a}
		if err := db.PopulateArticleAuthors(r.Context(), conn, articles); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		a = articles[0]

		relatedArticles, err := db.GetRelatedArticlesBySlug(r.Context(), conn, a.Slug, 3)
		if err != nil {
			if !db.IsVectorSearchUnavailableError(err) {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			relatedArticles = []models.Article{}
		}

		related := make([]models.ArticleListItem, 0, len(relatedArticles))
		for _, relatedArticle := range relatedArticles {
			relatedCategories := make([]models.CategorySummary, 0, len(relatedArticle.Categories))
			for _, category := range relatedArticle.Categories {
				name := strings.TrimSpace(category)
				if name == "" {
					continue
				}
				relatedCategories = append(relatedCategories, models.CategorySummary{Name: name, Slug: db.CategoryLinkSlug(name)})
			}

			relatedAuthors := make([]models.AuthorSummary, 0, len(relatedArticle.Authors))
			for _, author := range relatedArticle.Authors {
				relatedAuthors = append(relatedAuthors, models.AuthorSummary{ID: author.ID, Name: author.DisplayName, Slug: author.Slug})
			}

			relatedItem := models.ArticleListItem{
				Title:                 relatedArticle.Title,
				ID:                    relatedArticle.ID,
				Authors:               relatedAuthors,
				Categories:            relatedCategories,
				Excerpt:               relatedArticle.Excerpt,
				Slug:                  relatedArticle.Slug,
				Status:                relatedArticle.Status,
				CommentStatus:         relatedArticle.CommentStatus,
				FeaturedImage:         relatedArticle.PhotoURL,
				FeaturedImageVariants: imageVariants.ForURL(relatedArticle.PhotoURL),
				IsFeatured:            relatedArticle.IsFeatured,
				BreakingNews:          relatedArticle.BreakingNews,
			}
			relatedItem.PublishedDate = relatedArticle.PublishedAt
			related = append(related, relatedItem)
		}

		resp := articleDetail(a)
		resp.Related = related

		setPublicReadCache(w, r)
		writeJSON(w, http.StatusOK, resp)
	}
}

// articleDetail is the public site's view of one article, without the related
// row. GetArticle and the editor preview (GetArticlePreview) both answer
// through it, so a preview is the same JSON the live page will be rendered
// from: anything added here reaches both, and the two cannot drift.
func articleDetail(a models.Article) models.ArticleDetailResponse {
	categories := make([]models.CategorySummary, 0, len(a.Categories))
	for _, category := range a.Categories {
		name := strings.TrimSpace(category)
		if name == "" {
			continue
		}
		categories = append(categories, models.CategorySummary{Name: name, Slug: db.CategoryLinkSlug(name)})
	}

	seoTags := make([]models.CategorySummary, 0, len(a.Tags))
	for _, tag := range a.Tags {
		name := strings.TrimSpace(tag)
		if name == "" {
			continue
		}
		seoTags = append(seoTags, models.CategorySummary{Name: name, Slug: db.CanonicalizeSlug(name)})
	}

	authors := make([]models.AuthorSummary, 0, len(a.Authors))
	for _, author := range a.Authors {
		authors = append(authors, models.AuthorSummary{ID: author.ID, Name: author.DisplayName, Slug: author.Slug})
	}

	resp := models.ArticleDetailResponse{
		ID:                    a.ID,
		Title:                 a.Title,
		Slug:                  a.Slug,
		Content:               a.Content,
		Excerpt:               a.Excerpt,
		Categories:            categories,
		CommentStatus:         a.CommentStatus,
		IsFeatured:            a.IsFeatured,
		BreakingNews:          a.BreakingNews,
		Status:                a.Status,
		FeaturedImage:         a.PhotoURL,
		FeaturedImageAlt:      a.PhotoAlt,
		FeaturedImageVariants: imageVariants.ForURL(a.PhotoURL),
		ContentImageVariants:  imageVariants.ForContent(a.Content),
		Authors:               authors,
		SEO: models.SEOResponse{
			SEOTitle:        a.SEOTitle,
			MetaDescription: a.MetaDescription,
			FocusKeyword:    a.FocusKeyword,
			CanonicalURL:    a.CanonicalURL,
			NoIndex:         a.NoIndex,
			Tags:            seoTags,
		},
		Related: []models.ArticleListItem{},
	}
	resp.PublishedDate = a.PublishedAt
	resp.ModifiedDate = a.ModifiedAt
	return resp
}

// @Summary List approved comments for an article
// @Tags articles
// @Produce json
// @Param slug path string true "Article slug"
// @Success 200 {object} models.ArticleCommentsResponse
// @Failure 400 {object} models.ErrorResponse
// @Failure 404 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Router /v1/articles/{slug}/comments [get]
func GetArticleComments(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := strings.TrimSpace(r.PathValue("slug"))
		if !isValidCanonicalSlug(slug) {
			writeError(w, http.StatusBadRequest, "slug must be canonical")
			return
		}

		exists, err := db.ArticleExistsBySlug(r.Context(), conn, slug)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !exists {
			writeError(w, http.StatusNotFound, "article not found")
			return
		}

		comments, err := db.GetApprovedCommentsByArticleSlug(r.Context(), conn, slug)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}

		resp := make([]models.CommentResponse, 0, len(comments))
		for _, comment := range comments {
			resp = append(resp, models.CommentResponse{
				ID:           comment.ID,
				ArticleID:    comment.ArticleID,
				ParentID:     comment.ParentID,
				AuthorName:   comment.AuthorName,
				AuthorURL:    comment.AuthorURL,
				Content:      comment.Content,
				CreatedAt:    comment.CreatedAt,
				CreatedAtGMT: comment.CreatedAtGMT,
				Status:       comment.Status,
				Type:         comment.Type,
			})
		}

		// No auth middleware on this route: the thread is the approved comments
		// and nothing else, whoever is asking.
		setAlwaysPublicCache(w)
		writeJSON(w, http.StatusOK, models.ArticleCommentsResponse{
			ArticleSlug: slug,
			Comments:    resp,
			TotalCount:  len(resp),
		})
	}
}

// @Summary Submit a comment for an article
// @Tags articles
// @Accept json
// @Produce json
// @Param slug path string true "Article slug"
// @Param body body models.CommentInput true "Comment"
// @Success 201 {object} models.CommentResponse
// @Failure 400 {object} models.ErrorResponse
// @Failure 404 {object} models.ErrorResponse
// @Failure 403 {object} models.ErrorResponse
// @Failure 413 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Router /v1/articles/{slug}/comments [post]
func PostArticleComment(conn *sql.DB, spamChecker akismet.Checker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := strings.TrimSpace(r.PathValue("slug"))
		if !isValidCanonicalSlug(slug) {
			writeError(w, http.StatusBadRequest, "slug must be canonical")
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, 32*1024)
		var body models.CommentInput
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}

		body.AuthorName = strings.TrimSpace(body.AuthorName)
		body.AuthorEmail = strings.TrimSpace(body.AuthorEmail)
		body.AuthorURL = strings.TrimSpace(body.AuthorURL)
		body.Content = strings.TrimSpace(body.Content)

		if body.AuthorName == "" {
			writeError(w, http.StatusBadRequest, "author_name is required")
			return
		}
		if len([]rune(body.AuthorName)) > 80 {
			writeError(w, http.StatusBadRequest, "author_name must be 80 characters or fewer")
			return
		}
		if body.Content == "" {
			writeError(w, http.StatusBadRequest, "content is required")
			return
		}
		if len([]rune(body.Content)) > 5000 {
			writeError(w, http.StatusBadRequest, "content must be 5000 characters or fewer")
			return
		}
		if body.AuthorEmail != "" && (len(body.AuthorEmail) > 254 || !strings.Contains(body.AuthorEmail, "@")) {
			writeError(w, http.StatusBadRequest, "author_email must be a valid email address")
			return
		}
		if body.AuthorURL != "" {
			parsedURL, err := url.ParseRequestURI(body.AuthorURL)
			if err != nil || parsedURL == nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
				writeError(w, http.StatusBadRequest, "author_url must be an http or https URL")
				return
			}
		}
		if body.ParentID < 0 {
			writeError(w, http.StatusBadRequest, "parent_id must be positive")
			return
		}

		articleID, commentStatus, exists, err := db.GetArticleCommentTargetBySlug(r.Context(), conn, slug)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !exists {
			writeError(w, http.StatusNotFound, "article not found")
			return
		}
		if articleCommentsClosed(commentStatus) {
			writeError(w, http.StatusForbidden, "comments are closed for this article")
			return
		}

		parentCanAcceptReply, err := db.CommentCanAcceptReply(r.Context(), conn, articleID, body.ParentID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !parentCanAcceptReply {
			writeError(w, http.StatusBadRequest, "parent comment not found")
			return
		}

		now := time.Now().UTC()
		status := "pending"
		if spamChecker != nil {
			status = "approved"
			isSpam, err := spamChecker.CheckComment(r.Context(), akismet.Comment{
				UserIP:      clientIP(r),
				UserAgent:   r.UserAgent(),
				Referrer:    r.Referer(),
				Permalink:   articlePermalink(r, slug),
				Type:        "comment",
				Author:      body.AuthorName,
				AuthorEmail: body.AuthorEmail,
				AuthorURL:   body.AuthorURL,
				Content:     body.Content,
				CreatedAt:   now,
			})
			if err != nil {
				status = "pending"
				if akismet.IsConfigError(err) {
					// Nothing gets filtered until an operator fixes the key or
					// blog URL, so this is a fault, not a hiccup.
					slog.Error("akismet is misconfigured; spam filtering is not running", "article_slug", slug, "error", err)
				} else {
					slog.Warn("akismet comment check failed; comment requires moderation", "article_slug", slug, "error", err)
				}
			} else if isSpam {
				status = "spam"
			}
		}

		comment, err := db.CreateComment(r.Context(), conn, db.CreateCommentParams{
			ArticleID:   articleID,
			ParentID:    body.ParentID,
			AuthorName:  body.AuthorName,
			AuthorEmail: body.AuthorEmail,
			AuthorURL:   body.AuthorURL,
			AuthorIP:    clientIP(r),
			Content:     body.Content,
			Status:      status,
			Type:        "comment",
			CreatedAt:   now,
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}

		writeJSON(w, http.StatusCreated, models.CommentResponse{
			ID:           comment.ID,
			ArticleID:    comment.ArticleID,
			ParentID:     comment.ParentID,
			AuthorName:   comment.AuthorName,
			AuthorURL:    comment.AuthorURL,
			Content:      comment.Content,
			CreatedAt:    comment.CreatedAt,
			CreatedAtGMT: comment.CreatedAtGMT,
			Status:       comment.Status,
			Type:         comment.Type,
		})
	}
}

func articleCommentsClosed(commentStatus string) bool {
	return strings.EqualFold(strings.TrimSpace(commentStatus), "closed")
}

func articlePermalink(r *http.Request, slug string) string {
	if forwardedHost := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); forwardedHost != "" {
		scheme := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))
		if scheme == "" {
			scheme = "https"
		}
		return scheme + "://" + forwardedHost + "/article/" + slug
	}

	if r.Host != "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		return scheme + "://" + r.Host + "/article/" + slug
	}

	return "/article/" + slug
}

func adminCommentResponse(comment db.AdminComment) models.AdminCommentResponse {
	return models.AdminCommentResponse{
		ID:           comment.ID,
		ArticleID:    comment.ArticleID,
		ArticleTitle: comment.ArticleTitle,
		ArticleSlug:  comment.ArticleSlug,
		ParentID:     comment.ParentID,
		AuthorName:   comment.AuthorName,
		AuthorEmail:  comment.AuthorEmail,
		AuthorURL:    comment.AuthorURL,
		Content:      comment.Content,
		CreatedAt:    comment.CreatedAt,
		CreatedAtGMT: comment.CreatedAtGMT,
		Status:       comment.Status,
		Type:         comment.Type,
	}
}

// @Summary List comments for CMS moderation
// @Tags comments
// @Produce json
// @Param page query int false "Page number"
// @Param limit query int false "Max results" default(25)
// @Param offset query int false "Offset"
// @Param status query string false "Filter by status" Enums(all,pending,approved,spam,trash)
// @Param search query string false "Search comment content, author, email, or article"
// @Success 200 {object} models.AdminCommentsResponse
// @Failure 400 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Security BearerAuth
// @Router /v1/comments [get]
func GetComments(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		page, limit, offset := listParams(r, 25)
		status := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("status")))
		if status != "" && status != "all" && !db.ValidCommentStatuses[status] {
			writeError(w, http.StatusBadRequest, "status must be one of: all, pending, approved, spam, trash")
			return
		}

		comments, totalCount, counts, err := db.ListAdminComments(
			r.Context(),
			conn,
			limit,
			offset,
			status,
			r.URL.Query().Get("search"),
		)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}

		resp := make([]models.AdminCommentResponse, 0, len(comments))
		for _, comment := range comments {
			resp = append(resp, adminCommentResponse(comment))
		}

		writeJSON(w, http.StatusOK, models.AdminCommentsResponse{
			Comments:   resp,
			Pagination: paginationResponse(page, limit, offset, offset+len(comments) < totalCount, totalCount),
			Counts:     counts,
		})
	}
}

// @Summary Update a comment status
// @Tags comments
// @Accept json
// @Produce json
// @Param id path int true "Comment ID"
// @Param body body models.CommentStatusPatchRequest true "Status update"
// @Success 200 {object} models.AdminCommentResponse
// @Failure 400 {object} models.ErrorResponse
// @Failure 404 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Security BearerAuth
// @Router /v1/comments/{id} [patch]
func PatchComment(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
		if err != nil || id <= 0 {
			writeError(w, http.StatusBadRequest, "id must be a positive integer")
			return
		}

		var body models.CommentStatusPatchRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		status := strings.ToLower(strings.TrimSpace(body.Status))
		if !db.ValidCommentStatuses[status] {
			writeError(w, http.StatusBadRequest, "status must be one of: pending, approved, spam, trash")
			return
		}

		comment, err := db.UpdateCommentStatus(r.Context(), conn, id, status)
		if err == sql.ErrNoRows {
			writeError(w, http.StatusNotFound, "comment not found")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}

		activity.LogRequest(r, "comment_status_updated", fmt.Sprintf("Comment #%d", id), "status", status)
		writeJSON(w, http.StatusOK, adminCommentResponse(comment))
	}
}

// @Summary Delete a comment
// @Tags comments
// @Param id path int true "Comment ID"
// @Success 204
// @Failure 400 {object} models.ErrorResponse
// @Failure 404 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Security BearerAuth
// @Router /v1/comments/{id} [delete]
func DeleteComment(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
		if err != nil || id <= 0 {
			writeError(w, http.StatusBadRequest, "id must be a positive integer")
			return
		}

		if err := db.DeleteComment(r.Context(), conn, id); err == sql.ErrNoRows {
			writeError(w, http.StatusNotFound, "comment not found")
			return
		} else if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}

		activity.LogRequest(r, "comment_deleted", fmt.Sprintf("Comment #%d", id))
		w.WriteHeader(http.StatusNoContent)
	}
}

// @Summary Create an article
// @Tags articles
// @Accept json
// @Description The slug is deduplicated on the way in: a title or slug that another article already uses is stored with a numeric suffix. The response carries the id and the slug that were actually written.
// @Param body body models.ArticleInput true "Article"
// @Success 201 {object} models.ArticleCreateResponse
// @Failure 400 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Failure 503 {object} models.ErrorResponse
// @Security BearerAuth
// @Router /v1/articles [post]
func PostArticles(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireArticleWriteRole(w, r) {
			return
		}
		var body models.ArticleInput
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		if rawSlug := strings.TrimSpace(body.Slug); rawSlug != "" && !isValidCanonicalSlug(rawSlug) {
			writeError(w, http.StatusBadRequest, "slug must be canonical")
			return
		}
		if strings.TrimSpace(body.PublishedDate) != "" && db.ParsePublishedAt(body.PublishedDate) == nil {
			writeError(w, http.StatusBadRequest, "published_date has invalid format")
			return
		}
		if _, ok := db.NormalizeCanonicalURL(body.CanonicalURL); !ok {
			writeError(w, http.StatusBadRequest, "canonical_url must be an absolute http(s) URL")
			return
		}
		// ArticleInputToDBFields reads published_date only for a published
		// status, so the date cannot make a create live on its own.
		if db.ArticleIsLive(body.Status, nil) && rejectUnpublishedQuizzes(w, r, conn, body.Content) {
			return
		}
		// Two editors filing "Letter from the editor" on the same afternoon is
		// the ordinary case, not the rare one, so the slug is deduped rather
		// than rejected. body.Slug comes back carrying whatever was reserved.
		articleID, err := insertArticleWithUniqueSlug(r.Context(), conn, &body, func(tx *sql.Tx, articleID int64) error {
			if err := db.ReplaceArticleAuthorsTx(r.Context(), tx, articleID, body.Authors); err != nil {
				return err
			}
			if err := db.ReplaceArticleCategories(r.Context(), tx, articleID, body.Categories); err != nil {
				return err
			}
			return incrementTaxonomyArticleCounts(r.Context(), tx, body.Categories)
		})
		if err != nil {
			if errors.Is(err, errArticleSlugLockBusy) {
				writeError(w, http.StatusServiceUnavailable, err.Error())
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		action := "article_created"
		if body.Status == models.ArticleStatusPublished {
			action = "article_published"
		}
		PurgePublishedArticles(conn, []int64{articleID})
		activity.LogRequest(r, action, body.Title, "slug", body.Slug, "article_id", articleID)
		writeJSON(w, http.StatusCreated, models.ArticleCreateResponse{ID: articleID, Slug: body.Slug})
	}
}

// @Summary Replace an article
// @Tags articles
// @Accept json
// @Param slug path string true "Article slug"
// @Param body body models.Article true "Article"
// @Success 204
// @Failure 400 {object} models.ErrorResponse
// @Failure 404 {object} models.ErrorResponse
// @Failure 409 {object} models.ErrorResponse "The article is archived, or the slug is taken"
// @Failure 500 {object} models.ErrorResponse
// @Failure 503 {object} models.ErrorResponse "Another write holds the slug; try again"
// @Security BearerAuth
// @Router /v1/articles/{slug} [put]
func PutArticle(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		target, err := articleTargetFromRequest(r)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if !requireArticleWriteRole(w, r) {
			return
		}
		// Resolve before locking: the lock has to name the row, not the slug,
		// or a request arriving on a legacy /articles/:slug URL and one on the
		// id-qualified route would take different keys for the same article.
		target, err = resolveArticleTarget(r.Context(), conn, target, false)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		unlock := articleEditLocks.Lock(target.lockKey())
		defer unlock()
		// Checked again inside the transaction. Here so an archived article gets
		// this answer and not a complaint about the edit's contents.
		if writeArticleWriteError(w, checkArticleEditable(r.Context(), conn, target, false)) {
			return
		}
		purge := beginArticlePurge(r.Context(), conn, target.id)
		var body models.Article
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		if strings.TrimSpace(body.Slug) == "" {
			body.Slug = target.slug
		} else if !isValidCanonicalSlug(body.Slug) {
			writeError(w, http.StatusBadRequest, "slug must be canonical")
			return
		}
		if _, ok := db.NormalizeCanonicalURL(body.CanonicalURL); !ok {
			writeError(w, http.StatusBadRequest, "canonical_url must be an absolute http(s) URL")
			return
		}
		if db.ArticleIsLive(body.Status, body.PublishedAt) && rejectUnpublishedQuizzes(w, r, conn, body.Content) {
			return
		}
		oldCategories, isActiveArticle, err := loadArticleCategoriesByArchiveState(r.Context(), conn, target, false)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		// One transaction: the row, byline, categories index and counts land
		// together or not at all.
		err = updateArticleTx(r.Context(), conn, target, strings.TrimSpace(body.Slug), func(tx *sql.Tx) error {
			fields := db.ArticleToDBFields(body)
			where, whereArgs := target.articleWhere()
			fields = append(fields, whereArgs...)
			result, err := db.Update(r.Context(), tx, "articles",
				[]string{"title", "slug", "excerpt", "text", "categories", "pub_date", "mod_date", "priority", "breaking_news", "comment_status", "photo_url", "focus_keyword", "meta_description", "seo_title", "scheduled_pub_date", "canonical_url", "noindex", "photo_alt"},
				where,
				fields...,
			)
			if err != nil {
				return err
			}
			rowsAffected, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if rowsAffected == 0 {
				return errArticleNotFound
			}
			if target.hasID {
				err = db.ReplaceArticleAuthorsTx(r.Context(), tx, target.id, authorIDsFromOverviews(body.Authors))
			} else {
				err = db.ReplaceArticleAuthorsBySlugTx(r.Context(), tx, body.Slug, authorIDsFromOverviews(body.Authors))
			}
			// Exact, not errors.Is: only the by-slug lookup's bare ErrNoRows
			// means the article is gone. A missing author wraps ErrNoRows too
			// ("lookup author N") and stays a 500, as before.
			if err == sql.ErrNoRows {

				return errArticleNotFound
			}
			if err != nil {
				return err
			}
			// Keyed on the new slug, because the UPDATE above may have renamed it.
			// Unconditional, unlike the taxonomy counts: the index describes where
			// the article is filed, which is true of archived rows too: they are
			// excluded by the listing's own archived_at predicate, not by being
			// missing from here.
			if target.hasID {
				err = db.ReplaceArticleCategories(r.Context(), tx, target.id, body.Categories)
			} else {
				err = db.ReplaceArticleCategoriesBySlug(r.Context(), tx, body.Slug, body.Categories)
			}
			if err != nil {
				return err
			}
			if isActiveArticle {
				return reconcileTaxonomyArticleCounts(r.Context(), tx, oldCategories, body.Categories)
			}
			return nil
		})
		if writeArticleWriteError(w, err) {
			return
		}
		purge.done()
		activity.LogRequest(r, "article_updated", body.Title, "slug", body.Slug)
		w.WriteHeader(http.StatusNoContent)
	}
}

// @Summary Partially update an article
// @Tags articles
// @Accept json
// @Param slug path string true "Article slug"
// @Param body body models.ArticlePatch true "Fields to update"
// @Success 204
// @Failure 400 {object} models.ErrorResponse
// @Failure 404 {object} models.ErrorResponse
// @Failure 409 {object} models.ErrorResponse "The article is archived, or the slug is taken"
// @Failure 500 {object} models.ErrorResponse
// @Failure 503 {object} models.ErrorResponse "Another write holds the slug; try again"
// @Security BearerAuth
// @Router /v1/articles/{slug} [patch]
func PatchArticle(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		target, err := articleTargetFromRequest(r)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if !requireArticleWriteRole(w, r) {
			return
		}
		// See PutArticle: the lock names the resolved row, so every route that
		// reaches this article contends on the same key.
		target, err = resolveArticleTarget(r.Context(), conn, target, false)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		unlock := articleEditLocks.Lock(target.lockKey())
		defer unlock()
		// See PutArticle.
		if writeArticleWriteError(w, checkArticleEditable(r.Context(), conn, target, false)) {
			return
		}
		purge := beginArticlePurge(r.Context(), conn, target.id)
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		var authorIDs *[]int64
		oldCategories, isActiveArticle, err := loadArticleCategoriesByArchiveState(r.Context(), conn, target, false)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		currentPublishedAt, lastPublishedAt, err := loadArticlePublishDate(r.Context(), conn, target)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		nextCategories := oldCategories
		if rawAuthors, ok := body["authors"]; ok {
			parsedIDs, err := parseAuthorIDs(rawAuthors)
			if err != nil {
				writeError(w, http.StatusBadRequest, "authors must be an array of IDs")
				return
			}
			authorIDs = &parsedIDs
		}
		var setCols []string
		var setArgs []any
		columnByJSONField := map[string]string{
			"title":            "title",
			"slug":             "slug",
			"excerpt":          "excerpt",
			"content":          "text",
			"categories":       "categories",
			"tags":             "tags",
			"published_date":   "pub_date",
			"is_featured":      "priority",
			"breaking_news":    "breaking_news",
			"status":           "pub_date",
			"comment_status":   "comment_status",
			"photo_url":        "photo_url",
			"photo_alt":        "photo_alt",
			"focus_keyword":    "focus_keyword",
			"meta_description": "meta_description",
			"seo_title":        "seo_title",
			"canonical_url":    "canonical_url",
			"noindex":          "noindex",
		}
		var publishedDateValue any
		var scheduledDateValue any
		renamedSlug := ""
		publishedDateSet := false
		var statusValue models.ArticleStatus
		statusSet := false
		for jsonField, column := range columnByJSONField {
			v, ok := body[jsonField]
			if !ok {
				continue
			}
			switch jsonField {
			case "categories", "tags":
				arr, ok := v.([]any)
				if !ok {
					writeError(w, http.StatusBadRequest, jsonField+" must be an array of strings")
					return
				}
				values := make([]string, 0, len(arr))
				for _, raw := range arr {
					s, ok := raw.(string)
					if !ok {
						writeError(w, http.StatusBadRequest, jsonField+" must be an array of strings")
						return
					}
					values = append(values, s)
				}
				setCols = append(setCols, column)
				formatted := db.FormatTags(values)
				if jsonField == "tags" && formatted == "" {
					formatted = "[]"
				}
				setArgs = append(setArgs, formatted)
				if jsonField == "categories" {
					nextCategories = values
				}
			case "published_date":
				s, ok := v.(string)
				if !ok {
					writeError(w, http.StatusBadRequest, "published_date must be an RFC3339 string")
					return
				}
				t := db.ParsePublishedAt(s)
				if t == nil {
					writeError(w, http.StatusBadRequest, "published_date has invalid format")
					return
				}
				if t.After(time.Now().UTC()) {
					publishedDateValue = nil
					scheduledDateValue = t.UTC().Format("2006-01-02 15:04:05")
				} else {
					publishedDateValue = t.UTC().Format("2006-01-02 15:04:05")
					scheduledDateValue = nil
				}
				publishedDateSet = true
			case "status":
				s, ok := v.(string)
				if !ok {
					writeError(w, http.StatusBadRequest, "status must be a string")
					return
				}
				status := models.ArticleStatus(strings.TrimSpace(s))
				switch status {
				case models.ArticleStatusDraft:
					statusValue = status
					statusSet = true
				case models.ArticleStatusPublished:
					statusValue = status
					statusSet = true
				default:
					writeError(w, http.StatusBadRequest, "status must be draft or published")
					return
				}
			case "comment_status":
				s, ok := v.(string)
				if !ok {
					writeError(w, http.StatusBadRequest, "comment_status must be a string")
					return
				}
				setCols = append(setCols, column)
				setArgs = append(setArgs, strings.TrimSpace(s))
			case "photo_alt":
				s, ok := v.(string)
				if !ok {
					writeError(w, http.StatusBadRequest, "photo_alt must be a string")
					return
				}
				setCols = append(setCols, column)
				setArgs = append(setArgs, strings.TrimSpace(s))
			case "excerpt":
				s, ok := v.(string)
				if !ok {
					writeError(w, http.StatusBadRequest, "excerpt must be a string")
					return
				}
				// The editor sends the excerpt field on every save, blank or not,
				// so a patch that clears it is the ordinary case of an author who
				// never filled it in, not a request for an article with no
				// summary anywhere it is listed. Derive one from the body, the
				// same fallback POST applies. The patch's own content wins if it
				// carries one; the map is iterated in random order, so read it
				// from the body rather than from whatever the loop has processed.
				content, _ := body["content"].(string)
				if strings.TrimSpace(content) == "" {
					// By id where there is one: a slug lookup can read a
					// different article's body than the one being written.
					var stored string
					var err error
					if target.hasID {
						stored, err = db.GetArticleContentByID(r.Context(), conn, target.id)
					} else {
						stored, err = db.GetArticleContentBySlug(r.Context(), conn, target.slug)
					}
					if err != nil {
						writeError(w, http.StatusInternalServerError, err.Error())
						return
					}
					content = stored
				}
				setCols = append(setCols, column)
				setArgs = append(setArgs, db.ExcerptOrDerived(s, content))
			case "canonical_url":
				s, ok := v.(string)
				if !ok {
					writeError(w, http.StatusBadRequest, "canonical_url must be a string")
					return
				}
				normalized, valid := db.NormalizeCanonicalURL(s)
				if !valid {
					writeError(w, http.StatusBadRequest, "canonical_url must be an absolute http(s) URL")
					return
				}
				setCols = append(setCols, column)
				setArgs = append(setArgs, normalized)
			case "noindex":
				b, ok := v.(bool)
				if !ok {
					writeError(w, http.StatusBadRequest, "noindex must be a boolean")
					return
				}
				setCols = append(setCols, column)
				setArgs = append(setArgs, b)
			case "is_featured":
				b, ok := v.(bool)
				if !ok {
					writeError(w, http.StatusBadRequest, "is_featured must be a boolean")
					return
				}
				setCols = append(setCols, column)
				setArgs = append(setArgs, b)
			case "slug":
				s, ok := v.(string)
				if !ok {
					writeError(w, http.StatusBadRequest, "slug must be a string")
					return
				}
				trimmed := strings.TrimSpace(s)
				if !isValidCanonicalSlug(trimmed) {
					writeError(w, http.StatusBadRequest, "slug must be canonical")
					return
				}
				renamedSlug = trimmed
				setCols = append(setCols, column)
				setArgs = append(setArgs, trimmed)
			default:
				setCols = append(setCols, column)
				setArgs = append(setArgs, v)
			}
		}
		// A patch can publish or change the body, so check the effective text
		// and status after the patch, not only the fields it carries.
		patchContent, hasContent := body["content"].(string)
		if hasContent || publishedDateSet || (statusSet && statusValue != models.ArticleStatusDraft) {
			// A patch may address the article by slug, so never query on
			// target.id alone; the handler's own content fallback below does
			// the same branch.
			effectiveContent := patchContent
			if !hasContent {
				var err error
				if target.hasID {
					effectiveContent, err = db.GetArticleContentByID(r.Context(), conn, target.id)
				} else {
					effectiveContent, err = db.GetArticleContentBySlug(r.Context(), conn, target.slug)
				}
				if err != nil {
					writeError(w, http.StatusInternalServerError, err.Error())
					return
				}
			}
			goingLive := statusSet && statusValue != models.ArticleStatusDraft
			// articlePatchDateColumns stamps a pub_date from published_date alone,
			// so a date without a status also takes the article live.
			if !statusSet && publishedDateSet {
				goingLive = true
			} else if !statusSet {
				var live int
				liveQuery := "SELECT COUNT(*) FROM articles WHERE id = ? AND archived_at IS NULL AND (pub_date IS NOT NULL OR scheduled_pub_date IS NOT NULL)"
				var key any = target.id
				if !target.hasID {
					liveQuery = "SELECT COUNT(*) FROM articles WHERE slug = ? AND archived_at IS NULL AND (pub_date IS NOT NULL OR scheduled_pub_date IS NOT NULL)"
					key = target.slug
				}
				if err := conn.QueryRowContext(r.Context(), liveQuery, key).Scan(&live); err != nil {
					writeError(w, http.StatusInternalServerError, err.Error())
					return
				}
				goingLive = live == 1
			}
			if goingLive && rejectUnpublishedQuizzes(w, r, conn, effectiveContent) {
				return
			}
		}
		if dateCols, dateArgs := articlePatchDateColumns(statusSet, statusValue, publishedDateSet, publishedDateValue, scheduledDateValue, currentPublishedAt, lastPublishedAt, time.Now().UTC()); len(dateCols) > 0 {
			setCols = append(setCols, dateCols...)
			setArgs = append(setArgs, dateArgs...)
		}
		if len(setCols) == 0 && authorIDs == nil {
			writeError(w, http.StatusBadRequest, "no valid fields to update")
			return
		}
		targetSlug := target.slug
		if newSlug, ok := body["slug"].(string); ok && strings.TrimSpace(newSlug) != "" {
			targetSlug = strings.TrimSpace(newSlug)
		}
		setCols = append(setCols, "mod_date")
		setArgs = append(setArgs, time.Now().UTC().Format("2006-01-02 15:04:05"))
		// One transaction: the row, byline, categories index and counts land
		// together or not at all.
		err = updateArticleTx(r.Context(), conn, target, renamedSlug, func(tx *sql.Tx) error {
			where, whereArgs := target.articleWhere()
			result, err := db.Update(r.Context(), tx, "articles", setCols, where, append(append([]any{}, setArgs...), whereArgs...)...)
			if err != nil {
				return err
			}
			rowsAffected, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if rowsAffected == 0 {
				return errArticleNotFound
			}
			if authorIDs != nil {
				if target.hasID {
					err = db.ReplaceArticleAuthorsTx(r.Context(), tx, target.id, *authorIDs)
				} else {
					err = db.ReplaceArticleAuthorsBySlugTx(r.Context(), tx, targetSlug, *authorIDs)
				}
				// Exact: see PutArticle. A missing author stays a 500.
				if err == sql.ErrNoRows {
					return errArticleNotFound
				}
				if err != nil {
					return err
				}
			}
			// nextCategories is oldCategories unless this patch carried a categories
			// field, so an unrelated patch rewrites the index to what it already
			// held rather than clearing it.
			if target.hasID {
				err = db.ReplaceArticleCategories(r.Context(), tx, target.id, nextCategories)
			} else {
				err = db.ReplaceArticleCategoriesBySlug(r.Context(), tx, targetSlug, nextCategories)
			}
			if err != nil {
				return err
			}
			if isActiveArticle {
				return reconcileTaxonomyArticleCounts(r.Context(), tx, oldCategories, nextCategories)
			}
			return nil
		})
		if writeArticleWriteError(w, err) {
			return
		}
		logTarget := targetSlug
		if rawTitle, ok := body["title"].(string); ok && strings.TrimSpace(rawTitle) != "" {
			logTarget = strings.TrimSpace(rawTitle)
		}
		purge.done()
		activity.LogRequest(r, "article_updated", logTarget, "slug", targetSlug)
		w.WriteHeader(http.StatusNoContent)
	}
}

// @Summary Delete an article
// @Tags articles
// @Param slug path string true "Article slug"
// @Success 204
// @Failure 400 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Security BearerAuth
// @Router /v1/articles/{slug} [delete]
func DeleteArticle(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		target, err := articleTargetFromRequest(r)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if !requireArticleWriteRole(w, r) {
			return
		}
		// See PutArticle. The archive state matters here: a slug shared by an
		// archived row and a live one has to resolve to the one this handler
		// can actually act on.
		target, err = resolveArticleTarget(r.Context(), conn, target, false)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		unlock := articleEditLocks.Lock(target.lockKey())
		defer unlock()
		purge := beginArticlePurge(r.Context(), conn, target.id)
		categories, found, err := loadArticleCategoriesByArchiveState(r.Context(), conn, target, false)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !found {
			writeError(w, http.StatusNotFound, "article not found")
			return
		}
		where, args := target.articleWhereArchived(false)
		result, err := conn.ExecContext(r.Context(), "UPDATE `articles` SET `archived_at` = NOW() WHERE "+where, args...)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if n, _ := result.RowsAffected(); n == 0 {
			writeError(w, http.StatusNotFound, "article not found")
			return
		}
		if err := decrementTaxonomyArticleCounts(r.Context(), conn, categories); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		purge.done()
		activity.LogRequest(r, "article_deleted", target.slug, "article_id", target.id)
		w.WriteHeader(http.StatusNoContent)
	}
}

// @Summary Restore an archived article
// @Tags articles
// @Param slug path string true "Article slug"
// @Success 204
// @Failure 400 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Security BearerAuth
// @Router /v1/articles/{slug}/restore [patch]
func RestoreArticle(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		target, err := articleTargetFromRequest(r)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if !requireArticleWriteRole(w, r) {
			return
		}
		// See PutArticle. The archive state matters here: a slug shared by an
		// archived row and a live one has to resolve to the one this handler
		// can actually act on.
		target, err = resolveArticleTarget(r.Context(), conn, target, true)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		unlock := articleEditLocks.Lock(target.lockKey())
		defer unlock()
		purge := beginArticlePurge(r.Context(), conn, target.id)
		categories, found, err := loadArticleCategoriesByArchiveState(r.Context(), conn, target, true)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !found {
			writeError(w, http.StatusNotFound, "article not found")
			return
		}
		where, args := target.articleWhereArchived(true)
		result, err := conn.ExecContext(r.Context(), "UPDATE `articles` SET `archived_at` = NULL WHERE "+where, args...)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if n, _ := result.RowsAffected(); n == 0 {
			writeError(w, http.StatusNotFound, "article not found")
			return
		}
		if err := incrementTaxonomyArticleCounts(r.Context(), conn, categories); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		purge.done()
		activity.LogRequest(r, "article_restored", target.slug, "article_id", target.id)
		w.WriteHeader(http.StatusNoContent)
	}
}

// leadWithFeaturedArticles moves the pinned articles to the front of the
// homepage news block, newest first. It is a no-op when nothing is pinned, so
// the default homepage stays newest-first.
//
// A pinned article keeps its place in its own section block: a pinned sports
// story leads the homepage and still appears in the sports rundown, which is
// what a lead story does in print. Only the news block dedupes, so a pinned
// news story is promoted rather than duplicated.
func leadWithFeaturedArticles(r *http.Request, conn *sql.DB, homepage *models.HomepageResponse, excerptWords, newsLimit int, newsMatchSlugs []string) error {
	featured, err := db.GetFeaturedArticles(r.Context(), conn, db.MaxFeaturedArticles)
	if err != nil || len(featured) == 0 {
		return err
	}

	if err := db.PopulateArticleAuthors(r.Context(), conn, featured); err != nil {
		return err
	}
	items := articleListItems(featured, excerptWords, newsMatchSlugs...)
	if len(items) == 0 {
		return nil
	}
	homepage.News = spliceFeaturedLeads(homepage.News, items, newsLimit)
	return nil
}

// spliceFeaturedLeads puts the pinned articles at the head of the news block in
// the order given, dropping the copies already in the list so a pinned news
// story is promoted rather than printed twice. The list is re-trimmed to limit
// because splicing in stories from other sections would otherwise push the
// block past the layout it was sized for.
func spliceFeaturedLeads(news []models.ArticleListItem, featured []models.ArticleListItem, limit int) []models.ArticleListItem {
	out := make([]models.ArticleListItem, 0, len(news)+len(featured))
	pinned := make(map[int64]bool, len(featured))
	for _, item := range featured {
		// A pin is only ever meant to move a story up. Two pins on one id
		// cannot happen through the API, but a duplicate here would print the
		// same card twice, which is worse than dropping one.
		if pinned[item.ID] {
			continue
		}
		pinned[item.ID] = true
		out = append(out, item)
	}
	for _, item := range news {
		if !pinned[item.ID] {
			out = append(out, item)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// The homepage carries the editor's live decisions (the featured lead, the
// breaking-news banner, the carousel) so it needs the shortest freshness bound
// of anything here, which is why publicReadCacheControl is set to one that
// suits it. The rest of the public reads inherited the same bound rather than
// each picking one. A response served from the in-process cache has that
// bound shortened by its age; see homepageCacheControl.

// @Summary Get homepage data
// @Tags homepage
// @Produce json
// @Param excerpt_words query int false "Max words in excerpt" default(50)
// @Success 200 {object} models.HomepageResponse
// @Failure 500 {object} models.ErrorResponse
// @Router /v1/homepage [get]
func GetHomepage(conn *sql.DB) http.HandlerFunc {
	return newHomepageHandler(func(r *http.Request) (models.HomepageResponse, error) {
		return assembleHomepage(r, conn)
	}, homepageCacheConfig)
}

// assembleHomepage reads every block of the homepage for r. It returns either
// the whole response or an error, never a partial one, which is what lets the
// cache treat any nil error as a complete homepage.
func assembleHomepage(r *http.Request, conn *sql.DB) (models.HomepageResponse, error) {
	sections := [...]struct {
		slug  string
		key   string
		limit int
	}{
		{slug: "news", key: "news", limit: 13},
		{slug: "opinion", key: "opinion", limit: 5},
		{slug: "sports", key: "sports", limit: 6},
		{slug: "entertainment", key: "entertainment", limit: 8},
		{slug: "comics-puzzles", key: "candp", limit: 6},
		{slug: "columns", key: "columns", limit: 5},
	}
	_, _, offset := listParams(r, 20)
	excerptWords := excerptWordLimit(r, 50)
	breakingNews, err := db.GetBreakingNews(r.Context(), conn)
	if err != nil {
		return models.HomepageResponse{}, err
	}
	carousel, err := db.GetHomepageCarousel(r.Context(), conn)
	if err != nil {
		return models.HomepageResponse{}, err
	}
	stories, err := db.GetDevelopingStories(r.Context(), conn)
	if err != nil {
		return models.HomepageResponse{}, err
	}
	spotlights, err := db.GetExhibitSpotlights(r.Context(), conn)
	if err != nil {
		return models.HomepageResponse{}, err
	}
	developingStories := make([]models.HomepageDevelopingStory, 0, len(stories))
	for idx, story := range stories {
		slug := db.CanonicalizeSlug(story.Title)
		if slug == "" {
			slug = fmt.Sprintf("developing-story-%d", idx+1)
		}
		// A developing story is usually typed before the article exists, so
		// only hand the site a link once an article actually answers to the
		// slug; otherwise the rail links every headline straight to a 404.
		link := ""
		exists, err := db.ArticleExistsBySlug(r.Context(), conn, slug)
		if err != nil {
			return models.HomepageResponse{}, err
		}
		if exists {
			link = slug
		}
		developingStories = append(developingStories, models.HomepageDevelopingStory{
			Slug:       slug,
			Link:       link,
			Title:      story.Title,
			Excerpt:    story.Description,
			ShowInNews: false,
			Label:      []models.HomepageLabel{},
		})
	}

	sectionArticles := models.HomepageResponse{
		BreakingNews:      breakingNews,
		Carousel:          db.PublishedHomepageCarousel(carousel),
		DevelopingStories: developingStories,
		ExhibitSpotlight:  db.TodaysExhibitSpotlight(spotlights, time.Now()),
	}

	// Captured from the news pass so the featured article, which may come
	// from any section, gets the same category ordering as the block it is
	// being spliced into.
	var newsMatchSlugs []string
	newsLimit := 0

	for _, section := range sections {
		if err := func(section struct {
			slug  string
			key   string
			limit int
		}) error {
			// Resolved rather than literal so a homepage block for a
			// container section (one with no category of its own) still
			// shows its subsections' articles.
			matchSlugs, err := sectionMatchSlugs(r.Context(), conn, section.slug)
			if err != nil {
				return err
			}
			params := ArticleParams{Section: section.slug, SectionMatchSlugs: matchSlugs}
			limit := section.limit
			rows, err := queryArticles(r, conn, params, limit+1, offset)
			if err != nil {
				return err
			}
			defer rows.Close()

			articles, err := db.CollectArticles(rows)
			if err != nil {
				return err
			}
			if err := db.PopulateArticleAuthors(r.Context(), conn, articles); err != nil {
				return err
			}
			hasMore := len(articles) > limit
			if hasMore {
				articles = articles[:limit]
			}
			switch section.key {
			case "news":
				newsMatchSlugs = matchSlugs
				newsLimit = limit
				sectionArticles.News = articleListItems(articles, excerptWords, matchSlugs...)
			case "opinion":
				sectionArticles.Opinion = articleListItems(articles, excerptWords, matchSlugs...)
			case "sports":
				sectionArticles.Sports = articleListItems(articles, excerptWords, matchSlugs...)
			case "entertainment":
				sectionArticles.Entertainment = articleListItems(articles, excerptWords, matchSlugs...)
			case "candp":
				sectionArticles.CAndP = articleListItems(articles, excerptWords, matchSlugs...)
			case "columns":
				sectionArticles.Columns = articleListItems(articles, excerptWords, matchSlugs...)
			}
			return nil
		}(section); err != nil {
			return models.HomepageResponse{}, err
		}
	}

	// The homepage lead is the first entry of the news block (Scalene's
	// "3-6-3" layout renders news[0] as the big centre card), so pinning an
	// article means moving it to the front of that list. Pins are spliced in
	// rather than sorted into the news query because a pinned article may be
	// filed under any section: a pinned sports story still takes the lead
	// card, which a news-scoped ORDER BY could never do.
	if offset == 0 {
		if err := leadWithFeaturedArticles(r, conn, &sectionArticles, excerptWords, newsLimit, newsMatchSlugs); err != nil {
			return models.HomepageResponse{}, err
		}
	}
	return sectionArticles, nil
}
