# 0003: Go 语言全量重构与纯二进制部署改造计划

Status: pending-verification

- Owner: maintainer
- Created: 2026-12-07
- Updated: 2026-12-07
- Related ADRs: [`../adr/0005-go-backend-binary-deployment-and-tri-database.md`](../adr/0005-go-backend-binary-deployment-and-tri-database.md)

## 问题与用户结果

当前 ChatGPT2API 后端基于 Python 3.13 + FastAPI（约 5 万行代码），部署重度依赖 Docker 与 Python/uv 环境，部分图片处理还依赖外部 Node.js `sharp` 脚本，且应用数据库仅支持 SQLite3 和 PostgreSQL。

本次改造的目标是将项目完整迁移为 **Go 后端 + Vue 前端** 的纯二进制交付架构，实现：

1. 使用根目录 `Makefile` 统一管理前后端构建、测试、检查、打包与服务安装。
2. 所有业务代码按模块拆分并统一收拢到 `src/` 目录：后端 `src/backend/`，前端 `src/web/`。
3. 提供 `systemd`、`OpenRC`、macOS `launchd (.plist)` 三种原生服务管理方案。
4. 通过 CLI 参数（`--env-file` / `-e`）指定 `.env` 启动配置文件，仅保留最小基础设施启动项，其余所有配置全部由 Web 界面管理并持久化至数据库。
5. 应用数据库通过 GORM 同时支持 **SQLite3 (CGO `mattn/go-sqlite3`)**、**PostgreSQL** 和 **MySQL** 三种数据库，采用面向 Go 版本的全新规范化 Schema。
6. 彻底移除 Docker 部署形式、Python 代码与脚本、Node.js 运行时图片脚本以及版本检查/在线更新功能，仅保留纯二进制部署。

## 已确认架构决策（与用户逐项确认）

| 编号 | 决策项 | 已确认结论 |
| --- | --- | --- |
| A1 | 前端静态资源嵌入 | 默认 `go:embed` 嵌入单二进制，同时支持 `--web-dir` / `CHATGPT2API_WEB_DIR` 指定外部静态目录覆盖 |
| A2 | SQLite3 驱动 | CGO 驱动（`mattn/go-sqlite3` via `gorm.io/driver/sqlite`，需 `CGO_ENABLED=1`） |
| A3 | 数据库 Schema 策略 | 不兼容旧 Python 表结构，按 Go 版本全新设计 Schema；保留 ADR 0004 领域 Repository 边界与文件资产边界 |
| A4 | 图像处理引擎 | 全部改用纯 Go 实现（Lanczos3 缩放、缩略图、格式转换/压缩），彻底移除 `scripts/image_upscale` 与运行时 Node.js 依赖 |
| A5 | `.env` 与界面配置边界 | `.env` 仅保留基础设施项（监听地址/端口、`DATABASE_URL`、`DATA_DIR`、`CHATGPT2API_AUTH_KEY`、日志级别、可选 `CHATGPT2API_WEB_DIR`），移除 `config.json` 回退；其余业务配置全部由界面入库 |
| A6 | 版本检查与在线更新 | 彻底移除版本检查与在线更新功能、接口与前端入口 |
| A7 | Go Web 与数据库栈 | 标准库 `net/http` + `chi` 路由 + `GORM`（三库统一驱动与迁移） |

## 范围与非目标

### 范围（In Scope）

- 完整重写现有 Python 后端全部核心业务域至 `src/backend/`（除已确认移除的在线更新/版本检查与 Docker 检测外）。
- 将 `web-vue/` 完整迁移至 `src/web/`，同步适配后端契约变更（移除在线更新 UI、替换 `python_version`/`runtime_mode` 与图像引擎枚举）。
- 新增根目录 `Makefile` 与 `deploy/{systemd,openrc,launchd}` 服务模板及纯二进制安装脚本。
- 实现 CLI 参数化 `.env` 加载、三数据库（SQLite3/PostgreSQL/MySQL）GORM 存储层与迁移机制、纯 Go 图像处理与 OpenSSL 兼容加密备份。
- 更新 CI 工作流为 Go + Web 多平台二进制构建与测试，移除 Docker 发布流程。
- 在全量验证通过后，删除仓库中全部原始 Python 代码、脚本、依赖文件、Docker 文件及 `scripts/image_upscale`。
- 同步更新 `CONTEXT.md`、`docs/maps/*`、`docs/storage-architecture.md`、`docs/deployment.md`、`README.md`、`README_EN.md`、`CHANGELOG.md` 与 `.codex/rules/*`。

