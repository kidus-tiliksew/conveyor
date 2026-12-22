package storetest

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// RunChangeNoticeConformance proves every backend raises task, job, and
// workspace change notices after the change commits, so that the change is
// readable when the notice arrives, and raises none for a refused write or a
// suppressed enqueue, with peers off and again after EnablePeers
// (component-persistence, Change notices; DEC-99(1)).
func RunChangeNoticeConformance(t *testing.T, x Fixture) {
	st, ctx, ws := x.Backend, x.Context, x.Workspace
	hub := st.Changes()
	if hub == nil {
		t.Fatal("backend has no change-notice hub")
	}
	taskID := createTask(t, st, ctx, ws, core.TaskRunning, "")
	// The refused write targets its own task, so a peer listener's
	// republished copy of an earlier notice cannot be mistaken for it.
	refusedTaskID := createTask(t, st, ctx, ws, core.TaskRunning, "")
	assertRound := func(t *testing.T, round string) {
		t.Helper()
		taskNotices := hub.SubscribeTask(ws, taskID)
		defer taskNotices.Close()
		refusedNotices := hub.SubscribeTask(ws, refusedTaskID)
		defer refusedNotices.Close()
		jobNotices := hub.Subscribe(ws, changes.Job)
		defer jobNotices.Close()

		kind := "change_notice." + round
		if err := st.AppendEvent(ctx, core.Event{TaskID: taskID, Kind: kind}); err != nil {
			t.Fatal(err)
		}
		n := awaitNotice(t, taskNotices, "task notice after AppendEvent")
		if n.Kind != changes.Task || n.Workspace != ws || n.TaskID != taskID {
			t.Fatalf("task notice=%+v", n)
		}
		events, err := st.ListEvents(ctx, taskID)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(events, func(e core.Event) bool { return e.Kind == kind }) {
			t.Fatalf("event %s not readable when its notice arrived", kind)
		}
		refused := store.WithWorkspace(context.Background(), ws)
		if err := st.AppendEvent(refused, core.Event{TaskID: refusedTaskID, Kind: kind + ".refused"}); err == nil {
			t.Fatal("actorless event write accepted")
		}
		expectQuiet(t, refusedNotices, "refused event write")

		probe := "change_notice_probe"
		key := round + "-" + core.NewTaskID()
		inserted, err := logqueue.Enqueue(ctx, st.Log(), ws, probe, key, map[string]string{"key": key}, 1, time.Now().UTC())
		if err != nil || !inserted {
			t.Fatalf("enqueue inserted=%t err=%v", inserted, err)
		}
		if n := awaitNotice(t, jobNotices, "job notice after enqueue"); n.Kind != changes.Job || n.Workspace != ws {
			t.Fatalf("job notice=%+v", n)
		}
		stream := logqueue.StreamFor(probe, key)
		head, err := st.Log().Head(ctx, ws, stream)
		if err != nil || head != eventlog.Version(1) {
			t.Fatalf("job stream head=%d err=%v when its notice arrived", head, err)
		}
		// With peers on, PostgreSQL also delivers this daemon's own
		// notification to its listener, which republishes it; let that copy
		// arrive before proving the suppressed enqueue raises nothing.
		settle(jobNotices)
		inserted, err = logqueue.Enqueue(ctx, st.Log(), ws, probe, key, map[string]string{"key": key}, 1, time.Now().UTC())
		if err != nil || inserted {
			t.Fatalf("duplicate enqueue inserted=%t err=%v", inserted, err)
		}
		expectQuiet(t, jobNotices, "suppressed enqueue")
	}
	t.Run("PeersOff", func(t *testing.T) { assertRound(t, "off") })
	t.Run("NextDeadline", func(t *testing.T) { runNextDeadline(t, x) })

	t.Run("Workspace", func(t *testing.T) {
		created := ws + "-notice"
		notices := hub.Subscribe(created, changes.Workspace)
		defer notices.Close()
		refusedCtx := store.WithWorkspace(context.Background(), created)
		if _, err := st.CreateWorkspace(refusedCtx, created, "Notice", &config.Config{Workspace: created}); err == nil {
			t.Fatal("actorless workspace creation accepted")
		}
		expectQuiet(t, notices, "refused workspace creation")
		systemCtx := store.WithActor(store.WithWorkspace(context.Background(), created), store.SystemActor())
		if _, err := st.CreateWorkspace(systemCtx, created, "Notice", &config.Config{Workspace: created}); err != nil {
			t.Fatal(err)
		}
		if n := awaitNotice(t, notices, "workspace notice after CreateWorkspace"); n.Kind != changes.Workspace || n.Workspace != created {
			t.Fatalf("workspace notice=%+v", n)
		}
		if _, err := st.GetWorkspace(systemCtx, created); err != nil {
			t.Fatalf("workspace not readable when its notice arrived: %v", err)
		}
		// A configuration update raises a workspace notice, so a monitor
		// enabled in configuration reaches the timed GitHub fallback
		// (component-persistence, Change notices).
		current, err := st.WorkspaceConfig(systemCtx)
		if err != nil {
			t.Fatal(err)
		}
		next := &config.Config{Workspace: created}
		next.Monitor.Enabled = true
		if _, err := st.UpdateWorkspaceConfig(systemCtx, current.Version, next); err != nil {
			t.Fatal(err)
		}
		if n := awaitNotice(t, notices, "workspace notice after UpdateWorkspaceConfig"); n.Kind != changes.Workspace || n.Workspace != created {
			t.Fatalf("workspace notice=%+v", n)
		}
		updated, err := st.WorkspaceConfig(systemCtx)
		if err != nil || updated.Version != current.Version+1 {
			t.Fatalf("configuration not readable when its notice arrived: version=%d err=%v", updated.Version, err)
		}
	})

	t.Run("WorkspaceActs", func(t *testing.T) { runWorkspaceActs(t, x) })

	t.Run("PeersOn", func(t *testing.T) {
		notifies := st.EnablePeers(ctx)
		if again := st.EnablePeers(ctx); again != notifies {
			t.Fatalf("EnablePeers changed its answer: %t then %t", notifies, again)
		}
		if !st.IsDurable() && notifies {
			t.Fatal("the volatile backend claims to notify peers")
		}
		t.Logf("EnablePeers notifies=%t", notifies)
		assertRound(t, "on")
	})
}

