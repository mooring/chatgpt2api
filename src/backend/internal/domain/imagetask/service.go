package imagetask

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/account"
	"chatgpt2api/internal/domain/catalog"
	"chatgpt2api/internal/domain/imagestorage"
	"chatgpt2api/internal/domain/settings"
	"chatgpt2api/internal/domain/upload"
	"chatgpt2api/internal/imagedb"
	"chatgpt2api/internal/media"
	"chatgpt2api/internal/protocol/filter"
	"chatgpt2api/internal/upstream/chatgpt"
)

var (
	ErrQueueFull = errors.New("image task queue is full")
	ErrNotFound  = errors.New("image task not found")
	ErrInvalid   = errors.New("invalid image request")
)

type ImageTaskAsset struct {
	URL           string `json:"url"`
	Path          string `json:"path"`
	B64JSON       string `json:"b64_json"`
	RevisedPrompt string `json:"revised_prompt"`
	MimeType      string `json:"mime_type,omitempty"`
	Width         *int   `json:"width"`
	Height        *int   `json:"height"`
}

type ImageTaskActions struct {
	ResumePoll bool `json:"resume_poll"`
}

type AttemptDetail struct {
	Slot            int            `json:"slot"`
	Attempt         int            `json:"attempt"`
	AccountEmail    string         `json:"account_email"`
	ConversationID  string         `json:"conversation_id"`
	Status          string         `json:"status"`
	Outcome         string         `json:"outcome"`
	ResultStatus    string         `json:"result_status"`
	DurationMs      int64          `json:"duration_ms"`
	StatusCode      int            `json:"status_code"`
	ErrorCode       string         `json:"error_code"`
	PublicError     string         `json:"public_error"`
	UpstreamError   string         `json:"upstream_error"`
	SwitchedAccount bool           `json:"switched_account"`
	TimingsMs       map[string]int `json:"timings_ms"`
}

type ImageTaskRow struct {
	ID              string           `json:"id"`
	Status          string           `json:"status"` // queued|running|success|partial_success|failed|text_review
	Terminal        bool             `json:"terminal"`
	Mode            string           `json:"mode"` // generate|edit
	Model           string           `json:"model"`
	Size            string           `json:"size"`
	Quality         string           `json:"quality"`
	StageCode       string           `json:"stage_code"`
	StageLabel      string           `json:"stage_label"`
	CreatedAt       string           `json:"created_at"`
	UpdatedAt       string           `json:"updated_at"`
	RequestedCount  int              `json:"requested_count"`
	SucceededCount  int              `json:"succeeded_count"`
	FailedCount     int              `json:"failed_count"`
	PendingCount    int              `json:"pending_count"`
	DurationMs      *int64           `json:"duration_ms"`
	ElapsedMs       *int64           `json:"elapsed_ms"`
	ErrorCode       string           `json:"error_code"`
	PublicError     string           `json:"public_error"`
	Results         []ImageTaskAsset `json:"results"`
	Actions         ImageTaskActions `json:"actions"`
	OwnerID         string           `json:"-"`
	Prompt          string           `json:"-"`
	OutputFormat    string           `json:"-"`
	FrameCount      int              `json:"-"`
	FrameDurationMs int              `json:"-"`
	ReferenceImgs   [][]byte         `json:"-"`
	// ReferenceImgRefs parallels ReferenceImgs with /api/uploads/<name>
	// URLs ("" when the source was not an upload); persistence stores
	// these refs instead of base64 bytes.
	ReferenceImgRefs []string `json:"-"`
	// Key authorization snapshot (in-memory only; restart interrupts
	// queued tasks, so it needs no persistence).
	AllowedPlans    []string `json:"-"`
	AllowedRoutes   []string `json:"-"`
	AllowedGroupIDs []string `json:"-"`
	AccountID       uint64   `json:"-"`
	ConversationID  string   `json:"-"`
	startedAt       time.Time
}

type GenerateRequest struct {
	ClientTaskID    string
	OwnerID         string
	Mode            string // generate | edit
	Prompt          string
	Model           string
	N               int
	Size            string
	Quality         string
	OutputFormat    string
	ResponseFormat  string
	FrameCount      int
	FrameDurationMs int
	Stream          bool
	ReferenceImgs   [][]byte
	// ReferenceImgRefs parallels ReferenceImgs (see ImageTaskRow).
	ReferenceImgRefs []string
	// AllowedPlans/AllowedRoutes/AllowedGroupIDs carry the caller key's
	// image-account authorization; empty means unrestricted (admin /
	// legacy keys). generateOneSlot passes them into selection.
	AllowedPlans    []string
	AllowedRoutes   []string
	AllowedGroupIDs []string
}

type SyncGenerateResult struct {
	Assets         []ImageTaskAsset
	TextReview     string
	AccountID      uint64
	AccountEmail   string
	ConversationID string
	Attempts       int
	Switched       bool
	AttemptLogs    []AttemptDetail
	TimingsMs      map[string]int
	TimedOutPoll   bool
}

type Service struct {
	imageDB          *imagedb.Database
	settingsSvc      *settings.Service
	accountSvc       *account.Service
	catalogSvc       *catalog.Service
	storageSvc       *imagestorage.Service
	filterSvc        *filter.Service
	upstream         *chatgpt.Client
	uploadStore      uploadStore
	acquireProxySlot func(string) func()

	mu    sync.RWMutex
	tasks map[string]*ImageTaskRow
	queue chan string
	stop  chan struct{}
}

func NewService(
	imageDB *imagedb.Database,
	settingsSvc *settings.Service,
	accountSvc *account.Service,
	catalogSvc *catalog.Service,
	storageSvc *imagestorage.Service,
	filterSvc *filter.Service,
	upstream *chatgpt.Client,
) *Service {
	s := &Service{
		imageDB:     imageDB,
		settingsSvc: settingsSvc,
		accountSvc:  accountSvc,
		catalogSvc:  catalogSvc,
		storageSvc:  storageSvc,
		filterSvc:   filterSvc,
		upstream:    upstream,
		tasks:       make(map[string]*ImageTaskRow),
		queue:       make(chan string, 128),
		stop:        make(chan struct{}),
	}
	s.loadFromDatabase()
	return s
}

// uploadStore is the reference-upload seam (upload.Service): raw reference
// bytes persist as content-addressed uploads, refs resolve back to bytes.
type uploadStore interface {
	SaveRef(ownerID string, data []byte) (string, error)
	Read(ownerID string, isAdmin bool, name string) ([]byte, string, error)
}

func (s *Service) SetUploadStore(store uploadStore) {
	s.mu.Lock()
	s.uploadStore = store
	s.mu.Unlock()
}

func (s *Service) SetProxySlotAcquirer(fn func(string) func()) {
	s.mu.Lock()
	s.acquireProxySlot = fn
	s.mu.Unlock()
}

func (s *Service) acquireProxy(proxyURL string) func() {
	s.mu.RLock()
	fn := s.acquireProxySlot
	s.mu.RUnlock()
	if fn == nil {
		return func() {}
	}
	return fn(proxyURL)
}

