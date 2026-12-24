package models

import "time"

type ErrorResponse struct {
	Error string `json:"error"`
}

type AuthRedirectResponse struct {
	Location string `json:"location"`
}

type UserRolePatchRequest struct {
	Role Role `json:"role"`
}

type HealthResponse struct {
	Status string `json:"status"`
}

type AuthorSummary struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Slug string `json:"slug"`
}

type CategorySummary struct {
	Name string `json:"name"`
	Slug string `json:"slug"`
}

type TaxonomySummary struct {
	Slug           string `json:"slug"`
	Name           string `json:"name"`
	CanonicalTitle string `json:"canonical_title"`
}

type ArticleListItem struct {
	Title         string            `json:"title"`
	ID            int64             `json:"id"`
	Authors       []AuthorSummary   `json:"authors"`
	Categories    []CategorySummary `json:"categories"`
	Excerpt       string            `json:"excerpt"`
	Slug          string            `json:"slug"`
	Status        ArticleStatus     `json:"status"`
	CommentStatus string            `json:"comment_status"`
	FeaturedImage string            `json:"featured_image"`
	// FeaturedImageVariants are resized copies of FeaturedImage, narrowest
	// first, for a srcset. Absent until they have been rendered; keep
	// FeaturedImage as the src fallback either way.
	FeaturedImageVariants []ImageVariant `json:"featured_image_variants,omitempty"`
	IsFeatured            bool           `json:"is_featured"`
	BreakingNews          bool           `json:"breaking_news"`
	PublishedDate         *time.Time     `json:"published_date,omitempty"`
	// Drafts have no published_date; the CMS listing falls back to this so an
	// unpublished row still shows a date.
	CreationDate *time.Time `json:"creation_date,omitempty"`
}

type Pagination struct {
	Page       int  `json:"page"`
	Limit      int  `json:"limit"`
	Offset     int  `json:"offset"`
	HasMore    bool `json:"has_more"`
	TotalCount int  `json:"total_count"`
}

type AuthorArticlesAuthor struct {
	ID          int64  `json:"id"`
	Slug        string `json:"slug"`
	DisplayName string `json:"display_name"`
}

type AuthorArticlesResponse struct {
	Author     AuthorArticlesAuthor `json:"author"`
	Articles   []ArticleListItem    `json:"articles"`
	Pagination Pagination           `json:"pagination"`
}

type ArticlesResponse struct {
	Articles   []ArticleListItem `json:"articles"`
	Pagination Pagination        `json:"pagination"`
}

type ArticleCreateResponse struct {
	ID   int64  `json:"id"`
	Slug string `json:"slug"`
}

type AuthorsResponse struct {
	Authors    []AuthorOverview `json:"authors"`
	Pagination Pagination       `json:"pagination"`
}

type SectionArticlesResponse struct {
	Section     TaxonomySummary   `json:"section"`
	Subsections []TaxonomySummary `json:"subsections"`
	Articles    []ArticleListItem `json:"articles"`
	Pagination  Pagination        `json:"pagination"`
}

type SubsectionArticlesResponse struct {
	Section    TaxonomySummary `json:"section"`
	Subsection TaxonomySummary `json:"subsection"`
	// Subsections are this subsection's OWN visible children, so a middle row
	// like Food gets the same link strip a section page has. Empty for a leaf,
	// which is most of them.
	Subsections []TaxonomySummary `json:"subsections"`
	Articles    []ArticleListItem `json:"articles"`
	Pagination  Pagination        `json:"pagination"`
}

type SEOResponse struct {
	SEOTitle        string `json:"seo_title"`
	MetaDescription string `json:"meta_description"`
	FocusKeyword    string `json:"focus_keyword"`
	// CanonicalURL is the editor-supplied override for syndicated or reprinted
	// pieces that should credit another publisher. Empty means "no override":
	// the public site falls back to its own /article/<slug> URL.
	CanonicalURL string `json:"canonical_url"`
	// NoIndex asks the public site to emit robots noindex for this article.
	NoIndex bool              `json:"noindex"`
	Tags    []CategorySummary `json:"tags"`
}

