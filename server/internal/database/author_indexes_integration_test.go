package database

import (
	"context"
	"database/sql"
	"os"
	"sync"
	"testing"

	_ "github.com/go-sql-driver/mysql"
)

// authorIndexesTestDB creates the author tables the way the WordPress ETL does.
//
// CMS_TEST_DSN='user:pw@tcp(127.0.0.1:3306)/cms_test?parseTime=true&multiStatements=true' go test ./internal/database/ -run AuthorIndexes -v
func authorIndexesTestDB(t *testing.T) *sql.DB {
	t.Helper()

	dsn := os.Getenv("CMS_TEST_DSN")
	if dsn == "" {
		t.Skip("CMS_TEST_DSN not set; skipping author index integration test")
	}
	conn, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(func() { conn.Close() })

	// GET_LOCK belongs to a session, and these tests need more than one, so the
	// lock gets a connection of its own.
	ctx := context.Background()
	lockConn, err := conn.Conn(ctx)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(func() { lockConn.Close() })
	var acquired sql.NullInt64
	if err := lockConn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 60)", mediaTestLockName).Scan(&acquired); err != nil {
		t.Fatalf("acquire test lock: %v", err)
	}
	if acquired.Int64 != 1 {
		t.Fatal("timed out waiting for the shared table lock")
	}

	drop := func() {
		for _, table := range []string{"articles_authors", "authors"} {
			if _, err := conn.ExecContext(ctx, "DROP TABLE IF EXISTS "+table); err != nil {
				t.Errorf("drop %s: %v", table, err)
			}
		}
	}
	drop()
	t.Cleanup(func() {
		drop()
		_, _ = lockConn.ExecContext(ctx, "SELECT RELEASE_LOCK(?)", mediaTestLockName)
	})
	for _, stmt := range []string{
		"CREATE TABLE articles_authors (id BIGINT PRIMARY KEY, author_id BIGINT NOT NULL, articles_id BIGINT NOT NULL)",
		"CREATE TABLE authors (id BIGINT PRIMARY KEY AUTO_INCREMENT, display_name VARCHAR(255), first_name VARCHAR(255), last_name VARCHAR(255), email VARCHAR(255), login VARCHAR(255))",
		// Two authors on one slug: the index must still build.
		"INSERT INTO authors (id, login) VALUES (1, 'same'), (2, 'same')",
		"INSERT INTO articles_authors VALUES (1, 1, 10), (2, 2, 10)",
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("set up schema (%s): %v", stmt, err)
		}
	}
	return conn
}

func assertAuthorIndexes(t *testing.T, conn *sql.DB) {
	t.Helper()
	for index, want := range map[string]string{
		"idx_articles_authors_author": "author_id,articles_id",
		"idx_authors_login":           "login",
	} {
		var got sql.NullString
		if err := conn.QueryRowContext(context.Background(), `
			SELECT GROUP_CONCAT(COLUMN_NAME ORDER BY SEQ_IN_INDEX)
			FROM information_schema.STATISTICS
			WHERE TABLE_SCHEMA = DATABASE() AND INDEX_NAME = ?`, index).Scan(&got); err != nil {
			t.Fatalf("read index %s: %v", index, err)
		}
		if got.String != want {
			t.Errorf("index %s covers (%s), want (%s)", index, got.String, want)
		}
	}
}

func TestAuthorIndexes_RunningTwiceIsSafe(t *testing.T) {
	conn := authorIndexesTestDB(t)
	for run := 1; run <= 2; run++ {
		if err := EnsureArticlesByAuthorIndex(context.Background(), conn); err != nil {
			t.Fatalf("run %d: index articles by author: %v", run, err)
		}
		if err := EnsureAuthorsLoginIndex(context.Background(), conn); err != nil {
			t.Fatalf("run %d: index author slugs: %v", run, err)
		}
		assertAuthorIndexes(t, conn)
	}
}

// The blue and green slots share one database and can start together.
func TestAuthorIndexes_BothSlotsStarting(t *testing.T) {
	conn := authorIndexesTestDB(t)
	ctx := context.Background()
	for range 10 {
		start := make(chan struct{})
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() {
				<-start
				if err := EnsureArticlesByAuthorIndex(ctx, conn); err != nil {
					t.Errorf("index articles by author: %v", err)
				}
				if err := EnsureAuthorsLoginIndex(ctx, conn); err != nil {
					t.Errorf("index author slugs: %v", err)
				}
			})
		}
		close(start)
		wg.Wait()
		assertAuthorIndexes(t, conn)
		if _, err := conn.ExecContext(ctx, "ALTER TABLE articles_authors DROP INDEX idx_articles_authors_author"); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, "ALTER TABLE authors DROP INDEX idx_authors_login"); err != nil {
			t.Fatal(err)
		}
	}
}

// A long transaction must cost the index, not the site: while the ALTER waits,
// new readers of the table wait behind it.
func TestAuthorIndexes_GiveUpBehindALongTransaction(t *testing.T) {
	conn := authorIndexesTestDB(t)
	ctx := context.Background()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var n int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM authors").Scan(&n); err != nil {
		t.Fatal(err)
	}

	if err := EnsureAuthorsLoginIndex(ctx, conn); err == nil {
		t.Fatal("built the index under an open transaction; expected a lock wait timeout")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := EnsureAuthorsLoginIndex(ctx, conn); err != nil {
		t.Fatalf("retry once the transaction is gone: %v", err)
	}
	// With the index in place there is nothing to wait for.
	tx2, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx2.Rollback() }()
	if err := tx2.QueryRowContext(ctx, "SELECT COUNT(*) FROM authors").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if err := EnsureAuthorsLoginIndex(ctx, conn); err != nil {
		t.Fatalf("no-op under an open transaction: %v", err)
	}
}
