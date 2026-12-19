package imagestorage

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/shirou/gopsutil/v4/disk"

	"chatgpt2api/internal/domain/settings"
	"chatgpt2api/internal/media"
	"chatgpt2api/internal/upstream/tlsclient"
)

var (
	ErrNotFound = errors.New("image not found")
	ErrInvalid  = errors.New("invalid image path")
)

type GenBoxPushState struct {
	Status    string `json:"status"` // imported | already-imported | duplicate-local
	Label     string `json:"label"`
	SHA256    string `json:"sha256"`
	UpdatedAt string `json:"updated_at"`
}

type IndexEntry struct {
	ID         string           `json:"id"`
	Path       string           `json:"path"`
	Filename   string           `json:"filename"`
	SizeBytes  int64            `json:"size_bytes"`
	CreatedAt  string           `json:"created_at"`
	Date       string           `json:"date"`
	MimeType   string           `json:"mime_type"`
	Width      *int             `json:"width,omitempty"`
	Height     *int             `json:"height,omitempty"`
	Local      bool             `json:"local"`
	WebDAV     bool             `json:"webdav"`
	SHA256     string           `json:"sha256,omitempty"`
	GenBoxPush *GenBoxPushState `json:"genbox_push,omitempty"`
}

type GalleryItem struct {
	ID               string           `json:"id"`
	Path             string           `json:"path"`
	Filename         string           `json:"filename"`
	URL              string           `json:"url"`
	ThumbnailURL     string           `json:"thumbnail_url"`
	SizeBytes        int64            `json:"size_bytes"`
	CreatedAt        string           `json:"created_at"`
	Date             string           `json:"date"`
	MediaType        string           `json:"media_type"`
	Expired          bool             `json:"expired"`
	ExpiresAt        *string          `json:"expires_at"`
	ExpiresInSeconds *int64           `json:"expires_in_seconds"`
	Tags             []string         `json:"tags"`
	Storage          string           `json:"storage"` // local | webdav | both
	Local            bool             `json:"local"`
	WebDAV           bool             `json:"webdav"`
	Available        bool             `json:"available"`
	Width            *int             `json:"width"`
	Height           *int             `json:"height"`
	GenBoxPush       *GenBoxPushState `json:"genbox_push"`
}

type GalleryPage struct {
	SchemaVersion  int            `json:"schema_version"`
	GeneratedAt    string         `json:"generated_at"`
	Items          []GalleryItem  `json:"items"`
	Total          int            `json:"total"`
	TotalSizeBytes int64          `json:"total_size_bytes"`
	RetentionHours int            `json:"retention_hours"`
	Capabilities   map[string]any `json:"capabilities"`
	Facets         map[string]any `json:"facets"`
	MediaType      string         `json:"media_type"`
	Page           int            `json:"page"`
	PageSize       int            `json:"page_size"`
	PageCount      int            `json:"page_count"`
	HasMore        bool           `json:"has_more"`
}

type Service struct {
	dataDir     string
	imagesDir   string
	thumbsDir   string
	indexFile   string
	tagsFile    string
	settingsSvc *settings.Service

	mu         sync.RWMutex
	importMu   sync.Mutex
	index      map[string]IndexEntry
	tags       map[string][]string
	webdavDirs map[string]struct{}
}

func NewService(dataDir string, settingsSvc *settings.Service) (*Service, error) {
	imgDir := filepath.Join(dataDir, "images")
	thumbDir := filepath.Join(dataDir, "image_thumbnails")
	if err := os.MkdirAll(imgDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(thumbDir, 0o755); err != nil {
		return nil, err
	}
	s := &Service{
		dataDir:     dataDir,
		imagesDir:   imgDir,
		thumbsDir:   thumbDir,
		indexFile:   filepath.Join(dataDir, "image_index.json"),
		tagsFile:    filepath.Join(dataDir, "image_tags.json"),
		settingsSvc: settingsSvc,
		index:       make(map[string]IndexEntry),
		tags:        make(map[string][]string),
		webdavDirs:  make(map[string]struct{}),
	}
	s.loadFromDisk()
	return s, nil
}

func (s *Service) loadFromDisk() {
	if raw, err := os.ReadFile(s.indexFile); err == nil {
		var entries map[string]IndexEntry
		if json.Unmarshal(raw, &entries) == nil && entries != nil {
			s.index = entries
		}
	}
	if raw, err := os.ReadFile(s.tagsFile); err == nil {
		var t map[string][]string
		if json.Unmarshal(raw, &t) == nil && t != nil {
			s.tags = t
		}
	}
}

func (s *Service) saveIndexLocked() error {
	raw, err := json.MarshalIndent(s.index, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.indexFile + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.indexFile)
}

func (s *Service) saveTagsLocked() error {
	raw, err := json.MarshalIndent(s.tags, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.tagsFile + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.tagsFile)
}

func cleanRelPath(raw string) (string, error) {
	cleaned := strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(raw, "\\", "/")), "/")
	if cleaned == "" || cleaned == "." || strings.Contains(cleaned, "..") {
		return "", ErrInvalid
	}
	return cleaned, nil
}

