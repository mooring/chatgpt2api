# 二进制部署与服务管理指南

Status: current

ChatGPT2API 仅提供**纯二进制部署**（已移除所有 Docker 与 Python 运行时依赖）。前端 Vue 控制台默认通过 `go:embed` 嵌入单一 Go 二进制中，并支持 `--web-dir` / `CHATGPT2API_WEB_DIR` 覆盖。

## 1. 使用 Makefile 编译

前置要求：
- [mise](https://mise.jdx.dev)（通过根目录 [`../mise.toml`](../mise.toml) 统一管理 Go 与 Bun 版本；执行 `mise install` 或 `make tools` 自动安装）
- C 编译器 `gcc`/`clang`（SQLite3 使用 CGO `mattn/go-sqlite3`）
- GNU Make

```bash
# 安装 mise.toml 声明的 Go 与 Bun 工具链
mise install

# 编译前端（Bun）并构建嵌入式单二进制 bin/chatgpt2api
make build

# 运行静态检查与后端测试
make lint
make test-backend

# 打包当前平台发布归档 dist/chatgpt2api-v<VERSION>-<os>-<arch>.tar.gz
make package
```

## 2. 启动配置（`.env` 参数与界面配置）

复制 [`.env.example`](../.env.example) 为 `.env` 并修改 `CHATGPT2API_AUTH_KEY`：

```bash
cp .env.example /etc/chatgpt2api/.env
chmod 600 /etc/chatgpt2api/.env
```

`.env` 仅包含最小基础设施启动项：
- `CHATGPT2API_HOST`（默认 `0.0.0.0`）
- `CHATGPT2API_PORT`（默认 `3000`）
- `CHATGPT2API_AUTH_KEY`（管理员主密钥，必填）
- `DATA_DIR`（默认 `./data`）
- `DATABASE_URL`（可选，默认 `sqlite:///<DATA_DIR>/chatgpt2api.db`；支持 `sqlite://`、`postgresql://`、`mysql://`）
- `CHATGPT2API_LOG_LEVEL`（`debug` | `info` | `warning` | `error`）
- `CHATGPT2API_WEB_DIR`（可选，覆盖内嵌前端目录）

其余所有业务配置（代理、并发、超时、保留策略、WebDAV/图库存储、GenBox、R2 备份、提示词源、敏感词与 AI 审核等）均在 Web 控制台界面配置并持久化至数据库。

直接运行二进制：

```bash
./bin/chatgpt2api --env-file /etc/chatgpt2api/.env
# 或简写：
./bin/chatgpt2api -e /etc/chatgpt2api/.env
```

## 3. 原生服务管理（systemd / OpenRC / macOS plist）

### 方式 A：Linux systemd

模板位于 [`../deploy/systemd/chatgpt2api.service`](../deploy/systemd/chatgpt2api.service)：

```bash
sudo make install-systemd
sudo vim /etc/chatgpt2api/.env
sudo systemctl enable --now chatgpt2api
sudo systemctl status chatgpt2api
```

卸载：`sudo make uninstall-systemd`

### 方式 B：Alpine / Gentoo OpenRC

模板位于 [`../deploy/openrc/chatgpt2api`](../deploy/openrc/chatgpt2api)：

```bash
sudo make install-openrc
sudo vim /etc/chatgpt2api/.env
sudo rc-update add chatgpt2api default
sudo rc-service chatgpt2api start
```

卸载：`sudo make uninstall-openrc`

### 方式 C：macOS launchd (`.plist`)

模板位于 [`../deploy/launchd/com.chatgpt2api.server.plist`](../deploy/launchd/com.chatgpt2api.server.plist)：

```bash
sudo make install-plist
sudo vim /etc/chatgpt2api/.env
sudo launchctl load -w /Library/LaunchDaemons/com.chatgpt2api.server.plist
```

卸载：`sudo make uninstall-plist`

### 一键二进制安装脚本

```bash
sudo bash deploy/install.sh --binary ./bin/chatgpt2api --service auto --port 3000 --auth-key your-strong-key
```
