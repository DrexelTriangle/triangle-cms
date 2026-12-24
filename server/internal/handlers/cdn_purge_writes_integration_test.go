package handlers

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	db "server/internal/database"
)

// Each admin write that changes a long-cached page has to purge it. Dropping the
// purge breaks nothing an editor sees in the dashboard, only the public site,
// for up to 30 days, so every such handler is checked here through its response.

// seededSectionPages is every page seedPurgeTaxonomy creates.
var seededSectionPages = []string{"/campus", "/news", "/opinion", "/sports"}

func assertPurged(t *testing.T, rec *purgeRecorder, paths ...string) {
	t.Helper()
	want := make([]string, 0, len(paths))
	for _, p := range paths {
		want = append(want, "https://www.thetriangle.org"+p)
	}
	slices.Sort(want)
	if got := rec.got(); !slices.Equal(got, want) {
		t.Fatalf("purged\n  %v\nwant\n  %v", got, want)
	}
}

func ensurePurgeSettings(t *testing.T, conn *sql.DB) {
	t.Helper()
	ctx := context.Background()
	if err := db.EnsureSettingsTable(ctx, conn); err != nil {
		t.Fatalf("ensure settings table: %v", err)
	}
	t.Cleanup(func() {
		if _, err := conn.ExecContext(ctx, "DROP TABLE IF EXISTS cms_settings"); err != nil {
			t.Errorf("drop cms_settings: %v", err)
		}
	})
}

func TestCDNPurge_SettingsWritesPurgeSiteChrome(t *testing.T) {
	conn := articlePatchTestDB(t)
	seedPurgeTaxonomy(t, conn)
	ensurePurgeSettings(t, conn)
	chrome := append([]string{"/", "/article/", "/author/"}, seededSectionPages...)

	for _, tc := range []struct {
		name    string
		handler http.Handler
		body    string
	}{
		{"site title", PatchSiteSettings(conn), `{"site_title":"The Triangle, Renamed"}`},
		{"footer", PatchFooterSettings(conn), `{"columns":[{"entries":[{"kind":"link","label":"Staff","href":"/staff"}]}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, waitFlush := installTestPurger(t)
			w := httptest.NewRecorder()
			tc.handler.ServeHTTP(w, httptest.NewRequest(http.MethodPatch, "/v1/settings", strings.NewReader(tc.body)))
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", w.Code, w.Body.String())
			}
			waitFlush()
			assertPurged(t, rec, chrome...)
		})
	}
}

// Section pages link to their children, so a new row can change several.
func TestCDNPurge_TaxonomyCreatePurgesSectionPages(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       []string
	}{
		{"section", `{"type":"section","slug":"science","canonical_title":"Science"}`,
			append([]string{"/science"}, seededSectionPages...)},
		{"subsection", `{"type":"subsection","slug":"housing","canonical_title":"Housing","parent_slug":"news"}`,
			append([]string{"/housing"}, seededSectionPages...)},
		// Tags are not part of the section tree.
		{"tag", `{"type":"tag","slug":"septa","canonical_title":"SEPTA"}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := articlePatchTestDB(t)
			seedPurgeTaxonomy(t, conn)
			rec, waitFlush := installTestPurger(t)

			w := httptest.NewRecorder()
			PostTaxonomy(conn).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/taxonomy", strings.NewReader(tc.body)))
			if w.Code != http.StatusCreated {
				t.Fatalf("status = %d: %s", w.Code, w.Body.String())
			}
			waitFlush()
			assertPurged(t, rec, tc.want...)
		})
	}
}

// The deleted page is no longer in the taxonomy, so the listing alone would
// leave it cached: it has to be purged by name.
func TestCDNPurge_TaxonomyDeletePurgesSectionPages(t *testing.T) {
	for _, tc := range []struct {
		kind, slug string
		want       []string
	}{
		{"section", "opinion", seededSectionPages},
		{"subsection", "campus", seededSectionPages},
		{"tag", "septa", nil},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			conn := articlePatchTestDB(t)
			seedPurgeTaxonomy(t, conn)
			if _, err := conn.Exec("INSERT INTO site_taxonomy (id, kind, slug, canonical_title) VALUES (99, 'tag', 'septa', 'SEPTA')"); err != nil {
				t.Fatalf("insert tag: %v", err)
			}
			rec, waitFlush := installTestPurger(t)

			req := httptest.NewRequest(http.MethodDelete, "/v1/taxonomy/"+tc.kind+"/"+tc.slug, nil)
			req.SetPathValue("type", tc.kind)
			req.SetPathValue("slug", tc.slug)
			w := httptest.NewRecorder()
			DeleteTaxonomyItem(conn).ServeHTTP(w, req)
			if w.Code != http.StatusNoContent {
				t.Fatalf("status = %d: %s", w.Code, w.Body.String())
			}
			waitFlush()
			assertPurged(t, rec, tc.want...)
		})
	}
}