func (s *Service) PublicURL(relPath string) string {
	cfg := s.settingsSvc.Get()
	if cfg.ImageStorage.Enabled && cfg.ImageStorage.PublicBaseURL != "" {
		return strings.TrimRight(cfg.ImageStorage.PublicBaseURL, "/") + "/" + relPath
	}
	if cfg.BaseURL != "" {
		return strings.TrimRight(cfg.BaseURL, "/") + "/images/" + relPath
	}
	return "/images/" + relPath
}

func (s *Service) ThumbnailURL(relPath string) string {
	return "/image-thumbnails/" + relPath
}

// Save stores a new image asset according to configured local/webdav/both mode.
func (s *Service) Save(ctx context.Context, data []byte, formatHint string) (IndexEntry, string, error) {
	fmtName, w, h, _ := media.DetectFormatAndSize(data)
	if fmtName == "" {
		fmtName = formatHint
	}
	mimeType, ext := media.MimeAndExt(fmtName)
	now := time.Now().UTC()
	dateDir := now.Format("2006-01-02")
	id := strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	filename := id + ext
	relPath := dateDir + "/" + filename

	cfg := s.settingsSvc.Get()
	mode := "local"
	if cfg.ImageStorage.Enabled {
		mode = cfg.ImageStorage.Mode
	}

	storedLocal := false
	storedWebDAV := false
	if mode == "local" || mode == "both" {
		fullPath := filepath.Join(s.imagesDir, filepath.FromSlash(relPath))
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
			return IndexEntry{}, "", err
		}
		if err := os.WriteFile(fullPath, data, 0o644); err != nil {
			return IndexEntry{}, "", err
		}
		storedLocal = true
	}
	if mode == "webdav" || mode == "both" {
		if err := s.uploadWebDAV(ctx, cfg.ImageStorage, relPath, data); err != nil {
			if !storedLocal {
				// Fallback to local if webdav fails so image is not lost
				fullPath := filepath.Join(s.imagesDir, filepath.FromSlash(relPath))
				_ = os.MkdirAll(filepath.Dir(fullPath), 0o755)
				_ = os.WriteFile(fullPath, data, 0o644)
				storedLocal = true
			}
		} else {
			storedWebDAV = true
		}
	}

	var wp, hp *int
	if w > 0 && h > 0 {
		wp, hp = &w, &h
	}
	sum := sha256.Sum256(data)
	entry := IndexEntry{
		ID:        id,
		Path:      relPath,
		Filename:  filename,
		SizeBytes: int64(len(data)),
		CreatedAt: now.Format(time.RFC3339),
		Date:      dateDir,
		MimeType:  mimeType,
		Width:     wp,
		Height:    hp,
		Local:     storedLocal,
		WebDAV:    storedWebDAV,
		SHA256:    hex.EncodeToString(sum[:]),
	}

	s.mu.Lock()
	s.index[relPath] = entry
	_ = s.saveIndexLocked()
	s.mu.Unlock()

	return entry, s.PublicURL(relPath), nil
}

func (s *Service) ReadImage(ctx context.Context, rawRel string) ([]byte, string, string, error) {
	rel, err := cleanRelPath(rawRel)
	if err != nil {
		return nil, "", "", err
	}
	localPath := filepath.Join(s.imagesDir, filepath.FromSlash(rel))
	if data, err := os.ReadFile(localPath); err == nil {
		fmtName, _, _, _ := media.DetectFormatAndSize(data)
		ct, _ := media.MimeAndExt(fmtName)
		return data, ct, filepath.Base(rel), nil
	}

	cfg := s.settingsSvc.Get()
	if cfg.ImageStorage.Enabled && cfg.ImageStorage.WebDAVURL != "" {
		if data, err := s.downloadWebDAV(ctx, cfg.ImageStorage, rel); err == nil {
			fmtName, _, _, _ := media.DetectFormatAndSize(data)
			ct, _ := media.MimeAndExt(fmtName)
			return data, ct, filepath.Base(rel), nil
		}
	}
	return nil, "", "", ErrNotFound
}

