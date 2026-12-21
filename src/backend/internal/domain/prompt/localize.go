package prompt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Prompt preview images are downloaded at sync time (browser-like request)
// into <dataDir>/prompt-images/ and served from /prompt-images/. They are
// permanent: no retention, TTL, or gallery cleanup ever touches this
// directory, and re-syncs reuse the existing local copy.

func (s *Service) promptImageDir() string {
	if s.dataDir == "" {
		return ""
	}
	return filepath.Join(s.dataDir, "prompt-images")
}

func promptImageName(rawURL, ext string) string {
	sum := sha256.Sum256([]byte(rawURL))
	return hex.EncodeToString(sum[:])[:32] + ext
}

var imageExts = []string{".png", ".jpg", ".webp", ".gif", ".avif", ".svg"}

// existingPromptImage returns the local URL if this source URL was already
// downloaded in an earlier sync.
func (s *Service) existingPromptImage(rawURL string) string {
	dir := s.promptImageDir()
	if dir == "" {
		return ""
	}
	for _, ext := range imageExts {
		name := promptImageName(rawURL, ext)
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil && info.Size() > 0 {
			return "/prompt-images/" + name
		}
	}
	return ""
}

func detectImageExt(data []byte, contentType string) (string, string, bool) {
	switch {
	case len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n":
		return ".png", "image/png", true
	case len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF:
		return ".jpg", "image/jpeg", true
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return ".webp", "image/webp", true
	case len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a"):
		return ".gif", "image/gif", true
	case len(data) >= 12 && string(data[4:8]) == "ftyp" && (string(data[8:12]) == "avif" || string(data[8:12]) == "avis"):
		return ".avif", "image/avif", true
	}
	head := strings.TrimSpace(string(data[:min(len(data), 256)]))
	if strings.HasPrefix(head, "<svg") || (strings.HasPrefix(head, "<?xml") && strings.Contains(head, "<svg")) {
		return ".svg", "image/svg+xml", true
	}
	return "", "", false
}

// localizeItemImages downloads every remote preview/reference image and
// rewrites the item to the local address. A failed download leaves the
// display address blank (never the network URL) and keeps the source in
// PreviewSource so the next sync retries. Returns localized/failed counts
// over distinct URLs.
// resolvePreviewURL turns a relative preview path into an absolute URL
// against the prompt-source document URL. Bundled-library previews use the
// banana-prompt-quicker site path, whose images live in that GitHub repo.
func resolvePreviewURL(raw, baseURL string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || isRemoteURL(raw) || strings.HasPrefix(raw, "/prompt-images/") {
		return raw
	}
	if strings.HasPrefix(raw, "/banana-prompt-quicker/") {
		return "https://cdn.jsdelivr.net/gh/glidea/banana-prompt-quicker@main/" + strings.TrimPrefix(raw, "/banana-prompt-quicker/")
	}
	if base, err := url.Parse(baseURL); err == nil && base.Host != "" {
		if ref, err := url.Parse(raw); err == nil {
			return base.ResolveReference(ref).String()
		}
	}
	return raw
}

// LocalizeBundled downloads bundled-library preview images locally.
func (s *Service) LocalizeBundled(ctx context.Context) {
	s.mu.Lock()
	items := s.bundledItems
	s.mu.Unlock()
	if len(items) == 0 {
		return
	}
	s.localizeItemImages(ctx, items, "https://glidea.github.io/banana-prompt-quicker/", "")
}

func (s *Service) localizeItemImages(ctx context.Context, items []PromptItem, referer, baseURL string) (int, int) {
	dir := s.promptImageDir()
	if dir == "" {
		return 0, 0
	}
	for i := range items {
		// Retry a previously failed download from its recorded source.
		if items[i].Preview == "" && isRemoteURL(items[i].PreviewSource) {
			items[i].Preview = items[i].PreviewSource
		}
		items[i].Preview = resolvePreviewURL(items[i].Preview, baseURL)
		for j := range items[i].ReferenceImageURLs {
			items[i].ReferenceImageURLs[j] = resolvePreviewURL(items[i].ReferenceImageURLs[j], baseURL)
		}
	}
	urls := map[string]struct{}{}
	for _, it := range items {
		if isRemoteURL(it.Preview) {
			urls[it.Preview] = struct{}{}
		}
		for _, u := range it.ReferenceImageURLs {
			if isRemoteURL(u) {
				urls[u] = struct{}{}
			}
		}
	}
	if len(urls) == 0 {
		return 0, 0
	}
	_ = os.MkdirAll(dir, 0o755)

	results := make(map[string]string, len(urls)) // url -> local URL, "" on failure
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for rawURL := range urls {
		if local := s.existingPromptImage(rawURL); local != "" {
			results[rawURL] = local
			continue
		}
		wg.Add(1)
		go func(rawURL string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			local := ""
			data, ct, err := s.fetchImage(ctx, rawURL, referer, s.resourceProxy())
			if err != nil && referer != "" {
				// Some CDNs 403 hotlinks from foreign referers (YouMind
				// cms-assets vs a github.com homepage): retry bare.
				data, ct, err = s.fetchImage(ctx, rawURL, "", s.resourceProxy())
			}
			if err == nil {
				if ext, _, ok := detectImageExt(data, ct); ok {
					name := promptImageName(rawURL, ext)
					tmp := filepath.Join(dir, name+".tmp")
					if os.WriteFile(tmp, data, 0o644) == nil && os.Rename(tmp, filepath.Join(dir, name)) == nil {
						local = "/prompt-images/" + name
					} else {
						_ = os.Remove(tmp)
					}
				}
			}
			mu.Lock()
			results[rawURL] = local
			mu.Unlock()
		}(rawURL)
	}
	wg.Wait()

	localized, failed := 0, 0
	for _, local := range results {
		if local != "" {
			localized++
		} else {
			failed++
		}
	}
	for i := range items {
		if isRemoteURL(items[i].Preview) {
			items[i].PreviewSource = items[i].Preview
			items[i].Preview = results[items[i].Preview]
		}
		for j, u := range items[i].ReferenceImageURLs {
			if isRemoteURL(u) {
				items[i].ReferenceImageURLs[j] = results[u]
			}
		}
		// Drop blanked reference entries from failed downloads.
		refs := items[i].ReferenceImageURLs[:0]
		for _, u := range items[i].ReferenceImageURLs {
			if u != "" {
				refs = append(refs, u)
			}
		}
		items[i].ReferenceImageURLs = refs
	}
	return localized, failed
}

func isRemoteURL(u string) bool {
	return strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://")
}

// ReadPromptImage serves one permanently stored prompt preview image.
func (s *Service) ReadPromptImage(name string) ([]byte, string, error) {
	dir := s.promptImageDir()
	base := filepath.Base(strings.TrimSpace(name))
	if dir == "" || base != name || base == "." || base == ".." {
		return nil, "", fmt.Errorf("invalid prompt image name")
	}
	data, err := os.ReadFile(filepath.Join(dir, base))
	if err != nil {
		return nil, "", err
	}
	_, ct, ok := detectImageExt(data, "")
	if !ok {
		ct = "application/octet-stream"
	}
	return data, ct, nil
}
