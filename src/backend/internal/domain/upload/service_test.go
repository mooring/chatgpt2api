package upload

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var (
	pngBytes  = append([]byte("\x89PNG\r\n\x1a\n"), []byte("png-payload")...)
	jpegBytes = append([]byte("\xff\xd8\xff\xe0"), []byte("jpeg-payload")...)
	webpBytes = append([]byte("RIFF\x10\x00\x00\x00WEBP"), []byte("webp-payload")...)
	gifBytes  = append([]byte("GIF89a"), []byte("gif-payload")...)
)

func TestSaveDetectsMagicAndContentAddresses(t *testing.T) {
	svc := NewService(t.TempDir())
	cases := []struct {
		data []byte
		ext  string
		ct   string
	}{
		{pngBytes, ".png", "image/png"},
		{jpegBytes, ".jpg", "image/jpeg"},
		{webpBytes, ".webp", "image/webp"},
		{gifBytes, ".gif", "image/gif"},
	}
	for _, tc := range cases {
		res, err := svc.Save("uk_owner1", tc.data)
		if err != nil {
			t.Fatalf("Save %s: %v", tc.ext, err)
		}
		sum := sha256.Sum256(tc.data)
		wantName := hex.EncodeToString(sum[:]) + tc.ext
		if res.Name != wantName || res.URL != "/api/uploads/"+wantName || res.ContentType != tc.ct || res.Size != int64(len(tc.data)) {
			t.Fatalf("unexpected result %+v want name %s", res, wantName)
		}
		// Owner directory is the sha256 of the owner id, never the raw id.
		ownerSum := sha256.Sum256([]byte("uk_owner1"))
		path := filepath.Join(svc.Root(), hex.EncodeToString(ownerSum[:]), wantName)
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("expected file at owner-hash dir %s: %v", path, err)
		}
	}
}

func TestSaveRejectsNonImageAndOversize(t *testing.T) {
	svc := NewService(t.TempDir())
	if _, err := svc.Save("uk_a", []byte("not an image at all")); !errors.Is(err, ErrUnsupportedType) {
		t.Fatalf("expected ErrUnsupportedType, got %v", err)
	}
	if _, err := svc.Save("uk_a", nil); !errors.Is(err, ErrUnsupportedType) {
		t.Fatalf("expected ErrUnsupportedType for empty, got %v", err)
	}
	big := make([]byte, MaxBytes+1)
	copy(big, pngBytes)
	if _, err := svc.Save("uk_a", big); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("expected ErrTooLarge, got %v", err)
	}
	if _, err := svc.Save("", pngBytes); err == nil {
		t.Fatal("expected error for empty owner")
	}
}

func TestSaveDedupesAndRefreshesTTL(t *testing.T) {
	svc := NewService(t.TempDir())
	first, err := svc.Save("uk_a", pngBytes)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(svc.Root(), OwnerDirName("uk_a"), first.Name)
	old := time.Now().Add(-6 * 24 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	second, err := svc.Save("uk_a", pngBytes)
	if err != nil {
		t.Fatal(err)
	}
	if second.Name != first.Name {
		t.Fatalf("dedupe name mismatch %s vs %s", second.Name, first.Name)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(info.ModTime()) > time.Minute {
		t.Fatalf("re-upload should refresh mtime for TTL, got %v", info.ModTime())
	}
	entries, _ := os.ReadDir(filepath.Join(svc.Root(), OwnerDirName("uk_a")))
	if len(entries) != 1 {
		t.Fatalf("expected 1 deduped file, got %d", len(entries))
	}
}

func TestReadOwnerIsolationAndAdmin(t *testing.T) {
	svc := NewService(t.TempDir())
	res, err := svc.Save("uk_a", pngBytes)
	if err != nil {
		t.Fatal(err)
	}
	data, ct, err := svc.Read("uk_a", false, res.Name)
	if err != nil || !bytes.Equal(data, pngBytes) || ct != "image/png" {
		t.Fatalf("owner read: data=%q ct=%q err=%v", data, ct, err)
	}
	if _, _, err := svc.Read("uk_b", false, res.Name); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-owner read must be ErrNotFound, got %v", err)
	}
	data, _, err = svc.Read("admin", true, res.Name)
	if err != nil || !bytes.Equal(data, pngBytes) {
		t.Fatalf("admin read all: err=%v", err)
	}
	// Same content under another owner is a separate copy.
	if _, err := svc.Save("uk_b", pngBytes); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.Read("uk_b", false, res.Name); err != nil {
		t.Fatalf("second owner own copy read: %v", err)
	}
}

func TestReadRejectsTraversalAndBadNames(t *testing.T) {
	svc := NewService(t.TempDir())
	res, _ := svc.Save("uk_a", pngBytes)
	for _, name := range []string{
		"../" + res.Name,
		"..%2f" + res.Name,
		"../../etc/passwd",
		OwnerDirName("uk_a") + "/" + res.Name,
		strings.Repeat("a", 64) + ".exe",
		strings.Repeat("A", 64) + ".png",
		"short.png",
		"",
	} {
		if _, _, err := svc.Read("uk_a", true, name); err == nil {
			t.Fatalf("name %q must be rejected", name)
		}
	}
	if !ValidName(res.Name) || ValidName("../"+res.Name) {
		t.Fatal("ValidName mismatch")
	}
	if name, ok := NameFromURL("/api/uploads/" + res.Name); !ok || name != res.Name {
		t.Fatalf("NameFromURL = %q %v", name, ok)
	}
	if _, ok := NameFromURL("/api/uploads/../secret"); ok {
		t.Fatal("NameFromURL must reject traversal")
	}
}

func TestCleanupExpiredRemovesOnlyOldFiles(t *testing.T) {
	svc := NewService(t.TempDir())
	oldRes, _ := svc.Save("uk_a", pngBytes)
	newRes, _ := svc.Save("uk_a", jpegBytes)
	otherOld, _ := svc.Save("uk_b", gifBytes)
	now := time.Now()
	stale := now.Add(-TTL - time.Hour)
	for owner, name := range map[string]string{"uk_a": oldRes.Name, "uk_b": otherOld.Name} {
		p := filepath.Join(svc.Root(), OwnerDirName(owner), name)
		if err := os.Chtimes(p, stale, stale); err != nil {
			t.Fatal(err)
		}
	}
	removed, removedBytes, err := svc.CleanupExpired(now, false)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 2 || removedBytes != int64(len(pngBytes)+len(gifBytes)) {
		t.Fatalf("removed=%d bytes=%d", removed, removedBytes)
	}
	if _, _, err := svc.Read("uk_a", false, oldRes.Name); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired file still readable: %v", err)
	}
	if _, _, err := svc.Read("uk_a", false, newRes.Name); err != nil {
		t.Fatalf("fresh file removed: %v", err)
	}
	// Dry run reports without deleting.
	p := filepath.Join(svc.Root(), OwnerDirName("uk_a"), newRes.Name)
	_ = os.Chtimes(p, stale, stale)
	removed, _, err = svc.CleanupExpired(now, true)
	if err != nil || removed != 1 {
		t.Fatalf("dry run removed=%d err=%v", removed, err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("dry run deleted file: %v", err)
	}
}

func TestCleanupExpiredMissingRootIsNoop(t *testing.T) {
	svc := NewService(filepath.Join(t.TempDir(), "does-not-exist"))
	removed, _, err := svc.CleanupExpired(time.Now(), false)
	if err != nil || removed != 0 {
		t.Fatalf("removed=%d err=%v", removed, err)
	}
}
