package settings

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"chatgpt2api/internal/database"
)

var (
	ErrRevisionConflict = errors.New("settings revision conflict")
	ErrValidation       = errors.New("settings validation error")
)

const DefaultUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/145.0.0.0 Safari/537.36"

type FieldMetadata struct {
	Source          string   `json:"source"` // default | configured
	Default         any      `json:"default"`
	Min             any      `json:"min"`
	Max             any      `json:"max"`
	Options         []string `json:"options"`
	Unit            *string  `json:"unit"`
	ReadOnly        bool     `json:"read_only"`
	RestartRequired bool     `json:"restart_required"`
	Sensitive       bool     `json:"sensitive"`
}

type ProxyRuntimeClearance struct {
	Enabled         bool   `json:"enabled"`
	Mode            string `json:"mode"` // none | manual
	CFCookies       string `json:"cf_cookies"`
	CFClearance     string `json:"cf_clearance"`
	UserAgent       string `json:"user_agent"`
	Browser         string `json:"browser,omitempty"`
	TimeoutSec      int    `json:"timeout_sec"`
	RefreshInterval int    `json:"refresh_interval"`
	WarmUpOnStart   bool   `json:"warm_up_on_start"`
	HasCFCookies    bool   `json:"has_cf_cookies"`
	HasCFClearance  bool   `json:"has_cf_clearance"`
}

type ProxyRuntime struct {
	Enabled                bool                  `json:"enabled"`
	ResourceProxyURL       string                `json:"resource_proxy_url"`
	SkipSSLVerify          bool                  `json:"skip_ssl_verify"`
	ResetSessionStatusCode []int                 `json:"reset_session_status_codes,omitempty"`
	Clearance              ProxyRuntimeClearance `json:"clearance"`
}

type AIReview struct {
	Enabled   bool   `json:"enabled"`
	BaseURL   string `json:"base_url"`
	APIKey    string `json:"api_key"`
	Model     string `json:"model"`
	Prompt    string `json:"prompt"`
	HasAPIKey bool   `json:"has_api_key"`
}

type ImageStorage struct {
	Enabled           bool   `json:"enabled"`
	Mode              string `json:"mode"` // local | webdav | both
	WebDAVURL         string `json:"webdav_url"`
	WebDAVUsername    string `json:"webdav_username"`
	WebDAVPassword    string `json:"webdav_password"`
	WebDAVRootPath    string `json:"webdav_root_path"`
	PublicBaseURL     string `json:"public_base_url"`
	HasWebDAVPassword bool   `json:"has_webdav_password"`
}

type GenBoxPush struct {
	Enabled             bool   `json:"enabled"`
	BaseURL             string `json:"base_url"`
	SourceID            string `json:"source_id"`
	PushKey             string `json:"push_key"`
	TimeoutSecs         int    `json:"timeout_secs"`
	AutoPushAfterStudio bool   `json:"auto_push_after_studio"`
	HasPushKey          bool   `json:"has_push_key"`
	ClearPushKey        bool   `json:"clear_push_key,omitempty"`
}

type BackupInclude struct {
	ImageTasks    bool `json:"image_tasks"`
	EditableFiles bool `json:"editable_files"`
	Images        bool `json:"images"`
}

type Backup struct {
	Enabled            bool          `json:"enabled"`
	Provider           string        `json:"provider"` // cloudflare_r2
	AccountID          string        `json:"account_id"`
	AccessKeyID        string        `json:"access_key_id"`
	SecretAccessKey    string        `json:"secret_access_key"`
	Bucket             string        `json:"bucket"`
	Prefix             string        `json:"prefix"`
	IntervalMinutes    int           `json:"interval_minutes"`
	RotationKeep       int           `json:"rotation_keep"`
	Encrypt            bool          `json:"encrypt"`
	Passphrase         string        `json:"passphrase"`
	Include            BackupInclude `json:"include"`
	HasSecretAccessKey bool          `json:"has_secret_access_key"`
	HasPassphrase      bool          `json:"has_passphrase"`
}

type InfiniteCanvas struct {
	Enabled bool   `json:"enabled"`
	URL     string `json:"url"`
}

type ThirdPartyApps struct {
	InfiniteCanvas InfiniteCanvas `json:"infinite_canvas"`
}