### 非目标（Non-Goals）

- 不提供从旧 Python SQLite/PostgreSQL 数据库自动导入或就地迁移的工具。
- 不修改独立仓库 `nanocat-ui` 的源码或发布新 npm 版本。
- 不执行 `git push`、打 tag 或创建 GitHub Release（除非用户另行明确授权）。
- 不引入任何容器编排或 Docker 兼容层。

## 目标目录结构与模块拆分

```text
chatgpt2api/
├── Makefile                          # 统一构建/测试/检查/打包/服务管理入口
├── VERSION                           # 版本号文件
├── .env.example                      # 最小基础设施启动配置示例
├── deploy/
│   ├── install.sh                    # 纯二进制交互/参数化安装脚本
│   ├── systemd/
│   │   └── chatgpt2api.service       # Linux systemd unit 模板
│   ├── openrc/
│   │   └── chatgpt2api               # Alpine / Gentoo OpenRC init 脚本模板
│   └── launchd/
│       └── com.chatgpt2api.server.plist  # macOS launchd plist 模板
├── docs/                             # ADR、PRD/计划、架构地图、部署与运维文档
└── src/
    ├── web/                          # Vue 3 + Vite + TypeScript + nanocat-ui（迁自 web-vue/）
    │   ├── package.json
    │   ├── vite.config.ts
    │   └── src/
    └── backend/                      # Go Module（module chatgpt2api）
        ├── go.mod
        ├── go.sum
        ├── cmd/
        │   └── chatgpt2api/
        │       └── main.go           # CLI 参数解析（--env-file/-e, --web-dir, --version）、装配与优雅退出
        └── internal/
            ├── app/                  # 应用生命周期编排（启动初始化、后台协程调度、优雅关闭）
            ├── config/               # .env 加载与基础设施 BootstrapConfig 校验
            ├── database/             # 三库 GORM 引擎初始化、迁移锁与版本化 Schema 迁移
            ├── webui/                # go:embed 静态前端产物 + 外部目录覆盖 + SPA fallback
            ├── media/                # 纯 Go 图像处理（Lanczos3 缩放、缩略图、格式转换、压缩、尺寸检测、SVG 校验）
            ├── upstream/             # 外部协议客户端适配器
            │   ├── tlsclient/        # TLS 指纹 HTTP 客户端（支持代理、SSE、耗时采样、Clearance 会话）
            │   ├── chatgpt/          # ChatGPT Web backend-api、Sentinel PoW/Turnstile、会话 SSE、记忆 m3m
            │   ├── oauth/            # OpenAI OAuth PKCE 登录与 Refresh Token 刷新
            │   ├── cpa/              # CPA 远程账号池客户端
            │   ├── sub2api/          # Sub2API 远程账号源客户端
            │   ├── genbox/           # GenBox 图片推送客户端
            │   ├── webdav/           # WebDAV 图片存储客户端
            │   └── r2/               # Cloudflare R2 S3v4 签名客户端与纯 Go AES-256-CBC PBKDF2 加密
            ├── domain/               # 权威领域服务与各自独立 Repository（唯一所有者）
            │   ├── auth/             # 管理员密钥、User Key CRUD、Capabilities 校验
            │   ├── account/          # Upstream Account、凭据状态投影、分组、选号池、并发限流、记忆操作、批量事件
            │   ├── settings/         # 系统配置规范（唯一默认值/范围定义）、revision 乐观锁、投影与变更
            │   ├── proxy/            # Proxy Group、Proxy Reference、节点导入、代理测活、Runtime Session
            │   ├── catalog/          # ModelCatalogService（内置与配置模型统一投影）
            │   ├── calllog/          # CallRecord 记录、筛选分页、导出、保留策略
            │   ├── metrics/          # Dashboard 30 天小时聚合投影与增量同步
            │   ├── monitor/          # 进程内存级 Active Request 与实时操作状态、宿主机运行时指标
            │   ├── prompt/           # PromptSource 拉取校验、PromptLibrary 合并与内置默认词库 embed
            │   ├── imagestorage/     # 本地/WebDAV ImageAsset、索引、标签、缩略图、删除恢复、空间清理
            │   ├── imagetask/        # Studio 异步 ImageTask 队列、轮询恢复、状态持久化（data/image_tasks.json）
            │   ├── editablefile/     # PPT/PSD 异步 EditableFileTask、发布目录与资产读取
            │   ├── remoteimport/     # CPA/Sub2API 远程导入配置与任务协调
            │   ├── backup/           # 定时/手动 R2 备份编排与三库一致性快照
            │   └── retention/        # 日志与图片保留清理预览、执行与调度协调
            ├── protocol/             # 公开 AI 接口协议翻译与执行
            │   ├── openai/           # /v1/models, /v1/chat/completions, /v1/responses, /v1/images/*, /v1/search
            │   ├── anthropic/        # /v1/messages 协议转换
            │   ├── editable/         # /v1/editable-file-tasks, /v1/ppt/generations, /v1/psd/generations
            │   ├── cache/            # Chat Completion 短期缓存与 in-flight 去重
            │   ├── filter/           # 敏感词与 AI 内容审核过滤
            │   └── tokenizer/        # tiktoken-go Token 计数与图像 Token 估算
            └── api/                  # chi HTTP 层：鉴权中间件、CORS、错误映射、请求/响应契约、路由装配
                ├── middleware/
                ├── contracts/
                ├── views/
                └── handlers/
```

