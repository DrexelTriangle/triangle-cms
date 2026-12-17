package database

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

// CMS_TEST_DSN='user:pw@tcp(127.0.0.1:3306)/cms_test?parseTime=true&multiStatements=true' go test ./internal/database/ -run ArticleAuthors -v
//
// etlDDL creates articles_authors the way the WordPress ETL does in production
// (no AUTO_INCREMENT); otherwise the id is AUTO_INCREMENT, as after the boot
// migration.
func articleAuthorsTestDB(t *testing.T, maxConns int, etlDDL bool) *sql.DB {
	t.Helper()

	dsn := os.Getenv("CMS_TEST_DSN")
	if dsn == "" {
		t.Skip("CMS_TEST_DSN not set; skipping article authors integration test")
	}
	conn, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	// One more than the test needs: the shared-table lock pins a connection.
	conn.SetMaxOpenConns(maxConns + 1)

	ctx := context.Background()
	lockConn, err := conn.Conn(ctx)
	if err != nil {
		t.Fatalf("reserve lock connection: %v", err)
	}
	var acquired sql.NullInt64
	if err := lockConn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 60)", "cms_integration_test_shared_tables").Scan(&acquired); err != nil {
		t.Fatalf("acquire test lock: %v", err)
	}
	if !acquired.Valid || acquired.Int64 != 1 {
		t.Fatal("timed out waiting for the article authors test lock")
	}
	t.Cleanup(func() {
		// Drop the narrow fixtures: later tests create `authors` with
		// CREATE TABLE IF NOT EXISTS and would inherit this one's columns.
		for _, table := range []string{"articles_authors", "articles", "authors"} {
			_, _ = lockConn.ExecContext(context.Background(), "DROP TABLE IF EXISTS "+table)
		}
		_, _ = lockConn.ExecContext(context.Background(), "SELECT RELEASE_LOCK(?)", "cms_integration_test_shared_tables")
		lockConn.Close()
		conn.Close()
	})

	idColumn := "id BIGINT PRIMARY KEY"
	if !etlDDL {
		idColumn = "id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY"
	}
	for _, statement := range []string{
		"DROP TABLE IF EXISTS articles_authors",
		"DROP TABLE IF EXISTS articles",
		"DROP TABLE IF EXISTS authors",
		`CREATE TABLE articles (
			id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
			slug VARCHAR(255) NOT NULL,
			authors LONGTEXT,
			author_ids LONGTEXT
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE authors (
			id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
			display_name VARCHAR(255)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		"CREATE TABLE articles_authors (" + idColumn + ", author_id BIGINT NOT NULL, articles_id BIGINT NOT NULL) ENGINE=InnoDB",
		"INSERT INTO authors (id, display_name) VALUES (1, 'Ada'), (2, 'Grace'), (3, 'Linus')",
	} {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			t.Fatalf("set up tables: %v\n%s", err, statement)
		}
	}
	// Production adds this at boot; without it the DELETE scans and locks
	// every link, which is a different (and much worse) locking pattern.
	if err := EnsureArticleAuthorsIndex(ctx, conn); err != nil {
		t.Fatalf("index articles_authors: %v", err)
	}
	return conn
}

func seedAuthorArticles(t *testing.T, conn *sql.DB, n int) []int64 {
	t.Helper()
	ids := make([]int64, 0, n)
	for i := range n {
		result, err := conn.ExecContext(context.Background(), "INSERT INTO articles (slug) VALUES (?)", fmt.Sprintf("article-%d", i))
		if err != nil {
			t.Fatalf("seed article: %v", err)
		}
		id, _ := result.LastInsertId()
		ids = append(ids, id)
	}
	return ids
}

func articleAuthorLinks(t *testing.T, conn *sql.DB, articleID int64) []int64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rows, err := conn.QueryContext(ctx, "SELECT author_id FROM articles_authors WHERE articles_id = ? ORDER BY id", articleID)
	if err != nil {
		t.Fatalf("read links (a leaked transaction holds the only connection?): %v", err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan link: %v", err)
		}
		ids = append(ids, id)
	}
	return ids
}

// A failure inside the author loop used to skip the rollback: the loop
// declared its own err, so the deferred `if err != nil { Rollback }` saw nil.
// The transaction then held its connection (and the DELETE's row locks) until
// the request context ended, which for a background context is never.
func TestArticleAuthors_FailedReplaceRollsBackAndReleasesTheConnection(t *testing.T) {
	conn := articleAuthorsTestDB(t, 1, false)
	ctx := context.Background()
	article := seedAuthorArticles(t, conn, 1)[0]

	if err := ReplaceArticleAuthors(ctx, conn, article, []int64{1, 2}); err != nil {
		t.Fatalf("seed byline: %v", err)
	}
	// Author 99 does not exist, so the display-name lookup fails part way.
	err := ReplaceArticleAuthors(ctx, conn, article, []int64{3, 99})
	if err == nil || !strings.Contains(err.Error(), "lookup author 99") {
		t.Fatalf("replace with a missing author: err = %v, want a lookup failure for 99", err)
	}

	// With one connection in the pool, a leaked transaction makes this time out.
	if got := articleAuthorLinks(t, conn, article); fmt.Sprint(got) != "[1 2]" {
		t.Errorf("links after a failed replace = %v, want the original [1 2] (rolled back)", got)
	}
}

// The batched lookup keeps the per-author lookup's rule: an author with a NULL
// display_name fails the save rather than writing a blank byline name.
func TestArticleAuthors_NullDisplayNameIsAnError(t *testing.T) {
	conn := articleAuthorsTestDB(t, 1, false)
	ctx := context.Background()
	article := seedAuthorArticles(t, conn, 1)[0]
	if _, err := conn.ExecContext(ctx, "INSERT INTO authors (id, display_name) VALUES (4, NULL)"); err != nil {
		t.Fatalf("seed nameless author: %v", err)
	}
	if err := ReplaceArticleAuthors(ctx, conn, article, []int64{1, 4}); err == nil || !strings.Contains(err.Error(), "lookup author 4") {
		t.Fatalf("replace with a nameless author: err = %v, want a lookup failure for 4", err)
	}
	if got := articleAuthorLinks(t, conn, article); len(got) != 0 {
		t.Errorf("links after the failed replace = %v, want none", got)
	}
}

// Link ids were MAX(id)+1 read inside the transaction, so concurrent saves read
// the same maximum and all but one failed with a duplicate key.
func TestArticleAuthors_ConcurrentReplacesDoNotCollideOnLinkIDs(t *testing.T) {
	const workers = 8
	const rounds = 10
	conn := articleAuthorsTestDB(t, workers, false)
	articles := seedAuthorArticles(t, conn, workers)

	start := make(chan struct{})
	errs := make(chan error, workers*rounds)
	var wg sync.WaitGroup
	for _, article := range articles {
		wg.Add(1)
		go func(article int64) {
			defer wg.Done()
			<-start
			for range rounds {
				if err := ReplaceArticleAuthors(context.Background(), conn, article, []int64{1, 2, 3}); err != nil {
					errs <- err
				}
			}
		}(article)
	}
	close(start)
	wg.Wait()
	close(errs)

	failures := 0
	for err := range errs {
		if failures == 0 {
			t.Errorf("concurrent replace failed: %v", err)
		}
		failures++
	}
	if failures > 0 {
		t.Errorf("%d of %d concurrent replaces failed", failures, workers*rounds)
	}
	for _, article := range articles {
		if got := articleAuthorLinks(t, conn, article); fmt.Sprint(got) != "[1 2 3]" {
			t.Errorf("article %d links = %v, want [1 2 3]", article, got)
		}
	}
}

// The ETL recreates articles_authors without AUTO_INCREMENT on every reseed.
// A save before the next restart must migrate the table and succeed, not fail.
func TestArticleAuthors_ReplaceHealsTheETLTableWithoutAutoIncrement(t *testing.T) {
	conn := articleAuthorsTestDB(t, 1, true)
	ctx := context.Background()
	article := seedAuthorArticles(t, conn, 1)[0]
	if _, err := conn.ExecContext(ctx, "INSERT INTO articles_authors (id, author_id, articles_id) VALUES (7, 1, 999)"); err != nil {
		t.Fatalf("seed an ETL link: %v", err)
	}

	if err := ReplaceArticleAuthors(ctx, conn, article, []int64{2, 1}); err != nil {
		t.Fatalf("replace on the ETL table: %v", err)
	}
	if got := articleAuthorLinks(t, conn, article); fmt.Sprint(got) != "[2 1]" {
		t.Errorf("links = %v, want [2 1]", got)
	}
	var names, ids string
	if err := conn.QueryRowContext(ctx, "SELECT authors, author_ids FROM articles WHERE id = ?", article).Scan(&names, &ids); err != nil {
		t.Fatalf("read denormalized byline: %v", err)
	}
	if names != FormatTags([]string{"Grace", "Ada"}) || ids != "[2,1]" {
		t.Errorf("denormalized byline = %q / %q, want Grace, Ada in order", names, ids)
	}
	// The ETL's own rows keep their ids.
	if got := articleAuthorLinks(t, conn, 999); fmt.Sprint(got) != "[1]" {
		t.Errorf("ETL link = %v, want [1]", got)
	}
	// And the migration is a no-op once applied.
	if err := EnsureArticleAuthorsAutoIncrement(ctx, conn); err != nil {
		t.Fatalf("re-apply migration: %v", err)
	}
}
