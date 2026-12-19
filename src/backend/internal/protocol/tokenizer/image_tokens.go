package tokenizer

import (
	"math"
	"regexp"
	"strconv"
	"strings"

	"chatgpt2api/internal/media"
)

const (
	defaultImageWidth  = 1024
	defaultImageHeight = 1024
	imagePatchSize     = 32.0
	imagePatchBudget   = 1536
	imageMaxDimension  = 2048.0
	imageInputMult     = 1.62 // gpt-5.4-mini default multiplier matching Python utils/image_tokens.py
)

var imageSizeRe = regexp.MustCompile(`(\d{2,5})\D+(\d{2,5})`)

func ParseImageSize(size string) (int, int) {
	m := imageSizeRe.FindStringSubmatch(strings.TrimSpace(size))
	if len(m) != 3 {
		return defaultImageWidth, defaultImageHeight
	}
	w, err1 := strconv.Atoi(m[1])
	h, err2 := strconv.Atoi(m[2])
	if err1 != nil || err2 != nil || w <= 0 || h <= 0 {
		return defaultImageWidth, defaultImageHeight
	}
	return w, h
}

func patchCount(w, h float64) int {
	return int(math.Ceil(w/imagePatchSize) * math.Ceil(h/imagePatchSize))
}

// CountImageInputTokens computes OpenAI patch-based input image tokens matching utils/image_tokens.py.
func CountImageInputTokens(width, height int, detail string) int {
	if width <= 0 || height <= 0 {
		return 0
	}
	if strings.EqualFold(strings.TrimSpace(detail), "low") {
		return int(math.Ceil(256 * imageInputMult))
	}
	w := float64(width)
	h := float64(height)
	maxSide := math.Max(w, h)
	scale := math.Min(1.0, imageMaxDimension/maxSide)
	rw := w * scale
	rh := h * scale

	if patchCount(rw, rh) > imagePatchBudget {
		shrink := math.Sqrt((imagePatchSize * imagePatchSize * imagePatchBudget) / (rw * rh))
		wu := rw * shrink / imagePatchSize
		hu := rh * shrink / imagePatchSize
		r1, r2 := 1.0, 1.0
		if wu > 0 {
			r1 = math.Floor(wu) / wu
		}
		if hu > 0 {
			r2 = math.Floor(hu) / hu
		}
		adj := shrink * math.Min(r1, r2)
		rw *= adj
		rh *= adj
	}
	patches := patchCount(math.Max(1, rw), math.Max(1, rh))
	if patches > imagePatchBudget {
		patches = imagePatchBudget
	}
	return int(math.Ceil(float64(patches) * imageInputMult))
}

// CountImageBytesInputTokens estimates total input image tokens across raw uploaded reference images.
func CountImageBytesInputTokens(images [][]byte) int {
	total := 0
	for _, raw := range images {
		if len(raw) == 0 {
			continue
		}
		_, w, h, err := media.DetectFormatAndSize(raw)
		if err != nil || w <= 0 || h <= 0 {
			w, h = defaultImageWidth, defaultImageHeight
		}
		total += CountImageInputTokens(w, h, "auto")
	}
	return total
}

// CountGeneratedImageTokens computes output image tokens based on dimensions and quality.
func CountGeneratedImageTokens(width, height int, quality string) int {
	if width <= 0 || height <= 0 {
		width, height = defaultImageWidth, defaultImageHeight
	}
	patches := float64(patchCount(float64(width), float64(height)))
	switch strings.ToLower(strings.TrimSpace(quality)) {
	case "low":
		return int(math.Ceil(patches * 17.0 / 64.0))
	case "high", "hd":
		return int(math.Ceil(patches * 65.0 / 16.0))
	default:
		return int(math.Ceil(patches * 33.0 / 32.0))
	}
}

// ImageUsage builds an OpenAI Images API usage object.
func ImageUsage(inputTextTokens, inputImageTokens, outputImageTokens int) map[string]any {
	if inputTextTokens < 0 {
		inputTextTokens = 0
	}
	if inputImageTokens < 0 {
		inputImageTokens = 0
	}
	if outputImageTokens < 0 {
		outputImageTokens = 0
	}
	inTotal := inputTextTokens + inputImageTokens
	outTotal := outputImageTokens
	return map[string]any{
		"input_tokens":  inTotal,
		"output_tokens": outTotal,
		"total_tokens":  inTotal + outTotal,
		"input_tokens_details": map[string]int{
			"text_tokens":   inputTextTokens,
			"image_tokens":  inputImageTokens,
			"cached_tokens": 0,
		},
		"output_tokens_details": map[string]int{
			"text_tokens":      0,
			"image_tokens":     outputImageTokens,
			"reasoning_tokens": 0,
		},
	}
}

// ChatUsageFromImageUsage converts an Images API usage object into Chat Completions usage format.
func ChatUsageFromImageUsage(usage map[string]any) map[string]any {
	inTotal, _ := usage["input_tokens"].(int)
	outTotal, _ := usage["output_tokens"].(int)
	inDet, _ := usage["input_tokens_details"].(map[string]int)
	outDet, _ := usage["output_tokens_details"].(map[string]int)
	return map[string]any{
		"prompt_tokens":     inTotal,
		"completion_tokens": outTotal,
		"total_tokens":      inTotal + outTotal,
		"prompt_tokens_details": map[string]int{
			"text_tokens":   inDet["text_tokens"],
			"image_tokens":  inDet["image_tokens"],
			"cached_tokens": 0,
		},
		"completion_tokens_details": map[string]int{
			"text_tokens":      outDet["text_tokens"],
			"image_tokens":     outDet["image_tokens"],
			"reasoning_tokens": 0,
		},
	}
}
