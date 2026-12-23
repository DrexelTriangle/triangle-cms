package cdnpurge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeCloudflare struct {
	t      *testing.T
	mu     sync.Mutex
	calls  [][]string
	status []int // per call; 200 once exhausted
	body   string
	server *httptest.Server
}

func newFakeCloudflare(t *testing.T) *fakeCloudflare {
	f := &fakeCloudflare{t: t}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/zones/zone-1/purge_cache" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer tok" {
			t.Errorf("Authorization = %q", got)
		}
		var payload struct {
			Files    []string `json:"files"`
			Prefixes []string `json:"prefixes"`
			Tags     []string `json:"tags"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode: %v", err)
		}
		kinds := 0
		for _, n := range []int{len(payload.Files), len(payload.Prefixes), len(payload.Tags)} {
			if n > 0 {
				kinds++
			}
		}
		if kinds > 1 {
			t.Errorf("one request mixed purge types; Cloudflare takes one per call")
		}
		f.mu.Lock()
		// Recorded with a marker so tests can tell the purge types apart.
		var call []string
		for _, u := range payload.Files {
			call = append(call, "file:"+u)
		}
		for _, u := range payload.Prefixes {
			call = append(call, "prefix:"+u)
		}
		for _, tag := range payload.Tags {
			call = append(call, "tag:"+tag)
		}
		f.calls = append(f.calls, call)
		status := http.StatusOK
		if len(f.status) > 0 {
			status, f.status = f.status[0], f.status[1:]
		}
		body := f.body
		f.mu.Unlock()
		w.WriteHeader(status)
		if body == "" {
			body = fmt.Sprintf(`{"success":%t}`, status == http.StatusOK)
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeCloudflare) snapshot() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func newTestPurger(t *testing.T, f *fakeCloudflare, before func()) *Purger {
	t.Helper()
	p, err := New(Config{
		ZoneID: "zone-1", APIToken: "tok", SiteURL: "https://www.thetriangle.org",
		Endpoint: f.server.URL, Delay: 10 * time.Millisecond, BeforeFlush: before,
		// warm_test.go and hold_test.go cover these; never reach the real site.
		NoWarm: true, NoHold: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	p.backoff = time.Millisecond
	return p
}

func TestNilPurgerIsInert(t *testing.T) {
	var p *Purger
	if p.Enabled() {
		t.Fatal("nil purger reports enabled")
	}
	p.Enqueue("/x")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p.Run(ctx) // must return, not panic
}

func TestNewRejectsIncompleteConfig(t *testing.T) {
	for _, cfg := range []Config{
		{APIToken: "t", SiteURL: "https://www.thetriangle.org"},
		{ZoneID: "z", SiteURL: "https://www.thetriangle.org"},
		{ZoneID: "z", APIToken: "t", SiteURL: "www.thetriangle.org"},
		{ZoneID: "z", APIToken: "t", SiteURL: "ftp://www.thetriangle.org"},
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("New(%+v) succeeded", cfg)
		}
	}
}

func TestEnqueueResolvesPathsAndDropsForeignHosts(t *testing.T) {
	f := newFakeCloudflare(t)
	p := newTestPurger(t, f, nil)
	p.Enqueue(
		"/article/a",
		"/article/a", // duplicate
		"https://www.thetriangle.org/wp-content/uploads/2026/11/x.jpg",
		"https://WWW.thetriangle.org/news#frag",
		"https://delta.thetriangle.org/media/y.jpg", // other host: Cloudflare would reject the batch
		"https://example.com/z",
		"",
		"  ",
	)
	p.flush(context.Background(), true)

	calls := f.snapshot()
	if len(calls) != 1 {
		t.Fatalf("calls = %v, want one", calls)
	}
	want := []string{
		"prefix:www.thetriangle.org/article/a",
		"prefix:www.thetriangle.org/news",
		"prefix:www.thetriangle.org/wp-content/uploads/2026/11/x.jpg",
	}
	if !slices.Equal(calls[0], want) {
		t.Fatalf("purged %v, want %v", calls[0], want)
	}
}

// HTML pages on this zone are evicted only by a prefix purge, and the root may
// never be a prefix: "www.thetriangle.org/" would purge the whole site.
func TestSendUsesPrefixesExceptForTheRoot(t *testing.T) {
	f := newFakeCloudflare(t)
	p := newTestPurger(t, f, nil)
	p.Enqueue("/", "/article/fork", "/author/jane-doe")
	p.flush(context.Background(), true)

	calls := f.snapshot()
	if len(calls) != 2 {
		t.Fatalf("calls = %v, want a prefix call and a tag call", calls)
	}
	if want := []string{"prefix:www.thetriangle.org/article/fork", "prefix:www.thetriangle.org/author/jane-doe"}; !slices.Equal(calls[0], want) {
		t.Fatalf("prefix call = %v, want %v", calls[0], want)
	}
	// The root goes as the homepage's cache tag: never a prefix (the whole
	// site), and a URL purge evicts nothing for HTML on this zone.
	if want := []string{"tag:" + HomepageCacheTag}; !slices.Equal(calls[1], want) {
		t.Fatalf("root call = %v, want %v", calls[1], want)
	}
}

func TestFlushBatchesAtCloudflareLimit(t *testing.T) {
	f := newFakeCloudflare(t)
	p := newTestPurger(t, f, nil)
	for i := range BatchSize + 5 {
		p.Enqueue(fmt.Sprintf("/article/a%02d", i))
	}
	p.flush(context.Background(), true)
	calls := f.snapshot()
	if len(calls) != 2 || len(calls[0]) != BatchSize || len(calls[1]) != 5 {
		t.Fatalf("batch sizes = %d calls %v", len(calls), calls)
	}
}

func TestFlushRetriesServerErrorOnce(t *testing.T) {
	f := newFakeCloudflare(t)
	f.status = []int{http.StatusBadGateway}
	p := newTestPurger(t, f, nil)
	p.Enqueue("/article/a")
	p.flush(context.Background(), true)
	if calls := f.snapshot(); len(calls) != 2 {
		t.Fatalf("calls = %d, want a retry after the 502", len(calls))
	}
	if n := p.pendingCount(); n != 0 {
		t.Fatalf("%d urls requeued after the retry succeeded", n)
	}
}

func TestFlushRequeuesWhenRetryAlsoFails(t *testing.T) {
	f := newFakeCloudflare(t)
	f.status = []int{http.StatusTooManyRequests, http.StatusTooManyRequests}
	p := newTestPurger(t, f, nil)
	p.Enqueue("/article/a")
	p.flush(context.Background(), true)
	if n := p.pendingCount(); n != 1 {
		t.Fatalf("pending = %d, want the rate-limited url requeued", n)
	}
}

func TestFlushDoesNotRequeueClientError(t *testing.T) {
	f := newFakeCloudflare(t)
	f.status = []int{http.StatusForbidden}
	p := newTestPurger(t, f, nil)
	p.Enqueue("/article/a")
	p.flush(context.Background(), true)
	if calls := f.snapshot(); len(calls) != 1 {
		t.Fatalf("calls = %d, want no retry of a 403", len(calls))
	}
	if n := p.pendingCount(); n != 0 {
		t.Fatalf("pending = %d, a 403 would only fail again", n)
	}
}

func TestSuccessFalseIsAFailure(t *testing.T) {
	f := newFakeCloudflare(t)
	f.body = `{"success":false,"errors":[{"code":1234}]}`
	p := newTestPurger(t, f, nil)
	if err := p.send(context.Background(), []string{"https://www.thetriangle.org/"}); err == nil {
		t.Fatal("200 with success:false was treated as purged")
	}
}

func TestRunDebouncesAndCallsBeforeFlush(t *testing.T) {
	f := newFakeCloudflare(t)
	var before atomic.Int32
	p := newTestPurger(t, f, func() { before.Add(1) })
	p.delay = 50 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); p.Run(ctx) }()

	p.Enqueue("/article/a")
	p.Enqueue("/article/b") // inside the window: same flush
	deadline := time.Now().Add(2 * time.Second)
	for len(f.snapshot()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done

	// Purges are at-least-once: cancel() races the fake's response, and a batch
	// whose send ends in "context canceled" is requeued and sent again by the
	// shutdown drain (Cloudflare may or may not have processed it; a repeated
	// purge is harmless, a lost one leaves stale pages cached).
	calls := f.snapshot()
	if len(calls) == 0 || len(calls) > 2 || len(calls[0]) != 2 {
		t.Fatalf("calls = %v, want both urls in one call (at most repeated once by the drain)", calls)
	}
	for _, c := range calls[1:] {
		if !slices.Equal(c, calls[0]) {
			t.Fatalf("calls = %v: a repeat must be the same batch", calls)
		}
	}
	if got := before.Load(); got != int32(len(calls)) {
		t.Fatalf("BeforeFlush ran %d times for %d flushes", got, len(calls))
	}
}

func TestRunFlushesQueueOnShutdown(t *testing.T) {
	f := newFakeCloudflare(t)
	p := newTestPurger(t, f, nil)
	p.delay = time.Hour // the window never closes on its own

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); p.Run(ctx) }()
	p.Enqueue("/article/retraction")
	time.Sleep(10 * time.Millisecond)
	cancel()
	<-done

	if calls := f.snapshot(); len(calls) != 1 {
		t.Fatalf("calls = %v, want the queued url sent on shutdown", calls)
	}
}

func TestShutdownDrainDoesNotRequeue(t *testing.T) {
	f := newFakeCloudflare(t)
	f.status = []int{http.StatusBadGateway, http.StatusBadGateway}
	p := newTestPurger(t, f, nil)
	p.Enqueue("/article/a")
	p.drainOnShutdown(false)
	if n := p.pendingCount(); n != 0 {
		t.Fatalf("pending = %d after the final drain; nothing would ever send it", n)
	}
}

func TestEnqueueCapsQueue(t *testing.T) {
	f := newFakeCloudflare(t)
	p := newTestPurger(t, f, nil)
	for i := range MaxQueued + 10 {
		p.Enqueue(fmt.Sprintf("/article/%d", i))
	}
	if n := p.pendingCount(); n != MaxQueued {
		t.Fatalf("pending = %d, want capped at %d", n, MaxQueued)
	}
}

func (p *Purger) pendingCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.pending)
}
