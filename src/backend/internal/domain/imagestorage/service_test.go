package imagestorage

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

func TestImportImagesDeduplicatesExistingGallery(t *testing.T) {
	dir := t.TempDir()
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(dir, "import.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	settingsSvc, err := settings.NewService(db.GORM)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(dir, settingsSvc)
	if err != nil {
		t.Fatal(err)
	}

	makePNG := func(r, g, b uint8) []byte {
		img := image.NewRGBA(image.Rect(0, 0, 8, 8))
		img.Set(0, 0, color.RGBA{R: r, G: g, B: b, A: 255})
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	first := makePNG(10, 20, 30)
	second := makePNG(40, 50, 60)
	if _, _, err := svc.Save(context.Background(), first, "png"); err != nil {
		t.Fatal(err)
	}

	res := svc.ImportImages(context.Background(), [][]byte{first, second, second, []byte("not an image")})
	if res.Imported != 1 || res.Duplicated != 2 || res.Failed != 1 {
		t.Fatalf("unexpected import counts: %+v", res)
	}
	if !strings.Contains(res.Message, "失败 1 张") || !strings.Contains(res.Message, "无法识别") {
		t.Fatalf("expected concrete import failure detail, got %q", res.Message)
	}
	page := svc.QueryGallery("", "", "", "", 1, 24)
	if page.Total != 2 {
		t.Fatalf("expected gallery to contain 2 unique images, got %d", page.Total)
	}

	// Legacy index entries without sha256 must still deduplicate by file content.
	indexFile := filepath.Join(dir, "image_index.json")
	rawIndex, err := os.ReadFile(indexFile)
	if err != nil {
		t.Fatal(err)
	}
	var entries map[string]IndexEntry
	if err := json.Unmarshal(rawIndex, &entries); err != nil {
		t.Fatal(err)
	}
	for k, entry := range entries {
		entry.SHA256 = ""
		entries[k] = entry
	}
	rawIndex, _ = json.Marshal(entries)
	if err := os.WriteFile(indexFile, rawIndex, 0o644); err != nil {
		t.Fatal(err)
	}
	reloaded, err := NewService(dir, settingsSvc)
	if err != nil {
		t.Fatal(err)
	}
	res = reloaded.ImportImages(context.Background(), [][]byte{second})
	if res.Imported != 0 || res.Duplicated != 1 {
		t.Fatalf("expected legacy entry deduplication, got %+v", res)
	}
}

func TestSyncLocalToWebDAVReturnsFileErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "MKCOL":
			w.WriteHeader(http.StatusCreated)
		case http.MethodPut:
			http.Error(w, "write denied", http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(dir, "sync.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	settingsSvc, err := settings.NewService(db.GORM)
	if err != nil {
		t.Fatal(err)
	}
	view := settingsSvc.GetView()
	if _, err := settingsSvc.Patch([]byte(`{"revision":"` + view.Revision + `","image_storage":{"enabled":true,"mode":"local","webdav_url":"` + srv.URL + `","webdav_root_path":"chatgpt2api/images"}}`)); err != nil {
		t.Fatalf("enable webdav settings failed: %v", err)
	}
	svc, err := NewService(dir, settingsSvc)
	if err != nil {
		t.Fatal(err)
	}
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	entry, _, err := svc.Save(context.Background(), buf.Bytes(), "png")
	if err != nil {
		t.Fatal(err)
	}

	result, err := svc.SyncLocalToWebDAV(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result["failed"] != 1 {
		t.Fatalf("expected one failed upload, got %+v", result)
	}
	failures, ok := result["errors"].([]map[string]string)
	if !ok || len(failures) != 1 || failures[0]["path"] != entry.Path || !strings.Contains(failures[0]["error"], "HTTP 500") {
		t.Fatalf("expected concrete per-file sync error, got %+v", result["errors"])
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
