package imagestorage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"chatgpt2api/internal/media"
)

type ImportImageItem struct {
	Status string `json:"status"` // imported | duplicate | failed
	URL    string `json:"url,omitempty"`
	Path   string `json:"path,omitempty"`
	Error  string `json:"error,omitempty"`
}

type ImportImagesResult struct {
	Imported   int               `json:"imported"`
	Duplicated int               `json:"duplicated"`
	Failed     int               `json:"failed"`
	Items      []ImportImageItem `json:"items"`
	Message    string            `json:"message"`
}

// ImportImages stores browser-imported image bytes as Image Assets, skipping images already present in the gallery.
func (s *Service) ImportImages(ctx context.Context, images [][]byte) ImportImagesResult {
	s.importMu.Lock()
	defer s.importMu.Unlock()

	result := ImportImagesResult{Items: make([]ImportImageItem, 0, len(images))}
	existing := s.entriesBySHA256()
	failures := make([]string, 0)
	for _, data := range images {
		if len(data) == 0 {
			result.Failed++
			result.Items = append(result.Items, ImportImageItem{Status: "failed", Error: "图片内容为空"})
			failures = append(failures, "图片内容为空")
			continue
		}
		formatName, _, _, err := media.DetectFormatAndSize(data)
		if err != nil {
			message := fmt.Sprintf("无法识别的图片格式：%v", err)
			result.Failed++
			result.Items = append(result.Items, ImportImageItem{Status: "failed", Error: message})
			failures = append(failures, message)
			continue
		}
		if formatName == "svg" {
			if err := media.ValidateStaticSVG(data); err != nil {
				message := "SVG 图片包含不安全或无效内容"
				result.Failed++
				result.Items = append(result.Items, ImportImageItem{Status: "failed", Error: message})
				failures = append(failures, message)
				continue
			}
		}
		sum := sha256.Sum256(data)
		digest := hex.EncodeToString(sum[:])
		if entry, ok := existing[digest]; ok && s.entryAvailable(entry) {
			result.Duplicated++
			result.Items = append(result.Items, ImportImageItem{
				Status: "duplicate",
				URL:    s.PublicURL(entry.Path),
				Path:   entry.Path,
			})
			continue
		}
		entry, pubURL, err := s.Save(ctx, data, formatName)
		if err != nil {
			message := fmt.Sprintf("保存图片失败：%v", err)
			result.Failed++
			result.Items = append(result.Items, ImportImageItem{Status: "failed", Error: message})
			failures = append(failures, message)
			continue
		}
		existing[digest] = entry
		result.Imported++
		result.Items = append(result.Items, ImportImageItem{Status: "imported", URL: pubURL, Path: entry.Path})
	}

	result.Message = fmt.Sprintf("导入完成：新增 %d 张，跳过重复 %d 张", result.Imported, result.Duplicated)
	if result.Failed > 0 {
		result.Message += fmt.Sprintf("，失败 %d 张", result.Failed)
		if len(failures) > 0 {
			shown := failures
			if len(shown) > 3 {
				shown = shown[:3]
			}
			result.Message += "：" + strings.Join(shown, "；")
		}
	}
	return result
}

func (s *Service) entriesBySHA256() map[string]IndexEntry {
	s.mu.RLock()
	entries := make([]IndexEntry, 0, len(s.index))
	for _, entry := range s.index {
		entries = append(entries, entry)
	}
	s.mu.RUnlock()

	byHash := make(map[string]IndexEntry, len(entries))
	backfill := make(map[string]string)
	for _, entry := range entries {
		if entry.SHA256 != "" {
			byHash[entry.SHA256] = entry
			continue
		}
		if !entry.Local {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.imagesDir, filepath.FromSlash(entry.Path)))
		if err != nil {
			continue
		}
		sum := sha256.Sum256(data)
		digest := hex.EncodeToString(sum[:])
		entry.SHA256 = digest
		byHash[digest] = entry
		backfill[entry.Path] = digest
	}
	if len(backfill) > 0 {
		s.mu.Lock()
		changed := false
		for rel, digest := range backfill {
			if entry, ok := s.index[rel]; ok && entry.SHA256 == "" {
				entry.SHA256 = digest
				s.index[rel] = entry
				changed = true
			}
		}
		if changed {
			_ = s.saveIndexLocked()
		}
		s.mu.Unlock()
	}
	return byHash
}

func (s *Service) entryAvailable(entry IndexEntry) bool {
	if entry.WebDAV {
		return true
	}
	if !entry.Local {
		return false
	}
	_, err := os.Stat(filepath.Join(s.imagesDir, filepath.FromSlash(entry.Path)))
	return err == nil
}