type ChatCompletionCache struct {
	Enabled                bool `json:"enabled"`
	TTLSeconds             int  `json:"ttl_seconds"`
	MaxEntries             int  `json:"max_entries"`
	DedupeInflight         bool `json:"dedupe_inflight"`
	StreamCache            bool `json:"stream_cache"`
	NormalizeMessages      bool `json:"normalize_messages"`
	DropAdjacentDuplicates bool `json:"drop_adjacent_duplicates"`
	DropAssistantHistory   bool `json:"drop_assistant_history"`
}

// Values is the authoritative settings struct stored in system_settings.
type Values struct {
	ProxyRuntime                       ProxyRuntime        `json:"proxy_runtime"`
	BaseURL                            string              `json:"base_url"`
	RefreshAccountIntervalMinute       int                 `json:"refresh_account_interval_minute"`
	ImageRetentionHours                int                 `json:"image_retention_hours"`
	LogRetentionHours                  int                 `json:"log_retention_hours"`
	ConsoleRequestTimeoutSecs          int                 `json:"console_request_timeout_secs"`
	ImagePollTimeoutSecs               int                 `json:"image_poll_timeout_secs"`
	ImageStreamTimeoutSecs             int                 `json:"image_stream_timeout_secs"`
	ImagePollInitialWaitSecs           float64             `json:"image_poll_initial_wait_secs"`
	ImagePollIntervalSecs              float64             `json:"image_poll_interval_secs"`
	ImageAccountConcurrency            int                 `json:"image_account_concurrency"`
	ImageMaxN                          int                 `json:"image_max_n"`
	ImageAccountDailyLimit             int                 `json:"image_account_daily_limit"`
	AccountProcessingConcurrency       int                 `json:"account_processing_concurrency"`
	ImageAccountRetryEnabled           bool                `json:"image_account_retry_enabled"`
	ImageUpscaleEnabled                bool                `json:"image_upscale_enabled"`
	ImageUpscaleEngine                 string              `json:"image_upscale_engine"` // go_lanczos3 | go_catmullrom
	ImageMaxAccountAttempts            int                 `json:"image_max_account_attempts"`
	ImageRemoveConversationAfterResult bool                `json:"image_remove_conversation_after_result"`
	ImageSettleEnabled                 bool                `json:"image_settle_enabled"`
	ImageSettleSecs                    float64             `json:"image_settle_secs"`
	GIFModels                          []string            `json:"gif_models"`
	AutoRemoveInvalidAccounts          bool                `json:"auto_remove_invalid_accounts"`
	AutoRemoveRateLimitedAccounts      bool                `json:"auto_remove_rate_limited_accounts"`
	LogLevels                          []string            `json:"log_levels"`
	GlobalSystemPrompt                 string              `json:"global_system_prompt"`
	SensitiveWords                     []string            `json:"sensitive_words"`
	AIReview                           AIReview            `json:"ai_review"`
	ImageStorage                       ImageStorage        `json:"image_storage"`
	GenBoxPush                         GenBoxPush          `json:"genbox_push"`
	Backup                             Backup              `json:"backup"`
	ThirdPartyApps                     ThirdPartyApps      `json:"third_party_apps"`
	ChatCompletionCache                ChatCompletionCache `json:"-"`
	ChatModels                         []string            `json:"-"`
	ImageModels                        []string            `json:"-"`
	ImageMinFreeMB                     int                 `json:"-"`
}

type SettingsView struct {
	SchemaVersion int                      `json:"schema_version"`
	GeneratedAt   string                   `json:"generated_at"`
	Revision      string                   `json:"revision"`
	Settings      Values                   `json:"settings"`
	Fields        map[string]FieldMetadata `json:"fields"`
}

type SettingsMutationResult struct {
	SchemaVersion   int                      `json:"schema_version"`
	GeneratedAt     string                   `json:"generated_at"`
	Revision        string                   `json:"revision"`
	Settings        Values                   `json:"settings"`
	Fields          map[string]FieldMetadata `json:"fields"`
	ChangedFields   []string                 `json:"changed_fields"`
	RestartRequired bool                     `json:"restart_required"`
}

type PublicThirdPartyAppsView struct {
	APIBaseURL                string         `json:"api_base_url"`
	ConsoleRequestTimeoutSecs int            `json:"console_request_timeout_secs"`
	ThirdPartyApps            ThirdPartyApps `json:"third_party_apps"`
}

