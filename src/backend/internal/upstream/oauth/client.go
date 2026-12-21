package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"chatgpt2api/internal/upstream/tlsclient"
)

const (
	OAuthClientID         = "app_EMoamEEZ73f0CkXaXp7hrann"
	OAuthRefreshClientID  = "app_2SKx67EdpoN0G6j64rFvigXD"
	OAuthRefreshUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/145.0.0.0 Safari/537.36"
	OAuthAuthorizeURL     = "https://auth.openai.com/oauth/authorize"
	OAuthTokenURL         = "https://auth.openai.com/oauth/token"
	OAuthRedirectURI      = "http://localhost:1455/auth/callback"
	OAuthScope            = "openid profile email offline_access"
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
		UserAgent:     OAuthRefreshUserAgent,
		Impersonate:   true,
	})
	var body struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
		ExpiresIn    int64  `json:"expires_in"`
		Error        any    `json:"error"`
		ErrorDesc    string `json:"error_description"`
		Code         string `json:"code"`
		Message      string `json:"message"`
	}
	resp, reqErr := client.R().
		SetContext(ctx).
		SetHeader("Accept", "application/json").
		SetMaxResponseSize(256 << 10).
		SetFormData(map[string]string{
			"grant_type":    "refresh_token",
			"client_id":     OAuthRefreshClientID,
			"refresh_token": rt,
		}).
		Post(OAuthTokenURL)
	if reqErr != nil {
		return TokenResult{}, false, fmt.Errorf("OAuth 刷新请求失败: %w", reqErr)
	}
	rawBody := append([]byte(nil), resp.Bytes()...)
	var decodeErr error
	if strings.TrimSpace(string(rawBody)) == "" {
		decodeErr = errors.New("响应内容为空")
	} else {
		decodeErr = json.Unmarshal(rawBody, &body)
	}
	if resp.StatusCode >= 400 || decodeErr != nil || body.AccessToken == "" {
		errCode, errDesc := oauthRefreshErrorFields(body.Error, body.ErrorDesc, body.Code, body.Message)
		if isTerminalRefreshError(resp.StatusCode, errCode, errDesc) {
			terminal = true
		}
		parts := make([]string, 0, 3)
		if decodeErr != nil {
			parts = append(parts, fmt.Sprintf("响应不是合法 JSON: %s", decodeErr.Error()))
		}
		if errDesc != "" {
			parts = append(parts, errDesc)
		}
		if errCode != "" && !strings.Contains(strings.ToLower(errDesc), strings.ToLower(errCode)) {
			parts = append(parts, errCode)
		}
		if body.AccessToken == "" && resp.StatusCode < 400 && decodeErr == nil {
			parts = append(parts, "响应缺少 access_token")
		}
		detail := strings.Join(parts, " - ")
		if detail == "" {
			detail = "未返回错误说明"
		}
		rawText := oauthRawResponseText(rawBody, 4096)
		if rawText == "" {
			rawText = "<空>"
		}
		detail = fmt.Sprintf("%s；原始响应：%s", detail, rawText)
		if resp.StatusCode > 0 {
			detail = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, detail)
		}
		return TokenResult{}, terminal, errors.New(detail)
	}
	return TokenResult{
		AccessToken:  body.AccessToken,
		RefreshToken: body.RefreshToken,
		IDToken:      body.IDToken,
		ExpiresIn:    body.ExpiresIn,
	}, false, nil
}

// ParseJWTClaims extracts email, user_id, plan, iat, and exp from an unverified JWT payload.
func oauthRefreshErrorFields(value any, errorDesc, topCode, topMessage string) (code, description string) {
	code = strings.TrimSpace(topCode)
	description = strings.TrimSpace(errorDesc)
	if description == "" {
		description = strings.TrimSpace(topMessage)
	}
	text := func(v any) string {
		if v == nil {
			return ""
		}
		if s, ok := v.(string); ok {
			return strings.TrimSpace(s)
		}
		return strings.TrimSpace(fmt.Sprint(v))
	}
	switch nested := value.(type) {
	case string:
		if code == "" {
			code = strings.TrimSpace(nested)
		}
	case map[string]any:
		if code == "" {
			for _, key := range []string{"code", "error", "type"} {
				if v := text(nested[key]); v != "" {
					code = v
					break
				}
			}
		}
		if description == "" {
			for _, key := range []string{"message", "error_description", "description"} {
				if v := text(nested[key]); v != "" {
					description = v
					break
				}
			}
		}
	default:
		if code == "" {
			code = text(value)
		}
	}
	return code, description
}

func isTerminalRefreshError(statusCode int, errorCode, description string) bool {
	if statusCode == http.StatusRequestTimeout || statusCode == http.StatusTooManyRequests || statusCode >= 500 {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(errorCode)) {
	case "invalid_grant", "invalid_refresh_token", "refresh_token_invalidated":
		return true
	}
	return statusCode >= 400 && statusCode < 500 &&
		strings.Contains(strings.ToLower(description), "session has ended")
}

// oauthRawResponseText bounds raw to limit runes so multibyte text is never
// cut mid-rune; the note still reports the original byte count.
func oauthRawResponseText(raw []byte, limit int) string {
	text := strings.TrimSpace(string(raw))
	if text == "" || limit <= 0 {
		return text
	}
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return fmt.Sprintf("%s...（已截断，原始响应共 %d 字节）", string(runes[:limit]), len(text))
}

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
