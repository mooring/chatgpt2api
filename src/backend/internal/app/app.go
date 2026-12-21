package app

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"chatgpt2api/internal/api"
	"chatgpt2api/internal/config"
	"chatgpt2api/internal/database"
	"chatgpt2api/internal/domain/account"
	"chatgpt2api/internal/domain/auth"
	"chatgpt2api/internal/domain/backup"
	"chatgpt2api/internal/domain/calllog"
	"chatgpt2api/internal/domain/catalog"
	"chatgpt2api/internal/domain/editablefile"
	"chatgpt2api/internal/domain/imagestorage"
	"chatgpt2api/internal/domain/imagetask"
	"chatgpt2api/internal/domain/metrics"
	"chatgpt2api/internal/domain/monitor"
	"chatgpt2api/internal/domain/prompt"
	"chatgpt2api/internal/domain/proxy"
	"chatgpt2api/internal/domain/remoteimport"
	"chatgpt2api/internal/domain/retention"
	"chatgpt2api/internal/domain/settings"
	"chatgpt2api/internal/domain/upload"
	"chatgpt2api/internal/imagedb"
	"chatgpt2api/internal/protocol/chat"
	"chatgpt2api/internal/protocol/filter"
	"chatgpt2api/internal/upstream/chatgpt"
	"chatgpt2api/internal/webui"
)

type App struct {
	Config  *config.BootstrapConfig
	DB      *database.Database
	ImageDB *imagedb.Database
	Handler http.Handler
	Deps    api.Dependencies
	stopCh  chan struct{}
	logger  *slog.Logger
}

func New(cfg *config.BootstrapConfig) (*App, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create DATA_DIR: %w", err)
	}

	var logLevelVar slog.LevelVar
	applyLogLevel := func(lvl string) {
		switch lvl {
		case "debug":
			logLevelVar.Set(slog.LevelDebug)
		case "warning", "warn":
			logLevelVar.Set(slog.LevelWarn)
		case "error":
			logLevelVar.Set(slog.LevelError)
		default:
			logLevelVar.Set(slog.LevelInfo)
		}
	}
	applyLogLevelsList := func(levels []string) {
		minLvl := slog.LevelError
		for _, l := range levels {
			switch l {
			case "debug":
				minLvl = slog.LevelDebug
			case "info":
				if minLvl > slog.LevelInfo {
					minLvl = slog.LevelInfo
				}
			case "warning", "warn":
				if minLvl > slog.LevelWarn {
					minLvl = slog.LevelWarn
				}
			}
		}
		logLevelVar.Set(minLvl)
	}
	applyLogLevel(cfg.LogLevel)
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: &logLevelVar}))

	db, err := database.Open(cfg.DatabaseURL)
	if err != nil {
		return nil, err
	}

	settingsSvc, err := settings.NewService(db.GORM)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	if lvls := settingsSvc.Get().LogLevels; len(lvls) > 0 && cfg.LogLevel == "info" {
		applyLogLevelsList(lvls)
	}
	settingsSvc.OnChange(func(v settings.Values) {
		if len(v.LogLevels) > 0 {
			applyLogLevelsList(v.LogLevels)
		}
	})
	authSvc := auth.NewService(db.GORM, cfg.AuthKey)
	catalogSvc := catalog.NewService(settingsSvc)
	monitorSvc := monitor.NewService(cfg.DataDir)
	proxySvc := proxy.NewService(db.GORM, settingsSvc)
	monitorSvc.SetEgressProvider(proxySvc.ActiveEgressCounts)
	accountSvc := account.NewService(db.GORM, settingsSvc, proxySvc)
	if err := accountSvc.BackfillDeviceIDs(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("backfill account device IDs: %w", err)
	}
	// Image leases do not survive restart: clear inflight counters and
	// fold legacy limited accounts into the image cooldown track.
	if err := accountSvc.ResetImageLeasesOnStartup(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("reset image leases: %w", err)
	}
	upstreamClient := chatgpt.NewClient(settingsSvc)
	accountSvc.SetUpstreamOps(upstreamClient)
	remoteImportSvc := remoteimport.NewService(db.GORM, accountSvc)
	filterSvc := filter.NewService(settingsSvc)
	chatSvc := chat.NewService(settingsSvc, accountSvc, catalogSvc, filterSvc, upstreamClient)

	imageDB, err := imagedb.Open(cfg.DataDir)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	imgStorageSvc, err := imagestorage.NewService(cfg.DataDir, imageDB, settingsSvc)
	if err != nil {
		_ = imageDB.Close()
		_ = db.Close()
		return nil, err
	}
	uploadSvc := upload.NewService(cfg.DataDir)
	imgTaskSvc := imagetask.NewService(imageDB, settingsSvc, accountSvc, catalogSvc, imgStorageSvc, filterSvc, upstreamClient)
	imgTaskSvc.SetUploadStore(uploadSvc)
	imgTaskSvc.SetProxySlotAcquirer(proxySvc.AcquireImageSlot)
	chatSvc.SetImageGenerator(func(ctx context.Context, model, prompt string) (string, string, error) {
		res, err := imgTaskSvc.GenerateSync(ctx, imagetask.GenerateRequest{
			OwnerID:        "responses",
			Mode:           "generate",
			Prompt:         prompt,
			Model:          model,
			N:              1,
			ResponseFormat: "b64_json",
		})
		if err != nil {
			return "", "", err
		}
		if len(res.Assets) == 0 {
			return "", "", fmt.Errorf("未返回图像结果")
		}
		return res.Assets[0].B64JSON, res.Assets[0].URL, nil
	})
	chatSvc.SetConversationImageSaver(func(ctx context.Context, acc database.UpstreamAccount, proxyURL string, fileIDs []string, prompt string) ([]string, error) {
		assets, err := imgTaskSvc.SaveConversationImages(ctx, acc, proxyURL, fileIDs, prompt)
		if err != nil {
			return nil, err
		}
		urls := make([]string, 0, len(assets))
		for _, asset := range assets {
			if strings.TrimSpace(asset.URL) != "" {
				urls = append(urls, asset.URL)
			}
		}
		return urls, nil
	})
	editableSvc, err := editablefile.NewService(db.GORM, cfg.DataDir, settingsSvc, accountSvc, upstreamClient)
	if err != nil {
		_ = imageDB.Close()
		_ = db.Close()
		return nil, err
	}
	callLogSvc := calllog.NewService(db.GORM, settingsSvc)
	metricsSvc := metrics.NewService(db, settingsSvc, accountSvc, monitorSvc)
	metricsSvc.SetImageStorageStatsProvider(imgStorageSvc.StorageStats)
	promptSvc, err := prompt.NewService(db.GORM, cfg.DataDir)
	if err == nil {
		promptSvc.SetProxyProvider(func() string { return settingsSvc.Get().ProxyRuntime.ResourceProxyURL })
		go promptSvc.LocalizeBundled(context.Background())
	}
	if err != nil {
		_ = imageDB.Close()
		_ = db.Close()
		return nil, err
	}
	backupSvc := backup.NewService(db, imageDB, cfg.DataDir, settingsSvc)
	retentionSvc := retention.NewService(callLogSvc, imgStorageSvc)
	retentionSvc.SetUploadService(uploadSvc)
	// Reference uploads expire after 7 days regardless of retention
	// settings: clean once at startup, then on the retention ticker.
	_, _, _ = uploadSvc.CleanupExpired(time.Now(), false)
	webHandler, err := webui.NewHandler(cfg.WebDir)
	if err != nil {
		_ = imageDB.Close()
		_ = db.Close()
		return nil, err
	}

	deps := api.Dependencies{
		Auth:         authSvc,
		Settings:     settingsSvc,
		Catalog:      catalogSvc,
		Monitor:      monitorSvc,
		Proxy:        proxySvc,
		Account:      accountSvc,
		RemoteImport: remoteImportSvc,
		Chat:         chatSvc,
		ImageStorage: imgStorageSvc,
		ImageTask:    imgTaskSvc,
		EditableFile: editableSvc,
		CallLog:      callLogSvc,
		Metrics:      metricsSvc,
		Prompt:       promptSvc,
		Backup:       backupSvc,
		Retention:    retentionSvc,
		Upload:       uploadSvc,
		WebUI:        webHandler,
	}

	return &App{
		Config:  cfg,
		DB:      db,
		ImageDB: imageDB,
		Handler: api.NewRouter(deps),
		Deps:    deps,
		stopCh:  make(chan struct{}),
		logger:  logger,
	}, nil
}