func DefaultValues() Values {
	return Values{
		ProxyRuntime: ProxyRuntime{
			Enabled:                false,
			ResourceProxyURL:       "",
			SkipSSLVerify:          false,
			ResetSessionStatusCode: []int{403},
			Clearance: ProxyRuntimeClearance{
				Enabled:         false,
				Mode:            "none",
				UserAgent:       DefaultUserAgent,
				Browser:         "chrome",
				TimeoutSec:      60,
				RefreshInterval: 3600,
				WarmUpOnStart:   false,
			},
		},
		BaseURL:                            "",
		RefreshAccountIntervalMinute:       5,
		ImageRetentionHours:                0,
		LogRetentionHours:                  24,
		ConsoleRequestTimeoutSecs:          600,
		ImagePollTimeoutSecs:               60,
		ImageStreamTimeoutSecs:             80,
		ImagePollInitialWaitSecs:           5.0,
		ImagePollIntervalSecs:              5.0,
		ImageAccountConcurrency:            1,
		ImageMaxN:                          4,
		ImageAccountDailyLimit:             0,
		AccountProcessingConcurrency:       30,
		ImageAccountRetryEnabled:           true,
		ImageUpscaleEnabled:                false,
		ImageUpscaleEngine:                 "go_lanczos3",
		ImageMaxAccountAttempts:            4,
		ImageRemoveConversationAfterResult: false,
		ImageSettleEnabled:                 true,
		ImageSettleSecs:                    5.0,
		GIFModels:                          []string{"gpt-image-2.6", "gpt-image-2.6-flare", "gpt-image-2.6-sunburst"},
		AutoRemoveInvalidAccounts:          true,
		AutoRemoveRateLimitedAccounts:      false,
		LogLevels:                          []string{"info", "warning", "error"},
		GlobalSystemPrompt:                 "",
		SensitiveWords:                     []string{},
		AIReview:                           AIReview{},
		ImageStorage: ImageStorage{
			Enabled:        false,
			Mode:           "local",
			WebDAVRootPath: "chatgpt2api/images",
		},
		GenBoxPush: GenBoxPush{
			TimeoutSecs: 20,
		},
		Backup: Backup{
			Provider:        "cloudflare_r2",
			Prefix:          "backups",
			IntervalMinutes: 360,
			RotationKeep:    10,
			Include: BackupInclude{
				ImageTasks:    true,
				EditableFiles: true,
				Images:        false,
			},
		},
		ThirdPartyApps: ThirdPartyApps{
			InfiniteCanvas: InfiniteCanvas{
				Enabled: false,
				URL:     "https://canvas.best",
			},
		},
		ChatCompletionCache: ChatCompletionCache{
			Enabled:                true,
			TTLSeconds:             60,
			MaxEntries:             256,
			DedupeInflight:         true,
			StreamCache:            true,
			NormalizeMessages:      true,
			DropAdjacentDuplicates: true,
			DropAssistantHistory:   false,
		},
		ImageMinFreeMB: 500,
	}
}

type Service struct {
	db       *gorm.DB
	mu       sync.RWMutex
	cached   Values
	revision string
	loaded   bool
	onChange []func(Values)
}

func (s *Service) OnChange(fn func(Values)) {
	if fn == nil {
		return
	}
	s.mu.Lock()
	s.onChange = append(s.onChange, fn)
	s.mu.Unlock()
}

func NewService(db *gorm.DB) (*Service, error) {
	s := &Service{db: db}
	if err := s.ensureLoaded(); err != nil {
		return nil, err
	}
	return s, nil
}

func computeRevision(v Values) string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:16]
}

func (s *Service) ensureLoaded() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked()
}

func (s *Service) loadLocked() error {
	var row database.SystemSetting
	err := s.db.Where("id = ?", "default").First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		def := DefaultValues()
		rev := computeRevision(def)
		raw, _ := json.Marshal(def)
		row = database.SystemSetting{
			ID:          "default",
			Revision:    rev,
			PayloadJSON: string(raw),
			UpdatedAt:   time.Now().UTC(),
		}
		if createErr := s.db.Create(&row).Error; createErr != nil {
			return createErr
		}
		s.cached = def
		s.revision = rev
		s.loaded = true
		return nil
	}
	if err != nil {
		return err
	}
	v := DefaultValues()
	if row.PayloadJSON != "" {
		_ = json.Unmarshal([]byte(row.PayloadJSON), &v)
	}
	normalizeValues(&v)
	s.cached = v
	s.revision = row.Revision
	if s.revision == "" {
		s.revision = computeRevision(v)
	}
	s.loaded = true
	return nil
}

