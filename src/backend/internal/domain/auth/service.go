package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"chatgpt2api/internal/config"
	"chatgpt2api/internal/database"
)

var (
	ErrUnauthorized   = errors.New("unauthorized")
	ErrForbidden      = errors.New("forbidden")
	ErrNotFound       = errors.New("user key not found")
	ErrDuplicateName  = errors.New("user key name already exists")
	ErrInvalidRequest = errors.New("invalid user key request")
)

type Capabilities struct {
	AdminConsole bool `json:"admin_console"`
	Studio       bool `json:"studio"`
}

type Subject struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Role string `json:"role"` // "admin" | "user" | "unknown"
}

type AuthView struct {
	SchemaVersion int          `json:"schema_version"`
	Authenticated bool         `json:"authenticated"`
	Version       string       `json:"version"`
	Subject       *Subject     `json:"subject"`
	Capabilities  Capabilities `json:"capabilities"`
	HomeRoute     string       `json:"home_route"` // "/login" | "/" | "/studio"
}

type Identity struct {
	ID              string
	Name            string
	Role            string // "admin" | "user"
	Capabilities    Capabilities
	AllowedGroupIDs []string
	RateLimitRPM    int
}

func (id *Identity) IsAdmin() bool {
	return id != nil && id.Role == "admin" && id.Capabilities.AdminConsole
}

type UserKeyView struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Role       string  `json:"role"`
	Enabled    bool    `json:"enabled"`
	CreatedAt  *string `json:"created_at"`
	LastUsedAt *string `json:"last_used_at"`
}

type Service struct {
	db           *gorm.DB
	adminAuthKey string

	rateMu      sync.Mutex
	rateWindows map[string][]time.Time
}

func NewService(db *gorm.DB, adminAuthKey string) *Service {
	return &Service{
		db:           db,
		adminAuthKey: strings.TrimSpace(adminAuthKey),
		rateWindows:  make(map[string][]time.Time),
	}
}

// AllowRateLimit enforces per-user-key RateLimitRPM with a 60-second sliding window.
func (s *Service) AllowRateLimit(id *Identity) bool {
	if id == nil || id.RateLimitRPM <= 0 || id.IsAdmin() {
		return true
	}
	now := time.Now()
	cutoff := now.Add(-time.Minute)

	s.rateMu.Lock()
	defer s.rateMu.Unlock()

	hits := s.rateWindows[id.ID]
	kept := hits[:0]
	for _, ts := range hits {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= id.RateLimitRPM {
		s.rateWindows[id.ID] = kept
		return false
	}
	s.rateWindows[id.ID] = append(kept, now)
	return true
}

func hashKey(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func generateRawKey() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "sk-c2a-" + hex.EncodeToString(buf), nil
}

func (s *Service) Authenticate(token string) (*Identity, error) {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return nil, ErrUnauthorized
	}
	if s.adminAuthKey != "" && subtle.ConstantTimeCompare([]byte(trimmed), []byte(s.adminAuthKey)) == 1 {
		return &Identity{
			ID:   "admin",
			Name: "Admin",
			Role: "admin",
			Capabilities: Capabilities{
				AdminConsole: true,
				Studio:       true,
			},
		}, nil
	}

	var uk database.UserKey
	err := s.db.Where("key_hash = ?", hashKey(trimmed)).First(&uk).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrUnauthorized
		}
		return nil, err
	}
	if !uk.Enabled || subtle.ConstantTimeCompare([]byte(uk.KeyValue), []byte(trimmed)) != 1 {
		return nil, ErrUnauthorized
	}

	now := time.Now().UTC()
	_ = s.db.Model(&database.UserKey{}).Where("id = ?", uk.ID).Update("last_used_at", now).Error

	var capsList []string
	_ = json.Unmarshal([]byte(uk.CapabilitiesJSON), &capsList)
	caps := Capabilities{Studio: true}
	role := "user"
	for _, c := range capsList {
		if c == "admin_console" {
			caps.AdminConsole = true
			role = "admin"
		}
	}
	var allowedGroups []string
	if strings.TrimSpace(uk.AllowedGroupIDs) != "" {
		_ = json.Unmarshal([]byte(uk.AllowedGroupIDs), &allowedGroups)
	}
	return &Identity{
		ID:              uk.ID,
		Name:            uk.Name,
		Role:            role,
		Capabilities:    caps,
		AllowedGroupIDs: allowedGroups,
		RateLimitRPM:    uk.RateLimitRPM,
	}, nil
}