// awaitNotice waits for one notice. A committed change publishes before its
// write returns, so the bound only absorbs scheduling.
func awaitNotice(t *testing.T, s *changes.Subscription, what string) changes.Notice {
	t.Helper()
	select {
	case n := <-s.C():
		return n
	case <-time.After(2 * time.Second):
		t.Fatalf("no %s", what)
	}
	return changes.Notice{}
}

// settle drains s until it has been silent for 300ms, at most 3 seconds.
func settle(s *changes.Subscription) {
	deadline := time.After(3 * time.Second)
	for {
		select {
		case <-s.C():
		case <-time.After(300 * time.Millisecond):
			return
		case <-deadline:
			return
		}
	}
}

func expectQuiet(t *testing.T, s *changes.Subscription, what string) {
	t.Helper()
	select {
	case n := <-s.C():
		t.Fatalf("%s raised %+v", what, n)
	case <-time.After(50 * time.Millisecond):
	}
}

// workspaceAct is one proposal or membership act of runWorkspaceActs. The
// kind is written out, never read from the production list, so a kind that
// leaves the list fails its row.
type workspaceAct struct {
	name, kind string
	// prepare commits the row's setup. It returns a refused form of the act
	// and the act itself, which reports the payload members its event states.
	prepare func(t *testing.T) (refuse func() error, commit func(t *testing.T) map[string]any)
}

