package mysql

// storage_migration_lifecycle.go — durable lifecycle operations for the
// storage migration state machine: cancel intent, worker claim/heartbeat,
// stale-job recovery, terminal transitions and the idempotent migration quota
// hold ledger.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/go-sql-driver/mysql"

	storageusecase "air_orchestrator/internal/usecase/storage"
)

// RequestMigrationCancel persists the durable cancel intent for a non-terminal
// job. The state itself is not forced to "cancelled" here: the owning worker
// (or the recovery/cancel finalizer) must first remove the target objects this
// migration wrote and release the quota hold. The flag is what makes cancellation
// survive races and process restarts.
func (i *Implementation) RequestMigrationCancel(ctx context.Context, id uint64) (storageusecase.MigrationRecord, error) {
	if id == 0 {
		return storageusecase.MigrationRecord{}, fmt.Errorf("invalid migration ID")
	}
	if _, err := i.Conn().ExecContext(ctx,
		`UPDATE storage_migrations SET cancel_requested=1 WHERE id=? AND state IN ('pending','running','failed')`, id); err != nil {
		return storageusecase.MigrationRecord{}, err
	}
	return i.GetMigration(ctx, id)
}

// ClaimMigration atomically claims a pending/failed job for workerID. Returns
// claimed=false (plus the current record) when another worker won the claim.
func (i *Implementation) ClaimMigration(ctx context.Context, id uint64, workerID string) (storageusecase.MigrationRecord, bool, error) {
	if id == 0 {
		return storageusecase.MigrationRecord{}, false, fmt.Errorf("invalid migration ID")
	}
	result, err := i.Conn().ExecContext(ctx,
		`UPDATE storage_migrations SET state='running', worker_id=?, heartbeat_at=NOW(3)
		 WHERE id=? AND state IN ('pending','failed')`, workerID, id)
	if err != nil {
		return storageusecase.MigrationRecord{}, false, err
	}
	n, _ := result.RowsAffected()
	rec, getErr := i.GetMigration(ctx, id)
	if getErr != nil {
		return storageusecase.MigrationRecord{}, false, getErr
	}
	return rec, n == 1, nil
}

// HeartbeatMigration refreshes the liveness timestamp of a running job.
func (i *Implementation) HeartbeatMigration(ctx context.Context, id uint64, workerID string) error {
	_, err := i.Conn().ExecContext(ctx,
		`UPDATE storage_migrations SET heartbeat_at=NOW(3), worker_id=COALESCE(NULLIF(?, ''), worker_id)
		 WHERE id=? AND state='running'`, workerID, id)
	return err
}

// FailMigration records a retryable failure without rewriting the progress
// manifest: verified keys and counters remain available for resume and for
// cancel-time target cleanup.
func (i *Implementation) FailMigration(ctx context.Context, id uint64, lastError string) error {
	_, err := i.Conn().ExecContext(ctx,
		`UPDATE storage_migrations SET state='failed', last_error=?, heartbeat_at=NOW(3) WHERE id=?`,
		lastError, id)
	return err
}

// MarkMigrationCancelled persists the terminal cancelled state together with
// the final progress manifest. It is idempotent: a racing finalizer that already
// moved the row to cancelled gets RowsAffected==0 and the caller treats that as
// success.
func (i *Implementation) MarkMigrationCancelled(ctx context.Context, record storageusecase.MigrationRecord) error {
	keys, _ := jsonMarshalKeys(record.VerifiedKeys)
	phase := record.Phase
	if phase == "" {
		phase = storageusecase.MigrationPhaseDone
	}
	result, err := i.Conn().ExecContext(ctx, `
		UPDATE storage_migrations
		SET state='cancelled', cancel_requested=1, last_error=NULLIF(?, ''), heartbeat_at=NOW(3),
		    manifest=JSON_SET(
		        COALESCE(manifest, JSON_OBJECT()),
		        '$.copied', ?, '$.verified', ?, '$.deleted', ?, '$.total', ?,
		        '$.phase', ?, '$.cancelled_cleaned_keys', ?,
		        '$.verified_keys', CAST(? AS JSON))
		WHERE id=? AND state IN ('pending','running','failed')`,
		record.LastError,
		record.Copied, record.Verified, record.Deleted, record.Total,
		phase, len(record.VerifiedKeys), string(keys), record.ID,
	)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		// Already terminal (cancelled by another finalizer, or completed).
		current, getErr := i.GetMigration(ctx, record.ID)
		if getErr == nil && current.State == storageusecase.MigrationCompleted {
			return fmt.Errorf("migration %d already completed", record.ID)
		}
	}
	return nil
}

