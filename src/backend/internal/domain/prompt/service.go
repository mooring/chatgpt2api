package prompt

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/upstream/tlsclient"
)

//go:embed default_prompt_library.json
var bundledLibraryJSON []byte

var (
	ErrSourceNotFound = errors.New("prompt source not found")
	mdHeadingRe       = regexp.MustCompile(`(?m)^#{2,3}\s+(.+)$`)
	mdCodeBlockRe     = regexp.MustCompile("(?s)```(?:[a-zA-Z0-9_-]*)\\s*\\n(.*?)```")
	mdImgRe           = regexp.MustCompile(`!\[[^\]]*\]\((https?://[^)\s]+)\)`)
	htmlImgRe         = regexp.MustCompile(`(?i)<img[^>]+src=["'](https?://[^"']+)["']`)
	// Labeled inline-code prompt, e.g. ImgEdify/Awesome-GPT4o-Image-Prompts:
	// - **提示词文本：** `...prompt, possibly multiline...`
	mdLabeledPromptRe = regexp.MustCompile("(?s)-\\s*\\*\\*(?:提示词文本|提示词|Prompt(?:\\s*Text)?)[:：]\\*\\*\\s*`(.*?)`\\s*(?:\n-\\s*\\*\\*|\n---|\\z)")
	mdAuthorRe        = regexp.MustCompile(`-\s*\*\*(?:作者|Author)[:：]\*\*\s*\[([^\]]+)\]\((https?://[^)\s]+)\)`)
	mdModelRe         = regexp.MustCompile(`-\s*\*\*(?:模型|Model)[:：]\*\*\s*(\S+)`)
)

type PromptItem struct {
	ID                 string   `json:"id"`
	SourceID           string   `json:"source_id"`
	SourceName         string   `json:"source_name"`
	Title              string   `json:"title"`
	Prompt             string   `json:"prompt"`
	Description        string   `json:"description"`
	Preview            string   `json:"preview"`
	PreviewSource      string   `json:"preview_source,omitempty"`
	Link               string   `json:"link"`
	Author             string   `json:"author"`
	Category           string   `json:"category"`
	SubCategory        string   `json:"sub_category"`
	Tags               []string `json:"tags"`
	ReferenceImageURLs []string `json:"reference_image_urls"`
	ImageMode          string   `json:"image_mode"`
	ImageModel         string   `json:"image_model"`
	ImageSize          string   `json:"image_size"`
	ImageCount         *int     `json:"image_count"`
	CreatedAt          string   `json:"created_at"`
}

type PromptSourceView struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	Homepage    string `json:"homepage"`
	Enabled     bool   `json:"enabled"`
	BuiltIn     bool   `json:"built_in"`
	SortOrder   int    `json:"sort_order"`
	PromptCount int    `json:"prompt_count"`
	Cached      bool   `json:"cached"`
	SyncState   string `json:"sync_state"`
	SyncLabel   string `json:"sync_label"`
	SyncMessage string `json:"sync_message"`
	SyncTone    string `json:"sync_tone"`
	LastSyncAt  string `json:"last_sync_at"`
	LastError   string `json:"last_error"`
	LastFetchMs *int64 `json:"last_fetch_ms"`
}

type fetchFunc func(ctx context.Context, rawURL string, maxBytes int64, timeout time.Duration, proxyURL string, skipSSLVerify bool) ([]byte, string, error)

type fetchImageFunc func(ctx context.Context, rawURL, referer, proxyURL string) ([]byte, string, error)

type Service struct {
	db           *gorm.DB
	dataDir      string
	bundledItems []PromptItem
	mu           sync.Mutex
	fetchMs      map[string]int64
	fetch        fetchFunc
	fetchImage   fetchImageFunc
	proxyURL     func() string
}

// SetProxyProvider supplies the resource proxy URL used for prompt-source
// and preview-image downloads (empty = direct).
func (s *Service) SetProxyProvider(fn func() string) { s.proxyURL = fn }

func (s *Service) resourceProxy() string {
	if s.proxyURL == nil {
		return ""
	}
	return strings.TrimSpace(s.proxyURL())
}

