package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"server/internal/auth"
)

func cookieNamed(t *testing.T, rec *httptest.ResponseRecorder, name string) *http.Cookie {
	t.Helper()
	for _, cookie := range rec.Result().Cookies() {
		if cookie.Name == name {
			return cookie
		}
	}
	t.Fatalf("no %s cookie in %v", name, rec.Header())
	return nil
}

// Secure follows the dashboard's own address: on in production, off for the
// http://localhost dev server, where Safari would drop a Secure cookie.
func TestAuthCookiesAreSecureWhenTheDashboardIsHTTPS(t *testing.T) {
	for origin, want := range map[string]bool{
		"https://cms.example.org": true,
		"HTTPS://cms.example.org": true,
		"http://localhost:5173":   false,
		"":                        false,
	} {
		t.Run(origin, func(t *testing.T) {
			cfg := auth.OIDCConfig{FrontendURL: origin}

			login := httptest.NewRecorder()
			AuthLogin(cfg)(login, httptest.NewRequest(http.MethodGet, "/v1/auth/login", nil))
			session := httptest.NewRecorder()
			setSessionCookie(session, cfg, "session-id", 60)
			logout := httptest.NewRecorder()
			AuthLogout(cfg, nil)(logout, httptest.NewRequest(http.MethodPost, "/v1/auth/logout", nil))

			for step, cookie := range map[string]*http.Cookie{
				"login pkce": cookieNamed(t, login, "pkce"),
				"callback":   cookieNamed(t, session, "sid"),
				"logout":     cookieNamed(t, logout, "sid"),
			} {
				if cookie.Secure != want {
					t.Errorf("%s: Secure = %v, want %v", step, cookie.Secure, want)
				}
				if !cookie.HttpOnly || cookie.Path != "/" {
					t.Errorf("%s: cookie lost HttpOnly or its path: %v", step, cookie)
				}
			}
		})
	}
}
