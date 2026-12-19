# 0004: Operation error details in the control panel

Status: pending-verification

- Owner: AccountService, RemoteImport, ImageStorageService, CallLog, and the shared operation progress UI
- Created: 2026-12-19
- Updated: 2026-12-19
- Related ADRs: none

## Problem and user outcome

Control-panel operations currently expose result counters such as “失败 1”
without consistently showing the concrete backend error. Administrators need
each failed account, remote import file, WebDAV file, prompt source, or log
cleanup to render the backend-provided reason in the operation drawer, toast,
or confirmation surface.

## Current behavior and evidence

Before this change:

- `OperationProgressDrawer.vue` accepted an `error` prop but only used it for
  color; account bulk failures did not append a timeline event, so catch paths
  and import failures showed only a failed badge and counters.
- Account async operations dropped `ResolveSelection` errors from the start
  response, `DeleteAsync`/`BatchUpdateAsync` ignored database errors, and
  `ImportAccounts` ignored `sync_after_import` failures.
- Remote CPA and Sub2API import jobs never populated `events`, ignored
  `ImportAccounts` errors, and used generic `download failed` / `fetch failed`
  messages.
- `ImageStorageService.SyncLocalToWebDAV` returned only counters and discarded
  per-file read/upload errors.
- Prompt source refresh returned `source_errors` but the operation drawer only
  showed the aggregate count.
- `CallLog.Delete` ignored database errors and returned a successful zero count.

## Scope

- In scope:
  - Render concrete operation errors in the shared operation progress drawer.
  - Project admission, import, sync, cleanup, remote-import, WebDAV sync,
    prompt-source refresh, and log-delete failures with detail.
  - Preserve existing result summaries and timeline events.
  - Update contract documentation and `CHANGELOG.md`.
- Non-goals:
  - No new persistence, job recovery, or retry engine.
  - No change to authentication, settings, image tasks, or Studio task
    lifecycle.
  - No redesign of operation drawers or page layouts.

## Domain language

Uses existing terms from [`../../CONTEXT.md`](../../CONTEXT.md): Upstream
Account, Account Repository, Image Asset, Prompt Source, Prompt Library, Call
Record, Proxy Group, Proxy Reference, Editable File Task. “Operation progress”
remains the existing in-process account/import projection; “operation error
detail” means the backend-provided message rendered alongside counters and
events.

## Unique owners

| Concern | Authoritative owner | Interface consumed by others | Forbidden mirror or fallback |
| --- | --- | --- | --- |
| Account operation errors and events | `account.Service` | `OperationProgress`, `OperationEvent`, `MutationError` | Vue synthesizing account failure reasons |
| Remote import job errors and events | `remoteimport.Service` | `ImportJob.errors`, `ImportJob.events`, `ImportJob.error` | Panel-only failure summaries |
| WebDAV sync file errors | `imagestorage.Service` | `SyncLocalToWebDAV` result `errors` | Frontend file-path guessing |
| Prompt source errors | `prompt.Service` | `source_errors` | Vue reclassifying source failures |
| Log deletion error | `calllog.Service` | `POST /api/logs/delete` error response | Frontend treating zero as success |
| Error rendering and drawer lifecycle | Shared Vue operation UI | `OperationProgressDrawer` props and events | Per-page duplicated alert markup |

## Backend Modules and Interfaces

- `account.Service` async methods accept admission `MutationError` values,
  include them in progress totals/events/result errors, and produce explicit
  status, tone, summary items, and error summary when all targets fail.
  `ImportAccounts` emits failure events for import and `sync_after_import`
  errors. `CleanupImportedAbnormal` and `CleanupAccounts` return errors.
- `remoteimport.Service` populates `ImportJob.Events` from remote failures and
  import result events, copies structured errors into `ImportJob.Errors`,
  exposes concrete HTTP status or transport errors, and sets failed/partial
  status and error text. `GetJob` copies slices to avoid exposing mutable job
  state.
- `imagestorage.Service.SyncLocalToWebDAV` returns `errors: [{path, error}]`
  alongside uploaded/skipped/failed counters.
- `calllog.Service.Delete` returns an error instead of a false successful zero.
- Existing routes remain unchanged.

## Frontend interaction and responsive behavior

`OperationProgressDrawer` renders a dedicated wrapped `role="alert"` error
block when `error` is present, in addition to the existing metrics and timeline
events. Account progress shows “失败” whenever an error exists even if an
earlier `status_label` was present. The account import confirmation includes
the first failed reasons and points to the task timeline for the rest. Prompt
source refresh and WebDAV sync render each backend error item in the timeline.
Remote import polling shows the concrete polling failure in its retrying status.
The drawer remains a single scroll owner for its event list; the error block
wraps long text and uses the same mobile padding as the rest of the drawer.

## Persistence impact

No schema, migration, storage ownership, or retention change. Operation errors
remain in-process for account/remote jobs as before; WebDAV sync errors are
returned only in the operation response.

## Concurrency, security, and failure behavior

Remote jobs retain their existing single active job per source. Error text is
already sanitized by existing upstream/account error boundaries and does not
include credentials. `GetJob` returns slice copies to protect concurrent
polling reads. No new retry or cancellation behavior is introduced.

## Acceptance criteria

- [ ] Account operation drawer displays the concrete `error` message when an
      operation fails, including admission, import, and database failures.
- [ ] Remote CPA/Sub2API import failures show concrete fetch/import reasons in
      job events and error text instead of only counters.
- [ ] WebDAV sync and prompt source refresh show per-item error details.
- [ ] Log deletion failures surface the backend error rather than reporting
      successful deletion of zero rows.
- [ ] Existing success summaries, timeline events, and page layouts remain
      valid on desktop and narrow screens.

## Verification matrix

| Acceptance criterion | Verification level | Evidence required | Status |
| --- | --- | --- | --- |
| Account operation admission and import/sync failure projection | Unit | `go test ./internal/domain/account` new failure projection test | passed |
| Remote import concrete errors and events | Unit | `go test ./internal/domain/remoteimport` new CPA/Sub2API tests | passed |
| WebDAV per-file error projection | Unit | `go test ./internal/domain/imagestorage` new sync error test | passed |
| Backend checks and full tests | Build/test | `make lint && make test-backend`: all packages passed | passed |
| Frontend typecheck and production build | Build | `cd src/web && bun run build`: 620 modules transformed and built | passed |
| Operation drawer error block on desktop and narrow viewport | Browser inspection | Isolated browser check | pending |
| User accepts visible behavior | User confirmation | User verification after review | pending |

## Documentation and CHANGELOG impact

- `docs/control-panel-data-contract.md` adds the operation error projection
  contract.
- `CHANGELOG.md` Unreleased records the operation error detail fix.
- No ADR is required because existing service and projection owners remain
  authoritative and no persistent ownership changes.

## ADR requirement

Not required: this extends existing operation result projections and shared UI
rendering without introducing a new durable boundary.

## Rollback

Revert the operation error projection and forwarding changes; no persisted data
migration is involved. Existing saved accounts and settings are unaffected.

## Unresolved questions

- User acceptance of the visible operation error details remains pending until
  the rebuilt UI is reviewed.
