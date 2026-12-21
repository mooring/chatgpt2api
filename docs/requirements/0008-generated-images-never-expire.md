# 0008: Generated images never expire by default

Status: pending-verification

- Owner: Image Storage module and Gallery page
- Created: 2026-12-21
- Updated: 2026-12-21
- Related: 0005 (image cache cleanup period), 0007 (image_data.db)

## Problem and user outcome

Requirement 0005 made the global cleanup period default to `0` (disabled), but
per-image `never_expire` still defaulted to `false` for every newly generated
image and no gallery UI could toggle it. If an operator later sets a positive
`image_retention_hours`, generated images would be auto-deleted. Generated
images must never expire unless explicitly unmarked.

## Scope

- `imagestorage.Service.Save` (the single entry for generated, edited, and
  imported Image Assets) stores new assets with `never_expire = true`.
- One-time backfill on image database open marks every existing Image Asset
  `never_expire = true`, guarded by the `never_expire_backfill_v1` meta
  landmark so a later explicit unmark survives restarts.
- Gallery cards show a “永不过期” badge and an infinity toggle button;
  the toolbar adds batch “设为永不过期 / 取消永不过期” for the selection.
  Both call the existing `POST /api/images/never-expire`.
- Retention cleanup, cleanup-to-target, and gallery expiry projection already
  skip `never_expire` assets (unchanged).

## Non-goals

- No new setting key; `image_retention_hours` semantics from 0005 unchanged.
- Manual delete still deletes never-expire images.

## Acceptance criteria

- [x] Newly saved image has `never_expire = true` and survives an explicit
      positive retention cleanup; unmarking restores cleanup eligibility.
- [x] Existing assets are backfilled once; explicit unmark survives reopen.
- [ ] Gallery badge/toggle and batch actions verified in browser by user.

## Verification

- `imagestorage` package tests: `TestGeneratedImagesNeverExpireByDefault`,
  `TestExistingImagesBackfilledNeverExpireOnce`.
- Full backend `make lint && make test-backend`, web `make web`.

## Rollback

Unmark images in the gallery, or revert the code change; the backfill meta
landmark remains and no files are deleted by the change itself.
