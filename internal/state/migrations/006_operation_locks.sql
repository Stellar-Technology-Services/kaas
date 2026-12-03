-- Enforce at most one active (claimed/running) operation per sandbox so
-- concurrent create/fork/lifecycle commands serialize cleanly.
CREATE UNIQUE INDEX IF NOT EXISTS idx_sandbox_operations_active
  ON sandbox_operations(sandbox)
  WHERE status IN ('claimed', 'running');
