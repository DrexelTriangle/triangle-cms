package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"server/internal/middleware"
	"server/internal/models"
)

// Article create, PUT and PATCH each used to be a chain of separately
// committed writes: the row, then the byline (its own transaction), then the
// categories index, then the taxonomy count. A failure part way left a half
// write behind: an article with no byline or categories (which the client's
// retry then duplicated), or a renamed and re-filed article with its old
// byline. Each is now one transaction. A byline naming an author that does not
// exist fails after the row write, so it exercises the rollback.
//
// CMS_TEST_DSN=... go test ./internal/handlers/ -run ArticleWriteTx -v
func articleWriteTxTestDB(t *testing.T) *sql.DB {
	t.Helper()
	conn := articlePatchTestDB(t)
	ctx := context.Background()
	for _, statement := range []string{
		"INSERT INTO authors (id, login, display_name) VALUES (1, 'ada', 'Ada')",
		"DELETE FROM site_taxonomy",
		"INSERT INTO site_taxonomy (id, kind, slug, canonical_title, article_count, category_aliases) VALUES (1, 'section', 'news', 'News', 0, '[]'), (2, 'section', 'sports', 'Sports', 0, '[]')",
	} {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed: %v\n%s", err, statement)
		}
	}
	t.Cleanup(func() { _, _ = conn.ExecContext(context.Background(), "DELETE FROM site_taxonomy") })
	return conn
}

type articleWriteSnapshot struct {
	articles   int
	title      string
	categories string
	indexed    string
	links      int
	news       int64
	sports     int64
}

func snapshotArticleWrite(t *testing.T, conn *sql.DB) articleWriteSnapshot {
	t.Helper()
	ctx := context.Background()
	var s articleWriteSnapshot
	queries := []struct {
		query string
		dest  any
	}{
		{"SELECT COUNT(*) FROM articles", &s.articles},
		{"SELECT COALESCE(MAX(title), '') FROM articles", &s.title},
		{"SELECT COALESCE(MAX(categories), '') FROM articles", &s.categories},
		{"SELECT COALESCE(GROUP_CONCAT(category ORDER BY category), '') FROM article_categories", &s.indexed},
		{"SELECT COUNT(*) FROM articles_authors", &s.links},
		{"SELECT article_count FROM site_taxonomy WHERE slug = 'news'", &s.news},
		{"SELECT article_count FROM site_taxonomy WHERE slug = 'sports'", &s.sports},
	}
	for _, q := range queries {
		if err := conn.QueryRowContext(ctx, q.query).Scan(q.dest); err != nil {
			t.Fatalf("snapshot %q: %v", q.query, err)
		}
	}
	return s
}

func articleWriteRequest(method, slug, body string) *http.Request {
	req := httptest.NewRequest(method, "/v1/articles/"+slug, strings.NewReader(body))
	req.SetPathValue("slug", slug)
	return req.WithContext(middleware.ContextWithUser(req.Context(), &models.User{ID: 1, Name: "Editor", Role: models.RoleEditor}))
}

func TestArticleWriteTx_FailedCreateLeavesNothingBehind(t *testing.T) {
	conn := articleWriteTxTestDB(t)
	before := snapshotArticleWrite(t, conn)

	rec := httptest.NewRecorder()
	PostArticles(conn).ServeHTTP(rec, postArticleRequest(`{"title":"Half written","content":"Body","status":"published",`+
		`"comment_status":"open","photo_url":"","categories":["News"],"authors":[1, 99999]}`))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("create with a missing author: status = %d, want 500; body = %s", rec.Code, rec.Body.String())
	}
	if after := snapshotArticleWrite(t, conn); after != before {
		t.Errorf("a failed create left a partial write:\n before %+v\n after  %+v", before, after)
	}
}

