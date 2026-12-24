package newsletter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/mail"
	"net/textproto"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"

	db "server/internal/database"
	"server/internal/mailer"
	"server/internal/models"
)

// The worker's guarantees (one sender per issue, nothing sent twice) rest on
// row locks and leases, which only a real MariaDB exercises. Skips unless
// CMS_TEST_DSN is set; run with -p 1, other packages share these tables.
//
//	CMS_TEST_DSN='user:pw@tcp(127.0.0.1:3306)/tax_test?parseTime=true&multiStatements=true' go test ./internal/newsletter/ -v
func workerTestDB(t *testing.T) *sql.DB {
	t.Helper()

	dsn := os.Getenv("CMS_TEST_DSN")
	if dsn == "" {
		t.Skip("CMS_TEST_DSN not set; skipping newsletter worker integration test")
	}
	conn, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	if err := conn.Ping(); err != nil {
		t.Fatalf("ping test database: %v", err)
	}
	t.Cleanup(func() { conn.Close() })

	ctx := context.Background()
	for _, table := range []string{"newsletter_delivery_links", "newsletter_deliveries", "newsletter_links", "newsletter_subscriber_lists", "newsletter_subscribers", "newsletter_lists", "newsletters"} {
		if _, err := conn.ExecContext(ctx, "DROP TABLE IF EXISTS "+table); err != nil {
			t.Fatalf("drop %s: %v", table, err)
		}
	}
	if err := db.EnsureNewsletterTables(ctx, conn); err != nil {
		t.Fatalf("ensure newsletter tables: %v", err)
	}
	return conn
}

func addSubscriber(t *testing.T, conn *sql.DB, email, status string) int64 {
	t.Helper()
	token, err := db.NewSubscriberToken()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	res, err := conn.Exec(`
		INSERT INTO newsletter_subscribers (email, status, token, subscribed_at, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)
	`, email, status, token, now, now, now)
	if err != nil {
		t.Fatalf("insert subscriber: %v", err)
	}
	id, _ := res.LastInsertId()
	return id
}

// scheduleIssue adds an issue already due by ago.
func scheduleIssue(t *testing.T, conn *sql.DB, ago time.Duration) int64 {
	t.Helper()
	issue, err := db.InsertNewsletter(context.Background(), conn, models.NewsletterInput{
		Subject:   "To The Point",
		EmailHTML: `<html><body><a href="https://www.thetriangle.org/news">News</a> <a href="{{unsubscribe_url}}">Unsubscribe</a></body></html>`,
	}, "test")
	if err != nil {
		t.Fatalf("insert newsletter: %v", err)
	}
	if _, err := conn.Exec("UPDATE newsletters SET status = ?, scheduled_for = ? WHERE id = ?",
		models.NewsletterStatusScheduled, time.Now().UTC().Add(-ago), issue.ID); err != nil {
		t.Fatalf("schedule newsletter: %v", err)
	}
	return issue.ID
}

type fakeSender struct {
	mu    sync.Mutex
	sent  []*mailer.Message
	delay time.Duration
	// fail, when set, decides each send's error by recipient.
	fail func(to string) error
}

func (s *fakeSender) Send(_ context.Context, m *mailer.Message) error {
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		if err := s.fail(m.To.Address); err != nil {
			return err
		}
	}
	s.sent = append(s.sent, m)
	return nil
}

func (s *fakeSender) recipients() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	got := map[string]int{}
	for _, m := range s.sent {
		got[m.To.Address]++
	}
	return got
}

