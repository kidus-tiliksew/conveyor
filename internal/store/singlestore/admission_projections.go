package singlestore

// DEC-39; component-persistence. These projections follow PostgreSQL on
// populated workspaces as well as the empty startup case.
import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func (s *Store) SetTaskAssigneeCommand(ctx context.Context, lease taskops.TaskLease, id, assigneeUserID, assigneeCompanionID string) (core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "SetTaskAssigneeCommand")
	if !lease.ValidForCommand(id, taskops.SetAssigneeCommand) {
		return core.Task{}, fmt.Errorf("task assignment requires a valid taskops lease")
	}
	target, err := store.NormalizeAssigneeTarget(assigneeUserID, assigneeCompanionID)
	if err != nil {
		return core.Task{}, err
	}
	changed := false
	companionName := ""
	err = s.taskTx(ctx, id, func(tx *sql.Tx) error {
		// Lock order (component-persistence invariants 7 and 8): the
		// task-operation lock that taskTx takes, the task row, the Companion
		// workspace row, then the target connection row. A member's claim
		// takes the task-operation lock and the task row first. A Companion
		// claim takes the task-operation lock before the Companion workspace
		// row and rechecks the task row after its owner locks. A revoke or a
		// loss of claim_work takes the task-operation locks and then the rows
		// of its matching tasks before the Companion workspace row and the
		// connection row, and rechecks the matching set under them. So no
		// two of these wait in opposite orders, and a revoke that commits
		// first refuses the assignment.
		t, err := lockedTaskRow(ctx, tx, id)
		if err != nil {
			return err
		}
		switch {
		case target.IsCompanion():
			if _, err := lockCompanionWorkspaceTx(ctx, tx, documentWorkspace(ctx)); err != nil {
				return err
			}
			record, err := lockedCompanionRecordTx(ctx, tx, documentWorkspace(ctx), target.CompanionID)
			found := err == nil
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if err := store.CompanionAssigneeRefusal(record.CompanionConnection, found, documentWorkspace(ctx), target.CompanionID); err != nil {
				return err
			}
			// The event keeps the name the locked row holds now.
			companionName = record.Name
		case target != nil:
			var active bool
			var role core.WorkspaceRole
			err := documentRow(ctx, tx, `SELECT u.status='active',b.role FROM workspace_role_bindings b JOIN users u ON u.id=b.user_id`+liveWorkspaceJoin+`WHERE b.workspace_id=? AND b.user_id=?`, documentWorkspace(ctx), target.UserID).Scan(&active, &role)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && !active) {
				return fmt.Errorf("assignee %s is not an active member of workspace %s: %w", target.UserID, documentWorkspace(ctx), store.ErrAssigneeNotMember)
			}
			if err != nil {
				return err
			}
			if !core.RoleAllows(role, core.CapabilityClaimWork) {
				return fmt.Errorf("assignee %s role %s lacks %s capability in workspace %s: %w", target.UserID, role, core.CapabilityClaimWork, documentWorkspace(ctx), store.ErrAssigneeLacksCapability)
			}
		}
		if t.Assignee.SameIdentity(target) {
			return nil
		}
		values := map[string]any{"assignee_user_id": nil, "assignee_companion_id": nil}
		if target.IsCompanion() {
			values["assignee_companion_id"] = target.CompanionID
		} else if target != nil {
			values["assignee_user_id"] = target.UserID
		}
		if err := taskWrite(ctx, tx, id, values); err != nil {
			return err
		}
		kind, payload := store.AssignmentEventPayload(target, companionName)
		if err := taskEvent(ctx, tx, core.Event{TaskID: id, Kind: kind, Payload: core.JSONPayload(payload)}); err != nil {
			return err
		}
		changed = true
		return nil
	})
	if err != nil {
		return core.Task{}, err
	}
	// The committed assignment is kept apart from the response read: a
	// concurrent clear or reassignment can land before the read, and the
	// read itself can fail. The command plane subscribes the committed
	// assignee either way (component-operator-notifications invariant 17;
	// req-operator-notifications AC-5.3).
	committed := core.Task{ID: id, Workspace: documentWorkspace(ctx), Assignee: target.Clone()}
	if committed.Assignee.IsCompanion() {
		committed.Assignee.Name = companionName
	}
	if changed {
		taskops.NoteCommittedAssignment(ctx, committed)
	} else {
		taskops.NoteUnchangedAssignment(ctx)
	}
	task, err := s.GetTask(ctx, id)
	if err != nil && changed {
		return core.Task{}, &taskops.CommittedAssignmentError{Task: committed, Err: err}
	}
	return task, err
}

