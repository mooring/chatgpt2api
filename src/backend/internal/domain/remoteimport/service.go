package remoteimport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/account"
	"chatgpt2api/internal/upstream/tlsclient"
)

var (
	ErrNotFound = errors.New("remote import config not found")
	ErrConflict = errors.New("an import job is already running")
	ErrInvalid  = errors.New("invalid remote import request")
)

type CPAPoolConfig struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	BaseURL   string `json:"base_url"`
	SecretKey string `json:"secret_key,omitempty"`
}

type CPAPoolView struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	BaseURL   string     `json:"base_url"`
	ImportJob *ImportJob `json:"import_job"`
}

type Sub2APIServerConfig struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	BaseURL  string `json:"base_url"`
	Email    string `json:"email"`
	Password string `json:"password,omitempty"`
	APIKey   string `json:"api_key,omitempty"`
	GroupID  string `json:"group_id"`
}

type Sub2APIServerView struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	BaseURL   string     `json:"base_url"`
	Email     string     `json:"email"`
	GroupID   string     `json:"group_id"`
	HasAPIKey bool       `json:"has_api_key"`
	ImportJob *ImportJob `json:"import_job"`
}

type ImportJobError struct {
	Stage string `json:"stage"`
	Name  string `json:"name"`
	Error string `json:"error"`
}

type ImportJob struct {
	JobID             string                         `json:"job_id"`
	Status            string                         `json:"status"` // pending|running|completed|failed
	CreatedAt         string                         `json:"created_at"`
	UpdatedAt         string                         `json:"updated_at"`
	Stage             string                         `json:"stage"`
	StageLabel        string                         `json:"stage_label"`
	StageTotal        int                            `json:"stage_total"`
	StageCompleted    int                            `json:"stage_completed"`
	Terminal          bool                           `json:"terminal"`
	ProgressTotal     int                            `json:"progress_total"`
	ProgressCompleted int                            `json:"progress_completed"`
	StatusLabel       string                         `json:"status_label"`
	Tone              string                         `json:"tone"`
	Error             string                         `json:"error"`
	SummaryItems      []account.OperationSummaryItem `json:"summary_items"`
	ResultMessage     string                         `json:"result_message"`
	ResultTone        string                         `json:"result_tone"`
	Total             int                            `json:"total"`
	Completed         int                            `json:"completed"`
	Added             int                            `json:"added"`
	Skipped           int                            `json:"skipped"`
	Synced            int                            `json:"synced"`
	Failed            int                            `json:"failed"`
	FailedTotal       int                            `json:"failed_total"`
	Errors            []ImportJobError               `json:"errors"`
	Events            []account.OperationEvent       `json:"events"`
}

type Service struct {
	db         *gorm.DB
	accountSvc *account.Service
	mu         sync.RWMutex
	jobs       map[string]*ImportJob // keyed by poolID or serverID
}

func NewService(db *gorm.DB, accountSvc *account.Service) *Service {
	return &Service{
		db:         db,
		accountSvc: accountSvc,
		jobs:       make(map[string]*ImportJob),
	}
}

func (s *Service) isJobActive(targetID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	j, ok := s.jobs[targetID]
	return ok && !j.Terminal
}

func (s *Service) GetJob(targetID string) *ImportJob {
	s.mu.RLock()
	defer s.mu.RUnlock()
	j, ok := s.jobs[targetID]
	if !ok {
		return nil
	}
	cp := *j
	cp.Errors = append([]ImportJobError{}, j.Errors...)
	cp.Events = append([]account.OperationEvent{}, j.Events...)
	cp.SummaryItems = append([]account.OperationSummaryItem{}, j.SummaryItems...)
	return &cp
}

