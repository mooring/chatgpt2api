<p align="center">
  <img src="src/web/public/logo.svg" width="112" alt="ChatGPT2API logo" />
</p>

<h1 align="center">ChatGPT2API</h1>

<p align="center">Expose ChatGPT Web text, search, image, and editable-file capabilities through OpenAI/Anthropic-compatible APIs — delivered as a single Go binary with an embedded Vue 3 control panel.</p>

<p align="center">
  <a href="./README.md">简体中文</a> · <strong>English</strong>
</p>

<p align="center">
  <img src="https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white" alt="Go 1.26+" />
  <img src="https://img.shields.io/badge/Vue-3-4FC08D?logo=vue.js&logoColor=white" alt="Vue 3" />
  <img src="https://img.shields.io/badge/DB-SQLite3%20%7C%20PostgreSQL%20%7C%20MySQL-4169E1" alt="SQLite3 | PostgreSQL | MySQL" />
  <img src="https://img.shields.io/badge/Deploy-Single%20Binary-111827" alt="Single Binary" />
  <a href="./LICENSE"><img src="https://img.shields.io/badge/License-AGPL--3.0-blue" alt="License AGPL-3.0" /></a>
</p>

<p align="center">
  <a href="./CHANGELOG.md">Changelog</a>
  · <a href="./docs/deployment.md">Deployment Guide</a>
  · <a href="./docs/README.md">Documentation</a>
</p>

> [!WARNING]
> This project accesses ChatGPT Web capabilities through reverse engineering and is not an official OpenAI service. Do not use important or high-value accounts.

## Highlights

- **Single Go Binary**: Modular Go backend (`src/backend/`, `net/http` + `chi` + `GORM`) with the Vue 3 console (`src/web/`) embedded via `go:embed` (overridable via `--web-dir` / `CHATGPT2API_WEB_DIR`). Zero Python, zero Node.js runtime, zero Docker.
- **Tri-Database Support**: Supports **SQLite3** (default, CGO `mattn/go-sqlite3`), **PostgreSQL**, and **MySQL** via `DATABASE_URL`.
- **Minimal `.env` Bootstrap + Web UI Settings**: Pass `--env-file` / `-e` for bootstrap infrastructure settings only; all operational configuration is managed through the Web console and persisted in the database.
- **Native Service Managers**: Root `Makefile` and `deploy/` templates for **systemd**, **OpenRC**, and **macOS launchd (`.plist`)**.
- **Pure-Go Media & Encrypted Backups**: Built-in Lanczos3 / Catmull-Rom upscaling, PNG/JPEG/WebP conversion, GIF passthrough, static SVG validation, thumbnails, and pure-Go OpenSSL-compatible AES-256-CBC Cloudflare R2 backups.

## Quick Start

Requirements: [mise](https://mise.jdx.dev) (manages Go & Bun via [`mise.toml`](./mise.toml)), C compiler (`gcc`/`clang` for CGO SQLite3), GNU Make.

```bash
# Install pinned Go & Bun toolchains via mise
mise install

# Build frontend (Bun) and single embedded Go binary (bin/chatgpt2api)
make build

# Configure bootstrap .env
cp .env.example .env
# Edit .env and set CHATGPT2API_AUTH_KEY

# Run with explicit --env-file
./bin/chatgpt2api --env-file ./.env
```

## Service Installation

```bash
# Auto-detect systemd / OpenRC / macOS launchd, install the service, and enable auto-start
sudo make install

# Or target a specific platform
sudo make install-systemd
sudo make install-openrc
sudo make install-plist
```

A fresh install writes a randomly generated admin key to `/etc/chatgpt2api/.env`. Linux service install targets also create the `chatgpt2api` system user and group and fix ownership of the data directory, log directory, and `.env`.

See [docs/deployment.md](./docs/deployment.md) and [docs/README.md](./docs/README.md) for full instructions.
