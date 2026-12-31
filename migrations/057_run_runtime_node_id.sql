-- P4: additive runtime_node_id column, index, and backfill from workspace_host.
-- Startup AutoMigrate also adds the column/index if missing; this script is the
-- explicit manual migration for cluster deployments (see docs/runtime-optimization-risks.md).

SET @add_runtime_node_id_col = IF(
 (SELECT COUNT(*) FROM information_schema.tables
  WHERE table_schema = DATABASE() AND table_name = 'runs') > 0
 AND (SELECT COUNT(*) FROM information_schema.columns
  WHERE table_schema = DATABASE() AND table_name = 'runs' AND column_name = 'runtime_node_id') = 0,
 'ALTER TABLE runs ADD COLUMN runtime_node_id VARCHAR(255) NOT NULL DEFAULT '''' AFTER workspace_host',
 'SELECT 1');
PREPARE add_runtime_node_id_col_stmt FROM @add_runtime_node_id_col;
EXECUTE add_runtime_node_id_col_stmt;
DEALLOCATE PREPARE add_runtime_node_id_col_stmt;

SET @add_runtime_node_id_idx = IF(
 (SELECT COUNT(*) FROM information_schema.tables
  WHERE table_schema = DATABASE() AND table_name = 'runs') > 0
 AND (SELECT COUNT(*) FROM information_schema.columns
  WHERE table_schema = DATABASE() AND table_name = 'runs' AND column_name = 'runtime_node_id') > 0
 AND (SELECT COUNT(*) FROM information_schema.statistics
  WHERE table_schema = DATABASE() AND table_name = 'runs' AND index_name = 'idx_runs_runtime_node_id') = 0,
 'ALTER TABLE runs ADD INDEX idx_runs_runtime_node_id (runtime_node_id)',
 'SELECT 1');
PREPARE add_runtime_node_id_idx_stmt FROM @add_runtime_node_id_idx;
EXECUTE add_runtime_node_id_idx_stmt;
DEALLOCATE PREPARE add_runtime_node_id_idx_stmt;

SET @backfill_runtime_node_id = IF(
 (SELECT COUNT(*) FROM information_schema.tables
  WHERE table_schema = DATABASE() AND table_name = 'runs') > 0
 AND (SELECT COUNT(*) FROM information_schema.columns
  WHERE table_schema = DATABASE() AND table_name = 'runs' AND column_name = 'workspace_host') > 0
 AND (SELECT COUNT(*) FROM information_schema.columns
  WHERE table_schema = DATABASE() AND table_name = 'runs' AND column_name = 'runtime_node_id') > 0,
 'UPDATE runs SET runtime_node_id = workspace_host WHERE (runtime_node_id IS NULL OR runtime_node_id = '''') AND workspace_host IS NOT NULL AND workspace_host <> ''''',
 'SELECT 1');
PREPARE backfill_runtime_node_id_stmt FROM @backfill_runtime_node_id;
EXECUTE backfill_runtime_node_id_stmt;
DEALLOCATE PREPARE backfill_runtime_node_id_stmt;
