package handlers

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"server/internal/activity"
	db "server/internal/database"
	"server/internal/models"
)

// @Summary Get site settings
// @Tags settings
// @Produce json
// @Success 200 {object} models.SiteSettingsResponse
// @Failure 500 {object} models.ErrorResponse
// @Router /v1/settings/site [get]
func GetSiteSettings(conn *sql.DB) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		siteTitle, err := db.GetSiteTitle(r.Context(), conn)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to fetch site settings")
			return
		}
		setAlwaysPublicCache(w)
		writeJSON(w, http.StatusOK, models.SiteSettingsResponse{SiteTitle: siteTitle})
	})
}

// @Summary Update site settings
// @Tags settings
// @Accept json
// @Produce json
// @Param body body models.SiteSettingsPatchRequest true "Site settings"
// @Success 200 {object} models.SiteSettingsResponse
// @Failure 400 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Security BearerAuth
// @Router /v1/settings/site [patch]
func PatchSiteSettings(conn *sql.DB) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body models.SiteSettingsPatchRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}

		siteTitle := strings.TrimSpace(body.SiteTitle)
		if siteTitle == "" {
			writeError(w, http.StatusBadRequest, "site_title is required")
			return
		}

		if err := db.SetSiteTitle(r.Context(), conn, siteTitle); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to update site settings")
			return
		}
		purgeSiteChrome(conn)
		activity.LogRequest(r, "settings_changed", "Site title updated", "site_title", siteTitle)
		writeJSON(w, http.StatusOK, models.SiteSettingsResponse{SiteTitle: siteTitle})
	})
}

// @Summary Get breaking-news banner settings
// @Tags settings
// @Produce json
// @Success 200 {object} models.BreakingNewsSettingsResponse
// @Failure 500 {object} models.ErrorResponse
// @Router /v1/settings/breaking-news [get]
func GetBreakingNews(conn *sql.DB) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		state, err := db.GetBreakingNewsState(r.Context(), conn)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to fetch breaking-news settings")
			return
		}
		// The 60s cache matches the scheduler tick, so an article-driven banner
		// lands within a tick of its article.
		setAlwaysPublicCache(w)
		writeJSON(w, http.StatusOK, state)
	})
}

// @Summary Update breaking-news banner settings
// @Tags settings
// @Accept json
// @Produce json
// @Param body body models.BreakingNewsSettingsPatchRequest true "Breaking-news settings"
// @Success 200 {object} models.BreakingNewsSettingsResponse
// @Failure 400 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Security BearerAuth
// @Router /v1/settings/breaking-news [patch]
func PatchBreakingNews(conn *sql.DB) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body models.BreakingNewsSettingsPatchRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}

		body.Text = strings.TrimSpace(body.Text)
		if body.Enabled && body.Text == "" {
			writeError(w, http.StatusBadRequest, "text is required when the banner is enabled")
			return
		}

		// Omitted means "leave the window alone", so read it back rather than
		// defaulting it.
		window, err := db.GetBreakingNewsWindow(r.Context(), conn)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to fetch breaking-news settings")
			return
		}
		if body.WindowHours != nil {
			// 0 means "no limit", so only a negative value is a mistake.
			if *body.WindowHours < 0 {
				writeError(w, http.StatusBadRequest, "window_hours cannot be negative")
				return
			}
			window = db.NormalizeBreakingNewsWindow(*body.WindowHours)
		}

		manual := models.BreakingNewsSettings{Enabled: body.Enabled, Text: body.Text}
		if err := db.SetBreakingNews(r.Context(), conn, manual, window); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to update breaking-news settings")
			return
		}
		logState := "disabled"
		if body.Enabled {
			logState = "enabled"
		}
		purgeHomepage()
		activity.LogRequest(r, "settings_changed", "Breaking-news banner updated", "breaking_news", logState)

		// Re-resolved rather than echoed: a flagged article may be overriding
		// the manual banner that was just saved.
		state, err := db.GetBreakingNewsState(r.Context(), conn)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to fetch breaking-news settings")
			return
		}
		writeJSON(w, http.StatusOK, state)
	})
}

// @Summary Get homepage carousel settings
// @Tags settings
// @Produce json
// @Success 200 {object} models.HomepageCarouselSettingsResponse
// @Failure 500 {object} models.ErrorResponse
// @Router /v1/settings/homepage-carousel [get]
func GetHomepageCarousel(conn *sql.DB) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slides, err := db.GetHomepageCarousel(r.Context(), conn)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to fetch homepage carousel settings")
			return
		}
		setAlwaysPublicCache(w)
		writeJSON(w, http.StatusOK, models.HomepageCarouselSettingsResponse{Slides: slides})
	})
}