func (s *Service) ReadThumbnail(ctx context.Context, rawRel string) ([]byte, string, error) {
	rel, err := cleanRelPath(rawRel)
	if err != nil {
		return nil, "", err
	}
	thumbPath := filepath.Join(s.thumbsDir, filepath.FromSlash(rel)+".thumb")
	if data, err := os.ReadFile(thumbPath); err == nil {
		if media.IsSVG(data) {
			return data, "image/svg+xml", nil
		}
		return data, "image/png", nil
	}
	imgData, _, _, err := s.ReadImage(ctx, rel)
	if err != nil {
		return nil, "", err
	}
	thumb, ct, err := media.GenerateThumbnail(imgData)
	if err != nil {
		return nil, "", err
	}
	_ = os.MkdirAll(filepath.Dir(thumbPath), 0o755)
	_ = os.WriteFile(thumbPath, thumb, 0o644)
	return thumb, ct, nil
}

func (s *Service) QueryGallery(startDate, endDate, tag, search string, page, pageSize int) GalleryPage {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 24
	}
	if pageSize > 500 {
		pageSize = 500
	}
	cfg := s.settingsSvc.Get()
	retHours := cfg.ImageRetentionHours
	if retHours < 1 {
		retHours = 24
	}
	now := time.Now().UTC()

	s.mu.RLock()
	entries := make([]IndexEntry, 0, len(s.index))
	for _, e := range s.index {
		entries = append(entries, e)
	}
	tagSet := map[string]struct{}{}
	for _, ts := range s.tags {
		for _, t := range ts {
			if t != "" {
				tagSet[t] = struct{}{}
			}
		}
	}
	tagsCopy := make(map[string][]string, len(s.tags))
	for k, v := range s.tags {
		tagsCopy[k] = append([]string(nil), v...)
	}
	s.mu.RUnlock()

	sort.Slice(entries, func(i, j int) bool { return entries[i].CreatedAt > entries[j].CreatedAt })

	allTags := make([]string, 0, len(tagSet))
	for t := range tagSet {
		allTags = append(allTags, t)
	}
	sort.Strings(allTags)

	var filtered []GalleryItem
	var totalBytes int64
	for _, e := range entries {
		if startDate != "" && e.Date < startDate {
			continue
		}
		if endDate != "" && e.Date > endDate {
			continue
		}
		itemTags := tagsCopy[e.Path]
		if itemTags == nil {
			itemTags = []string{}
		}
		if tag != "" {
			matched := false
			for _, t := range itemTags {
				if t == tag {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		if kw := strings.ToLower(strings.TrimSpace(search)); kw != "" {
			if !strings.Contains(strings.ToLower(e.Filename), kw) && !strings.Contains(strings.ToLower(e.Path), kw) {
				continue
			}
		}

		storageKind := "local"
		if e.Local && e.WebDAV {
			storageKind = "both"
		} else if e.WebDAV {
			storageKind = "webdav"
		}
		var expiresAt *string
		var expiresIn *int64
		expired := false
		if ct, err := time.Parse(time.RFC3339, e.CreatedAt); err == nil {
			exp := ct.Add(time.Duration(retHours) * time.Hour)
			expStr := exp.Format(time.RFC3339)
			expiresAt = &expStr
			rem := int64(exp.Sub(now).Seconds())
			if rem < 0 {
				rem = 0
				expired = true
			}
			expiresIn = &rem
		}
		totalBytes += e.SizeBytes
		filtered = append(filtered, GalleryItem{
			ID:               e.ID,
			Path:             e.Path,
			Filename:         e.Filename,
			URL:              s.PublicURL(e.Path),
			ThumbnailURL:     s.ThumbnailURL(e.Path),
			SizeBytes:        e.SizeBytes,
			CreatedAt:        e.CreatedAt,
			Date:             e.Date,
			MediaType:        "image",
			Expired:          expired,
			ExpiresAt:        expiresAt,
			ExpiresInSeconds: expiresIn,
			Tags:             itemTags,
			Storage:          storageKind,
			Local:            e.Local,
			WebDAV:           e.WebDAV,
			Available:        e.Local || e.WebDAV,
			Width:            e.Width,
			Height:           e.Height,
			GenBoxPush:       e.GenBoxPush,
		})
	}

	total := len(filtered)
	pageCount := (total + pageSize - 1) / pageSize
	if pageCount < 1 {
		pageCount = 1
	}
	start := (page - 1) * pageSize
	var pageItems []GalleryItem
	if start < total {
		end := start + pageSize
		if end > total {
			end = total
		}
		pageItems = filtered[start:end]
	} else {
		pageItems = []GalleryItem{}
	}

	return GalleryPage{
		SchemaVersion:  1,
		GeneratedAt:    now.Format(time.RFC3339),
		Items:          pageItems,
		Total:          total,
		TotalSizeBytes: totalBytes,
		RetentionHours: retHours,
		Capabilities: map[string]any{
			"genbox_push": cfg.GenBoxPush.Enabled && cfg.GenBoxPush.BaseURL != "",
		},
		Facets: map[string]any{
			"media_types": map[string]int{"all": total, "image": total},
			"tags":        allTags,
		},
		MediaType: "all",
		Page:      page,
		PageSize:  pageSize,
		PageCount: pageCount,
		HasMore:   page < pageCount,
	}
}

func (s *Service) Delete(ctx context.Context, paths []string, startDate, endDate string, allMatching bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	targets := map[string]IndexEntry{}
	if allMatching {
		for k, e := range s.index {
			if startDate != "" && e.Date < startDate {
				continue
			}
			if endDate != "" && e.Date > endDate {
				continue
			}
			targets[k] = e
		}
	} else {
		for _, p := range paths {
			if rel, err := cleanRelPath(p); err == nil {
				if e, ok := s.index[rel]; ok {
					targets[rel] = e
				}
			}
		}
	}

	cfg := s.settingsSvc.Get()
	removed := 0
	for rel, e := range targets {
		_ = os.Remove(filepath.Join(s.imagesDir, filepath.FromSlash(rel)))
		_ = os.Remove(filepath.Join(s.thumbsDir, filepath.FromSlash(rel)+".thumb"))
		if e.WebDAV && cfg.ImageStorage.Enabled && cfg.ImageStorage.WebDAVURL != "" {
			_ = s.deleteWebDAV(ctx, cfg.ImageStorage, rel)
		}
		delete(s.index, rel)
		delete(s.tags, rel)
		removed++
	}
	if removed > 0 {
		_ = s.saveIndexLocked()
		_ = s.saveTagsLocked()
	}
	return removed
}

func (s *Service) SetTags(rawPath string, newTags []string) ([]string, error) {
	rel, err := cleanRelPath(rawPath)
	if err != nil {
		return nil, err
	}
	seen := map[string]struct{}{}
	clean := make([]string, 0, len(newTags))
	for _, t := range newTags {
		v := strings.TrimSpace(t)
		if v != "" {
			if _, ok := seen[v]; !ok {
				seen[v] = struct{}{}
				clean = append(clean, v)
			}
		}
	}
	s.mu.Lock()
	if len(clean) == 0 {
		delete(s.tags, rel)
	} else {
		s.tags[rel] = clean
	}
	_ = s.saveTagsLocked()
	s.mu.Unlock()
	return clean, nil
}

func (s *Service) BuildZip(ctx context.Context, paths []string) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	added := 0
	for _, p := range paths {
		data, _, name, err := s.ReadImage(ctx, p)
		if err != nil {
			continue
		}
		w, err := zw.Create(name)
		if err != nil {
			continue
		}
		_, _ = w.Write(data)
		added++
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	if added == 0 {
		return nil, ErrNotFound
	}
	return buf.Bytes(), nil
}

func (s *Service) StorageStats() map[string]any {
	s.mu.RLock()
	count := len(s.index)
	var totalBytes int64
	for _, e := range s.index {
		totalBytes += e.SizeBytes
	}
	s.mu.RUnlock()

	var totalMB, usedMB, freeMB uint64
	if du, err := disk.Usage(s.dataDir); err == nil && du != nil {
		totalMB = du.Total / (1024 * 1024)
		usedMB = du.Used / (1024 * 1024)
		freeMB = du.Free / (1024 * 1024)
	}
	return map[string]any{
		"disk_total_mb":    totalMB,
		"disk_used_mb":     usedMB,
		"disk_free_mb":     freeMB,
		"image_count":      count,
		"image_size_mb":    totalBytes / (1024 * 1024),
		"image_size_bytes": totalBytes,
	}
}

func (s *Service) CompressLocal() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	compressed := 0
	var saved int64
	for rel, e := range s.index {
		if !e.Local {
			continue
		}
		full := filepath.Join(s.imagesDir, filepath.FromSlash(rel))
		data, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		smaller, changed, err := media.CompressImage(data)
		if err != nil || !changed {
			continue
		}
		if err := os.WriteFile(full, smaller, 0o644); err == nil {
			saved += int64(len(data) - len(smaller))
			e.SizeBytes = int64(len(smaller))
			s.index[rel] = e
			compressed++
		}
	}
	if compressed > 0 {
		_ = s.saveIndexLocked()
	}
	return map[string]any{
		"compressed":  compressed,
		"saved_bytes": saved,
		"saved_mb":    saved / (1024 * 1024),
		"message":     fmt.Sprintf("已压缩 %d 张图片，节省 %d MB", compressed, saved/(1024*1024)),
	}
}

func (s *Service) RetentionCleanup(ctx context.Context, overrideHours *int, dryRun bool) map[string]any {
	hours := s.settingsSvc.Get().ImageRetentionHours
	if overrideHours != nil && *overrideHours > 0 {
		hours = *overrideHours
	}
	if hours < 1 {
		hours = 24
	}
	cutoff := time.Now().UTC().Add(-time.Duration(hours) * time.Hour)

	s.mu.RLock()
	var expiredPaths []string
	var removedBytes int64
	for rel, e := range s.index {
		if ct, err := time.Parse(time.RFC3339, e.CreatedAt); err == nil && ct.Before(cutoff) {
			expiredPaths = append(expiredPaths, rel)
			removedBytes += e.SizeBytes
		}
	}
	s.mu.RUnlock()

	removed := len(expiredPaths)
	if !dryRun && removed > 0 {
		removed = s.Delete(ctx, expiredPaths, "", "", false)
	}
	return map[string]any{
		"removed":            removed,
		"removed_size_bytes": removedBytes,
		"retention_hours":    hours,
		"dry_run":            dryRun,
		"message":            fmt.Sprintf("清理过期图片 %d 张", removed),
	}
}

func (s *Service) CleanupToTargetFreeMB(ctx context.Context, targetFreeMB int, dryRun bool) map[string]any {
	if targetFreeMB < 1 {
		targetFreeMB = 500
	}
	var currentFreeMB int64
	if du, err := disk.Usage(s.dataDir); err == nil && du != nil {
		currentFreeMB = int64(du.Free / (1024 * 1024))
	}
	if currentFreeMB >= int64(targetFreeMB) {
		return map[string]any{
			"removed":         0,
			"freed_mb":        0,
			"target_free_mb":  targetFreeMB,
			"current_free_mb": currentFreeMB,
			"done":            true,
			"dry_run":         dryRun,
			"message":         "当前可用空间已满足目标",
		}
	}

	s.mu.RLock()
	entries := make([]IndexEntry, 0, len(s.index))
	for _, e := range s.index {
		if e.Local {
			entries = append(entries, e)
		}
	}
	s.mu.RUnlock()
	sort.Slice(entries, func(i, j int) bool { return entries[i].CreatedAt < entries[j].CreatedAt })

	needBytes := (int64(targetFreeMB) - currentFreeMB) * 1024 * 1024
	var toDel []string
	var freed int64
	for _, e := range entries {
		if freed >= needBytes {
			break
		}
		toDel = append(toDel, e.Path)
		freed += e.SizeBytes
	}
	removed := len(toDel)
	if !dryRun && removed > 0 {
		removed = s.Delete(ctx, toDel, "", "", false)
	}
	freedMB := freed / (1024 * 1024)
	return map[string]any{
		"removed":         removed,
		"freed_mb":        freedMB,
		"target_free_mb":  targetFreeMB,
		"current_free_mb": currentFreeMB + freedMB,
		"done":            currentFreeMB+freedMB >= int64(targetFreeMB),
		"dry_run":         dryRun,
		"message":         fmt.Sprintf("已清理 %d 张最旧图片，释放约 %d MB", removed, freedMB),
	}
}

func (s *Service) PushToGenBox(ctx context.Context, rawPath string) (map[string]any, error) {
	cfg := s.settingsSvc.Get().GenBoxPush
	if !cfg.Enabled || cfg.BaseURL == "" {
		return nil, errors.New("GenBox 推送未启用")
	}
	rel, err := cleanRelPath(rawPath)
	if err != nil {
		return nil, err
	}
	data, _, filename, err := s.ReadImage(ctx, rel)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])

	client := tlsclient.NewReqClient(tlsclient.Options{Timeout: time.Duration(cfg.TimeoutSecs) * time.Second})
	req := client.R().SetContext(ctx).
		SetFileBytes("file", filename, data).
		SetFormData(map[string]string{
			"source_id": cfg.SourceID,
			"sha256":    digest,
		})
	if cfg.PushKey != "" {
		req.SetHeader("Authorization", "Bearer "+cfg.PushKey)
	}
	resp, err := req.Post(strings.TrimRight(cfg.BaseURL, "/") + "/api/sync/push")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("GenBox 推送失败 HTTP %d", resp.StatusCode)
	}

	now := time.Now().UTC().Format(time.RFC3339)
	state := &GenBoxPushState{
		Status:    "imported",
		Label:     "已推送",
		SHA256:    digest,
		UpdatedAt: now,
	}
	s.mu.Lock()
	if e, ok := s.index[rel]; ok {
		e.GenBoxPush = state
		s.index[rel] = e
		_ = s.saveIndexLocked()
	}
	s.mu.Unlock()

	return map[string]any{
		"status":          state.Status,
		"label":           state.Label,
		"sha256":          state.SHA256,
		"updated_at":      state.UpdatedAt,
		"path":            rel,
		"source_retained": true,
	}, nil
}

