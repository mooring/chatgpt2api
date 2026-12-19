package metrics

import (
	"errors"
	"math"
	"sync"
	"time"

	"gorm.io/gorm"

	"chatgpt2api/internal/config"
	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/account"
	"chatgpt2api/internal/domain/monitor"
	"chatgpt2api/internal/domain/settings"
)

type Service struct {
	db                *database.Database
	settingsSvc       *settings.Service
	accountSvc        *account.Service
	monitorSvc        *monitor.Service
	imgStorageStatsFn func() map[string]any
	mu                sync.Mutex
}

func NewService(db *database.Database, settingsSvc *settings.Service, accountSvc *account.Service, monitorSvc *monitor.Service) *Service {
	return &Service{
		db:          db,
		settingsSvc: settingsSvc,
		accountSvc:  accountSvc,
		monitorSvc:  monitorSvc,
	}
}

func (s *Service) SetImageStorageStatsProvider(fn func() map[string]any) {
	s.mu.Lock()
	s.imgStorageStatsFn = fn
	s.mu.Unlock()
}

// SyncIncremental advances the 30-day hourly metric projection from newly inserted CallRecords.
func (s *Service) SyncIncremental() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	return s.db.GORM.Transaction(func(tx *gorm.DB) error {
		var state database.DashboardMetricState
		err := tx.Where("id = ?", "default").First(&state).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			state = database.DashboardMetricState{
				ID:             "default",
				SchemaVersion:  1,
				CallGeneration: 1,
				LastCallSeq:    0,
				LastSyncedAt:   now,
			}
			if err := tx.Create(&state).Error; err != nil {
				return err
			}
		} else if err != nil {
			return err
		}

		var records []database.CallRecord
		if err := tx.Where("seq > ?", state.LastCallSeq).Order("seq asc").Limit(5000).Find(&records).Error; err != nil {
			return err
		}
		if len(records) == 0 {
			state.LastSyncedAt = now
			return tx.Save(&state).Error
		}

		hourlyDelta := map[string]*database.DashboardMetricHourly{}
		modelDelta := map[string]*database.DashboardMetricModelHourly{}
		var maxSeq uint64 = state.LastCallSeq

		for _, r := range records {
			if r.Seq > maxSeq {
				maxSeq = r.Seq
			}
			bucket := r.Timestamp.UTC().Truncate(time.Hour).Format(time.RFC3339)
			h, ok := hourlyDelta[bucket]
			if !ok {
				h = &database.DashboardMetricHourly{BucketHour: bucket, UpdatedAt: now}
				hourlyDelta[bucket] = h
			}
			h.TotalCalls++
			if r.Status == "success" {
				h.SuccessCalls++
				h.SuccessDurMsSum += r.DurationMs
				if r.Model != "" {
					mk := bucket + "|" + r.Model
					mh, ok := modelDelta[mk]
					if !ok {
						mh = &database.DashboardMetricModelHourly{BucketHour: bucket, Model: r.Model, UpdatedAt: now}
						modelDelta[mk] = mh
					}
					mh.SuccessCalls++
					mh.SuccessDurMsSum += r.DurationMs
				}
			} else if r.Status == "text_review" {
				h.TextReviewCalls++
			} else {
				h.ErrorCalls++
			}
			if r.AccountSwitched {
				h.SwitchedCalls++
				if r.Status == "success" {
					h.SwitchedSuccessCalls++
				}
			}
			switch r.CallType {
			case "image":
				h.ImageCalls++
			case "search":
				h.SearchCalls++
			default:
				h.ChatCalls++
			}
		}

		for _, delta := range hourlyDelta {
			var existing database.DashboardMetricHourly
			err := tx.Where("bucket_hour = ?", delta.BucketHour).First(&existing).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				if err := tx.Create(delta).Error; err != nil {
					return err
				}
			} else if err == nil {
				existing.TotalCalls += delta.TotalCalls
				existing.SuccessCalls += delta.SuccessCalls
				existing.ErrorCalls += delta.ErrorCalls
				existing.TextReviewCalls += delta.TextReviewCalls
				existing.SwitchedCalls += delta.SwitchedCalls
				existing.SwitchedSuccessCalls += delta.SwitchedSuccessCalls
				existing.ChatCalls += delta.ChatCalls
				existing.ImageCalls += delta.ImageCalls
				existing.SearchCalls += delta.SearchCalls
				existing.SuccessDurMsSum += delta.SuccessDurMsSum
				existing.UpdatedAt = now
				if err := tx.Save(&existing).Error; err != nil {
					return err
				}
			} else {
				return err
			}
		}

		for _, delta := range modelDelta {
			var existing database.DashboardMetricModelHourly
			err := tx.Where("bucket_hour = ? AND model = ?", delta.BucketHour, delta.Model).First(&existing).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				if err := tx.Create(delta).Error; err != nil {
					return err
				}
			} else if err == nil {
				existing.SuccessCalls += delta.SuccessCalls
				existing.SuccessDurMsSum += delta.SuccessDurMsSum
				existing.UpdatedAt = now
				if err := tx.Save(&existing).Error; err != nil {
					return err
				}
			} else {
				return err
			}
		}

		// Retain only 30 days of hourly aggregates
		cutoff := now.Add(-30 * 24 * time.Hour).Truncate(time.Hour).Format(time.RFC3339)
		_ = tx.Where("bucket_hour < ?", cutoff).Delete(&database.DashboardMetricHourly{}).Error
		_ = tx.Where("bucket_hour < ?", cutoff).Delete(&database.DashboardMetricModelHourly{}).Error

		state.LastCallSeq = maxSeq
		state.LastSyncedAt = now
		return tx.Save(&state).Error
	})
}

