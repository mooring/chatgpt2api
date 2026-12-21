# Product Requirements

Status: current

This directory owns requirements that describe intended product changes and
their acceptance criteria. It does not describe current implementation truth;
use the current implementation documents linked from
[`../README.md`](../README.md) for that purpose.

## Lifecycle

```text
draft -> approved -> implementing -> pending-verification -> implemented
   \-> rejected
```

| Status | Meaning |
| --- | --- |
| `draft` | Problem, scope, or ownership is still being discussed. |
| `approved` | The user has accepted the scope and acceptance criteria. |
| `implementing` | Work has started, but the document still expresses intent. |
| `pending-verification` | Implementation and automated checks are done; required product verification remains. |
| `implemented` | Acceptance evidence exists and affected current documentation is synchronized. |
| `rejected` | The proposal will not be implemented; the reason is recorded. |

Create a requirement from [`_template.md`](_template.md) and name it
`NNNN-short-name.md`. Keep active requirements here. Completed or rejected
requirements may move to `archive/` after links and this index are updated.

## Active requirements

- [`0008-generated-images-never-expire.md`](0008-generated-images-never-expire.md) — generated images are stored never-expire by default, existing assets backfilled once, gallery toggle/batch actions (`pending-verification`).
- [`0007-image-data-sqlite-database.md`](0007-image-data-sqlite-database.md) — image tasks and image catalog move to the dedicated `DATA_DIR/image_data.db` SQLite Image Database with one-time legacy JSON import (`pending-verification`).
- [`0006-prompt-source-single-and-failed-sync.md`](0006-prompt-source-single-and-failed-sync.md) — per-source sync and failed-only retry for prompt sources, including pending summary accounting (`pending-verification`).
- [`0005-image-cache-cleanup-period.md`](0005-image-cache-cleanup-period.md) — image retention period reuses `image_retention_hours`, with `0` as the default disabled state (`pending-verification`).
- [`0004-operation-error-details.md`](0004-operation-error-details.md) — concrete operation error details in account, remote import, WebDAV sync, prompt source, and log deletion flows (`pending-verification`).
- [`0003-go-rewrite-and-binary-deployment.md`](0003-go-rewrite-and-binary-deployment.md) — Go backend rewrite, `src/` module layout, tri-database support, and binary-only deployment (`pending-verification`).
- [`0002-account-memory-controls.md`](0002-account-memory-controls.md) — memory
  state filtering and single/batch controls (`pending-verification`).
- [`0001-image-gif-output.md`](0001-image-gif-output.md) — GIF/SVG output and
  gpt-image-2.6 compatibility (`implementing`).

PRDs are planning evidence, never proof that the product already behaves as
described.
