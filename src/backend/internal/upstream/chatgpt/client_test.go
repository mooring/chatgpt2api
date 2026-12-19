package chatgpt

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
	"strings"
	"testing"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/settings"
)

func TestUpstreamQuotaMemoryUploadCodexAndConversationParsing(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	img.Set(0, 0, color.RGBA{R: 100, G: 150, B: 200, A: 255})
	var pngBuf bytes.Buffer
	_ = png.Encode(&pngBuf, img)
	pngB64 := base64.StdEncoding.EncodeToString(pngBuf.Bytes())

	var srv *httptest.Server
	memEnabled := false
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-1", "email": "pro@example.com"})
		case r.URL.Path == "/accounts/check/v4-2023-04-27":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accounts": map[string]any{
					"default": map[string]any{
						"account":     map[string]any{"account_id": "ws-99"},
						"entitlement": map[string]any{"subscription_plan": "chatgptplus"},
					},
				},
			})
		case r.URL.Path == "/conversation/init":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"limits_progress": []map[string]any{
					{"feature_name": "image_gen", "remaining": 18, "reset_after": "2026-12-08T00:00:00Z"},
				},
			})
		case r.URL.Path == "/settings/account_user_setting" && r.Method == http.MethodPatch:
			memEnabled = r.URL.Query().Get("value") == "true"
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/settings/user" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"settings": map[string]any{"m3m": memEnabled}})
		case r.URL.Path == "/memories" && r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/memories" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"memories": []any{}})
		case r.URL.Path == "/files" && r.Method == http.MethodPost:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"file_id":    "file_abc123",
				"upload_url": srv.URL + "/blob-upload",
			})
		case r.URL.Path == "/blob-upload" && r.Method == http.MethodPut:
			w.WriteHeader(http.StatusCreated)
		case r.URL.Path == "/files/file_abc123/uploaded" && r.Method == http.MethodPost:
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/codex/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"type\":\"image_generation_call\",\"result\":\"%s\"}\n\n", pngB64)
			fmt.Fprint(w, "data: [DONE]\n\n")
		case r.URL.Path == "/conversation/conv-ppt-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"mapping": map[string]any{
					"n1": map[string]any{
						"message": map[string]any{
							"id":     "msg-9",
							"author": map[string]any{"role": "assistant"},
							"status": "finished_successfully",
							"content": map[string]any{
								"parts": []string{"Exported sandbox:/mnt/data/deck.pptx and sandbox:/mnt/data/assets.zip"},
							},
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "up.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	settingsSvc, _ := settings.NewService(db.GORM)

	cli := NewClient(settingsSvc)
	cli.SetBaseURL(srv.URL)
	acc := database.UpstreamAccount{AccessToken: "tok", WorkspaceID: "ws-99"}

	// 1. SyncAccount real quota + account_id
	syncOut := cli.SyncAccount(context.Background(), acc, "")
	if syncOut.Error != "" || syncOut.QuotaRemaining != 18 || syncOut.QuotaUnknown || syncOut.AccountID != "ws-99" {
		t.Fatalf("SyncAccount failed: %+v", syncOut)
	}

	// 2. ManageMemory enable + read-back verification + clear
	enOut := cli.ManageMemory(context.Background(), acc, "enable", "")
	if !enOut.Confirmed || enOut.State != "enabled" {
		t.Fatalf("ManageMemory enable failed: %+v", enOut)
	}
	clrOut := cli.ManageMemory(context.Background(), acc, "clear", "")
	if !clrOut.Confirmed || clrOut.Pending {
		t.Fatalf("ManageMemory clear failed: %+v", clrOut)
	}

	// 3. UploadImage 3-step flow
	up, err := cli.UploadImage(context.Background(), acc, "", pngBuf.Bytes(), "test.png")
	if err != nil || up.FileID != "file_abc123" || up.Width != 16 {
		t.Fatalf("UploadImage failed: %+v err=%v", up, err)
	}

	// 4. Codex image SSE
	imgs, err := cli.GenerateCodexImage(context.Background(), acc, "", "a cube", nil)
	if err != nil || len(imgs) != 1 || !bytes.Equal(imgs[0], pngBuf.Bytes()) {
		t.Fatalf("GenerateCodexImage failed: len=%d err=%v", len(imgs), err)
	}

	// 5. GetConversation editable artifacts extraction
	snap, err := cli.GetConversation(context.Background(), acc, "", "conv-ppt-1", "ppt")
	if err != nil || !snap.Terminal || len(snap.Artifacts) != 2 {
		t.Fatalf("GetConversation artifacts failed: %+v err=%v", snap, err)
	}
	if !strings.HasSuffix(snap.Artifacts[0].SandboxPath, ".pptx") && !strings.HasSuffix(snap.Artifacts[1].SandboxPath, ".pptx") {
		t.Fatalf("missing pptx sandbox artifact: %+v", snap.Artifacts)
	}
}

func TestResetSessionStatusCodeRetry(t *testing.T) {
	calls := 0
	var deviceIDs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		deviceIDs = append(deviceIDs, r.Header.Get("OAI-Device-Id"))
		if calls == 1 {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("stale session"))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprintln(w, `data: {"conversation_id":"conv-retry","message":{"id":"m1","author":{"role":"assistant"},"content":{"parts":["recovered"]}}}`)
		fmt.Fprintln(w, `data: [DONE]`)
	}))
	defer srv.Close()

	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "reset.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	settingsSvc, _ := settings.NewService(db.GORM)

	cli := NewClient(settingsSvc)
	cli.SetBaseURL(srv.URL)
	res, err := cli.StreamConversation(context.Background(), database.UpstreamAccount{AccessToken: "tok", DeviceID: "fixed-device-id"}, "", ConversationRequest{
		Model:    "gpt-5.6",
		Messages: []ConversationMessage{{Role: "user", Content: "hi"}},
	}, nil)
	if err != nil || res.Text != "recovered" || calls != 2 {
		t.Fatalf("expected session reset retry to recover, got calls=%d res=%+v err=%v", calls, res, err)
	}
	if len(deviceIDs) != 2 || deviceIDs[0] != "fixed-device-id" || deviceIDs[1] != "fixed-device-id" {
		t.Fatalf("expected fixed OAI-Device-Id on retry, got %v", deviceIDs)
	}
}

func TestBuildHeadersStableDeviceID(t *testing.T) {
	cli := &Client{}
	cfg := settings.DefaultValues()

	acc := database.UpstreamAccount{AccessToken: "tok"}
	first := cli.buildHeaders(acc, cfg)["OAI-Device-Id"]
	second := cli.buildHeaders(acc, cfg)["OAI-Device-Id"]
	if first == "" || first != second {
		t.Fatalf("expected stable fallback OAI-Device-Id, got %q and %q", first, second)
	}

	acc.DeviceID = "persisted-device-id"
	if got := cli.buildHeaders(acc, cfg)["OAI-Device-Id"]; got != "persisted-device-id" {
		t.Fatalf("expected persisted OAI-Device-Id, got %q", got)
	}
}
