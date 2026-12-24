package cdnpurge

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// capturePurges answers every Cloudflare call in memory and records the purge
// bodies, so the fuzzer can drive the real send path without a socket.
type capturePurges struct {
	mu     sync.Mutex
	bodies []map[string][]string
}

func (c *capturePurges) RoundTrip(r *http.Request) (*http.Response, error) {
	var body map[string][]string
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.bodies = append(c.bodies, body)
	c.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{"success":true}`)),
		Header:     http.Header{},
		Request:    r,
	}, nil
}

const fuzzSiteHost = "www.thetriangle.org"

// FuzzResolveAndSend checks the two things that keep an editor's save from
// purging the wrong cache: a queued URL never names a host other than the
// site's (Cloudflare rejects the whole batch, or worse, another zone's page is
// evicted), and nothing other than the root ever becomes the site-wide prefix
// "www.thetriangle.org/", which would purge every page and image at once.
func FuzzResolveAndSend(f *testing.F) {
	for _, seed := range []string{
		"/article/a",
		"https://www.thetriangle.org/wp-content/uploads/2026/11/x.jpg",
		"https://WWW.thetriangle.org/news#frag",
		"https://delta.thetriangle.org/media/y.jpg",
		"https://example.com/z",
		"",
		"  ",
		"/",
		"/author/jane-doe",
		"/article/",
		"//evil.example/x",
		"https://www.thetriangle.org@evil.example/",
		"https://evil.example@www.thetriangle.org/",
		"/./",
		"/a/../",
		"?page=2",
		"//",
		"/%2F",
		"https://www.thetriangle.org:443/x",
	} {
		f.Add(seed)
	}

	capture := &capturePurges{}
	p, err := New(Config{
		ZoneID: "zone-1", APIToken: "tok", SiteURL: "https://" + fuzzSiteHost,
		HTTPClient: &http.Client{Transport: capture},
		NoWarm:     true, NoHold: true,
	})
	if err != nil {
		f.Fatal(err)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		resolved, ok := p.resolve(raw)
		if !ok {
			return
		}

		u, err := url.Parse(resolved)
		if err != nil {
			t.Fatalf("resolve(%q) = %q, which does not parse: %v", raw, resolved, err)
		}
		if u.Host != fuzzSiteHost {
			t.Fatalf("resolve(%q) = %q targets host %q, want %q", raw, resolved, u.Host, fuzzSiteHost)
		}
		// The scheme is not checked: "ftp://www.thetriangle.org/x" resolves
		// as itself, which is harmless because the prefix sent to Cloudflare
		// is host + path and carries no scheme.
		if u.Fragment != "" {
			t.Fatalf("resolve(%q) = %q kept a fragment", raw, resolved)
		}
		// Resolving an already-resolved URL must purge the same thing. The
		// string itself may differ: the input is TrimSpace'd, so a query
		// ending in a space ("? #") loses it on the second pass, and the
		// query is never part of what is purged.
		again, ok := p.resolve(resolved)
		if !ok {
			t.Fatalf("resolve(%q) = %q, which resolve then refuses", raw, resolved)
		}
		if u2, err := url.Parse(again); err != nil || u2.Host != u.Host || u2.EscapedPath() != u.EscapedPath() {
			t.Fatalf("resolve not stable: %q -> %q -> %q", raw, resolved, again)
		}

		capture.mu.Lock()
		capture.bodies = nil
		capture.mu.Unlock()
		if err := p.send(context.Background(), []string{resolved}); err != nil {
			t.Fatalf("send(%q): %v", resolved, err)
		}
		capture.mu.Lock()
		defer capture.mu.Unlock()
		if len(capture.bodies) != 1 {
			t.Fatalf("send(%q) made %d calls, want 1", resolved, len(capture.bodies))
		}
		body := capture.bodies[0]
		if len(body) != 1 {
			t.Fatalf("send(%q) mixed purge types: %v", resolved, body)
		}
		if tags, isTag := body["tags"]; isTag {
			if len(tags) != 1 || tags[0] != HomepageCacheTag {
				t.Fatalf("send(%q) tags = %v", resolved, tags)
			}
			if u.Path != "" && u.Path != "/" {
				t.Fatalf("send(%q) purged the homepage tag for a non-root path %q", resolved, u.Path)
			}
			return
		}
		prefixes := body["prefixes"]
		if len(prefixes) != 1 {
			t.Fatalf("send(%q) = %v, want one prefix", resolved, body)
		}
		prefix := prefixes[0]
		if !strings.HasPrefix(prefix, fuzzSiteHost+"/") {
			t.Fatalf("send(%q) prefix %q is not under %s/", resolved, prefix, fuzzSiteHost)
		}
		if prefix == fuzzSiteHost+"/" {
			t.Fatalf("send(%q) sent the whole-site prefix %q", resolved, prefix)
		}
	})
}
