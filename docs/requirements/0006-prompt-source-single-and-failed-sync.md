# 0006: Per-source and failed-only prompt source synchronization

Status: pending-verification

- Owner: Prompt Library module and Settings prompt-source surface
- Created: 2026-12-21
- Updated: 2026-12-21
- Related issues/ADRs: ADR 0001 (backend owns control-panel semantics), ADR 0004 (Application Database ownership)

## Problem and user outcome

Prompt sources could previously only be refreshed all at once from the Settings
page, even though the backend already exposed a single-source refresh route.
When one upstream failed, operators had to resync every enabled source. Each
non-built-in source needs an individual sync action, and failed sources need a
failed-only retry action that reports per-source success or concrete errors.

## Current behavior and evidence

- `src/backend/internal/domain/prompt/service.go` provides `RefreshAll` and
  `RefreshSource`; both persist snapshots and failures through
  `refreshOneRow`.
- `src/backend/internal/api/prompts.go` exposes all-source and single-source
  refresh routes, but no failed-only route.
- `src/web/src/views/settings/SettingsPromptSourcesPanel.vue` only renders one
  “更新本地快照” action and enable checkboxes; `usePromptLibraryRuntime` only
  exposes all-source refresh.
- The library `sync_summary` counted only succeeded and failed sources while
  the frontend contract required `succeeded + failed === total`, leaving
  pending sources unaccounted for.

## Scope

- In scope:
  - Add `POST /api/admin/prompt-sources/refresh-failed` backed by
    `prompt.Service.RefreshFailed`, refreshing only enabled sources whose last
    sync failed.
  - Keep the existing single-source refresh route as the authority for
    per-source sync.
  - Add per-source “同步” action for non-built-in prompt sources.
  - Show “只同步失败项 (N)” when failed sources exist.
  - Show per-source results and concrete error messages in the existing
    operation progress drawer.
  - Add explicit `pending` to the sync summary and update frontend contract
    validation/status projection.
  - Preserve existing snapshots when a refresh fails; only successful
    refreshes replace them.
- Non-goals:
  - Not included: concurrent source downloads, cancelable refresh jobs,
    custom source creation/editing, or automatic background sync scheduling.
  - Not included: changing prompt parsing or snapshot persistence ownership.

## Domain language

Uses existing **Prompt Source** and **Prompt Library** terms from `CONTEXT.md`.
“Failed-only sync” refreshes the enabled Prompt Sources currently projected as
failed without touching pending, synced, or disabled sources.

## Unique owners

| Concern | Authoritative owner | Interface consumed by others | Forbidden mirror or fallback |
| --- | --- | --- | --- |
| Source selection, fetch, parse, snapshot/failure persistence | prompt Service | `RefreshAll`, `RefreshSource`, `RefreshFailed`, `GetLibrary` | Frontend-side source fetch or snapshot writes |
| Sync summary and per-source state projection | prompt Service | `sync_summary`, `synchronized`, source fields | Frontend-reported sync state |
| Operation progress presentation | Settings prompt-source runtime | existing operation progress drawer | Backend layout or progress state |

## Backend Modules and Interfaces

- `prompt.Service.RefreshFailed(ctx)`: selects enabled sources with non-empty
  `last_error` in stable ID order and runs each through `refreshOneRow`,
  preserving existing snapshots on failure.
- `prompt.Service.GetLibrary`: `sync_summary` gains `pending`; `total` equals
  enabled source count; `succeeded + pending + failed = total`; pending or
  partial failures use `partial`/`warning`, and all-failed uses
  `failed`/`danger`.
- `api/prompts.go`: mounts `POST /api/admin/prompt-sources/refresh-failed`
  behind admin auth alongside existing refresh routes.
- Existing `RefreshSource(sourceID)` remains unchanged in behavior.

## Frontend interaction and responsive behavior

- Settings prompt-source rows keep their existing grid/stacking and add a
  compact outline “同步” button before the enable checkbox for non-built-in
  sources; only the active source shows “同步中...”.
- Header actions show an outline “只同步失败项 (N)” button when
  `source_error_count > 0`, next to the existing primary all-source action.
- Sync actions use the existing operation progress drawer with per-source
  success/error timeline events. No new overlay, scroll owner, or breakpoint.
- API transport validates the new `pending` summary field and sum invariant.

## Persistence impact

Reuses `prompt_sources` records (`snapshot_json`, `last_error`, `last_status`,
`last_synced_at`, `updated_at`) in the Application Database. No schema or
migration change. Failed refreshes keep the previously persisted snapshot.
Successful single/failed-only refresh replaces only the selected source
snapshot.

## Concurrency, security, and failure behavior

Existing frontend mutation busy guard prevents overlapping prompt mutations.
Backend refresh remains sequential per request through existing bounded fetch
timeouts and size limits behind admin authorization. Failed-only selection is
re-read from persisted `enabled` and `last_error` state; errors remain attached
to individual sources and never delete existing snapshots.

## Acceptance criteria

- [x] Single-source sync hits only the selected source URL, updates its
      snapshot, and clears its previous error.
- [x] Failed-only sync hits only enabled failed sources; recovered sources
      clear errors, still-failing sources keep concrete errors, and
      pending/synced sources are not fetched.
- [x] Library summary exposes `pending`, counts all enabled sources, and
      satisfies `succeeded + pending + failed = total`.
- [ ] Settings UI shows per-source sync buttons and failed-only retry when
      failures exist; operation progress reports per-source outcomes.
- [x] Existing all-source refresh and prompt parsing behavior remain intact.

## Verification matrix

| Acceptance criterion | Verification level | Evidence required | Status |
| --- | --- | --- | --- |
| Single source and failed-only backend behavior | Backend unit | `prompt` package test | passed |
| Summary pending contract and frontend validation | Backend unit + web build | `prompt` test + `make web` | passed |
| Full backend regression/lint | Repository check | `make lint && make test-backend` | passed |
| Visible settings behavior and responsive layout | Manual browser | user verification | pending |

## Documentation and CHANGELOG impact

- Update `CHANGELOG.md` Unreleased with individual and failed-only prompt
  source sync.
- No current map, ADR, or runbook changes required; module ownership, routes
  host, repositories, and deployment steps are unchanged.

## ADR requirement

Not required: extends the existing Prompt Library service and Settings page
interface without changing ownership, persistence, or cross-module lifecycle.

## Rollback

Revert the code changes. Existing prompt source snapshots and source rows remain
valid; no data cleanup is required.

## Unresolved questions

- None.
