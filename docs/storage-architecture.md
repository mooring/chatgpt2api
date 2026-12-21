# 存储架构

Status: current

## 核心边界

结构化控制面数据共享一个 **Application Database**（由 Go 后端通过 `GORM` 访问），同时支持 **SQLite3（CGO `mattn/go-sqlite3`）**、**PostgreSQL** 和 **MySQL** 三种数据库。未设置 `DATABASE_URL` 时默认使用 `<DATA_DIR>/chatgpt2api.db`。

同一个物理数据库不等于同一个 Repository：业务规则、事务边界和读写接口仍由各 `src/backend/internal/domain/*` 模块独立拥有。

| 数据 | 权威模块 | 持久化位置 |
| --- | --- | --- |
| 上游账号、账号分组与 User Key | `domain/account`, `domain/auth` | Application Database (`upstream_accounts`, `account_groups`, `user_keys`) |
| 系统配置（全部 Web 界面配置） | `domain/settings` | Application Database (`system_settings`，乐观锁 `revision`) |
| 代理组与默认出口配置 | `domain/proxy` | Application Database (`proxy_groups`, `proxy_defaults`) |
| 调用日志与序列状态 | `domain/calllog` | Application Database (`call_records`, `call_record_sequences`) |
| 概览 30 天小时指标投影 | `domain/metrics` | Application Database (`dashboard_metric_state`, `dashboard_metric_hourly`, `dashboard_metric_model_hourly`) |
| 提示词源、远程导入、清理/备份状态、租约、Editable File Tasks | 各自领域模块 | Application Database 各自独立表 |
| Studio 图片任务 | `domain/imagetask` | `<DATA_DIR>/image_tasks.json` |
| 图片资产、索引、标签与缩略图 | `domain/imagestorage` | 本地 `<DATA_DIR>/images/` 与可选 WebDAV，索引位于 `<DATA_DIR>/image_index.json` / `image_tags.json` |
| PPT / PSD 可编辑文件资产 | `domain/editablefile` | `<DATA_DIR>/files/{ppt,psd}/asset-*` |
| 实时活跃请求与宿主机运行采样 | `domain/monitor` | 进程内存 |

## 数据库选择与迁移

`DATABASE_URL` 是唯一数据库选择入口（配置在 `.env` 或进程环境变量中）：

- **SQLite3**：`sqlite:///path/to/chatgpt2api.db`（自动开启 `WAL`、`foreign_keys=ON`、`busy_timeout=30000`、`synchronous=NORMAL`）
- **PostgreSQL**：`postgresql://user:password@host:5432/chatgpt2api?sslmode=disable`
- **MySQL**：`mysql://user:password@host:3306/chatgpt2api`（自动归一化为 `utf8mb4` + `parseTime=True` + `loc=UTC`）

启动初始化时通过跨进程锁执行版本化 Schema 迁移（SQLite `BEGIN IMMEDIATE`、PostgreSQL `pg_advisory_xact_lock`、MySQL `GET_LOCK`），迁移记录保存在 `schema_migrations`。

## Image Database

图片任务与图片资产目录不进入 Application Database，而是落在固定的 `<DATA_DIR>/image_data.db`（SQLite，`internal/imagedb` 包独占访问，含 `image_assets`、`image_tags`、`image_tasks`、`image_db_meta` 四张表）。首次启动时若存在旧版 `image_tasks.json` / `image_index.json` / `image_tags.json`，会通过 `image_db_meta` 标记做一次性导入。备份时以 `VACUUM INTO` 生成 `data/image-data.sqlite3` 快照（可选剔除任务表）。

## R2 加密备份快照

内置 Cloudflare R2 备份使用纯 Go OpenSSL 兼容 AES-256-CBC（PBKDF2-SHA256）加密，不依赖宿主机 `openssl` 命令，并针对三种数据库生成一致性快照：

- SQLite3：`VACUUM INTO` -> `data/application-database.sqlite3`
- PostgreSQL：`pg_dump --format=custom` -> `data/application-database.pgdump`
- MySQL：`mysqldump --single-transaction` -> `data/application-database.mysqldump.sql`
