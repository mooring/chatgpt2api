package database

import "time"

// SchemaMigration tracks applied versioned schema upgrades.
type SchemaMigration struct {
	MigrationID string    `gorm:"primaryKey;type:varchar(128)"`
	AppliedAt   time.Time `gorm:"not null"`
}

func (SchemaMigration) TableName() string { return "schema_migrations" }

// UpstreamAccount stores ChatGPT upstream account credentials, status, quota,
// routing, and memory snapshots.
type UpstreamAccount struct {
	ID                     uint64     `gorm:"primaryKey;autoIncrement"`
	AccountUID             string     `gorm:"type:varchar(128);index"`
	Email                  string     `gorm:"type:varchar(320);index"`
	PlanType               string     `gorm:"type:varchar(64);index"`
	GroupID                string     `gorm:"type:varchar(64);index"`
	AccessToken            string     `gorm:"type:longtext;not null"`
	AccessTokenHash        string     `gorm:"type:varchar(64);index;not null"`
	RefreshToken           string     `gorm:"type:longtext"`
	IDToken                string     `gorm:"type:longtext"`
	SessionToken           string     `gorm:"type:longtext"`
	DeviceID               string     `gorm:"type:varchar(128)"`
	WorkspaceID            string     `gorm:"type:varchar(128)"`
	Enabled                bool       `gorm:"not null;default:true;index"`
	Status                 string     `gorm:"type:varchar(64);not null;default:'active';index"`
	StatusReason           string     `gorm:"type:text"`
	RateLimitedUntil       *time.Time `gorm:"index"`
	TokenExpiresAt         *time.Time `gorm:"index"`
	RefreshTokenInvalid    bool       `gorm:"not null;default:false"`
	RefreshTokenInvalidMsg string     `gorm:"type:text"`
	ProxyMode              string     `gorm:"type:varchar(32);not null;default:''"` // "", "direct", "group", "custom"
	ProxyGroupID           string     `gorm:"type:varchar(64);index"`
	ProxyURL               string     `gorm:"type:varchar(512)"`
	MemoryState            string     `gorm:"type:varchar(32);not null;default:'unknown';index"` // "enabled", "disabled", "unknown"
	MemoryConfirmedAt      *time.Time
	MemoryLastOp           string `gorm:"type:varchar(32)"`
	MemoryLastOpStatus     string `gorm:"type:varchar(32)"`
	MemoryLastOpMessage    string `gorm:"type:text"`
	MemoryLastOpAt         *time.Time
	MemoryClearStatus      string `gorm:"type:varchar(32)"`
	MemoryClearMessage     string `gorm:"type:text"`
	MemoryClearAttemptedAt *time.Time
	MemoryClearSucceededAt *time.Time
	QuotaJSON              string `gorm:"type:longtext"`
	MetadataJSON           string `gorm:"type:longtext"`
	Remark                 string `gorm:"type:text"`
	SuccessCount           int64  `gorm:"not null;default:0"`
	ErrorCount             int64  `gorm:"not null;default:0"`
	// Dual-track dynamic image cooldown (upstream 1815651 port). Inflight
	// counters are lease counts persisted so selection is a CAS update;
	// cooldown deadlines are unix seconds (0 = not cooling). A non-zero
	// deadline in the past marks the account as awaiting a single-concurrency
	// probe. DailyImageDate is an Asia/Shanghai calendar date (YYYY-MM-DD).
	ImageInflight        int        `gorm:"not null;default:0"`
	UploadInflight       int        `gorm:"not null;default:0"`
	ImageCooldownUntil   int64      `gorm:"not null;default:0;index"`
	UploadCooldownUntil  int64      `gorm:"not null;default:0;index"`
	CooldownReason       string     `gorm:"type:varchar(128)"`
	ImageCooldownStreak  int        `gorm:"not null;default:0"`
	UploadCooldownStreak int        `gorm:"not null;default:0"`
	DailyImageDate       string     `gorm:"type:varchar(10)"`
	DailyImageCount      int        `gorm:"not null;default:0"`
	LastUsedAt           *time.Time `gorm:"index"`
	LastSyncedAt         *time.Time
	LastRefreshedAt      *time.Time
	LastError            string    `gorm:"type:text"`
	Version              int64     `gorm:"not null;default:1"`
	CreatedAt            time.Time `gorm:"not null;index"`
	UpdatedAt            time.Time `gorm:"not null"`
}

func (UpstreamAccount) TableName() string { return "upstream_accounts" }

