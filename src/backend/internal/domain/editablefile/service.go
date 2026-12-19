package editablefile

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/account"
	"chatgpt2api/internal/domain/settings"
	"chatgpt2api/internal/upstream/chatgpt"
)

const (
	EditablePPTPrompt = `我需要你根据用户的需求，来制作一个可以编辑的PPT，你可以使用Agent来做，你不要再继续询问用户问题，内容风格、版式、配色、内容结构和页面信息你可以自行补充并直接执行。整体的流程如下：
1. 用生图的方式，帮我生成一个精美的产品介绍ppt，5-6个页面
2. 帮我把以上涉及到的所有图像和形状素材拆分成单独png，每个素材单独一张图片，不要有遗漏，让我可以直接在ppt里拼接素材还原，不要文字
3. 利用以上所有图片和形状素材，帮我还原你第一次生成的展示ppt，我需要是可编辑的ppt格式，主要部分需要你单独还原插入，文字需要可以编辑
最后只需要给我生成一个PPT文件，以及生成中遇到的各种素材压缩包zip文件就行。`

	EditablePSDPrompt = "帮我生成这个图像，把这张海报分成若干图像，包括背景图，每个元素不要改位置，这样子我可以直接在 平时里无需拖动，底色为白色，不要伪透明底。再帮我将以上拆分的图像拼合成一个psd文件，去除白色底，不要改变每个图层的相应位置，保留每个元素所在图层的相应位置，保留每个元素的图层，最后只需要给我输出psd文件，以及每个图层的zip文件"
)

