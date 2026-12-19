---
status: accepted
---

# Migrate backend to Go binary deployment with SQLite3, PostgreSQL, and MySQL

## Context

ChatGPT2API previously ran as a Python 3.13 FastAPI application deployed via
Docker images or a `uv`-managed Python environment, with SQLite3 and PostgreSQL
persistence through SQLAlchemy (see [ADR 0004](0004-use-one-application-database-with-domain-repositories.md)),
a standalone Node.js `sharp` helper for image upscaling, and container-only
online self-updates.

The project is transitioning to a single-binary Go architecture managed via a
root `Makefile`, supporting native OS service managers without Docker or Python
runtime dependencies.

## Decision

1. **Repository layout and build system**
   - All product source code lives under `src/`:
     - `src/backend/`: modular Go backend (`cmd/` + `internal/`).
     - `src/web/`: Vue 3 + TypeScript + `nanocat-ui` console migrated from `web-vue/`.
   - A root `Makefile` owns building, testing, linting, packaging, and OS
     service installation/uninstallation.
   - All Python source files, Python scripts, Python packaging files
     (`pyproject.toml`, `uv.lock`, `.python-version`), and Node.js runtime
     helper scripts (`scripts/image_upscale/`) are removed once the Go rewrite
     is verified.

2. **Go HTTP and ORM stack**
   - The backend uses Go `net/http` with `chi` routing and `GORM` as the unified
     database access layer.
   - Domain ownership and backend-owned control-panel projections established in
     [ADR 0001](0001-backend-owns-control-panel-semantics.md),
     [ADR 0002](0002-studio-uses-asynchronous-image-tasks.md), and
     [ADR 0003](0003-deepen-image-storage-before-replacing-the-catalog.md)
     remain authoritative.

3. **Tri-database Application Database with a clean Go schema**
   - Extending [ADR 0004](0004-use-one-application-database-with-domain-repositories.md),
     the shared physical **Application Database** supports **SQLite3**,
     **PostgreSQL**, and **MySQL**, selected solely through `DATABASE_URL`
     (defaulting to `<DATA_DIR>/chatgpt2api.db` when unset).
   - SQLite3 uses CGO (`mattn/go-sqlite3` via `gorm.io/driver/sqlite`) with WAL,
     foreign keys, and busy timeout configured on connect.
   - PostgreSQL uses `gorm.io/driver/postgres`; MySQL uses `gorm.io/driver/mysql`
     with `utf8mb4` and UTC time handling.
   - The Go backend introduces a clean, newly designed GORM schema with explicit
     versioned migrations and does not maintain backwards schema compatibility
     with the legacy Python SQLAlchemy tables.
   - Domain repositories remain logically separated with independent interfaces
     and transaction boundaries. Image Assets, gallery files, thumbnails,
     editable file artifacts, and live in-memory request state remain outside
     the Application Database.

4. **Single-binary static asset embedding**
   - Production frontend assets (`src/web/dist`) are embedded into the Go binary
     via `go:embed` by default.
   - Operators may override embedded assets at runtime via a CLI flag
     (`--web-dir`) or environment variable (`CHATGPT2API_WEB_DIR`) for
     development or custom deployments.

5. **Bootstrap `.env` vs. Web UI configuration**
   - The Go binary accepts a CLI flag (`--env-file` / `-e`) to load an explicit
     `.env` file (falling back to process environment variables).
   - Only bootstrap infrastructure settings live in `.env` / environment:
     listen host/port, `CHATGPT2API_AUTH_KEY`, `DATABASE_URL`, `DATA_DIR`,
     bootstrap log level, and optional `CHATGPT2API_WEB_DIR`.
   - The legacy `config.json` bootstrap fallback is removed. All operational
     and domain settings are configured through the Web UI and stored in the
     Application Database.

6. **Pure-Go image processing**
   - Image decoding, encoding, format conversion (PNG/JPEG/WebP), thumbnail
     generation, compression, and Lanczos3 upscaling are implemented in pure Go.
   - GIF bytes remain untouched to preserve animation; SVG remains bounded
     static XML validated on the backend.
   - Runtime Node.js and `scripts/image_upscale` dependencies are removed.

7. **Binary-only deployment and removal of Docker & online update**
   - All Docker artifacts (`Dockerfile`, `.dockerignore`, `docker-compose*.yml`,
     `deploy/docker-entrypoint.sh`, container detection, and Docker publish
     workflows) are removed.
   - Service management templates are provided for **systemd**, **OpenRC**, and
     **macOS launchd (`.plist`)** under `deploy/`.
   - Version check and online self-update features (`/api/system/update-status`,
     `/api/system/update-task`, `/api/system/update`, `UpdateService`,
     `UpdateStatusService`, and corresponding console UI) are removed
     completely.

## Consequences

- Building the Go binary requires a C compiler (`CGO_ENABLED=1`) because of
  `mattn/go-sqlite3`. Cross-compilation for Linux/macOS targets requires
  matching C cross-compilers or native CI runners per OS/arch.
- Existing Python databases cannot be upgraded in place; operators migrating
  from the Python version start from a clean Go database schema.
- Runtime deployments have zero Python or Node.js dependencies; only the
  compiled Go binary, an optional `.env` file, and a writable `DATA_DIR` are
  needed.
- Current documentation (`CONTEXT.md`, `docs/maps/*`, `docs/storage-architecture.md`,
  `docs/deployment.md`, `README.md`, `README_EN.md`) and `.codex/rules/` must be
  updated to reflect Go ownership and binary-only operations as part of the
  migration.
