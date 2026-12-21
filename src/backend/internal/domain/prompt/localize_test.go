package prompt

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"chatgpt2api/internal/database"
)

// Minimal valid PNG header bytes (magic only matters for detection).
var fakePNG = []byte("\x89PNG\r\n\x1a\nfake-image-bytes")

func TestSyncDownloadsPreviewImagesLocally(t *testing.T) {
	dir := t.TempDir()
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(dir, "prompt.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	svc, err := NewService(db.GORM, dir)
	if err != nil {
		t.Fatal(err)
	}
	md := "### Claw\n\n- **提示词文本：** `a premium claw machine render`\n" +
		"- **示例图片：** \n<img src=\"https://cdn.example.com/claw.jpeg\">\n\n" +
		"### Broken\n\n- **提示词文本：** `another prompt text here`\n" +
		"- **示例图片：** \n<img src=\"https://cdn.example.com/gone.jpeg\">\n"
	svc.fetch = func(ctx context.Context, rawURL string, maxBytes int64, timeout time.Duration, proxyURL string, skipSSLVerify bool) ([]byte, string, error) {
		return []byte(md), "text/markdown", nil
	}
	var downloads atomic.Int32
	svc.fetchImage = func(ctx context.Context, rawURL, referer, proxyURL string) ([]byte, string, error) {
		downloads.Add(1)
		if strings.Contains(rawURL, "gone") {
			return nil, "", errors.New("HTTP 404")
		}
		return fakePNG, "image/png", nil
	}

	view, err := svc.RefreshSource(context.Background(), "awesome-gpt4o-image-prompts")
	if err != nil {
		t.Fatal(err)
	}
	items, _ := view["items"].([]PromptItem)
	var claw, broken *PromptItem
	for i := range items {
		if items[i].SourceID != "awesome-gpt4o-image-prompts" {
			continue
		}
		switch items[i].Title {
		case "Claw":
			claw = &items[i]
		case "Broken":
			broken = &items[i]
		}
	}
	if claw == nil || broken == nil {
		t.Fatalf("items missing: %+v", items)
	}
	if !strings.HasPrefix(claw.Preview, "/prompt-images/") || !strings.HasSuffix(claw.Preview, ".png") {
		t.Fatalf("preview not localized: %q", claw.Preview)
	}
	if claw.PreviewSource != "https://cdn.example.com/claw.jpeg" {
		t.Fatalf("preview source lost: %q", claw.PreviewSource)
	}
	localPath := filepath.Join(dir, "prompt-images", filepath.Base(claw.Preview))
	if data, err := os.ReadFile(localPath); err != nil || string(data) != string(fakePNG) {
		t.Fatalf("local image missing: err=%v", err)
	}
	// Failed download: no network address is exposed for display.
	if broken.Preview != "" {
		t.Fatalf("failed preview should be blank, got %q", broken.Preview)
	}
	sources, _ := view["sources"].([]PromptSourceView)
	for _, s := range sources {
		if s.ID == "awesome-gpt4o-image-prompts" {
			if s.SyncState != "synced" || !strings.Contains(s.SyncMessage, "1") {
				t.Fatalf("unexpected source view: %+v", s)
			}
		}
	}

	// Second sync reuses the permanent local copy, no re-download of claw.
	before := downloads.Load()
	if _, err := svc.RefreshSource(context.Background(), "awesome-gpt4o-image-prompts"); err != nil {
		t.Fatal(err)
	}
	if got := downloads.Load() - before; got != 2 { // broken one: with referer, then bare retry
		t.Fatalf("expected 2 retry downloads, got %d", got)
	}

	// Serving reads the local file and rejects traversal.
	data, ct, err := svc.ReadPromptImage(filepath.Base(claw.Preview))
	if err != nil || ct != "image/png" || string(data) != string(fakePNG) {
		t.Fatalf("ReadPromptImage: ct=%q err=%v", ct, err)
	}
	if _, _, err := svc.ReadPromptImage("../prompt.db"); err == nil {
		t.Fatal("traversal must be rejected")
	}
}

func TestResolvePreviewURLRelative(t *testing.T) {
	base := "https://raw.githubusercontent.com/davidwu-888/gpt-image2-prompts/main/prompts.json"
	if got := resolvePreviewURL("images/1.png", base); got != "https://raw.githubusercontent.com/davidwu-888/gpt-image2-prompts/main/images/1.png" {
		t.Fatalf("relative: %q", got)
	}
	if got := resolvePreviewURL("/banana-prompt-quicker/images/food.jpg", ""); got != "https://cdn.jsdelivr.net/gh/glidea/banana-prompt-quicker@main/images/food.jpg" {
		t.Fatalf("bundled: %q", got)
	}
	if got := resolvePreviewURL("https://pbs.twimg.com/x.jpg", base); got != "https://pbs.twimg.com/x.jpg" {
		t.Fatalf("absolute changed: %q", got)
	}
}

func TestParseMarkdownPromptsSkipsBadgePreview(t *testing.T) {
	md := "### No. 1: VR 头显爆炸视图海报\n\n" +
		"![Language-EN](https://img.shields.io/badge/Language-EN-blue)\n" +
		"![Featured](https://img.shields.io/badge/Featured-gold)\n\n" +
		"#### 📝 提示词\n\n```\na premium VR headset exploded view poster prompt\n```\n\n" +
		"#### 🖼️ 生成图片\n\n<div align=\"center\">\n" +
		"<img src=\"https://cms-assets.youmind.com/media/123_abc.jpg\" width=\"700\">\n</div>\n"
	items := ParseMarkdownPrompts(md, "youmind", "YouMind", "")
	if len(items) != 1 {
		t.Fatalf("items=%d", len(items))
	}
	if items[0].Preview != "https://cms-assets.youmind.com/media/123_abc.jpg" {
		t.Fatalf("preview picked badge/placeholder: %q", items[0].Preview)
	}
}