func (s *Service) BuildDashboard() map[string]any {
	_ = s.SyncIncremental()

	now := time.Now().UTC()
	var hourlyRows []database.DashboardMetricHourly
	var modelRows []database.DashboardMetricModelHourly
	_ = s.db.GORM.Find(&hourlyRows).Error
	_ = s.db.GORM.Find(&modelRows).Error

	hourlyByKey := make(map[string]database.DashboardMetricHourly, len(hourlyRows))
	for _, r := range hourlyRows {
		hourlyByKey[r.BucketHour] = r
	}
	modelByBucket := map[string][]database.DashboardMetricModelHourly{}
	for _, r := range modelRows {
		modelByBucket[r.BucketHour] = append(modelByBucket[r.BucketHour], r)
	}

	ranges := map[string]any{
		"24h": buildRange("24h", now, 24, time.Hour, hourlyByKey, modelByBucket),
		"7d":  buildRange("7d", now, 7, 24*time.Hour, hourlyByKey, modelByBucket),
		"30d": buildRange("30d", now, 30, 24*time.Hour, hourlyByKey, modelByBucket),
	}

	accSummary := s.accountSvc.DashboardSummary()
	cfg := s.settingsSvc.Get()
	imgMode := "local"
	if cfg.ImageStorage.Enabled {
		imgMode = cfg.ImageStorage.Mode
	}

	dbDesc := "SQLite3"
	switch s.db.Dialect {
	case database.DialectPostgres:
		dbDesc = "PostgreSQL"
	case database.DialectMySQL:
		dbDesc = "MySQL"
	}

	var state database.DashboardMetricState
	_ = s.db.GORM.Where("id = ?", "default").First(&state).Error
	lastSynced := now.Format(time.RFC3339)
	if !state.LastSyncedAt.IsZero() {
		lastSynced = state.LastSyncedAt.UTC().Format(time.RFC3339)
	}

	imgStorageView := map[string]any{
		"enabled":          cfg.ImageStorage.Enabled,
		"mode":             imgMode,
		"status":           "not_checked",
		"available":        nil,
		"image_count":      nil,
		"image_size_bytes": nil,
	}
	s.mu.Lock()
	statsFn := s.imgStorageStatsFn
	s.mu.Unlock()
	if statsFn != nil {
		if st := statsFn(); st != nil {
			imgStorageView["status"] = "ok"
			imgStorageView["available"] = true
			imgStorageView["image_count"] = st["image_count"]
			imgStorageView["image_size_bytes"] = st["image_size_bytes"]
		}
	}

	return map[string]any{
		"status":  "ok",
		"healthy": true,
		"version": config.Version,
		"meta": map[string]any{
			"schema_version":   5,
			"generated_at":     now.Format(time.RFC3339),
			"available_ranges": []string{"24h", "7d", "30d"},
		},
		"metrics": map[string]any{
			"status":           "ready",
			"ready":            true,
			"stale":            false,
			"source":           "application_database",
			"source_revision":  nil,
			"last_ingested_at": lastSynced,
			"freshness_ms":     0,
			"checkpoint_at":    lastSynced,
			"failure_reason":   nil,
			"retention_days":   30,
		},
		"runtime": s.monitorSvc.RuntimeSnapshot(),
		"operations": map[string]any{
			"active_requests": s.monitorSvc.ActiveCount(),
		},
		"accounts": accSummary,
		"storage": map[string]any{
			"application_database": map[string]any{
				"type":         "database",
				"db_type":      string(s.db.Dialect),
				"description":  dbDesc,
				"database_url": database.DisplayURL(s.db.RawURL),
			},
			"image_storage": imgStorageView,
		},
		"ranges": ranges,
	}
}

