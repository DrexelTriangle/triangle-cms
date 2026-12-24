package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"server/internal/telemetry"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// The process logger is what links stdout logs to traces: with a span in the
// context its lines carry trace_id/span_id, without one they don't, and the
// tee still reaches the second handler (the activity store in production).
func TestRootLoggerCarriesTraceIDs(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	t.Cleanup(telemetry.Install(tp))

	var out, store bytes.Buffer
	logger := newRootLogger(&out, slog.NewJSONHandler(&store, nil))

	ctx, span := tp.Tracer("test").Start(t.Context(), "op")
	logger.InfoContext(ctx, "with span")
	span.End()
	logger.InfoContext(t.Context(), "without span")

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("stdout lines = %q", out.String())
	}
	var with, without map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &with); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &without); err != nil {
		t.Fatal(err)
	}
	if with["trace_id"] != span.SpanContext().TraceID().String() || with["span_id"] != span.SpanContext().SpanID().String() {
		t.Fatalf("line with span = %v, want trace_id/span_id of %v", with, span.SpanContext())
	}
	if with["service"] != "cms" {
		t.Fatalf("service attr missing: %v", with)
	}
	if _, ok := without["trace_id"]; ok {
		t.Fatalf("line without span has a trace_id: %v", without)
	}
	if strings.Count(store.String(), "\n") != 2 || strings.Contains(store.String(), "trace_id") {
		t.Fatalf("store handler got %q, want both records and no trace ids", store.String())
	}
}

// TestServerHandlerTracesRequestEndToEnd sends a request through the real
// middleware stack (serverHandler) with tracing on: the gateway's traceparent
// is continued, the server span is named by route pattern, an outgoing call
// made with an instrumented client is its child, and the request log line
// carries the trace id.
func TestServerHandlerTracesRequestEndToEnd(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	t.Cleanup(telemetry.Install(tp))

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(telemetry.NewLogHandler(slog.NewJSONHandler(&logs, nil))))
	t.Cleanup(func() { slog.SetDefault(prev) })

	var upstreamTraceparent string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamTraceparent = r.Header.Get("traceparent")
	}))
	defer upstream.Close()
	// Built after Install, like the clients run() builds after telemetry.Init.
	client := telemetry.WrapClient(&http.Client{})

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/articles/{slug}", func(w http.ResponseWriter, r *http.Request) {
		req, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, upstream.URL+"/zones/x/purge_cache", nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Errorf("outgoing request: %v", err)
			return
		}
		resp.Body.Close()
		w.WriteHeader(http.StatusNoContent)
	})

	const gatewayTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
	req := httptest.NewRequest(http.MethodGet, "/v1/articles/a-real-slug-2026", nil)
	req.Header.Set("traceparent", "00-"+gatewayTrace+"-00f067aa0ba902b7-01")
	rec := httptest.NewRecorder()
	serverHandler(mux).ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d", rec.Code)
	}

	var server, client2 *tracetest.SpanStub
	spans := exp.GetSpans()
	for i := range spans {
		switch spans[i].SpanKind {
		case trace.SpanKindServer:
			server = &spans[i]
		case trace.SpanKindClient:
			client2 = &spans[i]
		}
	}
	if server == nil || client2 == nil {
		t.Fatalf("want a server and a client span, got %v", spans)
	}
	if server.Name != "GET /v1/articles/{slug}" {
		t.Errorf("server span name = %q, want the route pattern", server.Name)
	}
	if got := server.SpanContext.TraceID().String(); got != gatewayTrace {
		t.Errorf("server span trace = %s, want the gateway's %s", got, gatewayTrace)
	}
	if client2.Parent.SpanID() != server.SpanContext.SpanID() {
		t.Error("outgoing span is not a child of the server span")
	}
	if !strings.Contains(upstreamTraceparent, gatewayTrace) {
		t.Errorf("upstream traceparent = %q, want trace %s propagated", upstreamTraceparent, gatewayTrace)
	}

	var line map[string]any
	for _, raw := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var m map[string]any
		if json.Unmarshal(raw, &m) == nil && m["msg"] == "http request" {
			line = m
		}
	}
	if line == nil {
		t.Fatalf("no request log line in %s", logs.String())
	}
	if line["trace_id"] != gatewayTrace || line["span_id"] != server.SpanContext.SpanID().String() {
		t.Errorf("request log ids = %v/%v, want %s/%s", line["trace_id"], line["span_id"], gatewayTrace, server.SpanContext.SpanID())
	}
}

// TestServerHandlerUntracedByDefault: with tracing off, no span context
// reaches handlers, so nothing is propagated and logs carry no ids.
func TestServerHandlerUntracedByDefault(t *testing.T) {
	if telemetry.Enabled() {
		t.Fatal("tracing enabled in a test process with no OTLP endpoint")
	}
	var valid bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/x", func(w http.ResponseWriter, r *http.Request) {
		valid = trace.SpanContextFromContext(r.Context()).IsValid()
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
	req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	serverHandler(mux).ServeHTTP(httptest.NewRecorder(), req)
	if valid {
		t.Error("handler saw a span context with tracing off")
	}
}
