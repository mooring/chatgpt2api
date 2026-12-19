package media

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x % 255), G: uint8(y % 255), B: 180, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestUpscaleConvertThumbnailAndSVGValidation(t *testing.T) {
	pngBytes := makeTestPNG(t, 64, 64)

	// Upscale Lanczos3
	up, err := UpscaleIfNeeded(pngBytes, "128x128", "go_lanczos3", true)
	if err != nil {
		t.Fatalf("UpscaleIfNeeded failed: %v", err)
	}
	_, w, h, err := DetectFormatAndSize(up)
	if err != nil || w != 128 || h != 128 {
		t.Fatalf("expected 128x128, got %dx%d err=%v", w, h, err)
	}

	// Convert to JPEG & WebP
	jpgBytes, fmtJ, err := ConvertFormat(pngBytes, "jpeg")
	if err != nil || fmtJ != "jpeg" || len(jpgBytes) == 0 {
		t.Fatalf("convert jpeg failed: %v", err)
	}
	webpBytes, fmtW, err := ConvertFormat(pngBytes, "webp")
	if err != nil || fmtW != "webp" || len(webpBytes) == 0 {
		t.Fatalf("convert webp failed: %v", err)
	}

	// Thumbnail
	thumb, ct, err := GenerateThumbnail(up)
	if err != nil || ct != "image/png" || len(thumb) == 0 {
		t.Fatalf("thumbnail failed: ct=%q err=%v", ct, err)
	}

	// GIF bytes pass through untouched
	fakeGIF := []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
	outGIF, err := UpscaleIfNeeded(fakeGIF, "512x512", "go_lanczos3", true)
	if err != nil || !bytes.Equal(outGIF, fakeGIF) {
		t.Fatal("GIF must remain untouched")
	}

	// Static SVG validation
	goodSVG := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="100" height="100"><circle cx="50" cy="50" r="40" fill="red"/></svg>`)
	if err := ValidateStaticSVG(goodSVG); err != nil {
		t.Fatalf("good SVG rejected: %v", err)
	}
	badSVG := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
	if err := ValidateStaticSVG(badSVG); err == nil {
		t.Fatal("malicious SVG should be rejected")
	}
}
