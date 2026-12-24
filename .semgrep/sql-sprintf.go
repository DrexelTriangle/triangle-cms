package example

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

const articlesTable = "articles"

func bad(ctx context.Context, db *sql.DB, slug string, id int) {
	// ruleid: triangle-sql-built-with-sprintf
	db.QueryContext(ctx, fmt.Sprintf("SELECT id FROM articles WHERE slug = '%s'", slug))

	// ruleid: triangle-sql-built-with-sprintf
	db.Exec(fmt.Sprintf("DELETE FROM articles WHERE id = %d", id))

	q := fmt.Sprintf("UPDATE articles SET title = '%s'", slug)
	// ruleid: triangle-sql-built-with-sprintf
	db.ExecContext(ctx, q)
}

func good(ctx context.Context, db *sql.DB, slug string, ids []any) {
	// ok: triangle-sql-built-with-sprintf
	db.QueryContext(ctx, "SELECT id FROM articles WHERE slug = ?", slug)

	// ok: triangle-sql-built-with-sprintf
	db.QueryContext(ctx, "SELECT id FROM "+articlesTable+" WHERE slug = ?", slug)

	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	// ok: triangle-sql-built-with-sprintf
	db.QueryContext(ctx, "SELECT id FROM articles WHERE id IN ("+placeholders+")", ids...)

	// ok: triangle-sql-built-with-sprintf
	db.ExecContext(ctx, "UPDATE articles SET title = ? WHERE slug = ?", fmt.Sprintf("%s (updated)", slug), slug)

	// ok: triangle-sql-built-with-sprintf
	fmt.Println(fmt.Sprintf("looked up %s", slug))
}
