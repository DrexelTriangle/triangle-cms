package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	db "server/internal/database"
	"server/internal/middleware"
	"server/internal/models"
)

// CMS_TEST_DSN=... go test ./internal/handlers/ -run ArticlePreviewHTTP -v
func articlePreviewTestDB(t *testing.T) *sql.DB {
	t.Helper()
	conn := articlePatchTestDB(t)
	ctx := context.Background()
	if _, err := conn.ExecContext(ctx, "DROP TABLE IF EXISTS article_previews"); err != nil {
		t.Fatalf("drop article_previews: %v", err)
	}
	if err := db.EnsureArticlePreviewsTable(ctx, conn); err != nil {
		t.Fatalf("ensure article_previews: %v", err)
	}
	return conn
}

func postPreviewRequest(body string, role models.Role) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/v1/article-previews", strings.NewReader(body))
	return req.WithContext(middleware.ContextWithUser(req.Context(), &models.User{ID: 1, Email: "ed@example.org", Role: role}))
}

func getPreview(t *testing.T, conn *sql.DB, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/article-previews/"+token, nil)
	req.SetPathValue("token", token)
	rec := httptest.NewRecorder()
	GetArticlePreview(conn).ServeHTTP(rec, req)
	return rec
}

func TestArticlePreviewHTTP_UnsavedEditsOfAnExistingArticle(t *testing.T) {
	conn := articlePreviewTestDB(t)
	ctx := context.Background()

	pub := time.Date(2026, 3, 1, 9, 30, 0, 0, time.UTC)
	if _, err := conn.ExecContext(ctx, "INSERT INTO authors (id, login, display_name) VALUES (11, 'jdoe', 'Jane Doe'), (12, NULL, 'Sam Roe')"); err != nil {
		t.Fatal(err)
	}
	res, err := conn.ExecContext(ctx, "INSERT INTO articles (title, slug, `text`, pub_date) VALUES ('Saved title', 'saved-slug', '<p>saved</p>', ?)", pub)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()

	body, _ := json.Marshal(map[string]any{
		"article_id": id,
		"title":      "Unsaved title",
		"content":    "<p>unsaved body</p>",
		"categories": []string{"News"},
		"tags":       []string{"Budget"},
		// Byline order is selection order; an unknown id is dropped.
		"authors": []int64{12, 999, 11},
	})
	rec := httptest.NewRecorder()
	PostArticlePreview(conn).ServeHTTP(rec, postPreviewRequest(string(body), models.RoleEditor))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST status %d: %s", rec.Code, rec.Body.String())
	}
	var created models.ArticlePreviewResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	got := getPreview(t, conn, created.Token)
	if got.Code != http.StatusOK {
		t.Fatalf("GET status %d: %s", got.Code, got.Body.String())
	}
	if cc := got.Header().Get("Cache-Control"); cc != uncacheableCacheControl {
		t.Fatalf("Cache-Control %q", cc)
	}
	var detail models.ArticleDetailResponse
	if err := json.Unmarshal(got.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.Title != "Unsaved title" || detail.Content != "<p>unsaved body</p>" {
		t.Fatalf("preview shows %q / %q, want the unsaved edits", detail.Title, detail.Content)
	}
	if detail.Slug != "saved-slug" {
		t.Fatalf("slug %q, want the stored slug", detail.Slug)
	}
	if detail.PublishedDate == nil || !detail.PublishedDate.Equal(pub) {
		t.Fatalf("published %v, want the stored %v", detail.PublishedDate, pub)
	}
	if len(detail.Authors) != 2 || detail.Authors[0].Slug != "sam-roe" || detail.Authors[1].Slug != "jdoe" {
		t.Fatalf("authors %+v, want Sam Roe then jdoe", detail.Authors)
	}
	if len(detail.SEO.Tags) != 1 || len(detail.Categories) != 1 {
		t.Fatalf("tags %+v categories %+v", detail.SEO.Tags, detail.Categories)
	}

	// The saved article is untouched.
	var title string
	if err := conn.QueryRowContext(ctx, "SELECT title FROM articles WHERE id = ?", id).Scan(&title); err != nil {
		t.Fatal(err)
	}
	if title != "Saved title" {
		t.Fatalf("preview wrote to the article: title %q", title)
	}
}

func TestArticlePreviewHTTP_ExpiredAndUnknownTokensAre404(t *testing.T) {
	conn := articlePreviewTestDB(t)
	ctx := context.Background()

	expired := strings.Repeat("e", 43)
	if err := db.InsertArticlePreview(ctx, conn, expired, nil, []byte(`{"title":"old"}`), "", time.Now().UTC().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if rec := getPreview(t, conn, expired); rec.Code != http.StatusNotFound {
		t.Fatalf("expired token: status %d", rec.Code)
	}
	if rec := getPreview(t, conn, strings.Repeat("u", 43)); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown token: status %d", rec.Code)
	}

	// The next insert sweeps the expired row.
	if err := db.InsertArticlePreview(ctx, conn, strings.Repeat("f", 43), nil, []byte(`{}`), "", time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM article_previews WHERE token = ?", expired).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("expired preview was not swept")
	}
}

func TestArticlePreviewHTTP_RequiresEditorAndAKnownArticle(t *testing.T) {
	conn := articlePreviewTestDB(t)

	rec := httptest.NewRecorder()
	PostArticlePreview(conn).ServeHTTP(rec, postPreviewRequest(`{"title":"x"}`, models.Role("viewer")))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-editor: status %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	PostArticlePreview(conn).ServeHTTP(rec, postPreviewRequest(`{"article_id": 424242, "title":"x"}`, models.RoleEditor))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown article: status %d", rec.Code)
	}

	// A new article (no id) previews fine.
	rec = httptest.NewRecorder()
	PostArticlePreview(conn).ServeHTTP(rec, postPreviewRequest(`{"title":"Brand new","content":"<p>hi</p>"}`, models.RoleAdmin))
	if rec.Code != http.StatusCreated {
		t.Fatalf("new article: status %d: %s", rec.Code, rec.Body.String())
	}
}
