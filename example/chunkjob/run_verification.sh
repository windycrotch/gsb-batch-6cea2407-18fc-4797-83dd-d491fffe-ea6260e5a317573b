#!/usr/bin/env bash
# Reproducible end-to-end verification of the stop/restart convergent state
# chain. Idempotent: it re-creates the local MySQL container from scratch and
# reloads both schemas on every run, so it can be executed repeatedly.
#
# Requirements: Docker (for the local MySQL 8.4 instance) and Go toolchain.
# The host's own MySQL service is intentionally not touched.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${HERE}/../.." && pwd)"
CONTAINER_NAME="gobatch-mysql"
MYSQL_PORT="${MYSQL_PORT:-13306}"
MYSQL_ROOT_PASSWORD="${MYSQL_ROOT_PASSWORD:-gobatch}"
MYSQL_DB="${MYSQL_DB:-gobatch}"
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"

echo "==> [1/5] (re)creating local MySQL 8.4 container '${CONTAINER_NAME}' on port ${MYSQL_PORT}"
docker rm -f "${CONTAINER_NAME}" >/dev/null 2>&1 || true
# sql-mode="" is required because sql/schema_mysql.sql uses the legacy
# '0000-00-00 00:00:00' DATETIME defaults (upstream targets MySQL 5.7).
docker run -d --name "${CONTAINER_NAME}" \
  -e MYSQL_ROOT_PASSWORD="${MYSQL_ROOT_PASSWORD}" \
  -e MYSQL_DATABASE="${MYSQL_DB}" \
  -p "${MYSQL_PORT}:3306" \
  mysql:8.4 \
  --character-set-server=utf8mb4 \
  --collation-server=utf8mb4_unicode_ci \
  --sql-mode="" >/dev/null

echo "==> [2/5] waiting for MySQL to become ready"
for _ in $(seq 1 60); do
  if docker exec "${CONTAINER_NAME}" mysql -uroot -p"${MYSQL_ROOT_PASSWORD}" \
       -e "SELECT 1" "${MYSQL_DB}" >/dev/null 2>&1; then
    break
  fi
  sleep 1
done
docker exec "${CONTAINER_NAME}" mysql -uroot -p"${MYSQL_ROOT_PASSWORD}" \
  -e "SELECT VERSION()" "${MYSQL_DB}" 2>/dev/null

echo "==> [3/5] loading framework schema (sql/schema_mysql.sql) and demo business schema"
docker exec -i "${CONTAINER_NAME}" mysql -uroot -p"${MYSQL_ROOT_PASSWORD}" \
  "${MYSQL_DB}" < "${REPO_ROOT}/sql/schema_mysql.sql" 2>/dev/null
docker exec -i "${CONTAINER_NAME}" mysql -uroot -p"${MYSQL_ROOT_PASSWORD}" \
  "${MYSQL_DB}" < "${HERE}/sql/demo_schema.sql" 2>/dev/null

echo "==> [4/5] running framework unit tests (incl. the status state machine)"
( cd "${REPO_ROOT}" && go test ./... )

echo "==> [5/5] running the four-scenario chunk-job verification"
cd "${HERE}"
go run .

echo ""
echo "All verification steps succeeded. Re-run this script at any time; it"
echo "resets the database and the container to a clean state first."
