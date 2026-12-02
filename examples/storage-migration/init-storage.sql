-- Minimal schema for the storage-migration local sample (MySQL 8.4 compatible).
-- The full project schema is migrations/air.sql (targets MariaDB and includes
-- unrelated tables/procedures); this file creates only the tables the migration
-- lifecycle touches. The application's EnsureStorageMigrationLifecycle also
-- upgrades older storage_migrations tables idempotently at startup.

CREATE DATABASE IF NOT EXISTS `air` CHARACTER SET utf8mb4 COLLATE utf8mb4_general_ci;
USE `air`;

CREATE TABLE IF NOT EXISTS `users` (
  `Id` INT NOT NULL AUTO_INCREMENT,
  PRIMARY KEY (`Id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_general_ci;

CREATE TABLE IF NOT EXISTS `user_storage_config` (
  `user_id` INT NOT NULL,
  `storage_type` ENUM('internal_minio','external_s3') NOT NULL DEFAULT 'internal_minio',
  `endpoint` VARCHAR(512) DEFAULT NULL,
  `bucket` VARCHAR(255) DEFAULT NULL,
  `region` VARCHAR(64) DEFAULT NULL,
  `access_key_ciphertext` TEXT DEFAULT NULL,
  `secret_key_ciphertext` TEXT DEFAULT NULL,
  `external_sts_supported` TINYINT(1) NOT NULL DEFAULT 0,
  `created_at` TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
  `updated_at` TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (`user_id`),
  CONSTRAINT `fk_sample_storage_config_user` FOREIGN KEY (`user_id`) REFERENCES `users` (`Id`) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_general_ci;

CREATE TABLE IF NOT EXISTS `user_storage_quota` (
  `user_id` INT NOT NULL,
  `quota_bytes` BIGINT UNSIGNED NOT NULL DEFAULT 0,
  `used_bytes` BIGINT UNSIGNED NOT NULL DEFAULT 0,
  `reserved_bytes` BIGINT UNSIGNED NOT NULL DEFAULT 0,
  `created_at` TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
  `updated_at` TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (`user_id`),
  CONSTRAINT `fk_sample_storage_quota_user` FOREIGN KEY (`user_id`) REFERENCES `users` (`Id`) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_general_ci;

CREATE TABLE IF NOT EXISTS `storage_migrations` (
  `id` BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  `user_id` INT NOT NULL,
  `source_type` ENUM('internal_minio','external_s3') NOT NULL,
  `target_type` ENUM('internal_minio','external_s3') NOT NULL,
  `state` ENUM('pending','running','failed','completed','cancelled') NOT NULL DEFAULT 'pending',
  `cancel_requested` TINYINT(1) NOT NULL DEFAULT 0,
  `worker_id` VARCHAR(64) DEFAULT NULL,
  `heartbeat_at` DATETIME(3) DEFAULT NULL,
  `manifest` LONGTEXT CHARACTER SET utf8mb4 COLLATE utf8mb4_bin DEFAULT NULL CHECK (json_valid(`manifest`)),
  `quota_bytes` BIGINT UNSIGNED NOT NULL DEFAULT 0,
  `quota_held` TINYINT(1) NOT NULL DEFAULT 0,
  `last_error` TEXT DEFAULT NULL,
  `created_at` TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
  `updated_at` TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (`id`),
  KEY `idx_storage_migration_user_state` (`user_id`,`state`),
  KEY `idx_storage_migration_recovery` (`state`,`heartbeat_at`),
  CONSTRAINT `fk_sample_storage_migration_user` FOREIGN KEY (`user_id`) REFERENCES `users` (`Id`) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_general_ci;

-- A sample user + quota so the HTTP walkthrough has data immediately.
INSERT INTO `users` (`Id`) VALUES (1)
  ON DUPLICATE KEY UPDATE `Id` = `Id`;
INSERT INTO `user_storage_quota` (`user_id`,`quota_bytes`,`used_bytes`,`reserved_bytes`)
VALUES (1, 10737418240, 0, 0)
  ON DUPLICATE KEY UPDATE `user_id` = VALUES(`user_id`);
