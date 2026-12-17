package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	db "server/internal/database"
	"server/internal/middleware"
	"server/internal/models"
)

// site_taxonomy.article_count has one definition: live articles (published, not
// in the future, not archived), counted over the row's own slug, its aliases and
// its descendants. That is what the full rebuild writes. Every write path used
// to apply a ±1 instead, which counted drafts, ignored aliases and parents, and
// was skipped on publish, unpublish and the scheduler, so the stored number
// drifted from the rebuild between restarts.
//
// CMS_TEST_DSN=... go test ./internal/handlers/ -run TaxonomyArticleCount -v
func TestTaxonomyArticleCount_EveryWritePathMatchesTheRebuild(t *testing.T) {
	conn := articlePatchTestDB(t)
	ctx := context.Background()

	if _, err := conn.ExecContext(ctx, "DELETE FROM site_taxonomy"); err != nil {
		t.Fatalf("clear taxonomy: %v", err)
	}
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO site_taxonomy (id, kind, slug, canonical_title, parent_slug, article_count, category_aliases, is_visible) VALUES
			(1, 'section', 'news', 'News', NULL, 0, '[]', 1),
			(2, 'subsection', 'campus', 'Campus', 'news', 0, '[]', 1),
			(3, 'section', 'opinion', 'Opinion', NULL, 0, '["Editorials"]', 1)
	`); err != nil {
		t.Fatalf("seed taxonomy: %v", err)
	}
	if err := db.RefreshCategoryAliases(ctx, conn); err != nil {
		t.Fatalf("refresh aliases: %v", err)
	}
	t.Cleanup(func() {
		_, _ = conn.ExecContext(context.Background(), "DELETE FROM site_taxonomy")
		_ = db.RefreshCategoryAliases(context.Background(), conn)
	})

	// A draft is not live, so it counts nowhere.
	campus := postArticleForCount(t, conn, `{"title":"Campus story","content":"Body","status":"draft",`+
		`"comment_status":"open","photo_url":"","categories":["Campus"],"authors":[]}`)
	assertTaxonomyCounts(t, conn, "draft created", map[string]int64{"news": 0, "campus": 0, "opinion": 0})

	// Publishing by PATCH moves it into the subsection AND its parent section.
	sendArticleRequest(t, PatchArticle(conn), http.MethodPatch, campus, "", `{"status":"published"}`)
	assertTaxonomyCounts(t, conn, "draft published", map[string]int64{"news": 1, "campus": 1, "opinion": 0})

	// An article filed under an alias counts toward the row that aliases it.
	postArticleForCount(t, conn, `{"title":"Our view","content":"Body","status":"published",`+
		`"comment_status":"open","photo_url":"","categories":["Editorials"],"authors":[]}`)
	assertTaxonomyCounts(t, conn, "alias published", map[string]int64{"news": 1, "campus": 1, "opinion": 1})

	// Unpublishing takes it back out.
	sendArticleRequest(t, PatchArticle(conn), http.MethodPatch, campus, "", `{"status":"draft"}`)
	assertTaxonomyCounts(t, conn, "unpublished", map[string]int64{"news": 0, "campus": 0, "opinion": 1})

	// Archive and restore of a live article.
	sendArticleRequest(t, PatchArticle(conn), http.MethodPatch, campus, "", `{"status":"published"}`)
	sendArticleRequest(t, DeleteArticle(conn), http.MethodDelete, campus, "", "")
	assertTaxonomyCounts(t, conn, "archived", map[string]int64{"news": 0, "campus": 0, "opinion": 1})
	sendArticleRequest(t, RestoreArticle(conn), http.MethodPatch, campus, "/restore", "")
	assertTaxonomyCounts(t, conn, "restored", map[string]int64{"news": 1, "campus": 1, "opinion": 1})

	// The scheduler publishing an article is the one path with no request.
	scheduled := postArticleForCount(t, conn, `{"title":"Scheduled story","content":"Body","status":"published",`+
		`"published_date":"2099-01-01T12:00:00Z","comment_status":"open","photo_url":"","categories":["Campus"],"authors":[]}`)
	assertTaxonomyCounts(t, conn, "scheduled", map[string]int64{"news": 1, "campus": 1, "opinion": 1})
	if _, err := conn.ExecContext(ctx,
		"UPDATE articles SET scheduled_pub_date = UTC_TIMESTAMP() - INTERVAL 1 MINUTE WHERE slug = ?", scheduled,
	); err != nil {
		t.Fatalf("make schedule due: %v", err)
	}
	if _, _, err := db.PublishDueArticles(ctx, conn); err != nil {
		t.Fatalf("schedule tick: %v", err)
	}
	assertTaxonomyCounts(t, conn, "scheduler published", map[string]int64{"news": 2, "campus": 2, "opinion": 1})
}

func postArticleForCount(t *testing.T, conn *sql.DB, body string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	PostArticles(conn).ServeHTTP(rec, postArticleRequest(body))
	if rec.Code != http.StatusCreated {
		t.Fatalf("post status = %d, want 201; body = %s", rec.Code, rec.Body.String())
	}
	var created models.ArticleCreateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created article: %v", err)
	}
	return created.Slug
}

func sendArticleRequest(t *testing.T, handler http.Handler, method, slug, suffix, body string) {
	t.Helper()
	req := httptest.NewRequest(method, "/v1/articles/"+slug+suffix, strings.NewReader(body))
	req.SetPathValue("slug", slug)
	req = req.WithContext(middleware.ContextWithUser(req.Context(), &models.User{ID: 1, Name: "Editor", Role: models.RoleEditor}))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("%s %s%s status = %d, want 204; body = %s", method, slug, suffix, rec.Code, rec.Body.String())
	}
}

// assertTaxonomyCounts checks the stored counts against want, then rebuilds
// from scratch and checks the rebuild agrees: the incremental value and the
// rebuild value must be one and the same number.
func assertTaxonomyCounts(t *testing.T, conn *sql.DB, step string, want map[string]int64) {
	t.Helper()
	stored := readTaxonomyCounts(t, conn)
	if !maps.Equal(stored, want) {
		t.Errorf("%s: stored article_count = %v, want %v", step, stored, want)
	}
	if err := db.RebuildTaxonomyArticleCounts(context.Background(), conn); err != nil {
		t.Fatalf("%s: rebuild: %v", step, err)
	}
	if rebuilt := readTaxonomyCounts(t, conn); !maps.Equal(rebuilt, stored) {
		t.Errorf("%s: stored article_count %v drifted from the rebuild %v", step, stored, rebuilt)
	}
	// Put the stored values back, so a drift in one step cannot be masked by
	// the rebuild correcting it before the next.
	for slug, count := range stored {
		if _, err := conn.ExecContext(context.Background(),
			"UPDATE site_taxonomy SET article_count = ? WHERE slug = ?", count, slug); err != nil {
			t.Fatalf("%s: restore stored count: %v", step, err)
		}
	}
}

func readTaxonomyCounts(t *testing.T, conn *sql.DB) map[string]int64 {
	t.Helper()
	rows, err := conn.QueryContext(context.Background(), "SELECT slug, article_count FROM site_taxonomy")
	if err != nil {
		t.Fatalf("read counts: %v", err)
	}
	defer rows.Close()
	counts := map[string]int64{}
	for rows.Next() {
		var slug string
		var count int64
		if err := rows.Scan(&slug, &count); err != nil {
			t.Fatalf("scan count: %v", err)
		}
		counts[slug] = count
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read counts: %v", err)
	}
	return counts
}