func (s *Service) Start() {
	for i := 0; i < 4; i++ {
		go s.worker()
	}
}

func (s *Service) Stop() {
	close(s.stop)
}

func (s *Service) loadFromDatabase() {
	if s.imageDB == nil {
		return
	}
	var rows []imagedb.ImageTask
	if err := s.imageDB.GORM.Order("created_at DESC").Find(&rows).Error; err != nil {
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	for _, row := range rows {
		t := taskRowFromRow(row)
		if !t.Terminal {
			t.Status = "failed"
			t.Terminal = true
			t.StageCode = "interrupted"
			t.StageLabel = "任务中断"
			t.ErrorCode = "interrupted_by_restart"
			t.PublicError = "服务重启导致任务中断"
			t.PendingCount = 0
			t.FailedCount = t.RequestedCount - t.SucceededCount
			if t.FailedCount < 0 {
				t.FailedCount = 0
			}
			t.UpdatedAt = now
			s.saveRowLocked(t)
		} else if t.PendingCount != 0 {
			t.PendingCount = 0
			s.saveRowLocked(t)
		}
		s.tasks[t.ID] = t
	}
}

// taskRowFromRow rebuilds the in-memory projection from a persisted row.
func taskRowFromRow(row imagedb.ImageTask) *ImageTaskRow {
	t := &ImageTaskRow{
		ID:              row.ID,
		Status:          row.Status,
		Terminal:        row.Terminal,
		Mode:            row.Mode,
		Model:           row.Model,
		Size:            row.Size,
		Quality:         row.Quality,
		StageCode:       row.StageCode,
		StageLabel:      row.StageLabel,
		CreatedAt:       row.CreatedAt,
		UpdatedAt:       row.UpdatedAt,
		RequestedCount:  row.RequestedCount,
		SucceededCount:  row.SucceededCount,
		FailedCount:     row.FailedCount,
		PendingCount:    row.PendingCount,
		DurationMs:      row.DurationMs,
		ElapsedMs:       row.ElapsedMs,
		ErrorCode:       row.ErrorCode,
		PublicError:     row.PublicError,
		Results:         []ImageTaskAsset{},
		Actions:         ImageTaskActions{},
		OwnerID:         row.OwnerID,
		Prompt:          row.Prompt,
		OutputFormat:    row.OutputFormat,
		FrameCount:      row.FrameCount,
		FrameDurationMs: row.FrameDurationMs,
		AccountID:       row.AccountID,
		ConversationID:  row.ConversationID,
	}
	if row.ResultsJSON != "" && row.ResultsJSON != "[]" && row.ResultsJSON != "null" {
		_ = json.Unmarshal([]byte(row.ResultsJSON), &t.Results)
	}
	if row.ActionsJSON != "" && row.ActionsJSON != "{}" && row.ActionsJSON != "null" {
		_ = json.Unmarshal([]byte(row.ActionsJSON), &t.Actions)
	}
	if row.ReferenceImgsJSON != "" {
		var list []string
		if json.Unmarshal([]byte(row.ReferenceImgsJSON), &list) == nil {
			for _, item := range list {
				if name, ok := upload.NameFromURL(item); ok {
					// Current format: upload URL ref; bytes resolve
					// lazily via resolveReferenceImgs.
					_ = name
					t.ReferenceImgRefs = append(t.ReferenceImgRefs, upload.URLForName(name))
					continue
				}
				// Legacy format: base64-encoded reference bytes.
				if raw, err := base64.StdEncoding.DecodeString(item); err == nil {
					t.ReferenceImgs = append(t.ReferenceImgs, raw)
				}
			}
		}
	}
	if t.Results == nil {
		t.Results = []ImageTaskAsset{}
	}
	return t
}

// taskRowToRow maps the in-memory projection onto its persisted row shape.
// Reference images persist as /api/uploads/<name> refs, never base64: refs
// already known are stored as-is, raw bytes without a ref are saved to the
// upload store under the task owner first. Base64 remains only as a
// fallback for bytes the upload store rejects (oversize / unsupported
// type) or when no store is wired (tests).
func (s *Service) taskRowToRow(t *ImageTaskRow) imagedb.ImageTask {
	resultsJSON := "[]"
	if raw, err := json.Marshal(t.Results); err == nil {
		resultsJSON = string(raw)
	}
	actionsJSON := "{}"
	if raw, err := json.Marshal(t.Actions); err == nil {
		actionsJSON = string(raw)
	}
	refJSON := "[]"
	if list := s.referenceRefsForPersist(t); len(list) > 0 {
		if raw, err := json.Marshal(list); err == nil {
			refJSON = string(raw)
		}
	}
	return imagedb.ImageTask{
		ID:                t.ID,
		Status:            t.Status,
		Terminal:          t.Terminal,
		Mode:              t.Mode,
		Model:             t.Model,
		Size:              t.Size,
		Quality:           t.Quality,
		StageCode:         t.StageCode,
		StageLabel:        t.StageLabel,
		CreatedAt:         t.CreatedAt,
		UpdatedAt:         t.UpdatedAt,
		RequestedCount:    t.RequestedCount,
		SucceededCount:    t.SucceededCount,
		FailedCount:       t.FailedCount,
		PendingCount:      t.PendingCount,
		DurationMs:        t.DurationMs,
		ElapsedMs:         t.ElapsedMs,
		ErrorCode:         t.ErrorCode,
		PublicError:       t.PublicError,
		ResultsJSON:       resultsJSON,
		ActionsJSON:       actionsJSON,
		OwnerID:           t.OwnerID,
		Prompt:            t.Prompt,
		OutputFormat:      t.OutputFormat,
		FrameCount:        t.FrameCount,
		FrameDurationMs:   t.FrameDurationMs,
		AccountID:         t.AccountID,
		ConversationID:    t.ConversationID,
		ReferenceImgsJSON: refJSON,
	}
}

// referenceRefsForPersist returns the persisted reference list for a task
// and backfills t.ReferenceImgRefs with any refs created from raw bytes.
// Callers hold s.mu (saveRowLocked) or own the row.
func (s *Service) referenceRefsForPersist(t *ImageTaskRow) []string {
	count := len(t.ReferenceImgs)
	if len(t.ReferenceImgRefs) > count {
		count = len(t.ReferenceImgRefs)
	}
	if count == 0 {
		return nil
	}
	if len(t.ReferenceImgRefs) < count {
		t.ReferenceImgRefs = append(t.ReferenceImgRefs, make([]string, count-len(t.ReferenceImgRefs))...)
	}
	list := make([]string, 0, count)
	for i := 0; i < count; i++ {
		if ref := strings.TrimSpace(t.ReferenceImgRefs[i]); ref != "" {
			if name, ok := upload.NameFromURL(ref); ok {
				ref = upload.URLForName(name)
				t.ReferenceImgRefs[i] = ref
			}
			list = append(list, ref)
			continue
		}
		if i >= len(t.ReferenceImgs) || len(t.ReferenceImgs[i]) == 0 {
			continue
		}
		if s.uploadStore != nil && strings.TrimSpace(t.OwnerID) != "" {
			if ref, err := s.uploadStore.SaveRef(t.OwnerID, t.ReferenceImgs[i]); err == nil {
				t.ReferenceImgRefs[i] = ref
				list = append(list, ref)
				continue
			}
		}
		list = append(list, base64.StdEncoding.EncodeToString(t.ReferenceImgs[i]))
	}
	return list
}

// resolveReferenceImgs fills ReferenceImgs bytes from upload refs that have
// no bytes yet (e.g. a task restored from persistence, or a request that
// carried only /api/uploads/ URLs). Cross-owner refs fail; the builtin
// admin owner may read any upload.
func (s *Service) resolveReferenceImgs(req *GenerateRequest) error {
	if len(req.ReferenceImgRefs) == 0 {
		return nil
	}
	if len(req.ReferenceImgs) < len(req.ReferenceImgRefs) {
		req.ReferenceImgs = append(req.ReferenceImgs, make([][]byte, len(req.ReferenceImgRefs)-len(req.ReferenceImgs))...)
	}
	for i, ref := range req.ReferenceImgRefs {
		if strings.TrimSpace(ref) == "" || len(req.ReferenceImgs[i]) > 0 {
			continue
		}
		name, ok := upload.NameFromURL(ref)
		if !ok {
			return fmt.Errorf("%w: invalid reference image ref %q", ErrInvalid, ref)
		}
		if s.uploadStore == nil {
			return fmt.Errorf("%w: upload storage unavailable for reference image", ErrInvalid)
		}
		data, _, err := s.uploadStore.Read(req.OwnerID, req.OwnerID == "admin", name)
		if err != nil {
			return fmt.Errorf("read reference upload: %w", err)
		}
		req.ReferenceImgs[i] = data
	}
	// Drop empty slots left by ref-less placeholders.
	imgs := req.ReferenceImgs[:0]
	for _, img := range req.ReferenceImgs {
		if len(img) > 0 {
			imgs = append(imgs, img)
		}
	}
	req.ReferenceImgs = imgs
	return nil
}

// saveRowLocked upserts one task row and prunes persisted history to the 500
// most recent tasks. Callers must hold s.mu.
func (s *Service) saveRowLocked(t *ImageTaskRow) {
	if s.imageDB == nil {
		return
	}
	row := s.taskRowToRow(t)
	if err := s.imageDB.GORM.Save(&row).Error; err != nil {
		return
	}
	var all []imagedb.ImageTask
	if err := s.imageDB.GORM.Order("created_at DESC").Limit(501).Find(&all).Error; err != nil {
		return
	}
	if len(all) <= 500 {
		return
	}
	staleIDs := make([]string, 0, len(all)-500)
	for _, stale := range all[500:] {
		staleIDs = append(staleIDs, stale.ID)
	}
	_ = s.imageDB.GORM.Where("id IN ?", staleIDs).Delete(&imagedb.ImageTask{}).Error
	for _, id := range staleIDs {
		delete(s.tasks, id)
	}
}

func (s *Service) Submit(req GenerateRequest) (ImageTaskRow, error) {
	if strings.TrimSpace(req.ClientTaskID) == "" || strings.TrimSpace(req.Prompt) == "" {
		return ImageTaskRow{}, ErrInvalid
	}
	cfg := s.settingsSvc.Get()
	if req.Model == "" {
		req.Model = s.catalogSvc.GetCatalog().Defaults.ImageModel
	}
	if req.N < 1 {
		req.N = 1
	}
	if req.N > cfg.ImageMaxN {
		return ImageTaskRow{}, fmt.Errorf("%w: n exceeds max %d", ErrInvalid, cfg.ImageMaxN)
	}
	if req.Quality == "" {
		req.Quality = "auto"
	}
	if req.Size == "" {
		req.Size = "auto"
	}
	if req.Mode == "" {
		req.Mode = "generate"
	}

	s.mu.Lock()
	if existing, ok := s.tasks[req.ClientTaskID]; ok && existing.OwnerID == req.OwnerID {
		cp := *existing
		s.mu.Unlock()
		return cp, nil
	}
	now := time.Now().UTC()
	row := &ImageTaskRow{
		ID:               req.ClientTaskID,
		Status:           "queued",
		Terminal:         false,
		Mode:             req.Mode,
		Model:            req.Model,
		Size:             req.Size,
		Quality:          req.Quality,
		StageCode:        "queued",
		StageLabel:       "排队中",
		CreatedAt:        now.Format(time.RFC3339),
		UpdatedAt:        now.Format(time.RFC3339),
		RequestedCount:   req.N,
		PendingCount:     req.N,
		Results:          []ImageTaskAsset{},
		OwnerID:          req.OwnerID,
		Prompt:           req.Prompt,
		OutputFormat:     req.OutputFormat,
		FrameCount:       req.FrameCount,
		FrameDurationMs:  req.FrameDurationMs,
		ReferenceImgs:    req.ReferenceImgs,
		ReferenceImgRefs: req.ReferenceImgRefs,
		AllowedPlans:     req.AllowedPlans,
		AllowedRoutes:    req.AllowedRoutes,
		AllowedGroupIDs:  req.AllowedGroupIDs,
		startedAt:        now,
	}
	select {
	case s.queue <- row.ID:
		s.tasks[row.ID] = row
		s.saveRowLocked(row)
		cp := *row
		s.mu.Unlock()
		return cp, nil
	default:
		s.mu.Unlock()
		return ImageTaskRow{}, ErrQueueFull
	}
}

func (s *Service) ListForOwner(ownerID string, ids []string) (items []ImageTaskRow, missing []string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	items = []ImageTaskRow{}
	missing = []string{}
	now := time.Now().UTC()

	if len(ids) > 0 {
		for _, id := range ids {
			t, ok := s.tasks[id]
			if !ok || (ownerID != "admin" && t.OwnerID != ownerID) {
				missing = append(missing, id)
				continue
			}
			cp := *t
			if !cp.Terminal && !cp.startedAt.IsZero() {
				el := now.Sub(cp.startedAt).Milliseconds()
				cp.ElapsedMs = &el
			}
			items = append(items, cp)
		}
		return items, missing
	}

	for _, t := range s.tasks {
		if ownerID != "admin" && t.OwnerID != ownerID {
			continue
		}
		cp := *t
		items = append(items, cp)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].CreatedAt > items[j].CreatedAt })
	if len(items) > 100 {
		items = items[:100]
	}
	return items, missing
}

