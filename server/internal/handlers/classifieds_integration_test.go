package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	db "server/internal/database"
	"server/internal/models"
)

// CMS_TEST_DSN='user:pw@tcp(127.0.0.1:3306)/cms_test?parseTime=true&multiStatements=true' go test ./internal/handlers/ -run ClassifiedsHTTP -v
func classifiedsTestDB(t *testing.T) *sql.DB {
	t.Helper()
	conn := articlePatchTestDB(t)
	ctx := context.Background()
	if _, err := conn.ExecContext(ctx, "DROP TABLE IF EXISTS classifieds"); err != nil {
		t.Fatalf("drop classifieds table: %v", err)
	}
	if err := db.EnsureClassifiedsTable(ctx, conn); err != nil {
		t.Fatalf("ensure classifieds table: %v", err)
	}
	return conn
}

func getClassifiedRows(t *testing.T, h http.Handler, path string) []map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, rec.Code, rec.Body)
	}
	var body struct {
		Classifieds []map[string]any `json:"classifieds"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return body.Classifieds
}

func TestClassifiedsHTTP_PublicListOmitsTheModerationRecord(t *testing.T) {
	conn := classifiedsTestDB(t)
	ctx := context.Background()
	created, err := db.InsertClassified(ctx, conn, models.ClassifiedSubmitRequest{
		Name: "Ada", Email: "ada@example.test", Label: "For sale", Message: "A bike", EndDate: "2099-01-01",
	}, "203.0.113.9")
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := db.SetClassifiedStatus(ctx, conn, created.ID, models.ClassifiedStatusApproved, "moderator", "cms"); err != nil {
		t.Fatalf("approve: %v", err)
	}

	public := getClassifiedRows(t, GetClassifieds(conn), "/v1/classifieds")
	if len(public) != 1 {
		t.Fatalf("public list has %d rows, want 1", len(public))
	}
	for _, field := range []string{"decided_at", "decided_by", "decided_via"} {
		if value, ok := public[0][field]; ok {
			t.Errorf("public list returned %s = %v", field, value)
		}
	}
	// What the public site renders (Scalene's ClassifiedPost).
	for field, want := range map[string]any{
		"id": float64(created.ID), "name": "Ada", "email": "ada@example.test", "label": "For sale",
		"message": "A bike", "end_date": "2099-01-01", "status": "approved",
	} {
		if public[0][field] != want {
			t.Errorf("public %s = %v, want %v", field, public[0][field], want)
		}
	}
	if _, ok := public[0]["created_at"]; !ok {
		t.Error("public list lost created_at")
	}

	// The dashboard's queue shows who decided and how.
	managed := getClassifiedRows(t, GetClassifiedsManage(conn, nil), "/v1/classifieds/manage")
	if len(managed) != 1 {
		t.Fatalf("moderation queue has %d rows, want 1", len(managed))
	}
	if managed[0]["decided_by"] != "moderator" || managed[0]["decided_via"] != "cms" || managed[0]["decided_at"] == nil {
		t.Errorf("moderation queue lost the decision: %v", managed[0])
	}
}
