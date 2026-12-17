package database

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

// A per-save recount is COUNT then UPDATE. Without a lock, two saves in one
// section interleave: the slower one counts before the faster one's article
// commits and writes last, leaving a count one short until the next rebuild.
// The recount locks the site_taxonomy row first and counts only once it holds
// the lock, so an article committed while it waited is included.
//
// CMS_TEST_DSN=... go test ./internal/database/ -run TaxonomyRecount -v
func TestTaxonomyRecount_CountsArticlesCommittedWhileItWaitedForTheRow(t *testing.T) {
	dsn := os.Getenv("CMS_TEST_DSN")
	if dsn == "" {
		t.Skip("CMS_TEST_DSN not set; skipping taxonomy recount integration test")
	}
	conn, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	conn.SetMaxOpenConns(4)
	ctx := context.Background()

	lockConn, err := conn.Conn(ctx)
	if err != nil {
		t.Fatalf("reserve lock connection: %v", err)
	}
	var acquired sql.NullInt64
	if err := lockConn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 60)", "cms_integration_test_shared_tables").Scan(&acquired); err != nil || acquired.Int64 != 1 {
		t.Fatalf("acquire test lock: %v", err)
	}
	t.Cleanup(func() {
		categoryAliasMu.Lock()
		categoryAliasBySlug = map[string][]string{}
		categorySlugByTitle = map[string]string{}
		categoryAliasMu.Unlock()
		_, _ = lockConn.ExecContext(context.Background(), "SELECT RELEASE_LOCK(?)", "cms_integration_test_shared_tables")
		lockConn.Close()
		conn.Close()
	})

	for _, statement := range []string{
		"DROP TABLE IF EXISTS article_categories",
		"DROP TABLE IF EXISTS articles",
		"DROP TABLE IF EXISTS site_taxonomy",
		`CREATE TABLE articles (
			id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
			pub_date DATETIME NULL,
			archived_at DATETIME NULL
		) ENGINE=InnoDB`,
		TableSchema("site_taxonomy"),
		"INSERT INTO site_taxonomy (id, kind, slug, canonical_title, category_aliases) VALUES (1, 'section', 'news', 'News', '[]')",
	} {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			t.Fatalf("set up: %v\n%s", err, statement)
		}
	}
	if err := EnsureArticleCategoriesTable(ctx, conn); err != nil {
		t.Fatalf("ensure article_categories: %v", err)
	}
	if err := RefreshCategoryAliases(ctx, conn); err != nil {
		t.Fatalf("refresh aliases: %v", err)
	}
	publishNewsArticle := func() {
		t.Helper()
		result, err := conn.ExecContext(ctx, "INSERT INTO articles (pub_date) VALUES (UTC_TIMESTAMP() - INTERVAL 1 HOUR)")
		if err != nil {
			t.Fatalf("insert article: %v", err)
		}
		id, _ := result.LastInsertId()
		if _, err := conn.ExecContext(ctx, "INSERT INTO article_categories (article_id, category) VALUES (?, 'news')", id); err != nil {
			t.Fatalf("index article: %v", err)
		}
	}
	publishNewsArticle()

	// Another save's recount holds the row.
	holder, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin holder: %v", err)
	}
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.ExecContext(ctx, "SELECT slug FROM site_taxonomy WHERE slug = 'news' FOR UPDATE"); err != nil {
		t.Fatalf("lock row: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- RecountTaxonomyForCategories(ctx, conn, []string{"News"}) }()

	// Give the recount time to run (unlocked) or to block (locked), then commit
	// a second article while it is in flight.
	time.Sleep(300 * time.Millisecond)
	publishNewsArticle()
	if err := holder.Commit(); err != nil {
		t.Fatalf("release row: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("recount: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("recount did not finish after the row was released")
	}

	var count int64
	if err := conn.QueryRowContext(ctx, "SELECT article_count FROM site_taxonomy WHERE slug = 'news'").Scan(&count); err != nil {
		t.Fatalf("read count: %v", err)
	}
	if count != 2 {
		t.Errorf("article_count = %d, want 2: the recount must count after taking the row lock", count)
	}
}