// ResumePoll actively resumes polling a conversation that previously timed out while waiting for image generation.
func (s *Service) ResumePoll(ownerID, taskID string, extraTimeoutSecs float64) (ImageTaskRow, error) {
	if extraTimeoutSecs < 5 {
		extraTimeoutSecs = 30
	}
	if extraTimeoutSecs > 120 {
		extraTimeoutSecs = 120
	}
	s.mu.Lock()
	t, ok := s.tasks[taskID]
	if !ok || (ownerID != "admin" && t.OwnerID != ownerID) {
		s.mu.Unlock()
		return ImageTaskRow{}, ErrNotFound
	}
	if !t.Actions.ResumePoll || t.ConversationID == "" || t.AccountID == 0 {
		cp := *t
		s.mu.Unlock()
		return cp, nil
	}
	t.Status = "running"
	t.Terminal = false
	t.PendingCount = t.RequestedCount - t.SucceededCount
	if t.PendingCount < 1 {
		t.PendingCount = 1
	}
	t.FailedCount = 0
	t.ErrorCode = ""
	t.PublicError = ""
	t.Actions.ResumePoll = false
	t.StageCode = "polling"
	t.StageLabel = "恢复轮询结果"
	t.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	accID := t.AccountID
	convID := t.ConversationID
	size := t.Size
	outFmt := t.OutputFormat
	prompt := t.Prompt
	cp := *t
	s.saveRowLocked(t)
	s.mu.Unlock()

	go func() {
		acc, err := s.accountSvc.GetByID(fmt.Sprintf("%d", accID))
		if err != nil {
			s.finishResumePoll(taskID, nil, "", err)
			return
		}
		cfg := s.settingsSvc.Get()
		proxyURL := s.accountSvc.ResolveProxyForAccount(acc)
		snap, pollErr := s.upstream.PollImageConversation(
			context.Background(),
			acc,
			proxyURL,
			convID,
			0,
			time.Duration(cfg.ImagePollIntervalSecs*1000)*time.Millisecond,
			time.Duration(extraTimeoutSecs*1000)*time.Millisecond,
			time.Duration(cfg.ImageSettleSecs*1000)*time.Millisecond,
		)
		if pollErr != nil || len(snap.ImageFileIDs) == 0 {
			s.finishResumePoll(taskID, nil, snap.AssistantText, pollErr)
			return
		}
		var assets []ImageTaskAsset
		for _, fid := range snap.ImageFileIDs {
			raw, _, dlErr := s.upstream.DownloadAsset(context.Background(), acc, proxyURL, fid)
			if dlErr != nil {
				continue
			}
			asset, aErr := s.processAndSaveImage(context.Background(), raw, size, outFmt, prompt)
			if aErr == nil {
				assets = append(assets, asset)
			}
		}
		s.finishResumePoll(taskID, assets, snap.AssistantText, nil)
	}()

	return cp, nil
}