// CompleteMigration persists the terminal completed state and clears a
// stale cancel flag (a cancel arriving after the cutover commit point does
// not undo the migration; the job finished successfully).
func (i *Implementation) CompleteMigration(ctx context.Context, record storageusecase.MigrationRecord) error {
	keys, _ := jsonMarshalKeys(record.VerifiedKeys)
	phase := record.Phase
	if phase == "" {
		phase = storageusecase.MigrationPhaseDone
	}
	_, err := i.Conn().ExecContext(ctx, `
		UPDATE storage_migrations
		SET state='completed', cancel_requested=0, last_error=NULL, heartbeat_at=NOW(3),
		    manifest=JSON_SET(
		        COALESCE(manifest, JSON_OBJECT()),
		        '$.copied', ?, '$.verified', ?, '$.deleted', ?, '$.total', ?,
		        '$.phase', ?, '$.verified_keys', CAST(? AS JSON))
		WHERE id=?`,
		record.Copied, record.Verified, record.Deleted, record.Total,
		phase, string(keys), record.ID,
	)
	return err
}

// ReclaimInterruptedMigrations moves running jobs with a stale heartbeat back
// to pending so ProcessPending can resume them from the verified-key manifest.
// Jobs with cancel_requested=1 are re-queued as well; the runner observes the
// flag and performs cancel finalization.
func (i *Implementation) ReclaimInterruptedMigrations(ctx context.Context, staleBefore time.Time, limit int) (int, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	result, err := i.Conn().ExecContext(ctx,
		`UPDATE storage_migrations SET state='pending', worker_id=NULL
		 WHERE state='running' AND (heartbeat_at IS NULL OR heartbeat_at < ?)
		 LIMIT ?`, staleBefore, limit)
	if err != nil {
		return 0, err
	}
	n, _ := result.RowsAffected()
	return int(n), nil
}

// ReserveMigrationQuota takes the migration's transient reserved-byte hold in
// user_storage_quota. The hold is keyed by migration row and guarded by
// quota_held: a resumed run after a crash never adds the same bytes twice.
// The migration moves existing, already-counted bytes between backends, so the
// hold is an earmark (not a new quota admission check).
func (i *Implementation) ReserveMigrationQuota(ctx context.Context, migrationID, userID uint64, bytes int64) error {
	if migrationID == 0 || userID == 0 || bytes <= 0 {
		return fmt.Errorf("invalid migration quota hold")
	}
	tx, err := i.Conn().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var quotaBytes int64
	var held int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(quota_bytes,0), COALESCE(quota_held,0) FROM storage_migrations WHERE id=? FOR UPDATE`,
		migrationID).Scan(&quotaBytes, &held); err != nil {
		return err
	}
	if held == 1 {
		return tx.Commit() // hold already active (resume after restart) — idempotent
	}
	if quotaBytes <= 0 {
		quotaBytes = bytes
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE storage_migrations SET quota_bytes=?, quota_held=1 WHERE id=?`, quotaBytes, migrationID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO user_storage_quota (user_id) VALUES (?) ON DUPLICATE KEY UPDATE user_id=user_id`, userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE user_storage_quota SET reserved_bytes=reserved_bytes+? WHERE user_id=?`, quotaBytes, userID); err != nil {
		return err
	}
	return tx.Commit()
}

