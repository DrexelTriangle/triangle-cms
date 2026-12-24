package database

import (
	"encoding/json"
	"math/rand/v2"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"server/internal/models"
)

// Property tests: each checks a rule against many generated inputs instead of a
// few chosen ones. The seeds are fixed, so a failure repeats on every run and
// CI never fails at random.

func forEachSeed(n uint64, check func(r *rand.Rand)) {
	for seed := range n {
		check(rand.New(rand.NewPCG(seed, 0)))
	}
}

func pick[T any](r *rand.Rand, from ...T) T { return from[r.IntN(len(from))] }

// randomText strings together the pieces that have mattered to slugs, search
// and SQL: operators, wildcards, quotes, odd whitespace, letters whose lower
// case is ASCII or longer than one rune, and bytes that are not UTF-8.
func randomText(r *rand.Rand) string {
	var b strings.Builder
	for range r.IntN(8) {
		b.WriteString(pick(r, "news", "Men's", "Rust", "ab", "x", "2026", "é", "e\u0301", "İ", "\u212a", "日本語",
			" ", "  ", "\t", "\u00a0", "-", "_", "&", "+", "*", "\"", "'", "`", "(", "@", "%", "?", "/", "<b>", "\x00", "\xff"))
	}
	return b.String()
}

func TestProperty_FulltextQueryRequiresExactlyTheUsableWords(t *testing.T) {
	forEachSeed(3000, func(r *rand.Rand) {
		in := randomText(r)

		var want []string
		for _, word := range strings.FieldsFunc(in, func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsNumber(c) }) {
			if utf8.RuneCountInString(word) >= fulltextMinTokenSize {
				want = append(want, "+"+word)
			}
		}
		if len(want) > 0 {
			want[len(want)-1] += "*"
		}

		if got := BuildFulltextBooleanQuery(in); got != strings.Join(want, " ") {
			t.Fatalf("BuildFulltextBooleanQuery(%q) = %q, want %q", in, got, strings.Join(want, " "))
		}
	})
}

// When the word search and the vector search both rank one article above
// another, or the other is missing, the merged list must do the same.
func TestProperty_FusionNeverReversesAnAgreedOrder(t *testing.T) {
	forEachSeed(1000, func(r *rand.Rand) {
		lists := make([][]int64, 2)
		union := map[int64]bool{}
		for i := range lists {
			for _, id := range r.Perm(12)[:r.IntN(13)] {
				lists[i] = append(lists[i], int64(id))
				union[int64(id)] = true
			}
		}
		fused := fuseByReciprocalRank(lists...)

		if len(fused) != len(union) {
			t.Fatalf("fuse(%v) = %v, want each of the %d ids once", lists, fused, len(union))
		}
		for i, second := range fused {
			for _, first := range fused[:i] {
				// Every list ranks second above first, so first cannot lead.
				agreed := true
				for _, list := range lists {
					s, f := slices.Index(list, second), slices.Index(list, first)
					agreed = agreed && s >= 0 && (f < 0 || s < f)
				}
				if agreed {
					t.Fatalf("fuse(%v) = %v: %d is ahead of %d, but every list says otherwise", lists, fused, first, second)
				}
			}
		}
	})
}

func TestProperty_SlugOfJoinedTextIsTheJoinedSlugs(t *testing.T) {
	canonical := regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	forEachSeed(3000, func(r *rand.Rand) {
		a, b := randomText(r), randomText(r)
		slugA, slugB := CanonicalizeSlug(a), CanonicalizeSlug(b)

		want := strings.Trim(slugA+"-"+slugB, "-")
		if got := CanonicalizeSlug(a + " " + b); got != want {
			t.Fatalf("CanonicalizeSlug(%q) = %q, want %q", a+" "+b, got, want)
		}

		base := ArticleSlugBase(a, b)
		if !canonical.MatchString(base) || !IsCanonicalSlug(base) {
			t.Fatalf("ArticleSlugBase(%q, %q) = %q, not a usable slug", a, b, base)
		}
		if slugA != "" && base != slugA {
			t.Fatalf("ArticleSlugBase(%q, %q) = %q, ignored the requested slug %q", a, b, base, slugA)
		}
	})
}

// A section made from a category's name has to list that category's articles.
func TestProperty_SlugDerivedFromACategoryMatchesIt(t *testing.T) {
	forEachSeed(1000, func(r *rand.Rand) {
		words := make([]string, 1+r.IntN(4))
		for i := range words {
			words[i] = pick(r, "Comics", "PUZZLES", "arts", "Big", "5", "mens", "Tech")
		}
		name := pick(r, "", " ") + strings.Join(words, pick(r, " ", " & ")) + pick(r, "", "\t")
		slug := CanonicalizeSlug(name)
		if values := CategoryMatchValues(slug); !categoriesMeet(values, normalizeCategoryList([]string{name})) {
			t.Fatalf("category %q has slug %q, which only matches %q", name, slug, values)
		}
	})
}

