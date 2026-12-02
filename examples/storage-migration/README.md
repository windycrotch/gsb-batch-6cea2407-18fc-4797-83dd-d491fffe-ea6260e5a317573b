# Local real-service walkthrough for storage migrations

This companion directory provides a Docker Compose stack (MySQL 8.4 + MinIO +
Redis) and a scripted HTTP walkthrough of the migration lifecycle against the
real `air_orchestrator` server.

## 1. Start dependencies

```bash
cd examples/storage-migration
docker compose up -d
```

Services:

- MySQL: `127.0.0.1:13306` (root / `gobatch`, database `air`)
- MinIO API: `http://127.0.0.1:9000` (root / `minio-root-password`, bucket `user-files`)
- MinIO console: `http://127.0.0.1:9001`
- Redis: `127.0.0.1:6379`

The MySQL container initialises `init-storage.sql` (mounted into
`/docker-entrypoint-initdb.d`), a MySQL 8-compatible subset with the
`users`, `user_storage_config`, `user_storage_quota` and `storage_migrations`
tables (including the lifecycle columns) plus a sample user and quota. The
full project schema is `migrations/air.sql` (the project targets MariaDB and
contains unrelated tables); on an older `storage_migrations` table the server
runs the idempotent `EnsureStorageMigrationLifecycle` ALTER at startup.

## 2. Run the server

The full server needs its usual environment (see `README.md` and
`internal/config`). The storage-relevant minimum, from the repository root:

```bash
mkdir -p .local-secrets
printf 'minio-root-password' > .local-secrets/minio-secret-key
export DB_HOST=127.0.0.1:13306 DB_NAME=air DB_USER=root DB_PASSWORD=gobatch
export REDIS_ADDR=127.0.0.1:6379
export REAL_URL=http://127.0.0.1:8080
export MINIO_INTERNAL_ENDPOINT=127.0.0.1:9000
export MINIO_ACCESS_KEY=root
export MINIO_SECRET_KEY_FILE=$PWD/.local-secrets/minio-secret-key
export MINIO_BUCKET=user-files
export MINIO_PUBLIC_INSECURE=true
go run ./cmd
```

The HTTP API is then available at `http://127.0.0.1:8080/v1`. The migration
endpoints require a valid bearer token (the same auth flow as the rest of the
API); the automated HTTP tests in
`internal/delivery/http/storage_migration_test.go` exercise the exact routes
with a stubbed auth context and fakes and are the fastest way to verify
behaviour without a full account setup.

## 3. HTTP walkthrough (the acceptance criteria)

```bash
BASE=http://127.0.0.1:8080/v1
TOKEN=<access-token-for-user>
AUTH="Authorization: Bearer $TOKEN"

# Quota before migration (values are self-consistent)
curl -s -H "$AUTH" $BASE/storage/quota | jq .

# Start internal_minio -> external_s3 migration (returns 200 + id, state=pending)
MID=$(curl -s -X POST -H "$AUTH" $BASE/storage/migration | jq -r .id)

# Poll the lifecycle: pending -> running (copied/verified/total progress) -> completed
watch -n0.2 "curl -s -H '$AUTH' $BASE/storage/migration/$MID | jq '{state,phase,copied,verified,total,deleted,last_error}'"

# Cancel is idempotent (204 every time; GET eventually shows state=cancelled
# and the external bucket contains no objects written by this migration)
curl -i -X POST -H "$AUTH" $BASE/storage/migration/$MID/cancel
curl -i -X POST -H "$AUTH" $BASE/storage/migration/$MID/cancel

# Quota after cancel: the migration hold is released; uploads committed during
# the migration remain counted in used_bytes.
curl -s -H "$AUTH" $BASE/storage/quota | jq .

# Concurrent second migration for the same user while one is active -> 409
curl -s -o /dev/null -w '%{http_code}\n' -X POST -H "$AUTH" $BASE/storage/migration
```

Restart recovery: start a migration with a large batch (or point the target at
a slow endpoint), kill the server process mid-run, and start it again. The
startup migration worker runs immediately, re-queues jobs whose
`heartbeat_at` is stale (>90s; tests use `RecoverInterrupted(ctx, 0)` for a
forced reclaim), and resumes from `manifest.verified_keys`. A job whose cancel
flag was persisted is finalised as `cancelled` with target cleanup even if the
cancel happened just before the crash.

## 4. Automated coverage

```bash
# Fast unit + HTTP acceptance tests (no external services)
go test ./internal/usecase/storage/... ./internal/delivery/http/...

# Zero-dependency scenario demo
go run ./examples/migration-demo

# Real MySQL lifecycle SQL integration test (uses the compose MySQL)
docker exec examples-storage-migration-mysql-1 mysql -uroot -pgobatch \
  -e "CREATE DATABASE IF NOT EXISTS air_mig_test CHARACTER SET utf8mb4"
DB_HOST=127.0.0.1:13306 DB_NAME=air_mig_test DB_USER=root DB_PASSWORD=gobatch \
  go test -tags integration ./internal/repository/mysql/ \
  -run TestStorageMigrationLifecycleSQL -v
```