func (a *App) StartBackground() {
	a.Deps.ImageTask.Start()
	_ = a.Deps.Metrics.SyncIncremental()

	// Periodic metrics + account lifecycle + retention + backup scheduler (guarded by DB coordination leases)
	instanceID := "inst-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	go func() {
		metricsTicker := time.NewTicker(time.Minute)
		accountTicker := time.NewTicker(time.Minute)
		retentionTicker := time.NewTicker(30 * time.Minute)
		backupTicker := time.NewTicker(5 * time.Minute)
		defer metricsTicker.Stop()
		defer accountTicker.Stop()
		defer retentionTicker.Stop()
		defer backupTicker.Stop()

		var lastBackup time.Time
		for {
			select {
			case <-a.stopCh:
				return
			case <-metricsTicker.C:
				if a.DB.TryAcquireLease("scheduler:metrics_sync", instanceID, 50*time.Second) {
					_ = a.Deps.Metrics.SyncIncremental()
				}
			case <-accountTicker.C:
				if a.DB.TryAcquireLease("scheduler:account_lifecycle", instanceID, 50*time.Second) {
					a.Deps.Account.RunBackgroundLifecycleMaintenance(context.Background())
				}
			case <-retentionTicker.C:
				if a.DB.TryAcquireLease("scheduler:retention_cleanup", instanceID, 25*time.Minute) {
					_ = a.Deps.Retention.Execute(context.Background(), nil, nil, false)
					_, _ = a.Deps.Account.CleanupAccounts(false, nil, nil)
				}
			case <-backupTicker.C:
				bcfg := a.Deps.Settings.Get().Backup
				if bcfg.Enabled && bcfg.IntervalMinutes > 0 {
					if lastBackup.IsZero() || time.Since(lastBackup) >= time.Duration(bcfg.IntervalMinutes)*time.Minute {
						leaseTTL := time.Duration(bcfg.IntervalMinutes) * time.Minute
						if leaseTTL < 4*time.Minute {
							leaseTTL = 4 * time.Minute
						}
						if a.DB.TryAcquireLease("scheduler:r2_backup", instanceID, leaseTTL) {
							if _, err := a.Deps.Backup.RunBackup(context.Background()); err == nil {
								lastBackup = time.Now()
							}
						}
					}
				}
			}
		}
	}()
}

func (a *App) Shutdown() {
	close(a.stopCh)
	a.Deps.ImageTask.Stop()
	_ = a.Deps.Metrics.SyncIncremental()
	_ = a.ImageDB.Close()
	_ = a.DB.Close()
}