// --- WebDAV helpers ---

func webdavTargetURL(cfg settings.ImageStorage, relPath string) string {
	root := strings.Trim(cfg.WebDAVRootPath, "/")
	base := strings.TrimRight(cfg.WebDAVURL, "/")
	if relPath == "" {
		return base + "/" + root
	}
	return base + "/" + root + "/" + strings.TrimLeft(relPath, "/")
}

func (s *Service) TestWebDAV(ctx context.Context) map[string]any {
	cfg := s.settingsSvc.Get().ImageStorage
	if cfg.WebDAVURL == "" {
		msg := "WebDAV URL 未配置"
		return map[string]any{"ok": false, "status": 0, "error": msg}
	}
	client := tlsclient.NewReqClient(tlsclient.Options{Timeout: 15 * time.Second})
	req := client.R().SetContext(ctx)
	if cfg.WebDAVUsername != "" {
		req.SetBasicAuth(cfg.WebDAVUsername, cfg.WebDAVPassword)
	}
	resp, err := req.Send("OPTIONS", cfg.WebDAVURL)
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "error": err.Error()}
	}
	ok := resp.StatusCode >= 200 && resp.StatusCode < 400
	var errVal any = nil
	if !ok {
		errVal = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return map[string]any{"ok": ok, "status": resp.StatusCode, "error": errVal}
}

