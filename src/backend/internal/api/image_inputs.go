package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"

	"chatgpt2api/internal/domain/imagetask"
	"chatgpt2api/internal/upstream/tlsclient"
)

const (
	maxImageInputs      = 16
	maxSingleImageBytes = 50 << 20  // 50MB
	maxTotalImageBytes  = 100 << 20 // 100MB
)

func parseImageEditInput(r *http.Request, resourceProxyURL string, skipSSLVerify bool) (imagetask.GenerateRequest, error) {
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "multipart/form-data") {
		return parseMultipartImageRequest(r, resourceProxyURL, skipSSLVerify)
	}
	return parseJSONImageRequest(r, resourceProxyURL, skipSSLVerify)
}

func parseMultipartImageRequest(r *http.Request, resourceProxyURL string, skipSSLVerify bool) (imagetask.GenerateRequest, error) {
	if err := r.ParseMultipartForm(maxTotalImageBytes); err != nil {
		return imagetask.GenerateRequest{}, fmt.Errorf("解析 multipart 表单失败: %w", err)
	}
	n, _ := strconv.Atoi(r.FormValue("n"))
	fc, _ := strconv.Atoi(r.FormValue("frame_count"))
	fd, _ := strconv.Atoi(r.FormValue("frame_duration_ms"))
	stream := strings.EqualFold(r.FormValue("stream"), "true") || r.FormValue("stream") == "1"

	req := imagetask.GenerateRequest{
		ClientTaskID:    r.FormValue("client_task_id"),
		Prompt:          r.FormValue("prompt"),
		Model:           r.FormValue("model"),
		N:               n,
		Size:            r.FormValue("size"),
		Quality:         r.FormValue("quality"),
		OutputFormat:    r.FormValue("output_format"),
		ResponseFormat:  r.FormValue("response_format"),
		FrameCount:      fc,
		FrameDurationMs: fd,
		Stream:          stream,
	}

	var totalBytes int64
	appendImg := func(data []byte) error {
		if len(data) == 0 {
			return nil
		}
		if len(req.ReferenceImgs) >= maxImageInputs {
			return fmt.Errorf("参考图数量超过上限 (%d)", maxImageInputs)
		}
		if int64(len(data)) > maxSingleImageBytes {
			return errors.New("单张参考图超过 50MB 限制")
		}
		if totalBytes+int64(len(data)) > maxTotalImageBytes {
			return errors.New("参考图总大小超过 100MB 限制")
		}
		totalBytes += int64(len(data))
		req.ReferenceImgs = append(req.ReferenceImgs, data)
		return nil
	}

	if r.MultipartForm != nil {
		for _, field := range []string{"image", "image[]", "images", "images[]", "mask", "mask[]"} {
			for _, fh := range r.MultipartForm.File[field] {
				data, err := readMultipartFileBounded(fh, maxSingleImageBytes)
				if err != nil {
					return imagetask.GenerateRequest{}, err
				}
				if err := appendImg(data); err != nil {
					return imagetask.GenerateRequest{}, err
				}
			}
			for _, val := range r.MultipartForm.Value[field] {
				data, err := resolveImageSourceString(r.Context(), val, resourceProxyURL, skipSSLVerify)
				if err != nil {
					return imagetask.GenerateRequest{}, err
				}
				if err := appendImg(data); err != nil {
					return imagetask.GenerateRequest{}, err
				}
			}
		}
		for _, field := range []string{"image_url", "image_url[]"} {
			for _, val := range r.MultipartForm.Value[field] {
				data, err := resolveImageSourceString(r.Context(), val, resourceProxyURL, skipSSLVerify)
				if err != nil {
					return imagetask.GenerateRequest{}, err
				}
				if err := appendImg(data); err != nil {
					return imagetask.GenerateRequest{}, err
				}
			}
		}
	}
	return req, nil
}

