package catalog

import (
	"path/filepath"
	"testing"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/settings"
)

func TestCatalogProjection(t *testing.T) {
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "catalog.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	settingsSvc, err := settings.NewService(db.GORM)
	if err != nil {
		t.Fatal(err)
	}
	catSvc := NewService(settingsSvc)
	view := catSvc.GetCatalog()
	if view.Defaults.ChatModel != "gpt-5.6-terra-wm" || view.Defaults.ImageModel != "gpt-image-2" {
		t.Fatalf("unexpected defaults: %+v", view.Defaults)
	}
	hasModel := func(model string) bool {
		for _, item := range view.ChatModels {
			if item == model {
				return true
			}
		}
		return false
	}
	for _, model := range []string{"gpt-5.6-terra-wm", "gpt-5.6-luna-wm", "gpt-5-6-mini", "gpt-6", "gpt-6-mini", "auto"} {
		if !hasModel(model) {
			t.Fatalf("expected current chat model %q in catalog: %+v", model, view.ChatModels)
		}
	}
	for _, removed := range []string{"gpt-5.5", "gpt-5.2", "gpt-4o", "o3", "o4-mini"} {
		if hasModel(removed) {
			t.Fatalf("expected delisted chat model %q to be absent: %+v", removed, view.ChatModels)
		}
	}
	if !catSvc.IsImageModel("gpt-image-2.6-flare") || !catSvc.IsGIFEligible("gpt-image-2.6") {
		t.Fatal("expected image/gif eligibility")
	}
	list := catSvc.GetOpenAIModels()
	if list.Object != "list" || len(list.Data) != len(view.AllModels) {
		t.Fatalf("unexpected openai models list len=%d", len(list.Data))
	}
}
