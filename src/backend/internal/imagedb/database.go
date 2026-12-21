package imagedb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"

	"chatgpt2api/internal/database"
)

const (
	fileName                  = "image_data.db"
	legacyImageStorageMetaKey = "legacy_image_storage_json_imported"
	legacyImageTasksMetaKey   = "legacy_image_tasks_json_imported"
	neverExpireBackfillKey    = "never_expire_backfill_v1"
)

// Database is the dedicated SQLite image database physically separate from
// the configured Application Database.
type Database struct {
	GORM  *gorm.DB
	SQLDB *sql.DB
	Path  string
}

// ImageAsset is the gallery catalog row for one saved Image Asset.
type ImageAsset struct {
	Path           string `gorm:"column:path;primaryKey;type:text"`
	ID             string `gorm:"column:id;type:text;not null"`
	Filename       string `gorm:"column:filename;type:text;not null"`
	SizeBytes      int64  `gorm:"column:size_bytes;not null"`
	CreatedAt      string `gorm:"column:created_at;type:text;not null"`
	Date           string `gorm:"column:date;type:text;not null"`
	MimeType       string `gorm:"column:mime_type;type:text;not null"`
	Width          *int   `gorm:"column:width"`
	Height         *int   `gorm:"column:height"`
	Local          bool   `gorm:"column:local;not null"`
	WebDAV         bool   `gorm:"column:webdav;not null"`
	SHA256         string `gorm:"column:sha256;type:text"`
	GenBoxPushJSON string `gorm:"column:genbox_push_json;type:text"`
	NeverExpire    bool   `gorm:"column:never_expire;not null;default:false"`
	// Prompt is the generation prompt for gallery display/search. Nullable:
	// AutoMigrate adds the column to existing databases and rows saved before
	// prompt persistence (or via import) keep an empty prompt.
	Prompt string `gorm:"column:prompt;type:text"`
}

func (ImageAsset) TableName() string { return "image_assets" }

// ImageTag stores the ordered tags associated with one gallery path.
type ImageTag struct {
	Path     string `gorm:"column:path;primaryKey;type:text"`
	TagsJSON string `gorm:"column:tags_json;type:text;not null"`
}

func (ImageTag) TableName() string { return "image_tags" }

// ImageTask stores the durable projection of an asynchronous Studio Image Task.
type ImageTask struct {
	ID              string `gorm:"column:id;primaryKey;type:text"`
	Status          string `gorm:"column:status;type:text;not null"`
	Terminal        bool   `gorm:"column:terminal;not null"`
	Mode            string `gorm:"column:mode;type:text;not null"`
	Model           string `gorm:"column:model;type:text;not null"`
	Size            string `gorm:"column:size;type:text;not null"`
	Quality         string `gorm:"column:quality;type:text;not null"`
	StageCode       string `gorm:"column:stage_code;type:text;not null"`
	StageLabel      string `gorm:"column:stage_label;type:text;not null"`
	CreatedAt       string `gorm:"column:created_at;type:text;not null;index"`
	UpdatedAt       string `gorm:"column:updated_at;type:text;not null"`
	RequestedCount  int    `gorm:"column:requested_count;not null"`
	SucceededCount  int    `gorm:"column:succeeded_count;not null"`
	FailedCount     int    `gorm:"column:failed_count;not null"`
	PendingCount    int    `gorm:"column:pending_count;not null"`
	DurationMs      *int64 `gorm:"column:duration_ms"`
	ElapsedMs       *int64 `gorm:"column:elapsed_ms"`
	ErrorCode       string `gorm:"column:error_code;type:text"`
	PublicError     string `gorm:"column:public_error;type:text"`
	ResultsJSON     string `gorm:"column:results_json;type:text;not null"`
	ActionsJSON     string `gorm:"column:actions_json;type:text;not null"`
	OwnerID         string `gorm:"column:owner_id;type:text;not null"`
	Prompt          string `gorm:"column:prompt;type:text;not null"`
	OutputFormat    string `gorm:"column:output_format;type:text;not null"`
	FrameCount      int    `gorm:"column:frame_count;not null"`
	FrameDurationMs int    `gorm:"column:frame_duration_ms;not null"`
	AccountID       uint64 `gorm:"column:account_id;not null"`
	ConversationID  string `gorm:"column:conversation_id;type:text;not null"`
	// ReferenceImgsJSON stores reference images as /api/uploads/<name>
	// URLs (legacy rows may hold base64) so a restarted server can resume
	// polling or re-run the task without embedding image bytes.
	ReferenceImgsJSON string `gorm:"column:reference_imgs_json;type:text;not null"`
}

