package singlestore

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestTaskSubscriptionsMigrationIntegration replays migration 0062
// (req-operator-notifications AC-1.1, AC-1.2, AC-5.1;
// component-operator-notifications v4, Public surfaces and invariants 2, 4,
// and 16; DEC-163(1), (2), (5)) over data saved at the previous ledger
// version, when the table did not exist:
//
//   - a default scope of assigned_to_me becomes subscribed, and so does each
//     workspace override value that decodes to assigned_to_me, in compact or
//     spaced JSON and with an escaped spelling, under a quoted or non-ASCII
//     key too, while every key, a key named assigned_to_me, other values, a
//     value with a trailing space, versions, and update times stay, and a
//     set with nothing to rewrite keeps its stored text;
//   - every task that is not merged or closed subscribes its current
//     assignee and each human user:<id> creator once, and leaves out a
//     missing user, a nonhuman actor, a terminal task, and a creation event
//     of another workspace;
//   - the table is a binary-collated rowstore with its key and its
//     (workspace_id, task_id) shard key;
//   - a restart that stopped between statements, or after the SQL and
//     before the version 62 hook, completes the file and the hook, keeps an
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
	// Stored spellings beyond compact encoding/json output (review round 1).
	const (
		erin  = "usr_subscriptions_erin"
		frank = "usr_subscriptions_frank"
		gina  = "usr_subscriptions_gina"
	)
	erinOverrides := `{"` + workspace + `": "assigned_to_me", "beta" : "all", "esc":"assigned_to_\u006de"}`
	frankOverrides := `{"x\"y":"assigned_to_me","é":"assigned_to_me","assigned_to_me":"all","pad":"assigned_to_me ","n":1}`
	ginaOverrides := `{ "pad" : "assigned_to_me " }`
	savePrefs(erin, 3, "all", erinOverrides)
	savePrefs(frank, 5, "subscribed", frankOverrides)
	savePrefs(gina, 6, "all", ginaOverrides)

	type prefsWant struct {
		version   int64
		scope     string
		overrides map[string]string
	}
	wantPrefs := map[string]prefsWant{
		alice: {4, "subscribed", map[string]string{workspace: "subscribed", foreign: "all", "assigned_to_me": "all"}},
		bob:   {2, "all", map[string]string{}},
		carol: {7, "all", map[string]string{workspace: "subscribed"}},
		erin:  {3, "all", map[string]string{workspace: "subscribed", "beta": "all", "esc": "subscribed"}},
		gina:  {6, "all", map[string]string{"pad": "assigned_to_me "}},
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
		// A set with nothing to rewrite keeps its stored text exactly.
		for userID, text := range map[string]string{bob: `{}`, gina: ginaOverrides} {
			var stored string
			if err := st.db.QueryRowContext(base, `SELECT workspace_task_scopes_json FROM user_notification_preferences WHERE user_id=?`, userID).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if stored != text {
				t.Fatalf("%s: %s overrides text = %q, want %q", label, userID, stored, text)
			}
		}
		// The non-ASCII, quoted, and numeric fixture reads through JSON
		// directly, since the store decodes overrides as text values only.
		var frankStored string
		var frankVersion int64
		var frankUpdated time.Time
		if err := st.db.QueryRowContext(base, `SELECT workspace_task_scopes_json, version, updated_at FROM user_notification_preferences WHERE user_id=?`, frank).Scan(&frankStored, &frankVersion, &frankUpdated); err != nil {
			t.Fatal(err)
		}
		var frankGot map[string]any
		if err := json.Unmarshal([]byte(frankStored), &frankGot); err != nil {
			t.Fatalf("%s: frank's overrides are not JSON: %v", label, err)
		}
		frankWant := map[string]any{`x"y`: "subscribed", "é": "subscribed", "assigned_to_me": "all", "pad": "assigned_to_me ", "n": float64(1)}
		if !maps.Equal(frankGot, frankWant) || frankVersion != 5 || !frankUpdated.Equal(updated) {
			t.Fatalf("%s: frank's overrides = %v version=%d, want %v version 5 and the stored update time", label, frankGot, frankVersion, frankWant)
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

	// A restart after the SQL finished but before the hook rewrote the
	// overrides runs the hook again.
	exec(`DELETE FROM conveyor_singlestore_migrations WHERE version=?`, taskSubscriptionsMigrationVersion)
	exec(`UPDATE user_notification_preferences SET workspace_task_scopes_json=? WHERE user_id=?`, erinOverrides, erin)
	if err := st.migrate(base); err != nil {
		t.Fatal(err)
	}
	assertMigrated("restart before the hook")
	if err := st.migrate(base); err != nil {
		t.Fatal(err)
	}
	assertMigrated("replay")
}

// TestRewriteRetiredTaskScopes covers the decoding rewrite of the version 62
// hook without a database (req-operator-notifications AC-1.1; DEC-163(2)):
// every spelling of assigned_to_me as a value becomes subscribed, and keys,
// other values, and a set with nothing to rewrite stay.
func TestRewriteRetiredTaskScopes(t *testing.T) {
	cases := []struct {
		label, stored string
		changed       bool
		want          map[string]any
	}{
		{"compact", `{"alpha":"assigned_to_me","beta":"all"}`, true, map[string]any{"alpha": "subscribed", "beta": "all"}},
		{"spaced", `{ "alpha" : "assigned_to_me" ,"beta": "all" }`, true, map[string]any{"alpha": "subscribed", "beta": "all"}},
		{"escaped value", `{"alpha":"assigned_to_\u006de"}`, true, map[string]any{"alpha": "subscribed"}},
		{"quoted key", `{"x\"y":"assigned_to_me"}`, true, map[string]any{`x"y`: "subscribed"}},
		{"non-ASCII key", `{"é":"assigned_to_me","\u00e8":"assigned_to_me"}`, true, map[string]any{"é": "subscribed", "è": "subscribed"}},
		{"key named the retired scope", `{"assigned_to_me":"all"}`, false, map[string]any{"assigned_to_me": "all"}},
		{"trailing space", `{"pad":"assigned_to_me "}`, false, map[string]any{"pad": "assigned_to_me "}},
		{"other value types", `{"n":1,"o":{"k":"assigned_to_me"},"a":["assigned_to_me"],"z":null,"alpha":"assigned_to_me"}`, true,
			map[string]any{"n": float64(1), "o": map[string]any{"k": "assigned_to_me"}, "a": []any{"assigned_to_me"}, "z": nil, "alpha": "subscribed"}},
		{"empty", `{}`, false, map[string]any{}},
	}
	for _, c := range cases {
		got, changed, err := rewriteRetiredTaskScopes(c.stored)
		if err != nil || changed != c.changed {
			t.Fatalf("%s: changed=%t err=%v, want changed=%t", c.label, changed, err, c.changed)
		}
		if !changed && got != c.stored {
			t.Fatalf("%s: an unchanged set came back as %q", c.label, got)
		}
		var decoded map[string]any
		if err := json.Unmarshal([]byte(got), &decoded); err != nil {
			t.Fatalf("%s: the result is not JSON: %v", c.label, err)
		}
		if fmt.Sprint(decoded) != fmt.Sprint(c.want) {
			t.Fatalf("%s: got %v, want %v", c.label, decoded, c.want)
		}
	}
	for _, invalid := range []string{``, `[]`, `"assigned_to_me"`, `{"a":`} {
		if _, _, err := rewriteRetiredTaskScopes(invalid); err == nil {
			t.Fatalf("%q: no error for a value that is not a JSON object", invalid)
		}
	}
}

// TestTaskSubscriptionScopeHookIntegration covers the version 62 hook's
// conditional update (component-operator-notifications invariant 2;
// req-operator-notifications AC-1.1): a row changed between the hook's read
// and its update is read again and rewritten from its new content, a row
// that no longer holds the retired value is left as the other writer left
// it, a row that keeps changing fails the migration with no ledger row, and
// a later startup completes it. A second run changes nothing.
func TestTaskSubscriptionScopeHookIntegration(t *testing.T) {
	st := integrationStore(t)
	base := store.WithActor(t.Context(), store.SystemActor())
	t.Cleanup(func() { taskSubscriptionScopeBeforeUpdate = nil })
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := st.db.ExecContext(base, statement, args...); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	updated := time.Date(2026, 12, 9, 8, 15, 30, 123456000, time.UTC)
	save := func(userID string, version int64, overrides string) {
		t.Helper()
		exec(`INSERT INTO user_notification_preferences (user_id, version, categories_json, default_task_scope, digest_cadence, digest_utc_hour, workspace_task_scopes_json, updated_at)
			VALUES (?, ?, '{}', 'all', 'daily', 9, ?, ?)`, userID, version, overrides, updated)
	}
	read := func(userID string) (string, int64) {
		t.Helper()
		var overrides string
		var version int64
		if err := st.db.QueryRowContext(base, `SELECT workspace_task_scopes_json, version FROM user_notification_preferences WHERE user_id=?`, userID).Scan(&overrides, &version); err != nil {
			t.Fatal(err)
		}
		return overrides, version
	}
	decoded := func(text string) string {
		t.Helper()
		var value map[string]any
		if err := json.Unmarshal([]byte(text), &value); err != nil {
			t.Fatalf("not JSON: %q", text)
		}
		return fmt.Sprint(value)
	}
	const (
		moved   = "usr_scope_hook_moved"
		cleared = "usr_scope_hook_cleared"
		busy    = "usr_scope_hook_busy"
	)
	save(moved, 2, `{"alpha": "assigned_to_me"}`)
	save(cleared, 3, `{"alpha": "assigned_to_me"}`)

	// Another writer changes each row once, between the read and the update.
	writes := map[string]int{}
	taskSubscriptionScopeBeforeUpdate = func(ctx context.Context, userID string) {
		writes[userID]++
		if writes[userID] > 1 {
			return
		}
		switch userID {
		case moved:
			exec(`UPDATE user_notification_preferences SET version=7, workspace_task_scopes_json=? WHERE user_id=?`, `{"alpha":"all", "beta" : "assigned_to_\u006de"}`, moved)
		case cleared:
			exec(`UPDATE user_notification_preferences SET version=8, workspace_task_scopes_json=? WHERE user_id=?`, `{"alpha":"all"}`, cleared)
		}
	}
	if err := st.migrateTaskSubscriptionScopes(base); err != nil {
		t.Fatalf("hook with one concurrent write per row: %v", err)
	}
	if overrides, version := read(moved); version != 7 || decoded(overrides) != decoded(`{"alpha":"all","beta":"subscribed"}`) {
		t.Fatalf("moved row = %q version %d, want the other writer's set rewritten at version 7", overrides, version)
	}
	if overrides, version := read(cleared); version != 8 || overrides != `{"alpha":"all"}` {
		t.Fatalf("cleared row = %q version %d, want the other writer's set untouched at version 8", overrides, version)
	}

	// A row that changes before every update fails the migration before the
	// ledger row. The next startup completes it.
	save(busy, 4, `{"alpha" : "assigned_to_me"}`)
	taskSubscriptionScopeBeforeUpdate = func(ctx context.Context, userID string) {
		if userID == busy {
			exec(`UPDATE user_notification_preferences SET version=version+1 WHERE user_id=?`, busy)
		}
	}
	exec(`DELETE FROM conveyor_singlestore_migrations WHERE version=?`, taskSubscriptionsMigrationVersion)
	if err := st.migrate(base); err == nil {
		t.Fatal("a row that changed before every update did not fail the migration")
	}
	var ledger int
	if err := st.db.QueryRowContext(base, `SELECT COUNT(*) FROM conveyor_singlestore_migrations WHERE version=?`, taskSubscriptionsMigrationVersion).Scan(&ledger); err != nil {
		t.Fatal(err)
	}
	if overrides, _ := read(busy); ledger != 0 || decoded(overrides) != decoded(`{"alpha":"assigned_to_me"}`) {
		t.Fatalf("failed hook: ledger rows=%d busy overrides=%q, want no ledger row and no rewrite", ledger, overrides)
	}
	taskSubscriptionScopeBeforeUpdate = nil
	if err := st.migrate(base); err != nil {
		t.Fatalf("startup after the failed hook: %v", err)
	}
	if err := st.db.QueryRowContext(base, `SELECT COUNT(*) FROM conveyor_singlestore_migrations WHERE version=?`, taskSubscriptionsMigrationVersion).Scan(&ledger); err != nil {
		t.Fatal(err)
	}
	busyOverrides, busyVersion := read(busy)
	if ledger != 1 || busyOverrides != `{"alpha":"subscribed"}` || busyVersion != 4+taskSubscriptionScopeRetries {
		t.Fatalf("after the next startup: ledger rows=%d busy=%q version %d", ledger, busyOverrides, busyVersion)
	}

	// A second run of the hook finds nothing to change.
	before := map[string]string{}
	for _, userID := range []string{moved, cleared, busy} {
		before[userID], _ = read(userID)
	}
	if err := st.migrateTaskSubscriptionScopes(base); err != nil {
		t.Fatalf("replay: %v", err)
	}
	for userID, text := range before {
		if after, _ := read(userID); after != text {
			t.Fatalf("replay changed %s from %q to %q", userID, text, after)
		}
	}
}
