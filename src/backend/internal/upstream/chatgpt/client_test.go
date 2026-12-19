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

func serveMockSentinel(w http.ResponseWriter, r *http.Request) bool {
	switch r.URL.Path {
	case "/":
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html></html>"))
		return true
	case "/sentinel/chat-requirements/prepare":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"prepare_token":"p","proofofwork":{"required":false}}`))
		return true
	case "/sentinel/chat-requirements/finalize":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"token":"req-token"}`))
		return true
	}
	return false
}

func TestResetSessionStatusCodeRetry(t *testing.T) {
	calls := 0
	var deviceIDs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveMockSentinel(w, r) {
			return
		}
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

func TestUpstreamErrorParsesDetailAndClassifiesForbidden(t *testing.T) {
	raw := []byte(`{"detail":"Unusual activity has been detected from your device. Try again later. (uuid)"}`)
	err := newUpstreamError(http.StatusForbidden, raw)
	if err.Message != "Unusual activity has been detected from your device. Try again later. (uuid)" {
		t.Fatalf("expected parsed detail message, got %q", err.Message)
	}
	if err.AuthInvalid {
		t.Fatal("403 unusual activity must not be treated as a permanent auth failure")
	}
	if !err.RateLimited {
		t.Fatal("403 unusual activity must apply temporary cooldown/account switching")
	}
	if got := err.Error(); strings.Contains(got, `{"detail"`) || !strings.Contains(got, "Unusual activity") {
		t.Fatalf("expected clean detail text in error, got %q", got)
	}

	unauthorized := newUpstreamError(http.StatusUnauthorized, []byte(`{"detail":"invalid token"}`))
	if !unauthorized.AuthInvalid || unauthorized.RateLimited || unauthorized.Message != "invalid token" {
		t.Fatalf("unexpected 401 classification: %+v", unauthorized)
	}
}

func TestStreamConversationPayloadContainsRequiredWebFields(t *testing.T) {
	var payload map[string]any
	var targetPath, targetRoute, requirementToken, sessionID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveMockSentinel(w, r) {
			return
		}
		targetPath = r.Header.Get("X-OpenAI-Target-Path")
		targetRoute = r.Header.Get("X-OpenAI-Target-Route")
		requirementToken = r.Header.Get("OpenAI-Sentinel-Chat-Requirements-Token")
		sessionID = r.Header.Get("OAI-Session-Id")
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, `data: {"conversation_id":"conv-1","message":{"id":"m1","author":{"role":"assistant"},"content":{"parts":["ok"]}}}`)
		fmt.Fprintln(w, `data: [DONE]`)
	}))
	defer srv.Close()

	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "payload.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	settingsSvc, _ := settings.NewService(db.GORM)
	cli := NewClient(settingsSvc)
	cli.SetBaseURL(srv.URL)
	res, err := cli.StreamConversation(context.Background(), database.UpstreamAccount{AccessToken: "tok"}, "", ConversationRequest{
		Model: "gpt-5.6",
		Messages: []ConversationMessage{
			{Role: "system", Content: "be concise"},
			{Role: "user", Content: "hi"},
		},
		HistoryDisabled: true,
	}, nil)
	if err != nil || res.Text != "ok" {
		t.Fatalf("StreamConversation failed: res=%+v err=%v", res, err)
	}
	for _, field := range []string{
		"timezone", "timezone_offset_min", "variant_purpose", "websocket_request_id",
		"force_use_sse", "supported_encodings", "system_hints", "client_contextual_info",
	} {
		if _, ok := payload[field]; !ok {
			t.Fatalf("expected conversation payload field %q, got %+v", field, payload)
		}
	}
	if payload["timezone"] != "Asia/Shanghai" || payload["force_use_sse"] != true {
		t.Fatalf("unexpected conversation payload values: %+v", payload)
	}
	messages, ok := payload["messages"].([]any)
	if !ok || len(messages) != 2 {
		t.Fatalf("expected two role messages, got %+v", payload["messages"])
	}
	if targetPath != "/backend-api/conversation" || targetRoute != "/backend-api/conversation" {
		t.Fatalf("expected conversation target headers, got path=%q route=%q", targetPath, targetRoute)
	}
	if requirementToken != "req-token" {
		t.Fatalf("expected sentinel requirements token header, got %q", requirementToken)
	}
	if sessionID == "" {
		t.Fatal("expected OAI-Session-Id header")
	}
}