## 配置与 CLI 参数设计

### CLI 参数

```text
chatgpt2api [flags]
  -e, --env-file string   指定 .env 配置文件路径（未指定时仅当当前目录存在 .env 时可选自动加载，环境变量优先级高于 .env）
      --web-dir string    覆盖内嵌的 Web 前端静态文件目录
      --version           打印当前版本号并退出
```

### `.env` 基础设施项（唯一保留在 `.env` 中的配置）

| 变量名 | 默认值 | 说明 |
| --- | --- | --- |
| `CHATGPT2API_HOST` | `0.0.0.0` | HTTP 监听地址 |
| `CHATGPT2API_PORT` | `3000` | HTTP 监听端口 |
| `CHATGPT2API_AUTH_KEY` | （必填） | 管理员主认证密钥（移除 `config.json` 回退） |
| `DATABASE_URL` | `sqlite:///<DATA_DIR>/chatgpt2api.db` | 应用数据库连接串，支持 `sqlite://`、`postgres://`/`postgresql://`、`mysql://` |
| `DATA_DIR` | `./data` | 本地持久化数据目录（默认 SQLite 文件、图片资产、缩略图、任务文件、可编辑文件） |
| `CHATGPT2API_LOG_LEVEL` | `info` | 启动期基础日志级别（运行时业务日志级别仍可由界面动态控制） |
| `CHATGPT2API_WEB_DIR` | （空） | 可选外部前端静态目录，未设置时使用二进制 `go:embed` 内嵌资源 |

其余全部业务与运行参数（`base_url`、模型目录、代理配置与 Clearance、并发限制、超时、保留策略、图像存储/WebDAV、GenBox 推送、R2 备份、提示词源注册表地址、敏感词、AI 审核、第三方应用等）全部由 Web 界面配置并持久化至数据库。

## 三数据库全新 GORM Schema 与适配策略

### 数据库选择与驱动

