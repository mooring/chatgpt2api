package app

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"chatgpt2api/internal/config"
)

func TestFullApplicationHTTPIntegration(t *testing.T) {
	dataDir := t.TempDir()
	cfg := &config.BootstrapConfig{
		Host:        "127.0.0.1",
		Port:        3000,
		AuthKey:     "integration-admin-key",
		DatabaseURL: "sqlite:///" + filepath.ToSlash(filepath.Join(dataDir, "app.db")),
		DataDir:     dataDir,
		LogLevel:    "info",
	}

	application, err := New(cfg)
	if err != nil {
		t.Fatalf("app.New failed: %v", err)
	}
	application.StartBackground()
	defer application.Shutdown()

	doReq := func(method, path string, body any, token string) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rdr = bytes.NewReader(raw)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rdr)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		application.Handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. Public /version and SPA index
	if rec := doReq(http.MethodGet, "/version", nil, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "version") {
		t.Fatalf("/version failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(http.MethodGet, "/", nil, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<!doctype html>") {
		t.Fatalf("SPA root failed: %d", rec.Code)
	}

	// 2. Removed online-update endpoints MUST return 404
	for _, removed := range []string{"/api/system/update-status", "/api/system/update-task", "/api/system/update"} {
		method := http.MethodGet
		if removed == "/api/system/update" {
			method = http.MethodPost
		}
		if rec := doReq(method, removed, nil, cfg.AuthKey); rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for removed route %s, got %d", removed, rec.Code)
		}
	}

	// 3. Auth login & status
	if rec := doReq(http.MethodPost, "/auth/login", nil, cfg.AuthKey); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"admin_console":true`) {
		t.Fatalf("/auth/login failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(http.MethodGet, "/auth/status", nil, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"authenticated":false`) {
		t.Fatalf("/auth/status anon failed: %d %s", rec.Code, rec.Body.String())
	}

	// 4. Settings GET + PATCH
	recSettings := doReq(http.MethodGet, "/api/settings", nil, cfg.AuthKey)
	if recSettings.Code != http.StatusOK {
		t.Fatalf("GET /api/settings failed: %d %s", recSettings.Code, recSettings.Body.String())
	}
	var sv map[string]any
	_ = json.Unmarshal(recSettings.Body.Bytes(), &sv)
	rev, _ := sv["revision"].(string)
	recPatch := doReq(http.MethodPatch, "/api/settings", map[string]any{
		"revision":             rev,
		"image_upscale_engine": "go_catmullrom",
	}, cfg.AuthKey)
	if recPatch.Code != http.StatusOK || !strings.Contains(recPatch.Body.String(), "go_catmullrom") {
		t.Fatalf("PATCH /api/settings failed: %d %s", recPatch.Code, recPatch.Body.String())
	}

	// 5. Dashboard (verify schema_version=5, runtime_mode=binary, go_version)
	recDash := doReq(http.MethodGet, "/api/dashboard", nil, cfg.AuthKey)
	if recDash.Code != http.StatusOK || !strings.Contains(recDash.Body.String(), `"runtime_mode":"binary"`) || !strings.Contains(recDash.Body.String(), `"go_version"`) {
		t.Fatalf("GET /api/dashboard failed: %d %s", recDash.Code, recDash.Body.String())
	}

	// 6. Model catalog & /v1/models
	if rec := doReq(http.MethodGet, "/api/model-catalog", nil, cfg.AuthKey); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "gpt-image-2.6") {
		t.Fatalf("/api/model-catalog failed: %d", rec.Code)
	}
	if rec := doReq(http.MethodGet, "/v1/models", nil, cfg.AuthKey); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"object":"list"`) {
		t.Fatalf("/v1/models failed: %d", rec.Code)
	}

	// 7. Proxy, Accounts, Prompts, Logs, Monitor, Gallery, ImageTasks, EditableFileTasks
	for _, ep := range []string{
		"/api/proxy/view",
		"/api/proxy/runtime",
		"/api/accounts",
		"/api/account-groups",
		"/api/auth/users",
		"/api/cpa/pools",
		"/api/sub2api/servers",
		"/api/prompts",
		"/api/logs",
		"/api/monitor/realtime",
		"/api/images",
		"/api/images/storage",
		"/api/image-tasks",
		"/v1/editable-file-tasks",
		"/api/third-party-apps",
	} {
		if rec := doReq(http.MethodGet, ep, nil, cfg.AuthKey); rec.Code != http.StatusOK {
			t.Fatalf("GET %s failed: %d %s", ep, rec.Code, rec.Body.String())
		}
	}

	// 8. Import browser conversation history images into the gallery with hash deduplication
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, color.RGBA{R: 12, G: 34, B: 56, A: 255})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBuf.Bytes())
	recImport := doReq(http.MethodPost, "/api/images/import", map[string]any{"images": []string{dataURL}}, cfg.AuthKey)
	if recImport.Code != http.StatusOK || !strings.Contains(recImport.Body.String(), `"imported":1`) {
		t.Fatalf("POST /api/images/import failed: %d %s", recImport.Code, recImport.Body.String())
	}
	recImportDup := doReq(http.MethodPost, "/api/images/import", map[string]any{"images": []string{dataURL}}, cfg.AuthKey)
	if recImportDup.Code != http.StatusOK || !strings.Contains(recImportDup.Body.String(), `"duplicated":1`) || !strings.Contains(recImportDup.Body.String(), `"imported":0`) {
		t.Fatalf("duplicate POST /api/images/import failed: %d %s", recImportDup.Code, recImportDup.Body.String())
	}
	recImportBad := doReq(http.MethodPost, "/api/images/import", map[string]any{"images": []string{"data:text/plain;base64,aGVsbG8="}}, cfg.AuthKey)
	if recImportBad.Code != http.StatusOK || !strings.Contains(recImportBad.Body.String(), `"failed":1`) || !strings.Contains(recImportBad.Body.String(), "仅支持 data:image") {
		t.Fatalf("invalid POST /api/images/import failed: %d %s", recImportBad.Code, recImportBad.Body.String())
	}
}
