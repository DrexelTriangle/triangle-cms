package middleware

import (
	"log/slog"
	"net/http"
	"strings"
)

// SameOriginWrites refuses a write a browser sends from another origin. Only
// the dashboard is meant to call the API from a browser, and it is served from
// the API's own origin. The public site, Slack and mail providers call it from
// their servers, which send neither Sec-Fetch-Site nor Origin, and pass.
//
// dashboardOrigin (FRONTEND_ORIGIN) is accepted as well, for a dashboard behind
// a proxy that rewrites Host in a browser that sends no Sec-Fetch-Site.
func SameOriginWrites(dashboardOrigin string) Middleware {
	protection := http.NewCrossOriginProtection()
	if origin := strings.TrimRight(strings.TrimSpace(dashboardOrigin), "/"); origin != "" {
		if err := protection.AddTrustedOrigin(origin); err != nil {
			slog.Warn("dashboard origin not usable for the same-origin check; only the API's own origin is accepted", "error", err)
		}
	}
	protection.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		jsonError(w, http.StatusForbidden, "cross-origin request refused")
	}))

	return func(next http.Handler) http.Handler {
		protected := protection.Handler(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isSubscriberLinkWrite(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			protected.ServeHTTP(w, r)
		})
	}
}

// isSubscriberLinkWrite names the writes authorized by the key in their URL and
// not by a session, so where they come from does not matter. They need the
// exemption: the unsubscribe page is served with Referrer-Policy: no-referrer,
// which makes its own button post "Origin: null".
func isSubscriberLinkWrite(path string) bool {
	return path == "/v1/newsletter/unsubscribe" || path == "/v1/newsletter/resubscribe"
}
