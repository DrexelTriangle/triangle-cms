package database

import (
	"context"
	"database/sql"
	"log/slog"
	"strings"
	"time"
)

const DefaultScheduleInterval = time.Minute

type ScheduleResult struct {
	ArticlesPublished int64
	// PublishedArticleIDs are the articles this tick found due. Both blue/green
	// slots run the scheduler, so the other slot may be the one whose UPDATE
	// took a row; the ids are for purging caches, which is harmless to repeat.
	PublishedArticleIDs []int64
	// BlockedArticles are due articles this tick left unpublished because they
	// embed a quiz that is not published. See PublishDueArticles.
	BlockedArticles []BlockedScheduledArticle
	PollsClosed     int64
}

// BlockedScheduledArticle is a due article held back by the quiz gate, with
// the quizzes holding it.
type BlockedScheduledArticle struct {
	ArticleID int64
	Slug      string
	QuizIDs   []int64
}

func RunScheduleTick(ctx context.Context, conn *sql.DB) (ScheduleResult, error) {
	var result ScheduleResult

	articles, ids, blocked, err := PublishDueArticles(ctx, conn)
	if err != nil {
		return result, err
	}
	result.ArticlesPublished = articles
	result.PublishedArticleIDs = ids
	result.BlockedArticles = blocked

	polls, err := ReconcileDuePolls(ctx, conn)
	if err != nil {
		return result, err
	}
	result.PollsClosed = polls

	return result, nil
}

// dueArticlesPredicate is the one definition of "scheduled and now due", shared
// by the read that names the rows and the UPDATE that publishes them, so the
// UPDATE can never take a row the read did not report.
const dueArticlesPredicate = `pub_date IS NULL
		  AND scheduled_pub_date IS NOT NULL
		  AND scheduled_pub_date <= UTC_TIMESTAMP()
		  AND archived_at IS NULL`

// PublishDueArticles publishes every scheduled article whose time has come and
// returns how many rows the UPDATE reported plus the ids it targeted.
//
// The ids are read first, then the UPDATE is restricted to them and re-checks
// the predicate: a row the other slot published in between is skipped by the
// UPDATE but still reported, which costs a redundant cache purge and nothing
// else. The ids are not derived from the row count, which MaxScale does not
// report reliably.
//
// The quiz gate: create, PUT and PATCH refuse to take an article live while
// it embeds a quiz the site would 404 (UnpublishedQuizIDs), and the scheduler
// applies the same check. A blocked article is left exactly as it is, still
// scheduled and still due, and is returned in blocked so the caller can log
// it. It is re-checked on every tick and goes live on the first tick after its
// quizzes are published, with pub_date set to its scheduled time as for any
// late tick. A failed quiz lookup fails the tick, and nothing is published
// until the gate can be checked.
func PublishDueArticles(ctx context.Context, conn *sql.DB) (int64, []int64, []BlockedScheduledArticle, error) {
	rows, err := conn.QueryContext(ctx, "SELECT id, slug, `text` FROM articles WHERE "+dueArticlesPredicate)
	if err != nil {
		return 0, nil, nil, err
	}
	type dueArticle struct {
		id   int64
		slug string
		text string
	}
	var due []dueArticle
	for rows.Next() {
		var article dueArticle
		var text sql.NullString
		if err := rows.Scan(&article.id, &article.slug, &text); err != nil {
			rows.Close()
			return 0, nil, nil, err
		}
		article.text = text.String
		due = append(due, article)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, nil, nil, err
	}
	rows.Close()

	var ids []int64
	var blocked []BlockedScheduledArticle
	for _, article := range due {
		missing, err := UnpublishedQuizIDs(ctx, conn, article.text)
		if err != nil {
			return 0, nil, nil, err
		}
		if len(missing) > 0 {
			blocked = append(blocked, BlockedScheduledArticle{ArticleID: article.id, Slug: article.slug, QuizIDs: missing})
			continue
		}
		ids = append(ids, article.id)
	}
	if len(ids) == 0 {
		return 0, nil, blocked, nil
	}

	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	res, err := conn.ExecContext(ctx, `
		UPDATE articles
		SET pub_date = scheduled_pub_date,
		    scheduled_pub_date = NULL
		WHERE id IN (`+strings.Join(placeholders, ",")+`)
		  AND `+dueArticlesPredicate, args...)
	if err != nil {
		return 0, nil, nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, nil, nil, err
	}
	return n, ids, blocked, nil
}

