-- Per-seat approval coverage persistence and carried-forward seat metadata
-- on review_round_seats (AC-16.1, AC-16.2).
CREATE TABLE IF NOT EXISTS review_seat_coverage (
    workspace_id TEXT NOT NULL,
    task_id TEXT NOT NULL,
    seat_index INTEGER NOT NULL CHECK (seat_index >= 1),
    review_round INTEGER NOT NULL CHECK (review_round >= 1),
    approved_head_sha TEXT NOT NULL,
    covered_paths JSONB NOT NULL DEFAULT '[]'::jsonb,
    review_work_order_id TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (workspace_id, task_id, seat_index),
    FOREIGN KEY (workspace_id, task_id) REFERENCES tasks(workspace_id, id) ON DELETE CASCADE
);

ALTER TABLE review_round_seats
    ADD COLUMN IF NOT EXISTS carried_seats JSONB NOT NULL DEFAULT '[]'::jsonb;
