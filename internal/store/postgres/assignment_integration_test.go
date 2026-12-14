package postgres

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func TestTaskAssignmentClaimEligibilityIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 0)
	legacy := "assignment-legacy-token"
	if _, err := st.BootstrapIdentity(store.WithActor(t.Context(), store.SystemActor()), config.FirstOperatorIdentity{
		OrganizationName: "Assignment Org", Email: "owner-assignment@example.test", DisplayName: "Owner",
	}, legacy); err != nil {
		t.Fatal(err)
	}
	owner, err := st.VerifyPersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), legacy)
	if err != nil {
		t.Fatal(err)
	}
	workspace := "assignment-" + core.NewTaskID()
	if seeded, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace), isolationConfig(workspace)); err != nil || !seeded {
		t.Fatalf("workspace seeded=%t err=%v", seeded, err)
	}
	if err := st.queries.UpsertRepo(store.WithActor(t.Context(), store.SystemActor()), db.UpsertRepoParams{WorkspaceID: workspace, Name: "conveyor", DefaultBase: "main"}); err != nil {
		t.Fatal(err)
	}
	member, err := st.queries.InsertIdentityUser(store.WithActor(t.Context(), store.SystemActor()), db.InsertIdentityUserParams{
		ID: "usr_assignee_" + core.NewTaskID(), Email: "assignee-" + core.NewTaskID() + "@example.test", DisplayName: "Assigned User",
	})
	if err != nil {
		t.Fatal(err)
	}
	credential := core.AuthenticatedCredential{ID: "legacy", OwnerUserID: owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}
	ctx := store.WithCredential(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace), credential)
	ctx = store.WithActor(ctx, store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorUser})
	if _, err = st.GrantWorkspaceRole(ctx, member.Email, workspace, core.WorkspaceRoleExecutor); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	task := core.Task{ID: "task-" + core.NewTaskID(), Workspace: workspace, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/assignment", State: core.TaskRunning, CreatedAt: now}
	if err = st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	inactive, err := st.queries.InsertIdentityUser(store.WithActor(t.Context(), store.SystemActor()), db.InsertIdentityUserParams{
		ID: "usr_inactive_" + core.NewTaskID(), Email: "inactive-" + core.NewTaskID() + "@example.test", DisplayName: "Inactive User",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.pool.Exec(ctx, `UPDATE users SET status='deactivated' WHERE id=$1`, inactive.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = st.pool.Exec(ctx, `INSERT INTO workspace_role_bindings(workspace_id,user_id,role) VALUES($1,$2,'contributor')`, workspace, inactive.ID); err != nil {
		t.Fatal(err)
	}
	viewer, err := st.queries.InsertIdentityUser(store.WithActor(t.Context(), store.SystemActor()), db.InsertIdentityUserParams{
		ID: "usr_viewer_" + core.NewTaskID(), Email: "viewer-" + core.NewTaskID() + "@example.test", DisplayName: "Viewer",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.GrantWorkspaceRole(ctx, viewer.Email, workspace, core.WorkspaceRoleViewer); err != nil {
		t.Fatal(err)
	}
	// Retain the backend-specific deactivated-account fixture check.
	if _, err := taskops.New(st).SetAssignee(ctx, task.ID, member.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := taskops.New(st).SetAssignee(ctx, task.ID, inactive.ID); err == nil {
		t.Fatal("inactive account accepted as assignee")
	}
	if _, err := taskops.New(st).SetAssignee(ctx, task.ID, viewer.ID); err == nil {
		t.Fatal("viewer accepted as assignee")
	}
	if err = st.CreateJob(ctx, core.Job{ID: task.ID + "-implement", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	order := core.WorkOrder{ID: task.ID + "-implement", TaskID: task.ID, JobID: task.ID + "-implement", Stage: core.StageImplement, State: core.WorkOrderQueued, Claimable: true, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}
	if err = storetest.For(st).CreateWorkOrder(ctx, order); err != nil {
		t.Fatal(err)
	}
	assigned, err := taskops.New(st).SetAssignee(ctx, task.ID, member.ID)
	if err != nil || assigned.Assignee == nil || assigned.Assignee.UserID != member.ID || assigned.Assignee.DisplayName != "Assigned User" {
		t.Fatalf("assigned=%+v err=%v", assigned.Assignee, err)
	}
	if _, err = storetest.For(st).ClaimWorkOrder(ctx, order.ID, core.WorkOrderClaim{SessionID: "owner", ClientToken: "owner", OwnerUserID: owner.ID}); err == nil || !strings.Contains(err.Error(), member.ID) {
		t.Fatalf("non-assignee claim error=%v", err)
	}
	if _, err = storetest.For(st).ClaimWorkOrder(ctx, order.ID, core.WorkOrderClaim{SessionID: "assignee", ClientToken: "assignee", OwnerUserID: member.ID}); err != nil {
		t.Fatalf("assignee claim: %v", err)
	}
	var eventActor, eventRole string
	if err = st.pool.QueryRow(ctx, `SELECT actor_id,actor_role FROM events WHERE workspace_id=$1 AND task_id=$2 AND kind='task.assignee.set'`, workspace, task.ID).Scan(&eventActor, &eventRole); err != nil {
		t.Fatal(err)
	}
	if eventActor != store.UserActorID(owner.ID) || eventRole != string(core.ActorUser) {
		t.Fatalf("assignment actor=%s/%s", eventActor, eventRole)
	}
}

func TestTaskAssignmentRejectsNonMemberIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 0)
	workspace := "assignment-member-" + core.NewTaskID()
	ctx := store.WithActor(store.WithWorkspace(t.Context(), workspace), store.Actor{ID: store.UserActorID("operator"), Role: core.ActorUser})
	if _, err := st.BootstrapWorkspaceConfig(ctx, isolationConfig(workspace)); err != nil {
		t.Fatal(err)
	}
	if err := st.queries.UpsertRepo(store.WithActor(t.Context(), store.SystemActor()), db.UpsertRepoParams{WorkspaceID: workspace, Name: "conveyor", DefaultBase: "main"}); err != nil {
		t.Fatal(err)
	}
	task := core.Task{ID: "task-" + core.NewTaskID(), Workspace: workspace, Repo: "conveyor", State: core.TaskRunning, CreatedAt: time.Now().UTC()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err := taskops.New(st).SetAssignee(ctx, task.ID, "usr-not-a-member"); err == nil || !strings.Contains(err.Error(), "not an active member") {
		t.Fatalf("non-member assignment error=%v", err)
	}
}

// TestTaskCompanionAssignmentBindingsIntegration proves the hand-kept
// bindings of migration 196 (component-persistence invariant 39;
// component-task-lifecycle invariant 26): the one-arm check and the
// workspace-scoped foreign key refuse a direct write, UpdateTaskAssignee
// writes both columns, the task reads hydrate the connection's name, the
// filters match the connection ID and unassigned needs both columns empty,
// and each set event carries exactly its arm's keys.
func TestTaskCompanionAssignmentBindingsIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 0)
	legacy := "companion-assignment-legacy-token"
	if _, err := st.BootstrapIdentity(store.WithActor(t.Context(), store.SystemActor()), config.FirstOperatorIdentity{
		OrganizationName: "Companion Assignment Org", Email: "owner-companion-assignment@example.test", DisplayName: "Owner",
	}, legacy); err != nil {
		t.Fatal(err)
	}
	owner, err := st.VerifyPersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), legacy)
	if err != nil {
		t.Fatal(err)
	}
	workspace := "companion-assignment-" + core.NewTaskID()
	if seeded, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace), isolationConfig(workspace)); err != nil || !seeded {
		t.Fatalf("workspace seeded=%t err=%v", seeded, err)
	}
	if err := st.queries.UpsertRepo(store.WithActor(t.Context(), store.SystemActor()), db.UpsertRepoParams{WorkspaceID: workspace, Name: "conveyor", DefaultBase: "main"}); err != nil {
		t.Fatal(err)
	}
	credential := core.AuthenticatedCredential{ID: "legacy", OwnerUserID: owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}
	ctx := store.WithCredential(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace), credential)
	ctx = store.WithActor(ctx, store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorUser})
	connection, err := st.CreateCompanionConnection(ctx, workspace, store.CompanionConnectionInput{Name: "Binding bot", OwnerUserID: owner.ID, Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: []string{"implement"}})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	task := core.Task{ID: "task-" + core.NewTaskID(), Workspace: workspace, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/companion-assignment", State: core.TaskRunning, CreatedAt: now}
	other := core.Task{ID: "task-" + core.NewTaskID(), Workspace: workspace, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/companion-unassigned", State: core.TaskRunning, CreatedAt: now}
	for _, created := range []core.Task{task, other} {
		if err = st.CreateTask(ctx, created); err != nil {
			t.Fatal(err)
		}
	}
	assigned, err := taskops.New(st).SetAssignee(ctx, task.ID, "", connection.ID)
	if err != nil || !assigned.Assignee.IsCompanion() || assigned.Assignee.CompanionID != connection.ID || assigned.Assignee.Name != "Binding bot" || assigned.Assignee.UserID != "" {
		t.Fatalf("assigned=%+v err=%v", assigned.Assignee, err)
	}
	var userColumn, companionColumn *string
	if err = st.pool.QueryRow(ctx, `SELECT assignee_user_id, assignee_companion_id FROM tasks WHERE workspace_id=$1 AND id=$2`, workspace, task.ID).Scan(&userColumn, &companionColumn); err != nil {
		t.Fatal(err)
	}
	if userColumn != nil || companionColumn == nil || *companionColumn != connection.ID {
		t.Fatalf("stored columns user=%v companion=%v", userColumn, companionColumn)
	}
	// The schema refuses both arms and a connection of no workspace row.
	for _, statement := range []string{
		`UPDATE tasks SET assignee_user_id='` + owner.ID + `' WHERE workspace_id=$1 AND id=$2`,
		`UPDATE tasks SET assignee_companion_id='cmp_missing' WHERE workspace_id=$1 AND id=$2`,
	} {
		if _, err = st.pool.Exec(ctx, statement, workspace, task.ID); err == nil {
			t.Fatalf("the schema accepted %q", statement)
		}
	}
	filtered, err := st.ListTasksFiltered(ctx, store.TaskFilter{Assignee: connection.ID})
	if err != nil || len(filtered) != 1 || filtered[0].ID != task.ID || filtered[0].Assignee.Name != "Binding bot" {
		t.Fatalf("connection filter=%+v err=%v", filtered, err)
	}
	unassigned, err := st.ListTasksFiltered(ctx, store.TaskFilter{Assignee: "unassigned"})
	if err != nil || len(unassigned) != 1 || unassigned[0].ID != other.ID {
		t.Fatalf("unassigned filter=%+v err=%v", unassigned, err)
	}
	page, err := st.ListTaskPage(ctx, store.TaskOperationsQuery{TaskFilter: store.TaskFilter{Assignee: connection.ID}, Limit: 10})
	if err != nil || page.Total != 1 || len(page.Tasks) != 1 || page.Tasks[0].Assignee.CompanionID != connection.ID {
		t.Fatalf("connection page=%+v err=%v", page, err)
	}
	if _, err = taskops.New(st).SetAssignee(ctx, task.ID, owner.ID); err != nil {
		t.Fatal(err)
	}
	if err = st.pool.QueryRow(ctx, `SELECT assignee_user_id, assignee_companion_id FROM tasks WHERE workspace_id=$1 AND id=$2`, workspace, task.ID).Scan(&userColumn, &companionColumn); err != nil {
		t.Fatal(err)
	}
	if userColumn == nil || *userColumn != owner.ID || companionColumn != nil {
		t.Fatalf("member reassignment columns user=%v companion=%v", userColumn, companionColumn)
	}
	rows, err := st.pool.Query(ctx, `SELECT kind, payload_json FROM events WHERE workspace_id=$1 AND task_id=$2 AND kind LIKE 'task.assignee.%' ORDER BY id`, workspace, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var payloads []map[string]any
	for rows.Next() {
		var kind string
		var raw []byte
		if err = rows.Scan(&kind, &raw); err != nil {
			t.Fatal(err)
		}
		var payload map[string]any
		if err = json.Unmarshal(raw, &payload); err != nil {
			t.Fatal(err)
		}
		if kind != "task.assignee.set" {
			t.Fatalf("a cross-kind change wrote %s", kind)
		}
		payloads = append(payloads, payload)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(payloads) != 2 || len(payloads[0]) != 2 || payloads[0]["assignee_companion_id"] != connection.ID || payloads[0]["assignee_companion_name"] != "Binding bot" ||
		len(payloads[1]) != 1 || payloads[1]["assignee_user_id"] != owner.ID {
		t.Fatalf("assignment payloads=%v", payloads)
	}
	if _, err = taskops.New(st).SetAssignee(ctx, task.ID, owner.ID, connection.ID); !errors.Is(err, store.ErrAssigneeAmbiguous) {
		t.Fatalf("both arms err=%v", err)
	}
}
