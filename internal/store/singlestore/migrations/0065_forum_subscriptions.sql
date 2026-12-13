-- req-operator-notifications AC-1.1, AC-1.2, and AC-6.1,
-- component-operator-notifications v5 (Public surfaces, invariants 4 and
-- 18), and DEC-171(2), (6).
--
-- forum_thread_subscriptions holds each person's explicit subscription state
-- on one Forum thread. It shards by (workspace_id, thread_id), so the
-- routing read of every state of one thread reads one partition. The binary
-- collation compares IDs exactly. SingleStore has no CHECK or foreign key,
-- so the Go writer keeps state to subscribed or unsubscribed and checks
-- every key.
--
-- The forum notification category needs no preference change here:
-- categories_json is LONGTEXT and category is VARCHAR(32), both with no
-- category check or default, and a saved row without a forum key reads
-- forum as digest in Go without a write.
--
-- The statement is safe to run again, so a rerun after a stop completes the
-- file and changes nothing that an earlier run wrote.
CREATE ROWSTORE TABLE IF NOT EXISTS forum_thread_subscriptions (
 workspace_id VARCHAR(255) NOT NULL,
 thread_id VARCHAR(128) NOT NULL,
 user_id VARCHAR(255) NOT NULL,
 state VARCHAR(16) NOT NULL,
 updated_at DATETIME(6) NOT NULL,
 PRIMARY KEY (workspace_id, thread_id, user_id),
 SHARD KEY (workspace_id, thread_id)
) COLLATE utf8mb4_bin;
