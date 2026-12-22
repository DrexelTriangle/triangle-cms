package middleware

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"server/internal/auth"
	db "server/internal/database"
)

// rotatingProvider accepts each refresh token once, as a provider that rotates
// them does. It holds a successful answer back until another request has been
// rejected (or a short wait passes), which is the order that logs people out:
// the rejected request acts on the session before the renewed one has stored
// its new token.
type rotatingProvider struct {
	mu       sync.Mutex
	current  string
	calls    int
	rejected chan struct{}
	once     sync.Once
}

func newRotatingProvider(t *testing.T) (*rotatingProvider, auth.OIDCConfig) {
	t.Helper()
	p := &rotatingProvider{current: "token-1", rejected: make(chan struct{})}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	return p, auth.OIDCConfig{TokenURL: srv.URL}
}

func (p *rotatingProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token := r.FormValue("refresh_token")
	p.mu.Lock()
	p.calls++
	accepted := token == p.current
	if accepted {
		p.current = fmt.Sprintf("token-%d", p.calls+1)
	}
	next := p.current
	p.mu.Unlock()

	if !accepted {
		http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
		p.once.Do(func() { close(p.rejected) })
		return
	}
	select {
	case <-p.rejected:
		// Let the rejected request finish what it does about it.
		time.Sleep(200 * time.Millisecond)
	case <-time.After(500 * time.Millisecond):
	}
	fmt.Fprintf(w, `{"access_token":"access","refresh_token":%q}`, next)
}

func (p *rotatingProvider) state() (string, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.current, p.calls
}

// CMS_TEST_DSN='user:pw@tcp(127.0.0.1:3306)/cms_test?parseTime=true&multiStatements=true' go test ./internal/middleware/ -run SessionRenewal -v
func sessionRenewalTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("CMS_TEST_DSN")
	if dsn == "" {
		t.Skip("CMS_TEST_DSN not set; skipping session renewal integration test")
	}
	conn, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := db.EnsureUsersTable(context.Background(), conn); err != nil {
		t.Fatalf("ensure cms_users: %v", err)
	}
	if err := db.EnsureSessionsTable(context.Background(), conn); err != nil {
		t.Fatalf("ensure cms_sessions: %v", err)
	}
	return conn
}

func seedExpiredSession(t *testing.T, conn *sql.DB, refreshToken string) string {
	t.Helper()
	ctx := context.Background()
	sub := fmt.Sprintf("renewal-%d", time.Now().UnixNano())
	res, err := conn.ExecContext(ctx, "INSERT INTO cms_users (sub, email, name) VALUES (?, ?, ?)", sub, sub+"@example.test", sub)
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
	t.Cleanup(func() {
		_, _ = conn.ExecContext(ctx, "DELETE FROM cms_sessions WHERE id = ?", sid)
		_, _ = conn.ExecContext(ctx, "DELETE FROM cms_users WHERE id = ?", userID)
	})
	if err := db.CreateSession(ctx, conn, db.Session{
		ID: sid, UserID: userID, AccessToken: "old", RefreshToken: refreshToken, ExpiresAt: time.Now().Add(-time.Hour),
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	return sid
}

func resolveWithSession(ctx context.Context, conn *sql.DB, cfg auth.OIDCConfig, sid string) int {
	req := httptest.NewRequest(http.MethodGet, "/v1/me", nil).WithContext(ctx)
	req.AddCookie(&http.Cookie{Name: "sid", Value: sid})
	_, status, _ := resolveUser(httptest.NewRecorder(), req, nil, conn, cfg)
	return status
}

func requireRenewed(t *testing.T, conn *sql.DB, sid, wantToken string) {
	t.Helper()
	session, err := db.GetSessionByID(context.Background(), conn, sid)
	if err != nil {
		t.Fatalf("the renewed session is gone, so the user is logged out: %v", err)
	}
	if session.RefreshToken != wantToken || !session.ExpiresAt.After(time.Now()) {
		t.Fatalf("stored token %q expiring %v; want the provider's current token %q and a future expiry",
			session.RefreshToken, session.ExpiresAt, wantToken)
	}
}

// The dashboard sends several requests at once, so an expired session is
// normally renewed by several requests at once.
func TestSessionRenewal_ParallelRequestsStayLoggedIn(t *testing.T) {
	conn := sessionRenewalTestDB(t)
	provider, cfg := newRotatingProvider(t)
	sid := seedExpiredSession(t, conn, "token-1")

	const requests = 8
	statuses := make([]int, requests)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range requests {
		wg.Go(func() {
			<-start
			statuses[i] = resolveWithSession(context.Background(), conn, cfg, sid)
		})
	}
	close(start)
	wg.Wait()

	for i, status := range statuses {
		if status != 0 {
			t.Errorf("request %d was rejected with %d", i, status)
		}
	}
	token, calls := provider.state()
	if calls != 1 {
		t.Errorf("provider was asked %d times, want 1", calls)
	}
	requireRenewed(t, conn, sid, token)
}

// The two blue/green slots are separate processes and share only the database.
// Calling past the in-process sharing puts both renewals where the slots are.
func TestSessionRenewal_TwoSlotsStayLoggedIn(t *testing.T) {
	conn := sessionRenewalTestDB(t)
	provider, cfg := newRotatingProvider(t)
	sid := seedExpiredSession(t, conn, "token-1")

	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { errs[i] = renewSessionLocked(context.Background(), conn, cfg, sid) })
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("slot %d: %v", i, err)
		}
	}
	token, calls := provider.state()
	if calls != 1 {
		t.Errorf("provider was asked %d times, want 1", calls)
	}
	requireRenewed(t, conn, sid, token)
}

// The old refresh token is spent once the provider has answered, so a browser
// that navigates away must not take the new one with it.
func TestSessionRenewal_SurvivesTheRequestBeingCancelled(t *testing.T) {
	conn := sessionRenewalTestDB(t)
	provider, cfg := newRotatingProvider(t)
	sid := seedExpiredSession(t, conn, "token-1")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(200*time.Millisecond, cancel)
	resolveWithSession(ctx, conn, cfg, sid)

	token, calls := provider.state()
	if calls != 1 {
		t.Fatalf("provider was asked %d times, want 1", calls)
	}
	requireRenewed(t, conn, sid, token)
}

func TestSessionRenewal_RejectedTokenEndsTheSession(t *testing.T) {
	conn := sessionRenewalTestDB(t)
	_, cfg := newRotatingProvider(t)
	sid := seedExpiredSession(t, conn, "revoked")

	if status := resolveWithSession(context.Background(), conn, cfg, sid); status != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", status)
	}
	if _, err := db.GetSessionByID(context.Background(), conn, sid); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("a session the provider rejected was kept (err = %v)", err)
	}
}

type timingOutTransport struct{}

func (timingOutTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, os.ErrDeadlineExceeded
}

func TestSessionRenewal_ProviderTimeoutKeepsTheSession(t *testing.T) {
	conn := sessionRenewalTestDB(t)
	sid := seedExpiredSession(t, conn, "token-1")
	old := http.DefaultTransport
	http.DefaultTransport = timingOutTransport{}
	t.Cleanup(func() { http.DefaultTransport = old })

	status := resolveWithSession(context.Background(), conn, auth.OIDCConfig{TokenURL: "http://idp.test/token"}, sid)
	if status != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", status)
	}
	if _, err := db.GetSessionByID(context.Background(), conn, sid); err != nil {
		t.Fatalf("a slow provider ended the session: %v", err)
	}
}
