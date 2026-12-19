package imagestorage

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/settings"
)

func TestImageStorageLifecycle(t *testing.T) {
	dir := t.TempDir()
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(dir, "img.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	settingsSvc, _ := settings.NewService(db.GORM)

	svc, err := NewService(dir, settingsSvc)
	if err != nil {
		t.Fatal(err)
	}

	img := image.NewRGBA(image.Rect(0, 0, 32, 32))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)

	entry, pubURL, err := svc.Save(context.Background(), buf.Bytes(), "png")
	if err != nil || pubURL == "" || !entry.Local {
		t.Fatalf("Save failed: entry=%+v url=%q err=%v", entry, pubURL, err)
	}

	tags, err := svc.SetTags(entry.Path, []string{"hero", "hero", "go"})
	if err != nil || len(tags) != 2 {
		t.Fatalf("SetTags failed: %v %v", tags, err)
	}

	page := svc.QueryGallery("", "", "hero", "", 1, 24)
	if page.Total != 1 || len(page.Items) != 1 {
		t.Fatalf("QueryGallery expected 1 item, got %+v", page)
	}

	thumb, ct, err := svc.ReadThumbnail(context.Background(), entry.Path)
	if err != nil || ct != "image/png" || len(thumb) == 0 {
		t.Fatalf("ReadThumbnail failed: ct=%q len=%d err=%v", ct, len(thumb), err)
	}

	zipBytes, err := svc.BuildZip(context.Background(), []string{entry.Path})
	if err != nil || len(zipBytes) == 0 {
		t.Fatalf("BuildZip failed: %v", err)
	}

	removed := svc.Delete(context.Background(), []string{entry.Path}, "", "", false)
	if removed != 1 {
		t.Fatalf("expected 1 deleted, got %d", removed)
	}
}

func TestWebDAVMKCOLBeforePut(t *testing.T) {
	var mu sync.Mutex
	var methods []string
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		switch r.Method {
		case "MKCOL":
			w.WriteHeader(http.StatusCreated)
		case http.MethodPut:
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(dir, "dav.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	settingsSvc, _ := settings.NewService(db.GORM)
	svc, err := NewService(dir, settingsSvc)
	if err != nil {
		t.Fatal(err)
	}

	cfg := settings.ImageStorage{
		Enabled:        true,
		Mode:           "both",
		WebDAVURL:      srv.URL,
		WebDAVRootPath: "chatgpt2api/images",
	}
	if err := svc.uploadWebDAV(context.Background(), cfg, "2026-12-07/test.png", []byte("pngbytes")); err != nil {
		t.Fatalf("uploadWebDAV failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(methods) != 4 || methods[0] != "MKCOL" || methods[1] != "MKCOL" || methods[2] != "MKCOL" || methods[3] != "PUT" {
		t.Fatalf("expected 3 MKCOL + 1 PUT, got methods=%v paths=%v", methods, paths)
	}
	if paths[2] != "/chatgpt2api/images/2026-12-07/" || paths[3] != "/chatgpt2api/images/2026-12-07/test.png" {
		t.Fatalf("unexpected WebDAV paths: %v", paths)
	}
}