func appendJobEventLocked(job *ImportJob, event account.OperationEvent) {
	message := strings.TrimSpace(event.Message)
	if message == "" {
		return
	}
	event.Message = message
	event.Sequence = len(job.Events) + 1
	if strings.TrimSpace(event.Timestamp) == "" {
		event.Timestamp = time.Now().UTC().Format(time.RFC3339)
	}
	if event.Status == "" {
		event.Status = "info"
	}
	if event.Tone == "" {
		event.Tone = "info"
	}
	job.Events = append(job.Events, event)
}

func appendJobFailureLocked(job *ImportJob, action, stage, name, message string) {
	cleanMessage := strings.TrimSpace(message)
	if cleanMessage == "" {
		cleanMessage = "操作失败"
	}
	job.Errors = append(job.Errors, ImportJobError{Stage: stage, Name: name, Error: cleanMessage})
	job.Failed++
	job.FailedTotal++
	appendJobEventLocked(job, account.OperationEvent{
		Timestamp:    time.Now().UTC().Format(time.RFC3339),
		AccountID:    strings.TrimSpace(name),
		AccountLabel: strings.TrimSpace(name),
		Action:       action,
		Status:       "failed",
		Tone:         "danger",
		Message:      cleanMessage,
	})
}

func finishImportJobLocked(job *ImportJob, res account.ImportResult, completed int, importErr error) {
	job.Completed = completed
	job.ProgressCompleted = completed
	job.Stage = "completed"
	job.StageLabel = "完成"
	if importErr != nil {
		appendJobFailureLocked(job, "import_account", "import", "", importErr.Error())
		job.Status = "failed"
		job.StatusLabel = "失败"
		job.Tone = "danger"
		job.ResultTone = "danger"
		job.Error = importErr.Error()
		job.ResultMessage = importErr.Error()
		job.Terminal = true
		job.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		return
	}

	job.Added = res.Added
	job.Skipped = res.Skipped
	job.Synced = res.Synced
	for _, item := range res.Errors {
		message := strings.TrimSpace(item.Message)
		if message == "" {
			message = strings.TrimSpace(item.Code)
		}
		if message == "" {
			message = "导入失败"
		}
		job.Errors = append(job.Errors, ImportJobError{Stage: "import", Name: strings.TrimSpace(item.ID), Error: message})
		job.Failed++
		job.FailedTotal++
	}
	for _, event := range res.Events {
		appendJobEventLocked(job, event)
	}

	job.Status = "completed"
	job.StatusLabel = "已完成"
	job.Tone = "success"
	job.ResultTone = "success"
	if job.Failed > 0 {
		if job.Added+job.Skipped == 0 {
			job.StatusLabel = "失败"
			job.Tone = "danger"
			job.ResultTone = "danger"
			if len(job.Errors) > 0 {
				job.Error = job.Errors[0].Error
			}
		} else {
			job.StatusLabel = "部分完成"
			job.Tone = "warning"
			job.ResultTone = "warning"
		}
	}
	job.ResultMessage = fmt.Sprintf("新增 %d，跳过 %d，失败 %d", job.Added, job.Skipped, job.Failed)
	job.SummaryItems = []account.OperationSummaryItem{
		{Key: "added", Label: "新增", Value: job.Added},
		{Key: "skipped", Label: "跳过", Value: job.Skipped},
		{Key: "failed", Label: "失败", Value: job.Failed, Tone: "danger"},
	}
	job.Terminal = true
	job.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
}

func (s *Service) ListCPAPools() ([]CPAPoolView, error) {
	var rows []database.RemoteImportConfig
	if err := s.db.Where("kind = ?", "cpa_pool").Order("created_at asc").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]CPAPoolView, 0, len(rows))
	for _, r := range rows {
		var cfg CPAPoolConfig
		_ = json.Unmarshal([]byte(r.PayloadJSON), &cfg)
		out = append(out, CPAPoolView{
			ID:        r.ID,
			Name:      r.Name,
			BaseURL:   cfg.BaseURL,
			ImportJob: s.GetJob(r.ID),
		})
	}
	return out, nil
}