func TestArticleWriteTx_FailedPatchLeavesTheArticleAsItWas(t *testing.T) {
	conn := articleWriteTxTestDB(t)
	slug := postArticleForWriteTx(t, conn)
	before := snapshotArticleWrite(t, conn)

	rec := httptest.NewRecorder()
	PatchArticle(conn).ServeHTTP(rec, articleWriteRequest(http.MethodPatch, slug,
		`{"title":"Renamed","categories":["Sports"],"authors":[1, 99999]}`))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("patch with a missing author: status = %d, want 500; body = %s", rec.Code, rec.Body.String())
	}
	if after := snapshotArticleWrite(t, conn); after != before {
		t.Errorf("a failed patch left a partial write:\n before %+v\n after  %+v", before, after)
	}
}

func TestArticleWriteTx_FailedPutLeavesTheArticleAsItWas(t *testing.T) {
	conn := articleWriteTxTestDB(t)
	slug := postArticleForWriteTx(t, conn)
	before := snapshotArticleWrite(t, conn)

	rec := httptest.NewRecorder()
	PutArticle(conn).ServeHTTP(rec, articleWriteRequest(http.MethodPut, slug,
		`{"title":"Renamed","slug":"`+slug+`","content":"Body","status":"published","comment_status":"open",`+
			`"categories":["Sports"],"authors":[{"id":1},{"id":99999}]}`))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("put with a missing author: status = %d, want 500; body = %s", rec.Code, rec.Body.String())
	}
	if after := snapshotArticleWrite(t, conn); after != before {
		t.Errorf("a failed put left a partial write:\n before %+v\n after  %+v", before, after)
	}
}

// The success path still writes everything: a guard against the transaction
// swallowing a write.
func TestArticleWriteTx_SuccessfulPatchWritesEverything(t *testing.T) {
	conn := articleWriteTxTestDB(t)
	slug := postArticleForWriteTx(t, conn)

	rec := httptest.NewRecorder()
	PatchArticle(conn).ServeHTTP(rec, articleWriteRequest(http.MethodPatch, slug,
		`{"title":"Renamed","categories":["Sports"],"authors":[1]}`))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("patch: status = %d, want 204; body = %s", rec.Code, rec.Body.String())
	}
	got := snapshotArticleWrite(t, conn)
	if got.title != "Renamed" || got.indexed != "sports" || got.links != 1 || got.news != 0 || got.sports != 1 {
		t.Errorf("after a successful patch: %+v, want title Renamed, filed under sports, one byline link, counts news 0 sports 1", got)
	}
}

// The taxonomy count is the last write of a PATCH: when it fails, the row,
// byline and categories index written before it must roll back with it.
func TestArticleWriteTx_FailedCountRollsBackTheEarlierWrites(t *testing.T) {
	conn := articleWriteTxTestDB(t)
	slug := postArticleForWriteTx(t, conn)
	before := snapshotArticleWrite(t, conn)
	ctx := context.Background()

	if _, err := conn.ExecContext(ctx, "RENAME TABLE site_taxonomy TO site_taxonomy_away"); err != nil {
		t.Fatalf("hide site_taxonomy: %v", err)
	}
	rec := httptest.NewRecorder()
	PatchArticle(conn).ServeHTTP(rec, articleWriteRequest(http.MethodPatch, slug,
		`{"title":"Renamed","categories":["Sports"],"authors":[1]}`))
	if _, err := conn.ExecContext(ctx, "RENAME TABLE site_taxonomy_away TO site_taxonomy"); err != nil {
		t.Fatalf("restore site_taxonomy: %v", err)
	}
	if rec.Code < 500 {
		t.Fatalf("patch with the count failing: status = %d, want a 5xx", rec.Code)
	}
	if got := snapshotArticleWrite(t, conn); got != before {
		t.Errorf("a failed count left a partial write:\n before %+v\n after  %+v", before, got)
	}
}

func postArticleForWriteTx(t *testing.T, conn *sql.DB) string {
	t.Helper()
	return postArticleSlug(t, conn, `{"title":"Original","content":"Body","status":"published",`+
		`"comment_status":"open","photo_url":"","categories":["News"],"authors":[1]}`)
}

func postArticleSlug(t *testing.T, conn *sql.DB, body string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	PostArticles(conn).ServeHTTP(rec, postArticleRequest(body))
	if rec.Code != http.StatusCreated {
		t.Fatalf("seed article: status = %d; body = %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Slug string `json:"slug"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created article: %v", err)
	}
	return created.Slug
}
