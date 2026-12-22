package example

import (
	"database/sql"
	"net/http"
	"strconv"
)

var sortColumns = map[string]string{"date": "published_at", "title": "title"}

func bad(db *sql.DB, r *http.Request) {
	order := r.URL.Query().Get("order")
	// ruleid: triangle-sql-from-request-input
	db.QueryContext(r.Context(), "SELECT id FROM articles ORDER BY "+order)

	slug := r.PathValue("slug")
	q := "SELECT id FROM articles WHERE slug = '" + slug + "'"
	// ruleid: triangle-sql-from-request-input
	db.Query(q)
}

func good(db *sql.DB, r *http.Request) {
	slug := r.PathValue("slug")
	// ok: triangle-sql-from-request-input
	db.QueryContext(r.Context(), "SELECT id FROM articles WHERE slug = ?", slug)

	id, _ := strconv.Atoi(r.URL.Query().Get("id"))
	// ok: triangle-sql-from-request-input
	db.Exec("DELETE FROM articles WHERE id = ?", id)

	col, ok := sortColumns[r.URL.Query().Get("sort")]
	if !ok {
		col = "published_at"
	}
	_ = col
	// ok: triangle-sql-from-request-input
	db.QueryContext(r.Context(), "SELECT id FROM articles ORDER BY published_at")
}