func NewService(db *gorm.DB, dataDir ...string) (*Service, error) {
	s := &Service{
		db:      db,
		fetchMs: make(map[string]int64),
		fetch:   tlsclient.FetchBounded,
		fetchImage: func(ctx context.Context, rawURL, referer, proxyURL string) ([]byte, string, error) {
			return tlsclient.FetchBrowserImage(ctx, rawURL, referer, 20<<20, 30*time.Second, proxyURL)
		},
	}
	if len(dataDir) > 0 {
		s.dataDir = dataDir[0]
	}
	s.parseBundled()
	if err := s.ensureDefaultSources(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Service) parseBundled() {
	var raw map[string]any
	if err := json.Unmarshal(bundledLibraryJSON, &raw); err != nil {
		return
	}
	arr, _ := raw["items"].([]any)
	if len(arr) == 0 {
		arr, _ = raw["prompts"].([]any)
	}
	for i, it := range arr {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		item := normalizePromptMap(m, "bundled", "内置提示词库", i)
		if item.Prompt != "" {
			s.bundledItems = append(s.bundledItems, item)
		}
	}
}

func normalizePromptMap(m map[string]any, sourceID, sourceName string, idx int) PromptItem {
	str := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	strList := func(keys ...string) []string {
		for _, k := range keys {
			if arr, ok := m[k].([]any); ok {
				out := make([]string, 0, len(arr))
				for _, v := range arr {
					if sv, ok := v.(string); ok && strings.TrimSpace(sv) != "" {
						out = append(out, strings.TrimSpace(sv))
					}
				}
				return out
			}
		}
		return []string{}
	}
	id := str("id")
	if id == "" {
		id = fmt.Sprintf("%s-%d", sourceID, idx+1)
	}
	return PromptItem{
		ID:                 id,
		SourceID:           sourceID,
		SourceName:         sourceName,
		Title:              str("title", "name"),
		Prompt:             str("prompt", "content"),
		Description:        str("description"),
		Preview:            str("preview", "preview_url", "coverUrl", "image"),
		Link:               str("link", "sourceUrl", "url"),
		Author:             str("author"),
		Category:           str("category"),
		SubCategory:        str("sub_category", "subCategory"),
		Tags:               strList("tags"),
		ReferenceImageURLs: strList("reference_image_urls", "referenceImageUrls"),
		ImageMode:          str("image_mode", "imageMode"),
		ImageModel:         str("image_model", "imageModel"),
		ImageSize:          str("image_size", "imageSize"),
		CreatedAt:          str("created_at", "createdAt"),
	}
}

func (s *Service) ensureDefaultSources() error {
	now := time.Now().UTC()
	defaults := []database.PromptSource{
		{
			ID:         "bundled",
			Name:       "内置提示词库",
			Kind:       "bundled",
			Enabled:    true,
			LastStatus: "synced",
			ItemCount:  len(s.bundledItems),
			UpdatedAt:  now,
		},
		{
			ID:          "banana-prompt-quicker",
			Name:        "Banana Prompt Quicker",
			Kind:        "upstream",
			Enabled:     true,
			Homepage:    "https://glidea.github.io/banana-prompt-quicker/",
			UpstreamURL: "https://glidea.github.io/banana-prompt-quicker/prompts.json",
			LastStatus:  "pending",
			UpdatedAt:   now,
		},
		{
			ID:          "davidwu-gpt-image2-prompts",
			Name:        "DavidWu GPT Image 2 Prompts",
			Kind:        "upstream",
			Enabled:     true,
			Homepage:    "https://github.com/davidwuw0811-boop/awesome-gpt-image2-prompts",
			UpstreamURL: "https://raw.githubusercontent.com/davidwuw0811-boop/awesome-gpt-image2-prompts/main/prompts.json",
			LastStatus:  "pending",
			UpdatedAt:   now,
		},
		{
			ID:          "awesome-gpt-image",
			Name:        "Awesome GPT Image",
			Kind:        "upstream",
			Enabled:     true,
			Homepage:    "https://github.com/ZeroLu/awesome-gpt-image",
			UpstreamURL: "https://raw.githubusercontent.com/ZeroLu/awesome-gpt-image/main/README.zh-CN.md",
			LastStatus:  "pending",
			UpdatedAt:   now,
		},
		{
			ID:          "awesome-gpt4o-image-prompts",
			Name:        "Awesome GPT-4o Image Prompts",
			Kind:        "upstream",
			Enabled:     true,
			Homepage:    "https://github.com/ImgEdify/Awesome-GPT4o-Image-Prompts",
			UpstreamURL: "https://raw.githubusercontent.com/ImgEdify/Awesome-GPT4o-Image-Prompts/main/README.zh-CN.md",
			LastStatus:  "pending",
			UpdatedAt:   now,
		},
		{
			ID:          "youmind-gpt-image-2",
			Name:        "YouMind GPT Image 2",
			Kind:        "upstream",
			Enabled:     true,
			Homepage:    "https://github.com/YouMind-OpenLab/awesome-gpt-image-2",
			UpstreamURL: "https://raw.githubusercontent.com/YouMind-OpenLab/awesome-gpt-image-2/main/README_zh.md",
			LastStatus:  "pending",
			UpdatedAt:   now,
		},
		{
			ID:          "youmind-nano-banana-pro",
			Name:        "YouMind Nano Banana Pro",
			Kind:        "upstream",
			Enabled:     true,
			Homepage:    "https://github.com/YouMind-OpenLab/awesome-nano-banana-pro-prompts",
			UpstreamURL: "https://raw.githubusercontent.com/YouMind-OpenLab/awesome-nano-banana-pro-prompts/main/README_zh.md",
			LastStatus:  "pending",
			UpdatedAt:   now,
		},
	}
	for _, d := range defaults {
		var existing database.PromptSource
		if err := s.db.Where("id = ?", d.ID).First(&existing).Error; errors.Is(err, gorm.ErrRecordNotFound) {
			if err := s.db.Create(&d).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

// ParseMarkdownPrompts extracts structured prompt entries from awesome-* Markdown READMEs.
func ParseMarkdownPrompts(markdown, sourceID, sourceName, homepage string) []PromptItem {
	matches := mdHeadingRe.FindAllStringSubmatchIndex(markdown, -1)
	if len(matches) == 0 {
		return nil
	}
	var out []PromptItem
	for i, loc := range matches {
		title := strings.TrimSpace(markdown[loc[2]:loc[3]])
		bodyStart := loc[1]
		bodyEnd := len(markdown)
		if i+1 < len(matches) {
			bodyEnd = matches[i+1][0]
		}
		section := markdown[bodyStart:bodyEnd]
		promptText := ""
		if codeMatch := mdCodeBlockRe.FindStringSubmatch(section); len(codeMatch) >= 2 {
			promptText = strings.TrimSpace(codeMatch[1])
		} else if labeled := mdLabeledPromptRe.FindStringSubmatch(section); len(labeled) >= 2 {
			promptText = strings.TrimSpace(labeled[1])
		}
		if promptText == "" {
			continue
		}
		if len(promptText) < 10 {
			continue
		}
		preview := pickSectionPreview(section)
		author, link, model := "", homepage, ""
		if m := mdAuthorRe.FindStringSubmatch(section); len(m) > 2 {
			author, link = strings.TrimSpace(m[1]), m[2]
		}
		if m := mdModelRe.FindStringSubmatch(section); len(m) > 1 {
			model = strings.TrimSpace(m[1])
		}
		out = append(out, PromptItem{
			ID:                 fmt.Sprintf("%s-md-%d", sourceID, len(out)+1),
			SourceID:           sourceID,
			SourceName:         sourceName,
			Title:              title,
			Prompt:             promptText,
			Preview:            preview,
			Link:               link,
			Author:             author,
			ImageModel:         model,
			Tags:               []string{},
			ReferenceImageURLs: []string{},
			ImageMode:          "generate",
		})
	}
	return out
}

// pickSectionPreview chooses the prompt's generated image from a Markdown
// section, skipping badge/placeholder images (shields.io language/featured
// badges sit above the prompt in YouMind READMEs) and preferring the first
// image under a generated-image heading when present.
func pickSectionPreview(section string) string {
	type img struct {
		pos int
		url string
	}
	var imgs []img
	for _, m := range mdImgRe.FindAllStringSubmatchIndex(section, -1) {
		imgs = append(imgs, img{m[0], section[m[2]:m[3]]})
	}
	for _, m := range htmlImgRe.FindAllStringSubmatchIndex(section, -1) {
		imgs = append(imgs, img{m[0], section[m[2]:m[3]]})
	}
	sort.Slice(imgs, func(i, j int) bool { return imgs[i].pos < imgs[j].pos })
	genPos := -1
	for _, marker := range []string{"生成图片", "生成图像", "Generated Image", "generated image", "🖼"} {
		if idx := strings.Index(section, marker); idx >= 0 && (genPos < 0 || idx < genPos) {
			genPos = idx
		}
	}
	first := ""
	for _, im := range imgs {
		if isBadgeImageURL(im.url) {
			continue
		}
		if first == "" {
			first = im.url
		}
		if genPos >= 0 && im.pos > genPos {
			return im.url
		}
	}
	return first
}

func isBadgeImageURL(raw string) bool {
	lower := strings.ToLower(raw)
	return strings.Contains(lower, "img.shields.io") ||
		strings.Contains(lower, "shields.io/badge") ||
		strings.Contains(lower, "/badge/") ||
		strings.Contains(lower, "badge.svg")
}

func ParseJSONPrompts(data []byte, sourceID, sourceName string) ([]PromptItem, error) {
	var arr []any
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err == nil {
		if a, ok := obj["items"].([]any); ok {
			arr = a
		} else if a, ok := obj["prompts"].([]any); ok {
			arr = a
		}
	} else if err := json.Unmarshal(data, &arr); err != nil {
		return nil, err
	}
	items := make([]PromptItem, 0, len(arr))
	for i, raw := range arr {
		if m, ok := raw.(map[string]any); ok {
			it := normalizePromptMap(m, sourceID, sourceName, i)
			if it.Prompt != "" {
				items = append(items, it)
			}
		}
	}
	return items, nil
}

func (s *Service) GetLibrary() map[string]any {
	var rows []database.PromptSource
	_ = s.db.Order("id asc").Find(&rows).Error

	now := time.Now().UTC().Format(time.RFC3339)
	items := make([]PromptItem, 0, len(s.bundledItems))
	sources := make([]PromptSourceView, 0, len(rows))
	sourceErrors := []map[string]string{}
	enabledCount, cachedCount, errCount, succCount, pendingCount := 0, 0, 0, 0, 0

	s.mu.Lock()
	fetchSnapshot := make(map[string]int64, len(s.fetchMs))
	for k, v := range s.fetchMs {
		fetchSnapshot[k] = v
	}
	s.mu.Unlock()

	for idx, r := range rows {
		var srcItems []PromptItem
		if r.ID == "bundled" {
			srcItems = s.bundledItems
		} else if r.SnapshotJSON != "" {
			_ = json.Unmarshal([]byte(r.SnapshotJSON), &srcItems)
		}
		if r.Enabled {
			enabledCount++
			items = append(items, srcItems...)
		}
		cached := len(srcItems) > 0
		if cached {
			cachedCount++
		}
		state, label, tone := "synced", "已同步", "success"
		if !r.Enabled {
			state, label, tone = "disabled", "已禁用", "muted"
		} else if r.LastError != "" {
			state, label, tone = "failed", "同步失败", "danger"
			errCount++
			sourceErrors = append(sourceErrors, map[string]string{"id": r.ID, "name": r.Name, "error": r.LastError})
		} else if cached {
			succCount++
		} else {
			pendingCount++
			state, label, tone = "pending", "待同步", "warning"
		}
		lastSync := ""
		if r.LastSyncedAt != nil {
			lastSync = r.LastSyncedAt.UTC().Format(time.RFC3339)
		}
		var fetchPtr *int64
		if ms, ok := fetchSnapshot[r.ID]; ok {
			v := ms
			fetchPtr = &v
		}
		sources = append(sources, PromptSourceView{
			ID:          r.ID,
			Name:        r.Name,
			URL:         r.UpstreamURL,
			Homepage:    r.Homepage,
			Enabled:     r.Enabled,
			BuiltIn:     r.Kind == "bundled",
			SortOrder:   idx,
			PromptCount: len(srcItems),
			Cached:      cached,
			SyncState:   state,
			SyncLabel:   label,
			SyncMessage: syncMessageOf(r),
			SyncTone:    tone,
			LastSyncAt:  lastSync,
			LastError:   r.LastError,
			LastFetchMs: fetchPtr,
		})
	}

	sort.Slice(sources, func(i, j int) bool {
		if sources[i].BuiltIn != sources[j].BuiltIn {
			return sources[i].BuiltIn
		}
		return sources[i].ID < sources[j].ID
	})
	revRaw, _ := json.Marshal(struct {
		C int
		S []PromptSourceView
	}{len(items), sources})
	sum := sha256.Sum256(revRaw)
	rev := hex.EncodeToString(sum[:])[:16]

	summaryStatus, summaryTone := "success", "success"
	if errCount > 0 && (succCount > 0 || pendingCount > 0) {
		summaryStatus, summaryTone = "partial", "warning"
	} else if errCount > 0 {
		summaryStatus, summaryTone = "failed", "danger"
	} else if pendingCount > 0 {
		summaryStatus, summaryTone = "partial", "warning"
	}

	return map[string]any{
		"schema_version":        1,
		"generated_at":          now,
		"revision":              rev,
		"registry_revision":     rev,
		"registry_generated_at": now,
		"synced":                errCount == 0 && pendingCount == 0,
		"prompt_count":          len(items),
		"source_count":          len(sources),
		"enabled_source_count":  enabledCount,
		"cached_source_count":   cachedCount,
		"source_error_count":    errCount,
		"sync_summary": map[string]any{
			"status":    summaryStatus,
			"tone":      summaryTone,
			"total":     enabledCount,
			"succeeded": succCount,
			"pending":   pendingCount,
			"failed":    errCount,
			"message":   fmt.Sprintf("共 %d 个源，已同步 %d，待同步 %d，失败 %d", enabledCount, succCount, pendingCount, errCount),
		},
		"source_errors": sourceErrors,
		"items":         items,
		"sources":       sources,
	}
}

func (s *Service) UpdateSource(sourceID string, enabled *bool) (map[string]any, error) {
	var row database.PromptSource
	if err := s.db.Where("id = ?", sourceID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrSourceNotFound
		}
		return nil, err
	}
	if enabled != nil {
		row.Enabled = *enabled
		row.UpdatedAt = time.Now().UTC()
		if err := s.db.Save(&row).Error; err != nil {
			return nil, err
		}
	}
	return s.GetLibrary(), nil
}

func (s *Service) RefreshSource(ctx context.Context, sourceID string) (map[string]any, error) {
	var row database.PromptSource
	if err := s.db.Where("id = ?", sourceID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrSourceNotFound
		}
		return nil, err
	}
	s.refreshOneRow(ctx, &row)
	return s.GetLibrary(), nil
}

func (s *Service) RefreshAll(ctx context.Context) map[string]any {
	var rows []database.PromptSource
	_ = s.db.Where("enabled = ?", true).Order("id asc").Find(&rows).Error
	for i := range rows {
		s.refreshOneRow(ctx, &rows[i])
	}
	return s.GetLibrary()
}

func (s *Service) RefreshFailed(ctx context.Context) map[string]any {
	var rows []database.PromptSource
	_ = s.db.Where("enabled = ? AND last_error <> ?", true, "").Order("id asc").Find(&rows).Error
	for i := range rows {
		s.refreshOneRow(ctx, &rows[i])
	}
	return s.GetLibrary()
}

func (s *Service) refreshOneRow(ctx context.Context, row *database.PromptSource) {
	now := time.Now().UTC()
	if row.Kind == "bundled" {
		s.LocalizeBundled(ctx)
	}
	if row.Kind == "bundled" || strings.TrimSpace(row.UpstreamURL) == "" {
		row.LastStatus = "synced"
		row.LastError = ""
		row.LastSyncedAt = &now
		row.UpdatedAt = now
		_ = s.db.Save(row).Error
		return
	}
	start := time.Now()
	data, _, err := s.fetch(ctx, row.UpstreamURL, 8<<20, 60*time.Second, s.resourceProxy(), false)
	elapsed := time.Since(start).Milliseconds()
	s.mu.Lock()
	s.fetchMs[row.ID] = elapsed
	s.mu.Unlock()

	if err != nil {
		row.LastStatus = "failed"
		row.LastError = err.Error()
		row.UpdatedAt = now
		_ = s.db.Save(row).Error
		return
	}

	var items []PromptItem
	if strings.HasSuffix(strings.ToLower(row.UpstreamURL), ".md") {
		items = ParseMarkdownPrompts(string(data), row.ID, row.Name, row.Homepage)
	} else {
		parsed, pErr := ParseJSONPrompts(data, row.ID, row.Name)
		if pErr != nil {
			items = ParseMarkdownPrompts(string(data), row.ID, row.Name, row.Homepage)
		} else {
			items = parsed
		}
	}
	if len(items) == 0 {
		row.LastStatus = "failed"
		row.LastError = "未解析出有效提示词条目"
		row.UpdatedAt = now
		_ = s.db.Save(row).Error
		return
	}

	localized, failed := s.localizeItemImages(ctx, items, row.Homepage, row.UpstreamURL)
	snap, _ := json.Marshal(items)
	row.SnapshotJSON = string(snap)
	row.ItemCount = len(items)
	row.LastStatus = "synced"
	row.LastError = ""
	row.LastMessage = fmt.Sprintf("已同步 %d 条提示词，预览图本地化 %d 张", len(items), localized)
	if failed > 0 {
		row.LastMessage += fmt.Sprintf("，%d 张下载失败（下次同步重试）", failed)
	}
	row.LastSyncedAt = &now
	row.UpdatedAt = now
	_ = s.db.Save(row).Error
}

func syncMessageOf(r database.PromptSource) string {
	if r.LastError != "" {
		return r.LastError
	}
	return r.LastMessage
}
