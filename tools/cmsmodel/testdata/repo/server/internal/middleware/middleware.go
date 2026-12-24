package middleware

import (
	"database/sql"
	"net/http"
)

var conn *sql.DB

func RequireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn.Exec("UPDATE sessions SET seen = 1")
		next.ServeHTTP(w, r)
	})
}
