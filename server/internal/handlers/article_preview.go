package handlers

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	db "server/internal/database"
	"server/internal/middleware"
	"server/internal/models"
)

// Article previews let an editor see an article exactly as the public site will
// render it, before saving or publishing. The editor POSTs its current state;
// the CMS stores it under a random token; the public site's /preview/{token}
// page reads it back through GetArticlePreview, which answers in the same shape
// as GetArticle (both go through articleDetail), and renders it with the real
// article template.

// articlePreviewTTL is how long a preview link works. Long enough to send the
// link to another editor for a read; short enough that a leaked link to a
// story still under embargo stops working the same day.
const articlePreviewTTL = 24 * time.Hour

// articlePreviewMaxBody caps the request. Bodies are HTML with images linked,
// not inlined, so this is far above any real article.
const articlePreviewMaxBody = 8 << 20

// 32 random bytes, base64url without padding.
var articlePreviewTokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

func newArticlePreviewToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// articlePreviewSnapshot is what is stored for a preview: the article as
// models.Article would hold it, with authors already resolved. Its own type
// because models.Article does not serialise its tags.
type articlePreviewSnapshot struct {
	ID              int64                   `json:"id"`
	Title           string                  `json:"title"`
	Slug            string                  `json:"slug"`
	Content         string                  `json:"content"`
	Excerpt         string                  `json:"excerpt"`
	Categories      []string                `json:"categories"`
	Tags            []string                `json:"tags"`
	Authors         []models.AuthorOverview `json:"authors"`
	PhotoURL        string                  `json:"photo_url"`
	PhotoAlt        string                  `json:"photo_alt"`
	IsFeatured      bool                    `json:"is_featured"`
	BreakingNews    bool                    `json:"breaking_news"`
	Status          models.ArticleStatus    `json:"status"`
	CommentStatus   string                  `json:"comment_status"`
	FocusKeyword    string                  `json:"focus_keyword"`
	MetaDescription string                  `json:"meta_description"`
	SEOTitle        string                  `json:"seo_title"`
	CanonicalURL    string                  `json:"canonical_url"`
	NoIndex         bool                    `json:"noindex"`
	PublishedAt     *time.Time              `json:"published_date,omitempty"`
	ModifiedAt      *time.Time              `json:"modified_date,omitempty"`
}

func (s articlePreviewSnapshot) article() models.Article {
	return models.Article{
		ID:              s.ID,
		Title:           s.Title,
		Slug:            s.Slug,
		Content:         s.Content,
		Excerpt:         s.Excerpt,
		Categories:      s.Categories,
		Tags:            s.Tags,
		Authors:         s.Authors,
		PhotoURL:        s.PhotoURL,
		PhotoAlt:        s.PhotoAlt,
		IsFeatured:      s.IsFeatured,
		BreakingNews:    s.BreakingNews,
		Status:          s.Status,
		CommentStatus:   s.CommentStatus,
		FocusKeyword:    s.FocusKeyword,
		MetaDescription: s.MetaDescription,
		SEOTitle:        s.SEOTitle,
		CanonicalURL:    s.CanonicalURL,
		NoIndex:         s.NoIndex,
		PublishedAt:     s.PublishedAt,
		ModifiedAt:      s.ModifiedAt,
	}
}

