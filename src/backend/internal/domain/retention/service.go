package retention

import (
	"context"
	"time"

	"chatgpt2api/internal/domain/calllog"
	"chatgpt2api/internal/domain/imagestorage"
	"chatgpt2api/internal/domain/upload"
)

type Service struct {
	logSvc    *calllog.Service
	imgSvc    *imagestorage.Service
	uploadSvc *upload.Service
}

func NewService(logSvc *calllog.Service, imgSvc *imagestorage.Service) *Service {
	return &Service{logSvc: logSvc, imgSvc: imgSvc}
}

// SetUploadService wires reference-upload TTL cleanup into Execute. Upload
// expiry is independent of the log/image retention settings: uploads always
// expire upload.TTL (7 days) after their last (re-)upload.
func (s *Service) SetUploadService(uploadSvc *upload.Service) {
	s.uploadSvc = uploadSvc
}

func (s *Service) Execute(ctx context.Context, logHours, imgHours *int, dryRun bool) map[string]any {
	logRes := s.logSvc.RetentionCleanup(logHours, dryRun)
	imgRes := s.imgSvc.RetentionCleanup(ctx, imgHours, dryRun)

	logRem, _ := logRes["removed"].(int64)
	imgRem, _ := imgRes["removed"].(int)
	logBytes, _ := logRes["removed_size_bytes"].(int64)
	imgBytes, _ := imgRes["removed_size_bytes"].(int64)

	uploadRes := map[string]any{"enabled": false, "removed": 0, "removed_size_bytes": int64(0)}
	var uploadRem int
	var uploadBytes int64
	if s.uploadSvc != nil {
		removed, removedBytes, err := s.uploadSvc.CleanupExpired(time.Now(), dryRun)
		uploadRem, uploadBytes = removed, removedBytes
		uploadRes = map[string]any{
			"enabled":            true,
			"removed":            removed,
			"removed_size_bytes": removedBytes,
			"ttl_hours":          int(upload.TTL.Hours()),
			"dry_run":            dryRun,
		}
		if err != nil {
			uploadRes["error"] = err.Error()
		}
	}

	return map[string]any{
		"dry_run":          dryRun,
		"logs":             logRes,
		"images":           imgRes,
		"uploads":          uploadRes,
		"total_removed":    logRem + int64(imgRem) + int64(uploadRem),
		"total_size_bytes": logBytes + imgBytes + uploadBytes,
	}
}
