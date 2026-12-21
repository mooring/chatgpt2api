package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/pbkdf2"
	"gorm.io/gorm"

	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/settings"
	"chatgpt2api/internal/imagedb"
)

type Service struct {
	db          *database.Database
	imageDB     *imagedb.Database
	dataDir     string
	settingsSvc *settings.Service

	mu      sync.Mutex
	running bool
}

func NewService(db *database.Database, imageDB *imagedb.Database, dataDir string, settingsSvc *settings.Service) *Service {
	return &Service{
		db:          db,
		imageDB:     imageDB,
		dataDir:     dataDir,
		settingsSvc: settingsSvc,
	}
}

// EncryptOpenSSL encrypts plaintext using OpenSSL-compatible AES-256-CBC with
// PBKDF2-HMAC-SHA256 (10000 iterations) and the standard "Salted__" header.
func EncryptOpenSSL(plaintext []byte, passphrase string) ([]byte, error) {
	if passphrase == "" {
		return nil, errors.New("passphrase is required for encrypted backup")
	}
	salt := make([]byte, 8)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	derived := pbkdf2.Key([]byte(passphrase), salt, 10000, 48, sha256.New)
	key, iv := derived[:32], derived[32:48]

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	padLen := aes.BlockSize - (len(plaintext) % aes.BlockSize)
	padded := make([]byte, len(plaintext)+padLen)
	copy(padded, plaintext)
	for i := len(plaintext); i < len(padded); i++ {
		padded[i] = byte(padLen)
	}

	ciphertext := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ciphertext, padded)

	out := make([]byte, 0, 16+len(ciphertext))
	out = append(out, []byte("Salted__")...)
	out = append(out, salt...)
	out = append(out, ciphertext...)
	return out, nil
}

// DecryptOpenSSL decrypts data encrypted by EncryptOpenSSL or `openssl enc -aes-256-cbc -pbkdf2 -md sha256`.
func DecryptOpenSSL(data []byte, passphrase string) ([]byte, error) {
	if len(data) < 32 || !bytes.HasPrefix(data, []byte("Salted__")) {
		return nil, errors.New("invalid encrypted archive header")
	}
	salt := data[8:16]
	ciphertext := data[16:]
	if len(ciphertext)%aes.BlockSize != 0 {
		return nil, errors.New("invalid ciphertext block alignment")
	}
	derived := pbkdf2.Key([]byte(passphrase), salt, 10000, 48, sha256.New)
	key, iv := derived[:32], derived[32:48]

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	plain := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, ciphertext)
	padLen := int(plain[len(plain)-1])
	if padLen < 1 || padLen > aes.BlockSize || padLen > len(plain) {
		return nil, errors.New("invalid passphrase or corrupted padding")
	}
	return plain[:len(plain)-padLen], nil
}

func validateR2(cfg settings.Backup) error {
	var missing []string
	if strings.TrimSpace(cfg.AccountID) == "" {
		missing = append(missing, "Account ID")
	}
	if strings.TrimSpace(cfg.AccessKeyID) == "" {
		missing = append(missing, "Access Key ID")
	}
	if strings.TrimSpace(cfg.SecretAccessKey) == "" {
		missing = append(missing, "Secret Access Key")
	}
	if strings.TrimSpace(cfg.Bucket) == "" {
		missing = append(missing, "Bucket")
	}
	if len(missing) > 0 {
		return fmt.Errorf("R2 配置不完整，缺少: %s", strings.Join(missing, ", "))
	}
	return nil
}

func r2Request(ctx context.Context, cfg settings.Backup, method, objectKey string, query url.Values, body []byte) (*http.Response, error) {
	if err := validateR2(cfg); err != nil {
		return nil, err
	}
	host := fmt.Sprintf("%s.r2.cloudflarestorage.com", cfg.AccountID)
	canonicalURI := "/" + cfg.Bucket
	if objectKey != "" {
		canonicalURI += "/" + strings.TrimLeft(objectKey, "/")
	}
	rawURL := "https://" + host + canonicalURI
	if len(query) > 0 {
		rawURL += "?" + query.Encode()
	}

	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	payloadHash := sha256Hex(body)

	canonicalHeaders := fmt.Sprintf("host:%s\nx-amz-content-sha256:%s\nx-amz-date:%s\n", host, payloadHash, amzDate)
	signedHeaders := "host;x-amz-content-sha256;x-amz-date"
	canonicalRequest := strings.Join([]string{
		method, canonicalURI, query.Encode(), canonicalHeaders, signedHeaders, payloadHash,
	}, "\n")

	credentialScope := fmt.Sprintf("%s/auto/s3/aws4_request", dateStamp)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256", amzDate, credentialScope, sha256Hex([]byte(canonicalRequest)),
	}, "\n")

	signingKey := hmacSHA256(hmacSHA256(hmacSHA256(hmacSHA256([]byte("AWS4"+cfg.SecretAccessKey), dateStamp), "auto"), "s3"), "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(signingKey, stringToSign))
	authHeader := fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		cfg.AccessKeyID, credentialScope, signedHeaders, signature)

	req, err := http.NewRequestWithContext(ctx, method, rawURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)
	req.Header.Set("Authorization", authHeader)
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/octet-stream")
	}

	cli := &http.Client{Timeout: 120 * time.Second}
	return cli.Do(req)
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key []byte, msg string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(msg))
	return mac.Sum(nil)
}

