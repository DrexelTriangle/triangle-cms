package middleware

import (
	"bytes"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"server/internal/auth"
)

// The log names the user, never the session.
func TestExpiredSessionIsNotLoggedByID(t *testing.T) {
	conn, sid := expiredSession(t, "")
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	if rec := getWithSession(conn, auth.OIDCConfig{}, sid); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired session = %d, want 401", rec.Code)
	}
	if !strings.Contains(logs.String(), "deleting expired/unrefreshable session") {
		t.Fatalf("the deletion was not logged: %s", logs.String())
	}
	if strings.Contains(logs.String(), sid) {
		t.Errorf("session id in the log: %s", logs.String())
	}
}
