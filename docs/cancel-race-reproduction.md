# Cancel / pull / report consistency

This document describes the state-consistency fix for the SMS cancel ↔ device
pull ↔ state-report interleaving, the automated coverage, and how to reproduce
the race locally with self-made samples.

## The consistency contract

A message moves through the following states around cancellation:

```
Pending ──user cancel (conditional UPDATE)──▶ Cancelling ──device confirms (PATCH state=Cancelled)──▶ Cancelled
   │                                              │
   │ device pulls (only Pending is returned)       └─ any delivery report (Processed/Sent/Delivered/Failed)
   │                                              │    is REJECTED and leaves Cancelling untouched
   └─ device report (normal flow) ──▶ Processed ──▶ Sent ──▶ Delivered / Failed
```

The guarantees implemented here:

1. **Cancel linearization.** `Repository.CancelMessage` performs a conditional
   `UPDATE messages SET state='Cancelling' WHERE ext_id=? AND user_id=? AND
   state='Pending'` inside a transaction that also records the `Cancelling`
   history row and moves pending recipients to `Cancelling`. Zero rows affected
   means the message was no longer Pending and the API returns `409
   ErrMessageNotPending`.
2. **Pull excludes cancellations.** `Repository.listPending` selects only
   `state = 'Pending'`. Once the cancel transaction commits, no device pull can
   return the message as sendable work. Cancellation is still delivered to the
   device through the existing `message_cancelled` push/SSE event.
3. **Reports are guarded by a state machine.** `resolveReportedState`
   (`internal/sms-gateway/modules/messages/statemachine.go`) is the single
   policy point:
   - `Cancelling`/`Cancelled` reject every delivery result; the row and its
     history/recipients are untouched and the cached entry is invalidated.
   - An explicit `Cancelled` report is the device confirmation that converges
     `Cancelling → Cancelled` (repeated `Cancelled` is idempotent).
   - Outside cancellation states the previous last-write-wins behaviour is
     preserved (including the legacy `Pending` report → `Processed`
     normalization).
4. **The write itself is atomic against the race.** `Repository.ApplyReport`
   updates `messages.state` with `WHERE id=? AND state=?` using the state the
   decision was based on. If a concurrent cancel committed first, the update
   matches zero rows; the service re-reads the truth and reports the entry as
   not accepted (`state_contended`) instead of overwriting the cancellation.
5. **Batch isolation + per-item feedback.** `Service.ApplyStateBatch` applies
   each entry independently and returns one `BatchItemResult` per request item
   (`accepted`, resulting `state`, stable `code`, `reason`). The mobile
   `PATCH /mobile/v1/message` endpoint returns `200` with
   `{results, accepted, rejected, allAccepted}` and an
   `X-Batch-Rejected-Count` header when any entry was rejected. One bad/unknown/
   locked entry never rolls back or blocks the others.
6. **Fresh reads after mutation.**
   - Single message: cancel deletes the state cache and re-reads through the
     cache-aside path; accepted reports refresh the cache from a full reload;
     rejected reports delete the cached entry.
   - List totals: `countCache` carries an atomic generation that is advanced on
     every enqueue/cancel/accepted report (`countCache.Invalidate`), so a total
     cached before a state change can never be served afterwards.
   - Cache failures degrade to the database: the state cache read error already
     falls back to `Repository.get`; the count cache logs and treats a backend
     error as a miss (`readLogged`), and cache write/delete failures are logged
     only. There is no error path where a broken cache makes a query fail.

## Changed files

- `internal/sms-gateway/modules/messages/statemachine.go` — transition policy
  and `BatchItemResult` / rejection codes (new).
- `internal/sms-gateway/modules/messages/errors.go` —
  `ErrStateReportRejected`, `ErrStateConflict`.
- `internal/sms-gateway/modules/messages/repository.go` — pull only `Pending`;
  transactional `CancelMessage` with history/recipients; guarded
  `ApplyReport` replacing the unconditional `UpdateState`.
- `internal/sms-gateway/modules/messages/service.go` — `EventNotifier`
  interface; `ApplyStateBatch`; guarded `applyState`; cache refresh/invalidation
  hooks; count-cache invalidation on enqueue/cancel.
