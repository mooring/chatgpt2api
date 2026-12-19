package tokenizer

import (
	"math"
	"strings"
	"sync"

	tiktoken "github.com/pkoukk/tiktoken-go"
)

var (
	encOnce sync.Once
	enc     *tiktoken.Tiktoken
)

func getEncoding() *tiktoken.Tiktoken {
	encOnce.Do(func() {
		// Try o200k_base / cl100k_base; falls back gracefully when offline without BPE cache.
		if e, err := tiktoken.GetEncoding("cl100k_base"); err == nil {
			enc = e
		}
	})
	return enc
}

// CountText returns token count for text using tiktoken when available,
// falling back to a fast UTF-8 rune/word heuristic.
func CountText(text string) int {
	if text == "" {
		return 0
	}
	if e := getEncoding(); e != nil {
		return len(e.Encode(text, nil, nil))
	}
	runes := len([]rune(text))
	return int(math.Ceil(float64(runes) / 3.5))
}

// EstimateImageTokens estimates OpenAI vision tile token cost from dimensions.
func EstimateImageTokens(width, height int) int {
	if width <= 0 || height <= 0 {
		return 85
	}
	w, h := float64(width), float64(height)
	if w > 2048 || h > 2048 {
		scale := 2048.0 / math.Max(w, h)
		w *= scale
		h *= scale
	}
	if math.Min(w, h) > 768 {
		scale := 768.0 / math.Min(w, h)
		w *= scale
		h *= scale
	}
	tilesX := int(math.Ceil(w / 512.0))
	tilesY := int(math.Ceil(h / 512.0))
	return 85 + 170*tilesX*tilesY
}

// ExtractTextFromContent flattens OpenAI/Anthropic string or content-part array into text.
func ExtractTextFromContent(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		var parts []string
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if t, ok := m["text"].(string); ok && t != "" {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}
