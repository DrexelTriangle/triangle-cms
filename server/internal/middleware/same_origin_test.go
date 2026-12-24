package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSameOriginWrites(t *testing.T) {
	const host = "cms.example.org"
	h := SameOriginWrites("https://dashboard.example.org/")(okHandler())

	tests := []struct {
		name    string
		method  string
		path    string
		headers map[string]string
		want    int
	}{
		// Server-side callers send neither Origin nor Sec-Fetch-Site: the
		// public site's fetch, Slack, one-click unsubscribe, curl.
		{"no browser headers", "POST", "/v1/poll", nil, http.StatusOK},
		{"public site's server-side fetch", "POST", "/v1/articles/a/comments", map[string]string{"Sec-Fetch-Mode": "cors", "User-Agent": "node"}, http.StatusOK},
		{"slack", "POST", "/v1/integrations/slack/classifieds", map[string]string{"X-Slack-Signature": "v0=x"}, http.StatusOK},

		// The dashboard.
		{"same origin", "PATCH", "/v1/articles/a", map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "https://" + host}, http.StatusOK},
		{"vite dev proxy rewrites Host", "POST", "/v1/articles", map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "http://localhost:5173"}, http.StatusOK},
		{"plain http by address, Origin matches Host", "POST", "/v1/articles", map[string]string{"Origin": "http://" + host}, http.StatusOK},
		{"configured dashboard origin", "POST", "/v1/articles", map[string]string{"Origin": "https://dashboard.example.org"}, http.StatusOK},

		// Other origins.
		{"sibling subdomain", "POST", "/v1/articles", map[string]string{"Sec-Fetch-Site": "same-site", "Origin": "https://www.example.org"}, http.StatusForbidden},
		{"another site", "POST", "/v1/articles", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://other.example"}, http.StatusForbidden},
		{"no Sec-Fetch-Site, other Origin", "DELETE", "/v1/articles/a", map[string]string{"Origin": "https://www.example.org"}, http.StatusForbidden},
		{"opaque Origin", "POST", "/v1/articles", map[string]string{"Origin": "null"}, http.StatusForbidden},

		{"cross-origin read", "GET", "/v1/articles", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://other.example"}, http.StatusOK},

		// The unsubscribe page is served with Referrer-Policy: no-referrer, so
		// its own button posts "Origin: null", and older browsers send no
		// Sec-Fetch-Site to say it is the same origin.
		{"unsubscribe button, older browser", "POST", "/v1/newsletter/unsubscribe", map[string]string{"Origin": "null"}, http.StatusOK},
		{"resubscribe button, older browser", "POST", "/v1/newsletter/resubscribe", map[string]string{"Origin": "null"}, http.StatusOK},
		{"unsubscribe from a webmail page", "POST", "/v1/newsletter/unsubscribe", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://mail.example"}, http.StatusOK},
		{"other newsletter writes are not exempt", "POST", "/v1/newsletters", map[string]string{"Sec-Fetch-Site": "same-site"}, http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, "http://"+host+tt.path, nil)
			for k, v := range tt.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tt.want {
				t.Fatalf("%s %s = %d, want %d", tt.method, tt.path, rec.Code, tt.want)
			}
			if tt.want == http.StatusForbidden && rec.Header().Get("Content-Type") != "application/json" {
				t.Errorf("refusal is %q, want the API's JSON error", rec.Header().Get("Content-Type"))
			}
		})
	}
}

// An origin that does not parse trusts nothing extra; it must neither weaken
// the check nor stop the server.
func TestSameOriginWritesIgnoresABadDashboardOrigin(t *testing.T) {
	for _, origin := range []string{"", "dashboard.example.org", "https://dashboard.example.org/path"} {
		req := httptest.NewRequest("POST", "http://cms.example.org/v1/articles", nil)
		req.Header.Set("Origin", "https://www.example.org")
		rec := httptest.NewRecorder()
		SameOriginWrites(origin)(okHandler()).ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("dashboard origin %q: got %d, want 403", origin, rec.Code)
		}
	}
}
