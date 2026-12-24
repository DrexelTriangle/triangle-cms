package telemetry

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// noopDriver accepts any statement and returns an empty result.
type noopDriver struct{}

func (noopDriver) Open(string) (driver.Conn, error) { return noopConn{}, nil }

type noopConn struct{}

func (noopConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (noopConn) Close() error                        { return nil }
func (noopConn) Begin() (driver.Tx, error)           { return nil, driver.ErrSkip }
func (noopConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(1), nil
}

// Registered once for the package; sql.Register panics on a repeat.
func init() { sql.Register("telemetry-test-noop", noopDriver{}) }

func TestOpenDBRecordsStatementNotArgs(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	t.Cleanup(Install(tp))

	db, err := OpenDB("telemetry-test-noop", "")
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	defer db.Close()

	const query = "UPDATE users SET email = ? WHERE id = ?"
	// No trace in ctx: background-worker queries make no span.
	if _, err := db.ExecContext(context.Background(), query, "bg@example.com", 1); err != nil {
		t.Fatalf("exec: %v", err)
	}
	if n := len(exp.GetSpans()); n != 0 {
		t.Fatalf("got %d spans for a query outside any trace", n)
	}

	ctx, parent := tp.Tracer("t").Start(context.Background(), "request")
	if _, err := db.ExecContext(ctx, query, "secret@example.com", 42); err != nil {
		t.Fatalf("exec: %v", err)
	}
	parent.End()

	var sqlSpan *tracetest.SpanStub
	spans := exp.GetSpans()
	for i := range spans {
		if spans[i].Name != "request" && spans[i].Parent.SpanID() == parent.SpanContext().SpanID() {
			sqlSpan = &spans[i]
		}
	}
	if sqlSpan == nil {
		t.Fatalf("no SQL child span in %v", spans)
	}
	var sawQuery bool
	for _, kv := range sqlSpan.Attributes {
		v := kv.Value.Emit()
		if v == query {
			sawQuery = true
		}
		if strings.Contains(v, "secret@example.com") || strings.Contains(v, "42") {
			t.Errorf("argument value leaked in %s=%q", kv.Key, v)
		}
	}
	if !sawQuery {
		t.Errorf("statement not recorded: %v", sqlSpan.Attributes)
	}
}
