package example

import (
	"context"
	"log/slog"
)

func bad(ctx context.Context, logger *slog.Logger, tok, key, sid string) {
	// ruleid: triangle-slog-secret-attribute
	slog.Info("exchanged code", "access_token", tok)

	// ruleid: triangle-slog-secret-attribute
	slog.Warn("akismet call failed", "status", 500, "api_key", key)

	// ruleid: triangle-slog-secret-attribute
	slog.ErrorContext(ctx, "session lookup failed", "session_id", sid)

	// ruleid: triangle-slog-secret-attribute
	logger.Info("slack webhook", "webhook_url", key)

	// ruleid: triangle-slog-secret-attribute
	slog.Info("login", slog.String("password", key))

	// ruleid: triangle-slog-secret-attribute
	logger.With("refresh_token", tok).Info("refreshed")

	// ruleid: triangle-slog-secret-attribute
	logger.InfoContext(ctx, "login", slog.Any("client_secret", key))
}

func good(ctx context.Context, logger *slog.Logger, tok string) {
	// ok: triangle-slog-secret-attribute
	slog.Info("exchanged code", "has_token", tok != "")

	// ok: triangle-slog-secret-attribute
	slog.Warn("token exchange failed", "status", 401)

	// ok: triangle-slog-secret-attribute
	logger.InfoContext(ctx, "token refreshed", "user_id", 7)

	// ok: triangle-slog-secret-attribute
	slog.Info("tokens counted", "token_count", 3)

	// ok: triangle-slog-secret-attribute
	logger.With("session_fp", "a1b2c3").Warn("deleting session")
}
