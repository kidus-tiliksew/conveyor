-- Mode C crate consolidation task primitive: nullable link from a crate to its consolidation task.
ALTER TABLE crates ADD COLUMN IF NOT EXISTS consolidation_task_id TEXT REFERENCES tasks(id) ON DELETE SET NULL;
