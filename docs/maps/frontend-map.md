# Frontend Map

Status: current

The Vue 3 + TypeScript + `nanocat-ui` console lives under
[`../../src/web/`](../../src/web/). Production builds (`make web`) are synced to
`src/backend/internal/webui/dist/` and embedded into the Go binary via
`go:embed`.

## Route ownership

The route source is [`../../src/web/src/router/routes.ts`](../../src/web/src/router/routes.ts).

| Route | Page owner | Principal adapters |
| --- | --- | --- |
| `/login` | `Login.vue` | `authApi` |
| `/` | `Dashboard.vue` | `dashboard/useDashboardPage.ts`, `statsApi` (`runtime_mode: "binary"`, `go_version`) |
| `/accounts` | `Accounts.vue` | `accounts/useAccountsPage.ts`, `accountsApi`, `accountImportsApi` |
| `/settings` | `Settings.vue` | Settings, Prompt Sources, User Keys, R2 Backup, CPA/Sub2API runtimes (`go_lanczos3` / `go_catmullrom`) |
| `/proxy` | `Proxy.vue` | `proxyApi` |
| `/logs` | `Logs.vue` | `logsApi` |
| `/monitor` | `Monitor.vue` | `monitorApi` |
| `/gallery` | `Gallery.vue` | `galleryApi` |
| `/studio` | `Studio.vue` | Chat stream, `imageTasksApi`, `editableFileTasksApi`, `promptsApi`, `modelsApi` |
| `/debug` | Redirect only | Redirects to `/studio` |

`AppShell.vue` owns authenticated navigation and displays the read-only current
version fetched from `/version` (online update and cloud version-check dialogs
have been removed).
