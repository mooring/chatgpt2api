// Package upload owns reference-image uploads: content-addressed files
// under <DATA_DIR>/uploads/<sha256(ownerID)>/<sha256(content)>.<ext>,
// served only to their owner (or an admin) and expired after TTL.
package upload

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	// MaxBytes is the per-file upload limit (10MB).
	MaxBytes = 10 << 20
	// TTL is how long an upload lives after its last (re-)upload.
	TTL = 7 * 24 * time.Hour
	// URLPrefix is the authenticated read route prefix.
	URLPrefix = "/api/uploads/"
)

var (
	ErrNotFound        = errors.New("upload not found")
	ErrTooLarge        = errors.New("upload exceeds 10MB limit")
	ErrUnsupportedType = errors.New("unsupported image type")
	ErrInvalidName     = errors.New("invalid upload name")
	ErrInvalidOwner    = errors.New("invalid upload owner")
)

var nameRe = regexp.MustCompile(`^[0-9a-f]{64}\.(png|jpg|webp|gif)$`)

// ValidName reports whether name is a content-addressed upload file name.
// Anything else (separators, traversal, other extensions) is rejected, so a
// valid name can never escape the owner directory.
func ValidName(name string) bool { return nameRe.MatchString(name) }

// OwnerDirName isolates owners on disk without exposing the raw owner id.
func OwnerDirName(ownerID string) string {
	sum := sha256.Sum256([]byte(ownerID))
	return hex.EncodeToString(sum[:])
}

// NameFromURL extracts the upload name from a "/api/uploads/<name>" URL.
func NameFromURL(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, URLPrefix) {
		return "", false
	}
	name := strings.TrimPrefix(s, URLPrefix)
	if !ValidName(name) {
		return "", false
	}
	return name, true
}

// URLForName returns the authenticated read URL for an upload name.
func URLForName(name string) string { return URLPrefix + name }

type Result struct {
	Name        string `json:"name"`
	URL         string `json:"url"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
}

type Service struct {
	root string
}

// NewService roots uploads at <dataDir>/uploads.
func NewService(dataDir string) *Service {
	return &Service{root: filepath.Join(dataDir, "uploads")}
}

func (s *Service) Root() string { return s.root }

// DetectType sniffs PNG/JPEG/WebP/GIF by magic bytes; the client-supplied
// filename and Content-Type are never trusted.
func DetectType(data []byte) (ext, contentType string, ok bool) {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return ".png", "image/png", true
	case bytes.HasPrefix(data, []byte("\xff\xd8\xff")):
		return ".jpg", "image/jpeg", true
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return ".webp", "image/webp", true
	case bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")):
		return ".gif", "image/gif", true
	default:
		return "", "", false
	}
}

func contentTypeForName(name string) string {
	switch filepath.Ext(name) {
	case ".png":
		return "image/png"
	case ".jpg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	default:
		return "application/octet-stream"
	}
}

// Save stores data under the owner's directory, addressed by content hash.
// Re-uploading identical content dedupes to the same file and refreshes its
// TTL. Writes are atomic (temp file + rename) within the owner directory.
func (s *Service) Save(ownerID string, data []byte) (Result, error) {
	if strings.TrimSpace(ownerID) == "" {
		return Result{}, ErrInvalidOwner
	}
	if len(data) > MaxBytes {
		return Result{}, ErrTooLarge
	}
	ext, contentType, ok := DetectType(data)
	if !ok {
		return Result{}, ErrUnsupportedType
	}
	sum := sha256.Sum256(data)
	name := hex.EncodeToString(sum[:]) + ext
	dir := filepath.Join(s.root, OwnerDirName(ownerID))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Result{}, fmt.Errorf("create upload dir: %w", err)
	}
	path := filepath.Join(dir, name)
	if _, err := os.Stat(path); err == nil {
		now := time.Now()
		_ = os.Chtimes(path, now, now)
		return Result{Name: name, URL: URLForName(name), ContentType: contentType, Size: int64(len(data))}, nil
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return Result{}, fmt.Errorf("create upload temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return Result{}, err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return Result{}, fmt.Errorf("write upload: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return Result{}, err
	}
	if err := os.Rename(tmpName, path); err != nil {
		// A concurrent identical upload may have won the rename; that is
		// the same content by construction.
		if _, statErr := os.Stat(path); statErr != nil {
			return Result{}, fmt.Errorf("store upload: %w", err)
		}
		now := time.Now()
		_ = os.Chtimes(path, now, now)
	}
	return Result{Name: name, URL: URLForName(name), ContentType: contentType, Size: int64(len(data))}, nil
}

// SaveRef is Save returning only the upload URL (imagetask seam).
func (s *Service) SaveRef(ownerID string, data []byte) (string, error) {
	res, err := s.Save(ownerID, data)
	if err != nil {
		return "", err
	}
	return res.URL, nil
}

// Read returns an upload's bytes. Only the owner may read it, unless
// isAdmin, in which case every owner directory is searched. Cross-owner
// reads report ErrNotFound so existence is not leaked.
func (s *Service) Read(ownerID string, isAdmin bool, name string) ([]byte, string, error) {
	if !ValidName(name) {
		return nil, "", ErrInvalidName
	}
	if strings.TrimSpace(ownerID) != "" {
		data, err := os.ReadFile(filepath.Join(s.root, OwnerDirName(ownerID), name))
		if err == nil {
			return data, contentTypeForName(name), nil
		}
		if !os.IsNotExist(err) {
			return nil, "", err
		}
	}
	if isAdmin {
		entries, err := os.ReadDir(s.root)
		if err == nil {
			for _, entry := range entries {
				if !entry.IsDir() {
					continue
				}
				data, err := os.ReadFile(filepath.Join(s.root, entry.Name(), name))
				if err == nil {
					return data, contentTypeForName(name), nil
				}
			}
		}
	}
	return nil, "", ErrNotFound
}

// CleanupExpired removes uploads whose mtime is older than TTL (7 days),
// across all owners, plus owner directories left empty. It is independent
// of the gallery/log retention settings. Dry-run only reports.
func (s *Service) CleanupExpired(now time.Time, dryRun bool) (removed int, removedBytes int64, err error) {
	owners, err := os.ReadDir(s.root)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, 0, nil
		}
		return 0, 0, err
	}
	cutoff := now.Add(-TTL)
	for _, owner := range owners {
		if !owner.IsDir() {
			continue
		}
		dir := filepath.Join(s.root, owner.Name())
		files, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		remaining := 0
		for _, file := range files {
			if file.IsDir() {
				remaining++
				continue
			}
			info, err := file.Info()
			if err != nil {
				remaining++
				continue
			}
			// Only content-addressed uploads (and stale temp files from
			// crashed writes) are subject to TTL; anything else is left.
			if !ValidName(file.Name()) && !strings.HasPrefix(file.Name(), ".tmp-") {
				remaining++
				continue
			}
			if !info.ModTime().Before(cutoff) {
				remaining++
				continue
			}
			if !dryRun {
				if err := os.Remove(filepath.Join(dir, file.Name())); err != nil {
					remaining++
					continue
				}
			}
			removed++
			removedBytes += info.Size()
		}
		if !dryRun && remaining == 0 {
			_ = os.Remove(dir)
		}
	}
	return removed, removedBytes, nil
}
