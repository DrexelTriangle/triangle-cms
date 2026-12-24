package cdnpurge

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// queuedPage is one thing the CMS may queue, with what the documented rules say
// must reach Cloudflare for it.
type queuedPage struct {
	raw    string
	sent   string // "" when it must be ignored
	single bool   // still purged at shutdown during an outage
}

func randomQueuedPage(r *rand.Rand) queuedPage {
	const site = "www.thetriangle.org"
	slug := fmt.Sprintf("s-%d", r.IntN(60))
	pages := []queuedPage{
		{raw: "/article/" + slug, sent: "prefix:" + site + "/article/" + slug, single: true},
		{raw: "https://WWW.TheTriangle.org/article/" + slug + "#c", sent: "prefix:" + site + "/article/" + slug, single: true},
		{raw: " /author/" + slug + " ", sent: "prefix:" + site + "/author/" + slug, single: true},
		{raw: "/" + slug, sent: "prefix:" + site + "/" + slug},
		{raw: "/article/", sent: "prefix:" + site + "/article/"},
		{raw: "/", sent: "tag:" + HomepageCacheTag},
		{raw: "https://" + site, sent: "tag:" + HomepageCacheTag},
		{raw: "https://delta.thetriangle.org/" + slug},
		{raw: "//example.com/" + slug},
		{raw: "  "},
	}
	return pages[r.IntN(len(pages))]
}

// Everything queued is purged, nothing else is, and every call is one
// Cloudflare accepts. A page missed here stays stale for up to a month; one too
// many can empty the cache.
func TestProperty_FlushSendsExactlyWhatWasQueued(t *testing.T) {
	for seed := range uint64(300) {
		r := rand.New(rand.NewPCG(seed, 0))
		f := newFakeCloudflare(t)
		p := newTestPurger(t, f, nil)

		outage := r.IntN(2) == 0
		want := map[string]bool{}
		var queued []string
		for range r.IntN(4 * BatchSize) {
			page := randomQueuedPage(r)
			queued = append(queued, page.raw)
			if page.sent != "" && (page.single || !outage) {
				want[page.sent] = true
			}
		}
		p.Enqueue(queued...)
		if outage {
			p.dropBroadPurges()
		}
		p.flush(context.Background(), false)

		var sent []string
		for _, call := range f.snapshot() {
			if len(call) == 0 || len(call) > BatchSize {
				t.Fatalf("seed %d: one call carried %d items, limit %d", seed, len(call), BatchSize)
			}
			sent = append(sent, call...)
		}
		// The root can be queued under two spellings that land in different
		// batches, so its tag may go twice; that is harmless.
		slices.Sort(sent)
		if got, all := slices.Compact(slices.Clone(sent)), slices.Sorted(maps.Keys(want)); !slices.Equal(got, all) {
			t.Fatalf("seed %d (outage %v): queued %q\n sent %q\n want %q", seed, outage, queued, got, all)
		}
		for i := 1; i < len(sent); i++ {
			if sent[i] == sent[i-1] && !strings.HasPrefix(sent[i], "tag:") {
				t.Fatalf("seed %d: %s sent twice", seed, sent[i])
			}
		}
		f.server.Close()
	}
}