func (s *Service) SyncLocalToWebDAV(ctx context.Context) (map[string]any, error) {
	cfg := s.settingsSvc.Get().ImageStorage
	if !cfg.Enabled || cfg.WebDAVURL == "" {
		return nil, errors.New("WebDAV 未启用或未配置")
	}
	s.mu.RLock()
	entries := make([]IndexEntry, 0, len(s.index))
	for _, e := range s.index {
		entries = append(entries, e)
	}
	s.mu.RUnlock()

	uploaded, skipped, failed := 0, 0, 0
	failures := []map[string]string{}
	for _, e := range entries {
		if e.WebDAV || !e.Local {
			skipped++
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.imagesDir, filepath.FromSlash(e.Path)))
		if err != nil {
			failed++
			failures = append(failures, map[string]string{"path": e.Path, "error": err.Error()})
			continue
		}
		if err := s.uploadWebDAV(ctx, cfg, e.Path, data); err != nil {
			failed++
			failures = append(failures, map[string]string{"path": e.Path, "error": err.Error()})
			continue
		}
		s.mu.Lock()
		if cur, ok := s.index[e.Path]; ok {
			cur.WebDAV = true
			s.index[e.Path] = cur
		}
		s.mu.Unlock()
		uploaded++
	}
	if uploaded > 0 {
		s.mu.Lock()
		_ = s.saveIndexLocked()
		s.mu.Unlock()
	}
	return map[string]any{
		"uploaded": uploaded,
		"skipped":  skipped,
		"failed":   failed,
		"errors":   failures,
	}, nil
}