type ArticleDetailResponse struct {
	ID            int64             `json:"id"`
	Title         string            `json:"title"`
	Slug          string            `json:"slug"`
	Content       string            `json:"content"`
	Excerpt       string            `json:"excerpt"`
	Categories    []CategorySummary `json:"categories"`
	CommentStatus string            `json:"comment_status"`
	IsFeatured    bool              `json:"is_featured"`
	BreakingNews  bool              `json:"breaking_news"`
	Status        ArticleStatus     `json:"status"`
	FeaturedImage string            `json:"featured_image"`
	// FeaturedImageAlt is the article's own description of its featured image.
	// Empty means the public site has nothing to render, which is a defect worth
	// surfacing rather than papering over with the headline: an alt that repeats
	// the adjacent headline tells a screen-reader user nothing new.
	FeaturedImageAlt string `json:"featured_image_alt"`
	// FeaturedImageVariants are resized copies of FeaturedImage, narrowest
	// first, for a srcset. Absent until they have been rendered.
	FeaturedImageVariants []ImageVariant `json:"featured_image_variants,omitempty"`
	// ContentImageVariants are resized copies of the images inside Content,
	// keyed by each image's wp-content path as Content references it
	// ("wp-content/uploads/2026/08/photo-1024x683.jpg": URL-decoded, no host,
	// no query). Images with no renditions are absent.
	ContentImageVariants map[string][]ImageVariant `json:"content_image_variants,omitempty"`
	Authors              []AuthorSummary           `json:"authors"`
	SEO                  SEOResponse               `json:"seo"`
	Related              []ArticleListItem         `json:"related"`
	PublishedDate        *time.Time                `json:"published_date,omitempty"`
	// ModifiedDate is the article's last-edited time (the `mod_date` column the
	// public sitemap already reports as <lastmod>). Exposed so the public site's
	// NewsArticle dateModified agrees with the sitemap instead of silently
	// falling back to the publish date.
	ModifiedDate *time.Time `json:"modified_date,omitempty"`
}

type CommentResponse struct {
	ID           int64      `json:"id"`
	ArticleID    int64      `json:"article_id"`
	ParentID     int64      `json:"parent_id"`
	AuthorName   string     `json:"author_name"`
	AuthorURL    string     `json:"author_url,omitempty"`
	Content      string     `json:"content"`
	CreatedAt    *time.Time `json:"created_at,omitempty"`
	CreatedAtGMT *time.Time `json:"created_at_gmt,omitempty"`
	Status       string     `json:"status"`
	Type         string     `json:"type"`
}

type CommentInput struct {
	ParentID    int64  `json:"parent_id"`
	AuthorName  string `json:"author_name"`
	AuthorEmail string `json:"author_email"`
	AuthorURL   string `json:"author_url"`
	Content     string `json:"content"`
}

type ArticleCommentsResponse struct {
	ArticleSlug string            `json:"article_slug"`
	Comments    []CommentResponse `json:"comments"`
	TotalCount  int               `json:"total_count"`
}

type AdminCommentResponse struct {
	ID           int64      `json:"id"`
	ArticleID    int64      `json:"article_id"`
	ArticleTitle string     `json:"article_title"`
	ArticleSlug  string     `json:"article_slug"`
	ParentID     int64      `json:"parent_id"`
	AuthorName   string     `json:"author_name"`
	AuthorEmail  string     `json:"author_email,omitempty"`
	AuthorURL    string     `json:"author_url,omitempty"`
	Content      string     `json:"content"`
	CreatedAt    *time.Time `json:"created_at,omitempty"`
	CreatedAtGMT *time.Time `json:"created_at_gmt,omitempty"`
	Status       string     `json:"status"`
	Type         string     `json:"type"`
}

type AdminCommentsResponse struct {
	Comments   []AdminCommentResponse `json:"comments"`
	Pagination Pagination             `json:"pagination"`
	Counts     map[string]int         `json:"counts"`
}

type CommentStatusPatchRequest struct {
	Status string `json:"status"`
}

type HomepageLabel struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Slug string `json:"slug"`
}

type HomepageDevelopingStory struct {
	Slug       string          `json:"slug"`
	Link       string          `json:"link"`
	Title      string          `json:"title"`
	Excerpt    string          `json:"excerpt"`
	ShowInNews bool            `json:"show_in_news"`
	Label      []HomepageLabel `json:"label"`
}

