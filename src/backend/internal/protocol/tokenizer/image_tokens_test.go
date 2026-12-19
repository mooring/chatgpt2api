package tokenizer

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func TestImageTokenCalculations(t *testing.T) {
	if got := CountImageInputTokens(1024, 1024, "low"); got != 415 {
		t.Fatalf("low detail 1024x1024 expected 415, got %d", got)
	}
	if got := CountImageInputTokens(1024, 1024, "auto"); got != 1659 {
		t.Fatalf("auto detail 1024x1024 expected 1659, got %d", got)
	}
	if got := CountGeneratedImageTokens(1024, 1024, "low"); got != 272 {
		t.Fatalf("low quality 1024x1024 expected 272, got %d", got)
	}
	if got := CountGeneratedImageTokens(1024, 1024, "auto"); got != 1056 {
		t.Fatalf("auto quality 1024x1024 expected 1056, got %d", got)
	}
	if got := CountGeneratedImageTokens(1024, 1024, "high"); got != 4160 {
		t.Fatalf("high quality 1024x1024 expected 4160, got %d", got)
	}

	img := image.NewRGBA(image.Rect(0, 0, 512, 512))
	img.Set(0, 0, color.RGBA{R: 120, A: 255})
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	inTokens := CountImageBytesInputTokens([][]byte{buf.Bytes()})
	if inTokens <= 0 {
		t.Fatalf("expected positive input image tokens, got %d", inTokens)
	}

	u := ImageUsage(10, inTokens, 1056)
	if u["input_tokens"] != 10+inTokens || u["output_tokens"] != 1056 || u["total_tokens"] != 10+inTokens+1056 {
		t.Fatalf("unexpected ImageUsage: %+v", u)
	}
	cu := ChatUsageFromImageUsage(u)
	if cu["prompt_tokens"] != 10+inTokens || cu["completion_tokens"] != 1056 {
		t.Fatalf("unexpected ChatUsageFromImageUsage: %+v", cu)
	}
}
