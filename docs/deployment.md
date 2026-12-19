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

完成 `make build` 后，推荐执行 `sudo make install`：该目标会根据当前系统自动检测服务管理器（macOS 使用 launchd，Linux 优先 systemd，其次 OpenRC），调用对应平台安装目标，并直接启用和启动服务（开机自启）。如需强制指定平台，可传入 `SERVICE_MANAGER=systemd|openrc|plist`。

Linux 服务安装目标（`make install` / `make install-systemd` / `make install-openrc`）会幂等创建无登录权限的系统用户和组 `chatgpt2api`，将 `DATA_DIR`、`LOG_DIR` 与 `.env`（权限保持 `0600`）归属到该用户，再以该非 root 用户运行服务；重复执行不会重复创建账号。首次安装若 `/etc/chatgpt2api/.env` 不存在，会生成随机 `CHATGPT2API_AUTH_KEY` 并写入该文件，管理员密钥可从 `/etc/chatgpt2api/.env` 查看。单独执行 `make install-bin` 不创建服务账号。如需使用已有账号，请同步修改 systemd unit 的 `User` / `Group` 或通过 `/etc/conf.d/chatgpt2api` 覆盖 `CHATGPT2API_USER` / `CHATGPT2API_GROUP`，并自行保证目录和 `.env` 权限正确。

### 方式 A：Linux systemd

模板位于 [`../deploy/systemd/chatgpt2api.service`](../deploy/systemd/chatgpt2api.service)：

```bash
sudo make install-systemd
sudo systemctl status chatgpt2api
```

安装目标会渲染服务模板中的二进制与目录路径、执行 `systemctl enable` 并重启服务。

卸载：`sudo make uninstall-systemd`

### 方式 B：Alpine / Gentoo OpenRC

模板位于 [`../deploy/openrc/chatgpt2api`](../deploy/openrc/chatgpt2api)：

```bash
sudo make install-openrc
sudo rc-service chatgpt2api status
```

安装目标会渲染服务脚本中的二进制与目录路径、执行 `rc-update add chatgpt2api default` 并重启服务。

卸载：`sudo make uninstall-openrc`

### 方式 C：macOS launchd (`.plist`)

模板位于 [`../deploy/launchd/com.chatgpt2api.server.plist`](../deploy/launchd/com.chatgpt2api.server.plist)：

```bash
sudo make install-plist
```

安装目标会渲染 plist 中的二进制与目录路径，重新加载 `/Library/LaunchDaemons/com.chatgpt2api.server.plist`；`RunAtLoad` 会随加载自动启动服务并在开机时自启。

卸载：`sudo make uninstall-plist`

### 一键二进制安装脚本

```bash
sudo bash deploy/install.sh --binary ./bin/chatgpt2api --service auto --port 3000 --auth-key your-strong-key
```

安装脚本在 systemd / OpenRC 模式下同样会校验并创建 `chatgpt2api` 系统账号、修正目录与 `.env` 归属；账号创建或授权失败时会终止安装，不再静默忽略。
