# 0007: Image tasks and image catalog in a dedicated SQLite Image Database

Status: pending-verification

- Owner: Image Storage, Studio Image Task, and imagedb modules
- Created: 2026-12-21
- Updated: 2026-12-21
- Related issues/ADRs: ADR 0003 (Image Storage ownership), ADR 0004 (Application Database ownership), ADR 0005 (tri-database Application Database)

## Problem and user outcome

Image task state and the image catalog were persisted as whole-file JSON
(`image_tasks.json`, `image_index.json`, `image_tags.json`) in `DATA_DIR`.
Whole-file rewrites on every task update or tag edit are not concurrent-safe
across processes, cannot be snapshotted transactionally, and lose history when a
write is interrupted. Operators need the same durable, queryable persistence as
the rest of the control plane for image state.

## Current behavior and evidence

- `src/backend/internal/domain/imagetask/service.go` loaded and rewrote
  `DATA_DIR/image_tasks.json` on every submit, status change, and restart
  normalization.
- `src/backend/internal/domain/imagestorage/service.go` kept the gallery index
  and tags in `DATA_DIR/image_index.json` / `DATA_DIR/image_tags.json` and
  rewrote both files on every save, tag change, and delete.
- `src/backend/internal/domain/backup/service.go` archived those three JSON
  files verbatim.

## Scope

- In scope:
  - New `internal/imagedb` package owning a dedicated SQLite database at
    `DATA_DIR/image_data.db` with `image_assets`, `image_tags`, `image_tasks`,
    and `image_db_meta` tables.
  - Migrate `imagestorage.Service` catalog persistence to per-row writes.
  - Migrate `imagetask.Service` task persistence to per-row upserts, keeping the
    500-task pruning and restart-interrupted normalization.
  - One-time legacy import of the three JSON files, guarded by `image_db_meta`
    landmarks so it runs at most once.
  - Backup archives `data/image-data.sqlite3` produced via `VACUUM INTO`
    instead of the JSON files; `Include.ImageTasks` still controls whether task
    rows are present in the snapshot.
- Non-goals:
  - Not included: moving image asset rows into the Application Database.
  - Not included: deleting the legacy JSON files after import.
  - Not included: changing API contracts, gallery semantics, or retention rules.

## Domain language

Uses existing terms **Image Asset**, **Image Storage Service**, and **Studio
Image Task** from `CONTEXT.md`. New term: **Image Database** — the fixed
`DATA_DIR/image_data.db` SQLite database owned exclusively by `internal/imagedb`
and consumed by the image storage and image task services.

## Unique owners

| Concern | Authoritative owner | Interface consumed by others | Forbidden mirror or fallback |
| --- | --- | --- | --- |
| Image catalog rows and tags | Image Storage Service via imagedb | `imagestorage.Service` index/tags projection | JSON index files rewritten by callers |
| Image task rows and pruning | Studio Image Task service via imagedb | `imagetask.Service` task projection | JSON task files rewritten by callers |
| Database open/migrate/legacy import | imagedb package | `imagedb.Open`, `Database.Snapshot` | Direct SQL access from domain services |
| Backup snapshot | backup Service | `Database.Snapshot` | Archiving stale JSON files |

## Backend Modules and Interfaces

- `imagedb.Open(dataDir)` opens/creates `image_data.db`, migrates its schema,
  and performs the guarded one-time legacy import; `Close()` releases the pool.
- `imagedb.Database.Snapshot(ctx, destPath, includeTasks)` writes a consistent
  `VACUUM INTO` copy, optionally deleting `image_tasks` rows from the copy.
- `imagestorage.NewService(dataDir, db, settingsSvc)` loads the catalog from
  rows and writes per-row on save/delete/tag changes.
- `imagetask.NewService(imageDB, settingsSvc, ...)` loads tasks from rows and
  upserts single rows on submit/status change.

## Frontend interaction and responsive behavior

No frontend contract or layout change; API responses are unchanged.

## Persistence impact

Authoritative store moves from three JSON files to `DATA_DIR/image_data.db`.
Legacy JSON is imported once into a new empty database; existing files remain
on disk untouched. Backups carry `data/image-data.sqlite3`. Task history keeps
the previous 500-row pruning; catalog data is never auto-deleted by the change
itself.

## Concurrency, security, and failure behavior

The image database uses a single-connection pool with WAL and busy timeout, so
row writes are serialized and crash-safe. Legacy import is idempotent through
meta landmarks and row-existence checks. Snapshot failures abort the backup
build; legacy import failure aborts startup with a concrete error.

## Acceptance criteria

- [x] Gallery catalog, tags, and image tasks persist in `image_data.db` and are
  reloaded from rows across service restarts.
- [x] Legacy `image_tasks.json` / `image_index.json` / `image_tags.json` are
  imported once; interrupted-task normalization still marks non-terminal tasks
  as failed.
- [x] Backup archive contains `data/image-data.sqlite3` plus the images and
  editable-file directories.
- [x] All backend package tests pass against the new persistence.

## Verification matrix

| Acceptance criterion | Verification level | Evidence required | Status |
| --- | --- | --- | --- |
| Row persistence and restart reload | Backend unit | `imagetask` / `imagestorage` package tests | passed |
| Legacy import and interruption contract | Backend unit | `imagetask` interrupted-task test | passed |
| Backup snapshot entry | Backend unit | `backup` package test | passed |
| Full backend regression/lint | Repository check | `make lint && make test-backend` | passed |
| Frontend contract/build | Web build | `make web` | passed |
| Upgrade on a live installation | Manual | operator verification after upgrade | pending |

## Documentation and CHANGELOG impact

- Updated `docs/storage-architecture.md` and `docs/maps/system-map.md` to
  describe the Image Database.
- Updated `CHANGELOG.md` Unreleased with the new image persistence location.

## ADR requirement

Not required as a new ADR: this is a storage-format migration inside the
existing Image Storage ownership boundary and does not change the tri-database
Application Database decision of ADR 0005. ADR 0003's statement that the
catalog implementation remains JSON is superseded by this change; the
ownership- consolidation rationale still holds.

## Rollback

Revert the code change; the legacy JSON files were never deleted, so a reverted
binary resumes reading them (tasks submitted after the upgrade remain in
`image_data.db` and are then ignored by the old binary).

## Unresolved questions

- None.