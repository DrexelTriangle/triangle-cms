package database

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

// These tests need a real MariaDB: the poll code leans on server-side behaviour
// (ON DELETE CASCADE, multi-table UPDATE ... JOIN, unique constraints) that a
// mock would not reproduce. They skip unless CMS_TEST_DSN is set, so CI without a
// database stays green.
//
//	CMS_TEST_DSN='root:pw@tcp(127.0.0.1:3306)/poll_test?parseTime=true&multiStatements=true' go test ./internal/database/ -run Poll -v
func pollTestDB(t *testing.T) *sql.DB {
	t.Helper()

	dsn := os.Getenv("CMS_TEST_DSN")
	if dsn == "" {
		t.Skip("CMS_TEST_DSN not set; skipping poll database integration test")
	}

	conn, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	if err := conn.Ping(); err != nil {
		t.Fatalf("ping test database: %v", err)
	}

	ctx := context.Background()
	// Drop children before parents; the FK on cms_poll_options blocks the reverse.
	for _, stmt := range []string{
		"DROP TABLE IF EXISTS " + PollOptionsTableName,
		"DROP TABLE IF EXISTS " + PollsTableName,
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("reset schema (%s): %v", stmt, err)
		}
	}

	if err := EnsurePollsSchema(ctx, conn); err != nil {
		t.Fatalf("ensure poll schema: %v", err)
	}

	t.Cleanup(func() { conn.Close() })
	return conn
}

func TestPollOnlyOneRunningAtATime(t *testing.T) {
	conn := pollTestDB(t)
	ctx := context.Background()

	first, err := CreatePoll(ctx, conn, "First", PollStatusActive, nil, nil, []string{"a", "b"})
	if err != nil {
		t.Fatalf("create first poll: %v", err)
	}
	second, err := CreatePoll(ctx, conn, "Second", PollStatusActive, nil, nil, []string{"c", "d"})
	if err != nil {
		t.Fatalf("create second poll: %v", err)
	}

	active, err := GetActivePoll(ctx, conn)
	if err != nil {
		t.Fatalf("get active: %v", err)
	}
	if active.ID != second {
		t.Fatalf("active poll = %d, want the newly created %d", active.ID, second)
	}

	// The displaced poll must be closed, not deleted: its results are the archive.
	older, err := GetPollByID(ctx, conn, first)
	if err != nil {
		t.Fatalf("get first poll: %v", err)
	}
	if older.Status != PollStatusClosed {
		t.Fatalf("displaced poll status = %q, want %q", older.Status, PollStatusClosed)
	}

	// Promoting the older one back must likewise close the newer one.
	status := PollStatusActive
	if err := UpdatePoll(ctx, conn, first, nil, &status, nil, nil, false, false); err != nil {
		t.Fatalf("reactivate first poll: %v", err)
	}
	var activeCount int64
	if err := conn.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM "+PollsTableName+" WHERE status = ?", PollStatusActive).Scan(&activeCount); err != nil {
		t.Fatalf("count active: %v", err)
	}
	if activeCount != 1 {
		t.Fatalf("active polls = %d, want 1", activeCount)
	}
}

// Queuing a poll behind a future start date is the whole point of having start
// dates: it must not disturb whatever is running, and it must take over by
// itself when its time comes.
func TestPollScheduledPollWaitsForItsStartDate(t *testing.T) {
	conn := pollTestDB(t)
	ctx := context.Background()

	// Dated explicitly rather than left NULL so the two polls sit on a realistic
	// timeline: one that has been up for a week, one queued for next week.
	lastWeek := time.Now().Add(-7 * 24 * time.Hour)
	running, err := CreatePoll(ctx, conn, "Running now", PollStatusActive, &lastWeek, nil, []string{"a", "b"})
	if err != nil {
		t.Fatalf("create running poll: %v", err)
	}

	nextWeek := time.Now().Add(7 * 24 * time.Hour)
	queued, err := CreatePoll(ctx, conn, "Next week", PollStatusActive, &nextWeek, nil, []string{"c", "d"})
	if err != nil {
		t.Fatalf("create scheduled poll: %v", err)
	}

	live, err := GetActivePoll(ctx, conn)
	if err != nil {
		t.Fatalf("get live poll: %v", err)
	}
	if live.ID != running {
		t.Fatalf("live poll = %d, want the already-running %d", live.ID, running)
	}

	stillRunning, err := GetPollByID(ctx, conn, running)
	if err != nil {
		t.Fatalf("get running poll: %v", err)
	}
	if stillRunning.Status != PollStatusActive {
		t.Fatalf("running poll status = %q, want %q; scheduling closed it", stillRunning.Status, PollStatusActive)
	}

	scheduled, err := GetPollByID(ctx, conn, queued)
	if err != nil {
		t.Fatalf("get scheduled poll: %v", err)
	}
	if got := scheduled.State(time.Now(), running); got != PollStateScheduled {
		t.Fatalf("scheduled poll state = %q, want %q", got, PollStateScheduled)
	}
	if scheduled.AcceptsVotes(time.Now()) {
		t.Fatalf("scheduled poll accepts votes before its start date")
	}

	// Simulate the start date arriving. Nothing sweeps polls, so the takeover
	// has to fall out of the read path on its own.
	if _, err := conn.ExecContext(ctx,
		"UPDATE "+PollsTableName+" SET starts_at = ? WHERE id = ?",
		time.Now().Add(-time.Minute), queued); err != nil {
		t.Fatalf("advance start date: %v", err)
	}

	live, err = GetActivePoll(ctx, conn)
	if err != nil {
		t.Fatalf("get live poll after start: %v", err)
	}
	if live.ID != queued {
		t.Fatalf("live poll = %d, want the newly started %d", live.ID, queued)
	}
	if got := stillRunning.State(time.Now(), queued); got != PollStateSuperseded {
		t.Fatalf("displaced poll state = %q, want %q", got, PollStateSuperseded)
	}

	// And when the poll that took over ends, the one it displaced must stay
	// displaced rather than popping back onto the site.
	if _, err := conn.ExecContext(ctx,
		"UPDATE "+PollsTableName+" SET ends_at = ? WHERE id = ?",
		time.Now().Add(-time.Second), queued); err != nil {
		t.Fatalf("expire taken-over poll: %v", err)
	}
	if _, err := GetActivePoll(ctx, conn); err != ErrNoActivePoll {
		t.Fatalf("live poll after the queue drained = %v, want ErrNoActivePoll", err)
	}
}

