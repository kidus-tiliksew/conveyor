package storetest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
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
	// First, while the workspace holds no other task or deadline.
	t.Run("DecisionWake", func(t *testing.T) { runDecisionWake(t, x) })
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

// decisionWakeBudget bounds each wait of runDecisionWake. Every wait ends on a
// recorded pass or on the alarm's own target. Running out of time only fails.
const decisionWakeBudget = 20 * time.Second

// decisionPass is one fire of the alarm: its order-clock pass and the deadline
// read that follows it.
type decisionPass struct {
	started           time.Time
	clockErr, readErr error
}

// decisionAlarm is one real deadline alarm on the backend's own log and hub,
// whose clock handler is the task plane's order clock.
type decisionAlarm struct {
	x       Fixture
	runtime *logqueue.Runtime
	// passes holds each fire once its deadline read has returned.
	passes chan decisionPass
	// marker is the time of the last marker notice. Each one is earlier than
	// the one before, so it becomes the alarm's target.
	marker time.Time
}

func startDecisionAlarm(t *testing.T, x Fixture) *decisionAlarm {
	t.Helper()
	// Every stored deadline of the suite is an hour away, past each marker.
	a := &decisionAlarm{x: x, passes: make(chan decisionPass, 1024), marker: time.Now().UTC().Truncate(time.Second).Add(30 * time.Minute)}
	// The alarm runs the clock and then reads the deadline on one goroutine.
	var fire decisionPass
	a.runtime = logqueue.NewRuntime(x.Backend.Log(), logqueue.Options{
		Workspaces: []string{x.Workspace}, Changes: x.Backend.Changes(), Logf: t.Logf,
		Deadlines: func(ctx context.Context, workspace string, after time.Time) (time.Time, bool, error) {
			next, ok, err := x.Backend.NextDeadline(store.WithWorkspace(ctx, workspace), after)
			fire.readErr = err
			a.passes <- fire
			return next, ok, err
		},
	})
	a.runtime.Register(queue.Registration{Kind: queue.OrderClockArgs{}.Kind(), Handle: func(ctx context.Context, _ queue.Job) error {
		fire = decisionPass{started: time.Now().UTC()}
		_, fire.clockErr = taskops.New(x.Backend).TickOrderClock(store.WithActor(store.WithWorkspace(ctx, x.Workspace), store.SystemActor()), fire.started)
		return fire.clockErr
	}})
	requireOK(t, a.runtime.Start(context.Background()))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), decisionWakeBudget)
		defer cancel()
		_ = a.runtime.StopAndCancel(ctx)
	})
	a.awaitPass(t, "startup")
	a.drain(t)
	return a
}

// succeeded fails the test on a fire whose clock pass or deadline read failed,
// because a pass that did nothing proves nothing.
func (a *decisionAlarm) succeeded(t *testing.T, pass decisionPass, what string) {
	t.Helper()
	if pass.clockErr != nil {
		t.Fatalf("the clock pass after %s failed: %v", what, pass.clockErr)
	}
	if pass.readErr != nil {
		t.Fatalf("the deadline read after %s failed: %v", what, pass.readErr)
	}
}

// awaitPass returns the next successful fire.
func (a *decisionAlarm) awaitPass(t *testing.T, what string) decisionPass {
	t.Helper()
	select {
	case pass := <-a.passes:
		a.succeeded(t, pass, what)
		return pass
	case <-time.After(decisionWakeBudget):
		t.Fatalf("%s ran no clock pass", what)
	}
	return decisionPass{}
}

