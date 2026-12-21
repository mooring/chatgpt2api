# 0005: Image cache cleanup period and default-disabled auto cleanup

Status: pending-verification

- Owner: Settings and Image Storage modules
- Created: 2026-12-21
- Updated: 2026-12-21
- Related issues/ADRs: ADR 0003 (Image Storage ownership), ADR 0004 (Application Database ownership)

## Problem and user outcome

The existing `image_retention_hours` setting defaulted to 24 hours, so a new
installation automatically deleted images older than one day without explicit
operator opt-in. Operators need an explicit image cache cleanup period setting
whose default is to keep images and perform no automatic image cleanup.

## Current behavior and evidence

- `src/backend/internal/domain/settings/service.go` stores
  `image_retention_hours` with default 24 and validation `>= 1`; it is exposed
  in the settings view and metadata.
- `src/backend/internal/app/app.go` runs retention cleanup every 30 minutes
  through `retention.Service`.
- `src/backend/internal/domain/imagestorage/service.go` falls back to 24 hours
  for non-positive retention values, deletes images older than the period, and
  projects `expired` / `expires_at` / `expires_in_seconds` in the gallery.
- `src/web/src/views/settings/SettingsBasicConfigPanel.vue` exposes the value
  as “图片自动清理” with no disabled state.

## Scope

- In scope:
  - Reuse `image_retention_hours` as the image cleanup cache period in hours.
  - Allow `0` and make `0` the default meaning “do not automatically clean up
    images”; reject negative values.
  - Preserve existing stored positive values for existing installations.
  - Make automatic cleanup, retention preview, manual image retention cleanup,
    and gallery expiry projection treat `0` as disabled.
  - Keep explicit positive cleanup overrides working for preview/manual runs.
  - Update the Settings page label, help text, and cleanup confirmation summary.
  - Keep log retention cleanup and other manual storage cleanup actions
    unchanged.

## Non-goals

- Not included: adding a new setting key or database migration.
- Not included: changing account cleanup, log retention, or manual
  “cleanup to target free space”.
- Not included: changing Image Asset storage ownership or deleting existing
  gallery files during upgrade.

## Domain language

Uses existing terms **Application Database**, **Image Storage Service**, and
**Image Asset** from `CONTEXT.md`. “Image cleanup cache period” is the
user-facing meaning of `image_retention_hours`: `0` disables automatic image
cleanup; a positive value retains images for that many hours before automatic
cleanup.

## Unique owners

| Concern | Authoritative owner | Interface consumed by others | Forbidden mirror or fallback |
| --- | --- | --- | --- |
| Retention setting default, validation, persistence | settings Service | `GET/PATCH /api/settings`, `settings.Values` | Frontend-side default or validation copy |
| Image cleanup decision and expiry projection | Image Storage Service | `RetentionCleanup`, `QueryGallery` | Gallery-side expiry recomputation |
| Retention preview/run orchestration | retention Service | `Retention.Execute`, settings cleanup endpoints | Separate image deletion scheduler |
| Cleanup scheduling | app scheduler calling retention Service | `Retention.Execute` | Image Storage background ticker |

## Backend Modules and Interfaces

- `settings.Service`: `DefaultValues().ImageRetentionHours` becomes `0`;
  validation accepts `>= 0`; `image_retention_hours` metadata reports default
  `0`, minimum `0`, unit hours.
- `imagestorage.Service.RetentionCleanup`: explicit override (including `0`)
  takes precedence; non-positive effective period returns a disabled result
  `enabled: false`, `removed: 0`, `removed_size_bytes: 0`,
  `retention_hours: 0` without deleting images. Positive periods return
  `enabled: true` and delete images older than the cutoff.
- `imagestorage.Service.QueryGallery`: when the effective period is `0`,
  returns `retention_hours: 0` and projects `expired: false`,
  `expires_at: null`, `expires_in_seconds: null`.
- `calllog.Service.RetentionCleanup`: response includes `enabled: true` for
  the shared cleanup section contract; behavior is unchanged.
- `retention.Service`: aggregates existing log and image results without
  changing totals semantics.

## Frontend interaction and responsive behavior

- Settings basic panel renames the field to “图片自动清理周期”, keeps the
  number input, and explains that `0` means no automatic cleanup (default).
- Cleanup confirmation uses backend `images.enabled`: when `false`, displays
  “图片：已关闭自动清理。” instead of an hour-based summary.
- No layout, overlay, focus, or responsive structure changes.

## Persistence impact

`system_settings.payload_json` in the Application Database continues to store
`image_retention_hours`. No schema or data migration is needed. Existing
stored positive values remain effective; new or reset default payloads use
`0`. No image files are deleted by the change itself.

## Concurrency, security, and failure behavior

Cleanup remains serialized through the existing retention scheduler lease and
Image Storage mutex/delete path. `0` takes the no-op path before scanning or
deleting files. Negative settings updates fail with validation error; no
partial persistence occurs. No new network, authorization, or sensitive-data
behavior is added.

## Acceptance criteria

- [x] New settings view reports `image_retention_hours` default `0` with
      minimum `0`; negative patch is rejected and setting `0` or positive
      values persists.
- [x] With `image_retention_hours = 0`, automatic retention cleanup, preview,
      and manual image retention cleanup remove no images and return disabled
      metadata; gallery items are not projected as expired.
- [x] Explicit positive period override still deletes images older than that
      period in Image Storage tests.
- [ ] Settings page shows the updated label/help and disabled cleanup summary.
- [x] Existing log cleanup behavior remains unchanged.

## Verification matrix

| Acceptance criterion | Verification level | Evidence required | Status |
| --- | --- | --- | --- |
| Default 0, metadata, validation, persistence | Backend unit | `settings` package tests | passed |
| Disabled cleanup no-op and gallery projection | Backend unit | `imagestorage` package test | passed |
| Explicit positive override cleanup | Backend unit | `imagestorage` package test | passed |
| Full backend regression/lint | Repository check | `make lint && make test-backend` | passed |
| Frontend contract/build | Web build | `make web` | passed |
| Visible settings behavior | Manual browser | user verification | pending |

## Documentation and CHANGELOG impact

- Update `CHANGELOG.md` Unreleased with the user-visible setting and default
  behavior change.
- No current map, ADR, or runbook changes are required; module ownership,
  routes, repositories, and deployment steps are unchanged.

## ADR requirement

Not required: this reuses the existing Settings field and Image Storage
cleanup interface without changing persistence ownership, repositories, or
cross-module architecture.

## Rollback

Set `image_retention_hours` to a positive hour value through Settings, or
revert the code change. Existing saved image files remain intact throughout.

## Unresolved questions

- None.