func TestPollVoting(t *testing.T) {
	conn := pollTestDB(t)
	ctx := context.Background()

	id, err := CreatePoll(ctx, conn, "Favourite food truck?", PollStatusActive, nil, nil, []string{"Pete's", "Other"})
	if err != nil {
		t.Fatalf("create poll: %v", err)
	}

	poll, err := VoteOnActivePoll(ctx, conn, "Pete's")
	if err != nil {
		t.Fatalf("vote: %v", err)
	}
	if poll.TotalVotes() != 1 {
		t.Fatalf("total votes = %d, want 1", poll.TotalVotes())
	}

	// An option that exists on no poll must not be silently accepted.
	if _, err := VoteOnActivePoll(ctx, conn, "Nonexistent"); err != sql.ErrNoRows {
		t.Fatalf("vote for unknown option err = %v, want sql.ErrNoRows", err)
	}

	// A closed poll must reject votes even though it still has options.
	closed := PollStatusClosed
	if err := UpdatePoll(ctx, conn, id, nil, &closed, nil, nil, false, false); err != nil {
		t.Fatalf("close poll: %v", err)
	}
	if _, err := VoteOnActivePoll(ctx, conn, "Pete's"); err != ErrNoActivePoll {
		t.Fatalf("vote on closed poll err = %v, want ErrNoActivePoll", err)
	}
}

func TestPollExpiredWindowRejectsVotes(t *testing.T) {
	conn := pollTestDB(t)
	ctx := context.Background()

	// Active status but an end date in the past: the window check is what must
	// stop the vote, since nothing sweeps expired polls into "closed". The poll
	// drops off the site entirely, so the vote fails on there being nothing to
	// vote on rather than on the poll itself being shut.
	start := time.Now().Add(-48 * time.Hour)
	end := time.Now().Add(-24 * time.Hour)
	id, err := CreatePoll(ctx, conn, "Expired", PollStatusActive, &start, &end, []string{"yes", "no"})
	if err != nil {
		t.Fatalf("create expired poll: %v", err)
	}

	if _, err := VoteOnActivePoll(ctx, conn, "yes"); err != ErrNoActivePoll {
		t.Fatalf("vote on expired poll err = %v, want ErrNoActivePoll", err)
	}

	expired, err := GetPollByID(ctx, conn, id)
	if err != nil {
		t.Fatalf("get expired poll: %v", err)
	}
	if expired.AcceptsVotes(time.Now()) {
		t.Fatalf("expired poll still accepts votes")
	}
	if got := expired.State(time.Now(), 0); got != PollStateEnded {
		t.Fatalf("expired poll state = %q, want %q", got, PollStateEnded)
	}
}

func TestPollListExcludesDrafts(t *testing.T) {
	conn := pollTestDB(t)
	ctx := context.Background()

	if _, err := CreatePoll(ctx, conn, "Published", PollStatusClosed, nil, nil, []string{"a"}); err != nil {
		t.Fatalf("create published poll: %v", err)
	}
	if _, err := CreatePoll(ctx, conn, "Unpublished", PollStatusDraft, nil, nil, []string{"b"}); err != nil {
		t.Fatalf("create draft poll: %v", err)
	}

	public, err := ListPolls(ctx, conn, false, 50, 0)
	if err != nil {
		t.Fatalf("list public polls: %v", err)
	}
	if len(public) != 1 || public[0].Question != "Published" {
		t.Fatalf("public archive = %+v, want only the published poll", public)
	}

	all, err := ListPolls(ctx, conn, true, 50, 0)
	if err != nil {
		t.Fatalf("list all polls: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("editor listing = %d polls, want 2", len(all))
	}
}

func TestPollDeleteCascadesOptions(t *testing.T) {
	conn := pollTestDB(t)
	ctx := context.Background()

	id, err := CreatePoll(ctx, conn, "Doomed", PollStatusClosed, nil, nil, []string{"a", "b", "c"})
	if err != nil {
		t.Fatalf("create poll: %v", err)
	}
	if err := DeletePoll(ctx, conn, id); err != nil {
		t.Fatalf("delete poll: %v", err)
	}

	var orphans int64
	if err := conn.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM "+PollOptionsTableName+" WHERE poll_id = ?", id).Scan(&orphans); err != nil {
		t.Fatalf("count orphaned options: %v", err)
	}
	if orphans != 0 {
		t.Fatalf("orphaned options = %d, want 0", orphans)
	}
}