var (
	ErrNotFound = errors.New("editable file task not found")
	ErrInvalid  = errors.New("invalid editable file request")
	ErrConflict = errors.New("task is still active and cannot be deleted")

	validClientIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,160}$`)
	allowedExts     = map[string]bool{".ppt": true, ".pptx": true, ".psd": true, ".zip": true}
)

type TaskView struct {
	ID             string         `json:"id"`
	Status         string         `json:"status"` // queued|running|success|error
	StatusLabel    string         `json:"status_label"`
	StatusTone     string         `json:"status_tone"`
	StatusIcon     string         `json:"status_icon"`
	IsActive       bool           `json:"is_active"`
	Kind           string         `json:"kind"` // ppt|psd
	CreatedAt      string         `json:"created_at"`
	UpdatedAt      string         `json:"updated_at"`
	ElapsedSeconds int64          `json:"elapsed_seconds"`
	CanDownload    bool           `json:"can_download"`
	CanDelete      bool           `json:"can_delete"`
	Result         map[string]any `json:"result,omitempty"`
	Error          string         `json:"error,omitempty"`
}

type Service struct {
	db          *gorm.DB
	filesDir    string
	settingsSvc *settings.Service
	accountSvc  *account.Service
	upstream    *chatgpt.Client
}

func NewService(db *gorm.DB, dataDir string, settingsSvc *settings.Service, accountSvc *account.Service, upstream *chatgpt.Client) (*Service, error) {
	dir := filepath.Join(dataDir, "files")
	if err := os.MkdirAll(filepath.Join(dir, "ppt"), 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(dir, "psd"), 0o755); err != nil {
		return nil, err
	}
	return &Service{
		db:          db,
		filesDir:    dir,
		settingsSvc: settingsSvc,
		accountSvc:  accountSvc,
		upstream:    upstream,
	}, nil
}

func toTaskView(row database.EditableFileTask) TaskView {
	status, label, tone, icon := "queued", "排队中", "muted", "clock"
	isActive := false
	switch row.Status {
	case "queued":
		isActive = true
	case "running":
		status, label, tone, icon = "running", "生成中", "warning", "loader"
		isActive = true
	case "completed", "success":
		status, label, tone, icon = "success", "已完成", "success", "check"
	default:
		status, label, tone, icon = "error", "失败", "danger", "alert"
	}
	var elapsed int64
	if row.CompletedAt != nil {
		elapsed = int64(row.CompletedAt.Sub(row.CreatedAt).Seconds())
	} else {
		elapsed = int64(time.Since(row.CreatedAt).Seconds())
	}
	if elapsed < 0 {
		elapsed = 0
	}
	v := TaskView{
		ID:             row.ID,
		Status:         status,
		StatusLabel:    label,
		StatusTone:     tone,
		StatusIcon:     icon,
		IsActive:       isActive,
		Kind:           row.FileType,
		CreatedAt:      row.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt:      row.UpdatedAt.UTC().Format(time.RFC3339),
		ElapsedSeconds: elapsed,
		CanDownload:    status == "success" && (row.PrimaryAssetURL != "" || row.ZipAssetURL != ""),
		CanDelete:      !isActive,
		Error:          row.ErrorMessage,
	}
	if status == "success" {
		res := map[string]any{"conversation_id": row.ConversationID}
		if row.PrimaryAssetURL != "" {
			res["primary_url"] = row.PrimaryAssetURL
		}
		if row.ZipAssetURL != "" {
			res["zip_url"] = row.ZipAssetURL
		}
		v.Result = res
	}
	return v
}

func (s *Service) CreateTask(ownerID, kind, prompt, clientTaskID string, base64Images []string) (TaskView, error) {
	k := strings.ToLower(strings.TrimSpace(kind))
	if k != "ppt" && k != "psd" {
		return TaskView{}, fmt.Errorf("%w: kind must be ppt or psd", ErrInvalid)
	}
	id := strings.TrimSpace(clientTaskID)
	if id != "" {
		if !validClientIDRe.MatchString(id) {
			return TaskView{}, fmt.Errorf("%w: invalid client_task_id", ErrInvalid)
		}
		var existing database.EditableFileTask
		if err := s.db.Where("id = ? AND owner_key_id = ?", id, ownerID).First(&existing).Error; err == nil {
			return toTaskView(existing), nil
		}
	} else {
		id = "ef_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	}

	detailBytes, _ := json.Marshal(map[string]any{"ref_count": len(base64Images)})
	now := time.Now().UTC()
	row := database.EditableFileTask{
		ID:         id,
		OwnerKeyID: ownerID,
		FileType:   k,
		Status:     "queued",
		Prompt:     strings.TrimSpace(prompt),
		Model:      "gpt-5-5-thinking",
		DetailJSON: string(detailBytes),
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if err := s.db.Create(&row).Error; err != nil {
		return TaskView{}, err
	}
	imgsCopy := append([]string(nil), base64Images...)
	go s.executeTask(row.ID, imgsCopy)
	return toTaskView(row), nil
}

func buildEditablePrompt(kind, userPrompt string) string {
	fixed := EditablePPTPrompt
	if kind == "psd" {
		fixed = EditablePSDPrompt
	}
	up := strings.TrimSpace(userPrompt)
	if up == "" {
		return fixed
	}
	return fixed + "\n\n用户需求：\n" + up
}

func decodeBase64Img(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(strings.ToLower(s), "data:") {
		if idx := strings.IndexByte(s, ','); idx >= 0 {
			s = s[idx+1:]
		}
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		b, err = base64.RawStdEncoding.DecodeString(s)
	}
	return b, err
}

func (s *Service) executeTask(taskID string, base64Images []string) {
	var row database.EditableFileTask
	if err := s.db.Where("id = ?", taskID).First(&row).Error; err != nil {
		return
	}
	now := time.Now().UTC()
	row.Status = "running"
	row.UpdatedAt = now
	_ = s.db.Save(&row).Error

	acc, err := s.accountSvc.SelectAccount(false, nil)
	if err != nil {
		s.failTask(&row, "no_account", err.Error())
		return
	}
	row.AccountID = acc.ID
	proxyURL := s.accountSvc.ResolveProxyForAccount(acc)

	// Upload optional base64 reference images
	var refs []chatgpt.UploadedFile
	for i, b64 := range base64Images {
		rawImg, decErr := decodeBase64Img(b64)
		if decErr != nil || len(rawImg) == 0 {
			continue
		}
		if up, upErr := s.upstream.UploadImage(context.Background(), acc, proxyURL, rawImg, fmt.Sprintf("ref_%d.png", i+1)); upErr == nil {
			refs = append(refs, up)
		}
	}

	fullPrompt := buildEditablePrompt(row.FileType, row.Prompt)
	res, err := s.upstream.StreamConversation(context.Background(), acc, proxyURL, chatgpt.ConversationRequest{
		Model:           row.Model,
		Messages:        []chatgpt.ConversationMessage{{Role: "user", Content: fullPrompt}},
		HistoryDisabled: false,
		References:      refs,
		ThinkingEffort:  "extended",
	}, nil)
	if err != nil {
		s.failTask(&row, "upstream_failed", err.Error())
		return
	}
	row.ConversationID = res.ConversationID

	// Poll conversation for /mnt/data/*.{pptx,psd,zip} sandbox artifacts
	var artifacts []chatgpt.EditableArtifact
	if res.ConversationID != "" {
		deadline := time.Now().Add(5 * time.Minute)
		for time.Now().Before(deadline) {
			snap, gErr := s.upstream.GetConversation(context.Background(), acc, proxyURL, res.ConversationID, row.FileType)
			if gErr == nil && len(snap.Artifacts) > 0 {
				artifacts = snap.Artifacts
				hasPrimary, hasZip := false, false
				for _, a := range artifacts {
					low := strings.ToLower(a.Name)
					if strings.HasSuffix(low, ".zip") {
						hasZip = true
					} else if strings.HasSuffix(low, ".ppt") || strings.HasSuffix(low, ".pptx") || strings.HasSuffix(low, ".psd") {
						hasPrimary = true
					}
				}
				if hasPrimary && hasZip {
					break
				}
				if snap.Terminal {
					break
				}
			}
			time.Sleep(5 * time.Second)
		}
	}

	assetID := "asset-" + uuid.NewString()
	baseURL := strings.TrimRight(s.settingsSvc.Get().BaseURL, "/")

	saveArtifact := func(data []byte, fname string, isZip bool) {
		safeName := sanitizeFileName(fname)
		relPath := path.Join(row.FileType, assetID, safeName)
		fullPath := filepath.Join(s.filesDir, filepath.FromSlash(relPath))
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
			return
		}
		if err := os.WriteFile(fullPath, data, 0o644); err != nil {
			return
		}
		pubURL := "/files/" + relPath
		if baseURL != "" {
			pubURL = baseURL + pubURL
		}
		if isZip {
			if row.ZipAssetURL == "" {
				row.ZipAssetPath = relPath
				row.ZipAssetURL = pubURL
			}
		} else if row.PrimaryAssetURL == "" {
			row.PrimaryAssetPath = relPath
			row.PrimaryAssetURL = pubURL
		}
	}

	// Prefer Code Interpreter sandbox downloads
	for _, art := range artifacts {
		if art.SandboxPath == "" {
			continue
		}
		data, dlErr := s.upstream.DownloadInterpreterFile(context.Background(), acc, proxyURL, res.ConversationID, art.MessageID, art.SandboxPath)
		if dlErr != nil || len(data) == 0 {
			continue
		}
		isZip := strings.HasSuffix(strings.ToLower(art.Name), ".zip")
		saveArtifact(data, art.Name, isZip)
	}

	// Fallback to file-service IDs if sandbox download yielded nothing
	if row.PrimaryAssetURL == "" {
		for i, fid := range res.ImageFileIDs {
			data, _, dlErr := s.upstream.DownloadAsset(context.Background(), acc, proxyURL, fid)
			if dlErr != nil || len(data) == 0 {
				continue
			}
			ext := "." + row.FileType
			isZip := false
			if row.FileType == "ppt" && i == 0 {
				ext = ".pptx"
			} else if i > 0 {
				ext = ".zip"
				isZip = true
			}
			saveArtifact(data, fmt.Sprintf("output-%d%s", i+1, ext), isZip)
		}
	}

	done := time.Now().UTC()
	if row.PrimaryAssetURL == "" {
		s.failTask(&row, "no_artifacts", "上游未生成可下载的可编辑文件")
		return
	}
	row.Status = "completed"
	row.CompletedAt = &done
	row.UpdatedAt = done
	_ = s.db.Save(&row).Error
}

func sanitizeFileName(name string) string {
	base := path.Base(strings.ReplaceAll(name, "\\", "/"))
	var sb strings.Builder
	for _, r := range base {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			sb.WriteRune(r)
		} else {
			sb.WriteByte('_')
		}
	}
	out := sb.String()
	if out == "" || out == "." || out == ".." {
		return "output.bin"
	}
	return out
}

func (s *Service) failTask(row *database.EditableFileTask, code, msg string) {
	done := time.Now().UTC()
	row.Status = "failed"
	row.ErrorCode = code
	row.ErrorMessage = msg
	row.CompletedAt = &done
	row.UpdatedAt = done
	_ = s.db.Save(row).Error
}

func (s *Service) ListTasks(ownerID string, ids []string, limit int) (items []TaskView, missing []string) {
	items = []TaskView{}
	missing = []string{}
	if len(ids) > 0 {
		var rows []database.EditableFileTask
		q := s.db.Where("id IN ?", ids)
		if ownerID != "admin" {
			q = q.Where("owner_key_id = ?", ownerID)
		}
		_ = q.Find(&rows).Error
		byID := make(map[string]database.EditableFileTask, len(rows))
		for _, r := range rows {
			byID[r.ID] = r
		}
		for _, id := range ids {
			if r, ok := byID[id]; ok {
				items = append(items, toTaskView(r))
			} else {
				missing = append(missing, id)
			}
		}
		return items, missing
	}

	q := s.db.Order("created_at desc")
	if ownerID != "admin" {
		q = q.Where("owner_key_id = ?", ownerID)
	}
	if limit > 0 && limit <= 100 {
		q = q.Limit(limit)
	} else {
		q = q.Limit(50)
	}
	var rows []database.EditableFileTask
	_ = q.Find(&rows).Error
	for _, r := range rows {
		items = append(items, toTaskView(r))
	}
	return items, missing
}

func (s *Service) DeleteTask(ownerID, taskID string) error {
	var row database.EditableFileTask
	q := s.db.Where("id = ?", taskID)
	if ownerID != "admin" {
		q = q.Where("owner_key_id = ?", ownerID)
	}
	if err := q.First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}
	if row.Status == "queued" || row.Status == "running" {
		return ErrConflict
	}
	return s.db.Delete(&row).Error
}

// ResolvePublishedFile safely validates and returns the filesystem path for GET /files/{path}.
func (s *Service) ResolvePublishedFile(rawRel string) (fullPath string, filename string, err error) {
	cleaned := strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(rawRel, "\\", "/")), "/")
	parts := strings.Split(cleaned, "/")
	if len(parts) != 3 || (parts[0] != "ppt" && parts[0] != "psd") || !strings.HasPrefix(parts[1], "asset-") {
		return "", "", ErrNotFound
	}
	ext := strings.ToLower(path.Ext(parts[2]))
	if !allowedExts[ext] {
		return "", "", ErrNotFound
	}
	full := filepath.Join(s.filesDir, filepath.FromSlash(cleaned))
	info, statErr := os.Stat(full)
	if statErr != nil || info.IsDir() {
		return "", "", ErrNotFound
	}
	return full, parts[2], nil
}