- `internal/sms-gateway/modules/messages/cache_count.go` — generation-based
  `Invalidate`.
- `internal/sms-gateway/modules/messages/module.go` — adapts
  `*events.Service` to `EventNotifier`.
- `internal/sms-gateway/handlers/messages/mobile.go` — batch response with
  per-item results (was `204` with fire-and-forget loop).
- Tests:
  - `internal/sms-gateway/modules/messages/cancel_consistency_test.go`
    (in-package, service/DB/concurrency/cache/state-machine coverage).
  - `internal/sms-gateway/modules/messages/mobile_batch_http_test.go`
    (external test package, real Fiber routes + fx-wired controllers).
  - `internal/sms-gateway/modules/messages/export_test.go` — shared metrics
    singleton and worker constructor exposed to the external test package.
- `api/cancel-race.http` — ordered manual reproduction script.
- `docs/cancel-race-reproduction.md` — this guide.

## Automated tests covering the timing

All tests use an in-memory SQLite database (single connection) and the
in-memory cache implementation, so no MySQL/Redis is required.

```bash
# All cancel/race/batch/cache/count/HTTP scenarios
go test -count=1 ./internal/sms-gateway/modules/messages/... \
  -run 'TestCancelFlow|TestCancelRace|TestBatch|TestCacheUnavailable|TestListTotal|TestCancelAndReport|TestResolveReportedState|TestIsCancellationState|TestHTTP' -v

# Full messages packages (includes the pre-existing cache tests)
go test -count=1 ./internal/sms-gateway/modules/messages/... ./internal/sms-gateway/handlers/messages/...

# Run with the race detector (the concurrent cancel-vs-report scenario)
go test -race -count=1 ./internal/sms-gateway/modules/messages/...
```

What each test pins:

- `TestCancelFlow_CancelBlocksPullAndConvergesOnConfirmation` — full happy
  timing: pull-before-cancel → cancel returns `Cancelling` → immediate query
  is `Cancelling` (no stale `Pending` cache) → pull after cancel is empty →
  Pending count cache goes `1 (cached) → 1 (hit) → 0 (fresh)` → device
  `Cancelled` confirmation converges → late `Sent` is rejected and leaves no
  `Sent` history.
- `TestCancelRace_MixedBatchKeepsCancellationAndPersistsOthers` — the exact
  incident: two messages pulled, one cancelled, mixed `Sent` batch; the
  cancelled entry comes back `cancellation_locked` and stays `Cancelling`, the
  normal entry becomes `Sent`; user queries and `X-Total-Count`-equivalent
  totals agree with the database.
- `TestBatch_PartialFailureIsolationAndReporting` — four entries
  (accepted, unknown id, cancellation-locked, accepted) in one batch; every
  result is reported in order and the two writable entries persist.
- `TestListTotal_InvalidatedAfterStateReport` — a Pending total cached as 2
  stays fresh (becomes 1) after one message is reported `Sent`; proves
  report-driven count invalidation.
- `TestCacheUnavailable_DegradesToDatabase` — a `cache.Cache` whose every
  operation errors; single read, list+total, cancel and post-cancel reads all
  succeed from SQLite; unknown id still yields `ErrMessageNotFound`.
- `TestCancelAndReport_ConcurrentNeverOverwritesCancellation` — 12 rounds of
  concurrent cancel vs. `Sent` report; asserts the safety invariant in both
  linearization orders (cancel wins → `Cancelling` + rejected report +
  confirmation converges; report wins → cancel returns `ErrMessageNotPending`
  and `Sent` persists).
- `TestResolveReportedState` / `TestIsCancellationState` — table-driven policy.
- `TestHTTPCancelPullBatchInterleaving` — the same sequence over real Fiber
  routes with auth locals, asserting status codes, JSON body,
  `X-Batch-Rejected-Count` and `X-Total-Count` headers end to end.
- `TestHTTPPatchBatchRejectsMalformedBody`,
  `TestHTTPCancelUnknownMessageReturns404` — validation and error mapping.

