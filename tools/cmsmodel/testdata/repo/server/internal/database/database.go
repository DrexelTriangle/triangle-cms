package database

import "database/sql"

type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// InsertInto takes the table name from its caller, like crud.go's Insert.
func InsertInto(conn execer, table string) {
	conn.Exec("INSERT INTO `" + table + "` (id) VALUES (1)")
}

func Rename(conn execer) {
	conn.Exec("UPDATE authors SET name = 'x'")
}

func InTx(conn *sql.DB, fn func(tx *sql.Tx)) {
	tx, _ := conn.Begin()
	fn(tx)
	tx.Commit()
}

func AddColumn(conn *sql.DB) {
	conn.Exec("ALTER TABLE articles ADD COLUMN extra INT")
}

func Sweep(conn *sql.DB) {
	conn.Exec("DELETE FROM sessions")
}

func Idle() {}

func Unused() {}
