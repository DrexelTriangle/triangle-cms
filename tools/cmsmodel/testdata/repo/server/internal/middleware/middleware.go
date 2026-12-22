package middleware

import "net/http"

func RequireAdmin(next http.Handler) http.Handler { return next }