func (s *Service) finishResumePoll(taskID string, assets []ImageTaskAsset, textReview string, pollErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[taskID]
	if !ok {
		return
	}
	now := time.Now().UTC()
	dur := now.Sub(t.startedAt).Milliseconds()
	t.DurationMs = &dur
	t.ElapsedMs = &dur
	t.UpdatedAt = now.Format(time.RFC3339)
	t.Terminal = true
	t.PendingCount = 0

	if len(assets) > 0 {
		t.Results = assets
		t.SucceededCount = len(assets)
		t.FailedCount = 0
		t.Status = "success"
		t.StageCode = "completed"
		t.StageLabel = "已完成"
		t.ErrorCode = ""
		t.PublicError = ""
		t.Actions.ResumePoll = false
		s.maybeAutoPushGenBox(assets)
	} else if textReview != "" {
		t.Status = "text_review"
		t.StageCode = "text_review"
		t.StageLabel = "返回说明文本"
		t.PublicError = textReview
		t.Actions.ResumePoll = false
	} else {
		t.Status = "failed"
		t.StageCode = "poll_timeout"
		t.StageLabel = "轮询超时"
		t.ErrorCode = "poll_timeout"
		t.FailedCount = t.RequestedCount - t.SucceededCount
		if t.FailedCount < 0 {
			t.FailedCount = 0
		}
		if pollErr != nil {
			t.PublicError = pollErr.Error()
		} else {
			t.PublicError = "恢复轮询仍未产出图片"
		}
		t.Actions.ResumePoll = t.ConversationID != ""
	}
	s.saveRowLocked(t)
}

func (s *Service) worker() {
	for {
		select {
		case <-s.stop:
			return
		case id := <-s.queue:
			s.runTask(id)
		}
	}
}

func (s *Service) runTask(id string) {
	s.mu.Lock()
	t, ok := s.tasks[id]
	if !ok {
		s.mu.Unlock()
		return
	}
	t.Status = "running"
	t.StageCode = "generating"
	t.StageLabel = "正在生成图像"
	t.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	req := GenerateRequest{
		ClientTaskID:     t.ID,
		OwnerID:          t.OwnerID,
		Mode:             t.Mode,
		Prompt:           t.Prompt,
		Model:            t.Model,
		N:                t.RequestedCount,
		Size:             t.Size,
		Quality:          t.Quality,
		OutputFormat:     t.OutputFormat,
		FrameCount:       t.FrameCount,
		FrameDurationMs:  t.FrameDurationMs,
		ReferenceImgs:    t.ReferenceImgs,
		ReferenceImgRefs: t.ReferenceImgRefs,
		AllowedPlans:     t.AllowedPlans,
		AllowedRoutes:    t.AllowedRoutes,
		AllowedGroupIDs:  t.AllowedGroupIDs,
		ResponseFormat:   "url",
	}
	s.saveRowLocked(t)
	s.mu.Unlock()

	res, err := s.GenerateSync(context.Background(), req)

	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok = s.tasks[id]
	if !ok {
		return
	}
	now := time.Now().UTC()
	dur := now.Sub(t.startedAt).Milliseconds()
	t.DurationMs = &dur
	t.ElapsedMs = &dur
	t.UpdatedAt = now.Format(time.RFC3339)
	t.Terminal = true
	t.PendingCount = 0
	t.AccountID = res.AccountID
	t.ConversationID = res.ConversationID

	if err != nil {
		t.Status = "failed"
		t.StageCode = "failed"
		t.StageLabel = "生成失败"
		t.FailedCount = t.RequestedCount
		t.ErrorCode = "image_generation_failed"
		var noAcc *account.NoImageAccountError
		if errors.As(err, &noAcc) && noAcc.Code != "" {
			t.ErrorCode = noAcc.Code
		}
		t.PublicError = err.Error()
		if res.TimedOutPoll && res.ConversationID != "" {
			t.ErrorCode = "poll_timeout"
			t.StageCode = "poll_timeout"
			t.Actions.ResumePoll = true
		}
	} else if len(res.Assets) == 0 && res.TextReview != "" {
		t.Status = "text_review"
		t.StageCode = "text_review"
		t.StageLabel = "返回说明文本"
		t.PublicError = res.TextReview
	} else {
		t.Results = res.Assets
		t.SucceededCount = len(res.Assets)
		t.FailedCount = t.RequestedCount - len(res.Assets)
		if t.FailedCount < 0 {
			t.FailedCount = 0
		}
		if t.SucceededCount >= t.RequestedCount {
			t.Status = "success"
			t.StageCode = "completed"
			t.StageLabel = "已完成"
		} else if t.SucceededCount > 0 {
			t.Status = "partial_success"
			t.StageCode = "completed"
			t.StageLabel = "部分成功"
		} else {
			t.Status = "failed"
			t.StageCode = "failed"
			t.StageLabel = "未产出图像"
		}
		if len(res.Assets) > 0 {
			s.maybeAutoPushGenBox(res.Assets)
		}
	}
	s.saveRowLocked(t)
}