// @Summary Update homepage carousel settings
// @Tags settings
// @Accept json
// @Produce json
// @Param body body models.HomepageCarouselSettingsPatchRequest true "Homepage carousel settings"
// @Success 200 {object} models.HomepageCarouselSettingsResponse
// @Failure 400 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Security BearerAuth
// @Router /v1/settings/homepage-carousel [patch]
func PatchHomepageCarousel(conn *sql.DB) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body models.HomepageCarouselSettingsPatchRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}

		slides := db.NormalizeHomepageCarouselSlides(body.Slides)
		if err := validateHomepageCarouselSlides(slides); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}

		if err := db.SetHomepageCarousel(r.Context(), conn, slides); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to update homepage carousel settings")
			return
		}
		purgeHomepage()
		activity.LogRequest(r, "settings_changed", "Homepage carousel updated", "homepage_carousel", strconv.Itoa(len(slides)))
		writeJSON(w, http.StatusOK, models.HomepageCarouselSettingsResponse{Slides: slides})
	})
}

// @Summary Get the public-site footer menu
// @Tags settings
// @Produce json
// @Success 200 {object} models.FooterSettingsResponse
// @Failure 500 {object} models.ErrorResponse
// @Router /v1/settings/footer [get]
func GetFooterSettings(conn *sql.DB) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		settings, err := db.GetFooterSettings(r.Context(), conn)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to fetch footer settings")
			return
		}
		setAlwaysPublicCache(w)
		writeJSON(w, http.StatusOK, settings)
	})
}

// @Summary List the redirects for retired WordPress URLs
// @Description Every legacy_redirects row, for Delta's nginx sync to turn into maps for the old WordPress host (cms.thetriangle.org).
// @Tags settings
// @Produce json
// @Success 200 {object} models.LegacyRedirectsResponse
// @Failure 500 {object} models.ErrorResponse
// @Router /v1/legacy-redirects [get]
func GetLegacyRedirects(conn *sql.DB) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirects, err := db.ListLegacyRedirects(r.Context(), conn)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to fetch legacy redirects")
			return
		}
		setAlwaysPublicCache(w)
		writeJSON(w, http.StatusOK, models.LegacyRedirectsResponse{Redirects: redirects})
	})
}

// @Summary Update the public-site footer menu
// @Tags settings
// @Accept json
// @Produce json
// @Param body body models.FooterSettingsPatchRequest true "Footer menu"
// @Success 200 {object} models.FooterSettingsResponse
// @Failure 400 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Security BearerAuth
// @Router /v1/settings/footer [patch]
func PatchFooterSettings(conn *sql.DB) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body models.FooterSettingsPatchRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		if err := validateFooterColumns(body.Columns); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}

		if err := db.SetFooterSettings(r.Context(), conn, body); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to update footer settings")
			return
		}

		// Read back rather than echo: the stored menu is normalized, and an
		// empty save reverts to the default columns.
		saved, err := db.GetFooterSettings(r.Context(), conn)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to fetch footer settings")
			return
		}
		purgeSiteChrome(conn)
		activity.LogRequest(r, "settings_changed", "Footer menu updated")
		writeJSON(w, http.StatusOK, saved)
	})
}

// @Summary Rebuild taxonomy article counts
// @Tags settings
// @Success 204
// @Failure 500 {object} models.ErrorResponse
// @Security BearerAuth
// @Router /v1/settings/taxonomy/rebuild [post]
func PostRebuildTaxonomyCounts(conn *sql.DB) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := db.RebuildTaxonomyArticleCounts(r.Context(), conn); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to rebuild taxonomy article counts")
			return
		}
		activity.LogRequest(r, "settings_changed", "Rebuilt taxonomy article counts")
		w.WriteHeader(http.StatusNoContent)
	})
}

// validateFooterColumns rejects a footer whose schedule cannot be read. Saving
// it anyway would mean the normalizer clears the date, and a link meant to
// launch next week would go live the moment the editor clicked Save.
// Spacers are skipped: they carry no schedule and the normalizer strips one.
func validateFooterColumns(columns []models.FooterColumn) error {
	for c, column := range columns {
		for e, entry := range column.Entries {
			if entry.Kind == models.FooterEntrySpacer {
				continue
			}
			if _, err := db.CanonicalFooterVisibleFrom(entry.VisibleFrom); err != nil {
				return fmt.Errorf("column %d entry %d: %w", c+1, e+1, err)
			}
		}
	}
	return nil
}

func validateHomepageCarouselSlides(slides []models.HomepageCarouselSlide) error {
	if len(slides) > 20 {
		return fmt.Errorf("homepage carousel cannot have more than 20 slides")
	}
	for idx, slide := range slides {
		n := idx + 1
		if slide.Enabled && slide.LinkURL == "" {
			return fmt.Errorf("slide %d link_url is required when enabled", n)
		}
		if slide.Enabled && slide.Title == "" && slide.ImageURL == "" {
			return fmt.Errorf("slide %d needs a title or image_url when enabled", n)
		}
		if len(slide.Title) > 160 {
			return fmt.Errorf("slide %d title cannot exceed 160 characters", n)
		}
		if len(slide.LinkURL) > 2048 {
			return fmt.Errorf("slide %d link_url cannot exceed 2048 characters", n)
		}
		if len(slide.ImageURL) > 2048 {
			return fmt.Errorf("slide %d image_url cannot exceed 2048 characters", n)
		}
		if len(slide.BackgroundColor) > 32 {
			return fmt.Errorf("slide %d background_color cannot exceed 32 characters", n)
		}
		if len(slide.TextColor) > 32 {
			return fmt.Errorf("slide %d text_color cannot exceed 32 characters", n)
		}
		if slide.LinkURL != "" && !validCarouselURL(slide.LinkURL) {
			return fmt.Errorf("slide %d link_url must be a relative URL or absolute http(s) URL", n)
		}
		if slide.ImageURL != "" && !validCarouselURL(slide.ImageURL) {
			return fmt.Errorf("slide %d image_url must be a relative URL or absolute http(s) URL", n)
		}
	}
	return nil
}

