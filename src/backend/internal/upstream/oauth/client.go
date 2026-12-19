package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"chatgpt2api/internal/upstream/tlsclient"
)

const (
	OAuthClientID     = "app_EMoamEEZ73f0CkXaXp7hrann"
	OAuthAuthorizeURL = "https://auth.openai.com/oauth/authorize"
	OAuthTokenURL     = "https://auth.openai.com/oauth/token"
	OAuthRedirectURI  = "http://localhost:1455/auth/callback"
	OAuthScope        = "openid profile email offline_access"
)

type LoginSession struct {
	SessionID    string
	CodeVerifier string
	State        string
	ExpiresAt    time.Time
}

type TokenResult struct {
	AccessToken  string
	RefreshToken string
	IDToken      string
	ExpiresIn    int64
}

type JWTClaims struct {
	Email     string
	UserID    string
	AccountID string
	PlanType  string
	IssuedAt  *time.Time
	ExpiresAt *time.Time
}

type Manager struct {
	mu       sync.Mutex
	sessions map[string]LoginSession
}

func NewManager() *Manager {
	return &Manager{sessions: make(map[string]LoginSession)}
}

func randomURLSafe(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (m *Manager) Start(emailHint string) (sessionID, authorizeURL string) {
	verifier := randomURLSafe(48)
	state := randomURLSafe(24)
	sessionID = "oauth_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]

	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", OAuthClientID)
	q.Set("redirect_uri", OAuthRedirectURI)
	q.Set("scope", OAuthScope)
	q.Set("code_challenge", pkceChallenge(verifier))
	q.Set("code_challenge_method", "S256")
	q.Set("state", state)
	q.Set("id_token_add_organizations", "true")
	q.Set("codex_cli_simplified_flow", "true")
	if strings.TrimSpace(emailHint) != "" {
		q.Set("login_hint", strings.TrimSpace(emailHint))
	}

	m.mu.Lock()
	now := time.Now()
	for k, s := range m.sessions {
		if now.After(s.ExpiresAt) {
			delete(m.sessions, k)
		}
	}
	m.sessions[sessionID] = LoginSession{
		SessionID:    sessionID,
		CodeVerifier: verifier,
		State:        state,
		ExpiresAt:    now.Add(10 * time.Minute),
	}
	m.mu.Unlock()

	return sessionID, OAuthAuthorizeURL + "?" + q.Encode()
}

func (m *Manager) Finish(ctx context.Context, sessionID, callbackRaw, proxyURL string, skipSSL bool) (TokenResult, error) {
	m.mu.Lock()
	sess, ok := m.sessions[sessionID]
	if ok {
		delete(m.sessions, sessionID)
	}
	m.mu.Unlock()
	if !ok || time.Now().After(sess.ExpiresAt) {
		return TokenResult{}, errors.New("OAuth 会话不存在或已过期")
	}

	u, err := url.Parse(strings.TrimSpace(callbackRaw))
	if err != nil {
		return TokenResult{}, errors.New("无效的回调 URL")
	}
	code := strings.TrimSpace(u.Query().Get("code"))
	state := strings.TrimSpace(u.Query().Get("state"))
	if code == "" {
		return TokenResult{}, errors.New("回调 URL 缺少 code 参数")
	}
	if state != "" && state != sess.State {
		return TokenResult{}, errors.New("OAuth state 校验失败")
	}

	client := tlsclient.NewReqClient(tlsclient.Options{
		ProxyURL:      proxyURL,
		SkipSSLVerify: skipSSL,
		Timeout:       30 * time.Second,
		Impersonate:   true,
	})
	var body struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
		ExpiresIn    int64  `json:"expires_in"`
		Error        any    `json:"error"`
		ErrorDesc    string `json:"error_description"`
	}
	resp, err := client.R().
		SetContext(ctx).
		SetFormData(map[string]string{
			"grant_type":    "authorization_code",
			"client_id":     OAuthClientID,
			"code":          code,
			"code_verifier": sess.CodeVerifier,
			"redirect_uri":  OAuthRedirectURI,
		}).
		SetSuccessResult(&body).
		SetErrorResult(&body).
		Post(OAuthTokenURL)
	if err != nil {
		return TokenResult{}, fmt.Errorf("OAuth 令牌交换失败: %w", err)
	}
	if resp.StatusCode >= 400 || body.AccessToken == "" {
		msg := body.ErrorDesc
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return TokenResult{}, fmt.Errorf("OAuth 令牌交换失败: %s", msg)
	}
	return TokenResult{
		AccessToken:  body.AccessToken,
		RefreshToken: body.RefreshToken,
		IDToken:      body.IDToken,
		ExpiresIn:    body.ExpiresIn,
	}, nil
}