// drain returns once the alarm has served every notice raised before the call
// and sleeps, and reports how many fires that took. It publishes a marker
// notice with a time of its own, far ahead. A subscription holds one notice,
// so an alarm that sleeps until exactly that time has taken every earlier one,
// has no retry waiting, and starts its next pass for a later notice only. A
// marker that merged into an earlier notice is lost with that notice's fire,
// so the next one follows it.
func (a *decisionAlarm) drain(t *testing.T) int {
	t.Helper()
	deadline := time.After(decisionWakeBudget)
	poll := time.NewTicker(time.Millisecond)
	defer poll.Stop()
	fires := 0
	for {
		a.marker = a.marker.Add(-time.Second)
		a.x.Backend.Changes().Publish(changes.Notice{Workspace: a.x.Workspace, Kind: changes.Deadline, At: a.marker})
		for lost := false; !lost; {
			if target, armed := a.runtime.AlarmTarget(a.x.Workspace); armed && target.Equal(a.marker) {
				// The alarm sleeps, so every fire so far is recorded.
				for {
					select {
					case pass := <-a.passes:
						a.succeeded(t, pass, "an earlier notice")
						fires++
						continue
					default:
					}
					return fires
				}
			}
			select {
			case pass := <-a.passes:
				a.succeeded(t, pass, "an earlier notice")
				fires++
				lost = true
			case <-poll.C:
			case <-deadline:
				target, armed := a.runtime.AlarmTarget(a.x.Workspace)
				t.Fatalf("the alarm never slept until the marker %s: target %s armed %t", a.marker, target, armed)
			}
		}
	}
}

// commit runs one act against the drained alarm. The act must commit a
// deadline notice. The alarm sleeps with nothing else to serve, so its next
// fire answers that notice, and it must be the only one.
func (a *decisionAlarm) commit(t *testing.T, what string, act func()) {
	t.Helper()
	a.drain(t)
	notices := a.x.Backend.Changes().Subscribe(a.x.Workspace, changes.Deadline)
	defer notices.Close()
	act()
	n := awaitNotice(t, notices, "deadline notice after "+what)
	if n.Kind != changes.Deadline || n.Workspace != a.x.Workspace || n.At.IsZero() {
		t.Fatalf("%s raised %+v", what, n)
	}
	if pass := a.awaitPass(t, what); pass.started.Before(n.At) {
		t.Fatalf("the pass after %s started at %s, before its notice at %s", what, pass.started, n.At)
	}
	if more := a.drain(t); more != 0 {
		t.Fatalf("%s ran %d more passes for one committed notice", what, more)
	}
}

