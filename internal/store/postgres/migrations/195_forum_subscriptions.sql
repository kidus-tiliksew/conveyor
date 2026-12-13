-- req-operator-notifications AC-1.1, AC-1.2, and AC-6.1,
-- component-operator-notifications v5 (Public surfaces, invariants 4 and
-- 18), and DEC-171(2), (6).
--
-- forum_thread_subscriptions holds each person's explicit subscription state
-- on one Forum thread. A missing row reads as unsubscribed, and only a stored
-- unsubscribed row blocks an automatic subscription. Deleting the person or
-- the thread deletes the row.
--
-- The forum notification category needs no preference change here:
-- categories_json is text with no category check or default, and a saved
-- row without a forum key reads forum as digest in Go without a write.
CREATE TABLE IF NOT EXISTS forum_thread_subscriptions (
 workspace_id text NOT NULL,
 thread_id text NOT NULL,
 user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 state text NOT NULL CHECK (state IN ('subscribed', 'unsubscribed')),
 updated_at timestamptz NOT NULL,
 PRIMARY KEY (workspace_id, thread_id, user_id),
 FOREIGN KEY (workspace_id, thread_id) REFERENCES forum_threads(workspace_id, id) ON DELETE CASCADE
);
