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
	"strings"
	"sync"
	"testing"
	"time"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/settings"
	"chatgpt2api/internal/imagedb"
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

	imageDB, err := imagedb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer imageDB.Close()
	svc, err := NewService(dir, imageDB, settingsSvc)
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

func TestImageRetentionDisabledByDefault(t *testing.T) {
	dir := t.TempDir()
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(dir, "retention.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	settingsSvc, err := settings.NewService(db.GORM)
	if err != nil {
		t.Fatal(err)
	}
	if settingsSvc.Get().ImageRetentionHours != 0 {
		t.Fatalf("expected image retention disabled by default")
	}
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
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	entry, _, err := svc.Save(context.Background(), buf.Bytes(), "png")
	if err != nil {
		t.Fatal(err)
	}

	old := time.Now().UTC().Add(-48 * time.Hour).Format(time.RFC3339)
	svc.mu.Lock()
	e := svc.index[entry.Path]
	e.CreatedAt = old
	svc.index[entry.Path] = e
	if err := svc.saveIndexLocked(); err != nil {
		svc.mu.Unlock()
		t.Fatal(err)
	}
	svc.mu.Unlock()

	page := svc.QueryGallery("", "", "", "", 1, 24)
	if page.RetentionHours != 0 || len(page.Items) != 1 {
		t.Fatalf("unexpected gallery page when cleanup disabled: %+v", page)
	}
	item := page.Items[0]
	if item.Expired || item.ExpiresAt != nil || item.ExpiresInSeconds != nil {
		t.Fatalf("expected no expiry projection when cleanup disabled, got %+v", item)
	}

	for _, override := range []*int{nil, new(int)} {
		res := svc.RetentionCleanup(context.Background(), override, false)
		if res["enabled"] != false || res["removed"] != 0 || res["retention_hours"] != 0 {
			t.Fatalf("expected disabled cleanup no-op, got %+v", res)
		}
		if svc.QueryGallery("", "", "", "", 1, 24).Total != 1 {
			t.Fatalf("expected image to remain when cleanup disabled")
		}
	}

	// Generated images never expire by default; unmark to exercise override cleanup.
	svc.SetNeverExpire([]string{entry.Path}, false)
	hours := 24
	res := svc.RetentionCleanup(context.Background(), &hours, false)
	if res["enabled"] != true || res["removed"] != 1 || res["retention_hours"] != 24 {
		t.Fatalf("expected explicit override cleanup, got %+v", res)
	}
	if svc.QueryGallery("", "", "", "", 1, 24).Total != 0 {
		t.Fatalf("expected old image to be removed with explicit override")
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
	imageDB, err := imagedb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer imageDB.Close()
	svc, err := NewService(dir, imageDB, settingsSvc)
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
	if err := imageDB.GORM.Model(&imagedb.ImageAsset{}).Where("1 = 1").UpdateColumn("sha256", "").Error; err != nil {
		t.Fatal(err)
	}
	reloaded, err := NewService(dir, imageDB, settingsSvc)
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
	imageDB, err := imagedb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer imageDB.Close()
	svc, err := NewService(dir, imageDB, settingsSvc)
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

func TestGeneratedImagesNeverExpireByDefault(t *testing.T) {
	dir := t.TempDir()
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(dir, "never.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	settingsSvc, err := settings.NewService(db.GORM)
	if err != nil {
		t.Fatal(err)
	}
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
	img.Set(0, 0, color.RGBA{G: 255, A: 255})
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	entry, _, err := svc.Save(context.Background(), buf.Bytes(), "png")
	if err != nil {
		t.Fatal(err)
	}
	if !entry.NeverExpire {
		t.Fatalf("expected generated image to never expire by default, got %+v", entry)
	}

	old := time.Now().UTC().Add(-72 * time.Hour).Format(time.RFC3339)
	svc.mu.Lock()
	e := svc.index[entry.Path]
	e.CreatedAt = old
	svc.index[entry.Path] = e
	if err := svc.saveIndexLocked(); err != nil {
		svc.mu.Unlock()
		t.Fatal(err)
	}
	svc.mu.Unlock()

	page := svc.QueryGallery("", "", "", "", 1, 24)
	if len(page.Items) != 1 || !page.Items[0].NeverExpire || page.Items[0].Expired {
		t.Fatalf("expected gallery item marked never-expire, got %+v", page.Items)
	}
	hours := 24
	res := svc.RetentionCleanup(context.Background(), &hours, false)
	if res["removed"] != 0 || svc.QueryGallery("", "", "", "", 1, 24).Total != 1 {
		t.Fatalf("expected never-expire image to survive retention cleanup, got %+v", res)
	}

	// Unmarking restores normal retention behavior.
	svc.SetNeverExpire([]string{entry.Path}, false)
	res = svc.RetentionCleanup(context.Background(), &hours, false)
	if res["removed"] != 1 || svc.QueryGallery("", "", "", "", 1, 24).Total != 0 {
		t.Fatalf("expected unmarked old image to be cleaned, got %+v", res)
	}
}

func TestExistingImagesBackfilledNeverExpireOnce(t *testing.T) {
	dir := t.TempDir()
	imageDB, err := imagedb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	row := imagedb.ImageAsset{
		Path: "2026-01-01/legacy.png", ID: "legacy", Filename: "legacy.png",
		SizeBytes: 10, CreatedAt: "2026-01-01T00:00:00Z", Date: "2026-01-01",
		MimeType: "image/png", Local: true, NeverExpire: false,
	}
	if err := imageDB.GORM.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	// Simulate a database created before the backfill existed.
	if err := imageDB.GORM.Where("key = ?", "never_expire_backfill_v1").
		Delete(&imagedb.Meta{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := imageDB.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen: existing images are marked never-expire exactly once.
	imageDB, err = imagedb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got imagedb.ImageAsset
	if err := imageDB.GORM.First(&got, "path = ?", row.Path).Error; err != nil {
		t.Fatal(err)
	}
	if !got.NeverExpire {
		t.Fatalf("expected existing image backfilled to never-expire, got %+v", got)
	}
	// A later explicit unmark must survive restarts.
	if err := imageDB.GORM.Model(&imagedb.ImageAsset{}).Where("path = ?", row.Path).
		UpdateColumn("never_expire", false).Error; err != nil {
		t.Fatal(err)
	}
	if err := imageDB.Close(); err != nil {
		t.Fatal(err)
	}
	imageDB, err = imagedb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer imageDB.Close()
	if err := imageDB.GORM.First(&got, "path = ?", row.Path).Error; err != nil {
		t.Fatal(err)
	}
	if got.NeverExpire {
		t.Fatalf("expected explicit unmark to survive restart, got %+v", got)
	}
}
