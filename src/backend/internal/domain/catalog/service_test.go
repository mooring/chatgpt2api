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
	if view.Defaults.ChatModel != "gpt-5.6" || view.Defaults.ImageModel != "gpt-image-2" {
		t.Fatalf("unexpected defaults: %+v", view.Defaults)
	}
	if !catSvc.IsImageModel("gpt-image-2.6-flare") || !catSvc.IsGIFEligible("gpt-image-2.6") {
		t.Fatal("expected image/gif eligibility")
	}
	list := catSvc.GetOpenAIModels()
	if list.Object != "list" || len(list.Data) != len(view.AllModels) {
		t.Fatalf("unexpected openai models list len=%d", len(list.Data))
	}
}
