package prompt

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"chatgpt2api/internal/database"
)

func TestDefaultSourcesAndMarkdownJSONParsers(t *testing.T) {
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "prompt.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	svc, err := NewService(db.GORM)
	if err != nil {
		t.Fatal(err)
	}
	lib := svc.GetLibrary()
	if sc, _ := lib["source_count"].(int); sc < 7 {
		t.Fatalf("expected >= 7 default prompt sources (bundled + 6 upstream), got %d", sc)
	}

	md := "## Cyberpunk Portrait\n![preview](https://example.com/p1.png)\n```text\nA neon cyberpunk portrait with dramatic rim lighting\n```\n### Minimalist Logo\n```prompt\nClean flat geometric vector logo of a mountain peak\n```\n"
	parsedMD := ParseMarkdownPrompts(md, "src1", "Source 1", "https://example.com")
	if len(parsedMD) != 2 || parsedMD[0].Title != "Cyberpunk Portrait" || parsedMD[0].Preview != "https://example.com/p1.png" {
		t.Fatalf("unexpected markdown parse result: %+v", parsedMD)
	}

	parsedJSON, err := ParseJSONPrompts([]byte(`[{"title":"Cat","prompt":"A fluffy calico cat in sunlight"}]`), "src2", "Source 2")
	if err != nil || len(parsedJSON) != 1 || parsedJSON[0].Title != "Cat" {
		t.Fatalf("unexpected json parse result: %+v err=%v", parsedJSON, err)
	}

	summary, _ := lib["sync_summary"].(map[string]any)
	if summary["pending"] != 6 || summary["total"] != 7 || summary["succeeded"] != 1 || summary["failed"] != 0 {
		t.Fatalf("unexpected initial sync summary: %+v", summary)
	}
}

func TestPromptSourceSingleAndFailedRefresh(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	const (
		singleURL    = "https://prompt.test/single.json"
		recoveredURL = "https://prompt.test/recovered.json"
		failingURL   = "https://prompt.test/still-failing.json"
		pendingURL   = "https://prompt.test/pending-not-selected.json"
	)

	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "prompt-sync.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	svc, err := NewService(db.GORM)
	if err != nil {
		t.Fatal(err)
	}
	svc.fetch = func(ctx context.Context, rawURL string, maxBytes int64, timeout time.Duration, proxyURL string, skipSSLVerify bool) ([]byte, string, error) {
		mu.Lock()
		hits[rawURL]++
		mu.Unlock()
		switch rawURL {
		case singleURL:
			return []byte(`[{"title":"Single","prompt":"A single synced prompt in the library"}]`), "application/json", nil
		case recoveredURL:
			return []byte(`[{"title":"Recovered","prompt":"A recovered failed prompt in the library"}]`), "application/json", nil
		default:
			return nil, "", errors.New("upstream unavailable")
		}
	}
	updateSource := func(id, url, lastError string) {
		t.Helper()
		if err := db.GORM.Model(&database.PromptSource{}).Where("id = ?", id).Updates(map[string]any{
			"upstream_url": url,
			"last_error":   lastError,
			"last_status":  map[bool]string{true: "failed", false: "pending"}[lastError != ""],
		}).Error; err != nil {
			t.Fatal(err)
		}
	}
	updateSource("banana-prompt-quicker", singleURL, "")
	updateSource("davidwu-gpt-image2-prompts", recoveredURL, "old failure")
	updateSource("awesome-gpt-image", failingURL, "old failure")
	updateSource("awesome-gpt4o-image-prompts", pendingURL, "")

	findSource := func(view map[string]any, id string) map[string]any {
		t.Helper()
		sources, _ := view["sources"].([]PromptSourceView)
		for _, source := range sources {
			if source.ID == id {
				return map[string]any{
					"sync_state":   source.SyncState,
					"sync_label":   source.SyncLabel,
					"last_error":   source.LastError,
					"prompt_count": source.PromptCount,
				}
			}
		}
		t.Fatalf("source %s not found in library", id)
		return nil
	}

	view, err := svc.RefreshSource(context.Background(), "banana-prompt-quicker")
	if err != nil {
		t.Fatal(err)
	}
	if source := findSource(view, "banana-prompt-quicker"); source["sync_state"] != "synced" || source["prompt_count"] != 1 {
		t.Fatalf("unexpected single source refresh result: %+v", source)
	}
	if hits[singleURL] != 1 {
		t.Fatalf("expected one single source request, got %d", hits[singleURL])
	}

	view = svc.RefreshFailed(context.Background())
	recovered := findSource(view, "davidwu-gpt-image2-prompts")
	if recovered["sync_state"] != "synced" || recovered["last_error"] != "" || recovered["prompt_count"] != 1 {
		t.Fatalf("unexpected recovered source state: %+v", recovered)
	}
	stillFailed := findSource(view, "awesome-gpt-image")
	if stillFailed["sync_state"] != "failed" || stillFailed["last_error"] == "" {
		t.Fatalf("expected still failing source to keep error: %+v", stillFailed)
	}
	pending := findSource(view, "awesome-gpt4o-image-prompts")
	if pending["sync_state"] != "pending" {
		t.Fatalf("expected pending source not to be synced by failed-only refresh: %+v", pending)
	}
	if hits[singleURL] != 1 || hits[recoveredURL] != 1 || hits[failingURL] != 1 || hits[pendingURL] != 0 {
		t.Fatalf("unexpected failed-only request hits: %+v", hits)
	}
	summary, _ := view["sync_summary"].(map[string]any)
	if summary["total"] != 7 || summary["succeeded"] != 3 || summary["pending"] != 3 || summary["failed"] != 1 {
		t.Fatalf("unexpected sync summary after failed-only refresh: %+v", summary)
	}
	if view["synced"] != false {
		t.Fatalf("expected library not fully synced while pending/failed sources remain")
	}
}

