package handlers

import (
	"database/sql"
	"net/http"

	"server/internal/cdnpurge"
	"server/internal/database"
)

var purger = &cdnpurge.Purger{}

func Read(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		conn.QueryRow("SELECT id FROM articles")
	}
}

// Both writes go through an interface, and the table name through a parameter.
func WriteInTx(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		database.InTx(conn, func(tx *sql.Tx) {
			database.InsertInto(tx, "articles")
			database.Rename(tx)
		})
		purger.Enqueue("/")
	}
}

// One write escapes the transaction it is written inside.
func WriteMixed(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		database.InTx(conn, func(tx *sql.Tx) {
			database.InsertInto(tx, "articles")
			database.Rename(conn)
		})
	}
}

func WriteNoTx(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		database.InsertInto(conn, "articles")
		database.Rename(conn)
	}
}

func ChangeSchema(conn *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		database.AddColumn(conn)
	}
}
