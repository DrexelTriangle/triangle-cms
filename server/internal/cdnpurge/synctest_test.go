package cdnpurge

// Deterministic concurrency tests for the purge queue, run in a testing/synctest
// bubble: time is fake and only moves when every goroutine in the bubble is
// blocked, so each test pins an exact interleaving and asserts the exact fake
// time things happen at, with the production delays (5s debounce, 2s backoff,
// 30s hold retry, 15s request timeout) instead of shortened ones.
//
// Nothing here touches the network: under synctest a goroutine blocked on a
// socket is not "durably blocked", so time would not advance. Cloudflare, the
// origin's health check and the warmer's reads are in-memory RoundTrippers
// built on channels and fake-clock sleeps.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	dto "github.com/prometheus/client_model/go"

	"server/internal/metrics"
)

const stSite = "www.thetriangle.org"

// stCall is one purge call as the in-memory Cloudflare saw it.
type stCall struct {
	at     time.Duration // fake time since the bubble started
	items  []string      // "prefix:<host/path>" or "tag:<tag>"
	status int           // what it was answered with; 0 if its context ended first
}

// stInflight is a purge request held open until the test answers it.
type stInflight struct {
	at    time.Duration
	items []string
	reply chan int
}

// stCloudflare is the purge API. By default every call is answered 200 at
// once. status picks the answer by call index; hang makes a call block until
// its context ends; held, when set, hands each call to the test to answer.
type stCloudflare struct {
	start  time.Time
	status func(n int) int
	hang   func(n int) bool
	held   chan *stInflight

	mu    sync.Mutex
	calls []stCall
}

func newSTCloudflare() *stCloudflare { return &stCloudflare{start: time.Now()} }

