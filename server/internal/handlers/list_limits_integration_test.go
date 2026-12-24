package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"server/internal/models"
)

// Skips unless CMS_TEST_DSN is set; see articlePatchTestDB.
func TestAuthorsHTTP_PagesAreBoundedAndReachEveryAuthor(t *testing.T) {
	conn := articlePatchTestDB(t)
	// The shared fixture's authors table has no email column; the listing reads it.
	if _, err := conn.ExecContext(context.Background(), "ALTER TABLE authors ADD COLUMN email VARCHAR(255)"); err != nil {
		t.Fatalf("add authors.email: %v", err)
	}
	const total = 205
	values := make([]string, 0, total)
	for i := range total {
		values = append(values, fmt.Sprintf("('Author %03d', 'author-%03d')", i, i))
	}
	if _, err := conn.ExecContext(context.Background(),
		"INSERT INTO authors (display_name, login) VALUES "+strings.Join(values, ",")); err != nil {
		t.Fatalf("seed authors: %v", err)
	}

	get := func(query string) models.AuthorsResponse {
		t.Helper()
		rec := httptest.NewRecorder()
		GetAuthors(conn).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/authors?"+query, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /v1/authors?%s = %d: %s", query, rec.Code, rec.Body)
		}
		var body models.AuthorsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body
	}

	for query, want := range map[string]int{"": 20, "limit=0": 20, "limit=-1": 20, "limit=200": 200, "limit=10000": 200} {
		body := get(query)
		if len(body.Authors) != want || !body.Pagination.HasMore || body.Pagination.TotalCount != total {
			t.Errorf("%q: %d authors, has_more %v, total %d; want %d, true, %d",
				query, len(body.Authors), body.Pagination.HasMore, body.Pagination.TotalCount, want, total)
		}
	}

	// How Scalene's author index and the dashboard's byline picker page.
	seen := map[int64]bool{}
	for offset := 0; ; offset += 200 {
		body := get(fmt.Sprintf("limit=200&offset=%d&sort_by=display_name&sort_direction=asc", offset))
		for _, author := range body.Authors {
			seen[author.ID] = true
		}
		if !body.Pagination.HasMore {
			break
		}
	}
	if len(seen) != total {
		t.Errorf("paging by 200 reached %d authors, want %d", len(seen), total)
	}
}