func newWorker(conn *sql.DB, sender mailer.Sender, owner string) *Worker {
	return &Worker{
		Conn:     conn,
		Composer: &mailer.Newsletter{From: &mail.Address{Address: "notify@thetriangle.org"}, PublicURL: "https://cms.example.org"},
		Sender:   sender,
		Rate:     1000,
		Owner:    owner,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func issueState(t *testing.T, conn *sql.DB, id int64) (status string, recipients int) {
	t.Helper()
	if err := conn.QueryRow("SELECT status, recipient_count FROM newsletters WHERE id = ?", id).Scan(&status, &recipients); err != nil {
		t.Fatalf("read newsletter: %v", err)
	}
	return status, recipients
}

func deliveryStatuses(t *testing.T, conn *sql.DB, id int64) map[string]string {
	t.Helper()
	rows, err := conn.Query(`
		SELECT s.email, d.status FROM newsletter_deliveries d JOIN newsletter_subscribers s ON s.id = d.subscriber_id
		WHERE d.newsletter_id = ? AND d.is_test = 0
	`, id)
	if err != nil {
		t.Fatalf("read deliveries: %v", err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var email, status string
		if err := rows.Scan(&email, &status); err != nil {
			t.Fatal(err)
		}
		got[email] = status
	}
	return got
}

func TestWorker_SendsADueIssueToEveryConfirmedSubscriber(t *testing.T) {
	conn := workerTestDB(t)
	for i := range 3 {
		addSubscriber(t, conn, fmt.Sprintf("reader%d@example.org", i), models.SubscriberStatusConfirmed)
	}
	addSubscriber(t, conn, "gone@example.org", models.SubscriberStatusUnsubscribed)
	future := scheduleIssue(t, conn, -time.Hour)
	id := scheduleIssue(t, conn, time.Minute)

	sender := &fakeSender{}
	if err := newWorker(conn, sender, "a").Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}

	got := sender.recipients()
	if len(got) != 3 || got["gone@example.org"] != 0 {
		t.Fatalf("expected one copy each to the 3 confirmed readers, got %v", got)
	}
	for addr, n := range got {
		if n != 1 {
			t.Fatalf("%s got %d copies", addr, n)
		}
	}
	unsubscribes := map[string]bool{}
	for _, m := range sender.sent {
		if m.Subject != "To The Point" || unsubscribes[m.UnsubscribeURL] {
			t.Fatalf("expected the real subject and a personal unsubscribe link, got %q %q", m.Subject, m.UnsubscribeURL)
		}
		unsubscribes[m.UnsubscribeURL] = true
	}
	if status, recipients := issueState(t, conn, id); status != models.NewsletterStatusSent || recipients != 3 {
		t.Fatalf("expected sent to 3, got %s to %d", status, recipients)
	}
	if status, _ := issueState(t, conn, future); status != models.NewsletterStatusScheduled {
		t.Fatalf("an issue scheduled for later must wait, got %s", status)
	}

	// Nothing more goes out on later ticks.
	if err := newWorker(conn, sender, "a").Tick(context.Background()); err != nil {
		t.Fatalf("second tick: %v", err)
	}
	if len(sender.sent) != 3 {
		t.Fatalf("a sent issue was sent again: %d messages", len(sender.sent))
	}
}

// An issue this code sends is fully tracked: its copies' unsubscribe links
// name the delivery, and the campaign says its detailed numbers are complete.
func TestWorker_SendsWithDetailedTracking(t *testing.T) {
	conn := workerTestDB(t)
	for i := range 2 {
		addSubscriber(t, conn, fmt.Sprintf("reader%d@example.org", i), models.SubscriberStatusConfirmed)
	}
	id := scheduleIssue(t, conn, time.Minute)
	sender := &fakeSender{}
	if err := newWorker(conn, sender, "a").Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}

	rows, err := conn.Query("SELECT token, tracking_version FROM newsletter_deliveries WHERE newsletter_id = ? AND is_test = 0", id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	tokens := map[string]bool{}
	for rows.Next() {
		var token string
		var version int
		if err := rows.Scan(&token, &version); err != nil {
			t.Fatal(err)
		}
		if version != db.NewsletterTrackingVersion {
			t.Errorf("delivery %s sent at tracking version %d", token, version)
		}
		tokens[token] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(sender.sent) != 2 {
		t.Fatalf("sent %d", len(sender.sent))
	}
	for _, m := range sender.sent {
		_, delivery, ok := strings.Cut(m.UnsubscribeURL, "&d=")
		if !ok || !tokens[delivery] || !strings.Contains(m.HTML, "&amp;d="+delivery) {
			t.Errorf("copy to %s: unsubscribe links don't name its delivery: %s", m.To.Address, m.UnsubscribeURL)
		}
	}

	stats, err := db.GetNewsletterCampaignStats(context.Background(), conn, id)
	if err != nil {
		t.Fatal(err)
	}
	if !stats.DetailedTracking || stats.Recipients.Sent != 2 || stats.Unsubscribes == nil || len(stats.Links) != 1 || stats.Links[0].UniqueClickers == nil {
		t.Fatalf("campaign stats: %+v links %+v", stats.NewsletterCampaignSummary, stats.Links)
	}
}

func TestWorker_TwoSlotsNeverSendTheSameCopy(t *testing.T) {
	conn := workerTestDB(t)
	for i := range 20 {
		addSubscriber(t, conn, fmt.Sprintf("reader%d@example.org", i), models.SubscriberStatusConfirmed)
	}
	id := scheduleIssue(t, conn, time.Minute)

	sender := &fakeSender{delay: 5 * time.Millisecond}
	var wg sync.WaitGroup
	for _, owner := range []string{"blue", "green"} {
		wg.Go(func() {
			w := newWorker(conn, sender, owner)
			for range 3 {
				if err := w.Tick(context.Background()); err != nil {
					t.Errorf("%s tick: %v", owner, err)
				}
			}
		})
	}
	wg.Wait()

	got := sender.recipients()
	if len(got) != 20 {
		t.Fatalf("expected all 20 readers, got %d", len(got))
	}
	for addr, n := range got {
		if n != 1 {
			t.Fatalf("%s got %d copies", addr, n)
		}
	}
	if status, recipients := issueState(t, conn, id); status != models.NewsletterStatusSent || recipients != 20 {
		t.Fatalf("expected sent to 20, got %s to %d", status, recipients)
	}
}

// Only the live slot sends, and a switch mid-issue hands the rest to the
// newly live slot without resending anything. On 2026-11-07 the idle slot,
// still on the previous release, sent a whole issue untracked.
func TestWorker_OnlyTheLiveSlotSends(t *testing.T) {
	conn := workerTestDB(t)
	for i := range 6 {
		addSubscriber(t, conn, fmt.Sprintf("reader%d@example.org", i), models.SubscriberStatusConfirmed)
	}
	id := scheduleIssue(t, conn, time.Minute)

	var mu sync.Mutex
	live := "green"
	gate := func(slot string) func() (bool, error) {
		return func() (bool, error) {
			mu.Lock()
			defer mu.Unlock()
			return live == slot, nil
		}
	}
	blueSender, greenSender := &fakeSender{}, &fakeSender{}
	blue := newWorker(conn, blueSender, "blue")
	blue.Active = gate("blue")
	green := newWorker(conn, greenSender, "green")
	green.Active = gate("green")

	// Blue is idle: it neither starts the issue nor sends from it.
	if err := blue.Tick(context.Background()); err != nil {
		t.Fatalf("blue tick: %v", err)
	}
	if status, _ := issueState(t, conn, id); status != models.NewsletterStatusScheduled || len(blueSender.sent) != 0 {
		t.Fatalf("the idle slot acted on the issue: %s, %d sent", status, len(blueSender.sent))
	}

	// Green sends two copies, then traffic moves to blue mid-issue.
	greenSender.fail = func(string) error {
		if len(greenSender.sent) == 2 {
			mu.Lock()
			live = "blue"
			mu.Unlock()
		}
		return nil
	}
	if err := green.Tick(context.Background()); err != nil {
		t.Fatalf("green tick: %v", err)
	}
	if n := len(greenSender.sent); n != 3 {
		t.Fatalf("green should stop after the copy in hand once it is no longer live, sent %d", n)
	}
	if err := blue.Tick(context.Background()); err != nil {
		t.Fatalf("blue tick after the switch: %v", err)
	}

	got := blueSender.recipients()
	for addr, n := range greenSender.recipients() {
		got[addr] += n
	}
	if len(got) != 6 {
		t.Fatalf("expected all 6 readers between the two slots, got %v", got)
	}
	for addr, n := range got {
		if n != 1 {
			t.Fatalf("%s got %d copies", addr, n)
		}
	}
	if status, recipients := issueState(t, conn, id); status != models.NewsletterStatusSent || recipients != 6 {
		t.Fatalf("expected sent to 6, got %s to %d", status, recipients)
	}
}

func TestWorker_PausesAtTheDailyCapAndResumes(t *testing.T) {
	conn := workerTestDB(t)
	for i := range 5 {
		addSubscriber(t, conn, fmt.Sprintf("reader%d@example.org", i), models.SubscriberStatusConfirmed)
	}
	id := scheduleIssue(t, conn, time.Minute)
	// A test copy sent earlier today counts against the mailbox too.
	deliveryID, _, err := db.CreateTestDelivery(context.Background(), conn, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.FinishDelivery(context.Background(), conn, deliveryID, true); err != nil {
		t.Fatal(err)
	}

	sender := &fakeSender{}
	w := newWorker(conn, sender, "a")
	w.DailyCap = 3
	if err := w.Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if len(sender.sent) != 2 {
		t.Fatalf("expected 2 sends under a cap of 3 with 1 test copy out, got %d", len(sender.sent))
	}
	if status, _ := issueState(t, conn, id); status != models.NewsletterStatusSending {
		t.Fatalf("a paused issue stays sending, got %s", status)
	}

	w.DailyCap = 100
	if err := w.Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if len(sender.recipients()) != 5 || len(sender.sent) != 5 {
		t.Fatalf("expected the other 3 after the cap lifted, got %v", sender.recipients())
	}
	if status, recipients := issueState(t, conn, id); status != models.NewsletterStatusSent || recipients != 5 {
		t.Fatalf("expected sent to 5, got %s to %d", status, recipients)
	}
}

func TestWorker_RetriesTransientFailuresAndGivesUpOnPermanentOnes(t *testing.T) {
	conn := workerTestDB(t)
	addSubscriber(t, conn, "ok@example.org", models.SubscriberStatusConfirmed)
	addSubscriber(t, conn, "flaky@example.org", models.SubscriberStatusConfirmed)
	addSubscriber(t, conn, "bad@example.org", models.SubscriberStatusConfirmed)
	id := scheduleIssue(t, conn, time.Minute)

	flaky := 0
	sender := &fakeSender{fail: func(to string) error {
		switch to {
		case "bad@example.org":
			return fmt.Errorf("smtp RCPT TO: %w", &textproto.Error{Code: 550, Msg: "no such user"})
		case "flaky@example.org":
			if flaky++; flaky == 1 {
				return errors.New("smtp dial: connection refused")
			}
		}
		return nil
	}}
	w := newWorker(conn, sender, "a")
	for range 3 {
		if err := w.Tick(context.Background()); err != nil {
			t.Fatalf("tick: %v", err)
		}
	}

	got := deliveryStatuses(t, conn, id)
	want := map[string]string{"ok@example.org": "sent", "flaky@example.org": "sent", "bad@example.org": "failed"}
	for addr, status := range want {
		if got[addr] != status {
			t.Fatalf("expected %v, got %v", want, got)
		}
	}
	if flaky != 2 {
		t.Fatalf("expected the flaky address to be tried twice, got %d", flaky)
	}
	if status, recipients := issueState(t, conn, id); status != models.NewsletterStatusSent || recipients != 2 {
		t.Fatalf("expected sent to 2 (the failure is not a recipient), got %s to %d", status, recipients)
	}
}

func TestWorker_NeverResendsACopyInterruptedMidSend(t *testing.T) {
	conn := workerTestDB(t)
	addSubscriber(t, conn, "first@example.org", models.SubscriberStatusConfirmed)
	addSubscriber(t, conn, "second@example.org", models.SubscriberStatusConfirmed)
	id := scheduleIssue(t, conn, time.Minute)
	ctx := context.Background()

	// A slot starts the issue, claims the first copy and dies with it in hand.
	if _, err := db.StartDueNewsletter(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := db.AcquireNewsletterSend(ctx, conn, "dead", time.Minute); err != nil || !ok {
		t.Fatalf("acquire: %v %v", ok, err)
	}
	if _, outcome, err := db.ClaimNewsletterDelivery(ctx, conn, id, "dead", time.Minute, 100); err != nil || outcome != db.DeliveryClaimed {
		t.Fatalf("claim: %v %v", outcome, err)
	}

	sender := &fakeSender{}
	survivor := newWorker(conn, sender, "alive")
	// The lease is still live: the other slot must keep its hands off.
	if err := survivor.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if len(sender.sent) != 0 {
		t.Fatalf("sent under another slot's live lease: %v", sender.recipients())
	}

	if _, err := conn.Exec("UPDATE newsletters SET send_lease_until = DATE_SUB(UTC_TIMESTAMP(), INTERVAL 1 SECOND) WHERE id = ?", id); err != nil {
		t.Fatal(err)
	}
	if err := survivor.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	got := sender.recipients()
	if len(got) != 1 || got["second@example.org"] != 1 {
		t.Fatalf("expected only the copy nobody had touched, got %v", got)
	}
	if statuses := deliveryStatuses(t, conn, id); statuses["first@example.org"] != "failed" {
		t.Fatalf("the interrupted copy should be failed, got %v", statuses)
	}
	if status, recipients := issueState(t, conn, id); status != models.NewsletterStatusSent || recipients != 1 {
		t.Fatalf("expected sent to 1, got %s to %d", status, recipients)
	}
}

// stallMidSend makes sender's first send outlast its lease: other runs in the
// meantime, and the send then fails with an error worth retrying.
func stallMidSend(t *testing.T, conn *sql.DB, sender *fakeSender, issueID int64, other func()) {
	t.Helper()
	stalled := false
	sender.fail = func(string) error {
		if stalled {
			return nil
		}
		stalled = true
		if _, err := conn.Exec("UPDATE newsletters SET send_lease_until = DATE_SUB(UTC_TIMESTAMP(), INTERVAL 1 SECOND) WHERE id = ?", issueID); err != nil {
			t.Error(err)
		}
		other()
		return errors.New("gmail send: 429 rateLimitExceeded")
	}
}

// A sender that outlives its lease must not put its copy back in the queue of
// an issue another slot has finished: nothing looks at that queue again, so
// the copy would wait for ever and never show as failed.
func TestWorker_ALateFailureNeverReopensAFinishedIssue(t *testing.T) {
	conn := workerTestDB(t)
	addSubscriber(t, conn, "first@example.org", models.SubscriberStatusConfirmed)
	addSubscriber(t, conn, "second@example.org", models.SubscriberStatusConfirmed)
	id := scheduleIssue(t, conn, time.Minute)
	ctx := context.Background()

	stalled, other := &fakeSender{}, &fakeSender{}
	stallMidSend(t, conn, stalled, id, func() {
		if err := newWorker(conn, other, "other").Tick(ctx); err != nil {
			t.Error(err)
		}
		if status, _ := issueState(t, conn, id); status != models.NewsletterStatusSent {
			t.Errorf("the other slot should have finished the issue, got %s", status)
		}
	})
	if err := newWorker(conn, stalled, "stalled").Tick(ctx); err != nil {
		t.Fatal(err)
	}

	got := deliveryStatuses(t, conn, id)
	if got["first@example.org"] != db.DeliveryStatusFailed || got["second@example.org"] != db.DeliveryStatusSent {
		t.Fatalf("expected the stalled copy failed and the other sent, got %v", got)
	}
	// The sender knows this copy never went, which says more than the
	// "may or may not have been delivered" the other slot left.
	var reason string
	if err := conn.QueryRow("SELECT error FROM newsletter_deliveries WHERE newsletter_id = ? AND status = ?", id, db.DeliveryStatusFailed).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reason, "rateLimitExceeded") {
		t.Errorf("expected the sender's own error, got %q", reason)
	}
}

// While the issue is still being sent, the same late failure is retried: the
// sender knows the copy did not go, so the reader should get it, once.
func TestWorker_ALateFailureIsRetriedWhileTheIssueIsStillSending(t *testing.T) {
	conn := workerTestDB(t)
	addSubscriber(t, conn, "first@example.org", models.SubscriberStatusConfirmed)
	addSubscriber(t, conn, "second@example.org", models.SubscriberStatusConfirmed)
	id := scheduleIssue(t, conn, time.Minute)
	ctx := context.Background()

	stalled, other := &fakeSender{}, &fakeSender{}
	stallMidSend(t, conn, stalled, id, func() {
		// The other slot takes the issue over but has not sent anything yet.
		if _, ok, err := db.AcquireNewsletterSend(ctx, conn, "other", time.Minute); err != nil || !ok {
			t.Errorf("take over: %v %v", ok, err)
		}
	})
	if err := newWorker(conn, stalled, "stalled").Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if err := newWorker(conn, other, "other").Tick(ctx); err != nil {
		t.Fatal(err)
	}

	if got := other.recipients(); len(stalled.sent) != 0 || got["first@example.org"] != 1 || got["second@example.org"] != 1 {
		t.Fatalf("expected one copy each from the other slot, got %v and %v", stalled.recipients(), got)
	}
	if status, recipients := issueState(t, conn, id); status != models.NewsletterStatusSent || recipients != 2 {
		t.Fatalf("expected sent to 2, got %s to %d", status, recipients)
	}
}

// A failure belongs to one claim. Recording it late must not touch a newer
// claim on the same copy, or the copy could be claimed again while the newer
// one is still going out.
func TestFinishNewsletterDelivery_IgnoresAnOlderClaim(t *testing.T) {
	conn := workerTestDB(t)
	addSubscriber(t, conn, "reader@example.org", models.SubscriberStatusConfirmed)
	id := scheduleIssue(t, conn, time.Minute)
	ctx := context.Background()
	if _, err := db.StartDueNewsletter(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := db.AcquireNewsletterSend(ctx, conn, "a", time.Minute); err != nil || !ok {
		t.Fatalf("acquire: %v %v", ok, err)
	}
	claim := func() db.ClaimedDelivery {
		t.Helper()
		d, outcome, err := db.ClaimNewsletterDelivery(ctx, conn, id, "a", time.Minute, 100)
		if err != nil || outcome != db.DeliveryClaimed {
			t.Fatalf("claim: %v %v", outcome, err)
		}
		return d
	}

	older := claim()
	if err := db.FinishNewsletterDelivery(ctx, conn, older, db.DeliveryDeferred, "busy"); err != nil {
		t.Fatal(err)
	}
	claim()
	for _, late := range []db.DeliveryResult{db.DeliveryDeferred, db.DeliveryRejected} {
		if err := db.FinishNewsletterDelivery(ctx, conn, older, late, "late"); err != nil {
			t.Fatal(err)
		}
		if got := deliveryStatuses(t, conn, id)["reader@example.org"]; got != db.DeliveryStatusSending {
			t.Errorf("an older claim's result %d moved the newer claim to %q", late, got)
		}
	}
}

func TestWorker_SkipsReadersWhoUnsubscribeMidSend(t *testing.T) {
	conn := workerTestDB(t)
	addSubscriber(t, conn, "stays@example.org", models.SubscriberStatusConfirmed)
	leaver := addSubscriber(t, conn, "leaves@example.org", models.SubscriberStatusConfirmed)
	erased := addSubscriber(t, conn, "erased@example.org", models.SubscriberStatusConfirmed)
	id := scheduleIssue(t, conn, time.Minute)
	ctx := context.Background()

	if _, err := db.StartDueNewsletter(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec("UPDATE newsletter_subscribers SET status = ? WHERE id = ?", models.SubscriberStatusUnsubscribed, leaver); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec("DELETE FROM newsletter_subscribers WHERE id = ?", erased); err != nil {
		t.Fatal(err)
	}

	sender := &fakeSender{}
	if err := newWorker(conn, sender, "a").Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if got := sender.recipients(); len(got) != 1 || got["stays@example.org"] != 1 {
		t.Fatalf("expected only the reader still subscribed, got %v", got)
	}
	if status, recipients := issueState(t, conn, id); status != models.NewsletterStatusSent || recipients != 1 {
		t.Fatalf("expected sent to 1, got %s to %d", status, recipients)
	}
}

func TestWorker_LeavesAStaleIssueForAnEditor(t *testing.T) {
	conn := workerTestDB(t)
	addSubscriber(t, conn, "reader@example.org", models.SubscriberStatusConfirmed)
	id := scheduleIssue(t, conn, db.MaxNewsletterLateness+time.Hour)

	sender := &fakeSender{}
	if err := newWorker(conn, sender, "a").Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sender.sent) != 0 {
		t.Fatal("sent an issue that was long overdue")
	}
	if status, _ := issueState(t, conn, id); status != models.NewsletterStatusScheduled {
		t.Fatalf("expected the stale issue left scheduled, got %s", status)
	}
}

func TestWorker_EditorsCannotChangeAnIssueBeingSent(t *testing.T) {
	conn := workerTestDB(t)
	addSubscriber(t, conn, "reader@example.org", models.SubscriberStatusConfirmed)
	id := scheduleIssue(t, conn, time.Minute)
	ctx := context.Background()
	if _, err := db.StartDueNewsletter(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UnscheduleNewsletter(ctx, conn, id, "editor"); !errors.Is(err, db.ErrNewsletterLocked) {
		t.Fatalf("expected unscheduling a sending issue to be refused, got %v", err)
	}
}
