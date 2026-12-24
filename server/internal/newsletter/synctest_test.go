package newsletter

// Deterministic tests of the worker's outer loop in a testing/synctest bubble:
// fake time, production interval. Everything past the first query (the send
// loop's pacing, transient-failure backoff, cancellation mid-issue) runs on a
// real *sql.DB against MariaDB row locks, so it stays with the CMS_TEST_DSN
// integration tests; here the database is a connector that refuses every
// connection, which is enough to pin when the worker ticks and when it may
// touch the database at all.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"server/internal/mailer"
)

// stDownDB counts connection attempts, each refused, by fake time.
type stDownDB struct {
	start time.Time
	mu    sync.Mutex
	at    []time.Duration
}

func (d *stDownDB) Connect(context.Context) (driver.Conn, error) {
	d.mu.Lock()
	d.at = append(d.at, time.Since(d.start))
	d.mu.Unlock()
	return nil, errors.New("database down")
}

func (d *stDownDB) Driver() driver.Driver { return nil }

func (d *stDownDB) attempts() []time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.at)
}

// stLog records log messages with their fake time.
type stLog struct {
	start time.Time
	mu    sync.Mutex
	msgs  []string
}

func (l *stLog) Enabled(context.Context, slog.Level) bool { return true }
func (l *stLog) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *stLog) WithGroup(string) slog.Handler            { return l }
func (l *stLog) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.msgs = append(l.msgs, time.Since(l.start).String()+" "+r.Message)
	return nil
}

func (l *stLog) has(msg string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, m := range l.msgs {
		if strings.Contains(m, msg) {
			out = append(out, m)
		}
	}
	return out
}

type nopSender struct{}

func (nopSender) Send(context.Context, *mailer.Message) error { return nil }

func secs(ds ...int) []time.Duration {
	out := make([]time.Duration, len(ds))
	for i, d := range ds {
		out[i] = time.Duration(d) * time.Second
	}
	return out
}

// The worker asks whether it may send at 0s and on every 15s tick, touches the
// database only while live, logs each standby/live change once rather than per
// tick, keeps its cadence through a failing database, and returns the instant
// its context ends.
func TestSynctestWorkerTickCadenceAndSlotGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		dbDown := &stDownDB{start: start}
		conn := sql.OpenDB(dbDown)
		defer conn.Close()
		logs := &stLog{start: start}

		var mu sync.Mutex
		var asked []time.Duration
		w := &Worker{
			Conn:     conn,
			Composer: &mailer.Newsletter{},
			Sender:   nopSender{},
			Interval: DefaultInterval,
			Owner:    "test",
			Logger:   slog.New(logs),
			Active: func() (bool, error) {
				at := time.Since(start)
				mu.Lock()
				asked = append(asked, at)
				mu.Unlock()
				return at >= 30*time.Second, nil // this slot goes live at 30s
			},
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan time.Duration)
		go func() {
			w.Run(ctx)
			done <- time.Since(start)
		}()

		time.Sleep(50 * time.Second)
		cancel()
		if got := <-done; got != 50*time.Second {
			t.Errorf("Run returned at %v, want 50s", got)
		}

		mu.Lock()
		defer mu.Unlock()
		if want := secs(0, 15, 30, 45); !slices.Equal(asked, want) {
			t.Errorf("Active asked at %v, want %v", asked, want)
		}
		for _, at := range dbDown.attempts() {
			if at != 30*time.Second && at != 45*time.Second {
				t.Errorf("database touched at %v, while standing by or between ticks", at)
			}
		}
		if len(dbDown.attempts()) == 0 {
			t.Error("live worker never queried the database")
		}
		if got := logs.has("standing by"); len(got) != 1 || got[0] != "0s newsletter sender standing by: this is not the live slot" {
			t.Errorf("standby logs %v, want one at 0s", got)
		}
		if got := logs.has("sender active"); len(got) != 1 || got[0] != "30s newsletter sender active: this is the live slot" {
			t.Errorf("active logs %v, want one at 30s", got)
		}
		if got := logs.has("tick failed"); len(got) != 2 {
			t.Errorf("tick failures logged %v, want at 30s and 45s", got)
		}
	})
}
