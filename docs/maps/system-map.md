# System Map

Status: current

This map describes the current system boundaries. Domain terms and ownership are
defined by [`../../CONTEXT.md`](../../CONTEXT.md); this document maps those
terms to the current Go backend and Vue console.

## Runtime context

```mermaid
flowchart LR
    Client["OpenAI / Anthropic client"] --> PublicAPI["Public API<br/>src/backend/internal/api/ai.go"]
    Browser["Vue control panel (go:embed or --web-dir)"] --> ControlAPI["Control API<br/>src/backend/internal/api/{accounts,system,image_tasks,prompts}.go"]
    PublicAPI --> Domain["Go domain & protocol services<br/>src/backend/internal/{domain,protocol}"]
    ControlAPI --> Domain
    Domain --> Upstream["ChatGPT Web & OAuth upstream<br/>src/backend/internal/upstream"]
    Domain --> AppDB["Application Database (GORM)<br/>SQLite3 / PostgreSQL / MySQL"]
    Domain --> TaskFiles["Image Database<br/>data/image_data.db"]
    Domain --> Assets["Image & editable-file assets<br/>local filesystem and optional WebDAV"]
    Domain --> Live["Process memory<br/>Active Requests & host metrics"]
    Nanocat["nanocat-ui package"] --> Browser
```

[`../../src/backend/cmd/chatgpt2api/main.go`](../../src/backend/cmd/chatgpt2api/main.go)
loads bootstrap `.env` settings (`--env-file` / `-e`) and starts the single Go
binary. [`../../src/backend/internal/api/router.go`](../../src/backend/internal/api/router.go)
assembles all HTTP routers and serves the embedded [`../../src/web/`](../../src/web/)
Vue SPA.

## Authority boundaries

| Concern | Authoritative owner | Consumers |
| --- | --- | --- |
| Domain language and relationships | [`../../CONTEXT.md`](../../CONTEXT.md) | Backend, frontend, current docs, and PRDs |
| Business state, capability, diagnostics, and action results | Go domain services under `src/backend/internal/domain/` | API handlers and `src/web/src/api/` |
| Public request/response shape | HTTP handlers under `src/backend/internal/api/` | External clients and `src/web/src/api/` |
| Drafts, selection, loading, overlays, layout, and scrolling | Owning Vue page under `src/web/src/views/` | Page components |
| Generic controls, overlays, tokens, and interaction primitives | `nanocat-ui` | Vue product pages |
| Build, test, packaging, and OS service installation | Root [`../../Makefile`](../../Makefile) and `deploy/{systemd,openrc,launchd}` | Operators and CI |

## Persistence boundaries

| State | Current store | Owner |
| --- | --- | --- |
| Upstream Accounts, Account Groups, and User Keys | Application Database (`upstream_accounts`, `account_groups`, `user_keys`) | `internal/domain/account`, `internal/domain/auth` |
| System Settings, Proxy Groups/Defaults, Call Records, Dashboard Metrics, Prompt Library, Remote Imports, Coordination Leases, Backup/Retention Runs, Editable File Tasks | Separate tables in the Application Database (SQLite3 / PostgreSQL / MySQL) | Respective `internal/domain/*` services |
| Image Tasks | `<DATA_DIR>/image_tasks.json` | `internal/domain/imagetask` |
| Image Assets, thumbnails, tags, and gallery index | Local files + optional WebDAV + `<DATA_DIR>/image_index.json` & `image_tags.json` | `internal/domain/imagestorage` |
| Editable File Assets | `<DATA_DIR>/files/{ppt,psd}/asset-*` | `internal/domain/editablefile` |
| Active Requests and live host metrics | Process memory | `internal/domain/monitor` |
| Studio conversation presentation state | Browser-local storage | Studio conversation runtimes |

See [`../adr/0005-go-backend-binary-deployment-and-tri-database.md`](../adr/0005-go-backend-binary-deployment-and-tri-database.md)
for the Go rewrite, binary deployment, and tri-database decisions.
)
for the Go rewrite, binary deployment, and tri-database decisions.
