package imagetask

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/account"
	"chatgpt2api/internal/domain/catalog"
	"chatgpt2api/internal/domain/imagestorage"
	"chatgpt2api/internal/domain/proxy"
	"chatgpt2api/internal/domain/settings"
	"chatgpt2api/internal/protocol/filter"
	"chatgpt2api/internal/upstream/chatgpt"
)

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
	imgStoreSvc, _ := imagestorage.NewService(dir, settingsSvc)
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

	svc := NewService(dir, settingsSvc, accSvc, catSvc, imgStoreSvc, filterSvc, upClient)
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
