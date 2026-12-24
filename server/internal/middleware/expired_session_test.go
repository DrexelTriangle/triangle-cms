package middleware

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"server/internal/auth"
	db "server/internal/database"
)

// expiredSession stores a session that expired an hour ago.
//
//	CMS_TEST_DSN='user:pw@tcp(127.0.0.1:3306)/cms_test?parseTime=true&multiStatements=true' go test ./internal/middleware/ -run ExpiredSession -v
func expiredSession(t *testing.T, refreshToken string) (*sql.DB, string) {
	t.Helper()
	dsn := os.Getenv("CMS_TEST_DSN")
	if dsn == "" {
		t.Skip("CMS_TEST_DSN not set; skipping session integration test")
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
	sub := fmt.Sprintf("expired-session-%d", time.Now().UnixNano())
	res, err := conn.ExecContext(ctx, "INSERT INTO cms_users (sub, email, name, role) VALUES (?, ?, ?, 'editor')", sub, sub+"@example.test", sub)
	if err != nil {
		t.Fatalf("insert user: %v", err)
	}
	userID, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("user id: %v", err)
	}
	sid, err := db.GenerateSessionID()
	if err != nil {
		t.Fatalf("session id: %v", err)
	}
	if err := db.CreateSession(ctx, conn, db.Session{
		ID: sid, UserID: userID, AccessToken: "old", RefreshToken: refreshToken, ExpiresAt: time.Now().Add(-time.Hour),
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	t.Cleanup(func() {
		conn.ExecContext(ctx, "DELETE FROM cms_sessions WHERE id = ?", sid)
		conn.ExecContext(ctx, "DELETE FROM cms_users WHERE id = ?", userID)
	})
	return conn, sid
}

func getWithSession(conn *sql.DB, cfg auth.OIDCConfig, sid string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/v1/users/me", nil)
	req.AddCookie(&http.Cookie{Name: "sid", Value: sid})
	rec := httptest.NewRecorder()
	RequireAuth(nil, conn, cfg)(okHandler()).ServeHTTP(rec, req)
	return rec
}
