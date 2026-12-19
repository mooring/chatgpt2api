package api

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"chatgpt2api/internal/api/httpx"
	"chatgpt2api/internal/domain/imagestorage"
)

const (
	maxImageImportCount      = 32
	maxImageImportSingleRaw  = 16 << 20 // 16MB decoded image
	maxImageImportTotalRaw   = 24 << 20 // 24MB decoded total per request
	maxImageImportDataURL    = 23 << 20 // base64 payload limit before decoding
	maxImageImportRequestRaw = 36 << 20 // request body max
)

func importHistoryImagesHandler(d Dependencies) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Images []string `json:"images"`
		}
		if err := httpx.DecodeJSON(r, &body, maxImageImportRequestRaw); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "无效的图片导入请求")
			return
		}
		if len(body.Images) == 0 {
			httpx.WriteError(w, http.StatusBadRequest, "没有可导入的图片")
			return
		}
		if len(body.Images) > maxImageImportCount {
			httpx.WriteError(w, http.StatusBadRequest, fmt.Sprintf("单次最多导入 %d 张图片", maxImageImportCount))
			return
		}

		images := make([][]byte, 0, len(body.Images))
		decodeErrors := make([]string, 0)
		var totalBytes int64
		for idx, raw := range body.Images {
			data, err := decodeImportImageDataURL(raw)
			if err != nil {
				decodeErrors = append(decodeErrors, fmt.Sprintf("第 %d 张图片：%v", idx+1, err))
				continue
			}
			if int64(len(data)) > maxImageImportSingleRaw {
				decodeErrors = append(decodeErrors, fmt.Sprintf("第 %d 张图片超过 16MB 大小限制", idx+1))
				continue
			}
			totalBytes += int64(len(data))
			if totalBytes > maxImageImportTotalRaw {
				httpx.WriteError(w, http.StatusBadRequest, "单次导入图片总大小超过 24MB 限制")
				return
			}
			images = append(images, data)
		}

		res := d.ImageStorage.ImportImages(r.Context(), images)
		for _, message := range decodeErrors {
			res.Failed++
			res.Items = append(res.Items, imagestorage.ImportImageItem{Status: "failed", Error: message})
		}
		res.Message = formatImportImagesMessage(res)
		httpx.WriteJSON(w, http.StatusOK, res)
	}
}

func decodeImportImageDataURL(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("图片数据为空")
	}
	lower := strings.ToLower(s)
	if !strings.HasPrefix(lower, "data:image/") {
		return nil, errors.New("仅支持 data:image 图片数据")
	}
	comma := strings.IndexByte(s, ',')
	if comma < 0 {
		return nil, errors.New("无效的 data URL")
	}
	if !strings.Contains(strings.ToLower(s[:comma]), ";base64") {
		return nil, errors.New("仅支持 base64 编码的图片 data URL")
	}
	payload := strings.TrimSpace(s[comma+1:])
	if payload == "" {
		return nil, errors.New("图片 base64 内容为空")
	}
	if len(payload) > maxImageImportDataURL {
		return nil, errors.New("单张图片超过大小限制")
	}
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		data, err = base64.RawStdEncoding.DecodeString(payload)
	}
	if err != nil {
		return nil, errors.New("图片 base64 解码失败")
	}
	if len(data) == 0 {
		return nil, errors.New("图片内容为空")
	}
	return data, nil
}

func formatImportImagesMessage(res imagestorage.ImportImagesResult) string {
	message := fmt.Sprintf("导入完成：新增 %d 张，跳过重复 %d 张", res.Imported, res.Duplicated)
	if res.Failed == 0 {
		return message
	}
	failures := make([]string, 0)
	for _, item := range res.Items {
		if item.Error != "" {
			failures = append(failures, item.Error)
		}
	}
	message += fmt.Sprintf("，失败 %d 张", res.Failed)
	if len(failures) > 0 {
		if len(failures) > 3 {
			failures = failures[:3]
		}
		message += "：" + strings.Join(failures, "；")
	}
	return message
}
