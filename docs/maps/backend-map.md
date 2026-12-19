# Backend Map

Status: current

The backend is a modular Go application under [`../../src/backend/`](../../src/backend/)
using `net/http` + `chi` and `GORM` (SQLite3 via CGO `mattn/go-sqlite3`,
PostgreSQL, and MySQL). It exposes stable JSON projections and embeds the
production Vue bundle via `go:embed` with optional `--web-dir` override.

## Entry points

- [`src/backend/cmd/chatgpt2api/main.go`](../../src/backend/cmd/chatgpt2api/main.go):
  CLI flags (`--env-file` / `-e`, `--web-dir`, `--version`), signal handling,
  and graceful HTTP shutdown.
- [`src/backend/internal/app/app.go`](../../src/backend/internal/app/app.go):
  dependency wiring, background workers (image task workers, incremental
  dashboard metrics sync, retention cleanup, scheduled R2 backups).
- [`src/backend/internal/api/router.go`](../../src/backend/internal/api/router.go):
  CORS middleware and route assembly:

| Handler module | Surface | Principal owners |
| --- | --- | --- |
| `internal/api/ai.go` | `/v1/models`, `/v1/chat/completions`, `/v1/responses`, `/v1/messages`, `/v1/search`, `/v1/images/*`, `/v1/editable-file-tasks*`, `/v1/ppt/generations`, `/v1/psd/generations`, `/files/*` | `protocol/chat`, `domain/imagetask`, `domain/editablefile`, `domain/catalog` |
| `internal/api/accounts.go` | `/api/auth/users*`, `/api/accounts*`, `/api/account-groups*`, `/api/cpa/*`, `/api/sub2api/*` | `domain/auth`, `domain/account`, `domain/remoteimport` |
| `internal/api/image_tasks.go` | `/api/image-tasks*` | `domain/imagetask` |
| `internal/api/prompts.go` | `/api/prompts`, `/api/admin/prompt-sources*` | `domain/prompt` |
| `internal/api/system.go` | `/version`, `/auth/*`, `/api/settings*`, `/api/third-party-apps`, `/api/model-catalog`, `/api/proxy/*`, `/api/dashboard`, `/api/logs*`, `/api/monitor/realtime*`, `/api/images*`, `/images/*`, `/image-thumbnails/*`, `/api/backup*`, `/api/backups*`, `/api/image-storage/*` | Respective `domain/*` services |

Version check and online self-update endpoints (`/api/system/update*`) are
removed; `/version` returns the compiled binary version only.

## Infrastructure and media modules

| Package | Responsibility |
| --- | --- |
| `internal/config` | `.env` CLI loading (`--env-file` / `-e`) and minimal bootstrap config validation (no `config.json` fallback) |
| `internal/database` | Tri-database GORM factory (`sqlite`, `postgres`, `mysql`), DSN normalization, cross-process migration locking, clean schema models |
| `internal/webui` | `go:embed` static SPA serving with `--web-dir` / `CHATGPT2API_WEB_DIR` override |
| `internal/media` | Pure-Go image processing: Lanczos3 / Catmull-Rom upscaling, PNG/JPEG/WebP conversion, 320px thumbnails, lossless/quality compression, GIF passthrough, bounded static SVG validation |
| `internal/upstream/tlsclient` | Chrome TLS-fingerprinted HTTP client (`req/v3` + `utls`), proxy routing, SSRF IP validation |
| `internal/upstream/chatgpt` | ChatGPT Web backend-api SSE streaming, account sync, `m3m` memory controls, asset download |
| `internal/upstream/oauth` | OpenAI OAuth PKCE login flow, Refresh Token renewal, JWT claims parsing |
| `internal/protocol/{chat,cache,filter,tokenizer}` | OpenAI/Anthropic protocol translation, TTL completion cache, sensitive word & AI review filter, `tiktoken-go` token counting |