// runWorkspaceActs proves each proposal, confirmation, dismissal, and
// membership act commits one task-less event of its kind and wakes a
// workspace subscriber once, and that a refused act does neither (DEC-226;
// component-persistence, Change notices). Each row subscribes only after its
// setup committed. A local commit publishes before its write returns and
// replays nothing to a new subscriber, so no row waits for silence.
func runWorkspaceActs(t *testing.T, x Fixture) {
	st, ws := x.Backend, x.Workspace
	if x.WorkspaceEvents == nil {
		t.Fatal("conformance fixture must provide WorkspaceEvents for the workspace act cases")
	}
	docs := store.WithActor(x.Context, store.Actor{ID: requirementConformanceActor, Role: core.ActorHuman})
	owner, _ := bootstrapOwner(t, x)

	// Each document's title is its content's heading, so no confirmation
	// renames it, and it carries the ID, because a title is unique.
	requirementVersion := func(id, statement string) core.RequirementVersion {
		version := authorityRequirementVersion(statement)
		version.Content = strings.Replace(version.Content, "# Authority", "# Authority "+id, 1)
		version.RequirementID, version.Origin = id, core.RequirementOriginOperator
		return version
	}
	createRequirement := func(t *testing.T, id string, confirm bool) {
		t.Helper()
		_, created, err := st.CreateRequirement(docs, core.Requirement{ID: id, Title: "Authority " + id}, requirementVersion(id, "First."))
		requireOK(t, err)
		if confirm {
			_, _, err = st.ConfirmRequirementVersion(docs, id, created.Version)
			requireOK(t, err)
		}
	}
	designVersion := func(id, suffix string) core.SystemDesignVersion {
		return core.SystemDesignVersion{DocumentID: id, Content: designContent(id) + suffix, Origin: core.SystemDesignOriginOperator}
	}
	createDesign := func(t *testing.T, id string, confirm bool) {
		t.Helper()
		_, created, err := st.CreateSystemDesign(docs, core.SystemDesign{ID: id, Title: "Queue authority " + id, Category: "Component design"}, designVersion(id, ""))
		requireOK(t, err)
		if confirm {
			_, _, err = st.ConfirmSystemDesignVersion(docs, id, created.Version)
			requireOK(t, err)
		}
	}
	decision := func(id, statement string) core.Decision {
		return core.Decision{ID: id, Statement: statement, Context: "Notice fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator}
	}
	proposeDecision := func(t *testing.T, id string) {
		t.Helper()
		_, err := st.ProposeDecision(docs, decision(id, "Notice decision."))
		requireOK(t, err)
	}
	// newMember provisions an account with no assignment or invitation, bound
	// to role unless role is empty.
	newMember := func(t *testing.T, email string, role core.WorkspaceRole) core.IdentityUser {
		t.Helper()
		user, err := st.ProvisionIdentityUser(owner, email, "Notice Member")
		requireOK(t, err)
		if role != "" {
			_, err = st.GrantWorkspaceRole(owner, user.Email, ws, role)
			requireOK(t, err)
		}
		return user
	}
	requireRole := func(t *testing.T, user core.IdentityUser, want core.WorkspaceRole) {
		t.Helper()
		caller, err := st.GetCallerIdentity(owner, user.ID, ws)
		if want == "" {
			if !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("member still bound: role=%q err=%v", caller.Role, err)
			}
			return
		}
		requireOK(t, err)
		if caller.Role != want {
			t.Fatalf("role=%q want=%q", caller.Role, want)
		}
	}
	grant := func(email string, before, after core.WorkspaceRole) func(*testing.T) (func() error, func(*testing.T) map[string]any) {
		return func(t *testing.T) (func() error, func(*testing.T) map[string]any) {
			user := newMember(t, email, before)
			requireRole(t, user, before)
			return func() error {
					_, err := st.GrantWorkspaceRole(owner, user.Email, ws, "invalid-role")
					return err
				}, func(t *testing.T) map[string]any {
					_, err := st.GrantWorkspaceRole(owner, user.Email, ws, after)
					requireOK(t, err)
					requireRole(t, user, after)
					return map[string]any{"email": user.Email, "role": after, "invitation": false}
				}
		}
	}

	acts := []workspaceAct{
		{"RPropose", "requirement.version_proposed", func(t *testing.T) (func() error, func(*testing.T) map[string]any) {
			const id = "req-notice-propose"
			createRequirement(t, id, true)
			return func() error {
					_, err := st.ProposeRequirementVersion(docs, requirementVersion("req-notice-missing", "Second."))
					return err
				}, func(t *testing.T) map[string]any {
					proposed, err := st.ProposeRequirementVersion(docs, requirementVersion(id, "Second."))
					requireOK(t, err)
					return map[string]any{"requirement_id": id, "version": proposed.Version}
				}
		}},
		{"RConfirm", "requirement.version_confirmed", func(t *testing.T) (func() error, func(*testing.T) map[string]any) {
			const id = "req-notice-confirm"
			createRequirement(t, id, false)
			return func() error { _, _, err := st.ConfirmRequirementVersion(docs, id, 99); return err }, func(t *testing.T) map[string]any {
				_, _, err := st.ConfirmRequirementVersion(docs, id, 1)
				requireOK(t, err)
				return map[string]any{"requirement_id": id, "version": 1}
			}
		}},
		{"RDismiss", "requirement.version_dismissed", func(t *testing.T) (func() error, func(*testing.T) map[string]any) {
			const id = "req-notice-dismiss"
			createRequirement(t, id, true)
			_, err := st.ProposeRequirementVersion(docs, requirementVersion(id, "Second."))
			requireOK(t, err)
			return func() error { _, _, err := st.DismissRequirementVersion(docs, id, 99); return err }, func(t *testing.T) map[string]any {
				document, _, err := st.DismissRequirementVersion(docs, id, 2)
				requireOK(t, err)
				if document.Archived || document.CurrentVersion != 1 {
					t.Fatalf("dismissed revision changed the document: archived=%t current=%d", document.Archived, document.CurrentVersion)
				}
				return map[string]any{"requirement_id": id, "version": 2}
			}
		}},
		{"SPropose", "system_design.version_proposed", func(t *testing.T) (func() error, func(*testing.T) map[string]any) {
			const id = "component-notice-propose"
			createDesign(t, id, true)
			return func() error {
					_, err := st.ProposeSystemDesignVersion(docs, designVersion("component-notice-missing", "\n\nRevised."))
					return err
				}, func(t *testing.T) map[string]any {
					proposed, err := st.ProposeSystemDesignVersion(docs, designVersion(id, "\n\nRevised."))
					requireOK(t, err)
					return map[string]any{"document_id": id, "version": proposed.Version}
				}
		}},
		{"SConfirm", "system_design.version_confirmed", func(t *testing.T) (func() error, func(*testing.T) map[string]any) {
			const id = "component-notice-confirm"
			createDesign(t, id, false)
			return func() error { _, _, err := st.ConfirmSystemDesignVersion(docs, id, 99); return err }, func(t *testing.T) map[string]any {
				_, _, err := st.ConfirmSystemDesignVersion(docs, id, 1)
				requireOK(t, err)
				return map[string]any{"document_id": id, "version": 1}
			}
		}},
		{"SDismiss", "system_design.version_dismissed", func(t *testing.T) (func() error, func(*testing.T) map[string]any) {
			const id = "component-notice-dismiss"
			createDesign(t, id, true)
			_, err := st.ProposeSystemDesignVersion(docs, designVersion(id, "\n\nRevised."))
			requireOK(t, err)
			return func() error { _, _, err := st.DismissSystemDesignVersion(docs, id, 99); return err }, func(t *testing.T) map[string]any {
				document, _, err := st.DismissSystemDesignVersion(docs, id, 2)
				requireOK(t, err)
				if document.Archived || document.CurrentVersion != 1 {
					t.Fatalf("dismissed revision changed the document: archived=%t current=%d", document.Archived, document.CurrentVersion)
				}
				return map[string]any{"document_id": id, "version": 2}
			}
		}},
		{"DPropose", "decision.proposed", func(*testing.T) (func() error, func(*testing.T) map[string]any) {
			const id = "DEC-9001"
			return func() error { _, err := st.ProposeDecision(docs, decision(id, " ")); return err }, func(t *testing.T) map[string]any {
				proposeDecision(t, id)
				return map[string]any{"decision_id": id}
			}
		}},
		{"DConfirm", "decision.confirmed", func(t *testing.T) (func() error, func(*testing.T) map[string]any) {
			const id = "DEC-9002"
			proposeDecision(t, id)
			return func() error { _, err := st.ConfirmDecision(docs, "DEC-9999"); return err }, func(t *testing.T) map[string]any {
				_, err := st.ConfirmDecision(docs, id)
				requireOK(t, err)
				return map[string]any{"decision_id": id}
			}
		}},
		{"DDismiss", "decision.dismissed", func(t *testing.T) (func() error, func(*testing.T) map[string]any) {
			const id = "DEC-9003"
			proposeDecision(t, id)
			return func() error { _, err := st.DismissDecision(docs, "DEC-9999"); return err }, func(t *testing.T) map[string]any {
				_, err := st.DismissDecision(docs, id)
				requireOK(t, err)
				return map[string]any{"decision_id": id}
			}
		}},
		{"Grant", "workspace.membership_granted", grant("notice-grant@example.test", "", core.WorkspaceRoleViewer)},
		// A role change writes the same kind as a first grant.
		{"Change", "workspace.membership_granted", grant("notice-change@example.test", core.WorkspaceRoleViewer, core.WorkspaceRoleExecutor)},
		{"Revoke", "workspace.membership_revoked", func(t *testing.T) (func() error, func(*testing.T) map[string]any) {
			user := newMember(t, "notice-revoke@example.test", core.WorkspaceRoleViewer)
			requireRole(t, user, core.WorkspaceRoleViewer)
			return func() error { return st.RevokeWorkspaceRole(owner, "missing-user", ws) }, func(t *testing.T) map[string]any {
				requireOK(t, st.RevokeWorkspaceRole(owner, user.ID, ws))
				requireRole(t, user, "")
				return map[string]any{"user_id": user.ID}
			}
		}},
	}
	for _, act := range acts {
		t.Run(act.name, func(t *testing.T) {
			ledger := func() []core.Event {
				t.Helper()
				events, err := x.WorkspaceEvents(x.Context, "")
				requireOK(t, err)
				return events
			}
			refuse, commit := act.prepare(t)
			notices := st.Changes().Subscribe(ws, changes.Workspace)
			defer notices.Close()

			before := ledger()
			if err := refuse(); err == nil {
				t.Fatal("refused act was accepted")
			}
			if added := addedEvents(before, ledger()); len(added) != 0 {
				t.Fatalf("refused act wrote %s", eventKinds(added))
			}
			expectNoneQueued(t, notices, "refused act")

			want := commit(t)
			if n := awaitNotice(t, notices, "workspace notice after "+act.kind); n.Kind != changes.Workspace || n.Workspace != ws || n.TaskID != "" {
				t.Fatalf("workspace notice=%+v", n)
			}
			added := addedEvents(before, ledger())
			if len(added) != 1 || added[0].Kind != act.kind || added[0].TaskID != "" {
				t.Fatalf("act wrote %s, want one %s", eventKinds(added), act.kind)
			}
			requirePayload(t, added[0], want)
			expectNoneQueued(t, notices, "second delivery")
		})
	}
}

