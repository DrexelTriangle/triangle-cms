package database

import (
	"context"
	"database/sql"
	"regexp"
	"strconv"
	"strings"
)

// The quiz shortcode reading lives here rather than in handlers so the
// scheduler, which publishes without a request, applies the same publish gate
// as create, PUT and PATCH (see UnpublishedQuizIDs).

// quizShortcodeBody is the shape QUIZ_SHORTCODE in frontend/src/lib/embedUrl.ts
// accepts: the name in any case, a digits-only id, optional space and slash
// before the closing bracket. Keep the two in step; TestQuizShortcodeIDMatchesTheSharedVectors
// checks them against embed-vectors.json.
const quizShortcodeBody = `\[quiz[ \t\n\f\r]+id="(\d+)"[ \t\n\f\r]*/?\]`

// jsTrimSpace is what JavaScript's String.prototype.trim strips, which is what
// Scalene trims a block's content with before matching the shortcode.
const jsTrimSpace = `[\t\n\v\f\r \x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}\x{feff}]*`

// quizShortcodeBlock matches a <p> or <div> whose whole content is one quiz
// shortcode, the only place Scalene (expandBlockShortcode in shortcodes.ts)
// renders a quiz. The tag syntax follows Scalene's TAG pattern in articleHtml.ts.
// It is deliberately a little wider than Scalene, so the gate can refuse a
// block the site would not render but never miss one it would: any depth
// rather than top level only, and any closing tag, which is all Scalene's
// depth count checks.
var quizShortcodeBlock = regexp.MustCompile(`(?i)<(?:p|div)(?:(?:"[^"]*"|'[^']*'|[^\w'">-])(?:"[^"]*"|'[^']*'|[^'">])*)?>` +
	jsTrimSpace + `(` + quizShortcodeBody + `)` + jsTrimSpace +
	`</[a-z][\w-]*(?:"[^"]*"|'[^']*'|[^'">])*>`)

var quizShortcodeWhole = regexp.MustCompile(`(?i)^` + quizShortcodeBody + `$`)

// maxQuizID is Number.MAX_SAFE_INTEGER, the largest id JavaScript reads exactly.
const maxQuizID = 1<<53 - 1

// QuizShortcodeID mirrors shortcodeToQuizId: the trimmed text must be one quiz
// shortcode whose id is 1 or more.
func QuizShortcodeID(text string) (int64, bool) {
	m := quizShortcodeWhole.FindStringSubmatch(strings.TrimSpace(text))
	if m == nil {
		return 0, false
	}
	id, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || id <= 0 || id > maxQuizID {
		return 0, false
	}
	return id, true
}

// QuizIDsInContent finds the quiz shortcodes the site would render. A
// shortcode quoted in a sentence or a code sample stays text on the site, so
// it does not hold up publishing.
func QuizIDsInContent(html string) []int64 {
	var ids []int64
	seen := map[int64]bool{}
	for _, match := range quizShortcodeBlock.FindAllStringSubmatch(html, -1) {
		id, ok := QuizShortcodeID(match[1])
		if !ok || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids
}

// UnpublishedQuizIDs is the publish gate: the quizzes an article body embeds
// that the site would 404 on, in the order they appear. An article may be
// saved as a draft with any quiz card, but may not go live while this is
// non-empty, whether an editor publishes it or the scheduler does.
func UnpublishedQuizIDs(ctx context.Context, conn interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}, content string) ([]int64, error) {
	ids := QuizIDsInContent(content)
	if len(ids) == 0 {
		return nil, nil
	}
	found, err := GetPublishedQuizzesByIDs(ctx, conn, ids)
	if err != nil {
		return nil, err
	}
	var missing []int64
	for _, id := range ids {
		if found[id] == nil {
			missing = append(missing, id)
		}
	}
	return missing, nil
}