func (s *Service) getCPAPool(id string) (CPAPoolConfig, error) {
	var row database.RemoteImportConfig
	if err := s.db.Where("id = ? AND kind = ?", id, "cpa_pool").First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return CPAPoolConfig{}, ErrNotFound
		}
		return CPAPoolConfig{}, err
	}
	var cfg CPAPoolConfig
	_ = json.Unmarshal([]byte(row.PayloadJSON), &cfg)
	cfg.ID = row.ID
	cfg.Name = row.Name
	return cfg, nil
}

func (s *Service) CreateCPAPool(name, baseURL, secretKey string) (CPAPoolView, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	sec := strings.TrimSpace(secretKey)
	if base == "" || sec == "" {
		return CPAPoolView{}, fmt.Errorf("%w: base_url and secret_key are required", ErrInvalid)
	}
	id := "cpa_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	n := strings.TrimSpace(name)
	if n == "" {
		n = base
	}
	cfg := CPAPoolConfig{ID: id, Name: n, BaseURL: base, SecretKey: sec}
	raw, _ := json.Marshal(cfg)
	now := time.Now().UTC()
	row := database.RemoteImportConfig{
		ID:          id,
		Kind:        "cpa_pool",
		Name:        n,
		PayloadJSON: string(raw),
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := s.db.Create(&row).Error; err != nil {
		return CPAPoolView{}, err
	}
	return CPAPoolView{ID: id, Name: n, BaseURL: base}, nil
}

func (s *Service) UpdateCPAPool(id string, name, baseURL, secretKey *string) (CPAPoolView, error) {
	if s.isJobActive(id) {
		return CPAPoolView{}, ErrConflict
	}
	cfg, err := s.getCPAPool(id)
	if err != nil {
		return CPAPoolView{}, err
	}
	if name != nil && strings.TrimSpace(*name) != "" {
		cfg.Name = strings.TrimSpace(*name)
	}
	if baseURL != nil && strings.TrimSpace(*baseURL) != "" {
		cfg.BaseURL = strings.TrimRight(strings.TrimSpace(*baseURL), "/")
	}
	if secretKey != nil && strings.TrimSpace(*secretKey) != "" {
		cfg.SecretKey = strings.TrimSpace(*secretKey)
	}
	raw, _ := json.Marshal(cfg)
	if err := s.db.Model(&database.RemoteImportConfig{}).Where("id = ?", id).Updates(map[string]any{
		"name":         cfg.Name,
		"payload_json": string(raw),
		"updated_at":   time.Now().UTC(),
	}).Error; err != nil {
		return CPAPoolView{}, err
	}
	return CPAPoolView{ID: cfg.ID, Name: cfg.Name, BaseURL: cfg.BaseURL, ImportJob: s.GetJob(cfg.ID)}, nil
}

func (s *Service) DeleteCPAPool(id string) error {
	if s.isJobActive(id) {
		return ErrConflict
	}
	res := s.db.Where("id = ? AND kind = ?", id, "cpa_pool").Delete(&database.RemoteImportConfig{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Service) ListCPAFiles(ctx context.Context, id string) ([]map[string]string, error) {
	cfg, err := s.getCPAPool(id)
	if err != nil {
		return nil, err
	}
	client := tlsclient.NewReqClient(tlsclient.Options{Timeout: 20 * time.Second})
	var body struct {
		Files []struct {
			Name  string `json:"name"`
			Email string `json:"email"`
		} `json:"files"`
	}
	resp, err := client.R().SetContext(ctx).
		SetHeader("Authorization", "Bearer "+cfg.SecretKey).
		SetSuccessResult(&body).
		Get(cfg.BaseURL + "/v0/management/auth-files")
	if err != nil {
		return nil, fmt.Errorf("CPA files fetch failed: %w", err)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("CPA upstream HTTP %d", resp.StatusCode)
	}
	out := make([]map[string]string, 0, len(body.Files))
	for _, f := range body.Files {
		out = append(out, map[string]string{"name": f.Name, "email": f.Email})
	}
	return out, nil
}

func (s *Service) StartCPAImport(id string, names []string, targetGroupID *string) (*ImportJob, error) {
	if s.isJobActive(id) {
		return nil, ErrConflict
	}
	cfg, err := s.getCPAPool(id)
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("%w: names must not be empty", ErrInvalid)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	job := &ImportJob{
		JobID:         "job_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
		Status:        "running",
		CreatedAt:     now,
		UpdatedAt:     now,
		Stage:         "read_credentials",
		StageLabel:    "读取凭据",
		StageTotal:    len(names),
		ProgressTotal: len(names),
		Total:         len(names),
		StatusLabel:   "读取凭据",
		Tone:          "info",
		ResultTone:    "info",
		SummaryItems:  []account.OperationSummaryItem{},
		Errors:        []ImportJobError{},
		Events:        []account.OperationEvent{},
	}
	s.mu.Lock()
	s.jobs[id] = job
	s.mu.Unlock()

	go func() {
		client := tlsclient.NewReqClient(tlsclient.Options{Timeout: 20 * time.Second})
		var inputs []account.ImportInput
		for _, fname := range names {
			var payload map[string]any
			resp, reqErr := client.R().
				SetHeader("Authorization", "Bearer "+cfg.SecretKey).
				SetQueryParam("name", fname).
				SetSuccessResult(&payload).
				Get(cfg.BaseURL + "/v0/management/auth-files/download")
			if reqErr != nil || resp.StatusCode >= 400 {
				msg := "下载凭据失败"
				if reqErr != nil {
					msg = reqErr.Error()
				} else {
					msg = fmt.Sprintf("下载凭据失败：HTTP %d", resp.StatusCode)
				}
				s.mu.Lock()
				appendJobFailureLocked(job, "import_account", "fetch", fname, msg)
				s.mu.Unlock()
				continue
			}
			at, _ := payload["access_token"].(string)
			rt, _ := payload["refresh_token"].(string)
			idt, _ := payload["id_token"].(string)
			em, _ := payload["email"].(string)
			inputs = append(inputs, account.ImportInput{
				AccessToken: at, RefreshToken: rt, IDToken: idt, Email: em, SourceType: "codex",
			})
		}
		res, importErr := s.accountSvc.ImportAccounts(context.Background(), inputs, targetGroupID, false, false)
		s.mu.Lock()
		finishImportJobLocked(job, res, len(names), importErr)
		s.mu.Unlock()
	}()

	return s.GetJob(id), nil
}

// --- Sub2API ---

func (s *Service) ListSub2APIServers() ([]Sub2APIServerView, error) {
	var rows []database.RemoteImportConfig
	if err := s.db.Where("kind = ?", "sub2api_server").Order("created_at asc").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]Sub2APIServerView, 0, len(rows))
	for _, r := range rows {
		var cfg Sub2APIServerConfig
		_ = json.Unmarshal([]byte(r.PayloadJSON), &cfg)
		out = append(out, Sub2APIServerView{
			ID:        r.ID,
			Name:      r.Name,
			BaseURL:   cfg.BaseURL,
			Email:     cfg.Email,
			GroupID:   cfg.GroupID,
			HasAPIKey: strings.TrimSpace(cfg.APIKey) != "",
			ImportJob: s.GetJob(r.ID),
		})
	}
	return out, nil
}

func (s *Service) getSub2APIServer(id string) (Sub2APIServerConfig, error) {
	var row database.RemoteImportConfig
	if err := s.db.Where("id = ? AND kind = ?", id, "sub2api_server").First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return Sub2APIServerConfig{}, ErrNotFound
		}
		return Sub2APIServerConfig{}, err
	}
	var cfg Sub2APIServerConfig
	_ = json.Unmarshal([]byte(row.PayloadJSON), &cfg)
	cfg.ID = row.ID
	cfg.Name = row.Name
	return cfg, nil
}