// Get returns a copy of the authoritative runtime settings (including secrets for internal use).
func (s *Service) Get() Values {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v := s.cached
	v.GIFModels = append([]string(nil), v.GIFModels...)
	v.LogLevels = append([]string(nil), v.LogLevels...)
	v.SensitiveWords = append([]string(nil), v.SensitiveWords...)
	return v
}

// GetPublic returns a sanitized SettingsView safe for the admin console.
func (s *Service) GetView() SettingsView {
	s.mu.RLock()
	v := s.cached
	rev := s.revision
	s.mu.RUnlock()
	pub := sanitizeForPublic(v)
	return SettingsView{
		SchemaVersion: 1,
		GeneratedAt:   time.Now().UTC().Format(time.RFC3339),
		Revision:      rev,
		Settings:      pub,
		Fields:        buildFieldMetadata(v),
	}
}

func (s *Service) GetPublicThirdPartyApps() PublicThirdPartyAppsView {
	v := s.Get()
	return PublicThirdPartyAppsView{
		APIBaseURL:                v.BaseURL,
		ConsoleRequestTimeoutSecs: v.ConsoleRequestTimeoutSecs,
		ThirdPartyApps:            v.ThirdPartyApps,
	}
}

func sanitizeForPublic(v Values) Values {
	pub := v
	pub.GIFModels = append([]string(nil), v.GIFModels...)
	pub.LogLevels = append([]string(nil), v.LogLevels...)
	pub.SensitiveWords = append([]string(nil), v.SensitiveWords...)

	pub.ProxyRuntime.Clearance.HasCFCookies = strings.TrimSpace(v.ProxyRuntime.Clearance.CFCookies) != ""
	pub.ProxyRuntime.Clearance.HasCFClearance = strings.TrimSpace(v.ProxyRuntime.Clearance.CFClearance) != ""
	pub.ProxyRuntime.Clearance.CFCookies = ""
	pub.ProxyRuntime.Clearance.CFClearance = ""

	pub.AIReview.HasAPIKey = strings.TrimSpace(v.AIReview.APIKey) != ""
	pub.AIReview.APIKey = ""

	pub.ImageStorage.HasWebDAVPassword = strings.TrimSpace(v.ImageStorage.WebDAVPassword) != ""
	pub.ImageStorage.WebDAVPassword = ""

	pub.GenBoxPush.HasPushKey = strings.TrimSpace(v.GenBoxPush.PushKey) != ""
	pub.GenBoxPush.PushKey = ""
	pub.GenBoxPush.ClearPushKey = false

	pub.Backup.Provider = "cloudflare_r2"
	pub.Backup.HasSecretAccessKey = strings.TrimSpace(v.Backup.SecretAccessKey) != ""
	pub.Backup.HasPassphrase = strings.TrimSpace(v.Backup.Passphrase) != ""
	pub.Backup.SecretAccessKey = ""
	pub.Backup.Passphrase = ""
	return pub
}

