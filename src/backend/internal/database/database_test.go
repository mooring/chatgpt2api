package database

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDialectParsingAndRedaction(t *testing.T) {
	cases := []struct {
		url     string
		dialect Dialect
	}{
		{"sqlite:///tmp/test.db", DialectSQLite},
		{"sqlite3:///tmp/test.db", DialectSQLite},
		{"postgres://u:secret@localhost:5432/app", DialectPostgres},
		{"postgresql://u:secret@localhost:5432/app", DialectPostgres},
		{"mysql://u:secret@localhost:3306/app", DialectMySQL},
	}
	for _, tc := range cases {
		d, err := ParseDialect(tc.url)
		if err != nil {
			t.Fatalf("ParseDialect(%q) error: %v", tc.url, err)
		}
		if d != tc.dialect {
			t.Fatalf("ParseDialect(%q) = %q, want %q", tc.url, d, tc.dialect)
		}
		redacted := DisplayURL(tc.url)
		if strings.Contains(redacted, "secret") {
			t.Fatalf("DisplayURL leaked password: %q", redacted)
		}
	}

	if _, err := ParseDialect("mongodb://localhost/test"); err == nil {
		t.Fatal("expected error for unsupported scheme")
	}
}

func TestMySQLDSNNormalization(t *testing.T) {
	dsn, err := NormalizeMySQLDSN("mysql://root:p@ss@127.0.0.1:3307/chatgpt2api")
	if err == nil && dsn == "" {
		t.Fatal("expected non-empty DSN")
	}
	dsn, err = NormalizeMySQLDSN("mysql://root:pass123@127.0.0.1:3307/chatgpt2api")
	if err != nil {
		t.Fatalf("NormalizeMySQLDSN failed: %v", err)
	}
	if !strings.Contains(dsn, "tcp(127.0.0.1:3307)/chatgpt2api") {
		t.Fatalf("unexpected mysql DSN: %s", dsn)
	}
	if !strings.Contains(dsn, "parseTime=true") || !strings.Contains(dsn, "charset=utf8mb4") {
		t.Fatalf("missing utf8mb4/parseTime in mysql DSN: %s", dsn)
	}

	dsn2, err := NormalizeMySQLDSN("mysql://user:pw@tcp(db.internal:3306)/appdb?timeout=5s")
	if err != nil {
		t.Fatalf("NormalizeMySQLDSN native failed: %v", err)
	}
	if !strings.Contains(dsn2, "tcp(db.internal:3306)/appdb") || !strings.Contains(dsn2, "parseTime=true") {
		t.Fatalf("unexpected native mysql DSN: %s", dsn2)
	}
}

func TestPostgresDSNNormalization(t *testing.T) {
	dsn, err := NormalizePostgresDSN("postgres://user:pass@127.0.0.1:5432/chatgpt2api?sslmode=disable")
	if err != nil {
		t.Fatalf("NormalizePostgresDSN failed: %v", err)
	}
	if !strings.HasPrefix(dsn, "postgresql://") {
		t.Fatalf("expected postgresql:// prefix, got %s", dsn)
	}
}

func TestSQLiteOpenMigrateAndCRUD(t *testing.T) {
	dir := t.TempDir()
	dbFile := filepath.Join(dir, "test.db")
	dbURL := "sqlite:///" + filepath.ToSlash(dbFile)

	db, err := Open(dbURL)
	if err != nil {
		t.Fatalf("Open sqlite failed: %v", err)
	}
	defer db.Close()

	if err := db.Ping(context.Background()); err != nil {
		t.Fatalf("Ping failed: %v", err)
	}

	// Verify WAL mode and foreign_keys PRAGMA
	var journalMode string
	if err := db.SQLDB.QueryRow("PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Fatalf("expected WAL journal mode, got %q", journalMode)
	}
	var fk int
	if err := db.SQLDB.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil {
		t.Fatal(err)
	}
	if fk != 1 {
		t.Fatalf("expected foreign_keys=1, got %d", fk)
	}

	// Verify idempotent re-migration
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("re-migrate failed: %v", err)
	}

	// Verify CRUD on UpstreamAccount & singleton rows
	acc := UpstreamAccount{
		Email:           "alice@example.com",
		AccessToken:     "tok-123",
		AccessTokenHash: "hash-123",
		Enabled:         true,
		Status:          "active",
		MemoryState:     "unknown",
		CreatedAt:       time.Now().UTC(),
		UpdatedAt:       time.Now().UTC(),
	}
	if err := db.GORM.Create(&acc).Error; err != nil {
		t.Fatalf("create account failed: %v", err)
	}
	var fetched UpstreamAccount
	if err := db.GORM.First(&fetched, acc.ID).Error; err != nil {
		t.Fatalf("fetch account failed: %v", err)
	}
	if fetched.Email != "alice@example.com" {
		t.Fatalf("unexpected email: %q", fetched.Email)
	}

	var def ProxyDefault
	if err := db.GORM.First(&def, "id = ?", "default").Error; err != nil {
		t.Fatalf("expected default proxy row: %v", err)
	}
	if def.Mode != "direct" {
		t.Fatalf("expected direct default proxy mode, got %q", def.Mode)
	}

	// Verify cross-process coordination lease exclusivity & renewal
	if !db.TryAcquireLease("scheduler:test", "node-a", 30*time.Second) {
		t.Fatal("expected node-a to acquire fresh lease")
	}
	if db.TryAcquireLease("scheduler:test", "node-b", 30*time.Second) {
		t.Fatal("expected node-b to be rejected while node-a holds active lease")
	}
	if !db.TryAcquireLease("scheduler:test", "node-a", 30*time.Second) {
		t.Fatal("expected node-a to renew its own lease")
	}
}
