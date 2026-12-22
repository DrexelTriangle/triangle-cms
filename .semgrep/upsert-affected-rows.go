package example

import (
	"context"
	"database/sql"
)

func bad(ctx context.Context, db *sql.DB, email string) (bool, error) {
	res, err := db.ExecContext(ctx, `
		INSERT INTO newsletter_subscribers (email) VALUES (?)
		ON DUPLICATE KEY UPDATE email = email
	`, email)
	if err != nil {
		return false, err
	}
	// ruleid: triangle-upsert-result-count
	n, err := res.RowsAffected()
	return n == 1, err
}

func badID(ctx context.Context, db *sql.DB, slug string) (int64, error) {
	res, err := db.ExecContext(ctx, "INSERT INTO tags (slug) VALUES (?) ON DUPLICATE KEY UPDATE slug = VALUES(slug)", slug)
	if err != nil {
		return 0, err
	}
	// ruleid: triangle-upsert-result-count
	return res.LastInsertId()
}

func good(ctx context.Context, db *sql.DB, path string) (int64, error) {
	res, err := db.ExecContext(ctx, `
		INSERT INTO media (path) VALUES (?)
		ON DUPLICATE KEY UPDATE id = LAST_INSERT_ID(id)
	`, path)
	if err != nil {
		return 0, err
	}
	// ok: triangle-upsert-result-count
	return res.LastInsertId()
}

func goodPlainInsert(ctx context.Context, db *sql.DB, title string) (int64, error) {
	res, err := db.ExecContext(ctx, "INSERT INTO polls (question) VALUES (?)", title)
	if err != nil {
		return 0, err
	}
	// ok: triangle-upsert-result-count
	return res.LastInsertId()
}
