-- storage_migration_lifecycle.sql
-- Incremental schema for the storage-migration lifecycle rework.
-- Fresh databases initialized from migrations/air.sql already contain these
-- columns; this script is for existing deployments. The application also runs
-- an idempotent version of these ALTERs at startup
-- (Implementation.EnsureStorageMigrationLifecycle), so applying this file is
-- optional when the service can reach the database.

ALTER TABLE `storage_migrations`
  ADD COLUMN IF NOT EXISTS `cancel_requested` TINYINT(1) NOT NULL DEFAULT 0 AFTER `state`,
  ADD COLUMN IF NOT EXISTS `worker_id` VARCHAR(64) NULL AFTER `cancel_requested`,
  ADD COLUMN IF NOT EXISTS `heartbeat_at` DATETIME(3) NULL AFTER `worker_id`,
  ADD COLUMN IF NOT EXISTS `quota_bytes` BIGINT UNSIGNED NOT NULL DEFAULT 0 AFTER `manifest`,
  ADD COLUMN IF NOT EXISTS `quota_held` TINYINT(1) NOT NULL DEFAULT 0 AFTER `quota_bytes`,
  ADD KEY `idx_storage_migration_recovery` (`state`, `heartbeat_at`);

-- NOTE: MariaDB supports ADD COLUMN IF NOT EXISTS; MySQL 8.4 does not support
-- IF NOT EXISTS for ADD COLUMN (only for ADD INDEX in some versions). On
-- MySQL, run the statements individually or rely on the startup auto-upgrade.
