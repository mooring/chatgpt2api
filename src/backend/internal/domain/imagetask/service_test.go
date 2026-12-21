package imagetask

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/account"
	"chatgpt2api/internal/domain/catalog"
	"chatgpt2api/internal/domain/imagestorage"
	"chatgpt2api/internal/domain/proxy"
	"chatgpt2api/internal/domain/settings"
	"chatgpt2api/internal/imagedb"
	"chatgpt2api/internal/protocol/filter"
	"chatgpt2api/internal/upstream/chatgpt"
)

func TestProcessAndSaveImageStoresBase64WithMatchingExtension(t *testing.T) {
	dir := t.TempDir()
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(dir, "save-image.db"))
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
	storageSvc, err := imagestorage.NewService(dir, imageDB, settingsSvc)
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{settingsSvc: settingsSvc, storageSvc: storageSvc}

	jpegImg := image.NewRGBA(image.Rect(0, 0, 8, 8))
	jpegImg.Set(0, 0, color.RGBA{R: 200, A: 255})
	var jpegBuf bytes.Buffer
	if err := jpeg.Encode(&jpegBuf, jpegImg, nil); err != nil {
		t.Fatal(err)
	}
	jpgAsset, err := svc.processAndSaveImage(context.Background(), jpegBuf.Bytes(), "auto", "", "jpeg prompt")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(jpgAsset.Path, ".jpg") || jpgAsset.MimeType != "image/jpeg" || jpgAsset.URL == "" || jpgAsset.B64JSON == "" {
		t.Fatalf("expected jpeg asset with .jpg path and base64, got %+v", jpgAsset)
	}
	decoded, err := base64.StdEncoding.DecodeString(jpgAsset.B64JSON)
	if err != nil || !bytes.Equal(decoded, jpegBuf.Bytes()) {
		t.Fatalf("expected stored base64 to match saved jpeg bytes, err=%v", err)
	}

	pngImg := image.NewRGBA(image.Rect(0, 0, 8, 8))
	pngImg.Set(0, 0, color.RGBA{G: 200, A: 255})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, pngImg); err != nil {
		t.Fatal(err)
	}
	pngAsset, err := svc.processAndSaveImage(context.Background(), pngBuf.Bytes(), "auto", "", "png prompt")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(pngAsset.Path, ".png") || pngAsset.MimeType != "image/png" || pngAsset.B64JSON == "" {
		t.Fatalf("expected png asset with .png path and base64, got %+v", pngAsset)
	}
	if _, err := os.Stat(filepath.Join(dir, "images", filepath.FromSlash(pngAsset.Path))); err != nil {
		t.Fatalf("expected saved png file on disk: %v", err)
	}
}

func TestSaveConversationImagesDownloadsAndStores(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, color.RGBA{B: 220, A: 255})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/files/file-chat-img/download":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"download_url":"` + srv.URL + `/blob/chat-img"}`))
		case "/blob/chat-img":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBuf.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(dir, "save-chat-image.db"))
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
	storageSvc, err := imagestorage.NewService(dir, imageDB, settingsSvc)
	if err != nil {
		t.Fatal(err)
	}
	upClient := chatgpt.NewClient(settingsSvc)
	upClient.SetBaseURL(srv.URL)
	svc := &Service{settingsSvc: settingsSvc, storageSvc: storageSvc, upstream: upClient}

	assets, err := svc.SaveConversationImages(context.Background(), database.UpstreamAccount{AccessToken: "tok"}, "", []string{"file-chat-img", "file-chat-img", " "}, "draw a blue dot")
	if err != nil {
		t.Fatal(err)
	}
	if len(assets) != 1 {
		t.Fatalf("expected one saved asset, got %+v", assets)
	}
	asset := assets[0]
	if asset.URL == "" || !strings.HasSuffix(asset.Path, ".png") || asset.MimeType != "image/png" || asset.B64JSON == "" {
		t.Fatalf("unexpected saved conversation asset: %+v", asset)
	}
	savedPath := filepath.Join(dir, "images", filepath.FromSlash(asset.Path))
	if data, err := os.ReadFile(savedPath); err != nil || !bytes.Equal(data, pngBuf.Bytes()) {
		t.Fatalf("expected saved conversation image on disk, err=%v", err)
	}
	var stored imagedb.ImageAsset
	if err := imageDB.GORM.Where("path = ?", asset.Path).First(&stored).Error; err != nil {
		t.Fatalf("expected image catalog row for conversation image: %v", err)
	}
}

