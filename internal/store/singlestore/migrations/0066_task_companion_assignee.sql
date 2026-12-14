-- component-task-lifecycle invariant 26, component-companions invariants 2
-- and 10, and DEC-173(4): a task's assignee is one member or one Companion
-- connection. migrate.go adds the nullable tasks.assignee_companion_id column
-- before this file is recorded. SingleStore DDL commits implicitly and has no
-- ADD COLUMN IF NOT EXISTS, so the add lives in Go behind an
-- information_schema check, and an interrupted startup runs it again. The
-- writer keeps at most one of assignee_user_id and assignee_companion_id set
-- and names only a connection of the task's workspace. There is no backfill.
SELECT 1;
