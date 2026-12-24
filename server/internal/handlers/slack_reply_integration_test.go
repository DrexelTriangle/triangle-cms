package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	db "server/internal/database"
	"server/internal/models"
)

// The ad reads as typed in the reply, as it does in the first notification.
//
// CMS_TEST_DSN='user:pw@tcp(127.0.0.1:3306)/cms_test?parseTime=true&multiStatements=true' go test ./internal/handlers/ -run ClassifiedsHTTP -v
func TestClassifiedsHTTP_SlackReplyShowsTheAdAsPlainText(t *testing.T) {
	conn := classifiedsTestDB(t)
	t.Setenv("SLACK_SIGNING_SECRET", testSigningSecret)
	created, err := db.InsertClassified(context.Background(), conn, models.ClassifiedSubmitRequest{
		Name: "Ada", Email: "ada@example.test", Message: "Desk & chair\nHeight <30 in, width >40 in",
	}, "203.0.113.9")
	if err != nil {
		t.Fatalf("insert: %v", err)
	}

	click := func(username string) string {
		t.Helper()
		body := url.Values{"payload": {fmt.Sprintf(
			`{"type":"block_actions","user":{"username":%q},"actions":[{"action_id":"approve","value":"%d"}]}`, username, created.ID)}}.Encode()
		timestamp := strconv.FormatInt(time.Now().Unix(), 10)
		req := httptest.NewRequest(http.MethodPost, "/v1/integrations/slack/classifieds", strings.NewReader(body))
		req.Header.Set("X-Slack-Request-Timestamp", timestamp)
		req.Header.Set("X-Slack-Signature", signSlackBody(testSigningSecret, timestamp, body))
		rec := httptest.NewRecorder()
		PostSlackClassifiedAction(conn).ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("click = %d: %s", rec.Code, rec.Body)
		}
		var reply struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
			t.Fatal(err)
		}
		return reply.Text
	}

	want := ":white_check_mark: *approved* by @sam &amp; co\n>Desk &amp; chair\n>Height &lt;30 in, width &gt;40 in"
	if got := click("sam & co"); got != want {
		t.Errorf("reply = %q\nwant    %q", got, want)
	}
	if got, want := click("lee"), ":information_source: Already approved by sam &amp; co."; got != want {
		t.Errorf("second click = %q, want %q", got, want)
	}
}