func parseJSONImageRequest(r *http.Request, resourceProxyURL string, skipSSLVerify bool) (imagetask.GenerateRequest, error) {
	var raw map[string]any
	limited := io.LimitReader(r.Body, maxTotalImageBytes)
	if err := json.NewDecoder(limited).Decode(&raw); err != nil {
		return imagetask.GenerateRequest{}, fmt.Errorf("无效 JSON 请求体: %w", err)
	}
	if _, hasFileID := raw["file_id"]; hasFileID {
		return imagetask.GenerateRequest{}, errors.New("不支持直接传入 file_id")
	}

	req := imagetask.GenerateRequest{
		ClientTaskID:    strVal(raw["client_task_id"]),
		Prompt:          strVal(raw["prompt"]),
		Model:           strVal(raw["model"]),
		N:               intVal(raw["n"]),
		Size:            strVal(raw["size"]),
		Quality:         strVal(raw["quality"]),
		OutputFormat:    strVal(raw["output_format"]),
		ResponseFormat:  strVal(raw["response_format"]),
		FrameCount:      intVal(raw["frame_count"]),
		FrameDurationMs: intVal(raw["frame_duration_ms"]),
		Stream:          boolVal(raw["stream"]),
	}

	var sources []string
	for _, key := range []string{"image", "images", "image_url", "mask"} {
		if val, ok := raw[key]; ok {
			extracted, err := extractImageSourceStrings(val)
			if err != nil {
				return imagetask.GenerateRequest{}, err
			}
			sources = append(sources, extracted...)
		}
	}

	var totalBytes int64
	for _, src := range sources {
		if len(req.ReferenceImgs) >= maxImageInputs {
			return imagetask.GenerateRequest{}, fmt.Errorf("参考图数量超过上限 (%d)", maxImageInputs)
		}
		data, err := resolveImageSourceString(r.Context(), src, resourceProxyURL, skipSSLVerify)
		if err != nil {
			return imagetask.GenerateRequest{}, err
		}
		if int64(len(data)) > maxSingleImageBytes {
			return imagetask.GenerateRequest{}, errors.New("单张参考图超过 50MB 限制")
		}
		if totalBytes+int64(len(data)) > maxTotalImageBytes {
			return imagetask.GenerateRequest{}, errors.New("参考图总大小超过 100MB 限制")
		}
		totalBytes += int64(len(data))
		req.ReferenceImgs = append(req.ReferenceImgs, data)
	}
	return req, nil
}

func readMultipartFileBounded(fh *multipart.FileHeader, maxBytes int64) ([]byte, error) {
	f, err := fh.Open()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errors.New("上传图片超过大小限制")
	}
	return data, nil
}

func extractImageSourceStrings(v any) ([]string, error) {
	switch tv := v.(type) {
	case string:
		if strings.TrimSpace(tv) != "" {
			return []string{strings.TrimSpace(tv)}, nil
		}
	case []any:
		var out []string
		for _, item := range tv {
			sub, err := extractImageSourceStrings(item)
			if err != nil {
				return nil, err
			}
			out = append(out, sub...)
		}
		return out, nil
	case map[string]any:
		if _, hasFileID := tv["file_id"]; hasFileID {
			return nil, errors.New("不支持 file_id 图片来源")
		}
		for _, k := range []string{"url", "image_url", "b64_json", "data"} {
			if sub, ok := tv[k]; ok {
				return extractImageSourceStrings(sub)
			}
		}
	}
	return nil, nil
}

func resolveImageSourceString(ctx context.Context, raw, resourceProxyURL string, skipSSLVerify bool) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	if strings.HasPrefix(strings.ToLower(s), "http://") || strings.HasPrefix(strings.ToLower(s), "https://") {
		data, _, err := tlsclient.FetchBounded(ctx, s, maxSingleImageBytes, 30*time.Second, strings.TrimSpace(resourceProxyURL), skipSSLVerify)
		if err != nil {
			return nil, fmt.Errorf("下载参考图失败: %w", err)
		}
		return data, nil
	}
	if strings.HasPrefix(strings.ToLower(s), "data:") {
		if idx := strings.IndexByte(s, ','); idx >= 0 {
			s = s[idx+1:]
		}
	}
	decoded, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(s)
		if err != nil {
			return nil, errors.New("无法解码 Base64 图片输入")
		}
	}
	return decoded, nil
}

func strVal(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func intVal(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case string:
		i, _ := strconv.Atoi(strings.TrimSpace(n))
		return i
	default:
		return 0
	}
}

func boolVal(v any) bool {
	switch b := v.(type) {
	case bool:
		return b
	case string:
		return strings.EqualFold(b, "true") || b == "1"
	default:
		return false
	}
}
