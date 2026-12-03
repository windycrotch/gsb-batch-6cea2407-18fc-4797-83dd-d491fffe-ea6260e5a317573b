#!/usr/bin/env bash
# Reproducible verification of the load-run ownership semantics.
#
# Runs the automated acceptance suite (temporary dirs + local HTTP source +
# SQLite) plus the database-level claim tests. No external services, network,
# or real Receita Federal data are required.
#
# Usage:
#   ./scripts/verify-load-ownership.sh
#
# Exits non-zero if any scenario fails. The five pipeline scenarios are:
#   - success imports once
#   - import failure is not counted and leaves no residue
#   - concurrent triggers import each file once
#   - stop mid-run settles in-flight files, releases the lock, restarts cleanly
#   - a crashed run's leftover claims are recovered on restart

set -euo pipefail

cd "$(dirname "$0")/.."

echo "==> Pipeline acceptance scenarios (pkg/etl)"
go test ./pkg/etl/ -run TestAcceptance -count=1 -v -timeout 240s

echo
echo "==> Durable claim semantics (pkg/database)"
go test ./pkg/database/ -run 'TestClaimFile|TestMarkFileFailed|TestRecoverInterruptedRuns|TestCountProcessedFiles' -count=1 -v -timeout 120s

echo
echo "==> Stats consistency (pkg/api)"
go test ./pkg/api/ -run TestStatsProcessedFileCountMatchesTerminalOutcomes -count=1 -v -timeout 60s

echo
echo "All load-ownership checks passed."