func (ImageTask) TableName() string { return "image_tasks" }

// Meta stores one-time migration landmarks independently from domain rows.
type Meta struct {
	Key   string `gorm:"column:key;primaryKey;type:text"`
	Value string `gorm:"column:value;type:text;not null"`
}

func (Meta) TableName() string { return "image_db_meta" }

func allModels() []any {
	return []any{
		&ImageAsset{},
		&ImageTag{},
		&ImageTask{},
		&Meta{},
	}
}

// Open opens or creates <DATA_DIR>/image_data.db, applies its schema, and
// imports legacy image JSON files once into a new empty database.
func Open(dataDir string) (*Database, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create image database directory: %w", err)
	}
	dbPath := filepath.Join(dataDir, fileName)
	dsn, _, err := database.NormalizeSQLiteDSN("sqlite:///" + filepath.ToSlash(dbPath))
	if err != nil {
		return nil, err
	}
	gdb, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return nil, fmt.Errorf("open image database: %w", err)
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		return nil, fmt.Errorf("acquire image database handle: %w", err)
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	sqlDB.SetConnMaxLifetime(0)
	for _, pragma := range []string{
		"PRAGMA foreign_keys = ON",
		"PRAGMA busy_timeout = 30000",
		"PRAGMA journal_mode = WAL",
		"PRAGMA synchronous = NORMAL",
	} {
		if _, err := sqlDB.Exec(pragma); err != nil {
			_ = sqlDB.Close()
			return nil, fmt.Errorf("configure image database (%s): %w", pragma, err)
		}
	}
	if err := gdb.AutoMigrate(allModels()...); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("migrate image database: %w", err)
	}
	d := &Database{GORM: gdb, SQLDB: sqlDB, Path: dbPath}
	if err := d.importLegacyJSON(dataDir); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	if err := d.backfillNeverExpire(); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	return d, nil
}

// Close closes the dedicated image database connection pool.
func (d *Database) Close() error {
	if d == nil || d.SQLDB == nil {
		return nil
	}
	return d.SQLDB.Close()
}

// Snapshot writes a consistent SQLite copy of the image database. When
// includeTasks is false, persisted image task rows are omitted while image
// assets and tags remain present.
func (d *Database) Snapshot(ctx context.Context, destPath string, includeTasks bool) error {
	if d == nil || d.SQLDB == nil {
		return errors.New("image database is not open")
	}
	_ = os.Remove(destPath)
	quoted := strings.ReplaceAll(destPath, "'", "''")
	if _, err := d.SQLDB.ExecContext(ctx, fmt.Sprintf("VACUUM INTO '%s'", quoted)); err != nil {
		return fmt.Errorf("image sqlite snapshot failed: %w", err)
	}
	if includeTasks {
		return nil
	}
	snap, err := sql.Open("sqlite3", "file:"+filepath.ToSlash(destPath)+"?_busy_timeout=30000")
	if err != nil {
		return fmt.Errorf("open image snapshot for task omission: %w", err)
	}
	defer snap.Close()
	if _, err := snap.ExecContext(ctx, "DELETE FROM image_tasks"); err != nil {
		return fmt.Errorf("omit image tasks from snapshot: %w", err)
	}
	return nil
}

func hasMeta(db *gorm.DB, key string) (bool, error) {
	var row Meta
	err := db.Where("key = ?", key).First(&row).Error
	if err == nil {
		return true, nil
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	return false, err
}

func markMeta(tx *gorm.DB, key string) error {
	return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&Meta{Key: key, Value: time.Now().UTC().Format(time.RFC3339)}).Error
}

type legacyGenBoxPushState struct {
	Status    string `json:"status"`
	Label     string `json:"label"`
	SHA256    string `json:"sha256"`
	UpdatedAt string `json:"updated_at"`
}

