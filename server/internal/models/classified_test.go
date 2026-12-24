package models

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"
	"time"
)

func TestPublicClassifiedFields(t *testing.T) {
	now := time.Now()
	raw, err := json.Marshal(ClassifiedsResponse{Classifieds: []PublicClassified{Classified{
		ID: 1, Name: "n", Email: "e", Label: "l", Message: "m", EndDate: "2099-01-01", Status: ClassifiedStatusApproved,
		DecidedAt: &now, DecidedBy: "moderator", DecidedVia: "cms", CreatedAt: &now,
	}.Public()}})
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Classifieds []map[string]any `json:"classifieds"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	got := slices.Sorted(maps.Keys(body.Classifieds[0]))
	want := []string{"created_at", "email", "end_date", "id", "label", "message", "name", "status"}
	if !slices.Equal(got, want) {
		t.Fatalf("public classified fields = %v, want %v", got, want)
	}
}