func validCarouselURL(raw string) bool {
	if strings.HasPrefix(raw, "/") {
		return !strings.HasPrefix(raw, "//")
	}
	parsed, err := url.Parse(raw)
	return err == nil && parsed.Host != "" && (parsed.Scheme == "http" || parsed.Scheme == "https")
}

// @Summary Get the exhibit of the day schedule (admin; includes unpublished drafts)
// @Tags settings
// @Produce json
// @Security BearerAuth
// @Success 200 {object} models.ExhibitSpotlightSettingsResponse
// @Failure 500 {object} models.ErrorResponse
// @Router /v1/settings/exhibit-spotlights [get]
func GetExhibitSpotlights(conn *sql.DB) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entries, err := db.GetExhibitSpotlights(r.Context(), conn)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to fetch exhibit spotlights")
			return
		}
		writeJSON(w, http.StatusOK, models.ExhibitSpotlightSettingsResponse{Entries: entries})
	})
}

// @Summary Replace the exhibit of the day schedule
// @Tags settings
// @Accept json
// @Produce json
// @Param body body models.ExhibitSpotlightSettingsPatchRequest true "Exhibit spotlight entries"
// @Success 200 {object} models.ExhibitSpotlightSettingsResponse
// @Failure 400 {object} models.ErrorResponse
// @Failure 500 {object} models.ErrorResponse
// @Security BearerAuth
// @Router /v1/settings/exhibit-spotlights [patch]
func PatchExhibitSpotlights(conn *sql.DB) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body models.ExhibitSpotlightSettingsPatchRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		// A body without "entries" (or a misspelled key) must not be read as
		// "delete everything"; an explicit empty list still clears the schedule.
		if body.Entries == nil {
			writeError(w, http.StatusBadRequest, "entries is required")
			return
		}
		entries := db.NormalizeExhibitSpotlights(body.Entries)
		if err := validateExhibitSpotlights(entries); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := db.SetExhibitSpotlights(r.Context(), conn, entries); err != nil {
			if errors.Is(err, db.ErrExhibitSpotlightsTooLarge) {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			writeError(w, http.StatusInternalServerError, "failed to update exhibit spotlights")
			return
		}
		purgeHomepage()
		activity.LogRequest(r, "settings_changed", "Exhibit spotlights updated", "exhibit_spotlights", strconv.Itoa(len(entries)))
		writeJSON(w, http.StatusOK, models.ExhibitSpotlightSettingsResponse{Entries: entries})
	})
}

func validateExhibitSpotlights(entries []models.ExhibitSpotlight) error {
	// The list is one TEXT row (64 KB); 30 entries of a few paragraphs each is
	// the comfortable ceiling, and the farewell series has about 25.
	if len(entries) > 30 {
		return fmt.Errorf("exhibit spotlights cannot have more than 30 entries")
	}
	for idx, e := range entries {
		n := idx + 1
		if e.Enabled {
			if e.FeatureDate == "" {
				return fmt.Errorf("entry %d feature_date is required when enabled", n)
			}
			if _, err := time.Parse("2006-01-02", e.FeatureDate); err != nil {
				return fmt.Errorf("entry %d feature_date must be YYYY-MM-DD", n)
			}
			if e.Title == "" {
				return fmt.Errorf("entry %d title is required when enabled", n)
			}
		}
		if len(e.Title) > 200 {
			return fmt.Errorf("entry %d title cannot exceed 200 characters", n)
		}
		if len(e.ImageURL) > 2048 || len(e.ImageCreditURL) > 2048 {
			return fmt.Errorf("entry %d image URLs cannot exceed 2048 characters", n)
		}
		if e.ImageURL != "" && !validCarouselURL(e.ImageURL) {
			return fmt.Errorf("entry %d image_url must be a relative URL or absolute http(s) URL", n)
		}
		if e.ImageCreditURL != "" && !validCarouselURL(e.ImageCreditURL) {
			return fmt.Errorf("entry %d image_credit_url must be a relative URL or absolute http(s) URL", n)
		}
		if e.LinkURL != "" && !validCarouselURL(e.LinkURL) {
			return fmt.Errorf("entry %d link_url must be a relative URL or absolute http(s) URL", n)
		}
	}
	return nil
}
