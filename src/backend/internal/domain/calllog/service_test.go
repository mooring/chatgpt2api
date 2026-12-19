package calllog

import (
	"path/filepath"
	"testing"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/settings"
)

func TestCallRecordWaterfallAndAttemptsProjection(t *testing.T) {
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "logs.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	settingsSvc, _ := settings.NewService(db.GORM)
	svc := NewService(db.GORM, settingsSvc)

	callID := svc.Record(RecordInput{
		Endpoint:        "/v1/images/generations",
		Method:          "POST",
		Model:           "gpt-image-2",
		CallType:        "image",
		Status:          "success",
		HTTPStatus:      200,
		DurationMs:      4200,
		CallerName:      "Admin",
		AccountEmail:    "a2@example.com",
		AccountSwitched: true,
		AttemptCount:    2,
		ConversationID:  "conv-123",
		ImageURLs:       []string{"/images/2026-12-07/x.png"},
		TimingsMs:       map[string]int{"prepare_ms": 200, "upstream_ms": 2500, "resolve_ms": 1000, "download_ms": 500},
		Attempts: []map[string]any{
			{"account_email": "a1@example.com", "status": "failed", "outcome": "failed", "result_status": "failed", "status_code": 429, "error_code": "http_429", "duration_ms": 800, "switched_account": false},
			{"account_email": "a2@example.com", "status": "success", "outcome": "success", "result_status": "success", "status_code": 200, "duration_ms": 3400, "switched_account": true},
		},
	})

	detail, err := svc.GetDetail(callID)
	if err != nil {
		t.Fatalf("GetDetail failed: %v", err)
	}
	attempts, _ := detail["attempts"].([]map[string]any)
	if len(attempts) != 2 {
		t.Fatalf("expected 2 projected attempts, got %d", len(attempts))
	}
	dp, _ := detail["detail_presentation"].(map[string]any)
	if has, _ := dp["has_attempt_breakdown"].(bool); !has {
		t.Fatal("expected has_attempt_breakdown=true")
	}
	tl, _ := dp["timeline"].(map[string]any)
	segs, _ := tl["segments"].([]map[string]any)
	if len(segs) < 4 {
		t.Fatalf("expected >=4 waterfall timeline segments, got %d", len(segs))
	}
}