func TestParseMarkdownPromptsLabeledInlineCode(t *testing.T) {
	// ImgEdify/Awesome-GPT4o-Image-Prompts format: no fenced blocks, the prompt
	// is inline code after a bold label and may span multiple lines.
	md := "## 可用提示词\n\n### 目录\n1. [Claw Machine](#claw-machine)\n\n" +
		"### Claw Machine\n\nA premium claw machine render.\n\n" +
		"- **模型：** gpt4o\n" +
		"- **提示词文本：** `A high-end 3D render of a premium claw machine,\nfilled with chocolate bars and plush cows.`\n" +
		"- **示例图片：** \n<img src=\"https://cdn.example.com/claw.jpeg\" alt=\"Claw Machine\" height=\"400\">\n\n" +
		"- **作者：** [Amira Zairi](https://x.com/azed_ai/status/123)\n---\n\n" +
		"### Q 版角色卡\n\n- **模型：** gpt4o\n" +
		"- **提示词文本：** `画一张现代 UI 卡片，中央展示 Q 版 3D 角色。`\n" +
		"- **示例图片：** \n<img src=\"https://cdn.example.com/q.jpeg\" alt=\"Q\" height=\"400\">\n\n" +
		"- **作者：** [歸藏](https://x.com/op7418/status/456)\n"
	parsed := ParseMarkdownPrompts(md, "awesome-gpt4o-image-prompts", "Awesome GPT-4o Image Prompts", "https://github.com/ImgEdify/Awesome-GPT4o-Image-Prompts")
	if len(parsed) != 2 {
		t.Fatalf("expected 2 labeled-inline prompts, got %d: %+v", len(parsed), parsed)
	}
	first := parsed[0]
	if first.Title != "Claw Machine" || first.Preview != "https://cdn.example.com/claw.jpeg" ||
		first.Author != "Amira Zairi" || first.Link != "https://x.com/azed_ai/status/123" ||
		first.ImageModel != "gpt4o" {
		t.Fatalf("unexpected first item metadata: %+v", first)
	}
	if first.Prompt != "A high-end 3D render of a premium claw machine,\nfilled with chocolate bars and plush cows." {
		t.Fatalf("unexpected multiline prompt text: %q", first.Prompt)
	}
	if parsed[1].Title != "Q 版角色卡" || parsed[1].Author != "歸藏" {
		t.Fatalf("unexpected second item: %+v", parsed[1])
	}
}
