<p align="center">
  <img src="src/web/public/logo.svg" width="112" alt="ChatGPT2API logo" />
</p>

<h1 align="center">ChatGPT2API</h1>

<p align="center">将 ChatGPT 官网能力接入 OpenAI / Anthropic 兼容 API，并提供纯二进制部署的 Go 后端与内嵌 Vue 3 管理控制台。</p>

<p align="center">
  <strong>简体中文</strong> · <a href="./README_EN.md">English</a>
</p>

<p align="center">
  <img src="https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white" alt="Go 1.26+" />
  <img src="https://img.shields.io/badge/Vue-3-4FC08D?logo=vue.js&logoColor=white" alt="Vue 3" />
  <img src="https://img.shields.io/badge/DB-SQLite3%20%7C%20PostgreSQL%20%7C%20MySQL-4169E1" alt="SQLite3 | PostgreSQL | MySQL" />
  <img src="https://img.shields.io/badge/Deploy-Single%20Binary-111827" alt="Single Binary" />
  <a href="./LICENSE"><img src="https://img.shields.io/badge/License-AGPL--3.0-blue" alt="License AGPL-3.0" /></a>
</p>

<p align="center">
  <a href="./CHANGELOG.md">更新说明</a>
  · <a href="./docs/deployment.md">部署文档</a>
  · <a href="./docs/README.md">维护文档</a>
</p>

> [!WARNING]
> 本项目通过逆向研究接入 ChatGPT 官网的文本、图片和文件生成能力，并非 OpenAI 官方服务。接口可能随上游变化失效，并可能导致账号受限、临时或永久封禁；请勿使用重要、常用或高价值账号。

## 核心特性

- **单一 Go 二进制交付**：后端位于 `src/backend/`（`net/http` + `chi` + `GORM`），前端位于 `src/web/` 并默认通过 `go:embed` 嵌入单一可执行文件（支持 `--web-dir` / `CHATGPT2API_WEB_DIR` 覆盖），零 Python、零 Node.js 运行时、零 Docker 依赖。
- **三数据库支持**：通过 `DATABASE_URL` 同时支持 **SQLite3**（默认，CGO `mattn/go-sqlite3`）、**PostgreSQL** 与 **MySQL**。
- **参数化 `.env` 与全界面配置**：启动仅需 `--env-file` / `-e` 指定基础设施项（监听地址/端口、管理员密钥、数据库与数据目录），其余全部业务配置均在 Web 控制台界面管理并入库。
- **原生服务管理**：通过根目录 `Makefile` 和 `deploy/` 直接支持 **systemd**、**OpenRC**、**macOS launchd (`.plist`)**。
- **纯 Go 图像处理与加密备份**：内置纯 Go Lanczos3 / Catmull-Rom 缩放、PNG/JPEG/WebP 转换、GIF 透传、静态 SVG 安全校验、320px 缩略图、Cloudflare R2 OpenSSL 兼容 AES-256-CBC 加密备份。

## 快速构建与启动

前置要求：[mise](https://mise.jdx.dev)（自动管理 [`mise.toml`](./mise.toml) 中的 Go 与 Bun 版本）、C 编译器（`gcc`/`clang`）、GNU Make。

```bash
# 1. 使用 mise 安装 Go 与 Bun 工具链
mise install

# 2. 编译前端（Bun）并构建内嵌单二进制 bin/chatgpt2api
make build

# 3. 准备基础设施配置 .env
cp .env.example .env
# 编辑 .env，将 CHATGPT2API_AUTH_KEY 替换为强密钥

# 4. 通过参数指定 .env 启动服务
./bin/chatgpt2api --env-file ./.env
```

| 入口 | 地址 |
| :--- | :--- |
| 管理控制台 | `http://localhost:3000` |
| OpenAI / Anthropic 兼容 API | `http://localhost:3000/v1` |
| 本地数据目录 | `./data`（由 `DATA_DIR` 指定） |

## 数据库配置示例（`.env`）

```env
# 默认 SQLite3（未设置 DATABASE_URL 时自动使用 <DATA_DIR>/chatgpt2api.db）
# DATABASE_URL=sqlite:///./data/chatgpt2api.db

# PostgreSQL
# DATABASE_URL=postgresql://user:password@127.0.0.1:5432/chatgpt2api?sslmode=disable

# MySQL
# DATABASE_URL=mysql://user:password@127.0.0.1:3306/chatgpt2api
```

## 原生服务管理

```bash
# Linux systemd
sudo make install-systemd
sudo systemctl enable --now chatgpt2api

# Alpine / Gentoo OpenRC
sudo make install-openrc
sudo rc-update add chatgpt2api default && sudo rc-service chatgpt2api start

# macOS launchd (.plist)
sudo make install-plist
sudo launchctl load -w /Library/LaunchDaemons/com.chatgpt2api.server.plist
```

Linux 服务安装目标会自动创建 `chatgpt2api` 系统用户和组，并修正数据目录、日志目录与 `.env` 的归属。

详细构建、配置、备份与运维步骤请参阅 [docs/deployment.md](./docs/deployment.md) 与 [docs/storage-architecture.md](./docs/storage-architecture.md)。
