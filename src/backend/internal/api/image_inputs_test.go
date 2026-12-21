package api

import (
	"context"
	"encoding/base64"
	"errors"
	"testing"
)

type fakeLocalImageReader struct {
	calls []string
	data  []byte
}

func (f *fakeLocalImageReader) ReadImage(_ context.Context, rel string) ([]byte, string, string, error) {
	f.calls = append(f.calls, rel)
	if f.data == nil {
		return nil, "", "", errors.New("not found")
	}
	return f.data, "image/png", "a.png", nil
}

func TestResolveImageSourceStringLocalGalleryPaths(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		baseURL string
		wantRel string
	}{
		{"relative path", "/images/2026-12-21/a.png", "", "2026-12-21/a.png"},
		{"same host absolute", "https://example.com/images/2026-12-21/a.png", "https://example.com", "2026-12-21/a.png"},
		{"base path prefix absolute", "https://example.com/app/images/2026-12-21/a.png", "https://example.com/app", "2026-12-21/a.png"},
		{"base path prefix relative", "/app/images/2026-12-21/a.png", "https://example.com/app/", "2026-12-21/a.png"},
		{"plain images path under prefixed base", "/images/2026-12-21/a.png", "https://example.com/app", "2026-12-21/a.png"},
		{"query stripped", "/images/2026-12-21/a.png?v=2", "", "2026-12-21/a.png"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reader := &fakeLocalImageReader{data: []byte("png-bytes")}
			data, err := resolveImageSourceString(context.Background(), tc.raw,
				imageSourceDeps{local: reader, baseURL: tc.baseURL}, "", false)
			if err != nil {
				t.Fatalf("resolve local image: %v", err)
			}
			if string(data) != "png-bytes" || len(reader.calls) != 1 || reader.calls[0] != tc.wantRel {
				t.Fatalf("expected local read of %q, got data=%q calls=%v", tc.wantRel, data, reader.calls)
			}
		})
	}
}

func TestResolveImageSourceStringExternalHostNeverReadsLocal(t *testing.T) {
	reader := &fakeLocalImageReader{data: []byte("local-bytes")}
	// Protocol-relative external URL containing /images/ must not read local storage.
	if _, err := resolveImageSourceString(context.Background(), "//127.0.0.1:1/images/2026-12-21/a.png",
		imageSourceDeps{local: reader, baseURL: "https://example.com"}, "", false); err == nil {
		t.Fatal("expected external protocol-relative source to fail")
	}
	// Absolute external URL containing /images/ goes to the network path, not local storage.
	if _, err := resolveImageSourceString(context.Background(), "http://127.0.0.1:1/images/2026-12-21/a.png",
		imageSourceDeps{local: reader, baseURL: "https://example.com"}, "", false); err == nil {
		t.Fatal("expected external source fetch to fail against closed port")
	}
	if len(reader.calls) != 0 {
		t.Fatalf("external host must never read local storage, calls=%v", reader.calls)
	}
}

func TestResolveImageSourceStringBase64StillWorks(t *testing.T) {
	raw := base64.StdEncoding.EncodeToString([]byte("hello"))
	data, err := resolveImageSourceString(context.Background(), "data:image/png;base64,"+raw,
		imageSourceDeps{local: &fakeLocalImageReader{}, baseURL: "https://example.com"}, "", false)
	if err != nil || string(data) != "hello" {
		t.Fatalf("expected base64 decode, got %q err=%v", data, err)
	}
}