// UserKey stores local caller bearer credentials and control-panel capabilities.
type UserKey struct {
	ID                string     `gorm:"primaryKey;type:varchar(64)"`
	Name              string     `gorm:"type:varchar(128);not null"`
	KeyValue          string     `gorm:"type:varchar(256);not null;uniqueIndex"`
	KeyHash           string     `gorm:"type:varchar(64);not null;uniqueIndex"`
	Enabled           bool       `gorm:"not null;default:true;index"`
	CapabilitiesJSON  string     `gorm:"type:text;not null"` // JSON array e.g. ["studio"] or ["admin_console","studio"]
	Remark            string     `gorm:"type:text"`
	AllowedGroupIDs   string     `gorm:"type:text"` // JSON array of allowed account group IDs
	AllowedPlansJSON  string     `gorm:"type:text"` // JSON array of allowed plan types; empty = unrestricted
	AllowedRoutesJSON string     `gorm:"type:text"` // JSON array of allowed routes (web|codex); empty = unrestricted
	RateLimitRPM      int        `gorm:"not null;default:0"`
	LastUsedAt        *time.Time `gorm:"index"`
	CreatedAt         time.Time  `gorm:"not null"`
	UpdatedAt         time.Time  `gorm:"not null"`
}

func (UserKey) TableName() string { return "user_keys" }

// AccountGroup stores logical upstream account groups.
type AccountGroup struct {
	ID          string    `gorm:"primaryKey;type:varchar(64)"`
	Name        string    `gorm:"type:varchar(128);not null;uniqueIndex"`
	Description string    `gorm:"type:text"`
	ProxyMode   string    `gorm:"type:varchar(32);not null;default:''"`
	ProxyGroup  string    `gorm:"type:varchar(64)"`
	ProxyURL    string    `gorm:"type:varchar(512)"`
	SortOrder   int       `gorm:"not null;default:0"`
	CreatedAt   time.Time `gorm:"not null"`
	UpdatedAt   time.Time `gorm:"not null"`
}

func (AccountGroup) TableName() string { return "account_groups" }

// SystemSetting stores the authoritative Web UI settings document with optimistic revision locking.
type SystemSetting struct {
	ID          string    `gorm:"primaryKey;type:varchar(64)"` // "default"
	Revision    string    `gorm:"type:varchar(64);not null"`
	PayloadJSON string    `gorm:"type:longtext;not null"`
	UpdatedAt   time.Time `gorm:"not null"`
}

func (SystemSetting) TableName() string { return "system_settings" }

// ProxyGroup stores named proxy pools and their routing strategies.
type ProxyGroup struct {
	ID          string    `gorm:"primaryKey;type:varchar(64)"`
	Name        string    `gorm:"type:varchar(128);not null;uniqueIndex"`
	Strategy    string    `gorm:"type:varchar(32);not null;default:'round_robin'"`
	NodesJSON   string    `gorm:"type:longtext;not null"` // JSON array of proxy node URLs/objects
	Description string    `gorm:"type:text"`
	CreatedAt   time.Time `gorm:"not null"`
	UpdatedAt   time.Time `gorm:"not null"`
}

func (ProxyGroup) TableName() string { return "proxy_groups" }

// ProxyDefault stores the single authoritative default egress Proxy Reference.
type ProxyDefault struct {
	ID          string    `gorm:"primaryKey;type:varchar(64)"`                // "default"
	Mode        string    `gorm:"type:varchar(32);not null;default:'direct'"` // direct|group|custom
	GroupID     string    `gorm:"type:varchar(64)"`
	CustomURL   string    `gorm:"type:varchar(512)"`
	PayloadJSON string    `gorm:"type:longtext"`
	UpdatedAt   time.Time `gorm:"not null"`
}

func (ProxyDefault) TableName() string { return "proxy_defaults" }