func buildRange(
	name string,
	now time.Time,
	count int,
	step time.Duration,
	hourly map[string]database.DashboardMetricHourly,
	modelHourly map[string][]database.DashboardMetricModelHourly,
) map[string]any {
	unit := "hour"
	endAnchor := now.Truncate(time.Hour).Add(time.Hour)
	if step >= 24*time.Hour {
		unit = "day"
		endAnchor = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).Add(24 * time.Hour)
	}
	startAnchor := endAnchor.Add(-time.Duration(count) * step)

	buckets := make([]map[string]any, 0, count)
	labels := make([]string, 0, count)
	successArr := make([]int64, 0, count)
	failArr := make([]int64, 0, count)
	rateArr := make([]*float64, 0, count)
	switchArr := make([]int64, 0, count)
	modelCounts := map[string][]int64{}
	modelAvgDur := map[string][]*float64{}

	var totalAll, successAll, failAll, switchAll, switchSuccAll, durSumAll int64

	for i := 0; i < count; i++ {
		bStart := startAnchor.Add(time.Duration(i) * step)
		bEnd := bStart.Add(step)
		lbl := bStart.Format("15:04")
		if unit == "day" {
			lbl = bStart.Format("01-02")
		}
		var bTotal, bSucc, bFail, bSwitch, bSwitchSucc, bDurSum int64
		mSucc := map[string]int64{}
		mDur := map[string]int64{}

		for cur := bStart; cur.Before(bEnd); cur = cur.Add(time.Hour) {
			key := cur.Format(time.RFC3339)
			if h, ok := hourly[key]; ok {
				bTotal += h.TotalCalls
				bSucc += h.SuccessCalls
				bFail += h.ErrorCalls
				bSwitch += h.SwitchedCalls
				bSwitchSucc += h.SwitchedSuccessCalls
				bDurSum += h.SuccessDurMsSum
			}
			for _, mh := range modelHourly[key] {
				mSucc[mh.Model] += mh.SuccessCalls
				mDur[mh.Model] += mh.SuccessDurMsSum
			}
		}

		totalAll += bTotal
		successAll += bSucc
		failAll += bFail
		switchAll += bSwitch
		switchSuccAll += bSwitchSucc
		durSumAll += bDurSum

		var sr *float64
		if bTotal > 0 {
			v := math.Round(float64(bSucc)*1000/float64(bTotal)) / 10
			sr = &v
		}
		var avgD *float64
		if bSucc > 0 {
			v := math.Round(float64(bDurSum)*10/float64(bSucc)) / 10
			avgD = &v
		}

		labels = append(labels, lbl)
		successArr = append(successArr, bSucc)
		failArr = append(failArr, bFail)
		rateArr = append(rateArr, sr)
		switchArr = append(switchArr, bSwitch)

		for m, cnt := range mSucc {
			if _, ok := modelCounts[m]; !ok {
				modelCounts[m] = make([]int64, count)
				modelAvgDur[m] = make([]*float64, count)
			}
			modelCounts[m][i] = cnt
			if cnt > 0 {
				v := math.Round(float64(mDur[m])*10/float64(cnt)) / 10
				modelAvgDur[m][i] = &v
			}
		}

		var bSwitchRate *float64
		if bSwitch > 0 {
			v := math.Round(float64(bSwitchSucc)*1000/float64(bSwitch)) / 10
			bSwitchRate = &v
		}
		buckets = append(buckets, map[string]any{
			"label":                   lbl,
			"start_at":                bStart.Format(time.RFC3339),
			"end_at":                  bEnd.Format(time.RFC3339),
			"total_calls":             bTotal,
			"success_calls":           bSucc,
			"final_failed_calls":      bFail,
			"success_rate":            sr,
			"avg_success_duration_ms": avgD,
			"switch_count":            bSwitch,
			"switch_recovered":        bSwitchSucc,
			"switch_recovery_rate":    bSwitchRate,
		})
	}

	var totRate, totDur, totSwitchRate *float64
	if totalAll > 0 {
		v := math.Round(float64(successAll)*1000/float64(totalAll)) / 10
		totRate = &v
	}
	if successAll > 0 {
		v := math.Round(float64(durSumAll)*10/float64(successAll)) / 10
		totDur = &v
	}
	if switchAll > 0 {
		v := math.Round(float64(switchSuccAll)*1000/float64(switchAll)) / 10
		totSwitchRate = &v
	}

	return map[string]any{
		"time_range": name,
		"window": map[string]any{
			"requested":    name,
			"start_at":     startAnchor.Format(time.RFC3339),
			"end_at":       endAnchor.Format(time.RFC3339),
			"bucket_unit":  unit,
			"bucket_count": count,
		},
		"totals": map[string]any{
			"total":                   totalAll,
			"success":                 successAll,
			"final_failed":            failAll,
			"success_rate":            totRate,
			"avg_success_duration_ms": totDur,
		},
		"switching": map[string]any{
			"requests":      switchAll,
			"count":         switchAll,
			"recovered":     switchSuccAll,
			"recovery_rate": totSwitchRate,
		},
		"buckets": buckets,
		"trend": map[string]any{
			"labels":                        labels,
			"success_requests":              successArr,
			"final_failed_requests":         failArr,
			"success_rate":                  rateArr,
			"switch_count":                  switchArr,
			"model_success_requests":        modelCounts,
			"model_avg_success_duration_ms": modelAvgDur,
		},
	}
}
