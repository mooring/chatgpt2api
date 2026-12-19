package webui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmbeddedAndExternalOverride(t *testing.T) {
	h, err := NewHandler("")
	if err != nil {
		t.Fatalf("NewHandler embedded failed: %v", err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/accounts", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ChatGPT2API") {
		t.Fatalf("expected SPA fallback, got %d %q", rec.Code, rec.Body.String())
	}

	recAPI := httptest.NewRecorder()
	h.ServeHTTP(recAPI, httptest.NewRequest(http.MethodGet, "/api/unknown", nil))
	if recAPI.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for /api/*, got %d", recAPI.Code)
	}

	recAsset := httptest.NewRecorder()
	h.ServeHTTP(recAsset, httptest.NewRequest(http.MethodGet, "/assets/missing.js", nil))
	if recAsset.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing asset, got %d", recAsset.Code)
	}

	// Test external directory override
	extDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(extDir, "index.html"), []byte("<html>external-ui</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	hExt, err := NewHandler(extDir)
	if err != nil {
		t.Fatalf("NewHandler external failed: %v", err)
	}
	recExt := httptest.NewRecorder()
	hExt.ServeHTTP(recExt, httptest.NewRequest(http.MethodGet, "/", nil))
	if recExt.Code != http.StatusOK || !strings.Contains(recExt.Body.String(), "external-ui") {
		t.Fatalf("expected external override, got %d %q", recExt.Code, recExt.Body.String())
	}
}