type legacyIndexEntry struct {
	ID          string                 `json:"id"`
	Path        string                 `json:"path"`
	Filename    string                 `json:"filename"`
	SizeBytes   int64                  `json:"size_bytes"`
	CreatedAt   string                 `json:"created_at"`
	Date        string                 `json:"date"`
	MimeType    string                 `json:"mime_type"`
	Width       *int                   `json:"width,omitempty"`
	Height      *int                   `json:"height,omitempty"`
	Local       bool                   `json:"local"`
	WebDAV      bool                   `json:"webdav"`
	SHA256      string                 `json:"sha256,omitempty"`
	GenBoxPush  *legacyGenBoxPushState `json:"genbox_push,omitempty"`
	NeverExpire bool                   `json:"never_expire,omitempty"`
}

func readLegacyJSON(path string, target any) (bool, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read legacy image JSON %s: %w", filepath.Base(path), err)
	}
	if err := json.Unmarshal(raw, target); err != nil {
		return false, fmt.Errorf("parse legacy image JSON %s: %w", filepath.Base(path), err)
	}
	return true, nil
}

// backfillNeverExpire marks every existing Image Asset as never-expire exactly
// once. The meta landmark keeps a later explicit unmark (gallery toggle) from
// being reverted on restart.
func (d *Database) backfillNeverExpire() error {
	done, err := hasMeta(d.GORM, neverExpireBackfillKey)
	if err != nil {
		return fmt.Errorf("read image database metadata: %w", err)
	}
	if done {
		return nil
	}
	return d.GORM.Transaction(func(tx *gorm.DB) error {
		if ok, err := hasMeta(tx, neverExpireBackfillKey); err != nil || ok {
			return err
		}
		if err := tx.Model(&ImageAsset{}).Where("never_expire = ?", false).
			UpdateColumn("never_expire", true).Error; err != nil {
			return fmt.Errorf("backfill never-expire image assets: %w", err)
		}
		return markMeta(tx, neverExpireBackfillKey)
	})
}

func (d *Database) importLegacyJSON(dataDir string) error {
	if err := d.importLegacyImageStorage(dataDir); err != nil {
		return err
	}
	return d.importLegacyImageTasks(dataDir)
}

func (d *Database) importLegacyImageStorage(dataDir string) error {
	done, err := hasMeta(d.GORM, legacyImageStorageMetaKey)
	if err != nil {
		return fmt.Errorf("read image database metadata: %w", err)
	}
	if done {
		return nil
	}

	var assetCount, tagCount int64
	if err := d.GORM.Model(&ImageAsset{}).Count(&assetCount).Error; err != nil {
		return fmt.Errorf("count image assets: %w", err)
	}
	if err := d.GORM.Model(&ImageTag{}).Count(&tagCount).Error; err != nil {
		return fmt.Errorf("count image tags: %w", err)
	}

	if assetCount > 0 || tagCount > 0 {
		return d.GORM.Transaction(func(tx *gorm.DB) error {
			if ok, err := hasMeta(tx, legacyImageStorageMetaKey); err != nil || ok {
				return err
			}
			return markMeta(tx, legacyImageStorageMetaKey)
		})
	}

	var entries map[string]legacyIndexEntry
	if _, err := readLegacyJSON(filepath.Join(dataDir, "image_index.json"), &entries); err != nil {
		return err
	}
	var tags map[string][]string
	if _, err := readLegacyJSON(filepath.Join(dataDir, "image_tags.json"), &tags); err != nil {
		return err
	}

	return d.GORM.Transaction(func(tx *gorm.DB) error {
		if ok, err := hasMeta(tx, legacyImageStorageMetaKey); err != nil || ok {
			return err
		}
		for pathKey, entry := range entries {
			pathValue := entry.Path
			if pathValue == "" {
				pathValue = pathKey
			}
			pushJSON := ""
			if entry.GenBoxPush != nil {
				raw, err := json.Marshal(entry.GenBoxPush)
				if err != nil {
					return err
				}
				pushJSON = string(raw)
			}
			row := ImageAsset{
				Path:           pathValue,
				ID:             entry.ID,
				Filename:       entry.Filename,
				SizeBytes:      entry.SizeBytes,
				CreatedAt:      entry.CreatedAt,
				Date:           entry.Date,
				MimeType:       entry.MimeType,
				Width:          entry.Width,
				Height:         entry.Height,
				Local:          entry.Local,
				WebDAV:         entry.WebDAV,
				SHA256:         entry.SHA256,
				GenBoxPushJSON: pushJSON,
				NeverExpire:    entry.NeverExpire,
			}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
				return fmt.Errorf("import legacy image asset %s: %w", pathValue, err)
			}
		}
		for pathValue, list := range tags {
			normalized := list
			if normalized == nil {
				normalized = []string{}
			}
			raw, err := json.Marshal(normalized)
			if err != nil {
				return err
			}
			row := ImageTag{Path: pathValue, TagsJSON: string(raw)}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
				return fmt.Errorf("import legacy image tags %s: %w", pathValue, err)
			}
		}
		return markMeta(tx, legacyImageStorageMetaKey)
	})
}

