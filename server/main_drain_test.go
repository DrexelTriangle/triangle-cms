package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	dto "github.com/prometheus/client_model/go"

	"server/internal/cdnpurge"
	"server/internal/handlers"
	"server/internal/metrics"
)

// liveArticles is a database that knows one thing: article N is live at
// /article/story-N. Every other query fails, which the purge code tolerates.
type liveArticles struct{}

func (liveArticles) Connect(context.Context) (driver.Conn, error) { return liveArticles{}, nil }
func (liveArticles) Driver() driver.Driver                        { return nil }
func (liveArticles) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("not supported") }
func (liveArticles) Begin() (driver.Tx, error)                    { return nil, errors.New("not supported") }
func (liveArticles) Close() error                                 { return nil }

func (liveArticles) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if !strings.HasPrefix(query, "SELECT `slug`, `photo_url`") {
		return nil, errors.New("not supported")
	}
	return &articleRow{slug: fmt.Sprintf("story-%d", args[0].Value)}, nil
}

type articleRow struct {
	slug string
	done bool
}

func (r *articleRow) Columns() []string { return []string{"slug", "photo_url", "live"} }
func (r *articleRow) Close() error      { return nil }
func (r *articleRow) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0], dest[1], dest[2] = r.slug, nil, true
	return nil
}

// hungCloudflare answers the origin health check and never answers a purge.
type hungCloudflare struct{}

func (hungCloudflare) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == cdnpurge.HealthPath {
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: http.Header{}, Request: r}, nil
	}
	<-r.Context().Done()
	return nil, r.Context().Err()
}

// A shutdown while Cloudflare hangs, through run() with its real time limit: the
// purger must give up, and name and count every page it could not purge, before
// run() stops waiting for it and the process exits. This is what keeps the
// drain's deadline in cdnpurge and defaultShutdownTimeout here in step.
func TestRun_HungCloudflareIsReportedBeforeExit(t *testing.T) {
	t.Setenv(serverModeEnv, serverModeInternalHTTP)
	t.Setenv(cloudflareZoneIDEnv, "zone")
	t.Setenv(cloudflarePurgeTokenEnv, "token")
	t.Setenv(cdnPurgeSiteURLEnv, "https://www.example.test")
	t.Setenv("EMBEDDINGS_URL", "")
	t.Setenv("IMAGING_URL", "")

	oldTransport, oldLogger := http.DefaultTransport, slog.Default()
	defer func() {
		http.DefaultTransport = oldTransport
		slog.SetDefault(oldLogger)
		handlers.SetCDNPurger(nil)
	}()
	http.DefaultTransport = hungCloudflare{}

	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
		conn := sql.OpenDB(liveArticles{})
		defer conn.Close()

		const articles = 90 // with the homepage, four batches
		var ids []int64
		want := []string{"https://www.example.test/"}
		for i := range articles {
			ids = append(ids, int64(i+1))
			want = append(want, fmt.Sprintf("https://www.example.test/article/story-%d", i+1))
		}

		failedBefore := failedPurges(t)
		sigCh := make(chan os.Signal, 1)
		sigCh <- syscall.SIGTERM
		releaseListen := make(chan struct{})
		start := time.Now()
		err := run(runDeps{
			newServer: func(*tls.Certificate, *http.ServeMux, *slog.Logger) httpsServer {
				return &fakeServer{
					listenHTTPFn: func() error { <-releaseListen; return http.ErrServerClosed },
					shutdownFn: func(context.Context) error {
						// The last saves land, and in-flight requests use up
						// part of the time the drain shares with them.
						handlers.PurgePublishedArticles(conn, ids)
						time.Sleep(2 * time.Second)
						close(releaseListen)
						return nil
					},
				}
			},
			signalCh: sigCh,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		// What is recorded by now is all a real process would leave behind.
		took, recorded, failed := time.Since(start), logs.String(), failedPurges(t)-failedBefore
		// Let an abandoned drain end, so a failure here isn't also a bubble
		// deadlock.
		time.Sleep(time.Minute)

		if took >= defaultShutdownTimeout {
			t.Errorf("run returned after %v, want under %v", took, defaultShutdownTimeout)
		}
		if failed != len(want) {
			t.Errorf("counted %d failed purges, want %d", failed, len(want))
		}
		if strings.Contains(recorded, "did not flush before the shutdown timeout") {
			t.Error("run gave up on the purger before the purger gave up on Cloudflare")
		}
		var givenUp []string
		for line := range strings.Lines(recorded) {
			var entry struct {
				GivenUp []string `json:"given_up"`
			}
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				t.Fatal(err)
			}
			givenUp = append(givenUp, entry.GivenUp...)
		}
		slices.Sort(givenUp)
		slices.Sort(want)
		if !slices.Equal(givenUp, want) {
			t.Errorf("logged %d addresses to purge by hand, want %d: %v", len(givenUp), len(want), givenUp)
		}
	})
}

func failedPurges(t *testing.T) int {
	t.Helper()
	var m dto.Metric
	if err := metrics.CDNPurgeURLs.WithLabelValues("failed").Write(&m); err != nil {
		t.Fatal(err)
	}
	return int(m.GetCounter().GetValue())
}
