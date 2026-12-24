package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"server/internal/cdnpurge"
	db "server/internal/database"
)

// purgeRecorder is a fake Cloudflare zone that records every URL purged.
type purgeRecorder struct {
	mu   sync.Mutex
	urls []string
}

func (p *purgeRecorder) got() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := slices.Clone(p.urls)
	slices.Sort(out)
	return slices.Compact(out)
}

// installTestPurger points the handlers at a running purger backed by a fake
// Cloudflare, and returns the recorder plus a func that waits out one flush.
func installTestPurger(t *testing.T) (*purgeRecorder, func()) {
	t.Helper()
	rec := &purgeRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Files    []string `json:"files"`
			Prefixes []string `json:"prefixes"`
			Tags     []string `json:"tags"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		rec.mu.Lock()
		rec.urls = append(rec.urls, payload.Files...)
		// Prefixes carry no scheme; record them as the URL they evict.
		for _, p := range payload.Prefixes {
			rec.urls = append(rec.urls, "https://"+p)
		}
		// The homepage tag evicts the homepage; record it as that URL.
		for _, tag := range payload.Tags {
			if tag == cdnpurge.HomepageCacheTag {
				rec.urls = append(rec.urls, "https://www.thetriangle.org/")
			} else {
				rec.urls = append(rec.urls, "tag:"+tag)
			}
		}
		rec.mu.Unlock()
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	const delay = 20 * time.Millisecond
	p, err := cdnpurge.New(cdnpurge.Config{
		ZoneID: "z", APIToken: "t", SiteURL: "https://www.thetriangle.org",
		Endpoint: srv.URL, Delay: delay, NoWarm: true, NoHold: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); p.Run(ctx) }()
	SetCDNPurger(p)
	t.Cleanup(func() {
		SetCDNPurger(nil)
		cancel()
		<-done
		srv.Close()
	})
	return rec, func() { time.Sleep(10 * delay) }
}

func seedPurgeTaxonomy(t *testing.T, conn *sql.DB) {
	t.Helper()
	ctx := context.Background()
	if _, err := conn.ExecContext(ctx, "DELETE FROM site_taxonomy"); err != nil {
		t.Fatalf("clear taxonomy: %v", err)
	}
	for i, row := range []struct{ kind, slug, title, parent string }{
		{"section", "news", "News", ""},
		{"subsection", "campus", "Campus", "news"},
		{"section", "sports", "Sports", ""},
		{"section", "opinion", "Opinion", ""},
	} {
		var parent any
		if row.parent != "" {
			parent = row.parent
		}
		if _, err := conn.ExecContext(ctx,
			// article_count 1: the seeded article is counted, and the handlers
			// decrement on refile/delete.
			"INSERT INTO site_taxonomy (id, kind, slug, canonical_title, parent_slug, article_count) VALUES (?, ?, ?, ?, ?, 1)",
			i+1, row.kind, row.slug, row.title, parent,
		); err != nil {
			t.Fatalf("insert %s: %v", row.slug, err)
		}
	}
	if err := db.RefreshCategoryAliases(ctx, conn); err != nil {
		t.Fatalf("refresh aliases: %v", err)
	}
}

func seedPurgeArticle(t *testing.T, conn *sql.DB, slug string, live bool) int64 {
	t.Helper()
	ctx := context.Background()
	var pub any
	if live {
		pub = time.Now().UTC().Add(-time.Hour).Format("2006-01-02 15:04:05")
	}
	res, err := conn.ExecContext(ctx,
		"INSERT INTO articles (title, slug, `text`, categories, pub_date, photo_url) VALUES (?, ?, ?, ?, ?, ?)",
		"Title", slug, "Body", `["Campus"]`, pub, "https://www.thetriangle.org/wp-content/uploads/2026/11/lead.jpg",
	)
	if err != nil {
		t.Fatalf("seed article: %v", err)
	}
	id, _ := res.LastInsertId()
	if err := db.ReplaceArticleCategories(ctx, conn, id, []string{"Campus"}); err != nil {
		t.Fatalf("index categories: %v", err)
	}
	authorRes, err := conn.ExecContext(ctx, "INSERT INTO authors (login, display_name) VALUES (?, ?)", "jane-doe", "Jane Doe")
	if err != nil {
		t.Fatalf("seed author: %v", err)
	}
	authorID, _ := authorRes.LastInsertId()
	if _, err := conn.ExecContext(ctx, "INSERT INTO articles_authors (articles_id, author_id) VALUES (?, ?)", id, authorID); err != nil {
		t.Fatalf("link author: %v", err)
	}
	return id
}

// A retitled, refiled article must leave no stale page behind: the old slug,
// the old section and its parent, the new section, the byline and the homepage.
func TestCDNPurge_PatchPurgesOldAndNewSurface(t *testing.T) {
	conn := articlePatchTestDB(t)
	seedPurgeTaxonomy(t, conn)
	id := seedPurgeArticle(t, conn, "old-slug", true)
	rec, waitFlush := installTestPurger(t)

	w := httptest.NewRecorder()
	PatchArticle(conn).ServeHTTP(w, patchArticleRequestWithID("old-slug", id, `{"slug":"new-slug","categories":["Sports"]}`))
	if w.Code != http.StatusNoContent {
		t.Fatalf("patch status = %d: %s", w.Code, w.Body.String())
	}
	waitFlush()

	want := []string{
		"https://www.thetriangle.org/",
		"https://www.thetriangle.org/article/new-slug",
		"https://www.thetriangle.org/article/old-slug",
		"https://www.thetriangle.org/author/jane-doe",
		"https://www.thetriangle.org/campus",
		"https://www.thetriangle.org/news",
		"https://www.thetriangle.org/sports",
		"https://www.thetriangle.org/wp-content/uploads/2026/11/lead.jpg",
	}
	if got := rec.got(); !slices.Equal(got, want) {
		t.Fatalf("purged\n  %v\nwant\n  %v", got, want)
	}
}

// Section pages are cached for a week and link to their children, so renaming a
// subsection has to evict them all, including the address it just left.
func TestCDNPurge_TaxonomyRenamePurgesSectionPages(t *testing.T) {
	conn := articlePatchTestDB(t)
	seedPurgeTaxonomy(t, conn)
	// A row still counted as in use cannot be renamed.
	if _, err := conn.Exec("UPDATE site_taxonomy SET article_count = 0 WHERE slug = 'campus'"); err != nil {
		t.Fatal(err)
	}
	rec, waitFlush := installTestPurger(t)

	req := httptest.NewRequest(http.MethodPut, "/v1/taxonomy/subsection/campus",
		strings.NewReader(`{"slug":"campus-life","canonical_title":"Campus Life","parent_slug":"news"}`))
	req.SetPathValue("type", "subsection")
	req.SetPathValue("slug", "campus")
	w := httptest.NewRecorder()
	PutTaxonomyItem(conn).ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("put status = %d: %s", w.Code, w.Body.String())
	}
	waitFlush()

	want := []string{
		"https://www.thetriangle.org/campus",
		"https://www.thetriangle.org/campus-life",
		"https://www.thetriangle.org/news",
		"https://www.thetriangle.org/opinion",
		"https://www.thetriangle.org/sports",
	}
	if got := rec.got(); !slices.Equal(got, want) {
		t.Fatalf("purged\n  %v\nwant\n  %v", got, want)
	}
}

func TestCDNPurge_DraftEditPurgesNothing(t *testing.T) {
	conn := articlePatchTestDB(t)
	seedPurgeTaxonomy(t, conn)
	id := seedPurgeArticle(t, conn, "a-draft", false)
	rec, waitFlush := installTestPurger(t)

	w := httptest.NewRecorder()
	PatchArticle(conn).ServeHTTP(w, patchArticleRequestWithID("a-draft", id, `{"content":"New body"}`))
	if w.Code != http.StatusNoContent {
		t.Fatalf("patch status = %d: %s", w.Code, w.Body.String())
	}
	waitFlush()
	if got := rec.got(); len(got) != 0 {
		t.Fatalf("editing a draft purged %v", got)
	}
}

// Unpublishing is the case that matters most: a retraction has to come off
// the public site now, not when the 30-minute s-maxage runs out.
func TestCDNPurge_DeletePurgesTheArticle(t *testing.T) {
	conn := articlePatchTestDB(t)
	seedPurgeTaxonomy(t, conn)
	id := seedPurgeArticle(t, conn, "retracted", true)
	rec, waitFlush := installTestPurger(t)

	req := patchArticleRequestWithID("retracted", id, "")
	req.Method = http.MethodDelete
	w := httptest.NewRecorder()
	DeleteArticle(conn).ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d: %s", w.Code, w.Body.String())
	}
	waitFlush()
	if got := rec.got(); !slices.Contains(got, "https://www.thetriangle.org/article/retracted") ||
		!slices.Contains(got, "https://www.thetriangle.org/") {
		t.Fatalf("delete purged %v; want the article and the homepage", got)
	}
}

func TestCDNPurge_SchedulerReportsAndPurgesDueArticles(t *testing.T) {
	conn := articlePatchTestDB(t)
	seedPurgeTaxonomy(t, conn)
	id := seedPurgeArticle(t, conn, "goes-live", false)
	past := time.Now().UTC().Add(-time.Minute).Format("2006-01-02 15:04:05")
	if _, err := conn.ExecContext(context.Background(), "UPDATE articles SET scheduled_pub_date = ? WHERE id = ?", past, id); err != nil {
		t.Fatal(err)
	}
	future := seedPurgeArticle(t, conn, "not-yet", false)
	if _, err := conn.ExecContext(context.Background(), "UPDATE articles SET scheduled_pub_date = ? WHERE id = ?",
		time.Now().UTC().Add(time.Hour).Format("2006-01-02 15:04:05"), future); err != nil {
		t.Fatal(err)
	}
	rec, waitFlush := installTestPurger(t)

	n, ids, err := db.PublishDueArticles(context.Background(), conn)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 || !slices.Equal(ids, []int64{id}) {
		t.Fatalf("PublishDueArticles = %d, %v; want 1, [%d]", n, ids, id)
	}
	if pub := articlePubDate(t, conn, "goes-live"); !pub.Valid {
		t.Fatal("due article was not published")
	}
	if pub := articlePubDate(t, conn, "not-yet"); pub.Valid {
		t.Fatal("future article was published early")
	}

	PurgePublishedArticles(conn, ids)
	waitFlush()
	got := rec.got()
	if !slices.Contains(got, "https://www.thetriangle.org/article/goes-live") || slices.Contains(got, "https://www.thetriangle.org/article/not-yet") {
		t.Fatalf("scheduler purge = %v", got)
	}
}

// Queued purges are only in memory, and a later tick no longer sees a published
// article as due. So a process that died with the purge queued has to queue it
// again when it comes back, or the homepage and section pages miss the article
// for as long as Cloudflare keeps them.
func TestCDNPurge_SchedulerRepeatsRecentPurgesAfterARestart(t *testing.T) {
	conn := articlePatchTestDB(t)
	seedPurgeTaxonomy(t, conn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	published := seedPurgeArticle(t, conn, "published-before-the-crash", false)
	old := seedPurgeArticle(t, conn, "last-week", true)
	archived := seedPurgeArticle(t, conn, "archived", true)
	seedPurgeArticle(t, conn, "a-draft", false)
	for query, id := range map[string]int64{
		// What a process that published it and died before purging leaves behind.
		"UPDATE articles SET pub_date = DATE_SUB(UTC_TIMESTAMP(), INTERVAL 1 MINUTE) WHERE id = ?": published,
		"UPDATE articles SET pub_date = DATE_SUB(UTC_TIMESTAMP(), INTERVAL 7 DAY) WHERE id = ?":    old,
		"UPDATE articles SET archived_at = UTC_TIMESTAMP() WHERE id = ?":                           archived,
	} {
		if _, err := conn.ExecContext(ctx, query, id); err != nil {
			t.Fatal(err)
		}
	}

	calls := make(chan []int64, 100)
	const interval = 50 * time.Millisecond
	started := time.Now()
	go db.RunScheduler(ctx, conn, interval, nil, func(ids []int64) { calls <- ids })
	select {
	case ids := <-calls:
		if !slices.Equal(ids, []int64{published}) {
			t.Fatalf("purged %v after the restart, want only %d", ids, published)
		}
		// Not at boot: a backend that keeps crashing would empty the cache each
		// time, just when readers need it.
		if time.Since(started) < interval {
			t.Fatal("purged before the process had been up for one interval")
		}
	case <-ctx.Done():
		t.Fatal("the restarted scheduler never purged the article")
	}
	select {
	case ids := <-calls:
		t.Fatalf("purged %v a second time", ids)
	case <-time.After(5 * interval):
	}
}

// Both blue/green slots publish due articles, and each can clear only its own
// homepage cache. If only the slot that published purged, the live slot could
// hand its old homepage straight back to Cloudflare. So every slot purges for
// an article the other one published, once.
func TestCDNPurge_SchedulerPurgesForTheOtherSlotsArticles(t *testing.T) {
	conn := articlePatchTestDB(t)
	seedPurgeTaxonomy(t, conn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	seedPurgeArticle(t, conn, "already-live", true)
	other := seedPurgeArticle(t, conn, "published-by-the-other-slot", false)
	own := seedPurgeArticle(t, conn, "published-by-this-slot", false)

	calls := make(chan []int64, 100)
	const interval = 50 * time.Millisecond
	go db.RunScheduler(ctx, conn, interval, nil, func(ids []int64) { calls <- ids })
	expectOnce := func(what string, want int64) {
		t.Helper()
		select {
		case ids := <-calls:
			if !slices.Equal(ids, []int64{want}) {
				t.Fatalf("%s: purged %v, want only %d", what, ids, want)
			}
		case <-time.After(20 * interval):
			t.Fatalf("%s: never purged", what)
		}
		select {
		case ids := <-calls:
			t.Fatalf("%s: purged %v again", what, ids)
		case <-time.After(5 * interval):
		}
	}
	<-calls // the repeat every start makes

	// What the other slot's tick leaves behind.
	if _, err := conn.ExecContext(ctx, "UPDATE articles SET pub_date = UTC_TIMESTAMP(), scheduled_pub_date = NULL WHERE id = ?", other); err != nil {
		t.Fatal(err)
	}
	expectOnce("the other slot's article", other)

	if _, err := conn.ExecContext(ctx, "UPDATE articles SET scheduled_pub_date = UTC_TIMESTAMP() WHERE id = ?", own); err != nil {
		t.Fatal(err)
	}
	expectOnce("this slot's article", own)
}

func TestSectionPagesForCategories_IncludesAncestorsAndIgnoresUnrelated(t *testing.T) {
	conn := articlePatchTestDB(t)
	seedPurgeTaxonomy(t, conn)

	pages, err := db.SectionPagesForCategories(context.Background(), conn, []string{" CAMPUS ", "Nonexistent"})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(pages)
	if want := []string{"campus", "news"}; !slices.Equal(pages, want) {
		t.Fatalf("pages = %v, want %v", pages, want)
	}
}
