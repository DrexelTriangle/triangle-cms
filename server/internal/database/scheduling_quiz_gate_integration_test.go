package database

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"testing"
	"time"

	"server/internal/models"
)

// Create, PUT and PATCH refuse to take an article live while it embeds a quiz
// the site would 404. The scheduler used to publish without that check. Now a
// blocked article stays scheduled (still due), is reported so it can be
// logged, and goes live on the first tick after its quiz is published.
//
// CMS_TEST_DSN=... go test ./internal/database/ -run SchedulerQuizGate -v
func TestSchedulerQuizGate_HoldsAnArticleUntilItsQuizIsPublished(t *testing.T) {
	conn := quizTestDB(t)
	ctx := context.Background()

	in, raw := triviaInput("Scheduled Quiz")
	in.Status = models.QuizStatusDraft
	quizID, err := CreateQuiz(ctx, conn, in, raw)
	if err != nil {
		t.Fatalf("create quiz: %v", err)
	}
	insert := func(slug, body string) int64 {
		t.Helper()
		result, err := conn.ExecContext(ctx,
			"INSERT INTO articles (slug, `text`, scheduled_pub_date) VALUES (?, ?, UTC_TIMESTAMP() - INTERVAL 5 MINUTE)", slug, body)
		if err != nil {
			t.Fatalf("insert %s: %v", slug, err)
		}
		id, _ := result.LastInsertId()
		return id
	}
	gated := insert("with-quiz", fmt.Sprintf(`<p>Intro</p><p>[quiz id="%d"]</p>`, quizID))
	plain := insert("without-quiz", "<p>No quiz here</p>")

	n, ids, blocked, err := PublishDueArticles(ctx, conn)
	if err != nil {
		t.Fatalf("first tick: %v", err)
	}
	if n != 1 || !slices.Equal(ids, []int64{plain}) {
		t.Errorf("first tick published %d %v, want only the article without a quiz (%d)", n, ids, plain)
	}
	if len(blocked) != 1 || blocked[0].ArticleID != gated || !slices.Equal(blocked[0].QuizIDs, []int64{quizID}) {
		t.Errorf("first tick blocked %+v, want article %d held by quiz %d", blocked, gated, quizID)
	}
	pub, scheduled := scheduleState(t, conn, gated)
	if pub.Valid || !scheduled.Valid {
		t.Fatalf("blocked article: pub_date=%v scheduled_pub_date=%v, want unpublished and still scheduled", pub, scheduled)
	}

	// Still blocked on the next tick: retried, not skipped for good.
	if _, _, blocked, err := PublishDueArticles(ctx, conn); err != nil || len(blocked) != 1 {
		t.Fatalf("second tick: blocked=%+v err=%v, want the article re-checked and still blocked", blocked, err)
	}

	if _, err := conn.ExecContext(ctx, "UPDATE "+QuizzesTableName+" SET status = ? WHERE id = ?", models.QuizStatusPublished, quizID); err != nil {
		t.Fatalf("publish quiz: %v", err)
	}
	n, ids, blocked, err = PublishDueArticles(ctx, conn)
	if err != nil {
		t.Fatalf("tick after the quiz is published: %v", err)
	}
	if n != 1 || !slices.Equal(ids, []int64{gated}) || len(blocked) != 0 {
		t.Errorf("tick after publishing the quiz: published %d %v, blocked %+v; want article %d live", n, ids, blocked, gated)
	}
	pub, scheduled = scheduleState(t, conn, gated)
	if !pub.Valid || scheduled.Valid {
		t.Errorf("released article: pub_date=%v scheduled_pub_date=%v, want published", pub, scheduled)
	}
}

func scheduleState(t *testing.T, conn *sql.DB, id int64) (pub, scheduled sql.NullTime) {
	t.Helper()
	if err := conn.QueryRowContext(context.Background(),
		"SELECT pub_date, scheduled_pub_date FROM articles WHERE id = ?", id).Scan(&pub, &scheduled); err != nil {
		t.Fatalf("read schedule state: %v", err)
	}
	return pub, scheduled
}

// A blocked article is re-checked every minute; it is logged when first
// blocked and then hourly, and logged at once if it is blocked again later.
func TestBlockedScheduleLog_ThrottlesPerArticle(t *testing.T) {
	log := newBlockedScheduleLog(time.Hour)
	start := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	a := BlockedScheduledArticle{ArticleID: 1}
	b := BlockedScheduledArticle{ArticleID: 2}

	if got := log.due([]BlockedScheduledArticle{a}, start); len(got) != 1 {
		t.Fatalf("first block: logged %d, want 1", len(got))
	}
	if got := log.due([]BlockedScheduledArticle{a, b}, start.Add(time.Minute)); len(got) != 1 || got[0].ArticleID != 2 {
		t.Fatalf("a minute later: logged %+v, want only the newly blocked article", got)
	}
	// 60.5 minutes after a was logged, 59.5 after b was.
	if got := log.due([]BlockedScheduledArticle{a, b}, start.Add(60*time.Minute+30*time.Second)); len(got) != 1 || got[0].ArticleID != 1 {
		t.Fatalf("an hour later: logged %+v, want article 1 again", got)
	}
	// b unblocked (published), then blocked again: logged at once.
	log.due([]BlockedScheduledArticle{a}, start.Add(62*time.Minute))
	if got := log.due([]BlockedScheduledArticle{a, b}, start.Add(63*time.Minute)); len(got) != 1 || got[0].ArticleID != 2 {
		t.Fatalf("re-blocked: logged %+v, want article 2", got)
	}
}
