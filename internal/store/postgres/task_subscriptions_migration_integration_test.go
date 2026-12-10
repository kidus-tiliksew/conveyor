package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// taskSubscriptionsMigration is the migration that adds task_subscriptions.
const taskSubscriptionsMigration = 192

// TestTaskSubscriptionsMigrationIntegration upgrades a ledger at version 191
// through migration 192 (req-operator-notifications AC-1.1, AC-1.2, AC-5.1;
// component-operator-notifications v4, Public surfaces and invariants 2, 4,
// and 16; DEC-163(1), (2), (5)):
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
//   - the table has its key, state check, and cascading foreign keys;
//   - running the migration's statements again keeps an explicit
//     unsubscribe and every other row and preference unchanged.
func TestTaskSubscriptionsMigrationIntegration(t *testing.T) {
	databaseURL := integrationDatabaseURL(t)
	admin, err := pgxpool.New(t.Context(), databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schema := "task_subscriptions_" + strings.ReplaceAll(core.NewTaskID(), "-", "_")
	if _, err = admin.Exec(t.Context(), "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
	})
	poolConfig, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	poolConfig.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(t.Context(), poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ctx := store.WithActor(t.Context(), store.SystemActor())
	if err = migrateControlPlaneToVersion(ctx, pool, taskSubscriptionsMigration-1); err != nil {
		t.Fatalf("migrate to %d: %v", taskSubscriptionsMigration-1, err)
	}
	var tables int
	if err = pool.QueryRow(ctx, `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=$1 AND table_name='task_subscriptions'`, schema).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if tables != 0 {
		t.Fatalf("version %d already has task_subscriptions", taskSubscriptionsMigration-1)
	}
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, statement, args...); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}

	workspace, foreign := "subscriptions-"+core.NewTaskID(), "subscriptions-foreign-"+core.NewTaskID()
	for _, id := range []string{workspace, foreign} {
		exec(`INSERT INTO workspaces(id, name) VALUES ($1, $1)`, id)
		exec(`INSERT INTO repos(workspace_id, name, url, default_base) VALUES ($1, 'conveyor', 'https://example.test/conveyor', 'main')`, id)
	}
	const (
		alice = "usr_subscriptions_alice"
		bob   = "usr_subscriptions_bob"
		carol = "usr_subscriptions_carol"
		dave  = "usr_subscriptions_dave"
		erin  = "usr_subscriptions_erin"
		frank = "usr_subscriptions_frank"
		gina  = "usr_subscriptions_gina"
	)
	for _, id := range []string{alice, bob, carol, dave, erin, frank, gina} {
		exec(`INSERT INTO users(id, email, display_name, status) VALUES ($1, $2, $1, 'active')`, id, id+"@example.test")
	}
	now := time.Now().UTC()
	insertTask := func(workspaceID string, state core.TaskState, assignee string) string {
		t.Helper()
		id := core.NewTaskID()
		exec(`INSERT INTO tasks
			(id,workspace_id,source,title,body,class,escalation_level,repo_name,base_branch,branch,state,created_at,mode,spec_approval,merge_approval,assignee_user_id)
			VALUES ($1,$2,'test','subscriptions','','','L2','conveyor','main',$3,$4,$5,'',true,true,NULLIF($6,''))`,
			id, workspaceID, "conveyor/task-"+id, state, now, assignee)
		return id
	}
	created := func(workspaceID, taskID, actorID, role string) {
		t.Helper()
		exec(`INSERT INTO events (workspace_id,task_id,kind,actor_id,actor_role,payload_json,at) VALUES ($1,$2,'task.created',$3,$4,'{}',$5)`,
			workspaceID, taskID, actorID, role, now)
	}
	// open: assigned to alice, created by alice and twice by bob.
	open := insertTask(workspace, core.TaskRunning, alice)
	created(workspace, open, store.UserActorID(alice), string(core.ActorHuman))
	created(workspace, open, store.UserActorID(bob), string(core.ActorHuman))
	created(workspace, open, store.UserActorID(bob), string(core.ActorHuman))
	// Terminal tasks subscribe nobody.
	merged := insertTask(workspace, core.TaskMerged, alice)
	created(workspace, merged, store.UserActorID(bob), string(core.ActorHuman))
	closed := insertTask(workspace, core.TaskClosed, bob)
	created(workspace, closed, store.UserActorID(alice), string(core.ActorHuman))
	// unassigned: no assignee, a missing user, an agent, a system actor
	// named like a user, and a user's event recorded by the system role.
	unassigned := insertTask(workspace, core.TaskQueued, "")
	created(workspace, unassigned, store.UserActorID("usr_subscriptions_missing"), string(core.ActorHuman))
	created(workspace, unassigned, store.AgentActorID("agent-one"), string(core.ActorAgent))
	created(workspace, unassigned, "system", string(core.ActorSystem))
	created(workspace, unassigned, store.UserActorID(carol), string(core.ActorSystem))
	// foreignTask: its own workspace's assignee and creator subscribe. A
	// creation event that names it under another workspace does not.
	foreignTask := insertTask(foreign, core.TaskAwaiting, bob)
	created(foreign, foreignTask, store.UserActorID(alice), string(core.ActorHuman))
	created(workspace, foreignTask, store.UserActorID(carol), string(core.ActorHuman))

	updated := time.Date(2026, 12, 9, 8, 15, 30, 123456000, time.UTC)
	savePrefs := func(userID string, version int64, scope, overrides string) {
		t.Helper()
		exec(`INSERT INTO user_notification_preferences (user_id, version, categories_json, default_task_scope, digest_cadence, digest_utc_hour, workspace_task_scopes_json, updated_at)
			VALUES ($1, $2, '{"approvals":"immediate","completions":"off","failures":"immediate","feedback":"digest","proposals":"off"}', $3, 'daily', 9, $4, $5)`,
			userID, version, scope, overrides, updated)
	}
	aliceOverrides, _ := json.Marshal(map[string]string{workspace: "assigned_to_me", foreign: "all", "assigned_to_me": "all"})
	carolOverrides, _ := json.Marshal(map[string]string{workspace: "assigned_to_me"})
	savePrefs(alice, 4, "assigned_to_me", string(aliceOverrides))
	savePrefs(bob, 2, "all", `{}`)
	savePrefs(carol, 7, "all", string(carolOverrides))
	// Stored spellings beyond compact encoding/json output (review round 1).
	erinOverrides := `{"` + workspace + `": "assigned_to_me", "beta" : "all", "esc":"assigned_to_\u006de"}`
	frankOverrides := `{"x\"y":"assigned_to_me","é":"assigned_to_me","assigned_to_me":"all","pad":"assigned_to_me ","n":1}`
	ginaOverrides := `{ "pad" : "assigned_to_me " }`
	savePrefs(erin, 3, "all", erinOverrides)
	savePrefs(frank, 5, "subscribed", frankOverrides)
	savePrefs(gina, 6, "all", ginaOverrides)

	if err = migrateControlPlane(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var version int
	if err = pool.QueryRow(ctx, `SELECT max(version) FROM conveyor_schema_migrations`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != embeddedMigrationHead(t) {
		t.Fatalf("schema version=%d, want embedded migration head %d", version, embeddedMigrationHead(t))
	}

	st := newStore(pool)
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
	checkPrefs := func(label string) {
		t.Helper()
		for userID, want := range wantPrefs {
			got, err := st.GetNotificationPreferences(ctx, userID)
			if err != nil {
				t.Fatalf("%s: read %s: %v", label, userID, err)
			}
			if got.Version != want.version || got.DefaultTaskScope != want.scope || !maps.Equal(got.WorkspaceTaskScopes, want.overrides) || got.UpdatedAt == nil || !got.UpdatedAt.Equal(updated) {
				t.Fatalf("%s: %s preferences = %+v, want version %d, scope %s, overrides %v, updated %s", label, userID, got, want.version, want.scope, want.overrides, updated)
			}
		}
		// A set with nothing to rewrite keeps its stored text exactly.
		for userID, text := range map[string]string{bob: `{}`, gina: ginaOverrides} {
			var stored string
			if err := pool.QueryRow(ctx, `SELECT workspace_task_scopes_json FROM user_notification_preferences WHERE user_id=$1`, userID).Scan(&stored); err != nil {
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
		if err := pool.QueryRow(ctx, `SELECT workspace_task_scopes_json, version, updated_at FROM user_notification_preferences WHERE user_id=$1`, frank).Scan(&frankStored, &frankVersion, &frankUpdated); err != nil {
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
	}
	checkPrefs("upgrade")

	type key struct{ workspace, task, user string }
	readRows := func(label string) map[key]string {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT workspace_id, task_id, user_id, state FROM task_subscriptions`)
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
	want := map[key]string{
		{workspace, open, alice}:      store.TaskSubscriptionSubscribed,
		{workspace, open, bob}:        store.TaskSubscriptionSubscribed,
		{foreign, foreignTask, bob}:   store.TaskSubscriptionSubscribed,
		{foreign, foreignTask, alice}: store.TaskSubscriptionSubscribed,
	}
	if got := readRows("backfill"); !maps.Equal(got, want) {
		t.Fatalf("backfill rows = %v, want %v", got, want)
	}
	listed, err := st.ListTaskSubscriptions(ctx, workspace, open)
	if err != nil {
		t.Fatal(err)
	}
	var users []string
	for _, row := range listed {
		users = append(users, row.UserID)
	}
	if !slices.Equal(users, []string{alice, bob}) {
		t.Fatalf("store list of the open task = %+v, want alice and bob", listed)
	}

	// The key, the state check, and both cascading foreign keys hold.
	var constraints []string
	rows, err := pool.Query(ctx, `SELECT contype::text || ':' || confdeltype::text FROM pg_constraint WHERE conrelid = 'task_subscriptions'::regclass ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var constraint string
		if err := rows.Scan(&constraint); err != nil {
			t.Fatal(err)
		}
		constraints = append(constraints, constraint)
	}
	rows.Close()
	if !slices.Equal(constraints, []string{"c: ", "f:c", "f:c", "p: "}) {
		t.Fatalf("task_subscriptions constraints = %q, want one check, two cascading foreign keys, and a primary key", constraints)
	}
	var primaryKey string
	if err := pool.QueryRow(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = 'task_subscriptions'::regclass AND contype = 'p'`).Scan(&primaryKey); err != nil {
		t.Fatal(err)
	}
	if primaryKey != "PRIMARY KEY (workspace_id, task_id, user_id)" {
		t.Fatalf("primary key = %q", primaryKey)
	}
	refused := func(label, code, statement string, args ...any) {
		t.Helper()
		_, err := pool.Exec(ctx, statement, args...)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != code {
			t.Fatalf("%s: err=%v, want SQLSTATE %s", label, err, code)
		}
	}
	refused("legacy state", "23514", `INSERT INTO task_subscriptions VALUES ($1, $2, $3, 'assigned_to_me', now())`, workspace, unassigned, carol)
	refused("missing user", "23503", `INSERT INTO task_subscriptions VALUES ($1, $2, 'usr_subscriptions_missing', 'subscribed', now())`, workspace, unassigned)
	refused("task of another workspace", "23503", `INSERT INTO task_subscriptions VALUES ($1, $2, $3, 'subscribed', now())`, workspace, foreignTask, carol)
	// Deleting the person deletes the person's rows.
	if _, err := st.SetTaskSubscription(ctx, workspace, unassigned, dave, store.TaskSubscriptionSubscribed, now); err != nil {
		t.Fatal(err)
	}
	exec(`DELETE FROM users WHERE id=$1`, dave)
	if _, held, err := st.GetTaskSubscription(ctx, workspace, unassigned, dave); err != nil || held {
		t.Fatalf("row of a deleted user: held=%t err=%v", held, err)
	}

	// An explicit unsubscribe survives the migration's statements running
	// again, and nothing else changes.
	if _, err := st.SetTaskSubscription(ctx, workspace, open, alice, store.TaskSubscriptionUnsubscribed, now); err != nil {
		t.Fatal(err)
	}
	want[key{workspace, open, alice}] = store.TaskSubscriptionUnsubscribed
	statements, err := migrationFiles.ReadFile("migrations/192_task_subscriptions.sql")
	if err != nil {
		t.Fatal(err)
	}
	exec(string(statements))
	if got := readRows("replay"); !maps.Equal(got, want) {
		t.Fatalf("rows after replay = %v, want %v", got, want)
	}
	checkPrefs("replay")
	if err = migrateControlPlane(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if got := readRows("reopen"); !maps.Equal(got, want) {
		t.Fatalf("rows after reopen = %v, want %v", got, want)
	}
}
