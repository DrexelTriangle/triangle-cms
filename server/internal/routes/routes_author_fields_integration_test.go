package routes

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"server/internal/auth"
	db "server/internal/database"
	"server/internal/models"
)

// authorFieldsTestDB returns a database holding two authors: one with an email
// that shares no text with their name or slug, and one without an email.
func authorFieldsTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("CMS_TEST_DSN")
	if dsn == "" {
		t.Skip("CMS_TEST_DSN not set; skipping author field integration test")
	}
	conn, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	ctx := context.Background()

	// The author tables are shared with the handlers package's tests, so take
	// the same named lock. It belongs to one connection, which stays checked
	// out until the test ends.
	lock, err := conn.Conn(ctx)
	if err != nil {
		t.Fatalf("lock conn: %v", err)
	}
	t.Cleanup(func() { lock.Close() })
	var acquired sql.NullInt64
	if err := lock.QueryRowContext(ctx, "SELECT GET_LOCK(?, 60)", "cms_integration_test_shared_tables").Scan(&acquired); err != nil {
		t.Fatalf("acquire test lock: %v", err)
	}
	if acquired.Int64 != 1 {
		t.Fatal("timed out waiting for the shared tables lock")
	}
	t.Cleanup(func() {
		_, _ = lock.ExecContext(context.Background(), "SELECT RELEASE_LOCK(?)", "cms_integration_test_shared_tables")
	})

	for _, stmt := range []string{
		"DROP TABLE IF EXISTS articles_authors",
		"DROP TABLE IF EXISTS authors",
		`CREATE TABLE authors (
			id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
			display_name LONGTEXT,
			first_name LONGTEXT,
			last_name LONGTEXT,
			email LONGTEXT,
			login VARCHAR(255),
			archived_at DATETIME NULL
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE articles_authors (
			id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
			author_id BIGINT NOT NULL,
			articles_id BIGINT NOT NULL
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`INSERT INTO authors (display_name, first_name, last_name, email, login) VALUES
			('Jane Writer', 'Jane', 'Writer', 'contact@example.test', 'jane-writer'),
			('Sam Reporter', 'Sam', 'Reporter', NULL, 'sam-reporter')`,
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("set up author tables: %v", err)
		}
	}
	if err := db.EnsureUsersTable(ctx, conn); err != nil {
		t.Fatalf("ensure cms_users: %v", err)
	}
	if err := db.EnsureSessionsTable(ctx, conn); err != nil {
		t.Fatalf("ensure cms_sessions: %v", err)
	}
	return conn
}

// The author reads are public, and carry the email field and email search only
// for editors and admins. Requests go through the registered routes because the
// session has to reach the handler for an editor to be recognised at all.
//
//	CMS_TEST_DSN='user:pw@tcp(127.0.0.1:3306)/tax_test?parseTime=true&multiStatements=true' go test ./internal/routes/ -run AuthorFieldsByRole -v
func TestRegister_AuthorFieldsByRole(t *testing.T) {
	conn := authorFieldsTestDB(t)
	newSession := sessionMaker(t, conn)

	mux := http.NewServeMux()
	Register(mux, conn, testVerifier(), auth.OIDCConfig{}, nil, nil, nil, nil, "", nil)

	const email = "contact@example.test"
	callers := []struct {
		name      string
		sid       string
		wantEmail bool
		wantCache string
	}{
		{"anonymous", "", false, ""},
		{"unknown session", "no-such-session", false, ""},
		{"signed-in non-editor", newSession("viewer"), false, "private, no-store"},
		{"editor", newSession("editor"), true, "private, no-store"},
		{"admin", newSession("admin"), true, "private, no-store"},
	}

	for _, caller := range callers {
		get := func(t *testing.T, path string, into any) *httptest.ResponseRecorder {
			t.Helper()
			req := httptest.NewRequest(http.MethodGet, path, nil)
			if caller.sid != "" {
				req.AddCookie(&http.Cookie{Name: "sid", Value: caller.sid})
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d: %s", path, rec.Code, rec.Body.String())
			}
			if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
				t.Fatalf("decode %s: %v", path, err)
			}
			return rec
		}
		checkFields := func(t *testing.T, rec *httptest.ResponseRecorder, gotEmail string) {
			t.Helper()
			want := ""
			if caller.wantEmail {
				want = email
			}
			if gotEmail != want {
				t.Errorf("email = %q, want %q", gotEmail, want)
			}
			if !caller.wantEmail && strings.Contains(rec.Body.String(), `"email"`) {
				t.Errorf("response carries an email field: %s", rec.Body.String())
			}
			if got := rec.Header().Get("Cache-Control"); got != caller.wantCache {
				t.Errorf("Cache-Control = %q, want %q", got, caller.wantCache)
			}
			vary := strings.Join(rec.Header().Values("Vary"), ",")
			for _, name := range []string{"Cookie", "Authorization"} {
				if !strings.Contains(vary, name) {
					t.Errorf("Vary %q is missing %q", vary, name)
				}
			}
		}

		t.Run(caller.name+"/list", func(t *testing.T) {
			var resp models.AuthorsResponse
			rec := get(t, "/v1/authors?sort_by=display_name", &resp)
			if len(resp.Authors) != 2 {
				t.Fatalf("got %d authors, want 2", len(resp.Authors))
			}
			checkFields(t, rec, resp.Authors[0].Email)
		})

		t.Run(caller.name+"/single", func(t *testing.T) {
			var resp models.Author
			rec := get(t, "/v1/authors/jane-writer", &resp)
			if resp.DisplayName != "Jane Writer" {
				t.Fatalf("display_name = %q", resp.DisplayName)
			}
			checkFields(t, rec, resp.Email)
		})

		for _, term := range []string{email, "contact", "example.test"} {
			t.Run(caller.name+"/search "+term, func(t *testing.T) {
				var resp models.AuthorsResponse
				get(t, "/v1/authors?search="+url.QueryEscape(term), &resp)
				want := 0
				if caller.wantEmail {
					want = 1
				}
				if len(resp.Authors) != want || resp.Pagination.TotalCount != want {
					t.Errorf("got %d authors, total_count %d, want %d", len(resp.Authors), resp.Pagination.TotalCount, want)
				}
			})
		}

		// Name and slug search is for everyone.
		for _, term := range []string{"Jane", "jane-writer"} {
			t.Run(caller.name+"/search "+term, func(t *testing.T) {
				var resp models.AuthorsResponse
				get(t, "/v1/authors?search="+url.QueryEscape(term), &resp)
				if len(resp.Authors) != 1 || resp.Authors[0].Slug != "jane-writer" {
					t.Errorf("got %+v, want only jane-writer", resp.Authors)
				}
			})
		}
	}
}