// The purge walks up the tree and the listing walks down it. If they disagree,
// an edited article stays stale on a page that lists it.
func TestProperty_AncestorsAndDescendantsAgree(t *testing.T) {
	forEachSeed(500, func(r *rand.Rand) {
		slugs := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
		depth := map[string]int{}
		parents := map[string]string{}
		children := map[string][]string{}
		for i, slug := range slugs {
			depth[slug] = 1
			if i == 0 || r.IntN(4) == 0 {
				continue
			}
			if parent := slugs[r.IntN(i)]; depth[parent] < MaxTaxonomyDepth {
				depth[slug] = depth[parent] + 1
				parents[slug] = parent
				children[parent] = append(children[parent], slug)
			}
		}
		for _, low := range slugs {
			up := ancestorChain(parents, low)
			if len(up) != depth[low]-1 {
				t.Fatalf("parents %v: ancestorChain(%q) = %v, want %d levels", parents, low, up, depth[low]-1)
			}
			for _, high := range slugs {
				down := descendantsOf(children, high)
				if slices.Contains(up, high) != slices.Contains(down, low) {
					t.Fatalf("parents %v: ancestors of %q are %v but descendants of %q are %v", parents, low, up, high, down)
				}
			}
		}
	})
}

// marker stands for anything a caller typed: it belongs in the arguments and
// never in the SQL.
const marker = "zq'zq"

func checkBoundSQL(t *testing.T, sql string, args []any) {
	t.Helper()
	if strings.Contains(sql, marker) {
		t.Fatalf("user input reached the SQL text: %s", sql)
	}
	if n := strings.Count(sql, "?"); n != len(args) {
		t.Fatalf("%d placeholders for %d arguments: %s %v", n, len(args), sql, args)
	}
}

func TestProperty_ConditionBuildersBindEveryValue(t *testing.T) {
	forEachSeed(1000, func(r *rand.Rand) {
		text := func() string { return pick(r, "", " ", marker, "?"+marker, marker+"/", "x-"+marker, randomText(r)) }

		slugs := []string{text(), text(), text()}
		sql, args := TaxonomyCountCondition(slugs)
		checkBoundSQL(t, sql, args)
		var want []any
		for _, slug := range slugs {
			for _, value := range CategoryMatchValues(slug) {
				if !slices.Contains(want, any(value)) {
					want = append(want, value)
				}
			}
		}
		if !slices.Equal(args, want) {
			t.Fatalf("TaxonomyCountCondition(%q) binds %q, want %q", slugs, args, want)
		}

		media := models.MediaListParams{Query: text(), MimeType: text()}
		if r.IntN(2) == 0 {
			gallery := r.IntN(2) == 0
			media.InGallery = &gallery
		}
		conditions, args := mediaConditions(media)
		checkBoundSQL(t, strings.Join(conditions, " AND "), args)

		conditions, args = adminCommentConditions(text(), text())
		checkBoundSQL(t, strings.Join(conditions, " AND "), args)
	})
}

func TestProperty_OrderLimitOnlyEmitsKnownSQL(t *testing.T) {
	shape := regexp.MustCompile("^SELECT 1( ORDER BY `pub_date` (ASC|DESC))?( LIMIT [1-9][0-9]*)?( OFFSET [1-9][0-9]*)?$")
	columns := map[string]string{"published_date": "pub_date"}
	forEachSeed(1000, func(r *rand.Rand) {
		sortBy := pick(r, "published_date", "", "`pub_date`", marker, randomText(r))
		sortDir := pick(r, "asc", "DESC", "", "desc, id", marker, randomText(r))
		limit, offset := r.IntN(60)-20, r.IntN(60)-20
		got := BuildOrderLimit("SELECT 1", sortBy, sortDir, columns, limit, offset)
		if !shape.MatchString(got) {
			t.Fatalf("BuildOrderLimit(%q, %q, %d, %d) = %q", sortBy, sortDir, limit, offset, got)
		}
		if sorted := strings.Contains(got, "ORDER BY"); sorted != (sortBy == "published_date") {
			t.Fatalf("BuildOrderLimit(%q) = %q", sortBy, got)
		}
	})
}

// randomSchedule is a timestamp as a browser anywhere might send it, often near
// the ends of the range RFC 3339 can write.
func randomSchedule(r *rand.Rand) string {
	zone := time.FixedZone("", (r.IntN(27)-12)*3600)
	year := pick(r, 0, 1970, 2026, 2027, 9999)
	month, day := time.Month(1+r.IntN(12)), 1+r.IntN(28)
	if r.IntN(2) == 0 {
		month, day = pick(r, time.January, time.December), pick(r, 1, 31)
	}
	return time.Date(year, month, day, r.IntN(24), r.IntN(60), r.IntN(60), 0, zone).Format(time.RFC3339)
}

