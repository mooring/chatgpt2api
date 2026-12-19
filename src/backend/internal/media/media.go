package media

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"regexp"
	"strconv"
	"strings"

	"github.com/HugoSmits86/nativewebp"
	"github.com/disintegration/imaging"
	_ "golang.org/x/image/webp"
)

const (
	MaxTargetDimension = 8192
	MaxSVGBytes        = 2 << 20 // 2MB
	ThumbnailSize      = 320
)

var (
	sizeRe         = regexp.MustCompile(`^(\d{2,5})\s*[xX]\s*(\d{2,5})$`)
	ErrInvalidSVG  = errors.New("invalid or unsafe SVG content")
	ErrUnsupported = errors.New("unsupported image format")
)

func IsGIF(data []byte) bool {
	return bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a"))
}

func IsSVG(data []byte) bool {
	trimmed := strings.TrimSpace(string(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))))
	return strings.HasPrefix(trimmed, "<svg") || (strings.HasPrefix(trimmed, "<?xml") && strings.Contains(trimmed, "<svg"))
}

// DetectFormatAndSize decodes dimensions and format ("png", "jpeg", "gif", "webp", "svg").
func DetectFormatAndSize(data []byte) (format string, width int, height int, err error) {
	if len(data) == 0 {
		return "", 0, 0, ErrUnsupported
	}
	if IsSVG(data) {
		return "svg", 0, 0, nil
	}
	cfg, fmtName, decErr := image.DecodeConfig(bytes.NewReader(data))
	if decErr != nil {
		return "", 0, 0, decErr
	}
	return strings.ToLower(fmtName), cfg.Width, cfg.Height, nil
}

func MimeAndExt(format string) (mimeType, ext string) {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "jpg", "jpeg":
		return "image/jpeg", ".jpg"
	case "webp":
		return "image/webp", ".webp"
	case "gif":
		return "image/gif", ".gif"
	case "svg":
		return "image/svg+xml", ".svg"
	default:
		return "image/png", ".png"
	}
}

func ParseTargetSize(sizeStr string) (w, h int, ok bool) {
	s := strings.TrimSpace(strings.ToLower(sizeStr))
	if s == "" || s == "auto" {
		return 0, 0, false
	}
	m := sizeRe.FindStringSubmatch(s)
	if len(m) != 3 {
		return 0, 0, false
	}
	w, _ = strconv.Atoi(m[1])
	h, _ = strconv.Atoi(m[2])
	if w < 16 || h < 16 || w > MaxTargetDimension || h > MaxTargetDimension {
		return 0, 0, false
	}
	return w, h, true
}

// UpscaleIfNeeded resizes raster images up to requestedSize using pure Go
// Lanczos3 or CatmullRom resampling. GIF and SVG bytes pass through untouched.
func UpscaleIfNeeded(data []byte, requestedSize string, engine string, enabled bool) ([]byte, error) {
	if !enabled || len(data) == 0 || IsGIF(data) || IsSVG(data) {
		return data, nil
	}
	tw, th, ok := ParseTargetSize(requestedSize)
	if !ok {
		return data, nil
	}
	fmtName, sw, sh, err := DetectFormatAndSize(data)
	if err != nil || (sw >= tw && sh >= th) {
		return data, nil
	}

	img, err := imaging.Decode(bytes.NewReader(data), imaging.AutoOrientation(true))
	if err != nil {
		return data, err
	}
	filter := imaging.Lanczos
	if strings.EqualFold(engine, "go_catmullrom") {
		filter = imaging.CatmullRom
	}
	resized := imaging.Resize(img, tw, th, filter)
	return encodeImage(resized, fmtName)
}

// ConvertFormat converts a raster image to the requested output format (png|jpg|jpeg|webp).
// GIF and SVG are never re-encoded through raster pipelines.
func ConvertFormat(data []byte, targetFormat string) ([]byte, string, error) {
	norm := strings.ToLower(strings.TrimSpace(targetFormat))
	if norm == "" {
		f, _, _, err := DetectFormatAndSize(data)
		if err != nil {
			return data, "png", nil
		}
		return data, f, nil
	}
	if norm == "gif" {
		if !IsGIF(data) {
			return nil, "", errors.New("upstream output is not a valid GIF")
		}
		return data, "gif", nil
	}
	if norm == "svg" {
		if err := ValidateStaticSVG(data); err != nil {
			return nil, "", err
		}
		return data, "svg", nil
	}
	if IsGIF(data) || IsSVG(data) {
		return data, norm, nil
	}
	img, err := imaging.Decode(bytes.NewReader(data), imaging.AutoOrientation(true))
	if err != nil {
		return nil, "", err
	}
	out, err := encodeImage(img, norm)
	if err != nil {
		return nil, "", err
	}
	if norm == "jpg" {
		norm = "jpeg"
	}
	return out, norm, nil
}