| 数据库 | `DATABASE_URL` 示例 | GORM 驱动 | 初始化/迁移锁 | R2 备份快照策略 |
| --- | --- | --- | --- | --- |
| SQLite3 | `sqlite:///var/lib/chatgpt2api/chatgpt2api.db` | `gorm.io/driver/sqlite` (`mattn/go-sqlite3`, CGO) | `BEGIN IMMEDIATE` + 进程互斥锁 | `VACUUM INTO` 一致性快照文件 |
| PostgreSQL | `postgresql://user:pass@host:5432/chatgpt2api?sslmode=disable` | `gorm.io/driver/postgres` | `pg_advisory_xact_lock` | `pg_dump`（缺失时给出清晰错误提示） |
| MySQL | `mysql://user:pass@tcp(host:3306)/chatgpt2api?charset=utf8mb4&parseTime=True&loc=UTC`（同时兼容标准 `mysql://user:pass@host:3306/db` URI 自动归一化为 go-sql-driver DSN） | `gorm.io/driver/mysql` | `SELECT GET_LOCK(...)` / `RELEASE_LOCK` | `mysqldump --single-transaction`（缺失时给出清晰错误提示） |

### 全新规范化核心数据表（逻辑分域、独立 Repository）

1. `schema_migrations`：版本化 Schema 迁移记录。
2. `upstream_accounts`：上游账号主表（`access_token` 使用 `TEXT`/`LONGTEXT`，配合 `access_token_hash CHAR(64)` 索引检索；完整存储凭据元数据、配额快照、分组 ID、代理引用、记忆开关与清理记录、状态与乐观锁版本）。
3. `user_keys`：本地 Caller User Key 表（哈希/密钥标识、名称、Capabilities JSON、启用状态、限流与时间字段）。
4. `account_groups`：账号分组表（规范化独立表，替代旧版整块 JSON 覆盖写入）。
5. `system_settings`：系统配置键值/结构化版本表（带单调 `revision` 乐观锁，承载所有界面配置）。
6. `proxy_groups` & `proxy_defaults`：代理组与默认出口配置表（规范化独立表，明确 `direct`/`group`/`custom` 三态）。
7. `call_records` & `call_record_sequences`：公开 API 调用记录表与序列状态表（含检索索引、诊断与图像尝试明细 JSON）。
8. `dashboard_metric_state`、`dashboard_metric_hourly`、`dashboard_metric_model_hourly`：30 天小时聚合指标三表（保留增量游标与重建语义）。
9. `prompt_sources` & `prompt_library_snapshots`：提示词源配置、健康度与合并快照表。
10. `remote_import_configs`：CPA 账号池与 Sub2API 服务器配置表。
11. `editable_file_tasks`：PPT/PSD 可编辑文件任务元数据表。
12. `coordination_leases`、`backup_runs`、`retention_runs`：多实例租约、备份与保留清理执行状态表。

> 图片资产文件与索引（`data/images/`、`data/image_index.json`、`data/image_tags.json`）、Studio 异步图片任务（`data/image_tasks.json`）及可编辑文件发布物（`data/files/`）延续 ADR 0004 边界保留文件系统/WebDAV 存储；实时活跃请求保留进程内存存储。

## Makefile 与服务管理设计

### 根目录 `Makefile` 核心目标

- `make web`：进入 `src/web` 执行依赖检查/图标校验/类型检查与 `vite build`，并将产物同步到 `src/backend/internal/webui/dist`（供 `go:embed`）。
- `make backend`：在 `src/backend` 下使用 `CGO_ENABLED=1` 编译二进制至 `bin/chatgpt2api`（注入 `VERSION`、Commit、构建时间 `ldflags`）。
- `make build`：顺序执行 `web` + `backend`，产出单二进制 `bin/chatgpt2api`。
- `make dev-backend` / `make dev-web`：本地热开发启动命令。
- `make test` / `make test-backend` / `make test-web`：执行 Go 单元与三库集成测试、前端 runtime 测试与 `tsc` 检查。
- `make lint`：`go vet ./...`、`gofmt` 检查与前端静态检查。
- `make package`：构建归档包（含二进制、`.env.example`、`deploy/` 三套服务模板与 `LICENSE`/`README.md`）。
- `make install-systemd` / `make uninstall-systemd`：安装/卸载 Linux systemd 服务。
- `make install-openrc` / `make uninstall-openrc`：安装/卸载 Alpine/OpenRC 服务。
- `make install-plist` / `make uninstall-plist`：安装/卸载 macOS launchd 服务。
- `make clean`：清理 `bin/`、`dist/` 与嵌入产物。

### 三种原生服务管理方式（`deploy/`）