// CallRecord stores finalized public API invocation records.
type CallRecord struct {
	Seq              uint64    `gorm:"primaryKey;autoIncrement"`
	CallID           string    `gorm:"type:varchar(64);not null;uniqueIndex"`
	Timestamp        time.Time `gorm:"not null;index"`
	Endpoint         string    `gorm:"type:varchar(128);not null;index"`
	Method           string    `gorm:"type:varchar(16);not null"`
	Model            string    `gorm:"type:varchar(128);index"`
	CallType         string    `gorm:"type:varchar(32);not null;index"` // chat|image|search|responses|messages|editable_file
	Status           string    `gorm:"type:varchar(32);not null;index"` // success|error|text_review|cancelled
	HTTPStatus       int       `gorm:"not null;default:200"`
	DurationMs       int64     `gorm:"not null;default:0"`
	CallerName       string    `gorm:"type:varchar(128);index"`
	CallerKeyID      string    `gorm:"type:varchar(64);index"`
	AccountID        uint64    `gorm:"index"`
	AccountEmail     string    `gorm:"type:varchar(320);index"`
	AccountSwitched  bool      `gorm:"not null;default:false;index"`
	AttemptCount     int       `gorm:"not null;default:1"`
	PromptTokens     int       `gorm:"not null;default:0"`
	CompletionTokens int       `gorm:"not null;default:0"`
	TotalTokens      int       `gorm:"not null;default:0"`
	ErrorCode        string    `gorm:"type:varchar(128);index"`
	ErrorMessage     string    `gorm:"type:text"`
	RequestSummary   string    `gorm:"type:longtext"`
	ResponseSummary  string    `gorm:"type:longtext"`
	DetailJSON       string    `gorm:"type:longtext"`
	CreatedAt        time.Time `gorm:"not null;index"`
}

func (CallRecord) TableName() string { return "call_records" }

// CallRecordSequence tracks generation & watermark for CallRecord projection rebuilds.
type CallRecordSequence struct {
	ID         string    `gorm:"primaryKey;type:varchar(64)"` // "default"
	Generation uint64    `gorm:"not null;default:1"`
	UpdatedAt  time.Time `gorm:"not null"`
}

func (CallRecordSequence) TableName() string { return "call_record_sequences" }

// DashboardMetricState tracks incremental watermark for 30-day hourly metrics.
type DashboardMetricState struct {
	ID             string    `gorm:"primaryKey;type:varchar(64)"` // "default"
	SchemaVersion  int       `gorm:"not null;default:1"`
	CallGeneration uint64    `gorm:"not null;default:1"`
	LastCallSeq    uint64    `gorm:"not null;default:0"`
	LastSyncedAt   time.Time `gorm:"not null"`
}

func (DashboardMetricState) TableName() string { return "dashboard_metric_state" }

// DashboardMetricHourly stores hourly aggregated call metrics.
type DashboardMetricHourly struct {
	BucketHour           string    `gorm:"primaryKey;type:varchar(32)"` // UTC RFC3339 hour key e.g. 2026-12-07T02:00:00Z
	TotalCalls           int64     `gorm:"not null;default:0"`
	SuccessCalls         int64     `gorm:"not null;default:0"`
	ErrorCalls           int64     `gorm:"not null;default:0"`
	TextReviewCalls      int64     `gorm:"not null;default:0"`
	SwitchedCalls        int64     `gorm:"not null;default:0"`
	SwitchedSuccessCalls int64     `gorm:"not null;default:0"`
	ChatCalls            int64     `gorm:"not null;default:0"`
	ImageCalls           int64     `gorm:"not null;default:0"`
	SearchCalls          int64     `gorm:"not null;default:0"`
	SuccessDurMsSum      int64     `gorm:"not null;default:0"`
	UpdatedAt            time.Time `gorm:"not null"`
}

func (DashboardMetricHourly) TableName() string { return "dashboard_metric_hourly" }

// DashboardMetricModelHourly stores hourly per-model successful call aggregates.
type DashboardMetricModelHourly struct {
	BucketHour      string    `gorm:"primaryKey;type:varchar(32)"`
	Model           string    `gorm:"primaryKey;type:varchar(128)"`
	SuccessCalls    int64     `gorm:"not null;default:0"`
	SuccessDurMsSum int64     `gorm:"not null;default:0"`
	UpdatedAt       time.Time `gorm:"not null"`
}

func (DashboardMetricModelHourly) TableName() string { return "dashboard_metric_model_hourly" }

// PromptSource stores upstream/bundled prompt sources and their health.
type PromptSource struct {
	ID           string `gorm:"primaryKey;type:varchar(64)"`
	Name         string `gorm:"type:varchar(128);not null"`
	Kind         string `gorm:"type:varchar(32);not null"` // bundled|upstream|custom
	Enabled      bool   `gorm:"not null;default:true"`
	Homepage     string `gorm:"type:varchar(512)"`
	UpstreamURL  string `gorm:"type:varchar(1024)"`
	LastStatus   string `gorm:"type:varchar(32);not null;default:'idle'"`
	LastError    string `gorm:"type:text"`
	LastMessage  string `gorm:"type:text"`
	ItemCount    int    `gorm:"not null;default:0"`
	LastSyncedAt *time.Time
	SnapshotJSON string    `gorm:"type:longtext"`
	UpdatedAt    time.Time `gorm:"not null"`
}

func (PromptSource) TableName() string { return "prompt_sources" }

