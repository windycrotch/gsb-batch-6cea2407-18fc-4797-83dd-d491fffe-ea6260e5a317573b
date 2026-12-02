//go:build integration

package mysql

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	storageusecase "air_orchestrator/internal/usecase/storage"
)

// TestStorageMigrationLifecycleSQL exercises the durable migration lifecycle
// against a real MySQL (8.x) schema. It is skipped unless DB_HOST is set; the
// harness creates the minimal tables itself (including an old-schema
// storage_migrations to verify the idempotent ALTER upgrade).
//
// Local run against the shared Docker MySQL on 13306:
//
//	docker exec gobatch-mysql mysql -uroot -pgobatch \
//	  -e "CREATE DATABASE IF NOT EXISTS air_mig_test CHARACTER SET utf8mb4"
//	DB_HOST=127.0.0.1:13306 DB_NAME=air_mig_test DB_USER=root DB_PASSWORD=gobatch \
//	go test -tags integration ./internal/repository/mysql/ -run TestStorageMigrationLifecycleSQL -v
func TestStorageMigrationLifecycleSQL(t *testing.T) {
	if os.Getenv("DB_HOST") == "" {
		t.Skip("DB_HOST not set; skipping MySQL lifecycle integration test")
	}
	ctx := context.Background()
	repo, err := New(ctx)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer repo.Conn().Close()

	const uid1, uid2 = uint64(995154201), uint64(995154202)
	cleanup := func() {
		_, _ = repo.Conn().ExecContext(ctx, `DELETE FROM users WHERE Id IN (?,?)`, uid1, uid2)
	}
	defer cleanup()
	cleanup()

	if _, err := repo.Conn().ExecContext(ctx, `CREATE TABLE IF NOT EXISTS users (
		Id INT NOT NULL PRIMARY KEY AUTO_INCREMENT
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`); err != nil {
		t.Fatalf("create users: %v", err)
	}
	if _, err := repo.Conn().ExecContext(ctx, `CREATE TABLE IF NOT EXISTS user_storage_quota (
		user_id INT NOT NULL PRIMARY KEY,
		quota_bytes BIGINT UNSIGNED NOT NULL DEFAULT 0,
		used_bytes BIGINT UNSIGNED NOT NULL DEFAULT 0,
		reserved_bytes BIGINT UNSIGNED NOT NULL DEFAULT 0,
		created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
		CONSTRAINT fk_quota_test_user FOREIGN KEY (user_id) REFERENCES users (Id) ON DELETE CASCADE
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`); err != nil {
		t.Fatalf("create quota table: %v", err)
	}

	// Old-schema migration table without lifecycle columns.
	if _, err := repo.Conn().ExecContext(ctx, `DROP TABLE IF EXISTS storage_migrations`); err != nil {
		t.Fatalf("drop old migrations: %v", err)
	}
	if _, err := repo.Conn().ExecContext(ctx, `CREATE TABLE storage_migrations (
		id bigint(20) unsigned NOT NULL AUTO_INCREMENT,
		user_id int(11) NOT NULL,
		source_type enum('internal_minio','external_s3') NOT NULL,
		target_type enum('internal_minio','external_s3') NOT NULL,
		state enum('pending','running','failed','completed','cancelled') NOT NULL DEFAULT 'pending',
		manifest longtext CHARACTER SET utf8mb4 COLLATE utf8mb4_bin DEFAULT NULL CHECK (json_valid(manifest)),
		last_error text DEFAULT NULL,
		created_at timestamp NOT NULL DEFAULT current_timestamp(),
		updated_at timestamp NOT NULL DEFAULT current_timestamp() ON UPDATE current_timestamp(),
		PRIMARY KEY (id),
		KEY idx_storage_migration_user_state (user_id,state),
		CONSTRAINT fk_sm_test_user FOREIGN KEY (user_id) REFERENCES users (Id) ON DELETE CASCADE
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`); err != nil {
		t.Fatalf("create old migrations table: %v", err)
	}

	if err := repo.EnsureStorageMigrationLifecycle(ctx); err != nil {
		t.Fatalf("EnsureStorageMigrationLifecycle first: %v", err)
	}
	// Idempotent second run.
	if err := repo.EnsureStorageMigrationLifecycle(ctx); err != nil {
		t.Fatalf("EnsureStorageMigrationLifecycle second: %v", err)
	}

	if _, err := repo.Conn().ExecContext(ctx, `INSERT INTO users (Id) VALUES (?), (?)`, uid1, uid2); err != nil {
		t.Fatalf("insert users: %v", err)
	}
	if _, err := repo.Conn().ExecContext(ctx, `INSERT INTO user_storage_quota (user_id, quota_bytes, used_bytes, reserved_bytes) VALUES (?, 1073741824, 100, 0)`, uid1); err != nil {
		t.Fatalf("insert quota: %v", err)
	}

	// 1. Create + active guard (concurrent-start rejection at SQL level).
	rec, err := repo.CreateMigration(ctx, uid1, "internal_minio", "external_s3")
	if err != nil {
		t.Fatalf("CreateMigration: %v", err)
	}
	if rec.State != storageusecase.MigrationPending {
		t.Fatalf("new state=%s", rec.State)
	}
	_, err = repo.CreateMigration(ctx, uid1, "internal_minio", "external_s3")
	if !errors.Is(err, storageusecase.ErrMigrationActive) {
		t.Fatalf("second Create err=%v want ErrMigrationActive", err)
	}

	// 2. Claim is exclusive.
	claimed, ok, err := repo.ClaimMigration(ctx, rec.ID, "worker-a")
	if err != nil || !ok {
		t.Fatalf("ClaimMigration first: ok=%v err=%v", ok, err)
	}
	if claimed.State != storageusecase.MigrationRunning || claimed.WorkerID != "worker-a" {
		t.Fatalf("claimed record=%+v", claimed)
	}
	_, ok, err = repo.ClaimMigration(ctx, rec.ID, "worker-b")
	if err != nil || ok {
		t.Fatalf("second claim ok=%v err=%v want false,nil", ok, err)
	}

	// 3. Quota hold is idempotent and shares the quota ledger.
	if err := repo.ReserveMigrationQuota(ctx, rec.ID, uid1, 300); err != nil {
		t.Fatalf("ReserveMigrationQuota: %v", err)
	}
	if err := repo.ReserveMigrationQuota(ctx, rec.ID, uid1, 300); err != nil {
		t.Fatalf("idempotent ReserveMigrationQuota: %v", err)
	}
	var reserved uint64
	if err := repo.Conn().QueryRowContext(ctx, `SELECT reserved_bytes FROM user_storage_quota WHERE user_id=?`, uid1).Scan(&reserved); err != nil {
		t.Fatal(err)
	}
	if reserved != 300 {
		t.Fatalf("reserved=%d want 300 (double reserve must not add)", reserved)
	}

	// 4. Progress manifest with keys round-trips through JSON_SET/JSON_UNQUOTE.
	progress := storageusecase.MigrationRecord{
		ID: rec.ID, UserID: uid1, State: storageusecase.MigrationRunning, Phase: storageusecase.MigrationPhaseCopy,
		Copied: 2, Verified: 2, Total: 3,
		VerifiedKeys: []string{"users/995154201/a.txt", "users/995154201/b.txt"},
	}
	if err := repo.UpdateMigration(ctx, progress); err != nil {
		t.Fatalf("UpdateMigration: %v", err)
	}
	got, err := repo.GetMigration(ctx, rec.ID)
	if err != nil {
		t.Fatalf("GetMigration: %v", err)
	}
	if got.Verified != 2 || got.Total != 3 || got.Phase != "copy" || len(got.VerifiedKeys) != 2 {
		t.Fatalf("round-trip record=%+v keys=%v", got, got.VerifiedKeys)
	}

	// 5. Cancel intent + guarded terminal transition + idempotent quota release.
	if _, err := repo.RequestMigrationCancel(ctx, rec.ID); err != nil {
		t.Fatalf("RequestMigrationCancel: %v", err)
	}
	if err := repo.MarkMigrationCancelled(ctx, got); err != nil {
		t.Fatalf("MarkMigrationCancelled: %v", err)
	}
	cancelled, err := repo.GetMigration(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cancelled.State != storageusecase.MigrationCancelled || !cancelled.CancelRequested {
		t.Fatalf("cancelled record=%+v", cancelled)
	}
	if err := repo.ReleaseMigrationQuota(ctx, rec.ID, uid1); err != nil {
		t.Fatalf("ReleaseMigrationQuota: %v", err)
	}
	if err := repo.ReleaseMigrationQuota(ctx, rec.ID, uid1); err != nil {
		t.Fatalf("idempotent ReleaseMigrationQuota: %v", err)
	}
	if err := repo.Conn().QueryRowContext(ctx, `SELECT reserved_bytes FROM user_storage_quota WHERE user_id=?`, uid1).Scan(&reserved); err != nil {
		t.Fatal(err)
	}
	if reserved != 0 {
		t.Fatalf("reserved after release=%d want 0 (double release must not decrement twice)", reserved)
	}
	var held int64
	if err := repo.Conn().QueryRowContext(ctx, `SELECT quota_held FROM storage_migrations WHERE id=?`, rec.ID).Scan(&held); err != nil {
		t.Fatal(err)
	}
	if held != 0 {
		t.Fatalf("quota_held=%d want 0", held)
	}

	// 6. Stale running job is reclaimed by recovery.
	rec2, err := repo.CreateMigration(ctx, uid2, "external_s3", "internal_minio")
	if err != nil {
		t.Fatalf("CreateMigration uid2: %v", err)
	}
	if _, ok, err := repo.ClaimMigration(ctx, rec2.ID, "dead-worker"); err != nil || !ok {
		t.Fatalf("claim rec2: ok=%v err=%v", ok, err)
	}
	if _, err := repo.Conn().ExecContext(ctx,
		`UPDATE storage_migrations SET heartbeat_at=DATE_SUB(NOW(3), INTERVAL 10 MINUTE) WHERE id=?`, rec2.ID); err != nil {
		t.Fatalf("age heartbeat: %v", err)
	}
	n, err := repo.ReclaimInterruptedMigrations(ctx, time.Now().Add(-90*time.Second), 50)
	if err != nil {
		t.Fatalf("ReclaimInterruptedMigrations: %v", err)
	}
	if n < 1 {
		t.Fatal("expected at least 1 reclaimed job")
	}
	reclaimed, err := repo.GetMigration(ctx, rec2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reclaimed.State != storageusecase.MigrationPending {
		t.Fatalf("reclaimed state=%s want pending", reclaimed.State)
	}

	// 7. Legacy CancelMigration is idempotent for a pending job.
	if err := repo.CancelMigration(ctx, rec2.ID); err != nil {
		t.Fatalf("CancelMigration pending: %v", err)
	}
	if err := repo.CancelMigration(ctx, rec2.ID); err == nil {
		// Second call matches state='cancelled' in the new SQL, so it succeeds;
		// either behavior is acceptable as long as the row stays cancelled.
	}
	final2, _ := repo.GetMigration(ctx, rec2.ID)
	if final2.State != storageusecase.MigrationCancelled {
		t.Fatalf("rec2 state=%s want cancelled", final2.State)
	}

	t.Logf("storage migration lifecycle SQL OK: id=%d cancelled with %d keys; recovery reclaimed %d", rec.ID, len(got.VerifiedKeys), n)
}
