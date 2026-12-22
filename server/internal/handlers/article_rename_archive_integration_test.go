package handlers

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// CMS_TEST_DSN=... go test ./internal/handlers/ -run 'ArticleRename|ArchivedArticle' -v

func seedPlainArticle(t *testing.T, conn *sql.DB, slug, archivedAt string) int64 {
	t.Helper()
	var archived any
	if archivedAt != "" {
		archived = archivedAt
	}
	result, err := conn.ExecContext(context.Background(),
		"INSERT INTO articles (title, slug, `text`, categories, archived_at) VALUES (?, ?, 'Original body', 'News', ?)", slug, slug, archived)
	if err != nil {
		t.Fatalf("seed %s: %v", slug, err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		t.Fatalf("seed %s: %v", slug, err)
	}
	return id
}

func articlesWithSlug(t *testing.T, conn *sql.DB, slug string) int {
	t.Helper()
	var n int
	if err := conn.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM articles WHERE slug = ?", slug).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", slug, err)
	}
	return n
}

// serveTogether starts every request at the same moment and returns the statuses.
func serveTogether(requests []*http.Request, handlers []http.Handler) []int {
	statuses := make([]int, len(requests))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range requests {
		wg.Go(func() {
			<-start
			rec := httptest.NewRecorder()
			handlers[i].ServeHTTP(rec, requests[i])
			statuses[i] = rec.Code
		})
	}
	close(start)
	wg.Wait()
	return statuses
}

func putArticleBody(slug string) string {
	return `{"title":"T","slug":"` + slug + `","content":"New body","status":"draft","comment_status":"open","categories":["News"],"authors":[]}`
}

// Different articles take different edit locks, so only the slug lock stands
// between two renames onto one slug. One rename goes through PATCH and one
// through PUT, because each has its own route to the write.
func TestArticleRename_ConcurrentRenamesNeverShareASlug(t *testing.T) {
	conn := articlePatchTestDB(t)
	conn.SetMaxOpenConns(8)

	for round := range 25 {
		target := fmt.Sprintf("wanted-%d", round)
		first, second := fmt.Sprintf("first-%d", round), fmt.Sprintf("second-%d", round)
		firstID := seedPlainArticle(t, conn, first, "")
		seedPlainArticle(t, conn, second, "")

		statuses := serveTogether([]*http.Request{
			patchArticleRequestWithID(first, firstID, `{"slug":"`+target+`"}`),
			articleWriteRequest(http.MethodPut, second, putArticleBody(target)),
		}, []http.Handler{PatchArticle(conn), PutArticle(conn)})

		if n := articlesWithSlug(t, conn, target); n != 1 {
			t.Fatalf("round %d: %d articles have the slug %q, want 1 (statuses %v)", round, n, target, statuses)
		}
		if min(statuses[0], statuses[1]) != http.StatusNoContent || max(statuses[0], statuses[1]) != http.StatusConflict {
			t.Fatalf("round %d: statuses %v, want one 204 and one 409", round, statuses)
		}
	}
}

func TestArticleRename_ConcurrentCreateAndRenameNeverShareASlug(t *testing.T) {
	conn := articlePatchTestDB(t)
	conn.SetMaxOpenConns(8)

	for round := range 25 {
		target := fmt.Sprintf("wanted-%d", round)
		old := fmt.Sprintf("old-%d", round)
		id := seedPlainArticle(t, conn, old, "")

		statuses := serveTogether([]*http.Request{
			patchArticleRequestWithID(old, id, `{"slug":"`+target+`"}`),
			postArticleRequest(`{"title":"T","slug":"` + target + `","content":"Body","status":"draft","comment_status":"open","photo_url":"","categories":["News"],"authors":[]}`),
		}, []http.Handler{PatchArticle(conn), PostArticles(conn)})

		if n := articlesWithSlug(t, conn, target); n != 1 {
			t.Fatalf("round %d: %d articles have the slug %q, want 1 (statuses %v)", round, n, target, statuses)
		}
	}
}