func (s *Store) AttachSubmissionGovernance(ctx context.Context, taskID, repository string, changedPaths []string, attribution store.SubmissionGovernanceAttribution) (core.SubmissionGovernanceResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AttachSubmissionGovernance")
	var result core.SubmissionGovernanceResult
	err := s.taskTx(ctx, taskID, func(tx *sql.Tx) error {
		if err := lockDocumentCorpusTx(ctx, tx, documentWorkspace(ctx)); err != nil {
			return err
		}
		t, err := getTaskRow(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if core.TaskTerminal(t.State) {
			return store.ErrTaskTerminal
		}
		events, err := documentTaskEvents(ctx, tx, taskID)
		if err != nil {
			return err
		}
		_, active := store.ActiveTaskContextReferences(events)
		rows, err := documentRows(ctx, tx, `SELECT d.id,d.title,d.category,v.version,v.content,v.governs FROM system_designs d JOIN system_design_versions v ON v.workspace_id=d.workspace_id AND v.document_id=d.id AND v.version=d.current_version WHERE d.workspace_id=? AND d.archived_at IS NULL ORDER BY d.id`, documentWorkspace(ctx))
		if err != nil {
			return err
		}
		designs := []core.GovernanceDesignContext{}
		for rows.Next() {
			var d core.GovernanceDesignContext
			var governs []byte
			if err = rows.Scan(&d.ID, &d.Title, &d.Category, &d.Version, &d.Content, &governs); err != nil {
				rows.Close()
				return err
			}
			if err = json.Unmarshal(governs, &d.Governs); err != nil {
				rows.Close()
				return err
			}
			designs = append(designs, d)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		planned, plannedEvents, err := store.PlanSubmissionGovernance(core.ResolveGovernedDesigns(designs, repository, changedPaths), active, attribution)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		for _, event := range plannedEvents {
			event.TaskID = taskID
			event.At = now
			if err = taskEvent(ctx, tx, event); err != nil {
				return err
			}
		}
		result = planned
		return nil
	})
	if err != nil {
		return core.SubmissionGovernanceResult{}, fmt.Errorf("attach submission governance: %w", err)
	}
	return result, nil
}

func (s *Store) ListCallerAttentionTaskPage(ctx context.Context, q store.CallerAttentionQuery) (store.TaskPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListCallerAttentionTaskPage")
	if err := q.Validate(); err != nil {
		return store.TaskPage{}, err
	}
	filtered, err := s.ListTasksFiltered(ctx, store.TaskFilter{Assignee: q.UserID})
	if err != nil {
		return store.TaskPage{}, err
	}
	// The caller's own member arm only: the filter also matches a
	// connection ID, and a person's attention never holds a connection's
	// assignment, the caller's own connections included.
	tasks := filtered[:0]
	for _, t := range filtered {
		if t.Assignee != nil && t.Assignee.UserID == q.UserID {
			tasks = append(tasks, t)
		}
	}
	items, err := s.ListPendingProposals(ctx)
	if err != nil {
		return store.TaskPage{}, err
	}
	origins, pending := map[string]bool{}, map[string]bool{}
	for _, p := range items {
		if p.OriginType == "task" {
			origins[p.OriginID] = true
			if p.Tier == "task_context" {
				pending[p.OriginID] = true
			}
		}
	}
	ids := []string{}
	for _, t := range tasks {
		ids = append(ids, t.ID)
	}
	if len(ids) == 0 {
		return store.TaskPage{Tasks: []core.Task{}}, nil
	}
	candidates := []core.Task{}
	for _, t := range tasks {
		if core.TaskTerminal(t.State) {
			continue
		}
		var parent bool
		if err = documentRow(ctx, s.db, `SELECT EXISTS(SELECT 1 FROM tasks WHERE workspace_id=? AND parent_task_id=?)`, documentWorkspace(ctx), t.ID).Scan(&parent); err != nil {
			return store.TaskPage{}, err
		}
		if parent {
			continue
		}
		candidates = append(candidates, t)
	}
	projected, err := store.ReadNextActions(ctx, s, candidates, store.NextActionOptions{})
	if err != nil {
		return store.TaskPage{}, err
	}
	matches := []core.Task{}
	for _, t := range candidates {
		if store.TaskNeedsAttention(projected[t.ID]) {
			matches = append(matches, t)
		}
	}
	page := store.TaskPage{Tasks: []core.Task{}, Total: len(matches)}
	if q.Offset < len(matches) {
		end := min(len(matches), q.Offset+q.Limit)
		page.Tasks = matches[q.Offset:end]
	}
	return page, nil
}

// ListCheckpointContextCandidates reads each task's latest order from the view
// the next action selects from: under a record-mode risk policy, a risk order
// is skipped while another order of the task is queued or claimed, so it never
// hides a checkpoint (component-next-action, The statement). The candidate order w
// is queued, so when w is not a risk order it is that other open order.
func (s *Store) ListCheckpointContextCandidates(ctx context.Context, requirementID string) ([]store.CheckpointContextCandidate, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListCheckpointContextCandidates")
	rows, err := documentRows(ctx, s.db, `SELECT t.id,t.title,t.state FROM tasks t JOIN work_orders w ON w.workspace_id=t.workspace_id AND w.task_id=t.id WHERE t.workspace_id=? AND t.state NOT IN ('merged','closed') AND w.state='queued' AND w.last_attempt_outcome='released' AND w.last_failure_message='operator checkpoint reached' AND NOT (w.stage='risk' AND COALESCE(JSON_EXTRACT_STRING(t.setup_contract,'risk','mode'),'')='record' AND EXISTS(SELECT 1 FROM work_orders other WHERE other.workspace_id=w.workspace_id AND other.task_id=w.task_id AND other.stage<>'risk' AND other.state IN ('queued','claimed'))) AND NOT EXISTS(SELECT 1 FROM work_orders newer WHERE newer.workspace_id=w.workspace_id AND newer.task_id=w.task_id AND (newer.created_at>w.created_at OR (newer.created_at=w.created_at AND newer.id>w.id)) AND NOT (newer.stage='risk' AND w.stage<>'risk' AND COALESCE(JSON_EXTRACT_STRING(t.setup_contract,'risk','mode'),'')='record')) ORDER BY t.id`, documentWorkspace(ctx))
	if err != nil {
		return nil, err
	}
	out := []store.CheckpointContextCandidate{}
	for rows.Next() {
		var c store.CheckpointContextCandidate
		if err = rows.Scan(&c.ID, &c.Title, &c.State); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	result := []store.CheckpointContextCandidate{}
	for _, c := range out {
		events, err := documentTaskEvents(ctx, s.db, c.ID)
		if err != nil {
			return nil, err
		}
		requirements, _ := store.ActiveTaskContextReferences(events)
		if !requirements[requirementID] {
			result = append(result, c)
		}
	}
	return result, nil
}

func (s *Store) ReconcileBlueprintClosures(ctx context.Context) (int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReconcileBlueprintClosures")
	rows, err := documentRows(ctx, s.db, `SELECT p.id FROM tasks p WHERE p.workspace_id=? AND p.state='queued' AND EXISTS(SELECT 1 FROM tasks c WHERE c.workspace_id=p.workspace_id AND c.parent_task_id=p.id) AND NOT EXISTS(SELECT 1 FROM tasks c WHERE c.workspace_id=p.workspace_id AND c.parent_task_id=p.id AND c.state NOT IN ('merged','closed')) ORDER BY p.created_at,p.id`, documentWorkspace(ctx))
	if err != nil {
		return 0, err
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		closed := false
		err = s.withTx(ctx, func(tx *sql.Tx) error { var e error; closed, e = s.closeBlueprintParentTx(ctx, tx, id); return e })
		if err != nil {
			return n, err
		}
		if closed {
			n++
			store.ReportDriftRepair(ctx, store.DriftBlueprintParentOpen.For(id))
		}
	}
	return n, nil
}

func (s *Store) ReconcileQueuedTasks(ctx context.Context) (int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReconcileQueuedTasks")
	ws, err := workspace(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	// A pass without the workspace reconcile lock first finds the candidates
	// whose dispatch stream has no unfinished job. Usually none have drifted,
	// and the pass ends without taking the lock. Only the drifted candidates
	// are checked again under the lock: their state, hold, and job stream are
	// read in the original order before the enqueue (component-durable-queue
	// "Reconciliation between tasks and jobs"). A task that a pass skips
	// without the lock is skipped as if the pass had held the lock then.
	var drifted []string
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		drifted = drifted[:0]
		candidates, err := reconcileQueuedCandidatesTx(ctx, tx, ws, nil)
		if err != nil {
			return err
		}
		for _, id := range candidates {
			unfinished, err := logqueue.StreamUnfinished(logTx(ctx, tx), s.log, ws, logqueue.StreamFor(queue.DispatchTaskArgs{}.Kind(), id))
			if err != nil {
				return err
			}
			if !unfinished {
				drifted = append(drifted, id)
			}
		}
		return nil
	})
	if err != nil {
		return n, err
	}
	// Repairs are reported after the transaction commits (component-persistence,
	// Drift repair reports).
	var enqueued []string
	if len(drifted) > 0 {
		err = s.withTx(ctx, func(tx *sql.Tx) error {
			enqueued = enqueued[:0]
			if err := lockKey(ctx, tx, "queue-reconcile:"+ws); err != nil {
				return err
			}
			candidates, err := reconcileQueuedCandidatesTx(ctx, tx, ws, drifted)
			if err != nil {
				return err
			}
			for _, id := range candidates {
				unfinished, err := logqueue.StreamUnfinished(logTx(ctx, tx), s.log, ws, logqueue.StreamFor(queue.DispatchTaskArgs{}.Kind(), id))
				if err != nil {
					return err
				}
				if unfinished {
					continue
				}
				inserted, err := s.enqueueTaskTx(ctx, tx, id, ws)
				if err != nil {
					return err
				}
				if inserted {
					enqueued = append(enqueued, id)
				}
			}
			return nil
		})
		if err != nil {
			return n, err
		}
	}
	for _, id := range enqueued {
		n++
		store.ReportDriftRepair(ctx, store.DriftQueuedTaskWithoutJob.For(id))
	}
	tasks, err := s.ListTasksFiltered(ctx, store.TaskFilter{States: []core.TaskState{core.TaskRunning}})
	if err != nil {
		return n, err
	}
	sort.Slice(tasks, func(i, j int) bool {
		if tasks[i].CreatedAt.Equal(tasks[j].CreatedAt) {
			return tasks[i].ID < tasks[j].ID
		}
		return tasks[i].CreatedAt.Before(tasks[j].CreatedAt)
	})
	for _, t := range tasks {
		var job logqueue.Job
		var discarded bool
		err = s.withTx(ctx, func(tx *sql.Tx) error {
			var loadErr error
			job, discarded, loadErr = logqueue.LoadDiscarded(logTx(ctx, tx), s.log, ws, logqueue.StreamFor(queue.DispatchTaskArgs{}.Kind(), t.ID))
			return loadErr
		})
		if err != nil {
			return n, err
		}
		if discarded {
			_, err = taskops.New(s).Perform(ctx, t.ID, taskops.Command{Kind: core.TaskDispatchFailFinal, RecoveryStage: t.NextStage, ProjectStages: true, FailureMessage: "the queue discarded the dispatch job after its final attempt", Attempt: job.Attempt, MaxAttempts: job.MaxAttempts, FailureJobID: job.ID()})
			if err != nil {
				return n, err
			}
			n++
			store.ReportDriftRepair(ctx, store.DriftRunningTaskJobDiscarded.For(t.ID))
		}
	}
	return n, nil
}

// reconcileQueuedCandidatesTx lists the queued tasks reconcile may enqueue, in
// creation order: no blocking order holds them, and a queued review task does
// not wait for its head's risk order. A non-nil ids limits the list to those
// tasks. The caller reads each candidate's job stream after this hold read.
// Completing or cancelling the risk order enqueues the task in the same
// transaction, so a hold read after that commit is gone and the later job
// read finds the wake active (component-work-orders invariant 66).
func reconcileQueuedCandidatesTx(ctx context.Context, tx *sql.Tx, ws string, ids []string) ([]string, error) {
	query, args := `SELECT t.id,t.next_stage FROM tasks t WHERE t.workspace_id=? AND ((t.state='queued' AND NOT(t.parent_task_id IS NULL AND t.next_stage='implement' AND EXISTS(SELECT 1 FROM tasks c WHERE c.workspace_id=t.workspace_id AND c.parent_task_id=t.id)) AND NOT (`+blockingOrderSQL("t")+`)) OR (t.state='awaiting_human' AND t.gate_kind='plan_approval' AND (EXISTS(SELECT 1 FROM task_specs s WHERE s.workspace_id=t.workspace_id AND s.task_id=t.id AND s.version=(SELECT MAX(s2.version) FROM task_specs s2 WHERE s2.workspace_id=t.workspace_id AND s2.task_id=t.id) AND s.approved) OR (EXISTS(SELECT 1 FROM work_orders wo JOIN risk_orders ro ON ro.workspace_id=wo.workspace_id AND ro.work_order_id=wo.id JOIN task_specs s ON s.workspace_id=t.workspace_id AND s.task_id=t.id AND s.version=ro.plan_version WHERE wo.workspace_id=t.workspace_id AND wo.task_id=t.id AND wo.stage='risk' AND wo.state='completed' AND ro.plan_version>0 AND s.version=(SELECT MAX(s2.version) FROM task_specs s2 WHERE s2.workspace_id=t.workspace_id AND s2.task_id=t.id)) AND NOT EXISTS(SELECT 1 FROM work_orders wo_open JOIN risk_orders ro_open ON ro_open.workspace_id=wo_open.workspace_id AND ro_open.work_order_id=wo_open.id WHERE wo_open.workspace_id=t.workspace_id AND wo_open.task_id=t.id AND wo_open.stage='risk' AND wo_open.state IN ('queued','claimed','stale','timed_out') AND ro_open.plan_version>0)))))`, []any{ws}
	if ids != nil {
		query += ` AND t.id IN (` + strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",") + `)`
		for _, id := range ids {
			args = append(args, id)
		}
	}
	rows, err := documentRows(ctx, tx, query+` ORDER BY t.created_at,t.id`, args...)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		id        string
		nextStage core.Stage
	}
	candidates := []candidate{}
	for rows.Next() {
		var c candidate
		if err = rows.Scan(&c.id, &c.nextStage); err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(candidates))
	for _, c := range candidates {
		if c.nextStage == "" {
			taskRow, taskErr := getTaskRow(ctx, tx, c.id)
			if taskErr != nil {
				return nil, taskErr
			}
			if taskRow.State == core.TaskAwaiting && taskRow.GateKind == core.GateKindPlanApproval {
				if !taskRow.SetupContract.Risk.Enforcing() {
					continue
				}
				var latestVersion int
				var approved bool
				if err := tx.QueryRowContext(ctx, `SELECT version, approved FROM task_specs WHERE workspace_id=? AND task_id=? ORDER BY version DESC LIMIT 1`, ws, c.id).Scan(&latestVersion, &approved); err != nil {
					return nil, err
				}
				if !approved {
					ratings, ratingErr := listRiskRatings(ctx, tx, c.id)
					if ratingErr != nil {
						return nil, ratingErr
					}
					if !store.PlanAutoApproveAllowed(taskRow, latestVersion, ratings) {
						continue
					}
				}
			}
		}
		if c.nextStage == core.StageReview {
			held, err := reconcileRiskHeldTx(ctx, tx, c.id)
			if err != nil {
				return nil, err
			}
			if held {
				continue
			}
		}
		out = append(out, c.id)
	}
	return out, nil
}