func ReconcileDuePolls(ctx context.Context, conn *sql.DB) (int64, error) {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	var liveID int64
	err = tx.QueryRowContext(ctx, `
		SELECT id
		FROM `+PollsTableName+`
		WHERE status = ?
		  AND (starts_at IS NULL OR starts_at <= NOW())
		  AND (ends_at IS NULL OR ends_at >= NOW())
		ORDER BY COALESCE(starts_at, created_at) DESC, id DESC
		LIMIT 1
		FOR UPDATE
	`, PollStatusActive).Scan(&liveID)
	if err == sql.ErrNoRows {
		if err := tx.Commit(); err != nil {
			return 0, err
		}
		return 0, nil
	}
	if err != nil {
		return 0, err
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE `+PollsTableName+`
		SET status = ?
		WHERE status = ?
		  AND id <> ?
		  AND (starts_at IS NULL OR starts_at <= NOW())
	`, PollStatusClosed, PollStatusActive, liveID)
	if err != nil {
		return 0, err
	}
	closed, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return closed, nil
}

// blockedScheduleLog throttles the blocked-article warning. A blocked article
// is re-checked every tick (once a minute), and logging each check would bury
// everything else, so each article is logged when it is first blocked and then
// once per interval while it stays blocked. Per process: both slots log.
type blockedScheduleLog struct {
	interval time.Duration
	last     map[int64]time.Time
}

func newBlockedScheduleLog(interval time.Duration) *blockedScheduleLog {
	return &blockedScheduleLog{interval: interval, last: map[int64]time.Time{}}
}

// due returns the blocked articles to log now and forgets articles that are
// no longer blocked, so one blocked again later is logged at once.
func (l *blockedScheduleLog) due(blocked []BlockedScheduledArticle, now time.Time) []BlockedScheduledArticle {
	current := make(map[int64]bool, len(blocked))
	var out []BlockedScheduledArticle
	for _, article := range blocked {
		current[article.ArticleID] = true
		if last, ok := l.last[article.ArticleID]; ok && now.Sub(last) < l.interval {
			continue
		}
		l.last[article.ArticleID] = now
		out = append(out, article)
	}
	for id := range l.last {
		if !current[id] {
			delete(l.last, id)
		}
	}
	return out
}

// RunScheduler ticks until ctx ends. onPublished, if set, receives the ids of
// articles a tick took live, so the caller can purge the caches in front of
// the pages they now appear on; it runs even when a later step of the tick
// (closing polls) failed, because the articles are live regardless.
func RunScheduler(ctx context.Context, conn *sql.DB, interval time.Duration, logger *slog.Logger, onPublished func([]int64)) {
	if conn == nil {
		return
	}
	if interval <= 0 {
		interval = DefaultScheduleInterval
	}
	if logger == nil {
		logger = slog.Default()
	}

	blockedLog := newBlockedScheduleLog(time.Hour)
	run := func() {
		result, err := RunScheduleTick(ctx, conn)
		if onPublished != nil && len(result.PublishedArticleIDs) > 0 {
			onPublished(result.PublishedArticleIDs)
		}
		for _, article := range blockedLog.due(result.BlockedArticles, time.Now()) {
			logger.Warn("scheduled article not published: it embeds an unpublished quiz; it will publish on the first tick after the quiz is published",
				"article_id", article.ArticleID, "slug", article.Slug, "quiz_ids", article.QuizIDs)
		}
		if err != nil {
			logger.Error("schedule tick failed", "error", err)
			return
		}
		if result.ArticlesPublished > 0 || result.PollsClosed > 0 {
			logger.Info(
				"schedule tick applied",
				"articles_published", result.ArticlesPublished,
				"polls_closed", result.PollsClosed,
			)
		}
	}

	// Purges wait in memory, so a process that died may have lost some, and no
	// later tick sees those articles as due. Report the recent ones once more:
	// repeating a purge is harmless. This waits for the first interval so that a
	// backend that keeps crashing doesn't empty the cache at every boot, just
	// when the cached pages are the ones that still load.
	repeated := onPublished == nil
	repeatRecent := func() {
		ids, err := recentlyPublishedArticles(ctx, conn)
		if err != nil {
			logger.Error("listing recent articles to purge again failed", "error", err)
			return
		}
		repeated = true
		if len(ids) > 0 {
			onPublished(ids)
		}
	}

	run()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !repeated {
				repeatRecent()
			}
			run()
		}
	}
}

// repeatPurgeHours is how far back a restarted scheduler repeats purges: long
// enough for one held through an outage of the public site, short enough to be
// a handful of articles.
const repeatPurgeHours = 24

func recentlyPublishedArticles(ctx context.Context, conn *sql.DB) ([]int64, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT id FROM articles
		WHERE pub_date >= DATE_SUB(UTC_TIMESTAMP(), INTERVAL ? HOUR) AND archived_at IS NULL
		ORDER BY id`, repeatPurgeHours)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