## Reproducing the interleaving with self-made samples

### Option A — deterministic, zero infrastructure (recommended)

The tests above are the self-made sample: they construct the exact
cancel ↔ pull ↔ report interleaving against a throwaway SQLite database and
memory cache. To watch the sequence step by step:

```bash
go test -count=1 -v ./internal/sms-gateway/modules/messages/ \
  -run 'TestCancelRace_MixedBatchKeepsCancellationAndPersistsOthers|TestHTTPCancelPullBatchInterleaving'
```

To reproduce the *old* buggy behaviour for comparison, temporarily revert the
three guard points (pull filter back to `Pending+Cancelling`, the unconditional
`ApplyReport`/`UpdateState` write, and the fire-and-forget handler loop) and
run `TestCancelRace_...`: the cancelled message is returned by pull and the
`Sent` report overwrites `Cancelling` (the test fails on
`require.Equal(ProcessingStateCancelling, e.dbState(cancelledID))`).

### Option B — live HTTP with the real server

1. Start dependencies and the server. The compose stack starts MariaDB and the
   gateway (`deployments/docker-compose/docker-compose.yml`); the app defaults
   to `cache.url: memory://` and `pubsub.url: memory://`, so Redis is optional:

   ```bash
   docker compose -f deployments/docker-compose/docker-compose.yml up -d mariadb
   # run the gateway locally against the mapped MariaDB, or build/run the image
   cp configs/config.example.yml configs/config.yml   # adjust DATABASE__* if needed
   go run ./cmd/sms-gateway --config configs/config.yml
   ```

2. Create a user (or use the seeded credentials), register a device with the
   mobile API and obtain its Bearer token, and obtain the third-party Basic
   credential — see `api/requests.http` and `api/mobile.http`.

3. Open `api/cancel-race.http` in the VS Code REST Client (or translate it to
   `curl`). Set `@credentials` and `@mobileToken`, then execute requests
   **1 → 9 in order**. The timeline that reproduces the race is step 2 (device
   pulls both messages) *before* step 3 (cancel). The key observations after
   the fix:

   | Step | Request | Before fix | After fix |
   |---|---|---|---|
   | 5 | `GET /mobile/v1/message` after cancel | cancelled message still listed (query included `Cancelling`) | only the normal message |
   | 6 | `PATCH /mobile/v1/message` mixed batch | `204`, both rows overwritten to `Sent` | `200` per-item results; cancelled entry `cancellation_locked`; header `X-Batch-Rejected-Count: 1` |
   | 7 | `GET /3rdparty/v1/messages/{cancelled}` | `Sent` (cancel state overwritten) | `Cancelling` |
   | 8 | list `X-Total-Count` | stale until count TTL | immediately correct |
   | 9 | device `PATCH state=Cancelled` | no convergence path | `Cancelled` |

A quick `curl`-only version of the core race (after steps 1–2 of the
`.http` file created the messages and the device pulled them):

```bash
# cancel
curl -sS -X DELETE -u "$CRED" "$BASE/3rdparty/v1/messages/$CANCELLED_ID" | jq .state   # "Cancelling"
# pull after cancel -> cancelled id absent
curl -sS -H "Authorization: Bearer $DEV_TOKEN" "$BASE/mobile/v1/message" | jq -r '.[].id'
# mixed batch callback
curl -sS -X PATCH -H "Authorization: Bearer $DEV_TOKEN" -H 'Content-Type: application/json' \
  --data @mixed-batch.json "$BASE/mobile/v1/message" | jq .
# user query confirms protection
curl -sS -u "$CRED" "$BASE/3rdparty/v1/messages/$CANCELLED_ID" | jq .state            # "Cancelling"
```

### Option C — cache outage drill

With the server running on the Redis cache backend (`CACHE__URL=redis://...`),
stop Redis mid-session and repeat the single-message/list queries and a cancel:
the API keeps serving from MariaDB (logs a warning) instead of returning 500.
The equivalent automated drill is `TestCacheUnavailable_DegradesToDatabase`,
which injects a `cache.Cache` implementation that fails every call.