func (s *Service) ProjectAuthView(identity *Identity) AuthView {
	if identity == nil {
		return AuthView{
			SchemaVersion: 1,
			Authenticated: false,
			Version:       config.Version,
			Subject:       nil,
			Capabilities:  Capabilities{AdminConsole: false, Studio: false},
			HomeRoute:     "/login",
		}
	}
	home := "/studio"
	if identity.IsAdmin() {
		home = "/"
	}
	return AuthView{
		SchemaVersion: 1,
		Authenticated: true,
		Version:       config.Version,
		Subject: &Subject{
			ID:   identity.ID,
			Name: identity.Name,
			Role: identity.Role,
		},
		Capabilities: identity.Capabilities,
		HomeRoute:    home,
	}
}

func toUserKeyView(uk database.UserKey) UserKeyView {
	created := uk.CreatedAt.UTC().Format(time.RFC3339)
	var lastUsed *string
	if uk.LastUsedAt != nil {
		formatted := uk.LastUsedAt.UTC().Format(time.RFC3339)
		lastUsed = &formatted
	}
	role := "user"
	var caps []string
	_ = json.Unmarshal([]byte(uk.CapabilitiesJSON), &caps)
	for _, c := range caps {
		if c == "admin_console" {
			role = "admin"
		}
	}
	return UserKeyView{
		ID:         uk.ID,
		Name:       uk.Name,
		Role:       role,
		Enabled:    uk.Enabled,
		CreatedAt:  &created,
		LastUsedAt: lastUsed,
	}
}

func (s *Service) ListUserKeys() ([]UserKeyView, error) {
	var keys []database.UserKey
	if err := s.db.Order("created_at desc").Find(&keys).Error; err != nil {
		return nil, err
	}
	out := make([]UserKeyView, 0, len(keys))
	for _, k := range keys {
		out = append(out, toUserKeyView(k))
	}
	return out, nil
}

func (s *Service) CreateUserKey(name string) (UserKeyView, string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		trimmed = "user-" + uuid.NewString()[:8]
	}
	var count int64
	if err := s.db.Model(&database.UserKey{}).Where("name = ?", trimmed).Count(&count).Error; err != nil {
		return UserKeyView{}, "", err
	}
	if count > 0 {
		return UserKeyView{}, "", ErrDuplicateName
	}

	rawKey, err := generateRawKey()
	if err != nil {
		return UserKeyView{}, "", err
	}
	now := time.Now().UTC()
	uk := database.UserKey{
		ID:               "uk_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16],
		Name:             trimmed,
		KeyValue:         rawKey,
		KeyHash:          hashKey(rawKey),
		Enabled:          true,
		CapabilitiesJSON: `["studio"]`,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := s.db.Create(&uk).Error; err != nil {
		return UserKeyView{}, "", fmt.Errorf("create user key: %w", err)
	}
	return toUserKeyView(uk), rawKey, nil
}

func (s *Service) UpdateUserKey(keyID string, name *string, enabled *bool, newKey *string) (UserKeyView, error) {
	if name == nil && enabled == nil && newKey == nil {
		return UserKeyView{}, ErrInvalidRequest
	}
	var uk database.UserKey
	if err := s.db.Where("id = ?", keyID).First(&uk).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return UserKeyView{}, ErrNotFound
		}
		return UserKeyView{}, err
	}
	if name != nil {
		trimmed := strings.TrimSpace(*name)
		if trimmed == "" {
			return UserKeyView{}, ErrInvalidRequest
		}
		var dup int64
		if err := s.db.Model(&database.UserKey{}).Where("name = ? AND id <> ?", trimmed, keyID).Count(&dup).Error; err != nil {
			return UserKeyView{}, err
		}
		if dup > 0 {
			return UserKeyView{}, ErrDuplicateName
		}
		uk.Name = trimmed
	}
	if enabled != nil {
		uk.Enabled = *enabled
	}
	if newKey != nil {
		trimmed := strings.TrimSpace(*newKey)
		if trimmed == "" {
			return UserKeyView{}, ErrInvalidRequest
		}
		if subtle.ConstantTimeCompare([]byte(trimmed), []byte(s.adminAuthKey)) == 1 {
			return UserKeyView{}, ErrInvalidRequest
		}
		uk.KeyValue = trimmed
		uk.KeyHash = hashKey(trimmed)
	}
	uk.UpdatedAt = time.Now().UTC()
	if err := s.db.Save(&uk).Error; err != nil {
		return UserKeyView{}, err
	}
	return toUserKeyView(uk), nil
}

func (s *Service) DeleteUserKey(keyID string) error {
	res := s.db.Where("id = ?", keyID).Delete(&database.UserKey{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}
