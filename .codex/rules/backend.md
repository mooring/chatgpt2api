# 后端规则

## 分层职责

- `src/backend/internal/api/` 负责 HTTP 鉴权、输入解析、状态码和调用领域 Module，不复制领域规则。
- `src/backend/internal/domain/` 负责领域行为、编排、状态转换、业务投影与独立 GORM Repository。
- `src/backend/internal/database/` 负责 SQLite3 / PostgreSQL / MySQL 三库连接池、DSN 归一化、跨进程迁移锁与统一 Schema 模型。
- `src/backend/internal/protocol/` 与 `src/backend/internal/upstream/` 负责 OpenAI/Anthropic 协议翻译与外部上游适配器。
- `src/backend/internal/config/` 仅负责 CLI `--env-file` 基础设施启动配置；业务配置统一由 `domain/settings` 持久化并经 Web 界面修改。

## 业务投影

- Upstream Credentials 的 AT/RT 状态、账号状态、额度结果、代理结果、任务状态、Call Record 诊断和批量事件都由后端生成。
- 批量操作返回可直接渲染的摘要和事件。前端不得在缺少事件时补造“成功、失败、删除”等业务文案。
- 单项和批量写入共享同一规范化与状态转换 Implementation；批量路径控制保存次数和并发，不能复制规则。
- Refresh Token 刷新 Access Token，与账号/额度同步是不同操作；命名、设置和事件不得混用。
- Proxy Reference 只有 `direct`、`group`、`custom`；继承是没有显式选择，不是第四种模式。Proxy Session 不提供默认出口。

## 并发和一致性

- 共享并发规则必须有一个权威实现，管理投影与实际执行不得分别限制。
- 远程批处理使用有界并发、超时和取消；本地原子批量修改不得机械拆成多次持久化。
- 锁内只做需要原子性的状态修改；网络和长耗时工作不得无理由持锁。
- 异步任务必须定义 queued、running 和终态、所有权、幂等、清理及进程重启后的行为。
- 写入后若还有缓存、索引或运行时状态，必须由拥有该不变量的 Module 一起收口。

## 安全

- 所有外部 URL、重定向和下载都必须限制协议、地址、响应大小、超时和重定向次数。
- SSRF 校验必须约束实际连接地址，不能只校验连接前的一次 DNS 结果。
- 上传与 base64 输入必须限制单项大小、数量和总大小，避免先完整读入内存后再判断。
- 路径安全、资源所有权和公开资产规则集中在拥有存储的 Module 内，不能在多个调用者复制。
- 不在日志、异常、测试快照或操作事件中输出 Access Token、Refresh Token、User Key 和敏感配置。

## Go 变更

- 所有后端源码位于 `src/backend/`，通过根目录 `Makefile` 管理构建（`make backend` / `make build`）、检查（`make lint`）和测试（`make test-backend`）。
- 后端单元测试与集成测试放在对应 Go package 内的 `*_test.go` 中；编译与测试需启用 `CGO_ENABLED=1`（SQLite3 使用 `mattn/go-sqlite3`）。
- 修改公共契约、设置、持久化或并发时，运行 `make lint && make test-backend` 验证全部测试通过。
