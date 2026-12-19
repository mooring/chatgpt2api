package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	mysqldrv "github.com/go-sql-driver/mysql"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type Dialect string

const (
	DialectSQLite   Dialect = "sqlite"
	DialectPostgres Dialect = "postgres"
	DialectMySQL    Dialect = "mysql"
)

const (
	schemaMigrationV1    = "20261207_go_initial_schema_v1"
	pgAdvisoryLockID     = int64(721935180246)
	mysqlMigrationLockID = "chatgpt2api_schema_migration_lock"
)

var schemaMutex sync.Mutex

// Database wraps the shared Application Database GORM handle and dialect metadata.
type Database struct {
	GORM    *gorm.DB
	SQLDB   *sql.DB
	Dialect Dialect
	RawURL  string
	// SQLitePath is populated only when Dialect == DialectSQLite and not :memory:.
	SQLitePath string
}

// ParseDialect determines which supported backend a DATABASE_URL selects.
func ParseDialect(rawURL string) (Dialect, error) {
	trimmed := strings.TrimSpace(rawURL)
	lower := strings.ToLower(trimmed)
	switch {
	case strings.HasPrefix(lower, "sqlite://"), strings.HasPrefix(lower, "sqlite3://"):
		return DialectSQLite, nil
	case strings.HasPrefix(lower, "postgres://"), strings.HasPrefix(lower, "postgresql://"):
		return DialectPostgres, nil
	case strings.HasPrefix(lower, "mysql://"), strings.HasPrefix(lower, "mysql2://"):
		return DialectMySQL, nil
	default:
		return "", fmt.Errorf("unsupported DATABASE_URL scheme (expected sqlite://, postgresql://, or mysql://): %q", DisplayURL(trimmed))
	}
}

// DisplayURL returns a password-redacted database URL safe for logs and UI views.
func DisplayURL(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "invalid-database-url"
	}
	if u.User != nil {
		if _, hasPass := u.User.Password(); hasPass {
			u.User = url.UserPassword(u.User.Username(), "***")
		}
	}
	return u.String()
}

// NormalizeSQLiteDSN extracts the filesystem path (or :memory:) and builds a
// mattn/go-sqlite3 DSN with foreign keys, WAL, and busy timeout configured.
func NormalizeSQLiteDSN(rawURL string) (dsn string, filePath string, err error) {
	trimmed := strings.TrimSpace(rawURL)
	rest := trimmed
	switch {
	case strings.HasPrefix(strings.ToLower(rest), "sqlite3://"):
		rest = rest[len("sqlite3://"):]
	case strings.HasPrefix(strings.ToLower(rest), "sqlite://"):
		rest = rest[len("sqlite://"):]
	default:
		return "", "", fmt.Errorf("invalid sqlite URL: %q", rawURL)
	}

	var existingQuery url.Values
	if idx := strings.IndexByte(rest, '?'); idx >= 0 {
		q, qErr := url.ParseQuery(rest[idx+1:])
		if qErr != nil {
			return "", "", fmt.Errorf("parse sqlite query: %w", qErr)
		}
		existingQuery = q
		rest = rest[:idx]
	} else {
		existingQuery = url.Values{}
	}

	if rest == "" || rest == ":memory:" || rest == "/:memory:" {
		return "file::memory:?cache=shared&_foreign_keys=on&_busy_timeout=30000", "", nil
	}

	// sqlite:///relative/path -> relative/path, sqlite:////abs/path -> /abs/path
	if strings.HasPrefix(rest, "/") {
		rest = rest[1:]
	}
	if rest == "" {
		return "", "", errors.New("sqlite database path must not be empty")
	}
	filePath = filepath.FromSlash(rest)

	if existingQuery.Get("_foreign_keys") == "" {
		existingQuery.Set("_foreign_keys", "on")
	}
	if existingQuery.Get("_busy_timeout") == "" {
		existingQuery.Set("_busy_timeout", "30000")
	}
	if existingQuery.Get("_journal_mode") == "" {
		existingQuery.Set("_journal_mode", "WAL")
	}
	if existingQuery.Get("_synchronous") == "" {
		existingQuery.Set("_synchronous", "NORMAL")
	}
	return fmt.Sprintf("file:%s?%s", filepath.ToSlash(filePath), existingQuery.Encode()), filePath, nil
}

