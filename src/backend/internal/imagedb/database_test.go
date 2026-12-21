package imagedb

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// Existing image_data.db files predate the prompt column; AutoMigrate must add
// it in place and leave existing rows with an empty prompt.
func TestOpenAddsPromptColumnToExistingImageAssets(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, fileName)
	raw, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TABLE image_assets (
		path text PRIMARY KEY, id text NOT NULL, filename text NOT NULL,
		size_bytes integer NOT NULL, created_at text NOT NULL, date text NOT NULL,
		mime_type text NOT NULL, width integer, height integer,
		local numeric NOT NULL, webdav numeric NOT NULL, sha256 text,
		genbox_push_json text, never_expire numeric NOT NULL DEFAULT false)`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO image_assets
		(path,id,filename,size_bytes,created_at,date,mime_type,local,webdav,never_expire)
		VALUES ('2026-12-01/old.png','old1','old.png',10,'2026-12-01T00:00:00Z','2026-12-01','image/png',1,0,1)`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := Open(dir)
	if err != nil {
		t.Fatalf("open existing image db: %v", err)
	}
	defer db.Close()
	if !db.GORM.Migrator().HasColumn(&ImageAsset{}, "prompt") {
		t.Fatal("expected AutoMigrate to add prompt column")
	}
	var row ImageAsset
	if err := db.GORM.Where("path = ?", "2026-12-01/old.png").First(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Prompt != "" {
		t.Fatalf("existing row prompt must be empty, got %q", row.Prompt)
	}
}
