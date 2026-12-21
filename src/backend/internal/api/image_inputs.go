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
	"net/url"
	"strconv"
	"strings"
	"time"

	"chatgpt2api/internal/domain/auth"
	"chatgpt2api/internal/domain/imagetask"
	"chatgpt2api/internal/domain/upload"
	"chatgpt2api/internal/upstream/tlsclient"
)

const (
	maxImageInputs      = 16
	maxSingleImageBytes = 50 << 20  // 50MB
	maxTotalImageBytes  = 100 << 20 // 100MB
)

// localImageReader is the gallery storage seam used to resolve reference
// images that already live in local storage (imagestorage.Service).
type localImageReader interface {
	ReadImage(ctx context.Context, rel string) ([]byte, string, string, error)
}

// uploadReader is the reference-upload seam (upload.Service): owner-scoped
// reads of /api/uploads/<name> sources.
type uploadReader interface {
	Read(ownerID string, isAdmin bool, name string) ([]byte, string, error)
}

// imageSourceDeps carries the local lookups used by
// resolveImageSourceString: the gallery reader, the upload reader scoped to
// the caller's identity, plus the configured public BaseURL whose host/path
// prefix identifies local /images/ and /api/uploads/ URLs.
type imageSourceDeps struct {
	local   localImageReader
	uploads uploadReader
	ownerID string
	isAdmin bool
	baseURL string
}

func (d Dependencies) imageSourceDeps(id *auth.Identity) imageSourceDeps {
	deps := imageSourceDeps{baseURL: d.Settings.Get().BaseURL}
	if d.ImageStorage != nil {
		deps.local = d.ImageStorage
	}
	if d.Upload != nil {
		deps.uploads = d.Upload
	}
	if id != nil {
		deps.ownerID = id.ID
		deps.isAdmin = id.IsAdmin()
	}
	return deps
}

func parseImageEditInput(r *http.Request, deps imageSourceDeps, resourceProxyURL string, skipSSLVerify bool) (imagetask.GenerateRequest, error) {
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "multipart/form-data") {
		return parseMultipartImageRequest(r, deps, resourceProxyURL, skipSSLVerify)
	}
	return parseJSONImageRequest(r, deps, resourceProxyURL, skipSSLVerify)
}

func parseMultipartImageRequest(r *http.Request, deps imageSourceDeps, resourceProxyURL string, skipSSLVerify bool) (imagetask.GenerateRequest, error) {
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
	appendImg := func(data []byte, ref string) error {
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
		req.ReferenceImgRefs = append(req.ReferenceImgRefs, ref)
		return nil
	}

	if r.MultipartForm != nil {
		for _, field := range []string{"image", "image[]", "images", "images[]", "mask", "mask[]"} {
			for _, fh := range r.MultipartForm.File[field] {
				data, err := readMultipartFileBounded(fh, maxSingleImageBytes)
				if err != nil {
					return imagetask.GenerateRequest{}, err
				}
				if err := appendImg(data, ""); err != nil {
					return imagetask.GenerateRequest{}, err
				}
			}
			for _, val := range r.MultipartForm.Value[field] {
				data, ref, err := resolveImageSourceStringRef(r.Context(), val, deps, resourceProxyURL, skipSSLVerify)
				if err != nil {
					return imagetask.GenerateRequest{}, err
				}
				if err := appendImg(data, ref); err != nil {
					return imagetask.GenerateRequest{}, err
				}
			}
		}
		for _, field := range []string{"image_url", "image_url[]"} {
			for _, val := range r.MultipartForm.Value[field] {
				data, ref, err := resolveImageSourceStringRef(r.Context(), val, deps, resourceProxyURL, skipSSLVerify)
				if err != nil {
					return imagetask.GenerateRequest{}, err
				}
				if err := appendImg(data, ref); err != nil {
					return imagetask.GenerateRequest{}, err
				}
			}
		}
	}
	return req, nil
}

func parseJSONImageRequest(r *http.Request, deps imageSourceDeps, resourceProxyURL string, skipSSLVerify bool) (imagetask.GenerateRequest, error) {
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
		data, ref, err := resolveImageSourceStringRef(r.Context(), src, deps, resourceProxyURL, skipSSLVerify)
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
		req.ReferenceImgRefs = append(req.ReferenceImgRefs, ref)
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

// localGalleryRelPath reports whether raw references an image already in
// local gallery storage: "/images/<rel>", the same under the configured
// BaseURL path prefix, or an absolute URL on the BaseURL host. A URL on any
// other host is never treated as local, even if its path contains /images/.
func localGalleryRelPath(raw, baseURL string) (string, bool) {
	return localPrefixedPath(raw, baseURL, "/images/")
}

// localUploadName reports whether raw references a reference upload:
// "/api/uploads/<name>", the same under the BaseURL path prefix, or an
// absolute URL on the BaseURL host. claimed is true when the path sits
// under the uploads prefix at all (even with an invalid/traversal name),
// so callers error instead of falling back to base64/external handling.
func localUploadName(raw, baseURL string) (name string, claimed bool) {
	rest, ok := localPrefixedPath(raw, baseURL, upload.URLPrefix)
	if !ok {
		return "", false
	}
	if !upload.ValidName(rest) {
		return "", true
	}
	return rest, true
}

func localPrefixedPath(raw, baseURL, segment string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", false
	}
	if u.Scheme != "" && !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return "", false
	}
	var base *url.URL
	if strings.TrimSpace(baseURL) != "" {
		base, _ = url.Parse(strings.TrimSpace(baseURL))
	}
	if u.Host != "" && (base == nil || !strings.EqualFold(u.Host, base.Host)) {
		return "", false
	}
	prefixes := []string{segment}
	if base != nil {
		if prefix := strings.TrimRight(base.Path, "/"); prefix != "" {
			prefixes = []string{prefix + segment, segment}
		}
	}
	for _, prefix := range prefixes {
		if strings.HasPrefix(u.Path, prefix) {
			if rel := strings.TrimPrefix(u.Path, prefix); rel != "" {
				return rel, true
			}
		}
	}
	return "", false
}

