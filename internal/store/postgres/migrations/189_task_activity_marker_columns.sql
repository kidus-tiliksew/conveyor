-- Activity marker summaries live on tasks. last_event_at/id are the newest
-- event tuple ordered by (at, id); a task with no event keeps created_at and 0.
-- latest_job_stage is the newest job by (started_at, id); latest_claim_stage is
-- the newest claimed work order by (execution_started_at, created_at, id).
-- Empty stage strings mean none. No event is inserted. No unique or primary key.
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS last_event_at timestamptz NOT NULL DEFAULT now();
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS last_event_id bigint NOT NULL DEFAULT 0;
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS latest_job_stage text NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS latest_claim_stage text NOT NULL DEFAULT '';

DO $$
DECLARE ws text;
BEGIN
  FOR ws IN SELECT id FROM workspaces LOOP
    UPDATE tasks t SET
      last_event_at = COALESCE((
        SELECT e.at FROM events e WHERE e.task_id = t.id
        ORDER BY e.at DESC, e.id DESC LIMIT 1
      ), t.created_at),
      last_event_id = COALESCE((
        SELECT e.id FROM events e WHERE e.task_id = t.id
        ORDER BY e.at DESC, e.id DESC LIMIT 1
      ), 0),
      latest_job_stage = COALESCE((
        SELECT j.stage FROM jobs j WHERE j.task_id = t.id
        ORDER BY j.started_at DESC, j.id DESC LIMIT 1
      ), ''),
      latest_claim_stage = COALESCE((
        SELECT w.stage FROM work_orders w
        WHERE w.workspace_id = t.workspace_id AND w.task_id = t.id AND w.state = 'claimed'
        ORDER BY w.execution_started_at DESC NULLS LAST, w.created_at DESC, w.id DESC LIMIT 1
      ), '')
    WHERE t.workspace_id = ws;
  END LOOP;
END $$;
