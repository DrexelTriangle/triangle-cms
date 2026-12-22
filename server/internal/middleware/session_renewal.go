package middleware

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"

	"server/internal/auth"
	db "server/internal/database"
)

const (
	// sessionRenewalTimeout covers a whole renewal, including waiting for the
	// other slot to finish one.
	sessionRenewalTimeout = 30 * time.Second
	// tokenRefreshTimeout bounds the identity provider call inside it. It is
	// shorter so that an answer arriving at the last moment can still be stored.
	tokenRefreshTimeout = 10 * time.Second
)

// errSessionRejected means the session cannot be renewed and has been deleted.
// Any other renewal error leaves the session in place.
var errSessionRejected = errors.New("session rejected")

// sessionRenewals makes parallel requests in this process share one renewal,
// so they do not each hold a pooled connection while waiting for the row lock.
var sessionRenewals singleflight.Group

// renewSession renews an expired session, or finds that another request
// already has. The renewal outlives the request that started it: others may be
// waiting on it, and a provider that rotates refresh tokens has already spent
// the old one by the time a cancelled request would give up.
func renewSession(ctx context.Context, conn *sql.DB, cfg auth.OIDCConfig, sessionID string) error {
	_, err, _ := sessionRenewals.Do(sessionID, func() (any, error) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionRenewalTimeout)
		defer cancel()
		return nil, renewSessionLocked(ctx, conn, cfg, sessionID)
	})
	return err
}

// renewSessionLocked holds the session's row lock from reading the refresh
// token until the outcome is stored. The lock is what covers the other
// blue/green slot, which is a separate process.
//
// Deleting only if the rejected token is still the stored one is not enough: a
// provider that accepts each token once can reject the second request before
// the first has stored its replacement, and the old token is still there.
func renewSessionLocked(ctx context.Context, conn *sql.DB, cfg auth.OIDCConfig, sessionID string) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	session, err := db.LockSession(ctx, tx, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: no longer exists", errSessionRejected)
	}
	if err != nil {
		return err
	}
	if time.Now().Before(session.ExpiresAt) {
		return nil
	}

	refreshCtx, cancel := context.WithTimeout(ctx, tokenRefreshTimeout)
	defer cancel()
	tokens, err := auth.RefreshTokens(refreshCtx, cfg, session.RefreshToken)
	if err != nil {
		// A timeout says nothing about the token.
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return err
		}
		if deleteErr := db.DeleteSession(ctx, tx, session.ID); deleteErr != nil {
			return errors.Join(err, deleteErr)
		}
		if commitErr := tx.Commit(); commitErr != nil {
			return errors.Join(err, commitErr)
		}
		return fmt.Errorf("%w: %w", errSessionRejected, err)
	}

	refreshToken := strings.TrimSpace(tokens.RefreshToken)
	if refreshToken == "" {
		refreshToken = session.RefreshToken
	}
	if err := db.UpdateSessionTokens(ctx, tx, session.ID, tokens.AccessToken, refreshToken, time.Now().Add(auth.SessionTTL())); err != nil {
		return err
	}
	return tx.Commit()
}