func resolveImageSourceString(ctx context.Context, raw string, deps imageSourceDeps, resourceProxyURL string, skipSSLVerify bool) ([]byte, error) {
	data, _, err := resolveImageSourceStringRef(ctx, raw, deps, resourceProxyURL, skipSSLVerify)
	return data, err
}

// resolveImageSourceStringRef additionally returns the upload URL ref when
// the source was a local /api/uploads/<name> reference, so image tasks can
// persist the ref instead of base64 bytes. dataUrl, external URL and
// gallery sources return an empty ref and keep their existing behavior.
func resolveImageSourceStringRef(ctx context.Context, raw string, deps imageSourceDeps, resourceProxyURL string, skipSSLVerify bool) ([]byte, string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, "", nil
	}
	if name, claimed := localUploadName(s, deps.baseURL); claimed {
		if name == "" {
			return nil, "", errors.New("无效的参考图上传地址")
		}
		if deps.uploads == nil {
			return nil, "", errors.New("上传存储不可用，无法读取参考图")
		}
		data, _, err := deps.uploads.Read(deps.ownerID, deps.isAdmin, name)
		if err != nil {
			return nil, "", fmt.Errorf("读取上传参考图失败: %w", err)
		}
		return data, upload.URLForName(name), nil
	}
	if rel, ok := localGalleryRelPath(s, deps.baseURL); ok {
		if deps.local == nil {
			return nil, "", errors.New("本地图片存储不可用，无法读取参考图")
		}
		data, _, _, err := deps.local.ReadImage(ctx, rel)
		if err != nil {
			return nil, "", fmt.Errorf("读取本地参考图失败: %w", err)
		}
		return data, "", nil
	}
	if strings.HasPrefix(strings.ToLower(s), "http://") || strings.HasPrefix(strings.ToLower(s), "https://") {
		data, _, err := tlsclient.FetchBounded(ctx, s, maxSingleImageBytes, 30*time.Second, strings.TrimSpace(resourceProxyURL), skipSSLVerify)
		if err != nil {
			return nil, "", fmt.Errorf("下载参考图失败: %w", err)
		}
		return data, "", nil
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
			return nil, "", errors.New("无法解码 Base64 图片输入")
		}
	}
	return decoded, "", nil
}

// expandUploadSourceString rewrites a local /api/uploads/<name> source to a
// data URL by reading the caller's upload; other strings pass through.
// Chat/responses/messages/editable-file entry points accept the same upload
// URLs as image generation, but their downstream contracts carry data URLs.
func expandUploadSourceString(raw string, deps imageSourceDeps) (string, error) {
	name, claimed := localUploadName(raw, deps.baseURL)
	if !claimed {
		return raw, nil
	}
	if name == "" {
		return "", errors.New("无效的参考图上传地址")
	}
	if deps.uploads == nil {
		return "", errors.New("上传存储不可用，无法读取参考图")
	}
	data, contentType, err := deps.uploads.Read(deps.ownerID, deps.isAdmin, name)
	if err != nil {
		return "", fmt.Errorf("读取上传参考图失败: %w", err)
	}
	return "data:" + contentType + ";base64," + base64.StdEncoding.EncodeToString(data), nil
}

// expandUploadSourcesInValue recursively rewrites upload URL strings inside
// decoded JSON request bodies (maps/slices) in place.
func expandUploadSourcesInValue(value any, deps imageSourceDeps) error {
	switch v := value.(type) {
	case map[string]any:
		for key, item := range v {
			if str, ok := item.(string); ok {
				expanded, err := expandUploadSourceString(str, deps)
				if err != nil {
					return err
				}
				v[key] = expanded
				continue
			}
			if err := expandUploadSourcesInValue(item, deps); err != nil {
				return err
			}
		}
	case []any:
		for i, item := range v {
			if str, ok := item.(string); ok {
				expanded, err := expandUploadSourceString(str, deps)
				if err != nil {
					return err
				}
				v[i] = expanded
				continue
			}
			if err := expandUploadSourcesInValue(item, deps); err != nil {
				return err
			}
		}
	case []map[string]any:
		for _, item := range v {
			if err := expandUploadSourcesInValue(item, deps); err != nil {
				return err
			}
		}
	}
	return nil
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