type HomepageResponse struct {
	BreakingNews      BreakingNewsSettings      `json:"breaking_news"`
	Carousel          []HomepageCarouselSlide   `json:"carousel"`
	DevelopingStories []HomepageDevelopingStory `json:"developingstories"`
	ExhibitSpotlight  *ExhibitSpotlight         `json:"exhibit_spotlight,omitempty"`
	News              []ArticleListItem         `json:"news"`
	Opinion           []ArticleListItem         `json:"opinion"`
	Sports            []ArticleListItem         `json:"sports"`
	Entertainment     []ArticleListItem         `json:"entertainment"`
	CAndP             []ArticleListItem         `json:"candp"`
	Columns           []ArticleListItem         `json:"columns"`
}

// Classified moderation statuses.
const (
	ClassifiedStatusPending  = "pending"
	ClassifiedStatusApproved = "approved"
	ClassifiedStatusRejected = "rejected"
)

// Classified is a reader-submitted classified ad. Name and email are shown
// publicly once approved — that is the point of the listing, it is how readers
// answer an ad.
type Classified struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	Email      string     `json:"email"`
	Label      string     `json:"label"`
	Message    string     `json:"message"`
	EndDate    string     `json:"end_date"`
	Status     string     `json:"status"`
	DecidedAt  *time.Time `json:"decided_at,omitempty"`
	DecidedBy  string     `json:"decided_by,omitempty"`
	DecidedVia string     `json:"decided_via,omitempty"`
	CreatedAt  *time.Time `json:"created_at,omitempty"`
}

// PublicClassified is the part of a classified the public site lists. It names
// its fields rather than hiding some of Classified's, so a column added for
// moderators stays with them until someone adds it here.
type PublicClassified struct {
	ID        int64      `json:"id"`
	Name      string     `json:"name"`
	Email     string     `json:"email"`
	Label     string     `json:"label"`
	Message   string     `json:"message"`
	EndDate   string     `json:"end_date"`
	Status    string     `json:"status"`
	CreatedAt *time.Time `json:"created_at,omitempty"`
}

func (c Classified) Public() PublicClassified {
	return PublicClassified{
		ID: c.ID, Name: c.Name, Email: c.Email, Label: c.Label, Message: c.Message,
		EndDate: c.EndDate, Status: c.Status, CreatedAt: c.CreatedAt,
	}
}

// ClassifiedSubmitRequest is what the public submission form posts.
type ClassifiedSubmitRequest struct {
	Name    string `json:"name"`
	Email   string `json:"email"`
	Label   string `json:"label"`
	Message string `json:"message"`
	EndDate string `json:"end_date"`
}

type ClassifiedsResponse struct {
	Classifieds []PublicClassified `json:"classifieds"`
}

// ClassifiedsManageResponse is the editor-facing listing, with the per-status
// counts the moderation queue's filter tabs display. SlackConfigured tells the
// queue whether the Approve/Reject buttons on Slack notifications can work, so
// it does not point editors at a path that would time out in the channel.
type ClassifiedsManageResponse struct {
	Classifieds     []Classified   `json:"classifieds"`
	Pagination      Pagination     `json:"pagination"`
	Counts          map[string]int `json:"counts"`
	SlackConfigured bool           `json:"slack_configured"`
}

type ClassifiedStatusPatchRequest struct {
	Status string `json:"status"`
}

// RandomArticleResponse is the "surprise me" target for the public site, which
// only needs a slug to redirect to.
type RandomArticleResponse struct {
	Slug  string `json:"slug"`
	Title string `json:"title"`
}

// SitemapSlug is one entry in the public site's sitemap feed. The field names
// match what its sitemap routes already consume.
type SitemapSlug struct {
	Slug    string `json:"slug"`
	LastMod string `json:"lastmod"`
}

type SiteSettingsResponse struct {
	SiteTitle string `json:"site_title"`
}

// CachePurgeResponse reports a site-wide emergency purge.
type CachePurgeResponse struct {
	// Host is the public hostname whose whole Cloudflare cache was evicted.
	Host string `json:"host"`
	// PurgedAt is when the purge was accepted by Cloudflare (RFC 3339, UTC).
	PurgedAt string `json:"purged_at"`
}

type SiteSettingsPatchRequest struct {
	SiteTitle string `json:"site_title"`
}

// BreakingNewsItem is one story on the breaking-news banner. ArticleSlug is
// the slug alone, not a path, since the public site owns its URL shape; it is
// empty for a hand-typed banner, which links nowhere.
type BreakingNewsItem struct {
	Text        string `json:"text"`
	ArticleSlug string `json:"article_slug,omitempty"`
}