1. **systemd**（`deploy/systemd/chatgpt2api.service`）：非 root 专用用户、工作目录、通过 `ExecStart=/usr/local/bin/chatgpt2api --env-file /etc/chatgpt2api/.env` 启动、`Restart=on-failure`、文件句柄限制与基础安全加固。
2. **OpenRC**（`deploy/openrc/chatgpt2api`）：符合 Alpine/Gentoo OpenRC `supervise-daemon` 规范，通过 `command_args="--env-file /etc/chatgpt2api/.env"` 启动，提供 `need net`、PID/日志路径与 `reload`/`status`。
3. **macOS launchd**（`deploy/launchd/com.chatgpt2api.server.plist`）：标准 plist XML，通过 `ProgramArguments` 传入 `--env-file`，配置 `RunAtLoad`、`KeepAlive`、`WorkingDirectory` 与标准输出/错误日志路径。

## 契约变更与前端适配清单（`src/web/`）

1. **移除在线更新与版本检查**：
   - 后端不再注册 `/api/system/update-status`、`/api/system/update-task`、`/api/system/update`；保留轻量 `/version` 仅返回当前静态构建版本号（供页面展示版本）。
   - 前端 `src/web/` 移除 `api/version.ts` 中的更新轮询/触发逻辑、`lib/release.ts` 中更新状态逻辑以及 `AppShell.vue` / `Settings.vue` 中的检查更新与一键更新入口。
2. **运行时环境卡片适配**：
   - `/api/dashboard` 的 `runtime` 投影将 `runtime_mode` 改为 `"binary"`（去除 `"docker"`），将 `python_version` 替换为 `go_version`。
   - 前端 `src/web/src/api/stats.ts`、`src/web/src/types/api.ts`、`src/web/src/views/Dashboard.vue` 同步更新校验与展示文案。
3. **图像缩放引擎适配**：
   - `/api/settings` 的 `image_upscale_engine` 改为纯 Go 引擎枚举（如 `"go_lanczos3"` / `"go_catmullrom"`），移除 `"sharp_lanczos3"` 与 `"pillow_lanczos"`。
   - 前端 `Settings.vue`、`settingsView.ts` 与 `types/api.ts` 同步更新选项与文案。

## 分阶段 Goal 模式执行计划（M0–M8）