// reconcileRiskHeldTx reports whether a queued review task waits for its
// head's risk order, read in the reconcile transaction: the task is loaded,
// and store.QueuedReviewRiskHold reads its recorded submission comparisons
// and risk orders only when its frozen mode is enforce. Dispatch applies the
// same hold to the same head, so reconcile repairs no task that dispatch
// would leave waiting (component-review invariant 41;
// req-risk-based-review AC-1.6, AC-5.10; component-risk-review invariant 13;
// component-durable-queue "Reconciliation between tasks and jobs").
func reconcileRiskHeldTx(ctx context.Context, tx *sql.Tx, taskID string) (bool, error) {
	task, err := getTaskRow(ctx, tx, taskID)
	if err != nil {
		return false, err
	}
	_, held, err := store.QueuedReviewRiskHold(task,
		func() ([]core.Event, error) { return submissionComparisonEventsTx(ctx, tx, taskID) },
		func() ([]core.RiskOrder, error) { return taskRiskOrdersTx(ctx, tx, taskID) })
	return held, err
}

// submissionComparisonEventsTx reads a task's recorded submission
// comparisons with the task timeline predicate and order of
// documentTaskEvents.
func submissionComparisonEventsTx(ctx context.Context, tx *sql.Tx, taskID string) ([]core.Event, error) {
	rows, err := documentRows(ctx, tx, `SELECT id,COALESCE(task_id,''),COALESCE(job_id,''),kind,actor_id,actor_role,payload_json,at FROM events_columnstore WHERE workspace_id=? AND event_shard_key=? AND task_id=event_shard_key AND kind=? ORDER BY at,id`, documentWorkspace(ctx), taskID, store.SubmissionComparisonEventKind)
	if err != nil {
		return nil, err
	}
	return scanDocumentEvents(rows)
}

