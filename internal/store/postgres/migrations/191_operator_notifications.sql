-- req-operator-notifications REQ-1 and REQ-2, component-operator-notifications
-- (Public surfaces), and DEC-159(1) and (2).
--
-- user_notification_preferences holds one person's global notification
-- preference set. The set applies in every workspace, so the row carries no
-- workspace. Version 0 is the transient row a writer inserts to take the
-- person's row lock. A committed write leaves version 1 or later. The two
-- JSON columns hold the category modes and the per-workspace task scope
-- overrides as text.
--
-- notification_digest_entries holds pending and delivered digest items. The
-- pair (user_id, source_event_key) is unique, so a hook that runs again
-- records no second entry (invariant 8). The due index serves the one read
-- of a person's undelivered entries whose deliver_after has passed
-- (invariant 9). Nothing polls this table (invariant 10).
CREATE TABLE IF NOT EXISTS user_notification_preferences (
 user_id text PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
 version bigint NOT NULL CHECK (version >= 0),
 categories_json text NOT NULL,
 default_task_scope text NOT NULL,
 digest_cadence text NOT NULL,
 digest_utc_hour integer NOT NULL CHECK (digest_utc_hour BETWEEN 0 AND 23),
 workspace_task_scopes_json text NOT NULL,
 updated_at timestamptz NOT NULL
);

CREATE TABLE IF NOT EXISTS notification_digest_entries (
 id text PRIMARY KEY,
 user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 workspace_id text NOT NULL,
 category text NOT NULL,
 source_event_key text NOT NULL,
 subject_type text NOT NULL,
 subject_id text NOT NULL,
 title text NOT NULL,
 summary text NOT NULL,
 target_path text NOT NULL,
 created_at timestamptz NOT NULL,
 deliver_after timestamptz NOT NULL,
 delivered_at timestamptz,
 CONSTRAINT notification_digest_entries_user_source UNIQUE (user_id, source_event_key)
);

CREATE INDEX IF NOT EXISTS notification_digest_entries_due_idx
 ON notification_digest_entries (user_id, delivered_at, deliver_after);
