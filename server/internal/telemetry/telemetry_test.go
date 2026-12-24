package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func clearOTelEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
		"OTEL_EXPORTER_OTLP_PROTOCOL", "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL",
		"OTEL_SDK_DISABLED", "OTEL_TRACES_EXPORTER",
	} {
		t.Setenv(k, "")
	}
}

// restoreGlobals undoes whatever Init installs.
func restoreGlobals(t *testing.T) {
	t.Helper()
	tp, prop, was := otel.GetTracerProvider(), otel.GetTextMapPropagator(), enabled.Load()
	t.Cleanup(func() {
		// Setting a global to its current value logs a warning; skip it.
		if otel.GetTracerProvider() != tp {
			otel.SetTracerProvider(tp)
		}
		if otel.GetTextMapPropagator() != prop {
			otel.SetTextMapPropagator(prop)
		}
		enabled.Store(was)
	})
}

func TestInitWithoutEndpointInstallsNothing(t *testing.T) {
	clearOTelEnv(t)
	restoreGlobals(t)
	beforeTP := otel.GetTracerProvider()

	shutdown, err := Init(context.Background())
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	if Enabled() {
		t.Fatal("Enabled() = true without an endpoint")
	}
	if otel.GetTracerProvider() != beforeTP {
		t.Fatal("Init replaced the global tracer provider without an endpoint")
	}
	if _, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider); ok {
		t.Fatal("an SDK tracer provider (and so an exporter) was installed")
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}

	// Every wrapper is the identity while disabled.
	c := &http.Client{}
	if WrapClient(c) != c {
		t.Error("WrapClient changed the client while disabled")
	}
	if WrapTransport(nil) != nil {
		t.Error("WrapTransport(nil) returned a transport while disabled")
	}
	mux := http.NewServeMux()
	if Middleware(mux) != http.Handler(mux) {
		t.Error("Middleware wrapped the handler while disabled")
	}
}

func TestInitDisabledFlags(t *testing.T) {
	for name, env := range map[string][2]string{
		"sdk disabled": {"OTEL_SDK_DISABLED", "true"},
		// The spec makes boolean env vars case-insensitive.
		"sdk disabled, upper case": {"OTEL_SDK_DISABLED", " TRUE "},
		"exporter none":            {"OTEL_TRACES_EXPORTER", "none"},
	} {
		t.Run(name, func(t *testing.T) {
			clearOTelEnv(t)
			restoreGlobals(t)
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4318")
			t.Setenv(env[0], env[1])
			if _, err := Init(context.Background()); err != nil {
				t.Fatalf("Init: %v", err)
			}
			if Enabled() {
				t.Fatal("tracing enabled despite " + env[0])
			}
		})
	}
}

func TestInitRejectsGRPC(t *testing.T) {
	clearOTelEnv(t)
	restoreGlobals(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4317")
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "grpc")
	shutdown, err := Init(context.Background())
	if err == nil {
		t.Fatal("Init accepted the grpc protocol")
	}
	if Enabled() {
		t.Fatal("tracing enabled after a failed Init")
	}
	// main defers the shutdown func unconditionally; a nil one would panic on exit.
	if shutdown == nil {
		t.Fatal("Init returned a nil shutdown func with its error")
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown after a failed Init: %v", err)
	}
}

func TestInitWithEndpointInstallsSDK(t *testing.T) {
	clearOTelEnv(t)
	restoreGlobals(t)
	// Nothing listens here; no span is exported, so nothing dials it.
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	shutdown, err := Init(context.Background())
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(func() { _ = shutdown(context.Background()) })
	if !Enabled() {
		t.Fatal("Enabled() = false with an endpoint")
	}
	if _, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider); !ok {
		t.Fatalf("global provider is %T, want the SDK provider", otel.GetTracerProvider())
	}
	if _, ok := otel.GetTextMapPropagator().(propagation.TextMapPropagator); !ok {
		t.Fatal("no propagator installed")
	}
}

func logLine(t *testing.T, ctx context.Context) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	logger := slog.New(NewLogHandler(slog.NewJSONHandler(&buf, nil))).With("service", "cms")
	logger.InfoContext(ctx, "hello", "k", "v")
	var m map[string]any
	if err := json.Unmarshal(buf.Bytes(), &m); err != nil {
		t.Fatalf("decode %q: %v", buf.String(), err)
	}
	return m
}

func TestLogHandlerAddsIDsWithSpan(t *testing.T) {
	tp := sdktrace.NewTracerProvider()
	ctx, span := tp.Tracer("t").Start(context.Background(), "op")
	defer span.End()

	m := logLine(t, ctx)
	sc := span.SpanContext()
	if m["trace_id"] != sc.TraceID().String() || m["span_id"] != sc.SpanID().String() {
		t.Fatalf("ids = %v/%v, want %s/%s", m["trace_id"], m["span_id"], sc.TraceID(), sc.SpanID())
	}
	if m["service"] != "cms" || m["k"] != "v" {
		t.Fatalf("lost attrs: %v", m)
	}
}

func TestLogHandlerNoIDsWithoutSpan(t *testing.T) {
	for name, ctx := range map[string]context.Context{
		"background": context.Background(),
		// What the no-op provider hands out while tracing is off.
		"noop span": trace.ContextWithSpan(context.Background(), trace.SpanFromContext(context.Background())),
	} {
		t.Run(name, func(t *testing.T) {
			m := logLine(t, ctx)
			if _, ok := m["trace_id"]; ok {
				t.Fatalf("trace_id present: %v", m)
			}
			if _, ok := m["span_id"]; ok {
				t.Fatalf("span_id present: %v", m)
			}
		})
	}
}

func TestMiddlewareNamesSpanByRouteAndClientSpanIsChild(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	t.Cleanup(Install(tp))

	var gotTraceparent string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTraceparent = r.Header.Get("traceparent")
	}))
	defer upstream.Close()
	client := WrapClient(&http.Client{})

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/articles/{slug}", func(w http.ResponseWriter, r *http.Request) {
		req, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, upstream.URL+"/purge/secret-id", nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Errorf("outgoing: %v", err)
			return
		}
		resp.Body.Close()
	})
	mux.HandleFunc("GET /v1/health", func(http.ResponseWriter, *http.Request) {})
	h := Middleware(mux)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/articles/some-slug-123", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/health", nil))

	spans := exp.GetSpans()
	if len(spans) != 2 {
		t.Fatalf("got %d spans (%v), want server + client (health filtered)", len(spans), spans)
	}
	var server, clientSpan tracetest.SpanStub
	for _, s := range spans {
		switch s.SpanKind {
		case trace.SpanKindServer:
			server = s
		case trace.SpanKindClient:
			clientSpan = s
		}
	}
	if server.Name != "GET /v1/articles/{slug}" {
		t.Errorf("server span name = %q", server.Name)
	}
	if clientSpan.Parent.SpanID() != server.SpanContext.SpanID() {
		t.Error("client span is not a child of the server span")
	}
	if clientSpan.Name != "GET "+upstream.Listener.Addr().String() {
		t.Errorf("client span name = %q", clientSpan.Name)
	}
	if gotTraceparent == "" {
		t.Error("outgoing request carried no traceparent")
	}
}

func TestOpenDBDisabledIsPlainSQLOpen(t *testing.T) {
	clearOTelEnv(t)
	restoreGlobals(t)
	enabled.Store(false)
	db, err := OpenDB("telemetry-test-noop", "")
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	defer db.Close()
	if _, ok := db.Driver().(noopDriver); !ok {
		t.Fatalf("driver is %T, want the unwrapped driver", db.Driver())
	}
}