// Patch applies a validated partial or full settings update guarded by optimistic revision.
func (s *Service) Patch(rawBody []byte) (SettingsMutationResult, error) {
	var rawMap map[string]any
	if err := json.Unmarshal(rawBody, &rawMap); err != nil {
		return SettingsMutationResult{}, fmt.Errorf("%w: invalid JSON", ErrValidation)
	}
	revVal, ok := rawMap["revision"].(string)
	if !ok || strings.TrimSpace(revVal) == "" {
		return SettingsMutationResult{}, fmt.Errorf("%w: revision is required", ErrValidation)
	}
	reqRevision := strings.TrimSpace(revVal)

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.loadLocked(); err != nil {
		return SettingsMutationResult{}, err
	}
	if reqRevision != s.revision {
		return SettingsMutationResult{}, ErrRevisionConflict
	}

	prev := s.cached
	next := s.cached

	// Unmarshal patch onto a copy while preserving existing secrets if omitted/empty.
	delete(rawMap, "revision")
	patchBytes, _ := json.Marshal(rawMap)
	if err := json.Unmarshal(patchBytes, &next); err != nil {
		return SettingsMutationResult{}, fmt.Errorf("%w: %v", ErrValidation, err)
	}

	// Preserve existing sensitive fields when patch leaves them blank (unless explicitly cleared).
	if strings.TrimSpace(next.ProxyRuntime.Clearance.CFCookies) == "" {
		next.ProxyRuntime.Clearance.CFCookies = prev.ProxyRuntime.Clearance.CFCookies
	}
	if strings.TrimSpace(next.ProxyRuntime.Clearance.CFClearance) == "" {
		next.ProxyRuntime.Clearance.CFClearance = prev.ProxyRuntime.Clearance.CFClearance
	}
	if strings.TrimSpace(next.AIReview.APIKey) == "" {
		next.AIReview.APIKey = prev.AIReview.APIKey
	}
	if strings.TrimSpace(next.ImageStorage.WebDAVPassword) == "" {
		next.ImageStorage.WebDAVPassword = prev.ImageStorage.WebDAVPassword
	}
	if next.GenBoxPush.ClearPushKey {
		next.GenBoxPush.PushKey = ""
		next.GenBoxPush.ClearPushKey = false
	} else if strings.TrimSpace(next.GenBoxPush.PushKey) == "" {
		next.GenBoxPush.PushKey = prev.GenBoxPush.PushKey
	}
	if strings.TrimSpace(next.Backup.SecretAccessKey) == "" {
		next.Backup.SecretAccessKey = prev.Backup.SecretAccessKey
	}
	if strings.TrimSpace(next.Backup.Passphrase) == "" {
		next.Backup.Passphrase = prev.Backup.Passphrase
	}

	if err := validateValues(&next); err != nil {
		return SettingsMutationResult{}, err
	}
	normalizeValues(&next)

	changed := diffFields(prev, next)
	newRev := s.revision
	if len(changed) > 0 {
		newRev = computeRevision(next)
		if newRev == s.revision {
			sum := sha256.Sum256([]byte(fmt.Sprintf("%s-%d", newRev, time.Now().UnixNano())))
			newRev = hex.EncodeToString(sum[:])[:16]
		}
		payload, _ := json.Marshal(next)
		now := time.Now().UTC()
		res := s.db.Model(&database.SystemSetting{}).
			Where("id = ? AND revision = ?", "default", s.revision).
			Updates(map[string]any{
				"revision":     newRev,
				"payload_json": string(payload),
				"updated_at":   now,
			})
		if res.Error != nil {
			return SettingsMutationResult{}, res.Error
		}
		if res.RowsAffected == 0 {
			return SettingsMutationResult{}, ErrRevisionConflict
		}
		s.cached = next
		s.revision = newRev
		listeners := append([]func(Values){}, s.onChange...)
		snapshot := next
		for _, fn := range listeners {
			fn(snapshot)
		}
	}

	return SettingsMutationResult{
		SchemaVersion:   1,
		GeneratedAt:     time.Now().UTC().Format(time.RFC3339),
		Revision:        newRev,
		Settings:        sanitizeForPublic(s.cached),
		Fields:          buildFieldMetadata(s.cached),
		ChangedFields:   changed,
		RestartRequired: false,
	}, nil
}

