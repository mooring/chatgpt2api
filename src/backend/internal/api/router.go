package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"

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
	"chatgpt2api/internal/protocol/chat"
	"chatgpt2api/internal/webui"
)

type Dependencies struct {
	Auth         *auth.Service
	Settings     *settings.Service
	Catalog      *catalog.Service
	Monitor      *monitor.Service
	Proxy        *proxy.Service
	Account      *account.Service
	RemoteImport *remoteimport.Service
	Chat         *chat.Service
	ImageStorage *imagestorage.Service
	ImageTask    *imagetask.Service
	EditableFile *editablefile.Service
	CallLog      *calllog.Service
	Metrics      *metrics.Service
	Prompt       *prompt.Service
	Backup       *backup.Service
	Retention    *retention.Service
	Upload       *upload.Service
	WebUI        *webui.Handler
}

func NewRouter(d Dependencies) http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	r.Use(middleware.RealIP)
	r.Use(cors.Handler(cors.Options{
		AllowedOrigins:   []string{"*"},
		AllowedMethods:   []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "HEAD"},
		AllowedHeaders:   []string{"*"},
		ExposedHeaders:   []string{"X-Export-Requested", "X-Exported", "X-Skipped"},
		AllowCredentials: false,
		MaxAge:           300,
	}))

	mountSystemRoutes(r, d)
	mountAccountRoutes(r, d)
	mountImageTaskRoutes(r, d)
	mountUploadRoutes(r, d)
	mountPromptRoutes(r, d)
	mountAIRoutes(r, d)

	if d.WebUI != nil {
		r.NotFound(d.WebUI.ServeHTTP)
	}
	return r
}
