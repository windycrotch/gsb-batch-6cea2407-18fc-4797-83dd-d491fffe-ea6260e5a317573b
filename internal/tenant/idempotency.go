package tenant

import (
	"context"
	"time"
)

// IdempotencyDDL creates the per-tenant idempotency store: one row per
// (function, key) recording the first request's fingerprint and, once the
// pipeline finished, the response to replay on retries.
var IdempotencyDDL = []string{
	`CREATE TABLE IF NOT EXISTS "_supacraft_idempotency" (
		"function"     TEXT NOT NULL,
		"key"          TEXT NOT NULL,
		"request_hash" TEXT NOT NULL,
		"status"       TEXT NOT NULL,
		"status_code"  INTEGER NOT NULL DEFAULT 0,
		"response"     TEXT NOT NULL DEFAULT '',
		"created_at"   INTEGER NOT NULL,
		PRIMARY KEY ("function", "key")
	)`,
}

// Idempotency record statuses.
const (
	IdempotencyPending   = "pending"
	IdempotencyCompleted = "completed"
)

// IdempotencyRecord is the stored state of one idempotency key.
type IdempotencyRecord struct {
	RequestHash string
	Status      string
	StatusCode  int
	Response    string
}

func ensureIdempotencyTable(ctx context.Context, q Querier) error {
	for _, stmt := range IdempotencyDDL {
		if _, err := q.Exec(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

// ClaimIdempotencyKey inserts a pending record for (function, key) and
// reports whether the caller won the claim. Losing callers must look the
// record up and wait for the winner to complete it. The insert is atomic, so
// concurrent claims of the same key produce exactly one winner.
func ClaimIdempotencyKey(ctx context.Context, q Querier, function, key, requestHash string) (bool, error) {
	if err := ensureIdempotencyTable(ctx, q); err != nil {
		return false, err
	}
	res, err := q.Exec(ctx,
		`INSERT INTO "_supacraft_idempotency" ("function", "key", "request_hash", "status", "created_at")
		 VALUES (?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
		function, key, requestHash, IdempotencyPending, time.Now().Unix())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// LookupIdempotency reads the record for (function, key); sql.ErrNoRows when
// there is none (the claimant released a failed claim).
func LookupIdempotency(ctx context.Context, q Querier, function, key string) (*IdempotencyRecord, error) {
	if err := ensureIdempotencyTable(ctx, q); err != nil {
		return nil, err
	}
	var rec IdempotencyRecord
	err := q.QueryRow(ctx,
		`SELECT "request_hash", "status", "status_code", "response" FROM "_supacraft_idempotency" WHERE "function" = ? AND "key" = ?`,
		function, key).Scan(&rec.RequestHash, &rec.Status, &rec.StatusCode, &rec.Response)
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// CompleteIdempotencyKey stores the response the claimant produced; retries
// of the same key replay it instead of running the pipeline again.
func CompleteIdempotencyKey(ctx context.Context, q Querier, function, key string, statusCode int, response string) error {
	_, err := q.Exec(ctx,
		`UPDATE "_supacraft_idempotency" SET "status" = ?, "status_code" = ?, "response" = ? WHERE "function" = ? AND "key" = ?`,
		IdempotencyCompleted, statusCode, response, function, key)
	return err
}

// ReleaseIdempotencyKey drops a pending claim whose pipeline failed with an
// internal error, so the client's retry may run the pipeline again.
func ReleaseIdempotencyKey(ctx context.Context, q Querier, function, key string) error {
	_, err := q.Exec(ctx,
		`DELETE FROM "_supacraft_idempotency" WHERE "function" = ? AND "key" = ? AND "status" = ?`,
		function, key, IdempotencyPending)
	return err
}
