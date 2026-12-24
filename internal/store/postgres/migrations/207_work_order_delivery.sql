-- One row per claim attempt. It saves which decisions the claim listed, so a
-- later read shows the same list after the task, the plan, or a design
-- changes. It also saves the size and digest of the parent plan text, so a
-- refresh does not read that plan. The row holds no document text, session, or
-- token. An attempt that an older server claimed has no row, and nothing
-- backfills one.
CREATE TABLE IF NOT EXISTS work_order_delivery (
    workspace_id text NOT NULL,
    work_order_id text NOT NULL,
    attempt_id text NOT NULL CHECK (attempt_id <> ''),
    selected_ids jsonb NOT NULL CHECK (jsonb_typeof(selected_ids) = 'array'),
    diff_design_ids jsonb NOT NULL CHECK (jsonb_typeof(diff_design_ids) = 'array'),
    parent_present boolean NOT NULL,
    parent_digest text NOT NULL,
    parent_bytes integer NOT NULL CHECK (parent_bytes >= 0),
    parent_fence_bytes integer NOT NULL CHECK (parent_fence_bytes >= 0),
    PRIMARY KEY (workspace_id, work_order_id, attempt_id),
    FOREIGN KEY (workspace_id, work_order_id)
        REFERENCES work_orders(workspace_id, id) ON DELETE CASCADE,
    CHECK (parent_present = (parent_digest <> ''))
);