// BreakingNewsSettings controls the breaking-news banner shown on the public
// homepage: whether it is visible and the stories it scrolls.
//
// Items is the banner. Text and ArticleSlug describe Items[0], the newest
// story, and exist because the public site read them before the banner could
// carry more than one: they are the single-story view of the same state, not a
// second copy of it, so a reader that never learns about Items keeps working
// and shows the newest breaking story.
type BreakingNewsSettings struct {
	Enabled     bool               `json:"enabled"`
	Text        string             `json:"text"`
	ArticleSlug string             `json:"article_slug,omitempty"`
	Items       []BreakingNewsItem `json:"items,omitempty"`
}

// Sources a banner can come from; an article wins over the manual banner.
const (
	BreakingNewsSourceNone    = "none"
	BreakingNewsSourceManual  = "manual"
	BreakingNewsSourceArticle = "article"
)

// BreakingNewsState is the banner as resolved for a request: the effective
// Enabled/Text the public site renders, plus what produced them. Manual is the
// hand-typed fallback, kept separate so Settings can still edit it while an
// article overrides it.
type BreakingNewsState struct {
	BreakingNewsSettings
	Source       string               `json:"source"`
	ArticleTitle string               `json:"article_title,omitempty"`
	Manual       BreakingNewsSettings `json:"manual"`
	// WindowHours is 0 (the default) when a flagged article holds the banner
	// indefinitely.
	WindowHours int `json:"window_hours"`
}

type BreakingNewsSettingsResponse = BreakingNewsState

// BreakingNewsSettingsPatchRequest edits the manual banner only. WindowHours
// is optional, so a caller toggling the banner need not know the current
// window; 0 means no time limit.
type BreakingNewsSettingsPatchRequest struct {
	Enabled     bool   `json:"enabled"`
	Text        string `json:"text"`
	WindowHours *int   `json:"window_hours,omitempty"`
}

// HomepageCarouselSlide is one public Splide carousel item for Scalene's
// homepage. ImageURL may be empty for a text-only slide.
type HomepageCarouselSlide struct {
	Enabled         bool   `json:"enabled"`
	Title           string `json:"title"`
	LinkURL         string `json:"link_url"`
	ImageURL        string `json:"image_url"`
	BackgroundColor string `json:"background_color"`
	TextColor       string `json:"text_color"`
	DesktopOnly     bool   `json:"desktop_only"`
}

type HomepageCarouselSettingsResponse struct {
	Slides []HomepageCarouselSlide `json:"slides"`
}

type HomepageCarouselSettingsPatchRequest = HomepageCarouselSettingsResponse

// ExhibitSpotlight is one entry in the Academy of Natural Sciences farewell
// series. FeatureDate is a calendar date (YYYY-MM-DD) read in New York time;
// the homepage serves the first enabled entry dated today.
type ExhibitSpotlight struct {
	Slug        string   `json:"slug"`
	FeatureDate string   `json:"feature_date"`
	Enabled     bool     `json:"enabled"`
	Title       string   `json:"title"`
	Kicker      string   `json:"kicker"`
	Body        string   `json:"body"`
	Tenure      string   `json:"tenure"`
	FunFacts    []string `json:"fun_facts"`
	// LinkURL is where the homepage picture links; empty means the Academy site.
	LinkURL        string   `json:"link_url"`
	ImageURL       string   `json:"image_url"`
	ImageAlt       string   `json:"image_alt"`
	ImageCredit    string   `json:"image_credit"`
	ImageCreditURL string   `json:"image_credit_url"`
	Sources        []string `json:"sources"`
}

type ExhibitSpotlightSettingsResponse struct {
	Entries []ExhibitSpotlight `json:"entries"`
}

type ExhibitSpotlightSettingsPatchRequest = ExhibitSpotlightSettingsResponse

// Footer entry kinds. A column is a flat ordered list rather than a heading
// plus children because the live footer stacks two groups in one column
// ("Columns" under "Opinion", "Special Editions" under "Comics & Puzzles"),
// separated by a blank line — which a single-heading shape cannot express.
const (
	FooterEntryLink    = "link"
	FooterEntryHeading = "heading"
	FooterEntrySpacer  = "spacer"
)

