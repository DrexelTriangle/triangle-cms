package handlers

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"slices"
	"testing"
)

// downConnector is a database that refuses every connection.
type downConnector struct{}

func (downConnector) Connect(context.Context) (driver.Conn, error) {
	return nil, errors.New("database down")
}
func (downConnector) Driver() driver.Driver { return nil }

// The write has already committed when the section pages are listed. If that
// lookup fails, whatever is known without it must still be purged.
func TestPurge_SectionLookupFailureStillPurgesTheRest(t *testing.T) {
	conn := sql.OpenDB(downConnector{})
	t.Cleanup(func() { _ = conn.Close() })

	for _, tc := range []struct {
		name  string
		purge func()
		want  []string
	}{
		{"section pages keep the named slug", func() { purgeSectionPages(conn, "renamed-away") },
			[]string{"https://www.thetriangle.org/renamed-away"}},
		{"site chrome keeps the prefixes", func() { purgeSiteChrome(conn) },
			[]string{"https://www.thetriangle.org/", "https://www.thetriangle.org/article/", "https://www.thetriangle.org/author/"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, waitFlush := installTestPurger(t)
			tc.purge()
			waitFlush()
			if got := rec.got(); !slices.Equal(got, tc.want) {
				t.Fatalf("purged %v, want %v", got, tc.want)
			}
		})
	}
}