func (s *Service) maybeAutoPushGenBox(assets []ImageTaskAsset) {
	cfg := s.settingsSvc.Get().GenBoxPush
	if !cfg.Enabled || !cfg.AutoPushAfterStudio || strings.TrimSpace(cfg.BaseURL) == "" {
		return
	}
	paths := make([]string, 0, len(assets))
	for _, a := range assets {
		if strings.TrimSpace(a.Path) != "" {
			paths = append(paths, a.Path)
		}
	}
	if len(paths) == 0 {
		return
	}
	go func() {
		for _, p := range paths {
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.TimeoutSecs)*time.Second)
			_, _ = s.storageSvc.PushToGenBox(ctx, p)
			cancel()
		}
	}()
}

func composeImagePrompt(req GenerateRequest) string {
	p := strings.TrimSpace(req.Prompt)
	if strings.EqualFold(req.OutputFormat, "gif") {
		var hints []string
		hints = append(hints, "Output an animated GIF image.")
		if req.FrameCount > 0 {
			hints = append(hints, fmt.Sprintf("Target frame count: %d frames.", req.FrameCount))
		}
		if req.FrameDurationMs > 0 {
			hints = append(hints, fmt.Sprintf("Frame duration: %dms per frame.", req.FrameDurationMs))
		}
		p = p + "\n\n" + strings.Join(hints, " ")
	}
	return p
}

// GenerateSync executes image generation/editing (Web, Codex, GIF, or static SVG) with full reference upload, polling, and account failover.
func (s *Service) GenerateSync(ctx context.Context, req GenerateRequest) (SyncGenerateResult, error) {
	if err := s.resolveReferenceImgs(&req); err != nil {
		return SyncGenerateResult{}, err
	}
	if err := s.filterSvc.CheckPrompt(ctx, req.Prompt); err != nil {
		return SyncGenerateResult{}, err
	}
	cfg := s.settingsSvc.Get()
	if req.Model == "" {
		req.Model = s.catalogSvc.GetCatalog().Defaults.ImageModel
	}
	if req.N < 1 {
		req.N = 1
	}

	outFmt := strings.ToLower(strings.TrimSpace(req.OutputFormat))
	if outFmt == "svg" {
		return s.generateSVG(ctx, req)
	}
	if outFmt == "gif" && !s.catalogSvc.IsGIFEligible(req.Model) {
		return SyncGenerateResult{}, fmt.Errorf("%w: model %q is not enabled for GIF output", ErrInvalid, req.Model)
	}

	maxAttempts := cfg.ImageMaxAccountAttempts
	if maxAttempts < 2 {
		maxAttempts = 2
	}
	if !cfg.ImageAccountRetryEnabled {
		maxAttempts = 1
	}

	finalPrompt := composeImagePrompt(req)
	isCodex := strings.EqualFold(strings.TrimSpace(req.Model), "codex-gpt-image-2")

	if req.N <= 1 {
		return s.generateOneSlot(ctx, 1, req, finalPrompt, isCodex, outFmt, maxAttempts)
	}

	// Multi-image generation (N > 1): execute slots concurrently and merge assets, attempt logs, and timings.
	type slotOut struct {
		slot int
		res  SyncGenerateResult
		err  error
	}
	outs := make([]slotOut, req.N)
	var wg sync.WaitGroup
	for i := 0; i < req.N; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r, e := s.generateOneSlot(ctx, idx+1, req, finalPrompt, isCodex, outFmt, maxAttempts)
			outs[idx] = slotOut{slot: idx + 1, res: r, err: e}
		}(i)
	}
	wg.Wait()

	merged := SyncGenerateResult{
		TimingsMs: map[string]int{},
	}
	var firstErr error
	for _, o := range outs {
		if o.res.AccountID != 0 && merged.AccountID == 0 {
			merged.AccountID = o.res.AccountID
			merged.AccountEmail = o.res.AccountEmail
			merged.ConversationID = o.res.ConversationID
		}
		if o.res.Switched {
			merged.Switched = true
		}
		merged.Attempts += o.res.Attempts
		merged.AttemptLogs = append(merged.AttemptLogs, o.res.AttemptLogs...)
		for k, v := range o.res.TimingsMs {
			if v > merged.TimingsMs[k] {
				merged.TimingsMs[k] = v
			}
		}
		if o.res.TimedOutPoll {
			merged.TimedOutPoll = true
		}
		if o.err != nil {
			if firstErr == nil {
				firstErr = o.err
			}
			continue
		}
		merged.Assets = append(merged.Assets, o.res.Assets...)
		if merged.TextReview == "" && o.res.TextReview != "" {
			merged.TextReview = o.res.TextReview
		}
	}
	if len(merged.Assets) > req.N {
		merged.Assets = merged.Assets[:req.N]
	}
	if len(merged.Assets) == 0 && merged.TextReview == "" && firstErr != nil {
		return merged, firstErr
	}
	return merged, nil
}

// recordAttemptFailure settles the lease for one failed generation
// attempt and decides the next step:
//
//   - PrepareRejected: fatal — the request body was rejected, switching
//     accounts cannot help; the returned error carries an explicit message.
//   - AuthInvalid with allowRefreshRetry: refresh the Access Token inline
//     (RefreshAfter401) under the same lease; on success retrySame=true
//     with the refreshed account. A terminal refresh failure marks the
//     account abnormal; a transient one records a generic failure.
//   - Limit errors (429 / upload protection / quota / frequency text)
//     cool the classified track — upload-phase failures always cool the
//     upload track — and the caller fails over to the next account.
//   - Anything else records a generic (probe-transient) failure.
func (s *Service) recordAttemptFailure(ctx context.Context, lease *account.ImageLease, acc database.UpstreamAccount, err error, allowRefreshRetry bool, phase string) (retryAcc database.UpstreamAccount, retrySame bool, fatal error) {
	finish := func(outcome account.LeaseOutcome, opts account.LeaseFinishOptions) {
		s.accountSvc.FinishImageLease(lease, outcome, opts)
	}
	var upErr *chatgpt.UpstreamError
	if !errors.As(err, &upErr) {
		finish(account.LeaseFail, account.LeaseFinishOptions{Error: err.Error(), Transient: true})
		return acc, false, nil
	}
	if upErr.PrepareRejected {
		finish(account.LeaseFail, account.LeaseFinishOptions{Error: upErr.Message})
		return acc, false, fmt.Errorf("上游拒绝了本次生图请求（prepare 校验未通过）：%s；请调整提示词或参考图后重试", upErr.Message)
	}
	if upErr.AuthInvalid && allowRefreshRetry {
		refreshed, authFailed, refreshErr := s.accountSvc.RefreshAfter401(ctx, acc)
		if refreshErr == nil {
			return refreshed, true, nil
		}
		if authFailed {
			finish(account.LeaseFail, account.LeaseFinishOptions{Error: upErr.Message, AuthInvalid: true})
		} else {
			finish(account.LeaseFail, account.LeaseFinishOptions{
				Error: fmt.Sprintf("401 后刷新 Access Token 失败：%v", refreshErr), Transient: true,
			})
		}
		return acc, false, nil
	}
	if upErr.AuthInvalid {
		finish(account.LeaseFail, account.LeaseFinishOptions{Error: upErr.Message, AuthInvalid: true})
		return acc, false, nil
	}
	class := ClassifyUpstreamLimitError(upErr.StatusCode, upErr.Code, upErr.Message, upErr.RetryAfterSecs, time.Now())
	if class.Track != "" {
		outcome := account.LeaseImageCooldown
		if class.Track == "upload" || phase == "upload" {
			// Upload-phase limits bench only the upload track.
			outcome = account.LeaseUploadCooldown
			if class.Track != "upload" {
				class.LadderMins = uploadLadderMins
			}
		}
		finish(outcome, account.LeaseFinishOptions{
			Reason: class.Reason, Error: upErr.Message,
			CooldownSecs: class.RetryAfterSecs, LadderMins: class.LadderMins,
		})
		return acc, false, nil
	}
	finish(account.LeaseFail, account.LeaseFinishOptions{Error: upErr.Message, Transient: upErr.StatusCode >= 500})
	return acc, false, nil
}

