package cdnpurge

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"server/internal/metrics"

	"server/internal/telemetry"
)

// When the public site's origin is unreachable, Cloudflare's cached copies are
// the only thing readers can still load. A purge then deletes the last good
// copy and nothing can refill it, so queued purges are held until the origin
// answers again. Delta can be up, with editors saving, while the web host or
// its tunnel is down, which is exactly when this matters.
//
// PurgeSite is not held: it is the operator's explicit "take it down now", for
// a correction that matters more than keeping the page up.

const (
	// HealthPath is Scalene's uncached origin check (src/middleware.ts there).
	HealthPath = "/__origin-health"

	// holdRetry is how often a held queue checks whether the origin is back.
	holdRetry     = 30 * time.Second
	healthTimeout = 10 * time.Second
	// shutdownHealthTimeout leaves most of the drain's deadline for sending.
	shutdownHealthTimeout = 3 * time.Second
)

func newHealthClient(client *http.Client) *http.Client {
	if client != nil {
		return client
	}
	return telemetry.WrapClient(&http.Client{
		Timeout: healthTimeout,
		// A redirect is an answer from a live origin; don't chase it.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	})
}

// originDown reports whether readers' uncached requests are failing. It goes
// through Cloudflare like a reader, so a dead tunnel (530) counts as down.
//
// Only a transport error or a 5xx counts. Anything else came from a working
// origin, including the 404 a Scalene without HealthPath gives.
func (p *Purger) originDown(ctx context.Context) bool {
	if p.health == nil {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.site.String()+HealthPath, nil)
	if err != nil {
		return false
	}
	req.Header.Set("User-Agent", warmUserAgent)
	resp, err := p.health.Do(req)
	if err != nil {
		return true
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	return resp.StatusCode >= 500
}

// waitForOrigin blocks while the origin is down, leaving the queue in place.
// It returns false if ctx ended first; held then says whether the origin was
// already known to be down.
func (p *Purger) waitForOrigin(ctx context.Context) (ready, held bool) {
	defer metrics.CDNPurgeHeld.Set(0)
	for p.originDown(ctx) {
		if ctx.Err() != nil {
			return false, held
		}
		n := p.queued()
		metrics.CDNPurgeHeld.Set(float64(n))
		if !held {
			held = true
			slog.Warn("cdn purge held: public origin is down, keeping cached pages", "urls", n)
		}
		select {
		case <-ctx.Done():
			return false, held
		case <-time.After(p.holdRetry):
		}
	}
	if held {
		slog.Info("cdn purge resumed: public origin is back", "urls", p.queued())
	}
	return ctx.Err() == nil, false
}

func (p *Purger) queued() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.pending)
}

// dropBroadPurges removes everything but single articles and authors from the
// queue: the homepage, section pages and whole prefixes ("/article/"). It is for
// a shutdown during an outage, when nothing can wait any longer. A single page
// is still purged, because a retraction that never goes out stays public for
// weeks, but emptying the cache of every listing or article to refresh a footer
// would take the site down.
func (p *Purger) dropBroadPurges() {
	p.mu.Lock()
	defer p.mu.Unlock()
	var dropped []string
	for raw := range p.pending {
		u, err := url.Parse(raw)
		if err != nil {
			continue
		}
		// "/article/x" has a second segment; "/news", "/" and "/article/" do not.
		_, _, single := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/")
		if !single || strings.HasSuffix(u.Path, "/") {
			delete(p.pending, raw)
			dropped = append(dropped, raw)
		}
	}
	if len(dropped) > 0 {
		metrics.CDNPurgeURLs.WithLabelValues("dropped").Add(float64(len(dropped)))
		slog.Error("cdn purge: shutting down while the public origin is down; purge these by hand once it is back",
			"dropped", dropped)
	}
}
