package oauth

import (
	"strings"
	"testing"
)

func TestOAuthRefreshErrorFieldsAndTerminalClassification(t *testing.T) {
	code, description := oauthRefreshErrorFields(
		map[string]any{"code": "invalid_grant", "message": "refresh token was revoked"},
		"",
		"",
		"",
	)
	if code != "invalid_grant" || description != "refresh token was revoked" {
		t.Fatalf("unexpected nested error fields: code=%q description=%q", code, description)
	}
	if !isTerminalRefreshError(400, code, description) {
		t.Fatal("expected invalid_grant to be terminal")
	}
	if isTerminalRefreshError(429, code, description) {
		t.Fatal("rate limit must not be terminal")
	}
	if isTerminalRefreshError(502, code, description) {
		t.Fatal("gateway failure must not be terminal")
	}

	code, description = oauthRefreshErrorFields("invalid_refresh_token", "", "", "")
	if code != "invalid_refresh_token" || description != "" || !isTerminalRefreshError(401, code, description) {
		t.Fatalf("unexpected string error fields: code=%q description=%q", code, description)
	}

	code, description = oauthRefreshErrorFields(nil, "", "", "")
	if code != "" || description != "" || isTerminalRefreshError(500, "invalid_grant", "session has ended") {
		t.Fatal("5xx responses must not be terminal")
	}
}

func TestOAuthRawResponseTextBoundsAndKeepsContent(t *testing.T) {
	raw := []byte("<!DOCTYPE html><html><title>Just a moment...</title></html>")
	text := oauthRawResponseText(raw, 4096)
	if text != strings.TrimSpace(string(raw)) {
		t.Fatalf("expected full raw response, got %q", text)
	}
	truncated := oauthRawResponseText([]byte(strings.Repeat("x", 20)), 5)
	if !strings.HasPrefix(truncated, "xxxxx") || !strings.Contains(truncated, "20") {
		t.Fatalf("expected truncated response with original size, got %q", truncated)
	}
}
