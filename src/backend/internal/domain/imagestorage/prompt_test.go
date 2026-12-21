package imagestorage

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"path/filepath"
	"testing"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/settings"
	"chatgpt2api/internal/imagedb"
)

func TestSaveWithPromptPersistsAndGallerySearchMatchesPrompt(t *testing.T) {
	dir := t.TempDir()
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(dir, "prompt.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	settingsSvc, _ := settings.NewService(db.GORM)
	imageDB, err := imagedb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer imageDB.Close()
	svc, err := NewService(dir, imageDB, settingsSvc)
	if err != nil {
		t.Fatal(err)
	}

	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, color.RGBA{G: 200, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}

	entry, _, err := svc.SaveWithPrompt(context.Background(), buf.Bytes(), "png", "A Red Panda in Snow")
	if err != nil {
		t.Fatal(err)
	}
	if entry.Prompt != "A Red Panda in Snow" {
		t.Fatalf("expected prompt on index entry, got %q", entry.Prompt)
	}
	plain, _, err := svc.Save(context.Background(), buf.Bytes(), "png")
	if err != nil {
		t.Fatal(err)
	}
	if plain.Prompt != "" {
		t.Fatalf("plain Save must keep empty prompt, got %q", plain.Prompt)
	}

	page := svc.QueryGallery("", "", "", "red panda", 1, 24)
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0].Path != entry.Path || page.Items[0].Prompt != "A Red Panda in Snow" {
		t.Fatalf("expected gallery search by prompt to match one item, got %+v", page)
	}

	// Prompt survives a reload from the image database.
	reloaded, err := NewService(dir, imageDB, settingsSvc)
	if err != nil {
		t.Fatal(err)
	}
	page = reloaded.QueryGallery("", "", "", "SNOW", 1, 24)
	if page.Total != 1 || page.Items[0].Prompt != "A Red Panda in Snow" {
		t.Fatalf("expected persisted prompt after reload, got %+v", page)
	}
	var row imagedb.ImageAsset
	if err := imageDB.GORM.Where("path = ?", entry.Path).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Prompt != "A Red Panda in Snow" {
		t.Fatalf("expected prompt column persisted, got %q", row.Prompt)
	}
}