func (s *Service) ensureWebDAVDirs(ctx context.Context, cfg settings.ImageStorage, relPath string) error {
	base := strings.TrimRight(cfg.WebDAVURL, "/")
	fullRel := strings.Trim(cfg.WebDAVRootPath, "/")
	dirPart := ""
	if idx := strings.LastIndex(relPath, "/"); idx > 0 {
		dirPart = strings.Trim(relPath[:idx], "/")
	}
	var segments []string
	for _, seg := range strings.Split(fullRel, "/") {
		if seg != "" {
			segments = append(segments, seg)
		}
	}
	for _, seg := range strings.Split(dirPart, "/") {
		if seg != "" {
			segments = append(segments, seg)
		}
	}
	if len(segments) == 0 {
		return nil
	}

	client := tlsclient.NewReqClient(tlsclient.Options{Timeout: 15 * time.Second})
	cur := base
	for _, seg := range segments {
		cur += "/" + seg
		s.mu.RLock()
		_, cached := s.webdavDirs[cur]
		s.mu.RUnlock()
		if cached {
			continue
		}
		req := client.R().SetContext(ctx)
		if cfg.WebDAVUsername != "" {
			req.SetBasicAuth(cfg.WebDAVUsername, cfg.WebDAVPassword)
		}
		resp, err := req.Send("MKCOL", cur+"/")
		if err != nil {
			return err
		}
		// 200/201/204 created, 301/405 already exists
		if resp.StatusCode >= 400 && resp.StatusCode != http.StatusMethodNotAllowed && resp.StatusCode != http.StatusConflict {
			return fmt.Errorf("WebDAV MKCOL %s HTTP %d", cur, resp.StatusCode)
		}
		s.mu.Lock()
		s.webdavDirs[cur] = struct{}{}
		s.mu.Unlock()
	}
	return nil
}

