package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	db "server/internal/database"
	"server/internal/models"
)

func TestNewArticlePreviewToken_IsWellFormedAndUnique(t *testing.T) {
	seen := map[string]bool{}
	for range 50 {
		token, err := newArticlePreviewToken()
		if err != nil {
			t.Fatal(err)
		}
		if !articlePreviewTokenPattern.MatchString(token) {
			t.Fatalf("token %q does not match the accepted pattern", token)
		}
		if seen[token] {
			t.Fatalf("duplicate token %q", token)
		}
		seen[token] = true
	}
}

// A malformed token must 404 before the handler goes anywhere near the
// database (conn is nil here: reaching it would panic).
func TestGetArticlePreview_MalformedTokenIs404WithoutQuery(t *testing.T) {
	for _, token := range []string{"", "short", strings.Repeat("a", 44), strings.Repeat("a", 42) + "!", "../" + strings.Repeat("a", 40)} {
		req := httptest.NewRequest(http.MethodGet, "/v1/article-previews/x", nil)
		req.SetPathValue("token", token)
		rec := httptest.NewRecorder()
		GetArticlePreview(nil).ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("token %q: status %d, want 404", token, rec.Code)
		}
		if got := rec.Header().Get("Cache-Control"); got != uncacheableCacheControl {
			t.Fatalf("token %q: Cache-Control %q, want %q", token, got, uncacheableCacheControl)
		}
	}
}

func TestPreviewSnapshotFromRequest_PublishDate(t *testing.T) {
	now := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)
	stored := time.Date(2026, 3, 1, 9, 30, 0, 0, time.UTC)
	id := int64(7)

	cases := []struct {
		name string
		req  models.ArticlePreviewRequest
		base *db.ArticlePreviewBase
		want time.Time
	}{
		{"new article shows now", models.ArticlePreviewRequest{}, nil, now},
		{"existing article keeps its publish date", models.ArticlePreviewRequest{ArticleID: &id}, &db.ArticlePreviewBase{Slug: "s", PublishedAt: &stored}, stored},
		{"unpublished existing article shows now", models.ArticlePreviewRequest{ArticleID: &id}, &db.ArticlePreviewBase{Slug: "s"}, now},
		{"schedule wins", models.ArticlePreviewRequest{ArticleID: &id, PublishedDate: "2027-01-02T10:00:00-05:00"}, &db.ArticlePreviewBase{Slug: "s", PublishedAt: &stored}, time.Date(2027, 1, 2, 15, 0, 0, 0, time.UTC)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := previewSnapshotFromRequest(tc.req, nil, tc.base, now)
			if err != nil {
				t.Fatal(err)
			}
			if s.PublishedAt == nil || !s.PublishedAt.Equal(tc.want) {
				t.Fatalf("published %v, want %v", s.PublishedAt, tc.want)
			}
		})
	}

	if _, err := previewSnapshotFromRequest(models.ArticlePreviewRequest{PublishedDate: "tomorrow"}, nil, nil, now); err == nil {
		t.Fatal("a malformed published_date must be rejected")
	}
}

func TestPreviewSnapshotFromRequest_InheritsStoredSlugAndDefaults(t *testing.T) {
	id := int64(7)
	s, err := previewSnapshotFromRequest(
		models.ArticlePreviewRequest{ArticleID: &id, Title: "  Headline  "},
		nil,
		&db.ArticlePreviewBase{Slug: "stored-slug"},
		time.Now(),
	)
	if err != nil {
		t.Fatal(err)
	}
	if s.Slug != "stored-slug" || s.ID != 7 || s.Title != "Headline" {
		t.Fatalf("got slug %q id %d title %q", s.Slug, s.ID, s.Title)
	}
	if s.CommentStatus != "open" || s.Status != models.ArticleStatusDraft {
		t.Fatalf("got comment_status %q status %q", s.CommentStatus, s.Status)
	}
	if s.Categories == nil || s.Tags == nil {
		t.Fatal("categories and tags must serialise as [] rather than null")
	}
}

// The preview is only 1:1 with the live page if the stored snapshot, once read
// back, produces exactly the response GetArticle would for the same article.
// Tags matter here: models.Article does not serialise them.
func TestArticlePreviewSnapshot_RoundTripMatchesArticleDetail(t *testing.T) {
	pub := time.Date(2026, 3, 1, 9, 30, 0, 0, time.UTC)
	mod := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)
	article := models.Article{
		ID:              7,
		Title:           "Headline",
		Slug:            "headline",
		Content:         "<p>Body</p>",
		Excerpt:         "Dek",
		Categories:      []string{"News"},
		Tags:            []string{"Drexel", "Budget"},
		Authors:         []models.AuthorOverview{{ID: 3, DisplayName: "A Writer", Slug: "awriter"}},
		PhotoURL:        "https://example.org/wp-content/uploads/a.jpg",
		PhotoAlt:        "A photo",
		BreakingNews:    true,
		Status:          models.ArticleStatusDraft,
		CommentStatus:   "open",
		FocusKeyword:    "k",
		MetaDescription: "m",
		SEOTitle:        "s",
		CanonicalURL:    "https://example.org/x",
		NoIndex:         true,
		PublishedAt:     &pub,
		ModifiedAt:      &mod,
	}
	snapshot := articlePreviewSnapshot{
		ID: article.ID, Title: article.Title, Slug: article.Slug, Content: article.Content, Excerpt: article.Excerpt,
		Categories: article.Categories, Tags: article.Tags, Authors: article.Authors, PhotoURL: article.PhotoURL,
		PhotoAlt: article.PhotoAlt, IsFeatured: article.IsFeatured, BreakingNews: article.BreakingNews, Status: article.Status,
		CommentStatus: article.CommentStatus, FocusKeyword: article.FocusKeyword, MetaDescription: article.MetaDescription,
		SEOTitle: article.SEOTitle, CanonicalURL: article.CanonicalURL, NoIndex: article.NoIndex,
		PublishedAt: article.PublishedAt, ModifiedAt: article.ModifiedAt,
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var back articlePreviewSnapshot
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	got, want := articleDetail(back.article()), articleDetail(article)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round-tripped preview differs from the article detail:\n got %+v\nwant %+v", got, want)
	}
	if len(got.SEO.Tags) != 2 {
		t.Fatalf("tags lost in the round trip: %+v", got.SEO.Tags)
	}
}