// blockingOrderSQL is the SQL form of the durable reconcile hold predicate:
// the task's latest order is at its next_stage and holds it (itself, or for
// review any seat of its round, is queued, claimed, stale, or timed_out), or
// any stored same-stage non-review claim holds executor exclusivity across
// stage history. Read-time stale and timed_out projections are stored as
// queued or claimed, so the stored set covers them. A stored claim must remain
// visible until the order clock persists its expiry (component-durable-queue
// "Reconciliation between tasks and jobs"; DEC-62). A risk order never counts
// as the later order, so it releases no hold (component-work-orders
// invariant 2; DEC-135(10)).
func blockingOrderSQL(task string) string {
	return `(
  EXISTS (SELECT 1 FROM work_orders latest
    WHERE latest.workspace_id=` + task + `.workspace_id AND latest.task_id=` + task + `.id
      AND latest.stage=` + task + `.next_stage
      AND NOT EXISTS (SELECT 1 FROM work_orders later
        WHERE later.workspace_id=latest.workspace_id AND later.task_id=latest.task_id AND later.stage<>'risk'
          AND (later.created_at > latest.created_at OR (later.created_at = latest.created_at AND later.id > latest.id)))
      AND EXISTS (SELECT 1 FROM work_orders wo
        WHERE wo.workspace_id=latest.workspace_id AND wo.task_id=latest.task_id
          AND (wo.id=latest.id OR (latest.stage='review' AND wo.stage='review' AND wo.review_round=latest.review_round))
          AND wo.state IN ('queued','claimed','stale','timed_out')))
  OR EXISTS (SELECT 1 FROM work_orders claimed
    WHERE claimed.workspace_id=` + task + `.workspace_id
      AND claimed.task_id=` + task + `.id
      AND claimed.stage=` + task + `.next_stage
      AND ` + task + `.next_stage <> 'review'
      AND claimed.state='claimed')
)`
}