// addedEvents returns the events of after whose IDs before does not hold.
func addedEvents(before, after []core.Event) []core.Event {
	known := make(map[int64]bool, len(before))
	for _, event := range before {
		known[event.ID] = true
	}
	var added []core.Event
	for _, event := range after {
		if !known[event.ID] {
			added = append(added, event)
		}
	}
	return added
}

// expectNoneQueued requires an empty channel without waiting: a local commit
// has published before its write returned.
func expectNoneQueued(t *testing.T, s *changes.Subscription, what string) {
	t.Helper()
	select {
	case n := <-s.C():
		t.Fatalf("%s raised %+v", what, n)
	default:
	}
}

// runNextDeadline proves NextDeadline returns the earliest stored deadline
// strictly after its bound for the context's workspace only, and that a
// claim raises a deadline notice carrying its lease once the claim is
// readable (component-persistence, Deadlines; req-quiet-idle-runtime
// AC-2.4).
func runNextDeadline(t *testing.T, x Fixture) {
	st, ctx, ws := x.Backend, x.Context, x.Workspace
	hub := st.Changes()
	// Deadlines far from now keep the clock out of the comparison; times are
	// microseconds, as every backend stores them.
	base := time.Now().UTC().Add(240 * time.Hour).Truncate(time.Second)
	if _, ok, err := st.NextDeadline(ctx, time.Time{}); err != nil || ok {
		t.Fatalf("empty workspace NextDeadline ok=%t err=%v", ok, err)
	}
	order := func(queueDeadline time.Time) core.WorkOrder {
		t.Helper()
		taskID := createTask(t, st, ctx, ws, core.TaskRunning, core.StageImplement)
		id := taskID + "-implement-1"
		now := time.Now().UTC()
		requireOK(t, st.CreateJob(ctx, core.Job{ID: id, TaskID: taskID, Stage: core.StageImplement, State: core.JobPending}))
		requireOK(t, CreateWorkOrder(ctx, st, core.WorkOrder{ID: id, TaskID: taskID, JobID: id, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: queueDeadline, CreatedAt: now}))
		stored, err := st.GetWorkOrder(ctx, id)
		requireOK(t, err)
		return stored
	}
	// An order nobody has claimed has no queue clock: its stored
	// queue_deadline is no deadline. This replaces the retired expectation
	// that NextDeadline returns it (component-work-orders invariant 5;
	// req-task-lifecycle-and-queue AC-9.5).
	queued := order(base.Add(3 * time.Hour))
	next, ok, err := st.NextDeadline(ctx, time.Time{})
	if err != nil || ok {
		t.Fatalf("queued NextDeadline=%s ok=%t err=%v, want none for stored queue deadline %s", next, ok, err, queued.QueueDeadline)
	}

	// A claim records the lease and the execution deadline; the earlier one
	// wins, and the claim's notice carries it.
	claimed := order(base.Add(5 * time.Hour))
	notices := hub.Subscribe(ws, changes.Deadline)
	defer notices.Close()
	session := "deadline-" + core.NewTaskID()
	claimedOrder, err := ClaimWorkOrder(ctx, st, claimed.ID, core.WorkOrderClaim{ClaimantID: "worker-deadline", SessionID: session, ClientToken: session + "-token", Lease: 30 * time.Minute, ExecutionTimeout: time.Hour})
	requireOK(t, err)
	claimedOrder, err = st.GetWorkOrder(ctx, claimed.ID)
	requireOK(t, err)
	lease := claimedOrder.LeaseExpiresAt
	if lease.IsZero() || !claimedOrder.ExecutionDeadline.After(lease) {
		t.Fatalf("claimed order lease=%s execution=%s", lease, claimedOrder.ExecutionDeadline)
	}
	gotLease := false
	for deadline := time.After(2 * time.Second); !gotLease; {
		select {
		case n := <-notices.C():
			if n.Kind != changes.Deadline || n.Workspace != ws {
				t.Fatalf("deadline notice=%+v", n)
			}
			gotLease = n.At.Equal(lease) || n.At.IsZero()
		case <-deadline:
			t.Fatal("no deadline notice carrying the lease after a claim")
		}
	}
	next, ok, err = st.NextDeadline(ctx, time.Time{})
	if err != nil || !ok || !next.Equal(lease) {
		t.Fatalf("claimed NextDeadline=%s ok=%t err=%v, want lease %s", next, ok, err, lease)
	}
	// after excludes the earliest: the next one is the execution deadline,
	// and the queued order's stored queue deadline follows as nothing.
	next, ok, err = st.NextDeadline(ctx, lease)
	if err != nil || !ok || !next.Equal(claimedOrder.ExecutionDeadline) {
		t.Fatalf("NextDeadline after the lease=%s ok=%t err=%v, want execution deadline %s", next, ok, err, claimedOrder.ExecutionDeadline)
	}
	next, ok, err = st.NextDeadline(ctx, claimedOrder.ExecutionDeadline)
	if err != nil || ok {
		t.Fatalf("NextDeadline after the execution deadline=%s ok=%t err=%v, want none before stored queue deadline %s", next, ok, err, queued.QueueDeadline)
	}

	// A cancelled order records no deadline.
	cancelled := order(base.Add(time.Hour))
	cancelled.State = core.WorkOrderCancelled
	requireOK(t, UpdateWorkOrder(ctx, st, cancelled, core.WorkOrderCmdCancel))
	next, ok, err = st.NextDeadline(ctx, time.Time{})
	if err != nil || !ok || !next.Equal(lease) {
		t.Fatalf("NextDeadline with a cancelled order=%s ok=%t err=%v, want lease %s", next, ok, err, lease)
	}

	// A check-status deadline counts only on an approved task with the merge
	// gate off, and the merge.check_pending that records it raises its notice
	// (component-durable-queue invariants 34, 35).
	checkDeadline := lease.Add(-time.Hour)
	checkEvent := func(taskID string) core.Event {
		return core.Event{TaskID: taskID, Kind: store.EventCheckPending, Payload: core.JSONPayload(map[string]any{
			"workspace": ws, "task_id": taskID, "head_sha": "head", "reason": "pending", "deadline": checkDeadline,
		})}
	}
	withDeadlineTask := func(state core.TaskState, mergeApproval bool) string {
		t.Helper()
		id := core.NewTaskID()
		requireOK(t, st.CreateTask(ctx, core.Task{ID: id, Workspace: ws, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + id, State: state, MergeApproval: mergeApproval, CreatedAt: time.Now().UTC()}))
		return id
	}
	for name, id := range map[string]string{
		"a running task":                 withDeadlineTask(core.TaskRunning, false),
		"an approved task behind a gate": withDeadlineTask(core.TaskApproved, true),
	} {
		if recorded, err := st.RecordCheckStatusDeadline(ctx, id, "head", checkDeadline, checkEvent(id)); err != nil || !recorded {
			t.Fatalf("%s record=%t err=%v", name, recorded, err)
		}
		next, ok, err = st.NextDeadline(ctx, time.Time{})
		if err != nil || !ok || !next.Equal(lease) {
			t.Fatalf("NextDeadline with %s=%s ok=%t err=%v, want lease %s", name, next, ok, err, lease)
		}
	}
	checkTask := withDeadlineTask(core.TaskApproved, false)
	drain := func() {
		for {
			select {
			case <-notices.C():
			default:
				return
			}
		}
	}
	drain()
	if recorded, err := st.RecordCheckStatusDeadline(ctx, checkTask, "head", checkDeadline, checkEvent(checkTask)); err != nil || !recorded {
		t.Fatalf("approved task record=%t err=%v", recorded, err)
	}
	for wait, got := time.After(2*time.Second), false; !got; {
		select {
		case n := <-notices.C():
			got = n.At.Equal(checkDeadline) || n.At.IsZero()
		case <-wait:
			t.Fatal("no deadline notice carrying the check-status deadline")
		}
	}
	next, ok, err = st.NextDeadline(ctx, time.Time{})
	if err != nil || !ok || !next.Equal(checkDeadline) {
		t.Fatalf("check-status NextDeadline=%s ok=%t err=%v, want %s", next, ok, err, checkDeadline)
	}
	// The bound is strict for this source too.
	next, ok, err = st.NextDeadline(ctx, checkDeadline)
	if err != nil || !ok || !next.Equal(lease) {
		t.Fatalf("NextDeadline after the check-status deadline=%s ok=%t err=%v, want lease %s", next, ok, err, lease)
	}
	// Another workspace reads none of these, while this source is still eligible.
	other := ws + "-deadline"
	systemCtx := store.WithActor(store.WithWorkspace(context.Background(), other), store.SystemActor())
	if _, err := st.CreateWorkspace(systemCtx, other, "Deadline", &config.Config{Workspace: other}); err != nil {
		t.Fatal(err)
	}
	if next, ok, err := st.NextDeadline(systemCtx, time.Time{}); err != nil || ok {
		t.Fatalf("other workspace NextDeadline=%s ok=%t err=%v", next, ok, err)
	}
	// Clearing it keeps the head and stops it being a source.
	if cleared, err := st.ClearCheckStatusDeadline(ctx, checkTask); err != nil || !cleared {
		t.Fatalf("clear=%t err=%v", cleared, err)
	}
	next, ok, err = st.NextDeadline(ctx, time.Time{})
	if err != nil || !ok || !next.Equal(lease) {
		t.Fatalf("NextDeadline after the clear=%s ok=%t err=%v, want lease %s", next, ok, err, lease)
	}
}