func (s *Service) TestConnection(ctx context.Context) (int, error) {
	cfg := s.settingsSvc.Get().Backup
	q := url.Values{"list-type": {"2"}, "max-keys": {"1"}}
	resp, err := r2Request(ctx, cfg, http.MethodGet, "", q, nil)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return resp.StatusCode, fmt.Errorf("R2 连接测试失败 HTTP %d", resp.StatusCode)
	}
	return resp.StatusCode, nil
}

type BackupItem struct {
	Key       string `json:"key"`
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	UpdatedAt string `json:"updated_at"`
	Encrypted bool   `json:"encrypted"`
}

func (s *Service) ListBackups(ctx context.Context) ([]BackupItem, map[string]any, error) {
	cfg := s.settingsSvc.Get().Backup
	q := url.Values{"list-type": {"2"}, "prefix": {strings.Trim(cfg.Prefix, "/") + "/"}}
	resp, err := r2Request(ctx, cfg, http.MethodGet, "", q, nil)
	if err != nil {
		return nil, s.getState(), err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, s.getState(), fmt.Errorf("列举备份失败 HTTP %d", resp.StatusCode)
	}
	var parsed struct {
		Contents []struct {
			Key          string `xml:"Key"`
			Size         int64  `xml:"Size"`
			LastModified string `xml:"LastModified"`
		} `xml:"Contents"`
	}
	if err := xml.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, s.getState(), err
	}
	items := make([]BackupItem, 0, len(parsed.Contents))
	for _, c := range parsed.Contents {
		name := c.Key
		if idx := strings.LastIndex(c.Key, "/"); idx >= 0 {
			name = c.Key[idx+1:]
		}
		if !strings.HasPrefix(name, "backup-") {
			continue
		}
		items = append(items, BackupItem{
			Key:       c.Key,
			Name:      name,
			Size:      c.Size,
			UpdatedAt: c.LastModified,
			Encrypted: strings.HasSuffix(name, ".enc"),
		})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].UpdatedAt > items[j].UpdatedAt })
	return items, s.getState(), nil
}

func (s *Service) DeleteBackup(ctx context.Context, key string) error {
	if strings.TrimSpace(key) == "" {
		return errors.New("备份 key 不能为空")
	}
	cfg := s.settingsSvc.Get().Backup
	resp, err := r2Request(ctx, cfg, http.MethodDelete, key, nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("删除备份失败 HTTP %d", resp.StatusCode)
	}
	return nil
}

func (s *Service) RunBackup(ctx context.Context) (map[string]any, error) {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return nil, errors.New("已有备份任务正在运行")
	}
	s.running = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.running = false
		s.mu.Unlock()
	}()

	cfg := s.settingsSvc.Get().Backup
	if err := validateR2(cfg); err != nil {
		return nil, err
	}

	started := time.Now().UTC()
	s.saveState("running", "", "", &started, nil)

	archive, err := s.buildArchive(ctx, cfg)
	if err != nil {
		fin := time.Now().UTC()
		s.saveState("error", "", err.Error(), &started, &fin)
		return nil, err
	}

	ext := ".tar.gz"
	encrypted := false
	if cfg.Encrypt {
		enc, encErr := EncryptOpenSSL(archive, cfg.Passphrase)
		if encErr != nil {
			fin := time.Now().UTC()
			s.saveState("error", "", encErr.Error(), &started, &fin)
			return nil, encErr
		}
		archive = enc
		ext = ".tar.gz.enc"
		encrypted = true
	}

	key := fmt.Sprintf("%s/backup-%s%s", strings.Trim(cfg.Prefix, "/"), started.Format("20060102-150405"), ext)
	resp, err := r2Request(ctx, cfg, http.MethodPut, key, nil, archive)
	if err != nil {
		fin := time.Now().UTC()
		s.saveState("error", "", err.Error(), &started, &fin)
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		e := fmt.Errorf("R2 上传失败 HTTP %d", resp.StatusCode)
		fin := time.Now().UTC()
		s.saveState("error", "", e.Error(), &started, &fin)
		return nil, e
	}

	fin := time.Now().UTC()
	s.saveState("success", key, "", &started, &fin)

	// Best-effort rotation
	if cfg.RotationKeep > 0 {
		if items, _, err := s.ListBackups(ctx); err == nil && len(items) > cfg.RotationKeep {
			for _, old := range items[cfg.RotationKeep:] {
				_ = s.DeleteBackup(ctx, old.Key)
			}
		}
	}

	return map[string]any{
		"key":       key,
		"size":      len(archive),
		"encrypted": encrypted,
	}, nil
}

