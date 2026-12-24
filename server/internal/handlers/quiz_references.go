package handlers

import (
	"database/sql"
	"fmt"
	"net/http"

	db "server/internal/database"
	"server/internal/models"
)

// The shortcode reading and the publish gate itself live in the database
// package (db.UnpublishedQuizIDs), shared with the scheduler. These names stay
// for the callers and tests in this package.
func quizShortcodeID(text string) (int64, bool) { return db.QuizShortcodeID(text) }

func quizIDsInContent(html string) []int64 { return db.QuizIDsInContent(html) }

// unpublishedQuizError is the 422 an editor sees when an article would go live
// pointing at a quiz the site would 404.
func unpublishedQuizError(id int64) models.ErrorResponse {
	return models.ErrorResponse{Error: fmt.Sprintf("Quiz #%d is not published. Publish it or remove it from the article.", id)}
}

// rejectUnpublishedQuizzes is the server's half of the editor rule: an article
// may be saved as a draft with any quiz card, but may not go live pointing at
// a quiz the site would 404. Returns true when a 422 was written.
func rejectUnpublishedQuizzes(w http.ResponseWriter, r *http.Request, conn *sql.DB, content string) bool {
	missing, err := db.UnpublishedQuizIDs(r.Context(), conn, content)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to check quizzes")
		return true
	}
	if len(missing) > 0 {
		writeJSON(w, http.StatusUnprocessableEntity, unpublishedQuizError(missing[0]))
		return true
	}
	return false
}