func validateValues(v *Values) error {
	if v.RefreshAccountIntervalMinute < 1 {
		return fmt.Errorf("%w: refresh_account_interval_minute must be >= 1", ErrValidation)
	}
	if v.ImageRetentionHours < 0 {
		return fmt.Errorf("%w: image_retention_hours must be >= 0", ErrValidation)
	}
	if v.LogRetentionHours < 1 {
		return fmt.Errorf("%w: log_retention_hours must be >= 1", ErrValidation)
	}
	if v.ConsoleRequestTimeoutSecs < 30 || v.ConsoleRequestTimeoutSecs > 3600 {
		return fmt.Errorf("%w: console_request_timeout_secs must be 30..3600", ErrValidation)
	}
	if v.ImagePollTimeoutSecs < 1 {
		return fmt.Errorf("%w: image_poll_timeout_secs must be >= 1", ErrValidation)
	}
	if v.ImageStreamTimeoutSecs < 1 {
		return fmt.Errorf("%w: image_stream_timeout_secs must be >= 1", ErrValidation)
	}
	if v.ImagePollInitialWaitSecs < 0 || v.ImagePollInitialWaitSecs > 60 {
		return fmt.Errorf("%w: image_poll_initial_wait_secs must be 0..60", ErrValidation)
	}
	if v.ImagePollIntervalSecs < 0.5 || v.ImagePollIntervalSecs > 60 {
		return fmt.Errorf("%w: image_poll_interval_secs must be 0.5..60", ErrValidation)
	}
	if v.ImageAccountConcurrency < 1 || v.ImageAccountConcurrency > 3 {
		return fmt.Errorf("%w: image_account_concurrency must be 1..3", ErrValidation)
	}
	if v.ImageMaxN < 1 {
		return fmt.Errorf("%w: image_max_n must be >= 1", ErrValidation)
	}
	if v.ImageAccountDailyLimit < 0 {
		return fmt.Errorf("%w: image_account_daily_limit must be >= 0", ErrValidation)
	}
	if v.AccountProcessingConcurrency < 1 || v.AccountProcessingConcurrency > 100 {
		return fmt.Errorf("%w: account_processing_concurrency must be 1..100", ErrValidation)
	}
	if v.ImageMaxAccountAttempts < 2 {
		return fmt.Errorf("%w: image_max_account_attempts must be >= 2", ErrValidation)
	}
	if v.ImageSettleSecs < 0.5 {
		return fmt.Errorf("%w: image_settle_secs must be >= 0.5", ErrValidation)
	}
	if v.Backup.IntervalMinutes < 1 {
		return fmt.Errorf("%w: backup.interval_minutes must be >= 1", ErrValidation)
	}
	if v.Backup.RotationKeep < 0 {
		return fmt.Errorf("%w: backup.rotation_keep must be >= 0", ErrValidation)
	}
	if v.ProxyRuntime.Clearance.TimeoutSec < 1 {
		return fmt.Errorf("%w: proxy_runtime.clearance.timeout_sec must be >= 1", ErrValidation)
	}
	if v.ProxyRuntime.Clearance.RefreshInterval < 60 {
		return fmt.Errorf("%w: proxy_runtime.clearance.refresh_interval must be >= 60", ErrValidation)
	}
	switch v.ProxyRuntime.Clearance.Mode {
	case "none", "manual":
	default:
		return fmt.Errorf("%w: invalid proxy_runtime.clearance.mode (allowed: none, manual)", ErrValidation)
	}
	switch v.ImageStorage.Mode {
	case "local", "webdav", "both":
	default:
		return fmt.Errorf("%w: invalid image_storage.mode", ErrValidation)
	}
	switch v.ImageUpscaleEngine {
	case "go_lanczos3", "go_catmullrom", "":
	default:
		return fmt.Errorf("%w: invalid image_upscale_engine %q (allowed: go_lanczos3, go_catmullrom)", ErrValidation, v.ImageUpscaleEngine)
	}
	if v.BaseURL != "" {
		u, err := url.Parse(strings.TrimSpace(v.BaseURL))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("%w: invalid base_url", ErrValidation)
		}
	}
	return nil
}

func normalizeValues(v *Values) {
	v.BaseURL = strings.TrimRight(strings.TrimSpace(v.BaseURL), "/")
	if v.ImageUpscaleEngine == "" {
		v.ImageUpscaleEngine = "go_lanczos3"
	}
	if v.ImageStorage.WebDAVRootPath == "" {
		v.ImageStorage.WebDAVRootPath = "chatgpt2api/images"
	}
	v.ImageStorage.WebDAVURL = strings.TrimRight(strings.TrimSpace(v.ImageStorage.WebDAVURL), "/")
	v.ImageStorage.PublicBaseURL = strings.TrimRight(strings.TrimSpace(v.ImageStorage.PublicBaseURL), "/")
	if !v.ImageStorage.Enabled {
		v.ImageStorage.Mode = "local"
	}
	if v.GenBoxPush.TimeoutSecs < 5 {
		v.GenBoxPush.TimeoutSecs = 20
	}
	if v.GenBoxPush.TimeoutSecs > 120 {
		v.GenBoxPush.TimeoutSecs = 120
	}
	v.Backup.Provider = "cloudflare_r2"
	v.Backup.Prefix = strings.Trim(strings.TrimSpace(v.Backup.Prefix), "/")
	if v.Backup.Prefix == "" {
		v.Backup.Prefix = "backups"
	}
	if v.ProxyRuntime.Clearance.Mode == "flaresolverr" || v.ProxyRuntime.Clearance.Mode == "" {
		v.ProxyRuntime.Clearance.Mode = "none"
	}
	if v.ProxyRuntime.Clearance.UserAgent == "" {
		v.ProxyRuntime.Clearance.UserAgent = DefaultUserAgent
	}
	if v.ProxyRuntime.Clearance.Browser == "" {
		v.ProxyRuntime.Clearance.Browser = "chrome"
	}
	if len(v.ProxyRuntime.ResetSessionStatusCode) == 0 {
		v.ProxyRuntime.ResetSessionStatusCode = []int{403}
	}
	v.LogLevels = dedupeLogLevels(v.LogLevels)
	if v.GIFModels == nil {
		v.GIFModels = []string{}
	}
	if v.SensitiveWords == nil {
		v.SensitiveWords = []string{}
	}
	if v.ImageMinFreeMB < 1 {
		v.ImageMinFreeMB = 500
	}
}

