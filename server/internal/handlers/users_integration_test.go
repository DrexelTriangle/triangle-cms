package handlers

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	db "server/internal/database"
)

// usersTestDB has more than one connection, so two demotions really overlap.
func usersTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("CMS_TEST_DSN")
	if dsn == "" {
		t.Skip("CMS_TEST_DSN not set; skipping users integration test")
	}
	conn, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	ctx := context.Background()
	if _, err := conn.ExecContext(ctx, "DROP TABLE IF EXISTS cms_users"); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureUsersTable(ctx, conn); err != nil {
		t.Fatal(err)
	}
	return conn
}

func seedUser(t *testing.T, conn *sql.DB, name, role string) int64 {
	t.Helper()
	res, err := conn.Exec("INSERT INTO cms_users (sub, email, name, role) VALUES (?, ?, ?, ?)", name, name+"@example.org", name, role)
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func patchRole(conn *sql.DB, id int64, role string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPatch, fmt.Sprintf("/v1/users/%d", id), strings.NewReader(`{"role":"`+role+`"}`))
	req.SetPathValue("id", fmt.Sprint(id))
	w := httptest.NewRecorder()
	PatchUser(conn).ServeHTTP(w, req)
	return w
}

func countAdmins(t *testing.T, conn *sql.DB) int {
	t.Helper()
	var n int
	if err := conn.QueryRow("SELECT COUNT(*) FROM cms_users WHERE role = 'admin'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Only an admin can make another admin, so with none left nobody can manage
// roles or settings from the CMS again.
func TestPatchUser_KeepsTheLastAdmin(t *testing.T) {
	conn := usersTestDB(t)
	admin := seedUser(t, conn, "admin", "admin")
	editor := seedUser(t, conn, "editor", "editor")

	if w := patchRole(conn, admin, "editor"); w.Code != http.StatusConflict {
		t.Errorf("demoting the only admin = %d %s, want 409", w.Code, w.Body)
	}
	if n := countAdmins(t, conn); n != 1 {
		t.Fatalf("%d admins left, want 1", n)
	}
	// Saving the role it already has changes nothing and is fine.
	if w := patchRole(conn, admin, "admin"); w.Code != http.StatusNoContent {
		t.Errorf("re-saving the only admin = %d %s, want 204", w.Code, w.Body)
	}
	if w := patchRole(conn, editor, "editor"); w.Code != http.StatusNoContent {
		t.Errorf("re-saving an editor = %d %s, want 204", w.Code, w.Body)
	}

	// With a second admin the first can step down.
	if w := patchRole(conn, editor, "admin"); w.Code != http.StatusNoContent {
		t.Fatalf("promote = %d %s", w.Code, w.Body)
	}
	if w := patchRole(conn, admin, "editor"); w.Code != http.StatusNoContent {
		t.Fatalf("demoting one of two admins = %d %s, want 204", w.Code, w.Body)
	}
	if w := patchRole(conn, 9999, "editor"); w.Code != http.StatusNotFound {
		t.Errorf("unknown user = %d, want 404", w.Code)
	}
}

// Two admins demoting each other at once must not both succeed.
func TestPatchUser_KeepsAnAdminWhenTwoAreDemotedAtOnce(t *testing.T) {
	conn := usersTestDB(t)
	a, b := seedUser(t, conn, "a", "admin"), seedUser(t, conn, "b", "admin")
	for round := range 25 {
		if _, err := conn.Exec("UPDATE cms_users SET role = 'admin'"); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		codes := make([]int, 2)
		for i, id := range []int64{a, b} {
			wg.Go(func() { codes[i] = patchRole(conn, id, "editor").Code })
		}
		wg.Wait()
		if n := countAdmins(t, conn); n != 1 {
			t.Fatalf("round %d: %d admins left (%v), want 1", round, n, codes)
		}
		if codes[0]+codes[1] != http.StatusNoContent+http.StatusConflict {
			t.Fatalf("round %d: answers %v, want one 204 and one 409", round, codes)
		}
	}
}
