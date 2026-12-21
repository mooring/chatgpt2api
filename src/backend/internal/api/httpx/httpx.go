package httpx

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"chatgpt2api/internal/domain/auth"
)

type ctxKey string

const identityCtxKey ctxKey = "auth_identity"

// WithIdentity stores an authenticated identity in ctx (RequireIdentity
// and tests share this seam).
func WithIdentity(ctx context.Context, id *auth.Identity) context.Context {
	return context.WithValue(ctx, identityCtxKey, id)
}

func IdentityFromContext(ctx context.Context) *auth.Identity {
	if ctx == nil {
		return nil
	}
	id, _ := ctx.Value(identityCtxKey).(*auth.Identity)
	return id
}

func ExtractBearerToken(r *http.Request) string {
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(h) > 7 && strings.EqualFold(h[:7], "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	if apiKey := strings.TrimSpace(r.Header.Get("x-api-key")); apiKey != "" {
		return apiKey
	}
	if apiKey := strings.TrimSpace(r.Header.Get("X-API-Key")); apiKey != "" {
		return apiKey
	}
	return ""
}

func WriteJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(payload)
}

func WriteError(w http.ResponseWriter, status int, message string) {
	WriteJSON(w, status, map[string]any{
		"detail": map[string]any{
			"error": message,
		},
	})
}

func WriteErrorDetail(w http.ResponseWriter, status int, detail map[string]any) {
	WriteJSON(w, status, map[string]any{
		"detail": detail,
	})
}

func DecodeJSON(r *http.Request, dst any, maxBytes int64) error {
	if maxBytes <= 0 {
		maxBytes = 10 << 20 // 10MB default
	}
	limited := io.LimitReader(r.Body, maxBytes)
	dec := json.NewDecoder(limited)
	return dec.Decode(dst)
}

func RequireIdentity(authSvc *auth.Service) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token := ExtractBearerToken(r)
			id, err := authSvc.Authenticate(token)
			if err != nil {
				WriteError(w, http.StatusUnauthorized, "未认证或密钥无效")
				return
			}
			if !authSvc.AllowRateLimit(id) {
				WriteError(w, http.StatusTooManyRequests, "请求过于频繁，已触发密钥每分钟限流")
				return
			}
			ctx := WithIdentity(r.Context(), id)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func RequireAdmin(authSvc *auth.Service) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token := ExtractBearerToken(r)
			id, err := authSvc.Authenticate(token)
			if err != nil {
				WriteError(w, http.StatusUnauthorized, "未认证或密钥无效")
				return
			}
			if !id.IsAdmin() {
				WriteError(w, http.StatusForbidden, "需要管理员权限")
				return
			}
			ctx := WithIdentity(r.Context(), id)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