// runDecisionWake proves that confirming or dismissing a decision through its
// real route wakes an idle workspace's alarm, and that the pass it runs
// resumes a stop that cites a decision once, only when every citation is
// answered and no proposal names a cited decision (component-work-orders rule
// 9; component-durable-queue rule 7; DEC-199).
func runDecisionWake(t *testing.T, x Fixture) {
	if x.LineageHTTP == nil {
		t.Fatal("conformance fixture must provide LineageHTTP for the decision routes")
	}
	st, ctx, handler := x.Backend, x.Context, x.LineageHTTP(t)
	docs := store.WithActor(ctx, store.Actor{ID: requirementConformanceActor, Role: core.ActorHuman})
	call := func(t *testing.T, method, path string) (int, []byte) {
		t.Helper()
		request := httptest.NewRequest(method, path, nil)
		request.Header.Set("Authorization", "Bearer "+LineageHTTPToken)
		request.Header.Set("X-Workspace-ID", x.Workspace)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response.Code, response.Body.Bytes()
	}
	post := func(t *testing.T, path string, want int) {
		t.Helper()
		if code, body := call(t, http.MethodPost, path); code != want {
			t.Fatalf("POST %s = %d %s, want %d", path, code, body, want)
		}
	}
	// stop claims the order and releases it at a checkpoint with citations.
	stop := func(t *testing.T, orderID, session string, citations ...core.WorkOrderAuthorityConflictCitation) {
		t.Helper()
		_, err := ClaimWorkOrder(ctx, st, orderID, core.WorkOrderClaim{ClaimantID: "worker-" + session, SessionID: session, ClientToken: session + "-token", Lease: time.Hour, ExecutionTimeout: time.Hour})
		requireOK(t, err)
		_, err = ReleaseWorkerClaim(ctx, st, orderID, "worker-"+session, core.WorkOrderRelease{
			SessionID: session, Reason: core.WorkOrderReleaseReasonOperatorCheckpointReached, Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased,
			Checkpoint: &core.WorkOrderCheckpoint{DecisionRequest: "Replace the cited decision.", Class: core.WorkOrderCheckpointClassAuthorityConflict, Citations: citations},
		})
		requireOK(t, err)
	}
	stopped := func(t *testing.T, citations ...core.WorkOrderAuthorityConflictCitation) (string, string) {
		t.Helper()
		taskID := createTask(t, st, ctx, x.Workspace, core.TaskRunning, core.StageImplement)
		orderID, now := taskID+"-implement-1", time.Now().UTC()
		requireOK(t, st.CreateJob(ctx, core.Job{ID: orderID, TaskID: taskID, Stage: core.StageImplement, State: core.JobPending}))
		requireOK(t, CreateWorkOrder(ctx, st, core.WorkOrder{ID: orderID, TaskID: taskID, JobID: orderID, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}))
		stop(t, orderID, "first-"+taskID, citations...)
		return taskID, orderID
	}
	type recovery struct {
		RequestID string          `json:"request_id"`
		Direction string          `json:"direction"`
		Reason    string          `json:"reason"`
		Automatic bool            `json:"automatic"`
		Citations json.RawMessage `json:"citations"`
	}
	recoveries := func(t *testing.T, taskID string) []recovery {
		t.Helper()
		events, err := st.ListEvents(ctx, taskID)
		requireOK(t, err)
		var out []recovery
		for _, event := range events {
			if event.Kind != "work_order.recovered" {
				continue
			}
			var payload recovery
			requireOK(t, json.Unmarshal(event.Payload, &payload))
			out = append(out, payload)
		}
		return out
	}
	requireStopped := func(t *testing.T, taskID, orderID, what string) {
		t.Helper()
		order, err := st.GetWorkOrder(ctx, orderID)
		requireOK(t, err)
		if order.LastAttemptOutcome != core.WorkOrderOutcomeReleased || order.Checkpoint == nil || order.OperatorDirection != "" || order.RedispatchCount != 0 {
			t.Fatalf("%s: order = %+v, want its original stop", what, order)
		}
		if got := recoveries(t, taskID); len(got) != 0 {
			t.Fatalf("%s: recoveries = %+v, want none", what, got)
		}
	}
	// requireRecovered also runs one later pass by hand, which must write
	// nothing: it probes the once-per-release rule and is never the wake.
	requireRecovered := func(t *testing.T, taskID, orderID string, count int, direction, citations string) string {
		t.Helper()
		var got []recovery
		for _, pass := range []string{"after the wake", "after a later pass"} {
			got = recoveries(t, taskID)
			if len(got) != count {
				t.Fatalf("%s: recoveries = %+v, want %d", pass, got, count)
			}
			_, err := taskops.New(st).TickOrderClock(ctx, time.Now().UTC())
			requireOK(t, err)
		}
		last := got[count-1]
		var compact bytes.Buffer
		requireOK(t, json.Compact(&compact, last.Citations))
		var gotCitations, wantCitations any
		requireOK(t, json.Unmarshal(compact.Bytes(), &gotCitations))
		requireOK(t, json.Unmarshal([]byte(citations), &wantCitations))
		if last.Direction != direction || last.Reason != store.AuthorityConfirmedRecoveryReason || !last.Automatic || !reflect.DeepEqual(gotCitations, wantCitations) {
			t.Fatalf("recovery = %+v citations %s, want %q with %s", last, compact.Bytes(), direction, citations)
		}
		order, err := st.GetWorkOrder(ctx, orderID)
		requireOK(t, err)
		if order.State != core.WorkOrderQueued || order.LastAttemptOutcome != "" || order.Checkpoint != nil || order.OperatorDirection != direction || order.RedispatchCount != count {
			t.Fatalf("order = %+v, want it queued with the direction", order)
		}
		if order.AutomaticRecoveryCount != 0 || !order.AutomaticRecoveryWindowStartedAt.IsZero() || order.AutomaticRetryCount != 0 {
			t.Fatalf("recovery spent the automatic bound: %+v", order)
		}
		return last.RequestID
	}
	// offers lists the decision choices the next action offers and the
	// reasons it withholds one.
	offers := func(t *testing.T, taskID string) ([]string, []nextaction.Refusal) {
		t.Helper()
		var action nextaction.NextAction
		claimFailureGet(t, handler, x.Workspace, "/v1/tasks/"+taskID+"/next-action", &action)
		var paths []string
		for _, choice := range action.Choices {
			if choice.ID != "answer" {
				paths = append(paths, choice.Path)
			}
		}
		return paths, action.Details.Refusals
	}
	confirmPath := func(id string) string { return "/v1/decisions/" + id + "/confirm" }
	dismissPath := func(id string) string { return "/v1/decisions/" + id + "/dismiss" }
	decisionCitation := func(cited, successor string) string {
		return `{"document_id":"` + cited + `","document_kind":"decision","confirmed_successor_id":"` + successor + `"}`
	}

	// Each competing proposal is confirmed first in one of two independent
	// setups, so both were confirmable before either won.
	for _, winner := range []string{"first proposal wins", "second proposal wins"} {
		t.Run(winner, func(t *testing.T) {
			cited := ConfirmCitedDecision(t, st, ctx, "")
			won, left := ProposeCitedDecision(t, st, ctx, cited), ProposeCitedDecision(t, st, ctx, cited)
			lower, higher := won, left
			if winner == "second proposal wins" {
				won, left = left, won
			}
			taskID, orderID := stopped(t, core.WorkOrderAuthorityConflictCitation{DocumentID: cited}, core.WorkOrderAuthorityConflictCitation{DocumentID: cited, StatementOrSectionID: "1"})
			alarm := startDecisionAlarm(t, x)
			requireStopped(t, taskID, orderID, "two proposals")
			if got, withheld := offers(t, taskID); !slices.Equal(got, []string{confirmPath(lower), dismissPath(lower), confirmPath(higher), dismissPath(higher)}) || len(withheld) != 0 {
				t.Fatalf("offers = %q withheld %+v, want confirm and dismiss for %s and %s", got, withheld, lower, higher)
			}

			alarm.commit(t, "confirming "+won, func() { post(t, confirmPath(won), http.StatusOK) })
			requireStopped(t, taskID, orderID, "one proposal left")
			reason := cited + " was replaced by " + won + ". You can dismiss " + left + "."
			if got, withheld := offers(t, taskID); !slices.Equal(got, []string{dismissPath(left)}) || len(withheld) != 1 || withheld[0].Text != reason {
				t.Fatalf("offers = %q withheld %+v, want only dismiss of %s and %q", got, withheld, left, reason)
			}
			post(t, confirmPath(left), http.StatusConflict)
			requireStopped(t, taskID, orderID, "refused confirm")

			alarm.commit(t, "dismissing "+left, func() { post(t, dismissPath(left), http.StatusOK) })
			first := requireRecovered(t, taskID, orderID, 1, "Continue under the newly confirmed authority: "+cited+" by "+won+".",
				"["+decisionCitation(cited, won)+","+decisionCitation(cited, won)+"]")

			// A later release of the same order, citing the replacement, is
			// answered on its own.
			stop(t, orderID, "second-"+taskID, core.WorkOrderAuthorityConflictCitation{DocumentID: won})
			next := ProposeCitedDecision(t, st, ctx, won)
			alarm.commit(t, "confirming "+next, func() { post(t, confirmPath(next), http.StatusOK) })
			second := requireRecovered(t, taskID, orderID, 2, "Continue under the newly confirmed authority: "+won+" by "+next+".", "["+decisionCitation(won, next)+"]")
			if first == second || first == "" || second == "" {
				t.Fatalf("request IDs = %q and %q, want one per release", first, second)
			}
			// Both request IDs are in the recovery ledger: a recovery that
			// repeats either one changes nothing.
			before, err := st.GetWorkOrder(ctx, orderID)
			requireOK(t, err)
			for _, requestID := range []string{first, second} {
				repeated, err := RecoverWorkOrderWithDirection(ctx, st, orderID, requestID, "Repeat.", time.Hour)
				requireOK(t, err)
				if repeated.OperatorDirection != before.OperatorDirection || repeated.RedispatchCount != before.RedispatchCount || len(recoveries(t, taskID)) != 2 {
					t.Fatalf("repeating %s changed the order: %+v, want %+v", requestID, repeated, before)
				}
			}
		})
	}

	t.Run("mixed citations", func(t *testing.T) {
		const id = "component-decision-wake"
		_, created, err := st.CreateSystemDesign(docs, core.SystemDesign{ID: id, Title: "Decision wake", Category: "Component design"}, core.SystemDesignVersion{Content: designContent(id), Origin: core.SystemDesignOriginOperator})
		requireOK(t, err)
		_, _, err = st.ConfirmSystemDesignVersion(docs, id, created.Version)
		requireOK(t, err)
		cited := ConfirmCitedDecision(t, st, ctx, "")
		replacement := ProposeCitedDecision(t, st, ctx, cited)
		taskID, orderID := stopped(t, core.WorkOrderAuthorityConflictCitation{DocumentID: id, CitedVersion: 1}, core.WorkOrderAuthorityConflictCitation{DocumentID: cited})
		alarm := startDecisionAlarm(t, x)
		revised, err := st.ProposeSystemDesignVersion(docs, core.SystemDesignVersion{DocumentID: id, Content: designContent(id) + "\n\nRevised.", Origin: core.SystemDesignOriginOperator})
		requireOK(t, err)
		alarm.commit(t, "confirming the design", func() {
			_, _, err := st.ConfirmSystemDesignVersion(docs, id, revised.Version)
			requireOK(t, err)
		})
		requireStopped(t, taskID, orderID, "answered document beside an unanswered decision")
		alarm.commit(t, "confirming "+replacement, func() { post(t, confirmPath(replacement), http.StatusOK) })
		requireRecovered(t, taskID, orderID, 1, "Continue under the newly confirmed authority: "+id+" v2, "+cited+" by "+replacement+".",
			`[{"document_id":"`+id+`","cited_version":1,"confirmed_version":2},`+decisionCitation(cited, replacement)+`]`)
	})

	t.Run("unrelated confirmation and a proposal on the replacement", func(t *testing.T) {
		cited := ConfirmCitedDecision(t, st, ctx, "")
		held, heldOrder := stopped(t, core.WorkOrderAuthorityConflictCitation{DocumentID: cited})
		replaced := ConfirmCitedDecision(t, st, ctx, "")
		freed, freedOrder := stopped(t, core.WorkOrderAuthorityConflictCitation{DocumentID: replaced})
		middle := ConfirmCitedDecision(t, st, ctx, replaced)
		last := ConfirmCitedDecision(t, st, ctx, middle)
		ProposeCitedDecision(t, st, ctx, last)
		unrelated := ProposeCitedDecision(t, st, ctx, "")
		alarm := startDecisionAlarm(t, x)
		requireRecovered(t, freed, freedOrder, 1, "Continue under the newly confirmed authority: "+replaced+" by "+last+".", "["+decisionCitation(replaced, last)+"]")
		alarm.commit(t, "confirming the unrelated "+unrelated, func() { post(t, confirmPath(unrelated), http.StatusOK) })
		requireStopped(t, held, heldOrder, "unrelated confirmation")
		// Dismissing the only proposal is not an answer.
		only := ProposeCitedDecision(t, st, ctx, cited)
		alarm.commit(t, "dismissing "+only, func() { post(t, dismissPath(only), http.StatusOK) })
		requireStopped(t, held, heldOrder, "dismissal without a replacement")
	})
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