// GenerateThumbnail creates a 320x320 fitted PNG thumbnail for raster images.
func GenerateThumbnail(data []byte) ([]byte, string, error) {
	if IsSVG(data) {
		if err := ValidateStaticSVG(data); err != nil {
			return nil, "", err
		}
		return data, "image/svg+xml", nil
	}
	img, err := imaging.Decode(bytes.NewReader(data), imaging.AutoOrientation(true))
	if err != nil {
		return nil, "", err
	}
	thumb := imaging.Fit(img, ThumbnailSize, ThumbnailSize, imaging.Lanczos)
	var buf bytes.Buffer
	if err := png.Encode(&buf, thumb); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), "image/png", nil
}

// CompressImage re-encodes raster images (PNG/JPEG) when it reduces byte size.
func CompressImage(data []byte) ([]byte, bool, error) {
	if len(data) == 0 || IsGIF(data) || IsSVG(data) {
		return data, false, nil
	}
	fmtName, _, _, err := DetectFormatAndSize(data)
	if err != nil {
		return data, false, err
	}
	img, err := imaging.Decode(bytes.NewReader(data), imaging.AutoOrientation(true))
	if err != nil {
		return data, false, err
	}
	var buf bytes.Buffer
	switch fmtName {
	case "jpeg", "jpg":
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
			return data, false, err
		}
	case "png":
		enc := png.Encoder{CompressionLevel: png.BestCompression}
		if err := enc.Encode(&buf, img); err != nil {
			return data, false, err
		}
	default:
		return data, false, nil
	}
	if buf.Len() < len(data) {
		return buf.Bytes(), true, nil
	}
	return data, false, nil
}

func encodeImage(img image.Image, format string) ([]byte, error) {
	var buf bytes.Buffer
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "jpg", "jpeg":
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	case "webp":
		if err := nativewebp.Encode(&buf, img, nil); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	default:
		if err := png.Encode(&buf, img); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}
}

// ValidateStaticSVG ensures an SVG payload is bounded, well-formed static XML
// without scripting, event handlers, foreignObject, or remote href references.
func ValidateStaticSVG(data []byte) error {
	if len(data) == 0 || len(data) > MaxSVGBytes {
		return fmt.Errorf("%w: size out of bounds", ErrInvalidSVG)
	}
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = true
	sawRootSVG := false
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidSVG, err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			name := strings.ToLower(t.Name.Local)
			if !sawRootSVG {
				if name != "svg" {
					return fmt.Errorf("%w: root element must be <svg>", ErrInvalidSVG)
				}
				sawRootSVG = true
			}
			switch name {
			case "script", "foreignobject", "iframe", "object", "embed", "audio", "video", "animate", "set":
				return fmt.Errorf("%w: forbidden element <%s>", ErrInvalidSVG, name)
			}
			for _, attr := range t.Attr {
				aname := strings.ToLower(attr.Name.Local)
				aval := strings.ToLower(strings.TrimSpace(attr.Value))
				if strings.HasPrefix(aname, "on") {
					return fmt.Errorf("%w: forbidden event attribute %s", ErrInvalidSVG, aname)
				}
				if strings.Contains(aval, "javascript:") || strings.Contains(aval, "vbscript:") {
					return fmt.Errorf("%w: forbidden script URI", ErrInvalidSVG)
				}
				if (aname == "href" || aname == "src") && (strings.HasPrefix(aval, "http://") || strings.HasPrefix(aval, "https://") || strings.HasPrefix(aval, "//")) {
					return fmt.Errorf("%w: external reference not allowed", ErrInvalidSVG)
				}
			}
		}
	}
	if !sawRootSVG {
		return fmt.Errorf("%w: missing <svg> root", ErrInvalidSVG)
	}
	return nil
}
