# Storage migration lifecycle — consistency design

This document describes the state machine and consistency rules behind the
user-facing storage migration (`internal/delivery/http/storage_migration.go`,
`internal/usecase/storage/migration.go`,
`internal/repository/mysql/storage.go` + `migration_lifecycle.go`).

The user moves their files from the built-in MinIO backend
(`internal_minio`) to an external S3-compatible bucket (`external_s3`) and
back. While a migration runs, uploads, commits and deletes keep working through
the same quota ledger. The migration must never leave a half-migrated bucket
or a job stuck in `running` after a restart.

## Lifecycle

```
                 POST /v1/storage/migration
   (no active job) ───────────────────────► pending (queued, durable row)
                                                │
                          worker kick / cron / RecoverAndProcess
                                                ▼
                                            running (claim CAS + per-user lock
                                            + heartbeat, phase=copy|finalize|cleanup)
                          ┌─────────────────────┼──────────────────────┐
            all objects copied+verified,   copy error / backend      cancel flag
            cutover done, source deleted   failure (retryable)       observed
                          ▼                       ▼                        ▼
                     completed              failed ──(retry resume)──► running
                                                                   │
                                                     cancel finalize: delete target
                                                     manifest keys, release hold
                                                                   ▼
                                                              cancelled
```

- **pending** — row inserted by `CreateMigration`. A transaction locks the
  `users` row and counts `pending/running` jobs for the user, so two concurrent
  starts cannot both insert: the loser gets `ErrMigrationActive` → HTTP `409`.
- **running** — `ClaimMigration` atomically moves `pending/failed → running`
  and records `worker_id` + `heartbeat_at`. A Redis per-user lock
  (`storage:migration:user:<uid>`, 60 s TTL, renewed every 15 s) is
  defence-in-depth across replicas; the in-process `running` map single-flights
  the same job inside one process.
- **failed** — any copy/verify/cutover/delete error is recorded with
  `FailMigration`, which updates only `state/last_error/heartbeat_at` and
  **preserves the manifest** (`verified_keys`, counters). The periodic worker
  lists `pending` and `failed` and resumes: verified keys are skipped.
- **completed** — after every object is copied and size/ETag-verified, the
  cutover switches `user_storage_config.storage_type` (the commit point),
  then source objects are deleted idempotently. `CompleteMigration` writes the
  terminal row and clears a stale cancel flag.
- **cancelled** — see cancellation rules below.

Progress (counters + the ordered `verified_keys` manifest) is persisted after
every object, so a resumed run continues from the manifest rather than
re-deriving progress.

## Cancellation guarantees

`POST /v1/storage/migration/:id/cancel` is idempotent:

- `completed`/`cancelled` → `204` no-op, no side effects.
- `pending/running/failed` → `RequestMigrationCancel` sets the durable
  `cancel_requested=1` flag. The flag is the cross-process/restart channel;
  an in-process control channel additionally signals a kicked runner promptly.
- A runner observes the flag at every object boundary (and before cutover) and
  **stops issuing new writes**.
- During the `copy` phase (before cutover) the source is untouched and every
  target write is recorded in the manifest. Cancel finalization deletes all
  manifest keys from the **target**, releases the migration quota hold exactly
  once, and only then transitions the row to `cancelled`
  (`MarkMigrationCancelled`). If cleanup deletes fail, the job stays `failed`
  with the cancel flag set; recovery or a repeated cancel retries cleanup —
  the API never reports `cancelled` while residue may remain.
- After cutover the target is the active backend and holds the migrated data;
  a late cancel cannot roll the switch back safely (some source deletes may
  already have happened). The run finishes source cleanup and reports
  `completed`; the cancel request is acknowledged but the commit point has
  passed. This boundary is encoded by `phase`.

Repeated cancel calls never double-release quota: the release is a transaction
that locks the migration row, checks `quota_held`, decrements
`user_storage_quota.reserved_bytes` by `quota_bytes` with `GREATEST(...,0)`,
and clears `quota_held` in the same tx. A second release is a no-op.

## Restart recovery

At scheduler start the migration worker runs immediately (not after the usual
tick) and invokes `MigrationService.RecoverAndProcess`:

1. `ReclaimInterruptedMigrations` moves `running` rows with
   `heartbeat_at < now-90s` back to `pending` (a live worker heartbeats every
   15 s and the lock renewer keeps the Redis lock alive).
2. `ProcessPending` resolves each job's source/target pair and runs the
   resumable pipeline. A job with `cancel_requested=1` enters cancel
   finalization even if it died mid-cleanup.

The startup schema ensure (`EnsureStorageMigrationLifecycle`, idempotent
`information_schema` checks + `ALTER`) adds the lifecycle columns to databases
created from older dumps; `migrations/storage_migration_lifecycle.sql` is the
manual equivalent.

## Shared quota state

`GET /v1/storage/quota` reports `quota_bytes / used_bytes / reserved_bytes /
available_bytes` from `user_storage_quota`, the same ledger used by the
presigned-upload reservation and commit flow
(`ReservationService` + Redis reservation records).

- A migration takes a transient hold for the total size of its source batch
  (`ReserveMigrationQuota`, keyed by migration ID, idempotent across resume).
  This makes concurrent upload reservations see the reduced available budget.
- New presigned uploads during migration reserve/commit through the normal
  path: `reserved += size` on presign, `reserved -= size; used += size` on
  commit. The migration hold and upload reservations share one counter.
- On completion the migration hold is released (the migrated bytes were
  already in `used_bytes` from their original commits; logical usage does not
  double-count). On cancel/failure the hold is released by the same
  idempotent ledger. Committed uploads during the migration remain counted.

## HTTP surface

| Method | Path | Behaviour |
| --- | --- | --- |
| `POST` | `/v1/storage/migration` | Create queued job + background kick; `200 {id,state:"pending",source_type,target_type}`; `409` when a job is active for the user; `400` when the target backend is not configured. |
| `GET` | `/v1/storage/migration/:id` | Stable snake_case DTO with state, phase, counters, `cancel_requested`, `last_error`, `verified_keys`, timestamps; `404` for unknown/other-user ids; `400` for malformed ids. |
| `POST` | `/v1/storage/migration/:id/cancel` | Idempotent `204`; `404` unknown/other-user; `500` only if durable cancel persistence fails. |
| `GET` | `/v1/storage/quota` | Shared ledger view. |
| `POST` | `/v1/storage/presigned-upload` / `POST /v1/storage/commit` | Existing reservation flow, unchanged accounting, correct while a migration runs. |

## Verification map

- `internal/usecase/storage/migration_lifecycle_test.go` — the four paths at
  the service level plus quota interleaving and single-flight.
- `internal/delivery/http/storage_migration_test.go` — the four paths through
  the real Gin routes and quota JSON invariants.
- `internal/repository/mysql/storage_migration_lifecycle_integration_test.go`
  (`-tags integration`) — real MySQL 8.4 SQL behaviour.
- `examples/migration-demo` — `go run ./examples/migration-demo` zero-dep
  walkthrough of all four paths.
- `examples/storage-migration` — Docker Compose MySQL + MinIO + Redis and the
  curl walkthrough against the real server.