// ReleaseMigrationQuota releases the migration hold exactly once. Repeated
// calls (duplicate cancel, retry finalization, recovery) are no-ops because
// quota_held is cleared under the row lock before the quota decrement.
func (i *Implementation) ReleaseMigrationQuota(ctx context.Context, migrationID, userID uint64) error {
	if migrationID == 0 || userID == 0 {
		return fmt.Errorf("invalid migration quota release")
	}
	tx, err := i.Conn().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var quotaBytes int64
	var held int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(quota_bytes,0), COALESCE(quota_held,0) FROM storage_migrations WHERE id=? FOR UPDATE`,
		migrationID).Scan(&quotaBytes, &held); err != nil {
		return err
	}
	if held == 0 || quotaBytes <= 0 {
		return tx.Commit() // already released — idempotent
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE user_storage_quota SET reserved_bytes = GREATEST(reserved_bytes - ?, 0) WHERE user_id=?`,
		quotaBytes, userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE storage_migrations SET quota_held=0 WHERE id=?`, migrationID); err != nil {
		return err
	}
	return tx.Commit()
}

// EnsureStorageMigrationLifecycle adds the lifecycle columns/indexes to an
// existing storage_migrations table (idempotent). Fresh schemas from
// migrations/air.sql already contain them. Called once at application startup.
func (i *Implementation) EnsureStorageMigrationLifecycle(ctx context.Context) error {
	type columnDef struct {
		name string
		ddl  string
	}
	columns := []columnDef{
		{"cancel_requested", `ADD COLUMN cancel_requested TINYINT(1) NOT NULL DEFAULT 0 AFTER state`},
		{"worker_id", `ADD COLUMN worker_id VARCHAR(64) NULL AFTER cancel_requested`},
		{"heartbeat_at", `ADD COLUMN heartbeat_at DATETIME(3) NULL AFTER worker_id`},
		{"quota_bytes", `ADD COLUMN quota_bytes BIGINT UNSIGNED NOT NULL DEFAULT 0 AFTER manifest`},
		{"quota_held", `ADD COLUMN quota_held TINYINT(1) NOT NULL DEFAULT 0 AFTER quota_bytes`},
	}
	for _, col := range columns {
		exists, err := i.columnExists(ctx, "storage_migrations", col.name)
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		if _, err := i.Conn().ExecContext(ctx, `ALTER TABLE storage_migrations `+col.ddl); err != nil {
			return fmt.Errorf("add storage_migrations.%s: %w", col.name, err)
		}
	}

	indexes := []struct {
		name string
		ddl  string
	}{
		{"idx_storage_migration_recovery", `ADD KEY idx_storage_migration_recovery (state, heartbeat_at)`},
	}
	for _, idx := range indexes {
		exists, err := i.indexExists(ctx, "storage_migrations", idx.name)
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		if _, err := i.Conn().ExecContext(ctx, `ALTER TABLE storage_migrations `+idx.ddl); err != nil {
			// Duplicate key errors on concurrent startups are harmless.
			if !isDuplicateKeyErr(err) {
				return fmt.Errorf("add index %s: %w", idx.name, err)
			}
		}
	}
	return nil
}

func (i *Implementation) columnExists(ctx context.Context, table, column string) (bool, error) {
	var count int
	err := i.Conn().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM information_schema.columns
		 WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?`, table, column).Scan(&count)
	return err == nil && count > 0, err
}

func (i *Implementation) indexExists(ctx context.Context, table, index string) (bool, error) {
	var count int
	err := i.Conn().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM information_schema.statistics
		 WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ?`, table, index).Scan(&count)
	return err == nil && count > 0, err
}

func isDuplicateKeyErr(err error) bool {
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		return mysqlErr.Number == 1061 || mysqlErr.Number == 1060
	}
	return false
}

func jsonMarshalKeys(keys []string) ([]byte, error) {
	return json.Marshal(keys)
}