// FooterEntry is one line in a footer column. NewTab drives target="_blank",
// which the external links (application form, print archive, The Rectangle)
// need and the internal ones must not have. Spacers carry no label or href.
//
// VisibleFrom schedules a link: an RFC3339 instant before which the public
// site should not render the entry. The CMS stores and serves scheduled
// entries unchanged, future ones included; the public site decides whether to
// render them, so a launch needs no CMS edit at the moment it happens.
type FooterEntry struct {
	Kind        string `json:"kind"`
	Label       string `json:"label"`
	Href        string `json:"href"`
	NewTab      bool   `json:"new_tab"`
	VisibleFrom string `json:"visible_from,omitempty" format:"date-time" example:"2026-10-10T13:00:00Z"`
}

// FooterColumn is one column of the public-site footer.
type FooterColumn struct {
	Entries []FooterEntry `json:"entries"`
}

// FooterSettings is the whole public-site footer menu. The public site keeps
// its own hardcoded copy as a fallback, so an empty Columns list is valid and
// simply means "nothing customized yet".
type FooterSettings struct {
	Columns []FooterColumn `json:"columns"`
}

type FooterSettingsResponse = FooterSettings

type FooterSettingsPatchRequest = FooterSettings

// LegacyRedirect is one old WordPress URL and where it now lives on the public
// site. SourceKind says what Source is matched against: "path" (the request
// path), "post_id" (the ?p= value) or "slug" (a post's last path segment).
// Source is lowercase and percent-encoded, exactly as WordPress stored it.
// Target is a path on the public site, empty when Status is 410.
type LegacyRedirect struct {
	SourceKind string `json:"source_kind"`
	Source     string `json:"source"`
	Target     string `json:"target"`
	Status     int    `json:"status"`
}

type LegacyRedirectsResponse struct {
	Redirects []LegacyRedirect `json:"redirects"`
}

// SEOSettings holds the site-wide SEO / social defaults.
type SEOSettings struct {
	OGTitle       string `json:"og_title"`
	OGDescription string `json:"og_description"`
	SitemapURL    string `json:"sitemap_url"`
	RobotsURL     string `json:"robots_url"`
}

type SEOSettingsResponse = SEOSettings

type SEOSettingsPatchRequest = SEOSettings

// SEOIssue is a single SEO problem found on a published article.
type SEOIssue struct {
	ArticleID int64  `json:"article_id"`
	Slug      string `json:"slug"`
	Title     string `json:"title"`
	Type      string `json:"type"` // "error" | "warning"
	Issue     string `json:"issue"`
}

// SEOAuditResponse is the result of scanning published articles for SEO issues.
// Issues is capped server-side; TotalIssues is the full count before capping.
type SEOAuditResponse struct {
	Issues         []SEOIssue `json:"issues"`
	TotalIssues    int        `json:"total_issues"`
	PublishedCount int        `json:"published_count"`
}

type PollOptionRequest struct {
	Option string `json:"option"`
}

type PollOptionRenameRequest struct {
	OldOption string `json:"old_option"`
	NewOption string `json:"new_option"`
}

type PollTitleRequest struct {
	Title string `json:"title"`
}

type PollCountsResponse struct {
	Counts map[string]int64 `json:"counts"`
}

type PollOptionsResponse struct {
	Options []string `json:"options"`
}

type PollTitleResponse struct {
	Title string `json:"title"`
}

// PollOptionView is one option of a poll, with its share of the vote
// precomputed so every consumer renders the same percentage.
type PollOptionView struct {
	ID         int64   `json:"id"`
	Option     string  `json:"option"`
	Votes      int64   `json:"votes"`
	Percentage float64 `json:"percentage"`
}

// PollView is a full poll: the question, when it ran, and its results.
// StartsAt/EndsAt are RFC3339 strings, or empty when unset; an absent EndsAt
// is what the public archive renders as "No Expiry".
//
// Status is what an editor set. State is what that means right now once the
// date window is taken into account (draft/scheduled/live/ended/superseded/
// closed). Clients should display State and never re-derive it, so the
// editor and the public site can never disagree about what is running.
type PollView struct {
	ID         int64            `json:"id"`
	Question   string           `json:"question"`
	Status     string           `json:"status"`
	State      string           `json:"state"`
	StartsAt   string           `json:"starts_at,omitempty"`
	EndsAt     string           `json:"ends_at,omitempty"`
	TotalVotes int64            `json:"total_votes"`
	Options    []PollOptionView `json:"options"`
}

