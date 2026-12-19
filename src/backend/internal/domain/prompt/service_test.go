package prompt

import (
	"path/filepath"
	"testing"

	"chatgpt2api/internal/database"
)

func TestDefaultSourcesAndMarkdownJSONParsers(t *testing.T) {
	dbURL := "sqlite:///" + filepath.ToSlash(filepath.Join(t.TempDir(), "prompt.db"))
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	svc, err := NewService(db.GORM)
	if err != nil {
		t.Fatal(err)
	}
	lib := svc.GetLibrary()
	if sc, _ := lib["source_count"].(int); sc < 7 {
		t.Fatalf("expected >= 7 default prompt sources (bundled + 6 upstream), got %d", sc)
	}

	md := "## Cyberpunk Portrait\n![preview](https://example.com/p1.png)\n```text\nA neon cyberpunk portrait with dramatic rim lighting\n```\n### Minimalist Logo\n```prompt\nClean flat geometric vector logo of a mountain peak\n```\n"
	parsedMD := ParseMarkdownPrompts(md, "src1", "Source 1", "https://example.com")
	if len(parsedMD) != 2 || parsedMD[0].Title != "Cyberpunk Portrait" || parsedMD[0].Preview != "https://example.com/p1.png" {
		t.Fatalf("unexpected markdown parse result: %+v", parsedMD)
	}

	parsedJSON, err := ParseJSONPrompts([]byte(`[{"title":"Cat","prompt":"A fluffy calico cat in sunlight"}]`), "src2", "Source 2")
	if err != nil || len(parsedJSON) != 1 || parsedJSON[0].Title != "Cat" {
		t.Fatalf("unexpected json parse result: %+v err=%v", parsedJSON, err)
	}
}
