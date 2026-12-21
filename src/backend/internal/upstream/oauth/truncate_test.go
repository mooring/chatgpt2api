package oauth

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestOAuthRawResponseTextTruncatesOnRuneBoundary(t *testing.T) {
	raw := []byte(strings.Repeat("错", 10))
	got := oauthRawResponseText(raw, 4)
	if !strings.HasPrefix(got, strings.Repeat("错", 4)) || !utf8.ValidString(got) {
		t.Fatalf("expected 4 whole runes plus truncation note, got %q", got)
	}
	if !strings.Contains(got, "30") {
		t.Fatalf("expected original byte count in note, got %q", got)
	}
}