func (s *Service) generateOneSlot(ctx context.Context, slotNum int, req GenerateRequest, finalPrompt string, isCodex bool, outFmt string, maxAttempts int) (SyncGenerateResult, error) {
	cfg := s.settingsSvc.Get()
	exclude := map[uint64]struct{}{}
	var lastErr error
	result := SyncGenerateResult{
		TimingsMs: map[string]int{},
	}

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		result.Attempts = attempt
		if attempt > 1 {
			result.Switched = true
		}
		lease, err := s.accountSvc.AcquireImageAccount(account.ImageSelectFilter{
			NeedUpload: !isCodex && len(req.ReferenceImgs) > 0,
			Excluded:   exclude,
			Plans:      req.AllowedPlans,
			Routes:     req.AllowedRoutes,
			GroupIDs:   req.AllowedGroupIDs,
			DailyLimit: cfg.ImageAccountDailyLimit,
		})
		if err != nil {
			if lastErr != nil {
				var noAcc *account.NoImageAccountError
				if errors.As(err, &noAcc) && noAcc.RetryAfterSecs > 0 {
					return result, &account.NoImageAccountError{
						Code: noAcc.Code, RetryAfterSecs: noAcc.RetryAfterSecs, Cause: lastErr,
					}
				}
				return result, lastErr
			}
			return result, err
		}
		// Safety net against lease leaks on any return path; explicit
		// finishes below settle first and FinishImageLease is idempotent.
		defer s.accountSvc.FinishImageLease(lease, account.LeaseReleaseOnly, account.LeaseFinishOptions{})
		acc := lease.Account
		exclude[acc.ID] = struct{}{}
		result.AccountID = acc.ID
		result.AccountEmail = acc.Email

		// One account may be retried once after an inline 401 token refresh;
		// that retry does not consume another account attempt.
		refreshed := false
		var fatalErr error
		accountDone := false
		for !accountDone {
			attStart := time.Now()
			proxyURL := s.accountSvc.ResolveProxyForAccount(acc)
			releaseProxy := s.acquireProxy(proxyURL)
			attLog := AttemptDetail{
				Slot:            slotNum,
				Attempt:         attempt,
				AccountEmail:    acc.Email,
				SwitchedAccount: attempt > 1,
				TimingsMs:       map[string]int{},
			}
			failAttempt := func(attemptErr error, allowRefreshRetry bool, phase string) {
				attLog.Status, attLog.Outcome, attLog.ResultStatus = "failed", "failed", "failed"
				attLog.DurationMs = time.Since(attStart).Milliseconds()
				attLog.UpstreamError = attemptErr.Error()
				attLog.PublicError = attemptErr.Error()
				var upErr *chatgpt.UpstreamError
				if errors.As(attemptErr, &upErr) {
					attLog.StatusCode = upErr.StatusCode
					attLog.ErrorCode = upErr.Code
				}
				retryAcc, retrySame, fatal := s.recordAttemptFailure(ctx, lease, acc, attemptErr, allowRefreshRetry, phase)
				if fatal != nil {
					attLog.PublicError = fatal.Error()
					lastErr = fatal
					fatalErr = fatal
				} else {
					lastErr = attemptErr
				}
				result.AttemptLogs = append(result.AttemptLogs, attLog)
				if retrySame {
					acc = retryAcc
					refreshed = true
					return
				}
				accountDone = true
			}

			// Codex image path
			if isCodex {
				upStart := time.Now()
				rawImgs, cErr := s.upstream.GenerateCodexImage(ctx, acc, proxyURL, finalPrompt, req.ReferenceImgs)
				attLog.TimingsMs["upstream_ms"] = int(time.Since(upStart).Milliseconds())
				releaseProxy()
				if cErr != nil {
					failAttempt(cErr, !refreshed, "generate")
					continue
				}
				dlStart := time.Now()
				for _, raw := range rawImgs {
					if asset, aErr := s.processAndSaveImage(ctx, raw, req.Size, outFmt, req.Prompt); aErr == nil {
						result.Assets = append(result.Assets, asset)
					}
				}
				attLog.TimingsMs["download_ms"] = int(time.Since(dlStart).Milliseconds())
				attLog.Status, attLog.Outcome, attLog.ResultStatus = "success", "success", "success"
				attLog.StatusCode = 200
				attLog.DurationMs = time.Since(attStart).Milliseconds()
				result.AttemptLogs = append(result.AttemptLogs, attLog)
				result.TimingsMs = attLog.TimingsMs
				s.accountSvc.FinishImageLease(lease, account.LeaseSuccess, account.LeaseFinishOptions{})
				return result, nil
			}

			// Standard ChatGPT Web image generation/edit path
			prepStart := time.Now()
			var uploadedRefs []chatgpt.UploadedFile
			var uploadErr error
			for idx, refBytes := range req.ReferenceImgs {
				up, uErr := s.upstream.UploadImage(ctx, acc, proxyURL, refBytes, fmt.Sprintf("ref_%d.png", idx+1))
				if uErr != nil {
					uploadErr = uErr
					break
				}
				uploadedRefs = append(uploadedRefs, up)
			}
			attLog.TimingsMs["prepare_ms"] = int(time.Since(prepStart).Milliseconds())
			if uploadErr != nil {
				releaseProxy()
				failAttempt(uploadErr, !refreshed, "upload")
				continue
			}

			upStart := time.Now()
			convRes, err := s.upstream.StreamConversation(ctx, acc, proxyURL, chatgpt.ConversationRequest{
				Model:           req.Model,
				Messages:        []chatgpt.ConversationMessage{{Role: "user", Content: finalPrompt}},
				HistoryDisabled: true,
				ImageMode:       true,
				References:      uploadedRefs,
			}, nil)
			attLog.TimingsMs["upstream_ms"] = int(time.Since(upStart).Milliseconds())

			if err != nil {
				releaseProxy()
				// Only retry the same account when no conversation was
				// created yet; otherwise generation may already be running
				// upstream and a retry could duplicate it.
				failAttempt(err, !refreshed && convRes.ConversationID == "", "generate")
				continue
			}

			result.ConversationID = convRes.ConversationID
			attLog.ConversationID = convRes.ConversationID

			fileIDs := convRes.ImageFileIDs
			assistantText := convRes.Text

			// If initial SSE ended without file IDs and we have a conversation ID, run conversation polling
			if len(fileIDs) == 0 && convRes.ConversationID != "" {
				pollStart := time.Now()
				settle := time.Duration(0)
				if cfg.ImageSettleEnabled {
					settle = time.Duration(cfg.ImageSettleSecs*1000) * time.Millisecond
				}
				snap, pollErr := s.upstream.PollImageConversation(
					ctx, acc, proxyURL, convRes.ConversationID,
					time.Duration(cfg.ImagePollInitialWaitSecs*1000)*time.Millisecond,
					time.Duration(cfg.ImagePollIntervalSecs*1000)*time.Millisecond,
					time.Duration(cfg.ImagePollTimeoutSecs)*time.Second,
					settle,
				)
				attLog.TimingsMs["resolve_ms"] = int(time.Since(pollStart).Milliseconds())
				if len(snap.ImageFileIDs) > 0 {
					fileIDs = snap.ImageFileIDs
				} else if snap.AssistantText != "" {
					assistantText = snap.AssistantText
				} else if pollErr != nil {
					releaseProxy()
					result.TimedOutPoll = true
					lastErr = pollErr
					attLog.Status, attLog.Outcome, attLog.ResultStatus = "failed", "failed", "failed"
					attLog.ErrorCode = "poll_timeout"
					attLog.PublicError = pollErr.Error()
					attLog.DurationMs = time.Since(attStart).Milliseconds()
					result.AttemptLogs = append(result.AttemptLogs, attLog)
					accountDone = true
					continue
				}
			}

			releaseProxy()

			if len(fileIDs) == 0 {
				// No image: classify the assistant text. Policy refusal
				// vetoes cooldown and returns as text_review; quota /
				// frequency cools the image track and fails over;
				// technical/unknown keeps the existing text_review path.
				class := ClassifyAssistantNoImageText(assistantText, time.Now())
				if class.Kind == LimitQuota || class.Kind == LimitFrequency {
					s.accountSvc.FinishImageLease(lease, account.LeaseImageCooldown, account.LeaseFinishOptions{
						Reason: class.Reason, Error: assistantText,
						CooldownSecs: class.RetryAfterSecs, LadderMins: class.LadderMins,
					})
					lastErr = fmt.Errorf("上游未返回图片（%s）：%s", class.Reason, assistantText)
					attLog.Status, attLog.Outcome, attLog.ResultStatus = "failed", "failed", "failed"
					attLog.StatusCode = 200
					attLog.ErrorCode = class.Reason
					attLog.UpstreamError = assistantText
					attLog.PublicError = lastErr.Error()
					attLog.DurationMs = time.Since(attStart).Milliseconds()
					result.AttemptLogs = append(result.AttemptLogs, attLog)
					accountDone = true
					continue
				}
				s.accountSvc.FinishImageLease(lease, account.LeaseSuccess, account.LeaseFinishOptions{NoDailyCount: true})
				result.TextReview = assistantText
				attLog.Status, attLog.Outcome, attLog.ResultStatus = "text_review", "text_review", "success"
				attLog.StatusCode = 200
				attLog.DurationMs = time.Since(attStart).Milliseconds()
				result.AttemptLogs = append(result.AttemptLogs, attLog)
				result.TimingsMs = attLog.TimingsMs
				return result, nil
			}

			dlStart := time.Now()
			downloadErrors := make([]string, 0)
			for _, fid := range fileIDs {
				raw, _, dlErr := s.upstream.DownloadAsset(ctx, acc, proxyURL, fid)
				if dlErr != nil {
					downloadErrors = append(downloadErrors, fmt.Sprintf("文件 %s：%v", fid, dlErr))
					continue
				}
				asset, aErr := s.processAndSaveImage(ctx, raw, req.Size, outFmt, req.Prompt)
				if aErr != nil {
					downloadErrors = append(downloadErrors, fmt.Sprintf("文件 %s 保存失败：%v", fid, aErr))
					continue
				}
				result.Assets = append(result.Assets, asset)
			}
			attLog.TimingsMs["download_ms"] = int(time.Since(dlStart).Milliseconds())

			if cfg.ImageRemoveConversationAfterResult && convRes.ConversationID != "" {
				_ = s.upstream.DeleteConversation(ctx, acc, proxyURL, convRes.ConversationID)
			}

			if len(result.Assets) > 0 {
				s.accountSvc.FinishImageLease(lease, account.LeaseSuccess, account.LeaseFinishOptions{})
				attLog.Status, attLog.Outcome, attLog.ResultStatus = "success", "success", "success"
				attLog.StatusCode = 200
				attLog.DurationMs = time.Since(attStart).Milliseconds()
				result.AttemptLogs = append(result.AttemptLogs, attLog)
				result.TimingsMs = attLog.TimingsMs
				return result, nil
			}
			lastErr = errors.New("上游返回图像但下载失败")
			if len(downloadErrors) > 0 {
				lastErr = fmt.Errorf("上游返回图像但下载失败：%s", strings.Join(downloadErrors, "；"))
			}
			attLog.Status, attLog.Outcome, attLog.ResultStatus = "failed", "failed", "generated_but_delivery_failed"
			attLog.UpstreamError = lastErr.Error()
			attLog.PublicError = lastErr.Error()
			attLog.DurationMs = time.Since(attStart).Milliseconds()
			result.AttemptLogs = append(result.AttemptLogs, attLog)
			// Image was generated but delivery failed: release only, no
			// success/daily bookkeeping and no cooldown.
			s.accountSvc.FinishImageLease(lease, account.LeaseReleaseOnly, account.LeaseFinishOptions{})
			accountDone = true
		}
		if fatalErr != nil {
			return result, fatalErr
		}
	}

	return result, lastErr
}