func TestStreamConversationImageUsesPictureFlow(t *testing.T) {
	var payload map[string]any
	var conduitToken, targetPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveMockSentinel(w, r) {
			return
		}
		switch r.URL.Path {
		case "/f/conversation/prepare":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"conduit_token":"ct-1"}`))
			return
		case "/f/conversation":
			conduitToken = r.Header.Get("X-Conduit-Token")
			targetPath = r.Header.Get("X-OpenAI-Target-Path")
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("decode image request body: %v", err)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintln(w, `data: {"conversation_id":"conv-img","message":{"id":"m0","author":{"role":"user"},"content":{"content_type":"multimodal_text","parts":[{"content_type":"image_asset_pointer","asset_pointer":"file-service://file-input-ref"}]}}}`)
			fmt.Fprintln(w, `data: {"conversation_id":"conv-img","message":{"id":"m1","author":{"role":"assistant"},"content":{"content_type":"multimodal_text","parts":[{"content_type":"image_asset_pointer","asset_pointer":"file-service://file-img-1"}]}}}`)
			fmt.Fprintln(w, `data: [DONE]`)
			return
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "image-flow.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	settingsSvc, _ := settings.NewService(db.GORM)
	cli := NewClient(settingsSvc)
	cli.SetBaseURL(srv.URL)
	res, err := cli.StreamConversation(context.Background(), database.UpstreamAccount{AccessToken: "tok"}, "", ConversationRequest{
		Model:      "gpt-image-2",
		Messages:   []ConversationMessage{{Role: "user", Content: "draw a cat"}},
		ImageMode:  true,
		References: []UploadedFile{{FileID: "file-input-ref"}},
	}, nil)
	if err != nil {
		t.Fatalf("image StreamConversation failed: %v", err)
	}
	if len(res.ImageFileIDs) != 1 || res.ImageFileIDs[0] != "file-img-1" {
		t.Fatalf("expected image file id, got %+v", res)
	}
	if payload["model"] != "gpt-5-3" || payload["client_prepare_state"] != "sent" {
		t.Fatalf("unexpected image payload: %+v", payload)
	}
	if conduitToken != "ct-1" || targetPath != "/backend-api/f/conversation" {
		t.Fatalf("unexpected image headers: conduit=%q target=%q", conduitToken, targetPath)
	}
}

func TestDownloadAssetReportsOriginalFailureDetail(t *testing.T) {
	var sameOriginAuth string
	var sameOriginTarget string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/files/file-1/download":
			http.Error(w, `{"detail":"download ticket expired"}`, http.StatusForbidden)
		case "/files/file-2/download":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"download_url":"` + srv.URL + `/blob/file-2"}`))
		case "/files/file-3/download":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"download_url":"` + srv.URL + `/backend-api/estuary/content?id=3"}`))
		case "/backend-api/estuary/content":
			sameOriginAuth = r.Header.Get("Authorization")
			sameOriginTarget = r.Header.Get("X-OpenAI-Target-Path")
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("png-bytes"))
		case "/blob/file-2":
			http.Error(w, `{"detail":"asset host denied"}`, http.StatusBadGateway)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "download-error.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	settingsSvc, _ := settings.NewService(db.GORM)
	cli := NewClient(settingsSvc)
	cli.SetBaseURL(srv.URL)

	if _, _, err := cli.DownloadAsset(context.Background(), database.UpstreamAccount{AccessToken: "tok"}, "", "file-1"); err == nil ||
		!strings.Contains(err.Error(), "解析上游图像下载地址失败") || !strings.Contains(err.Error(), "download ticket expired") {
		t.Fatalf("expected translated resolve error with raw detail, got %v", err)
	}
	if _, _, err := cli.DownloadAsset(context.Background(), database.UpstreamAccount{AccessToken: "tok"}, "", "file-2"); err == nil ||
		!strings.Contains(err.Error(), "下载上游图像失败") || !strings.Contains(err.Error(), "asset host denied") || !strings.Contains(err.Error(), "HTTP 502") {
		t.Fatalf("expected translated download error with raw detail, got %v", err)
	}
	data, _, err := cli.DownloadAsset(context.Background(), database.UpstreamAccount{AccessToken: "tok"}, "", "file-3")
	if err != nil || string(data) != "png-bytes" {
		t.Fatalf("expected same-origin download to succeed, data=%q err=%v", data, err)
	}
	if sameOriginAuth != "Bearer tok" || sameOriginTarget != "/backend-api/estuary/content" {
		t.Fatalf("expected same-origin auth and target headers, auth=%q target=%q", sameOriginAuth, sameOriginTarget)
	}
}

func TestMapUpstreamModelSlugUsesCurrentCatalog(t *testing.T) {
	if got := mapUpstreamModelSlug("gpt-6"); got != "gpt-6" {
		t.Fatalf("expected gpt-6 passthrough, got %q", got)
	}
	if got := mapUpstreamModelSlug("gpt-5.6-terra-wm"); got != "gpt-5.6-terra-wm" {
		t.Fatalf("expected current slug passthrough, got %q", got)
	}
	if got := mapUpstreamModelSlug("gpt-5.6"); got != "gpt-5.6-terra-wm" {
		t.Fatalf("expected legacy gpt-5.6 alias mapping, got %q", got)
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
