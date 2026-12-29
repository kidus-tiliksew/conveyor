package postgres

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

func TestTaskAuthoredDesignProposalDismissalReleasesReviewAcrossRestartIntegration(t *testing.T) {
	databaseURL := integrationDatabaseURL(t)
	st, err := Open(store.WithActor(t.Context(), store.SystemActor()), databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	workspace := "review-proposal-gate-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
	if _, err = st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	taskID := core.NewTaskID()
	task := core.Task{ID: taskID, Workspace: workspace, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + taskID, State: core.TaskRunning, NextStage: core.StageReview, CreatedAt: time.Now().UTC()}
	if err = st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	design, proposal, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-" + core.NewTaskID(), Title: "Review gate", Category: "Architecture"}, core.SystemDesignVersion{
		Content: "# Review gate\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/workorder/**\n```", Origin: core.SystemDesignOriginImplementation, OriginTaskID: task.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: task.ID + "-review-1", TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}
	if err = st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err = storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageReview}); err != nil {
		t.Fatal(err)
	}
	st.Close()
	st, err = Open(store.WithActor(t.Context(), store.SystemActor()), databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// A pending proposal holds no review claim, across a reopened store, and the
	// operator decides it afterward (req-260810-23b69f REQ-3; DEC-102(6)).
	if _, err = storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{SessionID: "proceeds", ClientToken: "proceeds-token", Lease: time.Minute}); err != nil {
		t.Fatalf("claim while proposal pending error=%v", err)
	}
	if _, _, err = st.DismissSystemDesignVersion(ctx, design.ID, proposal.Version); err != nil {
		t.Fatal(err)
	}
}

func TestDirectVersionDismissalClearsPendingProjectionAndKeepsHistoryIntegration(t *testing.T) {
	st, err := Open(store.WithActor(t.Context(), store.SystemActor()), integrationDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	workspace := "direct-version-dismissal-" + core.NewTaskID()
	ctx := store.WithActor(store.WithWorkspace(t.Context(), workspace), store.Actor{ID: "operator-dismiss", Role: core.ActorHuman})
	if _, err = st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	requirement, requirementVersion, err := st.CreateRequirement(ctx,
		core.Requirement{ID: "req-" + core.NewTaskID(), Title: "Dismiss pending requirement"},
		core.RequirementVersion{Content: "migrated seed", Origin: core.RequirementOriginFeatureMigration})
	if err != nil {
		t.Fatal(err)
	}
	designContent := "# Dismiss pending design\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```"
	design, designVersion, err := st.CreateSystemDesign(ctx,
		core.SystemDesign{ID: "design-" + core.NewTaskID(), Title: "Dismiss pending design", Category: "Architecture"},
		core.SystemDesignVersion{Content: designContent, Origin: core.SystemDesignOriginImplementation, OriginTaskID: core.NewTaskID()})
	if err != nil {
		t.Fatal(err)
	}
	if items, listErr := st.ListPendingProposals(ctx); listErr != nil || len(items) != 2 {
		t.Fatalf("pending before dismissal=%+v err=%v", items, listErr)
	}
	if _, _, err = st.DismissRequirementVersion(ctx, requirement.ID, requirementVersion.Version); err != nil {
		t.Fatalf("dismiss migrated seed: %v", err)
	}
	if _, _, err = st.DismissSystemDesignVersion(ctx, design.ID, designVersion.Version); err != nil {
		t.Fatal(err)
	}
	if items, listErr := st.ListPendingProposals(ctx); listErr != nil || len(items) != 0 {
		t.Fatalf("pending after dismissal=%+v err=%v", items, listErr)
	}
	if requirements, listErr := st.ListRequirements(ctx, false); listErr != nil || len(requirements) != 0 {
		t.Fatalf("live requirements after dismissal=%+v err=%v", requirements, listErr)
	}
	if requirements, listErr := st.ListRequirements(ctx, true); listErr != nil || len(requirements) != 1 || requirements[0].ID != requirement.ID || !requirements[0].Archived || requirements[0].ArchiveReason != core.ArchiveReasonOnlyProposalDismissed {
		t.Fatalf("archived requirements after dismissal=%+v err=%v", requirements, listErr)
	}
	requirementHistory, err := st.ListRequirementVersions(ctx, requirement.ID)
	if err != nil || len(requirementHistory) != 1 || !requirementHistory[0].Retired || requirementHistory[0].RetiredByVersion != 0 {
		t.Fatalf("requirement history=%+v err=%v", requirementHistory, err)
	}
	designHistory, err := st.ListSystemDesignVersions(ctx, design.ID)
	if err != nil || len(designHistory) != 1 || !designHistory[0].Dismissed {
		t.Fatalf("design history=%+v err=%v", designHistory, err)
	}
	requirementEvents, err := st.ListRequirementEvents(ctx, requirement.ID)
	if err != nil || len(requirementEvents) < 2 || requirementEvents[len(requirementEvents)-2].Kind != "requirement.version_dismissed" || requirementEvents[len(requirementEvents)-1].Kind != "requirement.archived" {
		t.Fatalf("requirement events=%+v err=%v", requirementEvents, err)
	}
	designEvents, err := st.ListSystemDesignEvents(ctx, design.ID)
	if err != nil || len(designEvents) < 2 || designEvents[len(designEvents)-2].Kind != "system_design.version_dismissed" || designEvents[len(designEvents)-1].Kind != "system_design.archived" {
		t.Fatalf("design events=%+v err=%v", designEvents, err)
	}
	reproposed, err := st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{
		DocumentID: design.ID, Content: designContent, Origin: designVersion.Origin, OriginTaskID: designVersion.OriginTaskID,
	})
	if err != nil || reproposed.Version != 2 || reproposed.Deduplicated {
		t.Fatalf("design reproposal=%+v err=%v", reproposed, err)
	}
	if items, listErr := st.ListPendingProposals(ctx); listErr != nil || len(items) != 1 || items[0].ID != design.ID || items[0].Version != 2 {
		t.Fatalf("pending after the reopening=%+v err=%v", items, listErr)
	}
}