// What is accepted has to be readable again, as the same instant: a stored
// schedule that no longer parses is cleared, and the link shows at once.
func TestProperty_FooterScheduleSurvivesBeingStored(t *testing.T) {
	forEachSeed(3000, func(r *rand.Rand) {
		in := randomSchedule(r)
		meant, err := time.Parse(time.RFC3339, in)
		if err != nil {
			t.Fatalf("bad generated input %q: %v", in, err)
		}
		stored, err := CanonicalFooterVisibleFrom(in)
		if err != nil {
			if year := meant.UTC().Year(); year >= 0 && year <= 9999 {
				t.Fatalf("CanonicalFooterVisibleFrom(%q) refused a writable date: %v", in, err)
			}
			return
		}
		again, err := CanonicalFooterVisibleFrom(stored)
		if err != nil || again != stored {
			t.Fatalf("CanonicalFooterVisibleFrom(%q) = %q, which reads back as %q, %v", in, stored, again, err)
		}
		if read, err := time.Parse(time.RFC3339, stored); err != nil || !read.Equal(meant) || !strings.HasSuffix(stored, "Z") {
			t.Fatalf("CanonicalFooterVisibleFrom(%q) = %q, want the same instant in UTC", in, stored)
		}
	})
}

func TestProperty_FooterNormalisationKeepsLinksAndSettles(t *testing.T) {
	forEachSeed(2000, func(r *rand.Rand) {
		columns := make([]models.FooterColumn, r.IntN(4))
		var want []string
		for c := range columns {
			for range r.IntN(5) {
				entry := models.FooterEntry{
					Kind:        pick(r, models.FooterEntryLink, models.FooterEntryHeading, models.FooterEntrySpacer, "", "button"),
					Label:       pick(r, "", "  ", "News", " Sports ", "A & B"),
					Href:        pick(r, "", " /news ", "https://example.com/?a=1&b=2"),
					NewTab:      r.IntN(2) == 0,
					VisibleFrom: pick(r, "", "soon", randomSchedule(r)),
				}
				columns[c].Entries = append(columns[c].Entries, entry)
				if label := strings.TrimSpace(entry.Label); label != "" && entry.Kind != models.FooterEntrySpacer {
					want = append(want, label)
				}
			}
		}

		once := normalizeFooterColumns(columns)
		var got []string
		for _, column := range once {
			before := len(got)
			for _, entry := range column.Entries {
				if entry.Kind != models.FooterEntrySpacer {
					got = append(got, entry.Label)
				}
			}
			if len(got) == before {
				t.Fatalf("normalize(%+v) left an empty column: %+v", columns, once)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("normalize(%+v) shows %q, want %q", columns, got, want)
		}

		// Saving stores the result as JSON and reading normalizes it again.
		stored, err := json.Marshal(once)
		if err != nil {
			t.Fatal(err)
		}
		var read []models.FooterColumn
		if err := json.Unmarshal(stored, &read); err != nil {
			t.Fatal(err)
		}
		if twice := normalizeFooterColumns(read); !reflect.DeepEqual(twice, once) {
			t.Fatalf("saved footer changed on read:\n saved %+v\n read  %+v", once, twice)
		}
	})
}

// A score with no band shows the reader no result, and one with two is a guess.
func TestProperty_QuizBandsCoverMeansOneBandPerScore(t *testing.T) {
	accepted := 0
	forEachSeed(4000, func(r *rand.Rand) {
		top := r.IntN(7)
		var bands [][2]int
		for next := 0; next <= top; {
			end := next + r.IntN(top-next+1)
			bands = append(bands, [2]int{next, end})
			next = end + 1
		}
		// Half the time, break the clean split somewhere.
		if r.IntN(2) == 0 {
			i := r.IntN(len(bands))
			bands[i][r.IntN(2)] += r.IntN(5) - 2
		}
		r.Shuffle(len(bands), func(i, j int) { bands[i], bands[j] = bands[j], bands[i] })

		want := true
		results := make([]models.QuizResult, len(bands))
		for i := range bands {
			results[i] = models.QuizResult{Min: &bands[i][0], Max: &bands[i][1]}
			want = want && bands[i][0] >= 0 && bands[i][1] <= top && bands[i][0] <= bands[i][1]
		}
		for score := 0; score <= top; score++ {
			hits := 0
			for _, band := range bands {
				if band[0] <= score && score <= band[1] {
					hits++
				}
			}
			want = want && hits == 1
		}
		if want {
			accepted++
		}
		if got := bandsCover(results, top); got != want {
			t.Fatalf("bandsCover(%v, %d) = %v, want %v", bands, top, got, want)
		}
	})
	if accepted == 0 || accepted == 4000 {
		t.Fatalf("generator is one-sided: %d of 4000 cover", accepted)
	}
}
