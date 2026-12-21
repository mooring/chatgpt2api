package calllog

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateKeepsUTF8Boundary(t *testing.T) {
	s := strings.Repeat("你", 10) // 3 bytes per rune
	got := truncate(s, 4)
	if got != strings.Repeat("你", 4) || !utf8.ValidString(got) {
		t.Fatalf("expected 4 whole runes, got %q", got)
	}
	mixed := "ab你好cd"
	if got := truncate(mixed, 3); got != "ab你" || !utf8.ValidString(got) {
		t.Fatalf("expected rune truncation of mixed text, got %q", got)
	}
	if got := truncate(mixed, 100); got != mixed {
		t.Fatalf("short string must pass through, got %q", got)
	}
}