func TestPendingProposalsProjectionIntegration(t *testing.T) {
	st, err := Open(store.WithActor(t.Context(), store.SystemActor()), integrationDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	workspace := "pending-proposals-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
	if _, err = st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	taskID := core.NewTaskID()
	if err = st.CreateTask(ctx, core.Task{ID: taskID, Workspace: workspace, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + taskID, State: core.TaskRunning, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	session, err := st.CreatePlanningSession(ctx, core.PlanningSession{ID: "session-" + core.NewTaskID(), Title: "Pending proposal provenance"})
	if err != nil {
		t.Fatal(err)
	}
	design, designVersion, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-pending", Title: "Pending design", Category: "Architecture"}, core.SystemDesignVersion{
		Content: "# Pending\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginImplementation, OriginTaskID: taskID,
	})
	if err != nil {
		t.Fatal(err)
	}
	requirement, requirementVersion, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-pending", Title: "Pending requirement"}, core.RequirementVersion{
		Content: "# Pending", Origin: core.RequirementOriginChat, OriginSessionID: session.ID,
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Surface pending authority."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	newerRequirementVersion, err := st.ProposeRequirementVersion(ctx, core.RequirementVersion{
		RequirementID: requirement.ID, Content: "# Pending newer", Origin: core.RequirementOriginChat, OriginSessionID: session.ID,
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Surface pending authority promptly."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	decision, err := st.ProposeDecision(ctx, core.Decision{Statement: "Pending decision", Context: "Projection", AlternativesRejected: "Hidden proposal", Origin: core.DecisionOriginImplementation, OriginTaskID: taskID})
	if err != nil {
		t.Fatal(err)
	}
	items, err := st.ListPendingProposals(ctx)
	if err != nil || len(items) != 4 {
		t.Fatalf("items=%+v err=%v", items, err)
	}
	seen := map[string]bool{}
	for _, item := range items {
		seen[item.Tier] = true
		if item.ID == "" || item.Title == "" || item.ProposedAt.IsZero() {
			t.Fatalf("incomplete item=%+v", item)
		}
	}
	if items[0].OriginID == "" && items[1].OriginID == "" && items[2].OriginID == "" {
		t.Fatalf("origin provenance missing: %+v", items)
	}
	if !seen["system_design"] || !seen["requirement"] || !seen["decision"] {
		t.Fatalf("tiers=%v", seen)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, designVersion.Version); err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, requirementVersion.Version); err != nil {
		t.Fatal(err)
	}
	items, err = st.ListPendingProposals(ctx)
	newerVisible := false
	for _, item := range items {
		newerVisible = newerVisible || (item.Tier == "requirement" && item.Version == newerRequirementVersion.Version)
	}
	if err != nil || len(items) != 2 || !newerVisible {
		t.Fatalf("newer pending requirement lost after older confirmation: items=%+v err=%v", items, err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, newerRequirementVersion.Version); err != nil {
		t.Fatal(err)
	}
	if _, err = st.DismissDecision(store.WithActor(ctx, store.Actor{ID: "operator", Role: "operator"}), decision.ID); err != nil {
		t.Fatal(err)
	}
	items, err = st.ListPendingProposals(ctx)
	if err != nil || len(items) != 0 {
		t.Fatalf("resolved items=%+v err=%v", items, err)
	}
}

func TestTerminalTaskContextProposalsStayOutOfPendingProjectionIntegration(t *testing.T) {
	st, err := Open(store.WithActor(t.Context(), store.SystemActor()), integrationDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	workspace := "terminal-pending-context-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
	if _, err = st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	requirement, version, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-" + core.NewTaskID(), Title: "Pending context"}, core.RequirementVersion{
		Content: "# Pending context", Origin: core.RequirementOriginOperator,
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Only decidable context needs attention."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, version.Version); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	states := map[string]core.TaskState{
		"open": core.TaskRunning, "merged": core.TaskMerged, "closed": core.TaskClosed,
	}
	taskIDs := map[string]string{}
	for label, finalState := range states {
		taskID := label + "-context-" + core.NewTaskID()
		taskIDs[label] = taskID
		if err = st.CreateTask(ctx, core.Task{ID: taskID, Workspace: workspace, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + taskID, State: core.TaskRunning, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if _, suppressed, proposeErr := st.ProposeTaskContext(ctx, core.TaskContextProposalInput{
			TaskID: taskID, TargetKind: core.TaskContextProposalRequirement, TargetID: requirement.ID,
			Source: core.TaskContextProposalTriage, Justification: "Pending projection regression.",
		}); proposeErr != nil || suppressed {
			t.Fatalf("propose %s suppressed=%t err=%v", label, suppressed, proposeErr)
		}
		jobID := taskID + "-implement"
		if err = st.CreateJob(ctx, core.Job{ID: jobID, TaskID: taskID, Stage: core.StageImplement, State: core.JobPending, StartedAt: now}); err != nil {
			t.Fatal(err)
		}
		if _, err = st.pool.Exec(ctx, `INSERT INTO work_orders
			(id,workspace_id,task_id,job_id,stage,state,queue_entered_at,queue_deadline,created_at,updated_at)
			VALUES ($1,$2,$3,$4,'implement','submitted',$5,$6,$5,$5)`, jobID, workspace, taskID, jobID, now, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if finalState != core.TaskRunning {
			// Simulate a pre-108 stranded row by bypassing the command-plane cleanup.
			if _, err = st.pool.Exec(ctx, `UPDATE tasks SET state=$1 WHERE workspace_id=$2 AND id=$3`, finalState, workspace, taskID); err != nil {
				t.Fatal(err)
			}
		}
	}

	projection, err := st.PendingProposalsProjection(ctx)
	if err != nil || len(projection.Items) != 1 || projection.Items[0].OriginID != taskIDs["open"] {
		t.Fatalf("projection=%+v err=%v", projection, err)
	}
	for _, label := range []string{"merged", "closed"} {
		if _, transitionErr := st.ConfirmTaskContextProposal(ctx, taskIDs[label], core.TaskContextProposalRequirement, requirement.ID); !errors.Is(transitionErr, store.ErrTaskTerminal) {
			t.Fatalf("%s terminal decision err=%v", label, transitionErr)
		}
	}
}

func TestTaskContextTerminalCleanupMigrationIntegration(t *testing.T) {
	databaseURL := integrationDatabaseURL(t)
	admin, err := pgxpool.New(t.Context(), databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schema := "migration_v107_" + strings.ReplaceAll(core.NewTaskID(), "-", "_")
	if _, err = admin.Exec(t.Context(), "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	poolConfig, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	poolConfig.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(t.Context(), poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err = migrateControlPlaneToVersion(store.WithActor(t.Context(), store.SystemActor()), pool, 107); err != nil {
		t.Fatal(err)
	}
	addRequirementParentColumns(t, pool)
	st := newStore(pool)
	workspace := "migration-context-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
	if _, err = st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	targets := make([]core.Requirement, 3)
	for index := range targets {
		var version core.RequirementVersion
		targets[index], version, err = st.CreateRequirement(ctx, core.Requirement{ID: "req-migration-" + core.NewTaskID(), Title: fmt.Sprintf("Migration context %d", index+1)}, core.RequirementVersion{
			Content: "# Migration context", Origin: core.RequirementOriginOperator,
			Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Preserve decided context."}},
		})
		if err != nil {
			t.Fatal(err)
		}
		// Seed confirmed v107 history directly. Current confirmation also
		// writes dismissal notes, whose column does not exist until v124.
		if _, err = pool.Exec(ctx, `UPDATE requirement_versions SET confirmed=true,confirmed_by='operator',confirmed_at=now() WHERE workspace_id=$1 AND requirement_id=$2 AND version=$3`, workspace, targets[index].ID, version.Version); err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, `UPDATE requirements SET current_version=$3 WHERE workspace_id=$1 AND id=$2`, workspace, targets[index].ID, version.Version); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	taskIDs := map[string]string{}
	// Seed v107 proposal history directly: current writers require archive
	// metadata introduced after this fixture's deliberately old schema.
	seedProposal := func(taskID, targetID string, state core.TaskContextProposalState) {
		t.Helper()
		err := st.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
			payload := core.JSONPayload(map[string]any{"target_kind": "requirement", "target_id": targetID, "source": "triage", "justification": "Migration fixture."})
			created, err := insertEventWithID(ctx, q, core.Event{TaskID: taskID, Kind: "task.context_proposed", Payload: payload})
			if err != nil {
				return err
			}
			var decision *int64
			actor := ""
			if state != core.TaskContextProposalProposed {
				eventID, err := insertEventWithID(ctx, q, core.Event{TaskID: taskID, Kind: "task.context_proposal_" + string(state), Payload: payload})
				if err != nil {
					return err
				}
				decision = &eventID
				actor = "operator"
				if state == core.TaskContextProposalConfirmed {
					if err = insertEvent(ctx, q, core.Event{TaskID: taskID, Kind: store.TaskContextRequirementAdded, Payload: core.JSONPayload(map[string]any{"id": targetID})}); err != nil {
						return err
					}
				}
			}
			_, err = tx.Exec(ctx, `INSERT INTO task_context_proposals (workspace_id,task_id,target_kind,target_id,target_title,state,source,justification,created_by_event_id,decision_event_id,proposed_by,decided_by) VALUES ($1,$2,'requirement',$3,'Migration context',$4,'triage','Migration fixture.',$5,$6,'operator',$7)`, workspace, taskID, targetID, state, created, decision, actor)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// CreateTask writes the plan state migration 161 adds, which replays over
	// the column (component-plan-state invariant 8).
	if _, err = pool.Exec(ctx, `ALTER TABLE tasks ADD COLUMN IF NOT EXISTS plan_state text NOT NULL DEFAULT 'needed', ADD COLUMN IF NOT EXISTS crate_id text`); err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"open", "merged", "closed"} {
		taskID := label + "-migration-" + core.NewTaskID()
		taskIDs[label] = taskID
		if err = st.CreateTask(ctx, core.Task{ID: taskID, Workspace: workspace, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + taskID, State: core.TaskRunning, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
		seedProposal(taskID, targets[0].ID, core.TaskContextProposalProposed)
	}
	seedProposal(taskIDs["merged"], targets[1].ID, core.TaskContextProposalConfirmed)
	seedProposal(taskIDs["closed"], targets[2].ID, core.TaskContextProposalDismissed)
	for label, state := range map[string]core.TaskState{"merged": core.TaskMerged, "closed": core.TaskClosed} {
		if _, err = pool.Exec(ctx, `UPDATE tasks SET state=$1 WHERE workspace_id=$2 AND id=$3`, state, workspace, taskIDs[label]); err != nil {
			t.Fatal(err)
		}
	}
	if err = migrateControlPlane(store.WithActor(t.Context(), store.SystemActor()), pool); err != nil {
		t.Fatal(err)
	}
	var head int
	if err = pool.QueryRow(ctx, `SELECT max(version) FROM conveyor_schema_migrations`).Scan(&head); err != nil || head != embeddedMigrationHead(t) {
		t.Fatalf("migration head=%d err=%v", head, err)
	}
	for label, want := range map[string]map[core.TaskContextProposalState]int{
		"open":   {core.TaskContextProposalProposed: 1},
		"merged": {core.TaskContextProposalProposed: 0, core.TaskContextProposalConfirmed: 1},
		"closed": {core.TaskContextProposalProposed: 0, core.TaskContextProposalDismissed: 1},
	} {
		for state, wantCount := range want {
			items, listErr := st.ListTaskContextProposals(ctx, taskIDs[label], state)
			if listErr != nil || len(items) != wantCount {
				t.Fatalf("%s state=%s items=%+v err=%v", label, state, items, listErr)
			}
		}
	}
}

func TestPendingProposalsProjectionKeepsTwoStatementsAtProductionCardinalityIntegration(t *testing.T) {
	databaseURL := integrationDatabaseURL(t)
	poolConfig, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	recorder := &queryRecorder{}
	poolConfig.ConnConfig.Tracer = recorder
	pool, err := pgxpool.NewWithConfig(t.Context(), poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err = Migrate(store.WithActor(t.Context(), store.SystemActor()), pool); err != nil {
		t.Fatal(err)
	}
	st := newStore(pool)
	workspace := "pending-scale-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
	if _, err = st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}

	attention := phase61Task(workspace, "attention-"+core.NewTaskID(), core.TaskAwaiting, "")
	attention.CreatedAt = time.Now().UTC()
	if err = st.CreateTask(ctx, attention); err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-" + core.NewTaskID(), Title: "Pending scale design", Category: "Architecture"}, core.SystemDesignVersion{
		Content: "# Pending\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginImplementation, OriginTaskID: attention.ID,
	}); err != nil {
		t.Fatal(err)
	}

	assertProjection := func(label string) {
		t.Helper()
		recorder.reset()
		projection, projectionErr := st.PendingProposalsProjection(ctx)
		if projectionErr != nil {
			t.Fatal(projectionErr)
		}
		if len(projection.Items) != 1 {
			t.Fatalf("%s projection=%+v", label, projection)
		}
		queries := recorder.snapshot()
		if len(queries) != 1 {
			t.Fatalf("%s query count=%d want 1: %v", label, len(queries), queries)
		}
		if strings.Contains(queries[0], "pending_origin_tasks") || strings.Contains(queries[0], "attention_tasks") {
			t.Fatalf("%s still uses the SQL attention predicate: %s", label, queries[0])
		}
	}
	assertProjection("baseline")

	// Reproduce the diagnosed workspace cardinality without making those rows
	// attention-worthy: 198 tasks and 725 completed historical work orders.
	tasks := make([]core.Task, 0, 198)
	tasks = append(tasks, attention)
	for index := 1; index < 198; index++ {
		task := phase61Task(workspace, fmt.Sprintf("scale-task-%03d-%s", index, core.NewTaskID()), core.TaskRunning, "")
		task.CreatedAt = attention.CreatedAt.Add(time.Duration(index) * time.Millisecond)
		if err = st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		tasks = append(tasks, task)
	}
	for index := 0; index < 725; index++ {
		task := tasks[index%len(tasks)]
		jobID := fmt.Sprintf("scale-job-%03d-%s", index, core.NewTaskID())
		if err = st.CreateJob(ctx, core.Job{ID: jobID, TaskID: task.ID, Stage: core.StageImplement, State: core.JobDone, StartedAt: attention.CreatedAt}); err != nil {
			t.Fatal(err)
		}
		orderID := fmt.Sprintf("scale-order-%03d-%s", index, core.NewTaskID())
		if _, err = pool.Exec(ctx, `INSERT INTO work_orders
			(id,workspace_id,task_id,job_id,stage,state,queue_entered_at,queue_deadline,created_at,updated_at)
			VALUES ($1,$2,$3,$4,'implement','completed',$5,$6,$5,$5)`,
			orderID, workspace, task.ID, jobID, attention.CreatedAt, attention.CreatedAt.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	assertProjection("198 tasks and 725 historical work orders")
}

func TestPendingProposalsAttentionTruthTableAndWorkspaceIsolationIntegration(t *testing.T) {
	st, err := Open(store.WithActor(t.Context(), store.SystemActor()), integrationDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	workspace := "pending-truth-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
	if _, err = st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	created := time.Now().UTC()
	createTask := func(name string, state core.TaskState, parent string) core.Task {
		t.Helper()
		task := phase61Task(workspace, name+"-"+core.NewTaskID(), state, parent)
		task.CreatedAt = created
		if createErr := st.CreateTask(ctx, task); createErr != nil {
			t.Fatal(createErr)
		}
		return task
	}
	addOrder := func(task core.Task, stage core.Stage, state core.WorkOrderState, round, seat int, retrySuppressed bool) {
		t.Helper()
		jobID := "truth-job-" + core.NewTaskID()
		if createErr := st.CreateJob(ctx, core.Job{ID: jobID, TaskID: task.ID, Stage: stage, State: core.JobDone, StartedAt: created}); createErr != nil {
			t.Fatal(createErr)
		}
		if _, insertErr := st.pool.Exec(ctx, `INSERT INTO work_orders
			(id,workspace_id,task_id,job_id,stage,state,review_round,review_seat,retry_suppressed,
			 queue_entered_at,queue_deadline,created_at,updated_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$10,$10)`,
			"truth-order-"+core.NewTaskID(), workspace, task.ID, jobID, stage, state, round, seat,
			retrySuppressed, created, created.Add(time.Hour)); insertErr != nil {
			t.Fatal(insertErr)
		}
	}
	proposeFor := func(task core.Task) {
		t.Helper()
		id := "design-" + core.NewTaskID()
		if _, _, createErr := st.CreateSystemDesign(ctx, core.SystemDesign{ID: id, Title: id, Category: "Architecture"}, core.SystemDesignVersion{
			Content: "# Pending\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginImplementation, OriginTaskID: task.ID,
		}); createErr != nil {
			t.Fatal(createErr)
		}
	}

	createTask("awaiting", core.TaskAwaiting, "")
	createTask("parked", core.TaskParked, "")
	forge := createTask("forge", core.TaskRunning, "")
	if err = st.AppendEvent(ctx, core.Event{TaskID: forge.ID, Kind: "merge.failed", Payload: core.JSONPayload(map[string]any{"error": "failed"}), At: created}); err != nil {
		t.Fatal(err)
	}
	forgeResolved := createTask("forge-resolved", core.TaskRunning, "")
	for _, event := range []core.Event{
		{TaskID: forgeResolved.ID, Kind: "merge.failed", Payload: core.JSONPayload(map[string]any{"error": "failed"}), At: created},
		{TaskID: forgeResolved.ID, Kind: "merge.reconciled", At: created.Add(time.Second)},
	} {
		if err = st.AppendEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	stalled := createTask("stalled", core.TaskRunning, "")
	addOrder(stalled, core.StageImplement, core.WorkOrderQueued, 0, 0, true)
	terminalStalled := createTask("terminal-stalled", core.TaskMerged, "")
	addOrder(terminalStalled, core.StageImplement, core.WorkOrderQueued, 0, 0, true)
	blueprint := createTask("blueprint", core.TaskAwaiting, "")
	createTask("blueprint-child", core.TaskRunning, blueprint.ID)

	for _, candidate := range []struct {
		name  string
		stage core.Stage
		state core.WorkOrderState
	}{
		{"pending-implement", core.StageImplement, core.WorkOrderSubmitted},
		{"pending-review-queued", core.StageReview, core.WorkOrderQueued},
		{"pending-review-claimed", core.StageReview, core.WorkOrderClaimed},
		{"pending-review-submitted", core.StageReview, core.WorkOrderSubmitted},
	} {
		task := createTask(candidate.name, core.TaskRunning, "")
		proposeFor(task)
		addOrder(task, candidate.stage, candidate.state, 1, 1, false)
	}
	contextRequirement, contextVersion, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-context-" + core.NewTaskID(), Title: "Context attention"}, core.RequirementVersion{
		Content: "# Context attention", Origin: core.RequirementOriginOperator,
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Surface open context on its origin task."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, contextRequirement.ID, contextVersion.Version); err != nil {
		t.Fatal(err)
	}
	proposeContext := func(task core.Task) {
		t.Helper()
		if _, suppressed, proposeErr := st.ProposeTaskContext(ctx, core.TaskContextProposalInput{
			TaskID: task.ID, TargetKind: core.TaskContextProposalRequirement, TargetID: contextRequirement.ID,
			Source: core.TaskContextProposalTriage, Justification: "PostgreSQL attention projection regression.",
		}); proposeErr != nil || suppressed {
			t.Fatalf("task=%s suppressed=%t err=%v", task.ID, suppressed, proposeErr)
		}
	}
	contextAttention := createTask("context-attention", core.TaskRunning, "")
	proposeContext(contextAttention)
	terminalContext := createTask("terminal-context", core.TaskRunning, "")
	proposeContext(terminalContext)
	if _, err = st.pool.Exec(ctx, `UPDATE tasks SET state='merged' WHERE workspace_id=$1 AND id=$2`, workspace, terminalContext.ID); err != nil {
		t.Fatal(err)
	}
	reviewRecovery := createTask("review-recovery", core.TaskRunning, "")
	addOrder(reviewRecovery, core.StageReview, core.WorkOrderTimedOut, 1, 1, false)
	interrupted := createTask("interrupted", core.TaskClosed, "")
	addOrder(interrupted, core.StageReview, core.WorkOrderQueued, 1, 1, true)

	projection, err := st.PendingProposalsProjection(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(projection.Items) != 5 {
		t.Fatalf("projection=%+v want proposals=5", projection)
	}

	sibling := "pending-truth-sibling-" + core.NewTaskID()
	siblingCtx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), sibling)
	if _, err = st.BootstrapWorkspaceConfig(siblingCtx, &config.Config{Workspace: sibling, Repos: []config.Repo{{Name: "conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	siblingTask := phase61Task(sibling, "sibling-"+core.NewTaskID(), core.TaskParked, "")
	siblingTask.CreatedAt = created
	if err = st.CreateTask(siblingCtx, siblingTask); err != nil {
		t.Fatal(err)
	}
	siblingRequirement, siblingVersion, err := st.CreateRequirement(siblingCtx, core.Requirement{ID: "req-sibling-" + core.NewTaskID(), Title: "Sibling context"}, core.RequirementVersion{
		Content: "# Sibling context", Origin: core.RequirementOriginOperator,
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Keep attention workspace scoped."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(siblingCtx, siblingRequirement.ID, siblingVersion.Version); err != nil {
		t.Fatal(err)
	}
	if _, suppressed, proposeErr := st.ProposeTaskContext(siblingCtx, core.TaskContextProposalInput{
		TaskID: siblingTask.ID, TargetKind: core.TaskContextProposalRequirement, TargetID: siblingRequirement.ID,
		Source: core.TaskContextProposalTriage, Justification: "Sibling workspace context.",
	}); proposeErr != nil || suppressed {
		t.Fatalf("sibling suppressed=%t err=%v", suppressed, proposeErr)
	}
	projection, err = st.PendingProposalsProjection(ctx)
	if err != nil || len(projection.Items) != 5 {
		t.Fatalf("workspace isolation projection=%+v err=%v", projection, err)
	}
}