// RefreshAccessToken exchanges a Refresh Token for a fresh Access Token.
// Returns terminal=true when upstream definitively invalidates the refresh token.
func RefreshAccessToken(ctx context.Context, refreshToken, proxyURL string, skipSSL bool) (res TokenResult, terminal bool, err error) {
	rt := strings.TrimSpace(refreshToken)
	if rt == "" {
		return TokenResult{}, false, errors.New("缺少 Refresh Token")
	}
	client := tlsclient.NewReqClient(tlsclient.Options{
		ProxyURL:      proxyURL,
		SkipSSLVerify: skipSSL,
		Timeout:       30 * time.Second,
		Impersonate:   true,
	})
	var body struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
		ExpiresIn    int64  `json:"expires_in"`
		Error        any    `json:"error"`
		ErrorDesc    string `json:"error_description"`
	}
	resp, reqErr := client.R().
		SetContext(ctx).
		SetFormData(map[string]string{
			"grant_type":    "refresh_token",
			"client_id":     OAuthClientID,
			"refresh_token": rt,
		}).
		SetSuccessResult(&body).
		SetErrorResult(&body).
		Post(OAuthTokenURL)
	if reqErr != nil {
		return TokenResult{}, false, reqErr
	}
	if resp.StatusCode >= 400 || body.AccessToken == "" {
		errCode := strings.ToLower(fmt.Sprint(body.Error))
		if resp.StatusCode == 400 || resp.StatusCode == 401 {
			if strings.Contains(errCode, "invalid_grant") || strings.Contains(strings.ToLower(body.ErrorDesc), "refresh token") || strings.Contains(strings.ToLower(body.ErrorDesc), "revoked") {
				terminal = true
			}
		}
		msg := body.ErrorDesc
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d (%s)", resp.StatusCode, errCode)
		}
		return TokenResult{}, terminal, errors.New(msg)
	}
	return TokenResult{
		AccessToken:  body.AccessToken,
		RefreshToken: body.RefreshToken,
		IDToken:      body.IDToken,
		ExpiresIn:    body.ExpiresIn,
	}, false, nil
}

// ParseJWTClaims extracts email, user_id, plan, iat, and exp from an unverified JWT payload.
func ParseJWTClaims(token string) JWTClaims {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) < 2 {
		return JWTClaims{}
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return JWTClaims{}
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return JWTClaims{}
	}
	var out JWTClaims
	if v, ok := m["email"].(string); ok {
		out.Email = strings.TrimSpace(v)
	}
	if sub, ok := m["sub"].(string); ok {
		out.UserID = strings.TrimSpace(sub)
	}
	if iat, ok := asInt64(m["iat"]); ok && iat > 0 {
		t := time.Unix(iat, 0).UTC()
		out.IssuedAt = &t
	}
	if exp, ok := asInt64(m["exp"]); ok && exp > 0 {
		t := time.Unix(exp, 0).UTC()
		out.ExpiresAt = &t
	}
	if profile, ok := m["https://api.openai.com/profile"].(map[string]any); ok {
		if e, ok := profile["email"].(string); ok && out.Email == "" {
			out.Email = strings.TrimSpace(e)
		}
	}
	if authClaim, ok := m["https://api.openai.com/auth"].(map[string]any); ok {
		if uid, ok := authClaim["chatgpt_user_id"].(string); ok && uid != "" {
			out.UserID = strings.TrimSpace(uid)
		}
		if aid, ok := authClaim["chatgpt_account_id"].(string); ok && aid != "" {
			out.AccountID = strings.TrimSpace(aid)
		}
		if plan, ok := authClaim["chatgpt_plan_type"].(string); ok && plan != "" {
			out.PlanType = strings.TrimSpace(plan)
		}
	}
	return out
}

func asInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	default:
		return 0, false
	}
}
