package handlers

import (
	"math"
	"math/big"
	"math/rand/v2"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"server/internal/middleware"
	"server/internal/models"
)

// Property tests with fixed seeds; see internal/database/property_test.go.

func pickOne[T any](r *rand.Rand, from ...T) T { return from[r.IntN(len(from))] }

func TestProperty_ListParamsAlwaysNameARealPage(t *testing.T) {
	maxInt := strconv.Itoa(math.MaxInt)
	for seed := range uint64(5000) {
		r := rand.New(rand.NewPCG(seed, 0))
		number := func() string {
			return pickOne(r, "", "0", "1", "2", "-1", "x", "1e3", strconv.Itoa(r.IntN(500)),
				strconv.FormatInt(r.Int64(), 10), maxInt, "-"+maxInt, maxInt+"0")
		}
		q := url.Values{}
		for _, key := range []string{"page", "limit", "offset"} {
			if v := number(); v != "" {
				q.Set(key, v)
			}
		}
		req := httptest.NewRequest("GET", "/v1/articles?"+q.Encode(), nil)
		page, limit, offset := listParams(req, 20)

		if page < 1 || limit < 1 || offset < 0 {
			t.Fatalf("listParams(%s) = page %d, limit %d, offset %d", q.Encode(), page, limit, offset)
		}
		asked, err := strconv.Atoi(q.Get("page"))
		if err != nil || asked < 1 {
			if offset/limit != page-1 {
				t.Fatalf("listParams(%s) calls offset %d page %d at limit %d", q.Encode(), offset, page, limit)
			}
			continue
		}
		// The page asked for starts at (page-1)*limit, in full precision. Past
		// what an int holds, any offset beyond every table will do.
		start := new(big.Int).Mul(big.NewInt(int64(asked-1)), big.NewInt(int64(limit)))
		if start.IsInt64() && start.Int64() < math.MaxInt64 {
			if int64(offset) != start.Int64() {
				t.Fatalf("listParams(%s) offset = %d, want %s", q.Encode(), offset, start)
			}
		} else if offset < math.MaxInt64/2 {
			t.Fatalf("listParams(%s) offset = %d, which wraps back into the data; want something past %s", q.Encode(), offset, start)
		}
	}
}

// Whatever is asked for, the listing keeps values out of the SQL text and binds
// one argument per placeholder, and an anonymous caller is held to published,
// unarchived articles.
func TestProperty_ArticleFiltersBindValuesAndPinThePublic(t *testing.T) {
	const marker = "zq'zq"
	for seed := range uint64(3000) {
		r := rand.New(rand.NewPCG(seed, 0))
		text := func() string {
			return pickOne(r, "", " ", marker, "?"+marker, "a-"+marker, "a_"+marker, "true", "0", "draft", "scheduled",
				"published", "asc", "published_date", "2026-05-18", "2026-05-18T14:30:45Z")
		}
		q := url.Values{}
		for _, key := range []string{"archived", "status", "sort_by", "sort_direction", "title", "type", "exclude_type",
			"published_date", "creation_date", "slug", "breaking", "featured"} {
			if r.IntN(2) == 0 {
				q.Set(key, text())
			}
		}
		params := ArticleParams{
			AuthorSlug: text(), AuthorSearch: text(), Section: text(), Subsection: text(),
			SectionMatchSlugs: []string{text(), text()}, SubsectionMatchSlugs: []string{text()},
		}
		req := httptest.NewRequest("GET", "/v1/articles?"+q.Encode(), nil)
		editor := r.IntN(2) == 0
		if editor {
			req = req.WithContext(middleware.ContextWithUser(req.Context(), &models.User{Role: models.RoleEditor}))
		}

		conditions, args := articleQueryFilters(req, params)
		sql := strings.Join(conditions, " AND ")
		if strings.Contains(sql, marker) {
			t.Fatalf("%s %+v: user input reached the SQL text: %s", q.Encode(), params, sql)
		}
		if n := strings.Count(sql, "?"); n != len(args) {
			t.Fatalf("%s %+v: %d placeholders for %d arguments: %s", q.Encode(), params, n, len(args), sql)
		}
		if editor {
			continue
		}
		for _, pin := range []string{"`pub_date` IS NOT NULL", "`pub_date` <= UTC_TIMESTAMP()", "`archived_at` IS NULL"} {
			if !slices.Contains(conditions, pin) {
				t.Fatalf("%s: anonymous listing lost %q: %s", q.Encode(), pin, sql)
			}
		}
	}
}
