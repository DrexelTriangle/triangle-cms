package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"server/internal/auth"
)

func TestExpiredSessionRenewalKeepsTheCookieSecure(t *testing.T) {
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"access_token":"new","refresh_token":"new"}`))
	}))
	defer tokens.Close()

	for origin, want := range map[string]bool{"https://cms.example.org": true, "http://localhost:5173": false} {
		conn, sid := expiredSession(t, "refresh")
		rec := getWithSession(conn, auth.OIDCConfig{TokenURL: tokens.URL, FrontendURL: origin}, sid)
		if rec.Code != http.StatusOK {
			t.Fatalf("renewal = %d, want 200", rec.Code)
		}
		cookies := rec.Result().Cookies()
		if len(cookies) != 1 || cookies[0].Name != "sid" || cookies[0].Secure != want {
			t.Errorf("dashboard %s: cookies %v, want one sid with Secure %v", origin, cookies, want)
		}
	}
}
