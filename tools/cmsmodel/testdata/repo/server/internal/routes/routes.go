package routes

import (
	"database/sql"
	"net/http"

	"server/internal/handlers"
	"server/internal/middleware"
)

func Register(mux *http.ServeMux, conn *sql.DB) {
	mux.Handle("GET /read", handlers.Read(conn))
	mux.Handle("POST /in-tx", middleware.RequireAdmin(handlers.WriteInTx(conn)))
	mux.Handle("POST /mixed", handlers.WriteMixed(conn))
	mux.Handle("POST /no-tx", handlers.WriteNoTx(conn))
	mux.Handle("POST /ddl", handlers.ChangeSchema(conn))
}
