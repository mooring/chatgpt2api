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