func (s *Service) CreateSub2APIServer(name, baseURL, email, password, apiKey, groupID string) (Sub2APIServerView, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return Sub2APIServerView{}, fmt.Errorf("%w: base_url is required", ErrInvalid)
	}
	if strings.TrimSpace(apiKey) == "" && (strings.TrimSpace(email) == "" || strings.TrimSpace(password) == "") {
		return Sub2APIServerView{}, fmt.Errorf("%w: api_key or email+password is required", ErrInvalid)
	}
	id := "s2a_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	n := strings.TrimSpace(name)
	if n == "" {
		n = base
	}
	cfg := Sub2APIServerConfig{
		ID: id, Name: n, BaseURL: base,
		Email: strings.TrimSpace(email), Password: strings.TrimSpace(password),
		APIKey: strings.TrimSpace(apiKey), GroupID: strings.TrimSpace(groupID),
	}
	raw, _ := json.Marshal(cfg)
	now := time.Now().UTC()
	row := database.RemoteImportConfig{
		ID: id, Kind: "sub2api_server", Name: n, PayloadJSON: string(raw), CreatedAt: now, UpdatedAt: now,
	}
	if err := s.db.Create(&row).Error; err != nil {
		return Sub2APIServerView{}, err
	}
	return Sub2APIServerView{
		ID: id, Name: n, BaseURL: base, Email: cfg.Email, GroupID: cfg.GroupID, HasAPIKey: cfg.APIKey != "",
	}, nil
}