| 阶段 | 名称 | 核心交付内容 | 阶段验收门禁 |
| --- | --- | --- | --- |
| **M0** | 工程脚手架与三库底座 | 创建 `Makefile`、`src/backend` Go Module、迁移 `web-vue/` 至 `src/web/`、实现 `--env-file` CLI 配置加载、实现 SQLite3/PostgreSQL/MySQL GORM 连接工厂、迁移锁与全新 Schema 初始化 | `go test ./internal/config/... ./internal/database/...` 通过；SQLite3 真实建表/迁移验证通过；MySQL/PostgreSQL 方言与 DSN 解析单测通过 |
| **M1** | 控制面核心基础设施 | 实现 `auth`（Admin + UserKey）、`settings`（完整配置规范 + revision 乐观锁）、`catalog`（ModelCatalog）、`monitor`（ActiveRequest + Go 宿主机运行时采样）、`webui`（`go:embed` + `--web-dir` 覆盖）、`chi` HTTP 框架与统一错误处理 | 登录、UserKey CRUD、Settings 读取/PATCH、ModelCatalog、`/version`、静态前端 SPA 路由的 HTTP 契约测试全部通过 |
| **M2** | 代理路由与上游账号域 | 实现 `proxy`（ProxyGroup/ProxyReference/节点导入/测活/Clearance 配置）、`upstream/tlsclient`、`upstream/oauth`、`account`（CRUD、选号池、AT/RT 状态投影、并发槽位、记忆 m3m 管理、导出、批量操作进度）、`cpa` & `sub2api` 远程导入 | 账号增删改查、选号过滤、批量并发限流、记忆操作事件、代理路由解析与导入任务的单元测试和 API 契约测试通过 |
| **M3** | 公开 AI 协议与上游执行 | 实现 `upstream/chatgpt`（SSE 解析、会话、搜索、参考图上传、对话轮询与手动 Cookie/UA 透传；合规边界内不实现自动化反机器人/PoW/Turnstile 绕过）、`protocol/chat`（`/v1/models`, `/v1/chat/completions`, `/v1/responses`, `/v1/messages`, `/v1/search`）、`protocol/cache`、`protocol/filter`、`protocol/tokenizer` | Mock 上游的流式/非流式 Chat、Responses、Messages、Search、缓存去重与敏感词过滤集成测试通过 |
| **M4** | 图像引擎、图库与可编辑文件 | 实现纯 Go `media`（Lanczos3 缩放、缩略图、格式转换、压缩、GIF 透传、SVG 安全校验）、`imagestorage`（本地 + WebDAV + 索引 + 标签 + 删除恢复）、`imagetask`（异步队列与恢复）、`/v1/images/generations` & `/v1/images/edits`、GenBox 推送、`editablefile`（PPT/PSD 任务与公开文件路由） | 图像生成/编辑（含多账号切换失败分类）、GIF/SVG 处理、纯 Go 缩放与缩略图、图库增删查压缩下载与可编辑文件任务测试通过 |
| **M5** | 可观测性、提示词与备份清理 | 实现 `calllog`（记录、分页筛选、详情、删除、导出）、`metrics`（30 天小时聚合增量同步与重建）、`prompt`（内置词库 embed + 上游源抓取合并）、`retention`（日志/图片/账号自动清理预览与执行）、`backup`（Cloudflare R2 S3v4 + 纯 Go AES-256-CBC 加密 + 三库快照） | 日志与 Dashboard 投影一致性测试、提示词源刷新测试、清理预览/执行测试、R2 签名与加密/解密兼容测试通过 |
| **M6** | 前端 `src/web` 适配与一体化嵌入 | 移除前端更新检查/在线更新代码与 UI、更新 `Dashboard` 运行时与 `Settings` 图像引擎契约、验证 `make web` 与 `make build` 生成单二进制、测试 `go:embed` 与 `--web-dir` 覆盖 | `src/web` TypeScript 类型检查 + runtime 测试 + Vite 构建通过；单二进制启动后可正常服务前端并完成控制面 API 联调 |
| **M7** | 服务管理、CI 改造与清理旧代码 | 编写 `deploy/systemd`、`deploy/openrc`、`deploy/launchd` 与纯二进制 `deploy/install.sh`；将 `.github/workflows/` 改为 Go + Web 多平台二进制验证与发布；**彻底删除所有原始 Python 代码、脚本、依赖文件、Docker 文件及 `scripts/image_upscale`** | 仓库内零 `.py` 文件、零 Docker 文件、零 `web-vue/` 残留；服务文件语法校验通过（`systemd-analyze`/shellcheck/plutil 或 XML 校验）；`make build` & `make test` 在清理后全绿 |
| **M8** | 文档同步与全量回归验收 | 同步更新 `CONTEXT.md`、`docs/adr/0005`（改为 `accepted`）、`docs/maps/*`、`docs/storage-architecture.md`、`docs/deployment.md`、`README.md`、`README_EN.md`、`CHANGELOG.md`、`.codex/rules/*`；执行完整回归测试与端到端冒烟验证 | 全部自动化测试、静态检查、二进制冒烟验证通过；输出完整验证报告与未验证项说明，交由用户验收 |

## 待彻底删除的原始 Python / Docker / 旧目录资产清单（M7 执行）

改造完成并通过 M0–M6 全量验证后，统一删除以下文件与目录：

- **Python 后端与脚本**：`main.py`、`api/`、`contracts/`、`services/`、`utils/`、`scripts/verify_oauth_refresh.py`、`pyproject.toml`、`uv.lock`、`.python-version`
- **Node 运行时图片脚本**：`scripts/image_upscale/`（若 `scripts/` 变空则一并删除）
- **旧前端目录**：`web-vue/`（已完整迁移至 `src/web/`）
- **Docker 部署资产**：`Dockerfile`、`.dockerignore`、`docker-compose.yml`、`docker-compose.local.yml`、`docker-compose.postgres.yml`、`deploy/docker-entrypoint.sh`、`.github/workflows/docker-publish.yml`（替换为纯二进制 Go 发布 workflow）

## 风险与前置环境说明

