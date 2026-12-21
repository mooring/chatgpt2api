package settings

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"chatgpt2api/internal/database"
)

func TestSettingsOptimisticRevisionAndSecrets(t *testing.T) {
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "settings.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	svc, err := NewService(db.GORM)
	if err != nil {
		t.Fatal(err)
	}

	view := svc.GetView()
	if view.Revision == "" || view.Settings.ImageUpscaleEngine != "go_lanczos3" {
		t.Fatalf("unexpected initial view: rev=%q engine=%q", view.Revision, view.Settings.ImageUpscaleEngine)
	}
	if view.Settings.ImageRetentionHours != 0 {
		t.Fatalf("expected image retention disabled by default, got %d", view.Settings.ImageRetentionHours)
	}
	if meta := view.Fields["image_retention_hours"]; meta.Default != 0 || meta.Min != 0 {
		t.Fatalf("unexpected image retention metadata: %+v", meta)
	}

	patchPayload, _ := json.Marshal(map[string]any{
		"revision":              view.Revision,
		"base_url":              "https://api.example.com/",
		"image_upscale_enabled": true,
		"image_upscale_engine":  "go_catmullrom",
		"ai_review": map[string]any{
			"enabled": true,
			"api_key": "secret-review-key",
		},
	})
	res, err := svc.Patch(patchPayload)
	if err != nil {
		t.Fatalf("Patch failed: %v", err)
	}
	if res.Revision == view.Revision {
		t.Fatalf("expected new revision after mutation")
	}
	if res.Settings.BaseURL != "https://api.example.com" {
		t.Fatalf("expected trimmed base_url, got %q", res.Settings.BaseURL)
	}
	if res.Settings.AIReview.APIKey != "" || !res.Settings.AIReview.HasAPIKey {
		t.Fatalf("expected sanitized api_key with has_api_key=true")
	}

	// Stale revision must return ErrRevisionConflict
	if _, err := svc.Patch(patchPayload); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("expected ErrRevisionConflict, got %v", err)
	}

	// Subsequent patch with blank api_key must preserve stored secret
	patch2, _ := json.Marshal(map[string]any{
		"revision":    res.Revision,
		"image_max_n": 6,
	})
	res2, err := svc.Patch(patch2)
	if err != nil {
		t.Fatalf("second Patch failed: %v", err)
	}
	if !res2.Settings.AIReview.HasAPIKey || svc.Get().AIReview.APIKey != "secret-review-key" {
		t.Fatalf("expected secret api_key to be preserved")
	}
}

func TestSettingsImageRetentionAllowsDisabledAndRejectsNegative(t *testing.T) {
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "settings-retention.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	svc, err := NewService(db.GORM)
	if err != nil {
		t.Fatal(err)
	}
	view := svc.GetView()
	if view.Settings.ImageRetentionHours != 0 {
		t.Fatalf("expected default image retention 0, got %d", view.Settings.ImageRetentionHours)
	}

	negative, _ := json.Marshal(map[string]any{
		"revision":              view.Revision,
		"image_retention_hours": -1,
	})
	if _, err := svc.Patch(negative); !errors.Is(err, ErrValidation) {
		t.Fatalf("expected ErrValidation for negative image retention, got %v", err)
	}

	update, _ := json.Marshal(map[string]any{
		"revision":              view.Revision,
		"image_retention_hours": 12,
	})
	res, err := svc.Patch(update)
	if err != nil {
		t.Fatalf("Patch failed: %v", err)
	}
	if res.Settings.ImageRetentionHours != 12 {
		t.Fatalf("expected image retention 12, got %d", res.Settings.ImageRetentionHours)
	}

	disable, _ := json.Marshal(map[string]any{
		"revision":              res.Revision,
		"image_retention_hours": 0,
	})
	res, err = svc.Patch(disable)
	if err != nil {
		t.Fatalf("disabling image retention failed: %v", err)
	}
	if res.Settings.ImageRetentionHours != 0 {
		t.Fatalf("expected image retention 0 after disabling, got %d", res.Settings.ImageRetentionHours)
	}
}