func dedupeLogLevels(in []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(in))
	for _, lv := range in {
		norm := strings.ToLower(strings.TrimSpace(lv))
		switch norm {
		case "debug", "info", "warning", "error":
			if _, ok := seen[norm]; !ok {
				seen[norm] = struct{}{}
				out = append(out, norm)
			}
		}
	}
	return out
}

func diffFields(a, b Values) []string {
	ma := toFlatMap(a)
	mb := toFlatMap(b)
	changed := make([]string, 0)
	for k, vb := range mb {
		if !reflect.DeepEqual(ma[k], vb) {
			changed = append(changed, k)
		}
	}
	return changed
}

func toFlatMap(v Values) map[string]any {
	raw, _ := json.Marshal(v)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return m
}

func strPtr(s string) *string { return &s }

func buildFieldMetadata(v Values) map[string]FieldMetadata {
	def := DefaultValues()
	src := func(isDefault bool) string {
		if isDefault {
			return "default"
		}
		return "configured"
	}
	return map[string]FieldMetadata{
		"base_url": {
			Source:  src(v.BaseURL == def.BaseURL),
			Default: def.BaseURL,
			Options: []string{},
		},
		"refresh_account_interval_minute": {
			Source:  src(v.RefreshAccountIntervalMinute == def.RefreshAccountIntervalMinute),
			Default: def.RefreshAccountIntervalMinute,
			Min:     1,
			Unit:    strPtr("minutes"),
			Options: []string{},
		},
		"image_retention_hours": {
			Source:  src(v.ImageRetentionHours == def.ImageRetentionHours),
			Default: def.ImageRetentionHours,
			Min:     0,
			Unit:    strPtr("hours"),
			Options: []string{},
		},
		"log_retention_hours": {
			Source:  src(v.LogRetentionHours == def.LogRetentionHours),
			Default: def.LogRetentionHours,
			Min:     1,
			Unit:    strPtr("hours"),
			Options: []string{},
		},
		"console_request_timeout_secs": {
			Source:  src(v.ConsoleRequestTimeoutSecs == def.ConsoleRequestTimeoutSecs),
			Default: def.ConsoleRequestTimeoutSecs,
			Min:     30,
			Max:     3600,
			Unit:    strPtr("seconds"),
			Options: []string{},
		},
		"image_poll_timeout_secs": {
			Source:  src(v.ImagePollTimeoutSecs == def.ImagePollTimeoutSecs),
			Default: def.ImagePollTimeoutSecs,
			Min:     1,
			Unit:    strPtr("seconds"),
			Options: []string{},
		},
		"image_stream_timeout_secs": {
			Source:  src(v.ImageStreamTimeoutSecs == def.ImageStreamTimeoutSecs),
			Default: def.ImageStreamTimeoutSecs,
			Min:     1,
			Unit:    strPtr("seconds"),
			Options: []string{},
		},
		"image_poll_initial_wait_secs": {
			Source:  src(v.ImagePollInitialWaitSecs == def.ImagePollInitialWaitSecs),
			Default: def.ImagePollInitialWaitSecs,
			Min:     0.0,
			Max:     60.0,
			Unit:    strPtr("seconds"),
			Options: []string{},
		},
		"image_poll_interval_secs": {
			Source:  src(v.ImagePollIntervalSecs == def.ImagePollIntervalSecs),
			Default: def.ImagePollIntervalSecs,
			Min:     0.5,
			Max:     60.0,
			Unit:    strPtr("seconds"),
			Options: []string{},
		},
		"image_account_concurrency": {
			Source:  src(v.ImageAccountConcurrency == def.ImageAccountConcurrency),
			Default: def.ImageAccountConcurrency,
			Min:     1,
			Max:     3,
			Options: []string{},
		},
		"image_max_n": {
			Source:  src(v.ImageMaxN == def.ImageMaxN),
			Default: def.ImageMaxN,
			Min:     1,
			Options: []string{},
		},
		"image_account_daily_limit": {
			Source:  src(v.ImageAccountDailyLimit == def.ImageAccountDailyLimit),
			Default: def.ImageAccountDailyLimit,
			Min:     0,
			Options: []string{},
		},
		"account_processing_concurrency": {
			Source:  src(v.AccountProcessingConcurrency == def.AccountProcessingConcurrency),
			Default: def.AccountProcessingConcurrency,
			Min:     1,
			Max:     100,
			Options: []string{},
		},
		"image_upscale_engine": {
			Source:  src(v.ImageUpscaleEngine == def.ImageUpscaleEngine),
			Default: def.ImageUpscaleEngine,
			Options: []string{"go_lanczos3", "go_catmullrom"},
		},
		"image_max_account_attempts": {
			Source:  src(v.ImageMaxAccountAttempts == def.ImageMaxAccountAttempts),
			Default: def.ImageMaxAccountAttempts,
			Min:     2,
			Options: []string{},
		},
		"image_settle_secs": {
			Source:  src(v.ImageSettleSecs == def.ImageSettleSecs),
			Default: def.ImageSettleSecs,
			Min:     0.5,
			Unit:    strPtr("seconds"),
			Options: []string{},
		},
		"log_levels": {
			Source:  src(reflect.DeepEqual(v.LogLevels, def.LogLevels)),
			Default: def.LogLevels,
			Options: []string{"debug", "info", "warning", "error"},
		},
		"image_storage.mode": {
			Source:  src(v.ImageStorage.Mode == def.ImageStorage.Mode),
			Default: def.ImageStorage.Mode,
			Options: []string{"local", "webdav", "both"},
		},
		"proxy_runtime.clearance.mode": {
			Source:  src(v.ProxyRuntime.Clearance.Mode == def.ProxyRuntime.Clearance.Mode),
			Default: def.ProxyRuntime.Clearance.Mode,
			Options: []string{"none", "manual"},
		},
		"proxy_runtime.clearance.timeout_sec": {
			Source:  src(v.ProxyRuntime.Clearance.TimeoutSec == def.ProxyRuntime.Clearance.TimeoutSec),
			Default: def.ProxyRuntime.Clearance.TimeoutSec,
			Min:     1,
			Unit:    strPtr("seconds"),
			Options: []string{},
		},
		"proxy_runtime.clearance.refresh_interval": {
			Source:  src(v.ProxyRuntime.Clearance.RefreshInterval == def.ProxyRuntime.Clearance.RefreshInterval),
			Default: def.ProxyRuntime.Clearance.RefreshInterval,
			Min:     60,
			Unit:    strPtr("seconds"),
			Options: []string{},
		},
		"backup.interval_minutes": {
			Source:  src(v.Backup.IntervalMinutes == def.Backup.IntervalMinutes),
			Default: def.Backup.IntervalMinutes,
			Min:     1,
			Unit:    strPtr("minutes"),
			Options: []string{},
		},
		"backup.rotation_keep": {
			Source:  src(v.Backup.RotationKeep == def.Backup.RotationKeep),
			Default: def.Backup.RotationKeep,
			Min:     0,
			Options: []string{},
		},
		"ai_review.api_key":                    {Source: src(v.AIReview.APIKey == ""), Sensitive: true, Options: []string{}},
		"image_storage.webdav_password":        {Source: src(v.ImageStorage.WebDAVPassword == ""), Sensitive: true, Options: []string{}},
		"genbox_push.push_key":                 {Source: src(v.GenBoxPush.PushKey == ""), Sensitive: true, Options: []string{}},
		"backup.secret_access_key":             {Source: src(v.Backup.SecretAccessKey == ""), Sensitive: true, Options: []string{}},
		"backup.passphrase":                    {Source: src(v.Backup.Passphrase == ""), Sensitive: true, Options: []string{}},
		"proxy_runtime.clearance.cf_cookies":   {Source: src(v.ProxyRuntime.Clearance.CFCookies == ""), Sensitive: true, Options: []string{}},
		"proxy_runtime.clearance.cf_clearance": {Source: src(v.ProxyRuntime.Clearance.CFClearance == ""), Sensitive: true, Options: []string{}},
	}
}