func (s *Service) UpdateSub2APIServer(id string, name, baseURL, email, password, apiKey, groupID *string) (Sub2APIServerView, error) {
	if s.isJobActive(id) {
		return Sub2APIServerView{}, ErrConflict
	}
	cfg, err := s.getSub2APIServer(id)
	if err != nil {
		return Sub2APIServerView{}, err
	}
	if name != nil && strings.TrimSpace(*name) != "" {
		cfg.Name = strings.TrimSpace(*name)
	}
	if baseURL != nil && strings.TrimSpace(*baseURL) != "" {
		cfg.BaseURL = strings.TrimRight(strings.TrimSpace(*baseURL), "/")
	}
	if email != nil {
		cfg.Email = strings.TrimSpace(*email)
	}
	if password != nil && strings.TrimSpace(*password) != "" {
		cfg.Password = strings.TrimSpace(*password)
	}
	if apiKey != nil && strings.TrimSpace(*apiKey) != "" {
		cfg.APIKey = strings.TrimSpace(*apiKey)
	}
	if groupID != nil {
		cfg.GroupID = strings.TrimSpace(*groupID)
	}
	raw, _ := json.Marshal(cfg)
	if err := s.db.Model(&database.RemoteImportConfig{}).Where("id = ?", id).Updates(map[string]any{
		"name":         cfg.Name,
		"payload_json": string(raw),
		"updated_at":   time.Now().UTC(),
	}).Error; err != nil {
		return Sub2APIServerView{}, err
	}
	return Sub2APIServerView{
		ID: cfg.ID, Name: cfg.Name, BaseURL: cfg.BaseURL, Email: cfg.Email,
		GroupID: cfg.GroupID, HasAPIKey: cfg.APIKey != "", ImportJob: s.GetJob(cfg.ID),
	}, nil
}

