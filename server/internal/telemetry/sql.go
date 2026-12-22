package telemetry

import (
	"context"
	"database/sql"
	"database/sql/driver"

	"github.com/XSAM/otelsql"
	semconv "go.opentelemetry.io/otel/semconv/v1.40.0"
	"go.opentelemetry.io/otel/trace"
)

// OpenDB is sql.Open for driverName, instrumented when tracing is on. Spans
// record the statement text (db.query.text) but never argument values: the
// queries are parameterized, and the arguments carry emails, session tokens
// and article bodies.
//
// SQL spans are only created inside an existing trace. Background workers
// (scheduler, reconcilers, newsletter sender) poll with context.Background()
// and would otherwise mint a root trace per query.
//
// With tracing off it is exactly sql.Open.
func OpenDB(driverName, dsn string) (*sql.DB, error) {
	if !Enabled() {
		return sql.Open(driverName, dsn)
	}
	return otelsql.Open(driverName, dsn,
		otelsql.WithAttributes(semconv.DBSystemNameMySQL),
		otelsql.WithSpanOptions(otelsql.SpanOptions{
			DisableErrSkip:       true,
			OmitConnResetSession: true,
			OmitConnPrepare:      true,
			OmitRows:             true,
			SpanFilter: func(ctx context.Context, _ otelsql.Method, _ string, _ []driver.NamedValue) bool {
				return trace.SpanContextFromContext(ctx).IsValid()
			},
		}),
	)
}