1. **CGO 与 SQLite3 编译**：本机已检测到 `gcc (Alpine 15.2.0)` 与 `go 1.27.4`，可直接进行 `CGO_ENABLED=1` 编译；跨平台构建（Linux arm64 / macOS）在 CI 中需使用对应原生 Runner 或 C 交叉编译工具链。
2. **前端构建环境**：前端 `src/web` 统一使用 **Bun**（通过根目录 `mise.toml` 固定 `go = "1.27"` 与 `bun = "1.4"`），不再依赖 `npm`/`npx`/`package-lock.json`。
3. **三数据库验证覆盖**：SQLite3 可在本地零外部依赖直接运行完整集成测试；PostgreSQL 与 MySQL 的完整真库集成测试需要可用的数据库实例（或在测试环境无实例时通过方言 SQL/DSN/Mock 驱动单测验证，并在验证报告中明确区分已验证与未验证项）。
4. **TLS 指纹模拟**：上游 ChatGPT 接口强依赖浏览器 TLS 指纹（原版使用 `curl-cffi`），Go 版本将选用支持 Chrome TLS 指纹与 HTTP/2 + 代理的成熟库（如 `bogdanfinn/tls-client`），并在 M2 阶段重点验证代理与 SSE 流式读取。

## 验证矩阵

| 验收维度 | 验证层级 | 证据要求 | 状态 |
| --- | --- | --- | --- |
| `.env` CLI 参数加载与配置边界 | 单元测试 + 真实二进制冒烟 | `go test ./internal/config/...`（3/3 PASS）；`./bin/chatgpt2api --env-file <tmp.env>` 成功启动与优雅退出 | verified (auto) |
| SQLite3 / PostgreSQL / MySQL 支持 | 单元 + 集成测试 | `go test ./internal/database/...`（SQLite3 真实建表/WAL/FK/CRUD + PG/MySQL DSN 归一化全绿；外部 PG/MySQL 真库实测待用户环境验证） | partial (SQLite verified; PG/MySQL DSN & migration code verified) |
| 全量控制面与 OpenAI/Anthropic API 契约 | HTTP 契约 + Mock 上游测试 | `mise run test`（18 个 Go 测试包全绿：含 HTTP 全链路、Chat/Responses 工具调用/Anthropic `tool_use`/缓存回放、上游配额/记忆验证/上传/Codex 解析、日志瀑布流/重试明细、Monitor P95/出口统计、提示词源解析、账号异常清理等）；移除的 `/api/system/update*` 返回 404 | verified (auto) |
| 纯 Go 图像处理与图库存储 | 单元测试 | `go test ./internal/media/... ./internal/domain/imagestorage/...`（Lanczos3 缩放、JPEG/WebP 转换、缩略图、GIF 透传、SVG 安全校验、ZIP/标签/删除全绿） | verified (auto) |
| 前端 `src/web`（Bun + mise）构建与单二进制嵌入 | 构建 + 真实二进制验证 | `mise run build`（Bun `icons:check` + `tsc` + `vite build` 620 模块 0 错误）生成 27.2M `bin/chatgpt2api`；`mise run lint` 全绿；`/` 返回真实内嵌 Vue SPA | verified (auto) |
| systemd / OpenRC / plist 服务模板 | 静态校验 | `bash -n deploy/install.sh`、`sh -n deploy/openrc/chatgpt2api` 通过；systemd/plist 模板结构核查通过 | verified (static) |
| 清除全部 Python 与 Docker 资产 | 仓库完整性检查 | 全仓扫描 0 个 `.py` 文件、0 个 Docker 文件、0 个 `web-vue/` 残留；`make lint && make test-backend && make backend` 全绿 | verified (auto) |
| 用户可见界面与全功能验收 | 用户验收 | 等待用户在真实环境启动二进制并进行浏览器及上游联调验收 | pending |

## 回滚策略

在 M7 删除原始 Python 与 Docker 文件之前，新 Go 代码完全位于 `src/backend/` 与 `src/web/` 增量演进，任何阶段均可直接通过 Git 回退而不影响原始 Python 实现；最终删除仅在 M0–M6 构建与自动化验证全部通过后执行。
