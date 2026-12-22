package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"slices"
	"testing"
)

// scriptedDB answers every query with the given single-column rows, or fails
// the query (queryErr) or the iteration after the last row (rowsErr).
type scriptedDB struct {
	rows     []driver.Value
	queryErr error
	rowsErr  error
}

func (s *scriptedDB) Connect(context.Context) (driver.Conn, error) { return scriptedConn{s}, nil }
func (s *scriptedDB) Driver() driver.Driver                        { return nil }

type scriptedConn struct{ db *scriptedDB }

func (scriptedConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not supported") }
func (scriptedConn) Close() error                        { return nil }
func (scriptedConn) Begin() (driver.Tx, error)           { return nil, errors.New("not supported") }
func (c scriptedConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	if c.db.queryErr != nil {
		return nil, c.db.queryErr
	}
	return &scriptedRows{db: c.db}, nil
}

type scriptedRows struct {
	db   *scriptedDB
	next int
}

func (*scriptedRows) Columns() []string { return []string{"slug"} }
func (*scriptedRows) Close() error      { return nil }
func (r *scriptedRows) Next(dest []driver.Value) error {
	if r.next < len(r.db.rows) {
		dest[0] = r.db.rows[r.next]
		r.next++
		return nil
	}
	if r.db.rowsErr != nil {
		return r.db.rowsErr
	}
	return io.EOF
}

func TestSectionPageSlugs_ReturnsEveryRow(t *testing.T) {
	conn := sql.OpenDB(&scriptedDB{rows: []driver.Value{"news", "sports"}})
	defer conn.Close()
	got, err := SectionPageSlugs(context.Background(), conn)
	if want := []string{"news", "sports"}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %v, %v; want %v", got, err, want)
	}
}

// A partial list returned as if complete would leave the missing section pages
// stale for a week with nothing logged, so every failure has to surface.
func TestSectionPageSlugs_ReportsFailures(t *testing.T) {
	errLost := errors.New("connection lost")
	for _, tc := range []struct {
		name string
		db   *scriptedDB
		want error // nil when database/sql makes the error itself
	}{
		{"query fails", &scriptedDB{queryErr: errLost}, errLost},
		{"row does not scan", &scriptedDB{rows: []driver.Value{"news", nil}}, nil},
		{"connection drops mid-list", &scriptedDB{rows: []driver.Value{"news"}, rowsErr: errLost}, errLost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := sql.OpenDB(tc.db)
			defer conn.Close()
			got, err := SectionPageSlugs(context.Background(), conn)
			if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("got %v, err = %v; want error %v", got, err, tc.want)
			}
		})
	}
}

func TestSectionPageSlugs_NoDatabase(t *testing.T) {
	if got, err := SectionPageSlugs(context.Background(), nil); got != nil || err != nil {
		t.Fatalf("got %v, %v; want nothing", got, err)
	}
}