// previewSnapshotFromRequest turns the editor's state into a snapshot. base is
// the stored row of the article being edited, if any; now is injected for
// tests. The publish date shown is, in order: the schedule the editor set, the
// stored publish date, now -- the date the byline would carry if the editor
// pressed publish at this moment.
func previewSnapshotFromRequest(req models.ArticlePreviewRequest, authors []models.AuthorOverview, base *db.ArticlePreviewBase, now time.Time) (articlePreviewSnapshot, error) {
	s := articlePreviewSnapshot{
		Title:           strings.TrimSpace(req.Title),
		Content:         req.Content,
		Excerpt:         strings.TrimSpace(req.Excerpt),
		Categories:      nonNilStrings(req.Categories),
		Tags:            nonNilStrings(req.Tags),
		Authors:         authors,
		PhotoURL:        strings.TrimSpace(req.PhotoURL),
		PhotoAlt:        strings.TrimSpace(req.PhotoAlt),
		IsFeatured:      req.IsFeatured,
		BreakingNews:    req.BreakingNews,
		Status:          models.ArticleStatusDraft,
		CommentStatus:   strings.TrimSpace(req.CommentStatus),
		FocusKeyword:    strings.TrimSpace(req.FocusKeyword),
		MetaDescription: strings.TrimSpace(req.MetaDescription),
		SEOTitle:        strings.TrimSpace(req.SEOTitle),
		CanonicalURL:    strings.TrimSpace(req.CanonicalURL),
		NoIndex:         req.NoIndex,
	}
	if s.CommentStatus == "" {
		s.CommentStatus = "open"
	}
	if req.ArticleID != nil {
		s.ID = *req.ArticleID
	}
	if base != nil {
		s.Slug = base.Slug
	}

	modified := now.UTC()
	s.ModifiedAt = &modified
	switch {
	case strings.TrimSpace(req.PublishedDate) != "":
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(req.PublishedDate))
		if err != nil {
			return articlePreviewSnapshot{}, errors.New("published_date must be RFC 3339")
		}
		t = t.UTC()
		s.PublishedAt = &t
	case base != nil && base.PublishedAt != nil:
		t := *base.PublishedAt
		s.PublishedAt = &t
	default:
		s.PublishedAt = &modified
	}
	return s, nil
}

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// @Summary Create an article preview
// @Description Stores the editor's current (possibly unsaved) article state and returns a token. The public site renders it at /preview/{token}; GET /v1/article-previews/{token} serves it in the GET /v1/articles/{slug} shape. Expires after 24 hours.
// @Tags articles
// @Accept json
// @Produce json
// @Param body body models.ArticlePreviewRequest true "Current editor state"
// @Success 201 {object} models.ArticlePreviewResponse
// @Failure 400 {object} models.ErrorResponse
// @Failure 403 {object} models.ErrorResponse
// @Failure 404 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Security BearerAuth
// @Router /v1/article-previews [post]
func PostArticlePreview(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireArticleWriteRole(w, r) {
			return
		}
		var req models.ArticlePreviewRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, articlePreviewMaxBody)).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}

		var base *db.ArticlePreviewBase
		if req.ArticleID != nil {
			stored, found, err := db.LoadArticlePreviewBase(r.Context(), conn, *req.ArticleID)
			if err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			if !found {
				writeError(w, http.StatusNotFound, "article not found")
				return
			}
			base = &stored
		}

		authors, err := db.LoadAuthorOverviewsByIDs(r.Context(), conn, req.Authors)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}

		now := time.Now().UTC()
		snapshot, err := previewSnapshotFromRequest(req, authors, base, now)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		encoded, err := json.Marshal(snapshot)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}

		token, err := newArticlePreviewToken()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "could not generate preview token")
			return
		}
		createdBy := ""
		if user, ok := middleware.UserFromContext(r.Context()); ok {
			createdBy = user.Email
		}
		expiresAt := now.Add(articlePreviewTTL)
		if err := db.InsertArticlePreview(r.Context(), conn, token, req.ArticleID, encoded, createdBy, expiresAt); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}

		w.Header().Set("Cache-Control", uncacheableCacheControl)
		writeJSON(w, http.StatusCreated, models.ArticlePreviewResponse{Token: token, ExpiresAt: expiresAt})
	}
}

// @Summary Read an article preview
// @Description Public: the token is the credential. Answers in the GET /v1/articles/{slug} shape (related is always empty). Never cached. Unknown and expired tokens both answer 404.
// @Tags articles
// @Produce json
// @Param token path string true "Preview token"
// @Success 200 {object} models.ArticleDetailResponse
// @Failure 404 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Router /v1/article-previews/{token} [get]
func GetArticlePreview(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// A preview is an unpublished draft: no shared cache may keep it, and no
		// search engine may index the page the site builds from it.
		w.Header().Set("Cache-Control", uncacheableCacheControl)
		w.Header().Set("X-Robots-Tag", "noindex, nofollow")

		token := r.PathValue("token")
		// Malformed tokens get the same 404 as unknown ones, without a query.
		if !articlePreviewTokenPattern.MatchString(token) {
			writeError(w, http.StatusNotFound, "preview not found")
			return
		}
		raw, err := db.GetArticlePreviewSnapshot(r.Context(), conn, token)
		if errors.Is(err, db.ErrArticlePreviewNotFound) {
			writeError(w, http.StatusNotFound, "preview not found")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		var snapshot articlePreviewSnapshot
		if err := json.Unmarshal(raw, &snapshot); err != nil {
			writeError(w, http.StatusInternalServerError, "stored preview is unreadable")
			return
		}
		writeJSON(w, http.StatusOK, articleDetail(snapshot.article()))
	}
}
