package chatgpt

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/settings"
)

func TestUpstreamErrorPrepareRejectedClassification(t *testing.T) {
	if err := newUpstreamError(http.StatusUnprocessableEntity, []byte(`{"detail":"bad body"}`)); !err.PrepareRejected {
		t.Fatalf("422 must be prepare-rejected: %+v", err)
	}
	if err := newUpstreamError(http.StatusBadRequest, []byte(`{"detail":"Invalid conversation body"}`)); !err.PrepareRejected {
		t.Fatalf("400 invalid conversation body must be prepare-rejected: %+v", err)
	}
	if err := newUpstreamError(http.StatusBadRequest, []byte(`{"detail":"some other error"}`)); err.PrepareRejected {
		t.Fatalf("generic 400 must not be prepare-rejected: %+v", err)
	}
	if err := newUpstreamError(http.StatusUnauthorized, []byte(`{"detail":"invalid token"}`)); err.PrepareRejected || !err.AuthInvalid {
		t.Fatalf("401 must stay auth-invalid only: %+v", err)
	}
}

func TestUploadImageHTTPErrorIsUpstreamError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"detail":"token expired"}`))
	}))
	defer srv.Close()

	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "upload401.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	settingsSvc, _ := settings.NewService(db.GORM)
	cli := NewClient(settingsSvc)
	cli.SetBaseURL(srv.URL)

	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	_, err = cli.UploadImage(context.Background(), database.UpstreamAccount{AccessToken: "tok"}, "", buf.Bytes(), "ref.png")
	var upErr *UpstreamError
	if !errors.As(err, &upErr) || !upErr.AuthInvalid || upErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected AuthInvalid UpstreamError from upload, got %v", err)
	}
}
