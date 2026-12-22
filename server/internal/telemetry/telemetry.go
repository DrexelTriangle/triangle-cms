// Package telemetry wires opt-in OpenTelemetry tracing: a global
// TracerProvider exporting over OTLP/HTTP, W3C trace-context propagation,
// server and client HTTP instrumentation, and trace ids on log lines.
//
// Tracing is off unless OTEL_EXPORTER_OTLP_ENDPOINT (or
// OTEL_EXPORTER_OTLP_TRACES_ENDPOINT) is set. Off means off: Init installs
// nothing, starts no goroutine and opens no connection, and every wrapper here
// (Middleware, WrapClient, WrapTransport) returns what it was given, so the
// request path is byte-for-byte what it was before this package existed.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime/debug"
	"strings"
	"sync/atomic"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.40.0"
	"go.opentelemetry.io/otel/trace"
)

// ServiceName is the default service.name; OTEL_SERVICE_NAME overrides it.
const ServiceName = "triangle-cms-backend"

// instrumentationName names the tracer this package's own spans come from.
const instrumentationName = "server/internal/telemetry"

var enabled atomic.Bool

// Enabled reports whether a tracer provider is installed. The wrappers in this
// package are identity functions while it is false.
func Enabled() bool { return enabled.Load() }

// ShutdownFunc flushes buffered spans and stops the exporter.
type ShutdownFunc func(context.Context) error

func noopShutdown(context.Context) error { return nil }

// Init installs the global tracer provider when an OTLP endpoint is
// configured, and does nothing otherwise. The exporter, batch processor and
// sampler read the standard OTEL_* variables themselves
// (OTEL_EXPORTER_OTLP_HEADERS, OTEL_TRACES_SAMPLER, OTEL_BSP_*, ...); the
// sampler defaults to parentbased_always_on.
//
// Only OTLP over HTTP/protobuf is built in. Asking for gRPC is an error rather
// than a silent fallback, so a misconfigured collector is noticed at startup.
func Init(ctx context.Context) (ShutdownFunc, error) {
	if !configured() {
		return noopShutdown, nil
	}
	if p := protocol(); p != "" && p != "http/protobuf" {
		return noopShutdown, fmt.Errorf("OTEL_EXPORTER_OTLP_PROTOCOL %q is not supported; use http/protobuf", p)
	}

	exp, err := otlptracehttp.New(ctx)
	if err != nil {
		return noopShutdown, fmt.Errorf("create otlp trace exporter: %w", err)
	}
	res, err := newResource(ctx)
	if err != nil {
		return noopShutdown, fmt.Errorf("build telemetry resource: %w", err)
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp),
		sdktrace.WithResource(res),
	)
	Install(tp)
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		slog.Warn("opentelemetry error", "error", err)
	}))
	return tp.Shutdown, nil
}

// Install makes tp the global tracer provider, sets the W3C tracecontext and
// baggage propagators, and turns the wrappers on. Init calls it; tests call it
// with an in-memory provider. The returned func restores the previous state.
func Install(tp trace.TracerProvider) (restore func()) {
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	prevEnabled := enabled.Load()

	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{}, propagation.Baggage{},
	))
	enabled.Store(true)

	return func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
		enabled.Store(prevEnabled)
	}
}

func configured() bool {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("OTEL_SDK_DISABLED")), "true") {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("OTEL_TRACES_EXPORTER")), "none") {
		return false
	}
	return strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")) != "" ||
		strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")) != ""
}

func protocol() string {
	if p := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL")); p != "" {
		return p
	}
	return strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL"))
}

// newResource describes this process. Our attributes come first so that
// OTEL_SERVICE_NAME and OTEL_RESOURCE_ATTRIBUTES, read by WithFromEnv, win.
func newResource(ctx context.Context) (*resource.Resource, error) {
	attrs := []attribute.KeyValue{
		semconv.ServiceName(ServiceName),
		semconv.ServiceVersion(serviceVersion()),
	}
	// The blue/green slot this backend runs in (deploy/compose.cms.yml).
	if slot := strings.TrimSpace(os.Getenv("CMS_SLOT")); slot != "" {
		attrs = append(attrs, attribute.String("deployment.slot", slot))
	}
	res, err := resource.New(ctx,
		resource.WithAttributes(attrs...),
		resource.WithTelemetrySDK(),
		resource.WithHost(),
		resource.WithFromEnv(),
	)
	// A partial resource is still usable; only a hard failure stops Init.
	if err != nil && res == nil {
		return nil, err
	}
	if err != nil && !errors.Is(err, resource.ErrPartialResource) {
		slog.Warn("telemetry resource incomplete", "error", err)
	}
	return res, nil
}

// serviceVersion is the VCS revision the binary was built from when the build
// recorded one, else the module version, else "unknown".
func serviceVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	for _, s := range info.Settings {
		if s.Key == "vcs.revision" && s.Value != "" {
			return s.Value
		}
	}
	if v := info.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	return "unknown"
}

func tracer() trace.Tracer { return otel.Tracer(instrumentationName) }
