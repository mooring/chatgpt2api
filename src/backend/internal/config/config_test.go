package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadFromExplicitEnvFile(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, "custom.env")
	dataDir := filepath.Join(dir, "mydata")
	content := "CHATGPT2API_HOST=127.0.0.1\nCHATGPT2API_PORT=8088\nCHATGPT2API_AUTH_KEY=super-secret-key\nDATA_DIR=" + dataDir + "\nCHATGPT2API_LOG_LEVEL=debug\n"
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, k := range []string{"CHATGPT2API_HOST", "CHATGPT2API_PORT", "CHATGPT2API_AUTH_KEY", "DATA_DIR", "CHATGPT2API_LOG_LEVEL", "DATABASE_URL", "CHATGPT2API_WEB_DIR"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}

	cfg, err := Load(envPath, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.Host != "127.0.0.1" || cfg.Port != 8088 {
		t.Fatalf("unexpected listen addr: %s", cfg.ListenAddr())
	}
	if cfg.AuthKey != "super-secret-key" {
		t.Fatalf("unexpected auth key: %s", cfg.AuthKey)
	}
	if cfg.DataDir != dataDir {
		t.Fatalf("unexpected data dir: %s", cfg.DataDir)
	}
	if cfg.LogLevel != "debug" {
		t.Fatalf("unexpected log level: %s", cfg.LogLevel)
	}
	wantDB := "sqlite:///" + filepath.ToSlash(filepath.Join(dataDir, "chatgpt2api.db"))
	if cfg.DatabaseURL != wantDB {
		t.Fatalf("got db url %q, want %q", cfg.DatabaseURL, wantDB)
	}
}

func TestLoadProcessEnvOverridesEnvFile(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	if err := os.WriteFile(envPath, []byte("CHATGPT2API_AUTH_KEY=from-file\nCHATGPT2API_PORT=4000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CHATGPT2API_AUTH_KEY", "from-process")
	t.Setenv("CHATGPT2API_PORT", "5000")
	t.Setenv("DATABASE_URL", "")
	_ = os.Unsetenv("DATABASE_URL")

	cfg, err := Load(envPath, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.AuthKey != "from-process" || cfg.Port != 5000 {
		t.Fatalf("expected process env precedence, got auth=%q port=%d", cfg.AuthKey, cfg.Port)
	}
}

func TestLoadRejectsMissingOrPlaceholderAuthKey(t *testing.T) {
	t.Setenv("CHATGPT2API_AUTH_KEY", "your_secret_key_here")
	if _, err := Load("", ""); err == nil {
		t.Fatal("expected error for placeholder auth key")
	}

	dir := t.TempDir()
	if _, err := Load(filepath.Join(dir, "nonexistent.env"), ""); err == nil {
		t.Fatal("expected error for missing explicit env file")
	}
}
