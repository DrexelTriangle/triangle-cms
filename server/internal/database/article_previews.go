package database

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"server/internal/models"
)

// article_previews holds the editor's unsaved state for an article so the
// public site can render it through the real article template before anything
// is saved or published. See schema/article_previews.sql and
// handlers/article_preview.go.

// ErrArticlePreviewNotFound is returned for a token that is unknown or expired;
// the two are deliberately indistinguishable to the caller.
var ErrArticlePreviewNotFound = errors.New("article preview not found")

func EnsureArticlePreviewsTable(ctx context.Context, conn *sql.DB) error {
	_, err := conn.ExecContext(ctx, TableSchema("article_previews"))
	return err
}

// InsertArticlePreview stores a snapshot and sweeps expired rows. The sweep
// rides on the insert so the table needs no reconciler of its own; it is
// bounded by the expiry index and only ever touches rows nobody can read.
func InsertArticlePreview(ctx context.Context, conn *sql.DB, token string, articleID *int64, snapshot []byte, createdBy string, expiresAt time.Time) error {
	now := time.Now().UTC()
	if _, err := conn.ExecContext(ctx, "DELETE FROM article_previews WHERE expires_at <= ?", now); err != nil {
		return err
	}
	var id any
	if articleID != nil {
		id = *articleID
	}
	_, err := conn.ExecContext(ctx,
		"INSERT INTO article_previews (token, article_id, snapshot, created_by, expires_at) VALUES (?, ?, ?, ?, ?)",
		token, id, string(snapshot), createdBy, expiresAt.UTC(),
	)
	return err
}

// GetArticlePreviewSnapshot reads a live preview's snapshot.
//
// The read runs inside a (read-write) transaction on purpose. MaxScale's
// readwritesplit sends a bare SELECT to a replica, and its causal_reads only
// covers the connection that did the write. The editor's browser opens the
// preview the instant the insert returns, so the public site's read would
// otherwise race replication and 404 a preview that exists. A transaction is
// routed to the primary.
func GetArticlePreviewSnapshot(ctx context.Context, conn *sql.DB, token string) ([]byte, error) {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck // read-only use; nothing to undo

	var snapshot string
	err = tx.QueryRowContext(ctx,
		"SELECT snapshot FROM article_previews WHERE token = ? AND expires_at > ?",
		token, time.Now().UTC(),
	).Scan(&snapshot)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrArticlePreviewNotFound
	}
	if err != nil {
		return nil, err
	}
	return []byte(snapshot), nil
}

// LoadAuthorOverviewsByIDs resolves author ids to bylines, in the order given.
// Unknown ids are dropped. Slugs follow the same rule as every other author
// scanner (login, else display name), so a preview links bylines exactly where
// the published article will.
func LoadAuthorOverviewsByIDs(ctx context.Context, conn *sql.DB, ids []int64) ([]models.AuthorOverview, error) {
	out := []models.AuthorOverview{}
	if len(ids) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	rows, err := conn.QueryContext(ctx,
		"SELECT id, display_name, login FROM authors WHERE id IN ("+strings.Join(placeholders, ",")+")",
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byID := make(map[int64]models.AuthorOverview, len(ids))
	for rows.Next() {
		var author models.AuthorOverview
		var displayName, login sql.NullString
		if err := rows.Scan(&author.ID, &displayName, &login); err != nil {
			return nil, err
		}
		author.DisplayName = displayName.String
		if login.Valid && strings.TrimSpace(login.String) != "" {
			author.Slug = normalizeSlug(login.String)
		} else {
			author.Slug = normalizeSlug(author.DisplayName)
		}
		byID[author.ID] = author
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		author, ok := byID[id]
		if !ok || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, author)
	}
	return out, nil
}

// ArticlePreviewBase is what a preview of an existing article inherits from
// its stored row rather than from the editor: the URL slug and the date the
// byline shows.
type ArticlePreviewBase struct {
	Slug        string
	PublishedAt *time.Time
}

// LoadArticlePreviewBase reads the stored slug and publish date of an article.
func LoadArticlePreviewBase(ctx context.Context, conn *sql.DB, articleID int64) (ArticlePreviewBase, bool, error) {
	var slug sql.NullString
	var pubDate sql.NullTime
	err := conn.QueryRowContext(ctx, "SELECT slug, pub_date FROM articles WHERE id = ?", articleID).Scan(&slug, &pubDate)
	if errors.Is(err, sql.ErrNoRows) {
		return ArticlePreviewBase{}, false, nil
	}
	if err != nil {
		return ArticlePreviewBase{}, false, err
	}
	base := ArticlePreviewBase{Slug: slug.String}
	if pubDate.Valid {
		t := pubDate.Time
		base.PublishedAt = &t
	}
	return base, true, nil
}
