-- Per-seat approval coverage persistence (AC-16.1, AC-16.2). The nullable
-- review_round_seats.carried_seats column is added by migrate.go behind an
-- information_schema check because SingleStore DDL commits implicitly.
CREATE ROWSTORE TABLE IF NOT EXISTS review_seat_coverage (
    workspace_id VARCHAR(191) NOT NULL,
    task_id VARCHAR(191) NOT NULL,
    seat_index INT NOT NULL,
    review_round INT NOT NULL,
    approved_head_sha VARCHAR(191) NOT NULL,
    covered_paths JSON NOT NULL,
    review_work_order_id VARCHAR(191) NOT NULL DEFAULT '',
    updated_at DATETIME(6) NOT NULL,
    PRIMARY KEY (workspace_id, task_id, seat_index),
    SHARD KEY (workspace_id, task_id)
) COLLATE utf8mb4_bin;
