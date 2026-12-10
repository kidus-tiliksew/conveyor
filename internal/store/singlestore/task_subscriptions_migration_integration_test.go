package singlestore

import (
	"encoding/json"
	"maps"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// taskSubscriptionsMigrationVersion is the migration that adds
// task_subscriptions.
const taskSubscriptionsMigrationVersion = 62

// TestTaskSubscriptionsMigrationIntegration replays migration 0062
// (req-operator-notifications AC-1.1, AC-1.2, AC-5.1;
// component-operator-notifications v4, Public surfaces and invariants 2, 4,
// and 16; DEC-163(1), (2), (5)) over data saved at the previous ledger
// version, when the table did not exist:
//
//   - a default scope of assigned_to_me becomes subscribed, and so does each
//     workspace override value of assigned_to_me, while workspace keys, all
//     values, a key named assigned_to_me, versions, and update times stay;
//   - every task that is not merged or closed subscribes its current
//     assignee and each human user:<id> creator once, and leaves out a
//     missing user, a nonhuman actor, a terminal task, and a creation event
//     of another workspace;
//   - the table is a binary-collated rowstore with its key and its
//     (workspace_id, task_id) shard key;
//   - a restart that stopped between statements completes the file, keeps an
//     explicit unsubscribe, and changes no other row or preference.
func TestTaskSubscriptionsMigrationIntegration(t *testing.T) {
	st := integrationStore(t)
	base := store.WithActor(t.Context(), store.SystemActor())
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := st.db.ExecContext(base, statement, args...); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	ledgerRows := func() int {
		t.Helper()
		var rows int
		if err := st.db.QueryRowContext(base, `SELECT COUNT(*) FROM conveyor_singlestore_migrations WHERE version=?`, taskSubscriptionsMigrationVersion).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	tableExists := func() bool {
		t.Helper()
		var tables int
		if err := st.db.QueryRowContext(base, `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name='task_subscriptions'`).Scan(&tables); err != nil {
			t.Fatal(err)
		}
		return tables == 1
	}
	if !tableExists() || ledgerRows() != 1 {
		t.Fatal("a fresh schema lacks task_subscriptions or its ledger row")
	}

	// The previous ledger version: the table does not exist.
	exec(`DELETE FROM conveyor_singlestore_migrations WHERE version=?`, taskSubscriptionsMigrationVersion)
	exec(`DROP TABLE task_subscriptions`)
	if tableExists() {
		t.Fatal("the previous-version fixture still has task_subscriptions")
	}

	workspace, foreign := "subscriptions-"+core.NewTaskID(), "subscriptions-foreign-"+core.NewTaskID()
	repos := []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}
	for _, id := range []string{workspace, foreign} {
		if _, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(base, id), &config.Config{Workspace: id, Repos: repos}); err != nil {
			t.Fatal(err)
		}
	}
	const (
		alice = "usr_subscriptions_alice"
		bob   = "usr_subscriptions_bob"
		carol = "usr_subscriptions_carol"
	)
	for _, id := range []string{alice, bob, carol} {
		exec(`INSERT INTO users(id, email, display_name, status) VALUES (?, ?, ?, 'active')`, id, id+"@example.test", id)
	}
	now := time.Now().UTC()
	insertTask := func(workspaceID string, state core.TaskState, assignee string) string {
		t.Helper()
		id := core.NewTaskID()
		// The store records a system task.created event, which subscribes
		// nobody.
		if err := st.CreateTask(store.WithWorkspace(base, workspaceID), core.Task{ID: id, Workspace: workspaceID, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskRunning, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
		exec(`UPDATE tasks SET state=?, assignee_user_id=NULLIF(?, '') WHERE workspace_id=? AND id=?`, string(state), assignee, workspaceID, id)
		return id
	}
	created := func(workspaceID, taskID, actorID string, role core.ActorRole) {
		t.Helper()
		exec(`INSERT INTO events_columnstore (event_shard_key, workspace_id, task_id, kind, actor_id, actor_role, payload_json, at) VALUES (?, ?, ?, 'task.created', ?, ?, '{}', ?)`,
			taskID, workspaceID, taskID, actorID, string(role), now)
	}
	// open: assigned to alice, created by alice and twice by bob.
	open := insertTask(workspace, core.TaskRunning, alice)
	created(workspace, open, store.UserActorID(alice), core.ActorHuman)
	created(workspace, open, store.UserActorID(bob), core.ActorHuman)
	created(workspace, open, store.UserActorID(bob), core.ActorHuman)
	// Terminal tasks subscribe nobody.
	merged := insertTask(workspace, core.TaskMerged, alice)
	created(workspace, merged, store.UserActorID(bob), core.ActorHuman)
	closed := insertTask(workspace, core.TaskClosed, bob)
	created(workspace, closed, store.UserActorID(alice), core.ActorHuman)
	// unassigned: an empty assignee, a missing user, an agent, a system
	// actor, and a user's event recorded by the system role.
	unassigned := insertTask(workspace, core.TaskQueued, "")
	exec(`UPDATE tasks SET assignee_user_id='' WHERE workspace_id=? AND id=?`, workspace, unassigned)
	created(workspace, unassigned, store.UserActorID("usr_subscriptions_missing"), core.ActorHuman)
	created(workspace, unassigned, store.AgentActorID("agent-one"), core.ActorAgent)
	created(workspace, unassigned, "system", core.ActorSystem)
	created(workspace, unassigned, store.UserActorID(carol), core.ActorSystem)
	// foreignTask: its own workspace's assignee and creator subscribe. A
	// creation event that names it under another workspace does not.
	foreignTask := insertTask(foreign, core.TaskAwaiting, bob)
	created(foreign, foreignTask, store.UserActorID(alice), core.ActorHuman)
	created(workspace, foreignTask, store.UserActorID(carol), core.ActorHuman)

	updated := time.Date(2026, 12, 9, 8, 15, 30, 123456000, time.UTC)
	savePrefs := func(userID string, version int64, scope, overrides string) {
		t.Helper()
		exec(`INSERT INTO user_notification_preferences (user_id, version, categories_json, default_task_scope, digest_cadence, digest_utc_hour, workspace_task_scopes_json, updated_at)
			VALUES (?, ?, '{"approvals":"immediate","completions":"off","failures":"immediate","feedback":"digest","proposals":"off"}', ?, 'daily', 9, ?, ?)`,
			userID, version, scope, overrides, updated)
	}
	aliceOverrides, _ := json.Marshal(map[string]string{workspace: "assigned_to_me", foreign: "all", "assigned_to_me": "all"})
	carolOverrides, _ := json.Marshal(map[string]string{workspace: "assigned_to_me"})
	savePrefs(alice, 4, "assigned_to_me", string(aliceOverrides))
	savePrefs(bob, 2, "all", `{}`)
	savePrefs(carol, 7, "all", string(carolOverrides))

	type prefsWant struct {
		version   int64
		scope     string
		overrides map[string]string
	}
	wantPrefs := map[string]prefsWant{
		alice: {4, "subscribed", map[string]string{workspace: "subscribed", foreign: "all", "assigned_to_me": "all"}},
		bob:   {2, "all", map[string]string{}},
		carol: {7, "all", map[string]string{workspace: "subscribed"}},
	}
	type key struct{ workspace, task, user string }
	want := map[key]string{
		{workspace, open, alice}:      store.TaskSubscriptionSubscribed,
		{workspace, open, bob}:        store.TaskSubscriptionSubscribed,
		{foreign, foreignTask, bob}:   store.TaskSubscriptionSubscribed,
		{foreign, foreignTask, alice}: store.TaskSubscriptionSubscribed,
	}
	readRows := func() map[key]string {
		t.Helper()
		rows, err := st.db.QueryContext(base, `SELECT workspace_id, task_id, user_id, state FROM task_subscriptions WHERE workspace_id IN (?, ?)`, workspace, foreign)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		got := map[key]string{}
		for rows.Next() {
			var k key
			var state string
			if err := rows.Scan(&k.workspace, &k.task, &k.user, &state); err != nil {
				t.Fatal(err)
			}
			got[k] = state
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return got
	}
	assertMigrated := func(label string) {
		t.Helper()
		if !tableExists() || ledgerRows() != 1 {
			t.Fatalf("%s: table present=%t ledger rows=%d", label, tableExists(), ledgerRows())
		}
		for userID, wanted := range wantPrefs {
			got, err := st.GetNotificationPreferences(base, userID)
			if err != nil {
				t.Fatalf("%s: read %s: %v", label, userID, err)
			}
			if got.Version != wanted.version || got.DefaultTaskScope != wanted.scope || !maps.Equal(got.WorkspaceTaskScopes, wanted.overrides) || got.UpdatedAt == nil || !got.UpdatedAt.Equal(updated) {
				t.Fatalf("%s: %s preferences = %+v, want version %d, scope %s, overrides %v, updated %s", label, userID, got, wanted.version, wanted.scope, wanted.overrides, updated)
			}
		}
		var bobOverrides string
		if err := st.db.QueryRowContext(base, `SELECT workspace_task_scopes_json FROM user_notification_preferences WHERE user_id=?`, bob).Scan(&bobOverrides); err != nil {
			t.Fatal(err)
		}
		if bobOverrides != `{}` {
			t.Fatalf("%s: bob's overrides text = %q, want {}", label, bobOverrides)
		}
		if got := readRows(); !maps.Equal(got, want) {
			t.Fatalf("%s: rows = %v, want %v", label, got, want)
		}
	}
	if err := st.migrate(base); err != nil {
		t.Fatal(err)
	}
	assertMigrated("upgrade")
	listed, err := st.ListTaskSubscriptions(base, workspace, open)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 2 || listed[0].UserID != alice || listed[1].UserID != bob {
		t.Fatalf("store list of the open task = %+v, want alice and bob", listed)
	}

	// The table is a binary-collated rowstore keyed and sharded as the
	// design states.
	var storage string
	if err := st.db.QueryRowContext(base, `SELECT storage_type FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name='task_subscriptions'`).Scan(&storage); err != nil {
		t.Fatal(err)
	}
	if storage == "" || strings.Contains(strings.ToUpper(storage), "COLUMNSTORE") {
		t.Fatalf("task_subscriptions storage = %q, want rowstore", storage)
	}
	var name, definition string
	if err := st.db.QueryRowContext(base, `SHOW CREATE TABLE task_subscriptions`).Scan(&name, &definition); err != nil {
		t.Fatal(err)
	}
	shardKey := regexp.MustCompile("(?i)SHARD KEY[^(]*\\(\\s*`?workspace_id`?\\s*,\\s*`?task_id`?\\s*\\)")
	primaryKey := regexp.MustCompile("(?i)PRIMARY KEY[^(]*\\(\\s*`?workspace_id`?\\s*,\\s*`?task_id`?\\s*,\\s*`?user_id`?\\s*\\)")
	if !shardKey.MatchString(definition) || !primaryKey.MatchString(definition) || !strings.Contains(definition, "utf8mb4_bin") {
		t.Fatalf("task_subscriptions definition lacks the shard key, primary key, or binary collation:\n%s", definition)
	}

	// A restart after the table exists, but before the rewrite and the
	// backfill finished, completes the file. The explicit unsubscribe stays.
	if _, err := st.SetTaskSubscription(base, workspace, open, alice, store.TaskSubscriptionUnsubscribed, now); err != nil {
		t.Fatal(err)
	}
	want[key{workspace, open, alice}] = store.TaskSubscriptionUnsubscribed
	exec(`DELETE FROM conveyor_singlestore_migrations WHERE version=?`, taskSubscriptionsMigrationVersion)
	exec(`UPDATE user_notification_preferences SET default_task_scope='assigned_to_me' WHERE user_id=?`, alice)
	exec(`DELETE FROM task_subscriptions WHERE workspace_id=? AND task_id=? AND user_id=?`, workspace, open, bob)
	if err := st.migrate(base); err != nil {
		t.Fatal(err)
	}
	assertMigrated("restart between statements")
	if err := st.migrate(base); err != nil {
		t.Fatal(err)
	}
	assertMigrated("replay")
}