type PollListResponse struct {
	Polls []PollView `json:"polls"`
}

type PollResponse struct {
	Poll PollView `json:"poll"`
}

// PollRequest creates or updates a poll. Pointer fields distinguish "not
// supplied" from "set to empty", which is how a PATCH clears an end date
// (explicit null) without every other PATCH wiping it.
//
// StartsAt/EndsAt must be RFC3339 with a UTC offset. A zoneless timestamp is
// rejected rather than assumed to be UTC, which used to move a scheduled poll
// by the paper's offset.
type PollRequest struct {
	Question *string  `json:"question"`
	Status   *string  `json:"status"`
	StartsAt *string  `json:"starts_at"`
	EndsAt   *string  `json:"ends_at"`
	Options  []string `json:"options"`
}

type PollOptionNameRequest struct {
	Option string `json:"option"`
}

type DevelopingStory struct {
	Title       string `json:"title"`
	Description string `json:"description"`
}

type DevelopingStoryRequest struct {
	Title       string `json:"title"`
	Description string `json:"description"`
}

type DevelopingStoriesResponse struct {
	Stories []DevelopingStory `json:"stories"`
}

type ActivityEventResponse struct {
	ID        string    `json:"id"`
	User      string    `json:"user"`
	Action    string    `json:"action"`
	Target    string    `json:"target"`
	Date      time.Time `json:"date"`
	UserRole  string    `json:"user_role,omitempty"`
	Message   string    `json:"message,omitempty"`
	Level     string    `json:"level,omitempty"`
	Method    string    `json:"method,omitempty"`
	Path      string    `json:"path,omitempty"`
	RawStatus int       `json:"status,omitempty"`
}

type ActivityResponse struct {
	Events     []ActivityEventResponse `json:"events"`
	TotalCount int                     `json:"total_count"`
}

type MediaResponse struct {
	Media      []Media    `json:"media"`
	Pagination Pagination `json:"pagination"`
}

// MediaGalleryResponse is the trimmed, unpaginated shape used by pickers (the
// featured-image chooser and the editor's insert-image flow).
type MediaGalleryResponse struct {
	Media []MediaOverview `json:"media"`
}

// InstagramEmbedRequest names the post whose images the editor wants copied
// into the media library before it writes the [instagram] shortcode.
type InstagramEmbedRequest struct {
	URL string `json:"url"`
}

// InstagramEmbedResponse lists the stored copies as site-relative wp-content
// paths, in the post's order, ready for the shortcode's media attribute.
type InstagramEmbedResponse struct {
	Media []string `json:"media"`
}

// MediaFetchRequest asks the server to copy a remote image into the library.
// URL must be an absolute http(s) URL; see PostMediaFetch for what is refused.
type MediaFetchRequest struct {
	URL string `json:"url"`
}

// MediaUploadResponse describes a stored media asset. Path is the canonical
// wp-content-relative path (what to persist as an article's photo_url); URL is
// that path rendered through the configured media base for immediate display.
type MediaUploadResponse struct {
	ID          int64  `json:"id"`
	Path        string `json:"path"`
	URL         string `json:"url"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
}

// MediaIndexResponse reports what a filesystem reindex found. Walked counts
// every filesystem entry visited (the corpus is mostly WordPress derivatives
// that are skipped before any stat, so this is the only counter that moves
// steadily); Scanned counts eligible files; Added counts rows newly inserted;
// Skipped counts files already present in the library.
type MediaIndexResponse struct {
	Walked  int `json:"walked"`
	Scanned int `json:"scanned"`
	Added   int `json:"added"`
	Skipped int `json:"skipped"`
}

// MediaIndexStatusResponse describes an index run. The walk takes minutes on a
// large corpus, far longer than proxies allow a request to hang, so it runs in
// the background and is polled through this shape.
type MediaIndexStatusResponse struct {
	Running    bool               `json:"running"`
	StartedAt  *time.Time         `json:"started_at,omitempty"`
	FinishedAt *time.Time         `json:"finished_at,omitempty"`
	Progress   MediaIndexResponse `json:"progress"`
	Error      string             `json:"error,omitempty"`
}