// NormalizePostgresDSN normalizes postgres:// and postgresql:// URIs for pgx.
func NormalizePostgresDSN(rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if strings.HasPrefix(strings.ToLower(trimmed), "postgres://") {
		trimmed = "postgresql://" + trimmed[len("postgres://"):]
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid postgresql DATABASE_URL: %q", DisplayURL(rawURL))
	}
	return trimmed, nil
}

// NormalizeMySQLDSN converts either standard URI mysql://user:pass@host:3306/db
// or go-sql-driver format mysql://user:pass@tcp(host:3306)/db into a valid
// go-sql-driver/mysql DSN with utf8mb4 and parseTime=True.
func NormalizeMySQLDSN(rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	rest := trimmed
	switch {
	case strings.HasPrefix(strings.ToLower(rest), "mysql2://"):
		rest = rest[len("mysql2://"):]
	case strings.HasPrefix(strings.ToLower(rest), "mysql://"):
		rest = rest[len("mysql://"):]
	default:
		return "", fmt.Errorf("invalid mysql DATABASE_URL: %q", DisplayURL(rawURL))
	}

	var cfg *mysqldrv.Config
	if strings.Contains(rest, "@tcp(") || strings.Contains(rest, "@unix(") {
		parsed, err := mysqldrv.ParseDSN(rest)
		if err != nil {
			return "", fmt.Errorf("parse mysql DSN: %w", err)
		}
		cfg = parsed
	} else {
		u, err := url.Parse("mysql://" + rest)
		if err != nil || u.Host == "" {
			return "", fmt.Errorf("invalid mysql DATABASE_URL: %q", DisplayURL(rawURL))
		}
		dbName := strings.TrimPrefix(u.Path, "/")
		if dbName == "" {
			return "", errors.New("mysql DATABASE_URL must include a database name")
		}
		host := u.Host
		if !strings.Contains(host, ":") {
			host += ":3306"
		}
		cfg = mysqldrv.NewConfig()
		if u.User != nil {
			cfg.User = u.User.Username()
			cfg.Passwd, _ = u.User.Password()
		}
		cfg.Net = "tcp"
		cfg.Addr = host
		cfg.DBName = dbName
		cfg.Params = make(map[string]string)
		for k, vals := range u.Query() {
			if len(vals) == 0 {
				continue
			}
			v := vals[0]
			switch strings.ToLower(k) {
			case "parsetime":
				cfg.ParseTime = strings.EqualFold(v, "true") || v == "1"
			case "loc":
				if loc, lErr := time.LoadLocation(v); lErr == nil {
					cfg.Loc = loc
				}
			case "tls":
				cfg.TLSConfig = v
			default:
				cfg.Params[k] = v
			}
		}
	}

	cfg.ParseTime = true
	if cfg.Loc == nil {
		cfg.Loc = time.UTC
	}
	if cfg.Params == nil {
		cfg.Params = make(map[string]string)
	}
	if cfg.Params["charset"] == "" {
		cfg.Params["charset"] = "utf8mb4"
	}
	if cfg.Params["collation"] == "" {
		cfg.Params["collation"] = "utf8mb4_unicode_ci"
	}
	return cfg.FormatDSN(), nil
}

// Open connects to the configured SQLite3, PostgreSQL, or MySQL database,
// configures pooling, and runs serialized schema initialization & migrations.
func Open(rawURL string) (*Database, error) {
	dialect, err := ParseDialect(rawURL)
	if err != nil {
		return nil, err
	}

	var (
		dialector  gorm.Dialector
		sqlitePath string
	)
	switch dialect {
	case DialectSQLite:
		dsn, filePath, err := NormalizeSQLiteDSN(rawURL)
		if err != nil {
			return nil, err
		}
		if filePath != "" {
			if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
				return nil, fmt.Errorf("create sqlite parent directory: %w", err)
			}
		}
		sqlitePath = filePath
		dialector = sqlite.Open(dsn)
	case DialectPostgres:
		dsn, err := NormalizePostgresDSN(rawURL)
		if err != nil {
			return nil, err
		}
		dialector = postgres.Open(dsn)
	case DialectMySQL:
		dsn, err := NormalizeMySQLDSN(rawURL)
		if err != nil {
			return nil, err
		}
		dialector = mysql.Open(dsn)
	}

	gormCfg := &gorm.Config{
		Logger:                 logger.Default.LogMode(logger.Silent),
		PrepareStmt:            false,
		SkipDefaultTransaction: false,
	}
	gdb, err := gorm.Open(dialector, gormCfg)
	if err != nil {
		return nil, fmt.Errorf("open %s database (%s): %w", dialect, DisplayURL(rawURL), err)
	}

	sqlDB, err := gdb.DB()
	if err != nil {
		return nil, fmt.Errorf("acquire sql.DB handle: %w", err)
	}

	switch dialect {
	case DialectSQLite:
		// SQLite allows one writer at a time; bounded pool prevents busy lock storms.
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
				return nil, fmt.Errorf("configure sqlite (%s): %w", pragma, err)
			}
		}
	case DialectPostgres, DialectMySQL:
		sqlDB.SetMaxOpenConns(25)
		sqlDB.SetMaxIdleConns(10)
		sqlDB.SetConnMaxLifetime(time.Hour)
		sqlDB.SetConnMaxIdleTime(15 * time.Minute)
	}

	db := &Database{
		GORM:       gdb,
		SQLDB:      sqlDB,
		Dialect:    dialect,
		RawURL:     rawURL,
		SQLitePath: sqlitePath,
	}
	if err := db.Migrate(context.Background()); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	return db, nil
}