// PromptLibrarySnapshot stores revision metadata for the merged Prompt Library.
type PromptLibrarySnapshot struct {
	ID        string    `gorm:"primaryKey;type:varchar(64)"` // "default"
	Revision  string    `gorm:"type:varchar(64);not null"`
	UpdatedAt time.Time `gorm:"not null"`
}

func (PromptLibrarySnapshot) TableName() string { return "prompt_library_snapshots" }

// RemoteImportConfig stores CPA pool or Sub2API server connection configs.
type RemoteImportConfig struct {
	ID          string    `gorm:"primaryKey;type:varchar(64)"`
	Kind        string    `gorm:"type:varchar(32);not null;index"` // cpa_pool|sub2api_server
	Name        string    `gorm:"type:varchar(128);not null"`
	PayloadJSON string    `gorm:"type:longtext;not null"`
	CreatedAt   time.Time `gorm:"not null"`
	UpdatedAt   time.Time `gorm:"not null"`
}

func (RemoteImportConfig) TableName() string { return "remote_import_configs" }

// EditableFileTask stores owner-scoped async PPT/PSD generation task metadata.
type EditableFileTask struct {
	ID               string `gorm:"primaryKey;type:varchar(64)"`
	OwnerKeyID       string `gorm:"type:varchar(64);not null;index"`
	FileType         string `gorm:"type:varchar(16);not null;index"` // ppt|psd
	Status           string `gorm:"type:varchar(32);not null;index"` // queued|running|completed|failed|cancelled
	Prompt           string `gorm:"type:longtext"`
	Model            string `gorm:"type:varchar(128)"`
	AccountID        uint64
	ConversationID   string    `gorm:"type:varchar(128)"`
	PrimaryAssetPath string    `gorm:"type:varchar(512)"`
	PrimaryAssetURL  string    `gorm:"type:varchar(1024)"`
	ZipAssetPath     string    `gorm:"type:varchar(512)"`
	ZipAssetURL      string    `gorm:"type:varchar(1024)"`
	ErrorCode        string    `gorm:"type:varchar(128)"`
	ErrorMessage     string    `gorm:"type:text"`
	DetailJSON       string    `gorm:"type:longtext"`
	CreatedAt        time.Time `gorm:"not null;index"`
	UpdatedAt        time.Time `gorm:"not null"`
	CompletedAt      *time.Time
}

func (EditableFileTask) TableName() string { return "editable_file_tasks" }

// CoordinationLease provides cross-process lease coordination for schedulers.
type CoordinationLease struct {
	LeaseKey  string    `gorm:"primaryKey;type:varchar(128)"`
	HolderID  string    `gorm:"type:varchar(128);not null"`
	ExpiresAt time.Time `gorm:"not null;index"`
	UpdatedAt time.Time `gorm:"not null"`
}

func (CoordinationLease) TableName() string { return "coordination_leases" }

// BackupRun records latest and historical R2 backup execution state.
type BackupRun struct {
	ID         string `gorm:"primaryKey;type:varchar(64)"` // "latest" or run id
	Status     string `gorm:"type:varchar(32);not null"`   // idle|running|success|error
	ObjectKey  string `gorm:"type:varchar(512)"`
	ErrorMsg   string `gorm:"type:text"`
	StartedAt  *time.Time
	FinishedAt *time.Time
	UpdatedAt  time.Time `gorm:"not null"`
}

func (BackupRun) TableName() string { return "backup_runs" }

// RetentionRun records automatic/manual retention cleanup execution state.
type RetentionRun struct {
	ID          string `gorm:"primaryKey;type:varchar(64)"` // "latest"
	Status      string `gorm:"type:varchar(32);not null"`
	SummaryJSON string `gorm:"type:longtext"`
	StartedAt   *time.Time
	FinishedAt  *time.Time
	UpdatedAt   time.Time `gorm:"not null"`
}

func (RetentionRun) TableName() string { return "retention_runs" }

// AllModels returns every GORM model registered in the Application Database.
func AllModels() []any {
	return []any{
		&SchemaMigration{},
		&UpstreamAccount{},
		&UserKey{},
		&AccountGroup{},
		&SystemSetting{},
		&ProxyGroup{},
		&ProxyDefault{},
		&CallRecord{},
		&CallRecordSequence{},
		&DashboardMetricState{},
		&DashboardMetricHourly{},
		&DashboardMetricModelHourly{},
		&PromptSource{},
		&PromptLibrarySnapshot{},
		&RemoteImportConfig{},
		&EditableFileTask{},
		&CoordinationLease{},
		&BackupRun{},
		&RetentionRun{},
	}
}
