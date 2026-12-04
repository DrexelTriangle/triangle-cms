package models

import "time"

// ArticlePreviewRequest is the editor's current, possibly unsaved, state of an
// article: the same fields the editor's save sends, plus the id of the article
// being edited (absent for a new one).
type ArticlePreviewRequest struct {
	ArticleID       *int64   `json:"article_id,omitempty"`
	Title           string   `json:"title"`
	Content         string   `json:"content"`
	Excerpt         string   `json:"excerpt"`
	Categories      []string `json:"categories"`
	Tags            []string `json:"tags"`
	Authors         []int64  `json:"authors"`
	PhotoURL        string   `json:"photo_url"`
	PhotoAlt        string   `json:"photo_alt"`
	IsFeatured      bool     `json:"is_featured"`
	BreakingNews    bool     `json:"breaking_news"`
	CommentStatus   string   `json:"comment_status"`
	FocusKeyword    string   `json:"focus_keyword"`
	MetaDescription string   `json:"meta_description"`
	SEOTitle        string   `json:"seo_title"`
	CanonicalURL    string   `json:"canonical_url"`
	NoIndex         bool     `json:"noindex"`
	// PublishedDate is the scheduled publish time, if the editor has set one
	// (RFC 3339). Otherwise the preview shows the stored publish date of an
	// existing article, or now.
	PublishedDate string `json:"published_date,omitempty"`
}

// ArticlePreviewResponse names a stored preview. The public site renders it at
// /preview/{token} until ExpiresAt.
type ArticlePreviewResponse struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}