// Migrate creates and upgrades all Application Database tables under a
// cross-process serialized lock per database dialect.
func (d *Database) Migrate(ctx context.Context) error {
	schemaMutex.Lock()
	defer schemaMutex.Unlock()

	if d.Dialect == DialectMySQL {
		var gotLock sql.NullInt64
		if err := d.GORM.WithContext(ctx).Raw("SELECT GET_LOCK(?, 30)", mysqlMigrationLockID).Scan(&gotLock).Error; err != nil {
			return fmt.Errorf("acquire mysql migration lock: %w", err)
		}
		if !gotLock.Valid || gotLock.Int64 != 1 {
			return errors.New("timed out acquiring mysql migration lock")
		}
		defer func() {
			_ = d.GORM.WithContext(context.Background()).Exec("SELECT RELEASE_LOCK(?)", mysqlMigrationLockID).Error
		}()
		return d.applyMigrations(d.GORM.WithContext(ctx))
	}

	return d.GORM.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if d.Dialect == DialectPostgres {
			if err := tx.Exec("SELECT pg_advisory_xact_lock(?)", pgAdvisoryLockID).Error; err != nil {
				return fmt.Errorf("acquire postgres migration lock: %w", err)
			}
		}
		return d.applyMigrations(tx)
	})
}

func (d *Database) applyMigrations(tx *gorm.DB) error {
	if err := tx.AutoMigrate(AllModels()...); err != nil {
		return fmt.Errorf("auto-migrate application schema: %w", err)
	}

	var existing SchemaMigration
	err := tx.Where("migration_id = ?", schemaMigrationV1).First(&existing).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		rec := SchemaMigration{
			MigrationID: schemaMigrationV1,
			AppliedAt:   time.Now().UTC(),
		}
		if err := tx.Create(&rec).Error; err != nil {
			return fmt.Errorf("record migration %s: %w", schemaMigrationV1, err)
		}
	} else if err != nil {
		return fmt.Errorf("query schema_migrations: %w", err)
	}

	// Ensure singleton rows exist for call_record_sequences and proxy_defaults.
	var seq CallRecordSequence
	if err := tx.Where("id = ?", "default").First(&seq).Error; errors.Is(err, gorm.ErrRecordNotFound) {
		if err := tx.Create(&CallRecordSequence{ID: "default", Generation: 1, UpdatedAt: time.Now().UTC()}).Error; err != nil {
			return fmt.Errorf("init call_record_sequences: %w", err)
		}
	}
	var proxyDef ProxyDefault
	if err := tx.Where("id = ?", "default").First(&proxyDef).Error; errors.Is(err, gorm.ErrRecordNotFound) {
		if err := tx.Create(&ProxyDefault{ID: "default", Mode: "direct", UpdatedAt: time.Now().UTC()}).Error; err != nil {
			return fmt.Errorf("init proxy_defaults: %w", err)
		}
	}
	return nil
}

// Ping verifies database connectivity.
func (d *Database) Ping(ctx context.Context) error {
	return d.SQLDB.PingContext(ctx)
}

// Close closes the underlying connection pool.
func (d *Database) Close() error {
	if d == nil || d.SQLDB == nil {
		return nil
	}
	return d.SQLDB.Close()
}
