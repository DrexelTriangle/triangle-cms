package middleware

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"server/internal/auth"
	db "server/internal/database"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// An expired session is dropped when the identity provider rejects its refresh
// token, but not when the provider is merely slow: that would log out everyone
// whose session came due while it was.
//
//	CMS_TEST_DSN='user:pw@tcp(127.0.0.1:3306)/tax_test?parseTime=true&multiStatements=true' go test ./internal/middleware/ -run ExpiredSession -v
func TestExpiredSession_KeptOnlyWhenRefreshTimesOut(t *testing.T) {
	dsn := os.Getenv("CMS_TEST_DSN")
	if dsn == "" {
		t.Skip("CMS_TEST_DSN not set; skipping session refresh integration test")
	}
	conn, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	ctx := context.Background()
	if err := db.EnsureUsersTable(ctx, conn); err != nil {
		t.Fatalf("ensure cms_users: %v", err)
	}
	if err := db.EnsureSessionsTable(ctx, conn); err != nil {
		t.Fatalf("ensure cms_sessions: %v", err)
	}

	for _, tc := range []struct {
		name     string
		provider roundTripFunc
		wantKept bool
	}{
		{"timeout", func(*http.Request) (*http.Response, error) { return nil, os.ErrDeadlineExceeded }, true},
		{"rejected", func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadRequest, Status: "400 Bad Request", Request: r,
				Body: io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)),
			}, nil
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub := fmt.Sprintf("refresh-%s-%d", tc.name, time.Now().UnixNano())
			res, err := conn.ExecContext(ctx, "INSERT INTO cms_users (sub, email, name) VALUES (?, ?, ?)", sub, sub+"@example.test", sub)
			if err != nil {
				t.Fatalf("insert user: %v", err)
			}
			userID, _ := res.LastInsertId()
			sid, err := db.GenerateSessionID()
			if err != nil {
				t.Fatalf("session id: %v", err)
			}
			t.Cleanup(func() {
				_, _ = conn.ExecContext(ctx, "DELETE FROM cms_sessions WHERE id = ?", sid)
				_, _ = conn.ExecContext(ctx, "DELETE FROM cms_users WHERE id = ?", userID)
			})
			if err := db.CreateSession(ctx, conn, db.Session{
				ID: sid, UserID: userID, AccessToken: "a", RefreshToken: "r", ExpiresAt: time.Now().Add(-time.Hour),
			}); err != nil {
				t.Fatalf("create session: %v", err)
			}

			// The token client has no transport of its own, so it uses this one.
			old := http.DefaultTransport
			http.DefaultTransport = tc.provider
			t.Cleanup(func() { http.DefaultTransport = old })

			req := httptest.NewRequest(http.MethodGet, "/v1/me", nil)
			req.AddCookie(&http.Cookie{Name: "sid", Value: sid})
			user, status, _ := resolveUser(httptest.NewRecorder(), req, nil, conn, auth.OIDCConfig{TokenURL: "http://idp.test/token"})
			if user != nil || status != http.StatusUnauthorized {
				t.Fatalf("user = %v, status = %d; want an unauthorized request", user, status)
			}

			_, err = db.GetSessionByID(ctx, conn, sid)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("read session: %v", err)
			}
			if kept := err == nil; kept != tc.wantKept {
				t.Fatalf("session kept = %v, want %v", kept, tc.wantKept)
			}
		})
	}
}
