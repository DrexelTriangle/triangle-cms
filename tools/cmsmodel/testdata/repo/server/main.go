// Package main is a stand-in for the CMS server: one route or job per thing the
// contract has to tell apart.
package main

import (
	"database/sql"
	"net/http"

	"server/internal/database"
	"server/internal/routes"
)

func main() {
	run(nil)
}

func run(conn *sql.DB) {
	routes.Register(http.NewServeMux(), conn)
	go database.Sweep(conn)
	go database.Idle()
}
