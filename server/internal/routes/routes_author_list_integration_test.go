package routes

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"server/internal/auth"
	"server/internal/models"
)

// Paging through the list must show every author once, with the right article
// count, in the requested order. Authors who share a name are ordered by id:
// each page is a separate query, so an unspecified order between them could
// repeat one author and skip another.
//
//	CMS_TEST_DSN='user:pw@tcp(127.0.0.1:3306)/tax_test?parseTime=true&multiStatements=true' go test ./internal/routes/ -run AuthorListPaging -v
func TestRegister_AuthorListPaging(t *testing.T) {
	conn := authorFieldsTestDB(t)
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}

	// 120 authors over three names, inserted out of name order. Author n has
	// n%4 articles, and every tenth is archived.
	exec("DELETE FROM authors")
	const authors = 120
	names := []string{"Bea Same", "Ada Same", "Cal Same"}
	wantCount := map[int64]int{}
	byName := map[string][]int64{}
	var byNewest []int64
	link := 0
	for n := int64(1); n <= authors; n++ {
		name := names[n%3]
		exec("INSERT INTO authors (id, display_name, login) VALUES (?, ?, ?)", n, name, fmt.Sprintf("author-%d", n))
		for range n % 4 {
			link++
			exec("INSERT INTO articles_authors (author_id, articles_id) VALUES (?, ?)", n, link)
		}
		if n%10 == 0 {
			exec("UPDATE authors SET archived_at = UTC_TIMESTAMP() WHERE id = ?", n)
			continue
		}
		wantCount[n] = int(n % 4)
		byName[name] = append(byName[name], n)
		byNewest = append([]int64{n}, byNewest...)
	}
	byOldest := slices.Clone(byNewest)
	slices.Reverse(byOldest)

	mux := http.NewServeMux()
	Register(mux, conn, testVerifier(), auth.OIDCConfig{}, nil, nil, nil, nil, "", nil)

	cases := []struct {
		sort string
		want []int64
	}{
		{"", byNewest},
		{"&sort_by=id&sort_direction=asc", byOldest},
		{"&sort_by=id&sort_direction=desc", byNewest},
		{"&sort_by=display_name&sort_direction=asc", slices.Concat(byName["Ada Same"], byName["Bea Same"], byName["Cal Same"])},
		{"&sort_by=display_name&sort_direction=desc", slices.Concat(byName["Cal Same"], byName["Bea Same"], byName["Ada Same"])},
	}
	for _, tc := range cases {
		for _, limit := range []int{7, 25, 200} {
			t.Run(fmt.Sprintf("limit=%d%s", limit, tc.sort), func(t *testing.T) {
				var got []int64
				for offset := 0; ; offset += limit {
					rec := httptest.NewRecorder()
					mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v1/authors?limit=%d&offset=%d%s", limit, offset, tc.sort), nil))
					if rec.Code != http.StatusOK {
						t.Fatalf("status %d: %s", rec.Code, rec.Body)
					}
					var page models.AuthorsResponse
					if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
						t.Fatalf("decode: %v", err)
					}
					for _, author := range page.Authors {
						got = append(got, author.ID)
						if author.ArticleCount != wantCount[author.ID] {
							t.Errorf("author %d has article_count %d, want %d", author.ID, author.ArticleCount, wantCount[author.ID])
						}
					}
					if page.Pagination.TotalCount != len(tc.want) {
						t.Fatalf("total_count = %d, want %d", page.Pagination.TotalCount, len(tc.want))
					}
					if !page.Pagination.HasMore {
						break
					}
				}
				if !slices.Equal(got, tc.want) {
					t.Errorf("authors came back as\n%v\nwant\n%v", got, tc.want)
				}
			})
		}
	}
}
