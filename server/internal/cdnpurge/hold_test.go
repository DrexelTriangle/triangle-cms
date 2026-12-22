package cdnpurge

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// originTransport is the public site as the health check sees it: status 0 is a
// transport error. No test reaches the real site.
type originTransport struct {
	status atomic.Int32
	hits   atomic.Int32
	path   atomic.Value
}

func (o *originTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	o.hits.Add(1)
	o.path.Store(r.URL.String())
	status := int(o.status.Load())
	if status == 0 {
		return nil, errors.New("connection refused")
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: r}, nil
}

func newHoldingPurger(t *testing.T, f *fakeCloudflare, status int) (*Purger, *originTransport) {
	t.Helper()
	origin := &originTransport{}
	origin.status.Store(int32(status))
	p := newTestPurger(t, f, nil)
	p.health = &http.Client{Transport: origin}
	p.holdRetry = 5 * time.Millisecond
	return p, origin
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestOriginDown(t *testing.T) {
	f := newFakeCloudflare(t)
	for status, want := range map[int]bool{
		0:   true, // Cloudflare or the network unreachable
		502: true,
		530: true, // tunnel gone
		503: true, // Scalene up, its CMS reads failing
		200: false,
		404: false, // a Scalene that predates the health path
		302: false,
		403: false,
	} {
		p, origin := newHoldingPurger(t, f, status)
		if got := p.originDown(context.Background()); got != want {
			t.Errorf("status %d: originDown = %v, want %v", status, got, want)
		}
		if got := origin.path.Load(); got != "https://www.thetriangle.org"+HealthPath {
			t.Errorf("checked %v", got)
		}
	}
}

// The failure this exists for: an editor saves while the web host is down. The
// cached page must survive the outage, and the purge must still go out after.
func TestRunHoldsPurgesUntilOriginReturns(t *testing.T) {
	f := newFakeCloudflare(t)
	p, origin := newHoldingPurger(t, f, 530)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); p.Run(ctx) }()
	defer func() { cancel(); <-done }()

	p.Enqueue("/article/a")
	waitUntil(t, "several health checks", func() bool { return origin.hits.Load() >= 3 })
	p.Enqueue("/article/b") // saved mid-outage
	if calls := f.snapshot(); len(calls) != 0 {
		t.Fatalf("purged %v while the origin was down", calls)
	}

	origin.status.Store(200)
	waitUntil(t, "the held purge", func() bool { return len(f.snapshot()) == 1 })
	if calls := f.snapshot(); len(calls[0]) != 2 {
		t.Fatalf("calls = %v, want both held urls in one call", calls)
	}
}

// A deploy during an outage: a retraction still goes out, but nothing empties
// the cache of every article or the homepage.
func TestShutdownDuringOutageSendsOnlySinglePages(t *testing.T) {
	f := newFakeCloudflare(t)
	p, origin := newHoldingPurger(t, f, 530)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); p.Run(ctx) }()
	p.Enqueue("/", "/news", "/article/", "/author/", "/article/retraction")
	waitUntil(t, "the hold", func() bool { return origin.hits.Load() >= 2 })
	cancel()
	<-done

	calls := f.snapshot()
	if len(calls) != 1 || len(calls[0]) != 1 || calls[0][0] != "prefix:www.thetriangle.org/article/retraction" {
		t.Fatalf("calls = %v, want only the single article", calls)
	}
}

// hangingTransport never answers within any deadline.
type hangingTransport struct{}

func (hangingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

// A slow answer at shutdown loses no purges, unless the outage was already known.
func TestShutdownWithSlowHealthCheck(t *testing.T) {
	for _, c := range []struct {
		held bool
		want int
	}{{false, 2}, {true, 1}} {
		t.Run(strconv.FormatBool(c.held), func(t *testing.T) {
			t.Parallel()
			f := newFakeCloudflare(t)
			p := newTestPurger(t, f, nil)
			p.health = &http.Client{Transport: hangingTransport{}}
			p.Enqueue("/article/", "/article/retraction")
			p.drainOnShutdown(c.held)
			calls := f.snapshot()
			if len(calls) != 1 || len(calls[0]) != c.want {
				t.Fatalf("calls = %v, want one with %d entries", calls, c.want)
			}
		})
	}
}

// The emergency purge is an explicit decision and is never held.
func TestPurgeSiteIgnoresHold(t *testing.T) {
	f := newFakeCloudflare(t)
	p, origin := newHoldingPurger(t, f, 530)
	if err := p.PurgeSite(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.snapshot()) != 1 || origin.hits.Load() != 0 {
		t.Fatalf("calls = %v, health checks = %d", f.snapshot(), origin.hits.Load())
	}
}

func TestSurvivedPurge(t *testing.T) {
	for _, c := range []struct {
		status, age string
		want        bool
	}{
		{"HIT", "86400", true},
		{"HIT", "2", false}, // another reader refilled it first
		{"MISS", "", false},
		{"HIT", "", false},
		{"EXPIRED", "86400", false},
	} {
		h := http.Header{}
		h.Set("CF-Cache-Status", c.status)
		h.Set("Age", c.age)
		if got := survivedPurge(h); got != c.want {
			t.Errorf("%s age %q: %v, want %v", c.status, c.age, got, c.want)
		}
	}
}
