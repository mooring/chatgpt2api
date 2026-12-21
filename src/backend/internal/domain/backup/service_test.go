package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/settings"
	"chatgpt2api/internal/imagedb"
)

func TestOpenSSLEncryptDecryptRoundTrip(t *testing.T) {
	plain := []byte("chatgpt2api backup payload — tri-database snapshot!")
	enc, err := EncryptOpenSSL(plain, "strong-passphrase-123")
	if err != nil {
		t.Fatalf("EncryptOpenSSL failed: %v", err)
	}
	if !bytes.HasPrefix(enc, []byte("Salted__")) {
		t.Fatal("missing OpenSSL Salted__ prefix")
	}
	dec, err := DecryptOpenSSL(enc, "strong-passphrase-123")
	if err != nil {
		t.Fatalf("DecryptOpenSSL failed: %v", err)
	}
	if !bytes.Equal(dec, plain) {
		t.Fatalf("decrypted mismatch: got %q, want %q", dec, plain)
	}
	if _, err := DecryptOpenSSL(enc, "wrong-passphrase"); err == nil {
		t.Fatal("expected error with wrong passphrase")
	}
}

func TestBuildArchiveIncludesEditableFilesAndImages(t *testing.T) {
	dataDir := t.TempDir()
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(dataDir, "bk.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	settingsSvc, _ := settings.NewService(db.GORM)
	imageDB, err := imagedb.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer imageDB.Close()
	svc := NewService(db, imageDB, dataDir, settingsSvc)

	_ = os.MkdirAll(filepath.Join(dataDir, "files", "ppt"), 0o755)
	_ = os.WriteFile(filepath.Join(dataDir, "files", "ppt", "deck.pptx"), []byte("pptx-data"), 0o644)
	_ = os.MkdirAll(filepath.Join(dataDir, "images", "2026-12-07"), 0o755)
	_ = os.WriteFile(filepath.Join(dataDir, "images", "2026-12-07", "pic.png"), []byte("png-data"), 0o644)

	cfg := settings.Backup{
		Include: settings.BackupInclude{
			ImageTasks:    true,
			EditableFiles: true,
			Images:        true,
		},
	}
	archive, err := svc.buildArchive(context.Background(), cfg)
	if err != nil {
		t.Fatalf("buildArchive failed: %v", err)
	}

	gr, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	defer gr.Close()
	tr := tar.NewReader(gr)
	entries := map[string]bool{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		entries[hdr.Name] = true
	}
	for _, want := range []string{
		"data/application-database.sqlite3",
		"data/image-data.sqlite3",
		"data/files/ppt/deck.pptx",
		"data/images/2026-12-07/pic.png",
	} {
		if !entries[want] {
			t.Fatalf("missing archive entry %q; got %v", want, entries)
		}
	}
}
