package telemetry

import (
	"net/http"
	"strings"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	semconv "go.opentelemetry.io/otel/semconv/v1.40.0"
	"go.opentelemetry.io/otel/trace"
)

// Middleware wraps the server's whole handler chain with a server span per
// request, continuing any W3C traceparent the gateway sent. The span starts
// named by method alone and is renamed to the matched ServeMux pattern
// ("GET /v1/articles/{slug}") once routing has happened, so span names never
// carry ids or slugs. Health checks and the Prometheus scrape are not traced.
//
// next must pass the *http.Request it is given down to the ServeMux unchanged
// (as middleware.Chain does), because the mux records the pattern on that
// request; the Metrics middleware relies on the same thing.
//
// With tracing off, Middleware returns next.
func Middleware(next http.Handler) http.Handler {
	if !Enabled() {
		return next
	}
	// otelhttp calls the formatter once at span start (no pattern yet) and
	// again after next returns if the mux set r.Pattern, renaming the span.
	routed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
		if r.Pattern != "" {
			_, route := splitPattern(r.Pattern)
			trace.SpanFromContext(r.Context()).SetAttributes(semconv.HTTPRoute(route))
		}
	})
	return otelhttp.NewHandler(routed, "http.server",
		otelhttp.WithSpanNameFormatter(serverSpanName),
		otelhttp.WithFilter(traceRequest),
	)
}

// serverSpanName is "METHOD route" once routed, else just the method: never
// the raw path, which carries slugs and ids.
func serverSpanName(_ string, r *http.Request) string {
	if r.Pattern == "" {
		return r.Method
	}
	method, route := splitPattern(r.Pattern)
	if method == "" {
		method = r.Method
	}
	return method + " " + route
}

// splitPattern separates "GET /v1/x/{id}" into its method and path. Patterns
// registered without a method ("/swagger/") return an empty method.
func splitPattern(pattern string) (method, route string) {
	if i := strings.IndexByte(pattern, ' '); i > 0 {
		return pattern[:i], strings.TrimSpace(pattern[i+1:])
	}
	return "", pattern
}

// traceRequest drops the polled endpoints that would otherwise dominate the
// trace store without ever explaining a slow page.
func traceRequest(r *http.Request) bool {
	p := r.URL.Path
	return p != "/metrics" && p != "/v1/health" && p != "/v1/health/db"
}

// WrapTransport returns rt instrumented with a client span per request and
// traceparent injection. A nil rt means http.DefaultTransport. With tracing
// off it returns rt unchanged (nil included).
func WrapTransport(rt http.RoundTripper) http.RoundTripper {
	if !Enabled() {
		return rt
	}
	if _, ok := rt.(*otelhttp.Transport); ok {
		return rt
	}
	if rt == nil {
		rt = http.DefaultTransport
	}
	return otelhttp.NewTransport(rt,
		// Host, not path: outgoing paths carry ids, tokens and media names.
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
			return r.Method + " " + r.URL.Host
		}),
	)
}

// WrapClient returns a copy of c whose transport is instrumented (see
// WrapTransport), keeping its timeout, redirect policy, jar and custom
// transport. With tracing off, or a nil c, it returns c itself.
func WrapClient(c *http.Client) *http.Client {
	if !Enabled() || c == nil {
		return c
	}
	if _, ok := c.Transport.(*otelhttp.Transport); ok {
		return c
	}
	wrapped := *c
	wrapped.Transport = WrapTransport(c.Transport)
	return &wrapped
}