type legacyImageTask struct {
	ID             string          `json:"id"`
	Status         string          `json:"status"`
	Terminal       bool            `json:"terminal"`
	Mode           string          `json:"mode"`
	Model          string          `json:"model"`
	Size           string          `json:"size"`
	Quality        string          `json:"quality"`
	StageCode      string          `json:"stage_code"`
	StageLabel     string          `json:"stage_label"`
	CreatedAt      string          `json:"created_at"`
	UpdatedAt      string          `json:"updated_at"`
	RequestedCount int             `json:"requested_count"`
	SucceededCount int             `json:"succeeded_count"`
	FailedCount    int             `json:"failed_count"`
	PendingCount   int             `json:"pending_count"`
	DurationMs     *int64          `json:"duration_ms"`
	ElapsedMs      *int64          `json:"elapsed_ms"`
	ErrorCode      string          `json:"error_code"`
	PublicError    string          `json:"public_error"`
	Results        json.RawMessage `json:"results"`
	Actions        json.RawMessage `json:"actions"`
}

func (d *Database) importLegacyImageTasks(dataDir string) error {
	done, err := hasMeta(d.GORM, legacyImageTasksMetaKey)
	if err != nil {
		return fmt.Errorf("read image database metadata: %w", err)
	}
	if done {
		return nil
	}

	var taskCount int64
	if err := d.GORM.Model(&ImageTask{}).Count(&taskCount).Error; err != nil {
		return fmt.Errorf("count image tasks: %w", err)
	}
	if taskCount > 0 {
		return d.GORM.Transaction(func(tx *gorm.DB) error {
			if ok, err := hasMeta(tx, legacyImageTasksMetaKey); err != nil || ok {
				return err
			}
			return markMeta(tx, legacyImageTasksMetaKey)
		})
	}

	var list []legacyImageTask
	if _, err := readLegacyJSON(filepath.Join(dataDir, "image_tasks.json"), &list); err != nil {
		return err
	}

	return d.GORM.Transaction(func(tx *gorm.DB) error {
		if ok, err := hasMeta(tx, legacyImageTasksMetaKey); err != nil || ok {
			return err
		}
		for _, task := range list {
			resultsJSON := "[]"
			if len(task.Results) > 0 && string(task.Results) != "null" {
				resultsJSON = string(task.Results)
			}
			actionsJSON := "{}"
			if len(task.Actions) > 0 && string(task.Actions) != "null" {
				actionsJSON = string(task.Actions)
			}
			row := ImageTask{
				ID:             task.ID,
				Status:         task.Status,
				Terminal:       task.Terminal,
				Mode:           task.Mode,
				Model:          task.Model,
				Size:           task.Size,
				Quality:        task.Quality,
				StageCode:      task.StageCode,
				StageLabel:     task.StageLabel,
				CreatedAt:      task.CreatedAt,
				UpdatedAt:      task.UpdatedAt,
				RequestedCount: task.RequestedCount,
				SucceededCount: task.SucceededCount,
				FailedCount:    task.FailedCount,
				PendingCount:   task.PendingCount,
				DurationMs:     task.DurationMs,
				ElapsedMs:      task.ElapsedMs,
				ErrorCode:      task.ErrorCode,
				PublicError:    task.PublicError,
				ResultsJSON:    resultsJSON,
				ActionsJSON:    actionsJSON,
			}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
				return fmt.Errorf("import legacy image task %s: %w", task.ID, err)
			}
		}
		return markMeta(tx, legacyImageTasksMetaKey)
	})
}
