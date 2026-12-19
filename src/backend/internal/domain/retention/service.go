package retention

import (
	"context"

	"chatgpt2api/internal/domain/calllog"
	"chatgpt2api/internal/domain/imagestorage"
)

type Service struct {
	logSvc *calllog.Service
	imgSvc *imagestorage.Service
}

func NewService(logSvc *calllog.Service, imgSvc *imagestorage.Service) *Service {
	return &Service{logSvc: logSvc, imgSvc: imgSvc}
}

func (s *Service) Execute(ctx context.Context, logHours, imgHours *int, dryRun bool) map[string]any {
	logRes := s.logSvc.RetentionCleanup(logHours, dryRun)
	imgRes := s.imgSvc.RetentionCleanup(ctx, imgHours, dryRun)

	logRem, _ := logRes["removed"].(int64)
	imgRem, _ := imgRes["removed"].(int)
	logBytes, _ := logRes["removed_size_bytes"].(int64)
	imgBytes, _ := imgRes["removed_size_bytes"].(int64)

	return map[string]any{
		"dry_run":          dryRun,
		"logs":             logRes,
		"images":           imgRes,
		"total_removed":    logRem + int64(imgRem),
		"total_size_bytes": logBytes + imgBytes,
	}
}