func (s *Service) uploadWebDAV(ctx context.Context, cfg settings.ImageStorage, relPath string, data []byte) error {
	if cfg.WebDAVURL == "" {
		return errors.New("webdav_url missing")
	}
	if err := s.ensureWebDAVDirs(ctx, cfg, relPath); err != nil {
		return err
	}
	client := tlsclient.NewReqClient(tlsclient.Options{Timeout: 30 * time.Second})
	req := client.R().SetContext(ctx).SetBodyBytes(data)
	if cfg.WebDAVUsername != "" {
		req.SetBasicAuth(cfg.WebDAVUsername, cfg.WebDAVPassword)
	}
	resp, err := req.Put(webdavTargetURL(cfg, relPath))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("WebDAV PUT HTTP %d", resp.StatusCode)
	}
	return nil
}

func (s *Service) downloadWebDAV(ctx context.Context, cfg settings.ImageStorage, relPath string) ([]byte, error) {
	client := tlsclient.NewReqClient(tlsclient.Options{Timeout: 30 * time.Second})
	req := client.R().SetContext(ctx)
	if cfg.WebDAVUsername != "" {
		req.SetBasicAuth(cfg.WebDAVUsername, cfg.WebDAVPassword)
	}
	resp, err := req.Get(webdavTargetURL(cfg, relPath))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("WebDAV GET HTTP %d", resp.StatusCode)
	}
	return resp.Bytes(), nil
}

func (s *Service) deleteWebDAV(ctx context.Context, cfg settings.ImageStorage, relPath string) error {
	client := tlsclient.NewReqClient(tlsclient.Options{Timeout: 15 * time.Second})
	req := client.R().SetContext(ctx)
	if cfg.WebDAVUsername != "" {
		req.SetBasicAuth(cfg.WebDAVUsername, cfg.WebDAVPassword)
	}
	_, err := req.Delete(webdavTargetURL(cfg, relPath))
	return err
}
