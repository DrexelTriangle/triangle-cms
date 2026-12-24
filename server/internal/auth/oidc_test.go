package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Too short breaks every login; too long is the hang this exists to stop.
func TestTokenClientTimeoutIsReasonable(t *testing.T) {
	if got := tokenClient.Timeout; got < 2*time.Second || got > 30*time.Second {
		t.Fatalf("token client timeout = %v, want between 2s and 30s", got)
	}
}

// Temporary network errors are not timeouts. Rejecting them here keeps
// IsTimeout from being widened to net.Error.Temporary by accident.
type temporaryError struct{}

func (temporaryError) Error() string   { return "temporary" }
func (temporaryError) Timeout() bool   { return false }
func (temporaryError) Temporary() bool { return true }

func TestIsTimeoutIgnoresOtherNetworkErrors(t *testing.T) {
	if IsTimeout(temporaryError{}) {
		t.Fatal("a temporary, non-timeout error was reported as a timeout")
	}
}

func shortenTokenTimeout(t *testing.T) {
	t.Helper()
	old := tokenClient
	tokenClient = &http.Client{Timeout: 50 * time.Millisecond}
	t.Cleanup(func() { tokenClient = old })
}

// A provider can stall before it answers or halfway through the body; both must
// end the request, and both must read as a timeout rather than a rejection.
func TestTokenRequestGivesUpOnAHungProvider(t *testing.T) {
	for name, beforeHang := range map[string]func(http.ResponseWriter){
		"no response": func(http.ResponseWriter) {},
		"partial body": func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(`{"access_token":"a`))
			w.(http.Flusher).Flush()
		},
	} {
		t.Run(name, func(t *testing.T) {
			shortenTokenTimeout(t)
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				beforeHang(w)
				<-release
			}))
			defer srv.Close()
			defer close(release)

			// Backstop, so a missing client timeout fails instead of hanging.
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			defer time.AfterFunc(5*time.Second, cancel).Stop()

			_, err := RefreshTokens(ctx, OIDCConfig{TokenURL: srv.URL}, "refresh")
			if err == nil || !IsTimeout(err) {
				t.Fatalf("err = %v, want a timeout", err)
			}
		})
	}
}

func TestTokenRequestRejectionIsNotATimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
	}))
	defer srv.Close()
	_, err := RefreshTokens(context.Background(), OIDCConfig{TokenURL: srv.URL}, "refresh")
	if err == nil || IsTimeout(err) {
		t.Fatalf("err = %v, want a non-timeout error", err)
	}
}

func TestTokenRequestReturnsTheTokens(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.FormValue("refresh_token"); got != "old" {
			t.Errorf("refresh_token = %q, want old", got)
		}
		_, _ = w.Write([]byte(`{"access_token":"a","refresh_token":"new","id_token":"i","expires_in":60}`))
	}))
	defer srv.Close()
	got, err := RefreshTokens(context.Background(), OIDCConfig{TokenURL: srv.URL}, "old")
	want := TokenResponse{AccessToken: "a", RefreshToken: "new", IDToken: "i", ExpiresIn: 60}
	if err != nil || got != want {
		t.Fatalf("got %+v, %v; want %+v", got, err, want)
	}
}