func (c *stCloudflare) RoundTrip(r *http.Request) (*http.Response, error) {
	ctx := r.Context()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var payload struct {
		Prefixes []string `json:"prefixes"`
		Tags     []string `json:"tags"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		return nil, err
	}
	var items []string
	for _, p := range payload.Prefixes {
		items = append(items, "prefix:"+p)
	}
	for _, tag := range payload.Tags {
		items = append(items, "tag:"+tag)
	}
	at := time.Since(c.start)

	c.mu.Lock()
	n := len(c.calls)
	c.calls = append(c.calls, stCall{at: at, items: items})
	c.mu.Unlock()

	status := http.StatusOK
	if c.status != nil {
		status = c.status(n)
	}
	switch {
	case c.held != nil:
		in := &stInflight{at: at, items: items, reply: make(chan int, 1)}
		select {
		case c.held <- in:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		select {
		case status = <-in.reply:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	case c.hang != nil && c.hang(n):
		<-ctx.Done()
		return nil, ctx.Err()
	}

	c.mu.Lock()
	c.calls[n].status = status
	c.mu.Unlock()
	body := fmt.Sprintf(`{"success":%t}`, status == http.StatusOK)
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
}

func (c *stCloudflare) snapshot() []stCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.calls)
}

// purged counts how many accepted calls named each item.
func (c *stCloudflare) purged() map[string]int {
	got := map[string]int{}
	for _, call := range c.snapshot() {
		if call.status == http.StatusOK {
			for _, it := range call.items {
				got[it]++
			}
		}
	}
	return got
}

func (c *stCloudflare) times() []time.Duration {
	var out []time.Duration
	for _, call := range c.snapshot() {
		out = append(out, call.at)
	}
	return out
}

// stOrigin is the public site's health check. status maps the fake time of a
// check to its answer: 0 is a transport error, -1 hangs until the request's
// context ends.
type stOrigin struct {
	start  time.Time
	status func(at time.Duration) int

	mu     sync.Mutex
	checks []time.Duration
}

func newSTOrigin(status func(at time.Duration) int) *stOrigin {
	return &stOrigin{start: time.Now(), status: status}
}

func (o *stOrigin) RoundTrip(r *http.Request) (*http.Response, error) {
	at := time.Since(o.start)
	o.mu.Lock()
	o.checks = append(o.checks, at)
	o.mu.Unlock()
	switch s := o.status(at); s {
	case 0:
		return nil, fmt.Errorf("connection refused")
	case -1:
		<-r.Context().Done()
		return nil, r.Context().Err()
	default:
		return &http.Response{StatusCode: s, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: r}, nil
	}
}

func (o *stOrigin) times() []time.Duration {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.checks)
}

// stPurger builds a Purger with production timings on the in-memory
// transports. A nil origin turns holding off.
func stPurger(t *testing.T, cf *stCloudflare, origin *stOrigin) *Purger {
	t.Helper()
	cfg := Config{
		ZoneID: "zone-1", APIToken: "tok", SiteURL: "https://" + stSite,
		Endpoint:   "https://cloudflare.invalid/client/v4",
		HTTPClient: &http.Client{Transport: cf, Timeout: requestTimeout},
		NoWarm:     true,
		NoHold:     origin == nil,
	}
	if origin != nil {
		cfg.HealthClient = &http.Client{Transport: origin, Timeout: healthTimeout}
	}
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// stStart runs p in the bubble. stop cancels it and returns the fake time Run
// returned at.
func stStart(t *testing.T, p *Purger) (stop func() time.Duration) {
	t.Helper()
	start := time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	var returned time.Duration
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Run(ctx)
		returned = time.Since(start)
	}()
	t.Cleanup(func() { cancel(); <-done })
	return func() time.Duration {
		cancel()
		<-done
		return returned
	}
}

func pfx(path string) string { return "prefix:" + stSite + path }

func secs(ds ...float64) []time.Duration {
	out := make([]time.Duration, len(ds))
	for i, d := range ds {
		out[i] = time.Duration(d * float64(time.Second))
	}
	return out
}

// The debounce window, at its edge: a URL queued 1ns before expiry rides the
// same flush, which goes out at exactly 5s. A URL queued at the exact instant
// the timer fires lands either in that flush or in the next one 5s later --
// synctest leaves the order of simultaneous wakeups open, and -count=20
// exercises both -- but it is sent exactly once either way.
func TestSynctestDebounceBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cf := newSTCloudflare()
		p := stPurger(t, cf, nil)
		stStart(t, p)

		p.Enqueue("/article/a")
		time.Sleep(DefaultDelay - time.Nanosecond)
		synctest.Wait()
		if calls := cf.snapshot(); len(calls) != 0 {
			t.Fatalf("flushed before the window closed: %v", calls)
		}
		p.Enqueue("/article/b")
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		calls := cf.snapshot()
		if len(calls) != 1 || calls[0].at != DefaultDelay ||
			!slices.Equal(calls[0].items, []string{pfx("/article/a"), pfx("/article/b")}) {
			t.Fatalf("calls = %+v, want a and b in one call at 5s", calls)
		}

		// Now at 5s: c opens a window that closes at exactly 10s, and d is
		// queued at that same instant.
		p.Enqueue("/article/c")
		time.Sleep(DefaultDelay)
		p.Enqueue("/article/d")
		time.Sleep(DefaultDelay + time.Nanosecond)
		synctest.Wait()

		calls = cf.snapshot()[1:]
		if len(calls) == 0 || calls[0].at != 2*DefaultDelay || !slices.Contains(calls[0].items, pfx("/article/c")) {
			t.Fatalf("calls = %+v, want c at exactly 10s", calls)
		}
		switch {
		case len(calls) == 1 && slices.Equal(calls[0].items, []string{pfx("/article/c"), pfx("/article/d")}):
			// d beat the timer into the 10s flush.
		case len(calls) == 2 && slices.Equal(calls[0].items, []string{pfx("/article/c")}) &&
			calls[1].at == 3*DefaultDelay && slices.Equal(calls[1].items, []string{pfx("/article/d")}):
			// d arrived just after the 10s snapshot and woke a new window.
		default:
			t.Fatalf("calls after 5s = %+v", calls)
		}
		for item, n := range cf.purged() {
			if n != 1 {
				t.Errorf("%s purged %d times", item, n)
			}
		}
	})
}

// An edit saved while a flush is on the wire must be purged again after it:
// the in-flight call may already have been rendered against the old row. The
// queue was emptied when the flush started, so the save wakes a fresh window
// that opens only once the flush returns.
func TestSynctestEnqueueRacesInFlightFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cf := newSTCloudflare()
		cf.held = make(chan *stInflight)
		p := stPurger(t, cf, nil)
		stStart(t, p)

		p.Enqueue("/article/a")
		first := <-cf.held
		if first.at != 5*time.Second || !slices.Equal(first.items, []string{pfx("/article/a")}) {
			t.Fatalf("first call %+v", first)
		}
		time.Sleep(time.Second)
		p.Enqueue("/article/a", "/article/b") // saved mid-flush
		time.Sleep(time.Second)
		first.reply <- http.StatusOK // flush returns at 7s

		second := <-cf.held
		if second.at != 12*time.Second || !slices.Equal(second.items, []string{pfx("/article/a"), pfx("/article/b")}) {
			t.Fatalf("second call %+v, want a and b at 12s", second)
		}
		second.reply <- http.StatusOK

		time.Sleep(time.Minute)
		synctest.Wait()
		if got := len(cf.snapshot()); got != 2 {
			t.Fatalf("%d calls, want 2", got)
		}
		if got := cf.purged(); got[pfx("/article/a")] != 2 || got[pfx("/article/b")] != 1 {
			t.Fatalf("purged %v", got)
		}
	})
}

// A burst larger than a batch: all of it at 5s, in sorted 30-URL batches, the
// root split off as its cache tag, every URL exactly once.
func TestSynctestBurstBatching(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cf := newSTCloudflare()
		p := stPurger(t, cf, nil)
		stStart(t, p)

		want := map[string]int{"tag:" + HomepageCacheTag: 1}
		p.Enqueue("/")
		for i := range 65 {
			path := fmt.Sprintf("/article/%02d", i)
			p.Enqueue(path)
			want[pfx(path)] = 1
		}
		time.Sleep(time.Minute)
		synctest.Wait()

		calls := cf.snapshot()
		var sizes []int
		for _, c := range calls {
			if c.at != DefaultDelay {
				t.Errorf("call at %v, want 5s", c.at)
			}
			sizes = append(sizes, len(c.items))
		}
		// Batch 1 is the root plus 29 articles: two calls, prefixes then tag.
		if !slices.Equal(sizes, []int{29, 1, 30, 6}) {
			t.Fatalf("call sizes %v, want [29 1 30 6]", sizes)
		}
		if got := cf.purged(); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("purged %v", got)
		}
	})
}

// A 503 is retried once after exactly the 2s backoff; a second 503 puts the
// batch back, and the requeue's own 5s window sends it at 12s.
func TestSynctestRetryAndRequeueTiming(t *testing.T) {
	for _, c := range []struct {
		name   string
		status []int
		times  []time.Duration
	}{
		{"retry succeeds", []int{503, 200}, secs(5, 7)},
		{"retry fails, requeued", []int{503, 503, 200}, secs(5, 7, 12)},
		{"rate limited twice, then a 403 is dropped", []int{429, 429, 403}, secs(5, 7, 12)},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cf := newSTCloudflare()
				cf.status = func(n int) int {
					if n < len(c.status) {
						return c.status[n]
					}
					return http.StatusOK
				}
				p := stPurger(t, cf, nil)
				stStart(t, p)
				p.Enqueue("/article/a")
				time.Sleep(time.Hour)
				synctest.Wait()
				if got := cf.times(); !slices.Equal(got, c.times) {
					t.Fatalf("calls at %v, want %v", got, c.times)
				}
				if p.queued() != 0 {
					t.Fatalf("%d still queued", p.queued())
				}
			})
		})
	}
}

// Cloudflare accepting the connection and never answering: the 15s client
// timeout ends the call at 20s, the retry at 22s times out at 37s, and the
// requeued batch goes again at 42s.
func TestSynctestHungCloudflareTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cf := newSTCloudflare()
		cf.hang = func(n int) bool { return n < 2 }
		p := stPurger(t, cf, nil)
		stStart(t, p)
		p.Enqueue("/article/a")
		time.Sleep(time.Hour)
		synctest.Wait()
		if got, want := cf.times(), secs(5, 22, 42); !slices.Equal(got, want) {
			t.Fatalf("calls at %v, want %v", got, want)
		}
		if got := cf.purged(); got[pfx("/article/a")] != 1 {
			t.Fatalf("purged %v", got)
		}
	})
}

// The origin flapping around the 30s hold retry. Health is only sampled at 5s,
// 35s, 65s...; the purge goes out at the first sample that finds it up, an up
// window that falls between samples is missed by design, and a URL saved mid-
// hold joins the same single call rather than waking a second flush.
func TestSynctestOriginFlapsAcrossHoldRetry(t *testing.T) {
	for _, c := range []struct {
		name   string
		down   func(at time.Duration) bool
		checks []time.Duration
		calls  []stCall // at and items only
	}{
		{"up exactly at the retry", func(at time.Duration) bool { return at < 35*time.Second }, secs(5, 35),
			[]stCall{{at: 35 * time.Second, items: []string{pfx("/article/a"), pfx("/article/b")}}}},
		{"up 1ns after the retry", func(at time.Duration) bool { return at < 35*time.Second+1 }, secs(5, 35, 65),
			[]stCall{{at: 65 * time.Second, items: []string{pfx("/article/a"), pfx("/article/b")}}}},
		{"up only between samples", func(at time.Duration) bool {
			return !(at >= 20*time.Second && at < 30*time.Second) && at < 60*time.Second
		}, secs(5, 35, 65),
			[]stCall{{at: 65 * time.Second, items: []string{pfx("/article/a"), pfx("/article/b")}}}},
		// No hold at all: a sent at 5s, and b, saved after that flush, opens its
		// own window and is checked and sent at 15s.
		{"down only between samples", func(at time.Duration) bool {
			return at >= 1*time.Second && at < 4*time.Second
		}, secs(5, 15),
			[]stCall{{at: 5 * time.Second, items: []string{pfx("/article/a")}}, {at: 15 * time.Second, items: []string{pfx("/article/b")}}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cf := newSTCloudflare()
				origin := newSTOrigin(func(at time.Duration) int {
					if c.down(at) {
						return 530
					}
					return http.StatusOK
				})
				p := stPurger(t, cf, origin)
				stStart(t, p)

				p.Enqueue("/article/a")
				time.Sleep(10 * time.Second)
				p.Enqueue("/article/b")
				time.Sleep(time.Hour)
				synctest.Wait()

				if got := origin.times(); !slices.Equal(got, c.checks) {
					t.Fatalf("health checks at %v, want %v", got, c.checks)
				}
				calls := cf.snapshot()
				if !slices.EqualFunc(calls, c.calls, func(a, b stCall) bool {
					return a.at == b.at && slices.Equal(a.items, b.items)
				}) {
					t.Fatalf("calls = %+v, want %+v", calls, c.calls)
				}
				if got := cf.purged(); len(got) != 2 || got[pfx("/article/a")] != 1 || got[pfx("/article/b")] != 1 {
					t.Fatalf("purged %v", got)
				}
			})
		})
	}
}

// Shutdown at each point Run can be blocked, with the exact time the last
// flush goes out and Run returns.
func TestSynctestShutdown(t *testing.T) {
	broad := []string{"/", "/news", "/article/", "/article/retraction"}
	all := []string{pfx("/article/"), pfx("/article/retraction"), pfx("/news"), "tag:" + HomepageCacheTag}
	single := []string{pfx("/article/retraction")}

	for _, c := range []struct {
		name     string
		origin   func(at time.Duration) int // nil: holding off
		hang     bool                       // Cloudflare never answers
		cancelAt time.Duration
		sentAt   time.Duration
		returnAt time.Duration
		items    []string
		purged   bool
	}{
		{name: "mid-debounce, origin up", origin: func(time.Duration) int { return 200 },
			cancelAt: 2 * time.Second, sentAt: 2 * time.Second, returnAt: 2 * time.Second, items: all, purged: true},
		// The drain's health check gets 3s; slow is not taken as down when no
		// outage was known.
		{name: "mid-debounce, health check hangs", origin: func(time.Duration) int { return -1 },
			cancelAt: 2 * time.Second, sentAt: 5 * time.Second, returnAt: 5 * time.Second, items: all, purged: true},
		{name: "mid-hold, origin still down", origin: func(time.Duration) int { return 530 },
			cancelAt: 20 * time.Second, sentAt: 20 * time.Second, returnAt: 20 * time.Second, items: single, purged: true},
		// Known down, then the drain's check hangs: still treated as down.
		{name: "mid-hold, health check then hangs", origin: func(at time.Duration) int {
			if at < 10*time.Second {
				return 530
			}
			return -1
		}, cancelAt: 20 * time.Second, sentAt: 23 * time.Second, returnAt: 23 * time.Second, items: single, purged: true},
		// The drain gives a hung Cloudflare 7s and then gives up; the homepage
		// tag, a second call after the prefixes, is never attempted.
		{name: "mid-debounce, Cloudflare hangs", hang: true,
			cancelAt: time.Second, sentAt: time.Second, returnAt: 8 * time.Second, items: all[:3], purged: false},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cf := newSTCloudflare()
				if c.hang {
					cf.hang = func(int) bool { return true }
				}
				var origin *stOrigin
				if c.origin != nil {
					origin = newSTOrigin(c.origin)
				}
				p := stPurger(t, cf, origin)
				stop := stStart(t, p)
				p.Enqueue(broad...)
				time.Sleep(c.cancelAt)
				if got := stop(); got != c.returnAt {
					t.Errorf("Run returned at %v, want %v", got, c.returnAt)
				}
				calls := cf.snapshot()
				var items []string
				for _, call := range calls {
					if call.at != c.sentAt {
						t.Errorf("call at %v, want %v", call.at, c.sentAt)
					}
					items = append(items, call.items...)
				}
				slices.Sort(items)
				if !slices.Equal(items, c.items) {
					t.Fatalf("drained %v, want %v", items, c.items)
				}
				if accepted := len(cf.purged()) > 0; accepted != c.purged {
					t.Fatalf("accepted = %v, want %v", accepted, c.purged)
				}
				if p.queued() != 0 {
					t.Fatalf("%d left queued after Run returned", p.queued())
				}
			})
		})
	}
}

// The by-hand list logged for a shutdown during an outage leaves out
// credentials too.
func TestDroppedBroadPurgesLogNoCredentials(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(old)

	p := stPurger(t, newSTCloudflare(), nil)
	p.Enqueue("https://editor:hunter2@" + stSite + "/a.jpg?token=s3cret")
	p.dropBroadPurges()
	out := logs.String()
	if strings.Contains(out, "hunter2") || strings.Contains(out, "s3cret") {
		t.Error("a credential from a queued url reached the log")
	}
	if !strings.Contains(out, `"dropped":["https://`+stSite+`/a.jpg"]`) {
		t.Errorf("dropped address not logged: %s", out)
	}
}

// The drain's slowest useful path fits its deadline: the health check hangs for
// its 3s, Cloudflare rejects the first call, and the retry goes out after the
// 2s backoff.
func TestSynctestDrainDeadlineFitsHealthCheckAndRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cf := newSTCloudflare()
		cf.status = func(n int) int {
			if n == 0 {
				return http.StatusServiceUnavailable
			}
			return http.StatusOK
		}
		p := stPurger(t, cf, newSTOrigin(func(time.Duration) int { return -1 }))
		p.Enqueue("/article/a")
		p.drainOnShutdown(false)
		if got, want := cf.times(), secs(3, 5); !slices.Equal(got, want) {
			t.Errorf("calls at %v, want %v", got, want)
		}
		if got := cf.purged()[pfx("/article/a")]; got != 1 {
			t.Errorf("purged %d times, want 1", got)
		}
	})
}

// A deploy that lands while a flush is in progress must not lose that flush:
// Run's own comment promises the shutdown "does not swallow the last save".
func TestSynctestShutdownMidFlushLosesNothing(t *testing.T) {
	// Regression test: flush() used to skip the requeue once ctx was cancelled,
	// so a shutdown mid-send or mid-backoff lost every URL of that flush.
	for _, c := range []struct {
		name string
		// cancel ends Run's context at the right moment and returns once it has.
		midRetry bool
	}{
		{name: "batch in flight"},
		{name: "during retry backoff", midRetry: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cf := newSTCloudflare()
				cf.held = make(chan *stInflight)
				p := stPurger(t, cf, nil)
				stop := stStart(t, p)

				want := map[string]int{}
				for i := range 65 {
					path := fmt.Sprintf("/article/%02d", i)
					p.Enqueue(path)
					want[pfx(path)] = 1
				}
				first := <-cf.held
				if c.midRetry {
					first.reply <- http.StatusServiceUnavailable
					time.Sleep(time.Second) // inside the 2s backoff
				}

				// Answer everything from here on, so the drain can succeed.
				stopAnswering := make(chan struct{})
				answered := make(chan struct{})
				go func() {
					defer close(answered)
					for {
						select {
						case in := <-cf.held:
							in.reply <- http.StatusOK
						case <-stopAnswering:
							return
						}
					}
				}()
				stop()
				close(stopAnswering)
				<-answered

				if got := cf.purged(); fmt.Sprint(got) != fmt.Sprint(want) {
					t.Fatalf("after shutdown, purged %d of %d urls: %v", len(got), len(want), got)
				}
			})
		})
	}
}

// purgeCount reads the cdn_purge_urls_total counter for one result.
func purgeCount(t *testing.T, result string) int {
	t.Helper()
	var m dto.Metric
	if err := metrics.CDNPurgeURLs.WithLabelValues(result).Write(&m); err != nil {
		t.Fatal(err)
	}
	return int(m.GetCounter().GetValue())
}

// When a flush is cut off, every URL it took must be accounted for. The
// shutdown drain has no later flush to hand URLs to, so each one Cloudflare
// didn't confirm is counted and logged as failed, exactly once, and its address
// is logged once so it can be purged by hand. A cancelled ordinary flush
// requeues them instead: only the batch whose call errored counts as failed,
// and no addresses are logged.
func TestSynctestCutOffFlushAccountsForEveryURL(t *testing.T) {
	const total = 90 // three batches
	ok := func(int) int { return http.StatusOK }
	for _, c := range []struct {
		name                   string
		requeue                bool
		hang                   func(n int) bool
		status                 func(n int) int
		purged, failed, queued int
	}{
		{name: "drain, every call hangs", hang: func(int) bool { return true }, status: ok,
			failed: total},
		{name: "drain, hangs after one batch", hang: func(n int) bool { return n > 0 }, status: ok,
			purged: BatchSize, failed: total - BatchSize},
		{name: "drain, last batch hangs", hang: func(n int) bool { return n == 2 }, status: ok,
			purged: 2 * BatchSize, failed: BatchSize},
		// A 4xx is already counted when its call fails; the cut-off must not
		// count it again.
		{name: "drain, rejected batch then hang", hang: func(n int) bool { return n > 0 },
			status: func(int) int { return http.StatusForbidden }, failed: total},
		// 503, then the retry after the 2s backoff hangs.
		{name: "drain, server error then hang", hang: func(n int) bool { return n > 0 },
			status: func(int) int { return http.StatusServiceUnavailable }, failed: total},
		{name: "ordinary flush, every call hangs", requeue: true, hang: func(int) bool { return true }, status: ok,
			failed: BatchSize, queued: total},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs bytes.Buffer
				old := slog.Default()
				slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
				defer slog.SetDefault(old)

				cf := newSTCloudflare()
				cf.hang, cf.status = c.hang, c.status
				p := stPurger(t, cf, nil)
				for i := range total {
					p.Enqueue(fmt.Sprintf("/article/%02d", i))
				}
				purged, failed := purgeCount(t, "purged"), purgeCount(t, "failed")
				start := time.Now()
				if c.requeue {
					ctx, cancel := context.WithTimeout(context.Background(), time.Second)
					defer cancel()
					p.flush(ctx, true)
				} else {
					p.drainOnShutdown(false)
					if took := time.Since(start); took != drainTimeout {
						t.Errorf("drain took %v, want its %v deadline", took, drainTimeout)
					}
				}

				if got := purgeCount(t, "purged") - purged; got != c.purged {
					t.Errorf("counted %d purged, want %d", got, c.purged)
				}
				if got := purgeCount(t, "failed") - failed; got != c.failed {
					t.Errorf("counted %d failed, want %d", got, c.failed)
				}
				if got := p.queued(); got != c.queued {
					t.Errorf("%d queued, want %d", got, c.queued)
				}
				logged, givenUp := readPurgeLogs(t, &logs)
				if logged != c.failed {
					t.Errorf("logged %d failed, want %d", logged, c.failed)
				}
				var want []string
				if !c.requeue {
					confirmed := cf.purged()
					for i := range total {
						path := fmt.Sprintf("/article/%02d", i)
						if confirmed[pfx(path)] == 0 {
							want = append(want, "https://"+stSite+path)
						}
					}
				}
				slices.Sort(givenUp)
				if !slices.Equal(givenUp, want) {
					t.Errorf("logged %d addresses to purge by hand, want %d: %v", len(givenUp), len(want), givenUp)
				}
			})
		})
	}
}

// readPurgeLogs returns the URL count over the "cdn purge failed" lines and
// every address logged for purging by hand. It fails on a line Docker would
// split: its log drivers cut at 16 KiB.
func readPurgeLogs(t *testing.T, logs *bytes.Buffer) (failed int, givenUp []string) {
	t.Helper()
	for raw := range bytes.Lines(logs.Bytes()) {
		if len(raw) > 16<<10 {
			t.Errorf("log line of %d bytes, over Docker's 16 KiB", len(raw))
		}
		var line struct {
			Msg     string   `json:"msg"`
			URLs    int      `json:"urls"`
			GivenUp []string `json:"given_up"`
		}
		if err := json.Unmarshal(raw, &line); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(line.Msg, "cdn purge failed") {
			failed += line.URLs
		}
		givenUp = append(givenUp, line.GivenUp...)
	}
	return failed, givenUp
}

// The by-hand list names what was queued, prefixes and the homepage included,
// without the parts of a URL that can hold a secret, and long addresses are
// spread over several lines.
func TestGivenUpAddresses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
		defer slog.SetDefault(old)

		cf := newSTCloudflare()
		cf.hang = func(int) bool { return true }
		p := stPurger(t, cf, nil)
		p.Enqueue("/", "/article/", "https://editor:hunter2@"+stSite+"/img/a.jpg?token=s3cret")
		want := []string{"https://" + stSite + "/", "https://" + stSite + "/article/", "https://" + stSite + "/img/a.jpg"}
		for i := range 40 {
			// Each \u00e9 is six bytes once escaped.
			path := fmt.Sprintf("/article/%02d-", i)
			p.Enqueue(path + strings.Repeat("\u00e9", 200))
			want = append(want, "https://"+stSite+path+strings.Repeat("%C3%A9", 200))
		}
		p.drainOnShutdown(false)

		if out := logs.String(); strings.Contains(out, "hunter2") || strings.Contains(out, "s3cret") {
			t.Error("a credential from a queued url reached the log")
		}
		_, givenUp := readPurgeLogs(t, &logs)
		slices.Sort(givenUp)
		slices.Sort(want)
		if !slices.Equal(givenUp, want) {
			t.Errorf("logged %d addresses, want %d: %v", len(givenUp), len(want), givenUp)
		}
	})
}

// warmTransport is the edge as the warmer reads it: each page takes 1s.
type warmTransport struct {
	start time.Time

	mu       sync.Mutex
	inFlight int
	maxIn    int
	starts   map[time.Duration][]string
}

func (w *warmTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	at := time.Since(w.start)
	w.mu.Lock()
	w.inFlight++
	w.maxIn = max(w.maxIn, w.inFlight)
	w.starts[at] = append(w.starts[at], r.URL.Path)
	w.mu.Unlock()

	time.Sleep(time.Second)

	w.mu.Lock()
	w.inFlight--
	w.mu.Unlock()
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: r}, nil
}

// The warmer: 2s after the accepted purge, only single pages, at most four at
// a time -- ten 1s reads start at 7s, 8s and 9s in groups of 4, 4 and 2 -- and
// it outlives neither its reads nor Run.
func TestSynctestWarmerPacing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cf := newSTCloudflare()
		wt := &warmTransport{start: time.Now(), starts: map[time.Duration][]string{}}
		p, err := New(Config{
			ZoneID: "zone-1", APIToken: "tok", SiteURL: "https://" + stSite,
			Endpoint:   "https://cloudflare.invalid/client/v4",
			HTTPClient: &http.Client{Transport: cf}, WarmClient: &http.Client{Transport: wt}, NoHold: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		stop := stStart(t, p)

		p.Enqueue("/", "/article/", "/wp-content/uploads/a.jpg")
		for i := range 9 {
			p.Enqueue(fmt.Sprintf("/article/%d", i))
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		stop()

		wt.mu.Lock()
		defer wt.mu.Unlock()
		if wt.maxIn != warmConcurrency {
			t.Errorf("%d reads at once, want %d", wt.maxIn, warmConcurrency)
		}
		var pages []string
		for at, got := range wt.starts {
			want := map[time.Duration]int{7 * time.Second: 4, 8 * time.Second: 4, 9 * time.Second: 2}[at]
			if len(got) != want {
				t.Errorf("%d reads started at %v, want %d", len(got), at, want)
			}
			pages = append(pages, got...)
		}
		slices.Sort(pages)
		wantPages := []string{"/", "/article/0", "/article/1", "/article/2", "/article/3", "/article/4",
			"/article/5", "/article/6", "/article/7", "/article/8"}
		if !slices.Equal(pages, wantPages) {
			t.Fatalf("warmed %v, want %v", pages, wantPages)
		}
	})
}
