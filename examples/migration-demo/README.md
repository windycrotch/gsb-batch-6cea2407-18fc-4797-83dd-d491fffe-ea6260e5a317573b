# Storage migration lifecycle — runnable sample

This directory contains a **zero-dependency** executable walkthrough of the
storage migration state machine implemented in
`internal/usecase/storage/migration.go`. It uses in-memory object backends and
an in-memory durable store that implements the same lifecycle interfaces as
the MySQL repository (`internal/repository/mysql/storage.go` and
`migration_lifecycle.go`). No MySQL, Redis or MinIO is required.

## Run

From the repository root (Go 1.22+):

```bash
go run ./examples/migration-demo
```

Expected output ends with:

```text
ALL MIGRATION LIFECYCLE SCENARIOS PASSED
```

The program exits non-zero if any invariant fails.

## What it demonstrates

| Scenario | Asserted invariants |
| --- | --- |
| **1. Normal completion** | `pending → running → completed`; every object is copied, size/ETag-verified, cut over, and deleted from the source; target holds the full batch; the migration quota hold is released exactly once and committed usage is unchanged. |
| **2. Cancel during copy** | `POST .../cancel` semantics: the durable cancel flag stops new writes at the next safe point; objects already written to the target are deleted before the row becomes `cancelled`; the source is untouched; the quota hold is released once; repeated cancels (3×) are idempotent and never release twice. |
| **3. Restart recovery** | A job left in `running` by a killed process is re-queued by `RecoverInterrupted` and resumed from the persisted `verified_keys` manifest (no double copy accounting, hold not re-acquired). A crash mid-cancel is finalised by the recovery pass: target objects cleaned, quota released, state `cancelled`. |
| **4. Concurrent initiation** | Two starts for the same user: exactly one creates a durable job and enters execution; the other receives `ErrMigrationActive` (mapped to HTTP `409 Conflict`). Only one row exists and the winner completes the batch alone. |

The same four paths are covered by automated tests:

- `internal/usecase/storage/migration_lifecycle_test.go` — service-level
  lifecycle, cancellation cleanup, restart recovery, single-flight and
  quota-ledger idempotency (including sharing the quota counter with upload
  reservations/commits).
- `internal/delivery/http/storage_migration_test.go` — HTTP-level tests
  through the real Gin routes (`GET/POST /v1/storage/migration...`,
  `GET /v1/storage/quota`, presigned upload + commit) with the four paths and
  quota self-consistency.
- `internal/repository/mysql/storage_migration_lifecycle_integration_test.go`
  (`//go:build integration`) — the real SQL: active-migration guard, claim
  CAS, JSON manifest round-trip, idempotent quota hold/release, stale-job
  reclamation and the idempotent `ALTER TABLE` upgrade.

For a walkthrough against real MySQL + MinIO + Redis and the HTTP API, see
[`../storage-migration/README.md`](../storage-migration/README.md).
