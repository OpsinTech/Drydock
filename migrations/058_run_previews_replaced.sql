-- P3+4: durable snapshot of the ready preview replaced by a pending archive.
-- Lets recovery/failure restore the previous ready bundle after a process restart.
-- Startup AutoMigrate also adds the columns if missing; this script is the
-- explicit manual migration for cluster deployments.

SET @add_replaced_storage_key_col = IF(
 (SELECT COUNT(*) FROM information_schema.tables
  WHERE table_schema = DATABASE() AND table_name = 'run_previews') > 0
 AND (SELECT COUNT(*) FROM information_schema.columns
  WHERE table_schema = DATABASE() AND table_name = 'run_previews' AND column_name = 'replaced_storage_key') = 0,
 'ALTER TABLE run_previews ADD COLUMN replaced_storage_key VARCHAR(1024) NOT NULL DEFAULT '''' AFTER storage_key',
 'SELECT 1');
PREPARE add_replaced_storage_key_col_stmt FROM @add_replaced_storage_key_col;
EXECUTE add_replaced_storage_key_col_stmt;
DEALLOCATE PREPARE add_replaced_storage_key_col_stmt;

SET @add_replaced_preview_col = IF(
 (SELECT COUNT(*) FROM information_schema.tables
  WHERE table_schema = DATABASE() AND table_name = 'run_previews') > 0
 AND (SELECT COUNT(*) FROM information_schema.columns
  WHERE table_schema = DATABASE() AND table_name = 'run_previews' AND column_name = 'replaced_preview') = 0,
 'ALTER TABLE run_previews ADD COLUMN replaced_preview MEDIUMTEXT AFTER replaced_storage_key',
 'SELECT 1');
PREPARE add_replaced_preview_col_stmt FROM @add_replaced_preview_col;
EXECUTE add_replaced_preview_col_stmt;
DEALLOCATE PREPARE add_replaced_preview_col_stmt;

SET @add_storage_key_idx = IF(
 (SELECT COUNT(*) FROM information_schema.tables
  WHERE table_schema = DATABASE() AND table_name = 'run_previews') > 0
 AND (SELECT COUNT(*) FROM information_schema.columns
  WHERE table_schema = DATABASE() AND table_name = 'run_previews' AND column_name = 'storage_key') > 0
 AND (SELECT COUNT(*) FROM information_schema.statistics
  WHERE table_schema = DATABASE() AND table_name = 'run_previews' AND index_name = 'idx_run_previews_storage_key') = 0,
 'ALTER TABLE run_previews ADD INDEX idx_run_previews_storage_key (storage_key(191))',
 'SELECT 1');
PREPARE add_storage_key_idx_stmt FROM @add_storage_key_idx;
EXECUTE add_storage_key_idx_stmt;
DEALLOCATE PREPARE add_storage_key_idx_stmt;

SET @add_replaced_key_idx = IF(
 (SELECT COUNT(*) FROM information_schema.tables
  WHERE table_schema = DATABASE() AND table_name = 'run_previews') > 0
 AND (SELECT COUNT(*) FROM information_schema.columns
  WHERE table_schema = DATABASE() AND table_name = 'run_previews' AND column_name = 'replaced_storage_key') > 0
 AND (SELECT COUNT(*) FROM information_schema.statistics
  WHERE table_schema = DATABASE() AND table_name = 'run_previews' AND index_name = 'idx_run_previews_replaced_key') = 0,
 'ALTER TABLE run_previews ADD INDEX idx_run_previews_replaced_key (replaced_storage_key(191))',
 'SELECT 1');
PREPARE add_replaced_key_idx_stmt FROM @add_replaced_key_idx;
EXECUTE add_replaced_key_idx_stmt;
DEALLOCATE PREPARE add_replaced_key_idx_stmt;