func (s *Service) processAndSaveImage(ctx context.Context, raw []byte, size, outFmt, prompt string) (ImageTaskAsset, error) {
	cfg := s.settingsSvc.Get()
	processed, _ := media.UpscaleIfNeeded(raw, size, cfg.ImageUpscaleEngine, cfg.ImageUpscaleEnabled)
	if outFmt != "" {
		if conv, _, cErr := media.ConvertFormat(processed, outFmt); cErr == nil {
			processed = conv
		}
	}
	entry, pubURL, err := s.storageSvc.SaveWithPrompt(ctx, processed, outFmt, prompt)
	if err != nil {
		return ImageTaskAsset{}, err
	}
	return ImageTaskAsset{
		URL:           pubURL,
		Path:          entry.Path,
		B64JSON:       base64.StdEncoding.EncodeToString(processed),
		RevisedPrompt: prompt,
		MimeType:      entry.MimeType,
		Width:         entry.Width,
		Height:        entry.Height,
	}, nil
}

// SaveConversationImages downloads images generated during a conversation turn and stores them as Image Assets.
func (s *Service) SaveConversationImages(ctx context.Context, acc database.UpstreamAccount, proxyURL string, fileIDs []string, prompt string) ([]ImageTaskAsset, error) {
	seen := make(map[string]struct{}, len(fileIDs))
	assets := make([]ImageTaskAsset, 0, len(fileIDs))
	failures := make([]string, 0)
	for _, rawID := range fileIDs {
		fid := strings.TrimSpace(rawID)
		if fid == "" {
			continue
		}
		if _, ok := seen[fid]; ok {
			continue
		}
		seen[fid] = struct{}{}
		raw, _, dlErr := s.upstream.DownloadAsset(ctx, acc, proxyURL, fid)
		if dlErr != nil {
			failures = append(failures, fmt.Sprintf("文件 %s 下载失败：%v", fid, dlErr))
			continue
		}
		asset, saveErr := s.processAndSaveImage(ctx, raw, "auto", "", prompt)
		if saveErr != nil {
			failures = append(failures, fmt.Sprintf("文件 %s 保存失败：%v", fid, saveErr))
			continue
		}
		assets = append(assets, asset)
	}
	if len(assets) == 0 && len(failures) > 0 {
		return nil, fmt.Errorf("保存对话生成图片失败：%s", strings.Join(failures, "；"))
	}
	return assets, nil
}

