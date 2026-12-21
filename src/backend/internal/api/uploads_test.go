package api

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"chatgpt2api/internal/api/httpx"
	"chatgpt2api/internal/domain/auth"
	"chatgpt2api/internal/domain/upload"
)

var uploadPNG = append([]byte("\x89PNG\r\n\x1a\n"), []byte("api-payload")...)

func uploadRequest(t *testing.T, field, filename string, data []byte) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile(field, filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/uploads", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

func withIdentity(req *http.Request, id *auth.Identity) *http.Request {
	return req.WithContext(httpx.WithIdentity(req.Context(), id))
}

func TestUploadAndReadHandlers(t *testing.T) {
	deps := Dependencies{Upload: upload.NewService(t.TempDir())}
	owner := &auth.Identity{ID: "uk_a", Role: "user", Capabilities: auth.Capabilities{Studio: true}}
	other := &auth.Identity{ID: "uk_b", Role: "user", Capabilities: auth.Capabilities{Studio: true}}
	admin := &auth.Identity{ID: "admin", Role: "admin", Capabilities: auth.Capabilities{AdminConsole: true, Studio: true}}

	rec := httptest.NewRecorder()
	deps.handleUploadCreate(rec, withIdentity(uploadRequest(t, "file", "ref.png", uploadPNG), owner))
	if rec.Code != http.StatusOK {
		t.Fatalf("upload status %d body %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		URL         string `json:"url"`
		Name        string `json:"name"`
		ContentType string `json:"content_type"`
		Size        int64  `json:"size"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(resp.URL, "/api/uploads/") || resp.Name == "" || resp.ContentType != "image/png" || resp.Size != int64(len(uploadPNG)) {
		t.Fatalf("unexpected upload response %+v", resp)
	}

	read := func(id *auth.Identity, name string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/uploads/"+name, nil)
		rec := httptest.NewRecorder()
		deps.handleUploadRead(rec, withIdentity(req, id), name)
		return rec
	}
	if rec := read(owner, resp.Name); rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), uploadPNG) {
		t.Fatalf("owner read %d %q", rec.Code, rec.Body.String())
	} else if ct := rec.Header().Get("Content-Type"); ct != "image/png" {
		t.Fatalf("content type %q", ct)
	}
	if rec := read(other, resp.Name); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-owner read status %d", rec.Code)
	}
	if rec := read(admin, resp.Name); rec.Code != http.StatusOK {
		t.Fatalf("admin read status %d", rec.Code)
	}
	if rec := read(owner, "../"+resp.Name); rec.Code != http.StatusNotFound && rec.Code != http.StatusBadRequest {
		t.Fatalf("traversal read status %d", rec.Code)
	}
}

func TestUploadHandlerRejectsBadTypeAndOversize(t *testing.T) {
	deps := Dependencies{Upload: upload.NewService(t.TempDir())}
	owner := &auth.Identity{ID: "uk_a", Role: "user", Capabilities: auth.Capabilities{Studio: true}}

	rec := httptest.NewRecorder()
	deps.handleUploadCreate(rec, withIdentity(uploadRequest(t, "file", "x.png", []byte("plain text")), owner))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("non-image status %d body %s", rec.Code, rec.Body.String())
	}

	big := make([]byte, upload.MaxBytes+1)
	copy(big, uploadPNG)
	rec = httptest.NewRecorder()
	deps.handleUploadCreate(rec, withIdentity(uploadRequest(t, "file", "big.png", big), owner))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize status %d body %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	deps.handleUploadCreate(rec, withIdentity(httptest.NewRequest(http.MethodPost, "/api/uploads", strings.NewReader("{}")), owner))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("non-multipart status %d", rec.Code)
	}
}

func TestResolveImageSourceStringUploadPrefix(t *testing.T) {
	store := upload.NewService(t.TempDir())
	res, err := store.Save("uk_a", uploadPNG)
	if err != nil {
		t.Fatal(err)
	}
	deps := imageSourceDeps{uploads: store, ownerID: "uk_a", baseURL: "https://example.com/app"}
	for _, raw := range []string{res.URL, "/app" + res.URL, "https://example.com" + res.URL, "https://example.com/app" + res.URL} {
		data, ref, err := resolveImageSourceStringRef(context.Background(), raw, deps, "", false)
		if err != nil || !bytes.Equal(data, uploadPNG) || ref != res.URL {
			t.Fatalf("resolve %q: ref=%q err=%v", raw, ref, err)
		}
	}
	// External host with /api/uploads/ path must never read local uploads.
	if _, _, err := resolveImageSourceStringRef(context.Background(), "http://127.0.0.1:1"+res.URL, deps, "", false); err == nil {
		t.Fatal("external upload URL must not resolve locally")
	}
	// Cross-owner must fail.
	otherDeps := imageSourceDeps{uploads: store, ownerID: "uk_b"}
	if _, _, err := resolveImageSourceStringRef(context.Background(), res.URL, otherDeps, "", false); err == nil {
		t.Fatal("cross-owner upload source must fail")
	}
	// Admin may read any owner's upload.
	adminDeps := imageSourceDeps{uploads: store, ownerID: "admin", isAdmin: true}
	if data, _, err := resolveImageSourceStringRef(context.Background(), res.URL, adminDeps, "", false); err != nil || !bytes.Equal(data, uploadPNG) {
		t.Fatalf("admin resolve err=%v", err)
	}
	// Traversal under the prefix is an error, not a base64 fallback.
	if _, _, err := resolveImageSourceStringRef(context.Background(), "/api/uploads/../../secret", deps, "", false); err == nil {
		t.Fatal("traversal upload source must fail")
	}
}