func (s *Service) DeleteSub2APIServer(id string) error {
	if s.isJobActive(id) {
		return ErrConflict
	}
	res := s.db.Where("id = ? AND kind = ?", id, "sub2api_server").Delete(&database.RemoteImportConfig{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Service) Sub2APIGroups(ctx context.Context, id string) ([]map[string]any, error) {
	cfg, err := s.getSub2APIServer(id)
	if err != nil {
		return nil, err
	}
	token, err := s.sub2apiAuthToken(ctx, cfg)
	if err != nil {
		return nil, err
	}
	client := tlsclient.NewReqClient(tlsclient.Options{Timeout: 20 * time.Second})
	var body struct {
		Data struct {
			Items []map[string]any `json:"items"`
		} `json:"data"`
	}
	resp, err := client.R().SetContext(ctx).
		SetHeader("Authorization", "Bearer "+token).
		SetSuccessResult(&body).
		Get(cfg.BaseURL + "/api/v1/admin/groups?page=1&page_size=200")
	if err != nil {
		return nil, fmt.Errorf("Sub2API groups fetch failed: %w", err)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("Sub2API groups fetch failed: HTTP %d", resp.StatusCode)
	}
	if body.Data.Items == nil {
		return []map[string]any{}, nil
	}
	return body.Data.Items, nil
}

func (s *Service) Sub2APIAccounts(ctx context.Context, id string, groupOverride *string) ([]map[string]any, error) {
	cfg, err := s.getSub2APIServer(id)
	if err != nil {
		return nil, err
	}
	token, err := s.sub2apiAuthToken(ctx, cfg)
	if err != nil {
		return nil, err
	}
	gid := cfg.GroupID
	if groupOverride != nil {
		gid = strings.TrimSpace(*groupOverride)
	}
	client := tlsclient.NewReqClient(tlsclient.Options{Timeout: 20 * time.Second})
	u := cfg.BaseURL + "/api/v1/admin/accounts?page=1&page_size=500"
	if gid != "" {
		u += "&group_id=" + gid
	}
	var body struct {
		Data struct {
			Items []map[string]any `json:"items"`
		} `json:"data"`
	}
	resp, err := client.R().SetContext(ctx).
		SetHeader("Authorization", "Bearer "+token).
		SetSuccessResult(&body).
		Get(u)
	if err != nil {
		return nil, fmt.Errorf("Sub2API accounts fetch failed: %w", err)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("Sub2API accounts fetch failed: HTTP %d", resp.StatusCode)
	}
	if body.Data.Items == nil {
		return []map[string]any{}, nil
	}
	return body.Data.Items, nil
}

func (s *Service) sub2apiAuthToken(ctx context.Context, cfg Sub2APIServerConfig) (string, error) {
	if cfg.APIKey != "" {
		return cfg.APIKey, nil
	}
	client := tlsclient.NewReqClient(tlsclient.Options{Timeout: 20 * time.Second})
	var body struct {
		Data struct {
			AccessToken string `json:"access_token"`
		} `json:"data"`
	}
	resp, err := client.R().SetContext(ctx).
		SetBody(map[string]string{"email": cfg.Email, "password": cfg.Password}).
		SetSuccessResult(&body).
		Post(cfg.BaseURL + "/api/v1/auth/login")
	if err != nil {
		return "", fmt.Errorf("Sub2API login failed: %w", err)
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("Sub2API login failed: HTTP %d", resp.StatusCode)
	}
	if body.Data.AccessToken == "" {
		return "", fmt.Errorf("Sub2API login failed: missing access token")
	}
	return body.Data.AccessToken, nil
}

type Sub2APIGroupBinding struct {
	RemoteGroupID string   `json:"remote_group_id"`
	Name          string   `json:"name"`
	AccountIDs    []string `json:"account_ids"`
}

func (s *Service) StartSub2APIImport(id string, accountIDs []string, targetGroupID *string, groupBindings []Sub2APIGroupBinding, createAccountGroups bool) (*ImportJob, error) {
	if s.isJobActive(id) {
		return nil, ErrConflict
	}
	cfg, err := s.getSub2APIServer(id)
	if err != nil {
		return nil, err
	}
	if len(accountIDs) == 0 {
		return nil, fmt.Errorf("%w: account_ids required", ErrInvalid)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	job := &ImportJob{
		JobID:         "job_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
		Status:        "running",
		CreatedAt:     now,
		UpdatedAt:     now,
		Stage:         "read_credentials",
		StageLabel:    "读取凭据",
		StageTotal:    len(accountIDs),
		ProgressTotal: len(accountIDs),
		Total:         len(accountIDs),
		StatusLabel:   "读取凭据",
		Tone:          "info",
		ResultTone:    "info",
		SummaryItems:  []account.OperationSummaryItem{},
		Errors:        []ImportJobError{},
		Events:        []account.OperationEvent{},
	}
	s.mu.Lock()
	s.jobs[id] = job
	s.mu.Unlock()

	go func() {
		token, err := s.sub2apiAuthToken(context.Background(), cfg)
		if err != nil {
			s.mu.Lock()
			appendJobFailureLocked(job, "import_account", "auth", "", err.Error())
			job.Status = "failed"
			job.StatusLabel = "失败"
			job.Tone = "danger"
			job.ResultTone = "danger"
			job.Error = err.Error()
			job.ResultMessage = err.Error()
			job.Terminal = true
			job.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			s.mu.Unlock()
			return
		}

		// Map remote account ID -> local AccountGroup ID when group_bindings + create_account_groups are provided
		accLocalGroup := map[string]string{}
		if createAccountGroups && len(groupBindings) > 0 {
			for _, gb := range groupBindings {
				gName := strings.TrimSpace(gb.Name)
				if gName == "" {
					gName = "sub2api-" + gb.RemoteGroupID
				}
				localID := "s2a_grp_" + gb.RemoteGroupID
				if grp, gErr := s.accountSvc.UpsertGroup(localID, gName, "", "", "Imported from Sub2API", false); gErr == nil {
					for _, aid := range gb.AccountIDs {
						accLocalGroup[strings.TrimSpace(aid)] = grp.ID
					}
				} else {
					s.mu.Lock()
					appendJobFailureLocked(job, "import_group", "group", gName, gErr.Error())
					s.mu.Unlock()
				}
			}
		}

		client := tlsclient.NewReqClient(tlsclient.Options{Timeout: 20 * time.Second})
		var inputs []account.ImportInput
		for _, aid := range accountIDs {
			var detail struct {
				Data map[string]any `json:"data"`
			}
			resp, reqErr := client.R().
				SetHeader("Authorization", "Bearer "+token).
				SetSuccessResult(&detail).
				Get(cfg.BaseURL + "/api/v1/admin/accounts/" + aid)
			if reqErr != nil || resp.StatusCode >= 400 {
				msg := "拉取账号失败"
				if reqErr != nil {
					msg = reqErr.Error()
				} else {
					msg = fmt.Sprintf("拉取账号失败：HTTP %d", resp.StatusCode)
				}
				s.mu.Lock()
				appendJobFailureLocked(job, "import_account", "fetch", aid, msg)
				s.mu.Unlock()
				continue
			}
			creds, _ := detail.Data["credentials"].(map[string]any)
			at, _ := creds["access_token"].(string)
			rt, _ := creds["refresh_token"].(string)
			em, _ := detail.Data["email"].(string)
			gid := accLocalGroup[strings.TrimSpace(aid)]
			inputs = append(inputs, account.ImportInput{
				AccessToken: at, RefreshToken: rt, Email: em, SourceType: "web", GroupID: gid,
			})
		}
		// Only override with targetGroupID when no per-account group binding was created
		effectiveTarget := targetGroupID
		if len(accLocalGroup) > 0 {
			effectiveTarget = nil
		}
		res, importErr := s.accountSvc.ImportAccounts(context.Background(), inputs, effectiveTarget, false, false)
		s.mu.Lock()
		finishImportJobLocked(job, res, len(accountIDs), importErr)
		s.mu.Unlock()
	}()
	return s.GetJob(id), nil
}