func TestLoadFromDatabaseNormalizesInterruptedTaskContract(t *testing.T) {
	dir := t.TempDir()
	imageDB, err := imagedb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer imageDB.Close()
	row := imagedb.ImageTask{
		ID:             "task-interrupted",
		Status:         "running",
		Terminal:       false,
		Mode:           "generate",
		Model:          "codex-gpt-image-2",
		Size:           "auto",
		Quality:        "auto",
		StageCode:      "generating",
		StageLabel:     "正在生成图像",
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
		UpdatedAt:      time.Now().UTC().Format(time.RFC3339),
		RequestedCount: 1,
		PendingCount:   1,
		ResultsJSON:    "[]",
		ActionsJSON:    "{}",
	}
	if err := imageDB.GORM.Save(&row).Error; err != nil {
		t.Fatal(err)
	}
	svc := &Service{imageDB: imageDB, tasks: map[string]*ImageTaskRow{}}
	svc.loadFromDatabase()
	task := svc.tasks["task-interrupted"]
	if task == nil || !task.Terminal || task.Status != "failed" || task.PendingCount != 0 || task.FailedCount != 1 {
		t.Fatalf("unexpected interrupted task projection: %+v", task)
	}
	var persisted imagedb.ImageTask
	if err := imageDB.GORM.Where("id = ?", "task-interrupted").First(&persisted).Error; err != nil {
		t.Fatal(err)
	}
	if !persisted.Terminal || persisted.Status != "failed" || persisted.PendingCount != 0 {
		t.Fatalf("interrupted task was not persisted as failed terminal: %+v", persisted)
	}
}

func TestMultiImageGenerationAndAutoPushGenBox(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, color.RGBA{G: 200, A: 255})
	var pngBuf bytes.Buffer
	_ = png.Encode(&pngBuf, img)
	b64PNG := base64.StdEncoding.EncodeToString(pngBuf.Bytes())

	var codexCalls atomic.Int32
	mockUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		codexCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, "data: {\"type\":\"image_generation_call\",\"result\":\"%s\"}\n\n", b64PNG)
		fmt.Fprintln(w, "data: [DONE]")
	}))
	defer mockUp.Close()

	var genboxPushes atomic.Int32
	mockGenBox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/sync/push" && r.Method == http.MethodPost {
			genboxPushes.Add(1)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer mockGenBox.Close()

	dir := t.TempDir()
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(dir, "imgtask.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	settingsSvc, _ := settings.NewService(db.GORM)
	patchBytes, _ := json.Marshal(map[string]any{
		"revision":                  settingsSvc.GetView().Revision,
		"image_account_concurrency": 3,
		"genbox_push": map[string]any{
			"enabled":                true,
			"base_url":               mockGenBox.URL,
			"source_id":              "test-node",
			"timeout_secs":           10,
			"auto_push_after_studio": true,
		},
	})
	if _, err := settingsSvc.Patch(patchBytes); err != nil {
		t.Fatalf("settings patch failed: %v", err)
	}

	proxySvc := proxy.NewService(db.GORM, settingsSvc)
	accSvc := account.NewService(db.GORM, settingsSvc, proxySvc)
	catSvc := catalog.NewService(settingsSvc)
	imageDB, _ := imagedb.Open(dir)
	defer imageDB.Close()
	imgStoreSvc, _ := imagestorage.NewService(dir, imageDB, settingsSvc)
	filterSvc := filter.NewService(settingsSvc)
	upClient := chatgpt.NewClient(settingsSvc)
	upClient.SetBaseURL(mockUp.URL)
	accSvc.SetUpstreamOps(upClient)

	_, err = accSvc.ImportAccounts(context.Background(), []account.ImportInput{
		{AccessToken: "tok-1", Email: "img1@example.com"},
		{AccessToken: "tok-2", Email: "img2@example.com"},
	}, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}

	svc := NewService(imageDB, settingsSvc, accSvc, catSvc, imgStoreSvc, filterSvc, upClient)
	svc.Start()
	defer svc.Stop()

	// 1. Direct GenerateSync with N=2 should produce 2 assets and 2 slot attempts
	res, err := svc.GenerateSync(context.Background(), GenerateRequest{
		OwnerID:        "admin",
		Mode:           "generate",
		Prompt:         "a green pixel",
		Model:          "codex-gpt-image-2",
		N:              2,
		ResponseFormat: "url",
	})
	if err != nil || len(res.Assets) != 2 || len(res.AttemptLogs) != 2 {
		t.Fatalf("expected 2 assets and 2 attempt logs, got assets=%d logs=%d err=%v", len(res.Assets), len(res.AttemptLogs), err)
	}
	for _, asset := range res.Assets {
		if asset.URL == "" || asset.Path == "" || asset.B64JSON == "" {
			t.Fatalf("expected stored asset to include url, path and base64, got %+v", asset)
		}
	}

	// 2. Async Studio task should auto-push to GenBox
	row, err := svc.Submit(GenerateRequest{
		ClientTaskID: "studio-task-1",
		OwnerID:      "admin",
		Mode:         "generate",
		Prompt:       "auto push test",
		Model:        "codex-gpt-image-2",
		N:            1,
	})
	if err != nil || row.ID != "studio-task-1" {
		t.Fatalf("Submit failed: %+v err=%v", row, err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if genboxPushes.Load() >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if genboxPushes.Load() < 1 {
		t.Fatalf("expected AutoPushAfterStudio to push to GenBox, got %d pushes", genboxPushes.Load())
	}
}
