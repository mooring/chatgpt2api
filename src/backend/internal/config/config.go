package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
)

var (
	Version   = "3.2.11"
	GitCommit = "dev"
	BuildTime = "unknown"
)

var forbiddenAuthPlaceholders = map[string]struct{}{
	"your_secret_key_here": {},
	"change_me":            {},
	"changeme":             {},
	"replace_me":           {},
}

// BootstrapConfig holds ONLY infrastructure-level startup configuration loaded
// from CLI flags, an optional .env file, and process environment variables.
// All business and runtime settings live in the Application Database and are
// configured through the Web UI.
type BootstrapConfig struct {
	Host        string
	Port        int
	AuthKey     string
	DatabaseURL string
	DataDir     string
	LogLevel    string
	WebDir      string
	EnvFile     string
}

func (c *BootstrapConfig) ListenAddr() string {
	return fmt.Sprintf("%s:%d", c.Host, c.Port)
}

// Load reads bootstrap configuration. If envFile is non-empty, it MUST exist and
// be valid; otherwise, if ".env" exists in the current working directory it is
// loaded automatically. Existing process environment variables always take
// precedence over .env values.
func Load(envFile string, webDirOverride string) (*BootstrapConfig, error) {
	resolvedEnv := strings.TrimSpace(envFile)
	if resolvedEnv != "" {
		info, err := os.Stat(resolvedEnv)
		if err != nil {
			return nil, fmt.Errorf("load env file %q: %w", resolvedEnv, err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("env file %q is a directory", resolvedEnv)
		}
		if err := godotenv.Load(resolvedEnv); err != nil {
			return nil, fmt.Errorf("parse env file %q: %w", resolvedEnv, err)
		}
	} else if info, err := os.Stat(".env"); err == nil && !info.IsDir() {
		if err := godotenv.Load(".env"); err != nil {
			return nil, fmt.Errorf("parse default .env: %w", err)
		}
		resolvedEnv = ".env"
	}

	host := strings.TrimSpace(os.Getenv("CHATGPT2API_HOST"))
	if host == "" {
		host = "0.0.0.0"
	}

	port := 3000
	if rawPort := strings.TrimSpace(os.Getenv("CHATGPT2API_PORT")); rawPort != "" {
		parsed, err := strconv.Atoi(rawPort)
		if err != nil || parsed < 1 || parsed > 65535 {
			return nil, fmt.Errorf("invalid CHATGPT2API_PORT %q: must be 1..65535", rawPort)
		}
		port = parsed
	}

	authKey := strings.TrimSpace(os.Getenv("CHATGPT2API_AUTH_KEY"))
	if authKey == "" {
		return nil, errors.New("CHATGPT2API_AUTH_KEY is required (set in environment or .env via --env-file)")
	}
	if _, forbidden := forbiddenAuthPlaceholders[strings.ToLower(authKey)]; forbidden {
		return nil, errors.New("CHATGPT2API_AUTH_KEY must not use an example placeholder value")
	}

	dataDir := strings.TrimSpace(os.Getenv("DATA_DIR"))
	if dataDir == "" {
		dataDir = "./data"
	}
	absDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve DATA_DIR %q: %w", dataDir, err)
	}

	logLevel := strings.ToLower(strings.TrimSpace(os.Getenv("CHATGPT2API_LOG_LEVEL")))
	if logLevel == "" {
		logLevel = "info"
	}
	switch logLevel {
	case "debug", "info", "warning", "error":
	case "warn":
		logLevel = "warning"
	default:
		return nil, fmt.Errorf("invalid CHATGPT2API_LOG_LEVEL %q: must be debug|info|warning|error", logLevel)
	}

	webDir := strings.TrimSpace(webDirOverride)
	if webDir == "" {
		webDir = strings.TrimSpace(os.Getenv("CHATGPT2API_WEB_DIR"))
	}
	if webDir != "" {
		absWebDir, err := filepath.Abs(webDir)
		if err != nil {
			return nil, fmt.Errorf("resolve web dir %q: %w", webDir, err)
		}
		webDir = absWebDir
	}

	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		dbPath := filepath.ToSlash(filepath.Join(absDataDir, "chatgpt2api.db"))
		dbURL = "sqlite:///" + dbPath
	}

	return &BootstrapConfig{
		Host:        host,
		Port:        port,
		AuthKey:     authKey,
		DatabaseURL: dbURL,
		DataDir:     absDataDir,
		LogLevel:    logLevel,
		WebDir:      webDir,
		EnvFile:     resolvedEnv,
	}, nil
}
