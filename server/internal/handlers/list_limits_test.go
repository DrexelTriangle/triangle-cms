package handlers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"server/internal/models"
)

func TestListParams_LimitIsClamped(t *testing.T) {
	for query, want := range map[string]int{
		"":                  20,
		"limit=0":           20,
		"limit=-5":          20,
		"limit=junk":        20,
		"limit=1":           1,
		"limit=200":         200, // the largest page Scalene and the dashboard ask for
		"limit=201":         200,
		"limit=1000000":     200,
		"limit=1000&page=3": 200,
	} {
		page, limit, offset := listParams(httptest.NewRequest(http.MethodGet, "/v1/articles?"+query, nil), 20)
		if limit != want {
			t.Errorf("listParams(%q) limit = %d, want %d", query, limit, want)
		}
		// A numbered page starts where the clamped page before it ended.
		if strings.Contains(query, "page=3") && (page != 3 || offset != 400) {
			t.Errorf("listParams(%q) = page %d, offset %d; want 3, 400", query, page, offset)
		}
	}
}

// recordingEmbedder shows whether a search got as far as doing any work.
type recordingEmbedder struct{ calls int }

func (e *recordingEmbedder) EmbedQuery(context.Context, string) ([]float32, error) {
	e.calls++
	return nil, io.ErrUnexpectedEOF
}

// A search page past the bound is empty, and reaches neither the embedder nor
// the database (nil here).
func TestGetSearch_PastTheLastPageDoesNoWork(t *testing.T) {
	for _, query := range []string{"offset=1001", "offset=9000000000000000000", "page=1000000", "limit=200&page=9000000000000000000"} {
		embedder := &recordingEmbedder{}
		rec := httptest.NewRecorder()
		GetSearch(nil, embedder).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/search?q=drexel&"+query, nil))
		if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" || embedder.calls != 0 {
			t.Errorf("%s: status %d, body %s, embedder calls %d; want an empty page and no work", query, rec.Code, rec.Body, embedder.calls)
		}
	}
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func TestPostClassified_BodyIsBounded(t *testing.T) {
	body := &countingReader{r: strings.NewReader(`{"name":"n","email":"a@example.test","message":"` + strings.Repeat("a", 4<<20) + `"}`)}
	rec := httptest.NewRecorder()
	PostClassified(nil, nil).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/classifieds", body))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413", rec.Code)
	}
	if body.n > 2*maxClassifiedBodyBytes {
		t.Errorf("read %d bytes of an oversized body", body.n)
	}
}

// Every field at its own limit, in the longest JSON spelling there is (six
// bytes per byte), has to fit under the body limit.
func TestPostClassified_LargestValidSubmissionFits(t *testing.T) {
	raw, err := json.Marshal(models.ClassifiedSubmitRequest{
		Name:    strings.Repeat("\x01", maxClassifiedFieldLength),
		Email:   strings.Repeat("\x01", maxClassifiedFieldLength),
		Label:   strings.Repeat("\x01", 64),
		Message: strings.Repeat("\x01", maxClassifiedMessageLength),
		EndDate: "2099-01-01T00:00:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > maxClassifiedBodyBytes {
		t.Fatalf("largest valid submission is %d bytes, over the %d-byte limit", len(raw), maxClassifiedBodyBytes)
	}
}