func (s *Service) generateSVG(ctx context.Context, req GenerateRequest) (SyncGenerateResult, error) {
	if len(req.ReferenceImgs) > 0 {
		return SyncGenerateResult{}, fmt.Errorf("%w: SVG generation does not support reference images", ErrInvalid)
	}
	if req.Stream {
		return SyncGenerateResult{}, fmt.Errorf("%w: SVG generation does not support streaming", ErrInvalid)
	}
	acc, err := s.accountSvc.SelectAccount(false, nil)
	if err != nil {
		return SyncGenerateResult{}, err
	}
	proxyURL := s.accountSvc.ResolveProxyForAccount(acc)
	prompt := "Generate a clean standalone static SVG image only (no scripts, no external links, return pure <svg>...</svg> XML) for: " + req.Prompt
	convRes, err := s.upstream.StreamConversation(ctx, acc, proxyURL, chatgpt.ConversationRequest{
		Model:           s.catalogSvc.GetCatalog().Defaults.ChatModel,
		Messages:        []chatgpt.ConversationMessage{{Role: "user", Content: prompt}},
		HistoryDisabled: true,
	}, nil)
	if err != nil {
		s.accountSvc.RecordOutcome(acc.ID, false, false, false, err.Error())
		return SyncGenerateResult{}, err
	}
	s.accountSvc.RecordOutcome(acc.ID, true, false, false, "")

	svgBytes := extractSVGBlock(convRes.Text)
	if err := media.ValidateStaticSVG(svgBytes); err != nil {
		return SyncGenerateResult{}, err
	}
	entry, pubURL, err := s.storageSvc.SaveWithPrompt(ctx, svgBytes, "svg", req.Prompt)
	if err != nil {
		return SyncGenerateResult{}, err
	}
	asset := ImageTaskAsset{
		URL:           pubURL,
		Path:          entry.Path,
		B64JSON:       base64.StdEncoding.EncodeToString(svgBytes),
		RevisedPrompt: req.Prompt,
		MimeType:      "image/svg+xml",
	}
	return SyncGenerateResult{
		Assets:         []ImageTaskAsset{asset},
		AccountID:      acc.ID,
		AccountEmail:   acc.Email,
		ConversationID: convRes.ConversationID,
		Attempts:       1,
	}, nil
}

func extractSVGBlock(text string) []byte {
	start := strings.Index(strings.ToLower(text), "<svg")
	end := strings.LastIndex(strings.ToLower(text), "</svg>")
	if start >= 0 && end > start {
		return []byte(text[start : end+len("</svg>")])
	}
	return []byte(strings.TrimSpace(text))
}

// RunSingleAccountImageTest runs an isolated image test against one specific upstream account.
func (s *Service) RunSingleAccountImageTest(ctx context.Context, acc database.UpstreamAccount, model, prompt string) (string, int64, error) {
	start := time.Now()
	if strings.TrimSpace(model) == "" {
		model = s.catalogSvc.GetCatalog().Defaults.ImageModel
	}
	proxyURL := s.accountSvc.ResolveProxyForAccount(acc)
	if strings.EqualFold(strings.TrimSpace(model), "codex-gpt-image-2") {
		imgs, err := s.upstream.GenerateCodexImage(ctx, acc, proxyURL, prompt, nil)
		if err != nil {
			return "", time.Since(start).Milliseconds(), err
		}
		if len(imgs) == 0 {
			return "", time.Since(start).Milliseconds(), errors.New("未返回图片")
		}
		_, pubURL, err := s.storageSvc.SaveWithPrompt(ctx, imgs[0], "png", prompt)
		return pubURL, time.Since(start).Milliseconds(), err
	}
	convRes, err := s.upstream.StreamConversation(ctx, acc, proxyURL, chatgpt.ConversationRequest{
		Model:           model,
		Messages:        []chatgpt.ConversationMessage{{Role: "user", Content: prompt}},
		HistoryDisabled: true,
		ImageMode:       true,
	}, nil)
	if err != nil {
		return "", time.Since(start).Milliseconds(), err
	}
	fileIDs := convRes.ImageFileIDs
	if len(fileIDs) == 0 && convRes.ConversationID != "" {
		cfg := s.settingsSvc.Get()
		snap, _ := s.upstream.PollImageConversation(
			ctx, acc, proxyURL, convRes.ConversationID,
			time.Duration(cfg.ImagePollInitialWaitSecs*1000)*time.Millisecond,
			time.Duration(cfg.ImagePollIntervalSecs*1000)*time.Millisecond,
			time.Duration(cfg.ImagePollTimeoutSecs)*time.Second,
			time.Duration(cfg.ImageSettleSecs*1000)*time.Millisecond,
		)
		fileIDs = snap.ImageFileIDs
	}
	if len(fileIDs) == 0 {
		if convRes.Text != "" {
			return convRes.Text, time.Since(start).Milliseconds(), nil
		}
		return "", time.Since(start).Milliseconds(), errors.New("上游未返回图像")
	}
	raw, _, err := s.upstream.DownloadAsset(ctx, acc, proxyURL, fileIDs[0])
	if err != nil {
		return "", time.Since(start).Milliseconds(), err
	}
	_, pubURL, err := s.storageSvc.SaveWithPrompt(ctx, raw, "", prompt)
	return pubURL, time.Since(start).Milliseconds(), err
}
