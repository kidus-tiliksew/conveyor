-- Structured P1-P4 review findings, implementer dispositions, and operator
-- adjudications for the durable Finding and Decision Ledger.
CREATE TABLE IF NOT EXISTS task_findings (
    workspace_id TEXT NOT NULL,
    task_id TEXT NOT NULL,
    finding_id TEXT NOT NULL,
    review_work_order_id TEXT NOT NULL,
    review_round INTEGER NOT NULL,
    review_seat INTEGER NOT NULL,
    severity TEXT NOT NULL,
    location TEXT NOT NULL DEFAULT '',
    ac_ref TEXT NOT NULL DEFAULT '',
    problem TEXT NOT NULL,
    requested_fix TEXT NOT NULL,
    reopens_finding_id TEXT NOT NULL DEFAULT '',
    reopen_evidence TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'open',
    disposition_status TEXT NOT NULL DEFAULT '',
    fix_commit_sha TEXT NOT NULL DEFAULT '',
    fix_evidence TEXT NOT NULL DEFAULT '',
    disposition_reason TEXT NOT NULL DEFAULT '',
    operator_resolution TEXT NOT NULL DEFAULT '',
    operator_rationale TEXT NOT NULL DEFAULT '',
    operator_actor_id TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (workspace_id, task_id, finding_id),
    FOREIGN KEY (task_id) REFERENCES tasks(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS task_findings_task_status_idx
    ON task_findings (workspace_id, task_id, status, review_round, review_seat);
