-- req-crates AC-5.2 and AC-7.8; component-crates; component-persistence. A
-- crate can name one member task as its consolidation task, the task that
-- merges the crate branch into the repository base branch. No backfill: every
-- existing crate names none.
ALTER TABLE crates ADD COLUMN IF NOT EXISTS consolidation_task_id text NULL;

-- The key is scoped by workspace, so a crate can name only a task of its own
-- workspace. Deleting the task clears the link alone: an unqualified SET NULL
-- would also write workspace_id, which is part of the primary key. The writer
-- checks the task's crate membership under the crate lock.
ALTER TABLE crates DROP CONSTRAINT IF EXISTS crates_consolidation_task_fk;
ALTER TABLE crates ADD CONSTRAINT crates_consolidation_task_fk
    FOREIGN KEY (workspace_id, consolidation_task_id)
    REFERENCES tasks (workspace_id, id)
    ON DELETE SET NULL (consolidation_task_id);