// Slugs duplicated before the rename lock existed must stay editable.
func TestArticleRename_ExistingDuplicateCanStillBeSavedAndRenamedAway(t *testing.T) {
	conn := articlePatchTestDB(t)
	seedPlainArticle(t, conn, "twin", "")
	second := seedPlainArticle(t, conn, "twin", "")

	for _, body := range []string{`{"title":"Saved","slug":"twin"}`, `{"slug":"twin-2"}`} {
		rec := httptest.NewRecorder()
		PatchArticle(conn).ServeHTTP(rec, patchArticleRequestWithID("twin", second, body))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("patch %s: status = %d; body = %s", body, rec.Code, rec.Body.String())
		}
	}
	if a, b := articlesWithSlug(t, conn, "twin"), articlesWithSlug(t, conn, "twin-2"); a != 1 || b != 1 {
		t.Fatalf("twin = %d, twin-2 = %d; want 1 and 1", a, b)
	}
}

func articleBodyByID(t *testing.T, conn *sql.DB, id int64) string {
	t.Helper()
	var body string
	if err := conn.QueryRowContext(context.Background(), "SELECT `text` FROM articles WHERE id = ?", id).Scan(&body); err != nil {
		t.Fatalf("read article %d: %v", id, err)
	}
	return body
}

func TestArchivedArticle_CannotBeEditedUntilRestored(t *testing.T) {
	for name, edit := range map[string]func(*sql.DB) (http.Handler, *http.Request){
		"PATCH": func(conn *sql.DB) (http.Handler, *http.Request) {
			return PatchArticle(conn), articleWriteRequest(http.MethodPatch, "trashed", `{"content":"New body"}`)
		},
		"PUT": func(conn *sql.DB) (http.Handler, *http.Request) {
			return PutArticle(conn), articleWriteRequest(http.MethodPut, "trashed", putArticleBody("trashed"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			conn := articlePatchTestDB(t)
			id := seedPlainArticle(t, conn, "trashed", "2026-01-01 00:00:00")

			rec := httptest.NewRecorder()
			handler, req := edit(conn)
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusConflict {
				t.Fatalf("edit while archived: status = %d, want 409; body = %s", rec.Code, rec.Body.String())
			}
			if got := articleBodyByID(t, conn, id); got != "Original body" {
				t.Fatalf("a refused edit was written: %q", got)
			}

			rec = httptest.NewRecorder()
			RestoreArticle(conn).ServeHTTP(rec, articleWriteRequest(http.MethodPatch, "trashed", ""))
			if rec.Code != http.StatusNoContent {
				t.Fatalf("restore: status = %d; body = %s", rec.Code, rec.Body.String())
			}
			rec = httptest.NewRecorder()
			handler, req = edit(conn)
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusNoContent {
				t.Fatalf("edit after restore: status = %d; body = %s", rec.Code, rec.Body.String())
			}
			if got := articleBodyByID(t, conn, id); got != "New body" {
				t.Fatalf("body after restore and edit = %q", got)
			}
		})
	}
}

// The other blue/green slot can archive the article between this request's
// first read and its write.
func TestArchivedArticle_ArchivedDuringTheSaveIsNotEdited(t *testing.T) {
	conn := articlePatchTestDB(t)
	conn.SetMaxOpenConns(4)
	id := seedPlainArticle(t, conn, "going", "")

	tx, err := conn.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec("UPDATE articles SET archived_at = UTC_TIMESTAMP() WHERE id = ?", id); err != nil {
		t.Fatal(err)
	}
	status := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		PatchArticle(conn).ServeHTTP(rec, patchArticleRequestWithID("going", id, `{"content":"New body"}`))
		status <- rec.Code
	}()
	time.Sleep(300 * time.Millisecond)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := <-status; got != http.StatusConflict {
		t.Errorf("status = %d, want 409", got)
	}
	if got := articleBodyByID(t, conn, id); got != "Original body" {
		t.Errorf("the archived article was edited: %q", got)
	}
}