func (s *Service) buildArchive(ctx context.Context, cfg settings.Backup) ([]byte, error) {
	tmpDir, err := os.MkdirTemp("", "chatgpt2api-backup-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)

	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)

	addFile := func(archiveName, diskPath string) error {
		info, err := os.Stat(diskPath)
		if err != nil || info.IsDir() {
			return nil
		}
		f, err := os.Open(diskPath)
		if err != nil {
			return err
		}
		defer f.Close()
		hdr := &tar.Header{
			Name:    archiveName,
			Mode:    0o644,
			Size:    info.Size(),
			ModTime: info.ModTime(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		_, err = io.Copy(tw, f)
		return err
	}

	// Consistent tri-database snapshot
	switch s.db.Dialect {
	case database.DialectSQLite:
		snapPath := filepath.Join(tmpDir, "application-database.sqlite3")
		if _, err := s.db.SQLDB.ExecContext(ctx, fmt.Sprintf("VACUUM INTO '%s'", strings.ReplaceAll(snapPath, "'", "''"))); err != nil {
			return nil, fmt.Errorf("sqlite snapshot failed: %w", err)
		}
		if err := addFile("data/application-database.sqlite3", snapPath); err != nil {
			return nil, err
		}
	case database.DialectPostgres:
		snapPath := filepath.Join(tmpDir, "application-database.pgdump")
		cmd := exec.CommandContext(ctx, "pg_dump", "--format=custom", "--file", snapPath, s.db.RawURL)
		if out, err := cmd.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("pg_dump failed: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		if err := addFile("data/application-database.pgdump", snapPath); err != nil {
			return nil, err
		}
	case database.DialectMySQL:
		snapPath := filepath.Join(tmpDir, "application-database.mysqldump.sql")
		if err := dumpMySQL(ctx, s.db.RawURL, snapPath); err != nil {
			return nil, err
		}
		if err := addFile("data/application-database.mysqldump.sql", snapPath); err != nil {
			return nil, err
		}
	}

	addDir := func(archivePrefix, diskDir string) error {
		info, err := os.Stat(diskDir)
		if err != nil || !info.IsDir() {
			return nil
		}
		return filepath.WalkDir(diskDir, func(path string, d os.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(diskDir, path)
			if err != nil {
				return nil
			}
			return addFile(archivePrefix+"/"+filepath.ToSlash(rel), path)
		})
	}

	if s.imageDB != nil {
		snapPath := filepath.Join(tmpDir, "image-data.sqlite3")
		if err := s.imageDB.Snapshot(ctx, snapPath, cfg.Include.ImageTasks); err != nil {
			return nil, fmt.Errorf("image database snapshot failed: %w", err)
		}
		if err := addFile("data/image-data.sqlite3", snapPath); err != nil {
			return nil, err
		}
	}
	if cfg.Include.EditableFiles {
		_ = addDir("data/files", filepath.Join(s.dataDir, "files"))
	}
	if cfg.Include.Images {
		_ = addDir("data/images", filepath.Join(s.dataDir, "images"))
		_ = addDir("data/prompt-images", filepath.Join(s.dataDir, "prompt-images"))
	}

	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func dumpMySQL(ctx context.Context, rawURL, outPath string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("parse mysql url for backup: %w", err)
	}
	host := u.Hostname()
	port := u.Port()
	if port == "" {
		port = "3306"
	}
	dbName := strings.TrimPrefix(u.Path, "/")
	args := []string{"--single-transaction", "--quick", "-h", host, "-P", port}
	var env []string
	env = append(env, os.Environ()...)
	if u.User != nil {
		args = append(args, "-u", u.User.Username())
		if pw, ok := u.User.Password(); ok && pw != "" {
			env = append(env, "MYSQL_PWD="+pw)
		}
	}
	args = append(args, "--result-file="+outPath, dbName)
	cmd := exec.CommandContext(ctx, "mysqldump", args...)
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("mysqldump failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (s *Service) saveState(status, objKey, errMsg string, started, finished *time.Time) {
	row := database.BackupRun{
		ID:         "latest",
		Status:     status,
		ObjectKey:  objKey,
		ErrorMsg:   errMsg,
		StartedAt:  started,
		FinishedAt: finished,
		UpdatedAt:  time.Now().UTC(),
	}
	_ = s.db.GORM.Save(&row).Error
}

func (s *Service) getState() map[string]any {
	s.mu.Lock()
	running := s.running
	s.mu.Unlock()

	var row database.BackupRun
	err := s.db.GORM.Where("id = ?", "latest").First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return map[string]any{
			"last_started_at":  nil,
			"last_finished_at": nil,
			"last_status":      "idle",
			"last_error":       nil,
			"last_object_key":  nil,
			"running":          running,
		}
	}
	var started, finished, errPtr, keyPtr any
	if row.StartedAt != nil {
		started = row.StartedAt.UTC().Format(time.RFC3339)
	}
	if row.FinishedAt != nil {
		finished = row.FinishedAt.UTC().Format(time.RFC3339)
	}
	if row.ErrorMsg != "" {
		errPtr = row.ErrorMsg
	}
	if row.ObjectKey != "" {
		keyPtr = row.ObjectKey
	}
	return map[string]any{
		"last_started_at":  started,
		"last_finished_at": finished,
		"last_status":      row.Status,
		"last_error":       errPtr,
		"last_object_key":  keyPtr,
		"running":          running,
	}
}
