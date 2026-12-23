package storetest

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// ClaimRulePins is the four stored execution pins of one work order.
type ClaimRulePins struct {
	Model, Harness, Effort string
	HarnessConfig          *core.HarnessSnapshot
}

// DecodeClaimRuleHarness decodes a stored harness configuration. The empty
// object is what a cleared pin stores, so it reads as nil.
func DecodeClaimRuleHarness(t *testing.T, raw []byte) *core.HarnessSnapshot {
	t.Helper()
	if text := strings.TrimSpace(string(raw)); text == "" || text == "{}" || text == "null" {
		return nil
	}
	var harness core.HarnessSnapshot
	requireOK(t, json.Unmarshal(raw, &harness))
	return &harness
}

// runWorkOrderClaimRules proves on every backend who may claim a work order,
// what a claim and a release write, and which execution pins each act keeps
// (component-work-orders rules 1 to 4 and 9). Every refusal is compared with
// the whole stored task before it, and every case also shows an admitted act.
func runWorkOrderClaimRules(t *testing.T, x Fixture) {
	if x.ClaimIdentities == nil || x.SeedClaimRulePins == nil || x.StoredClaimRulePins == nil {
		t.Fatal("conformance fixture must provide ClaimIdentities, SeedClaimRulePins, and StoredClaimRulePins for the claim rule cases (component-work-orders)")
	}
	t.Run("Start", func(t *testing.T) { claimRulesStart(t, x) })
	revision := claimRulesRequestedRevision(t, x)
	t.Run("Pending", func(t *testing.T) { claimRulesPending(t, x, revision) })
	t.Run("Unreadable", func(t *testing.T) { claimRulesUnreadable(t, x) })
	t.Run("Exclusive", func(t *testing.T) { claimRulesExclusive(t, x) })
	t.Run("RiskBeside", func(t *testing.T) { claimRulesRiskBeside(t, x) })
	cancelled := claimRulesRetiredOrder(t, x)
	t.Run("Cancelled", func(t *testing.T) { claimRulesCancelled(t, x, cancelled) })
	claimRulesReview(t, x)
	t.Run("Author", func(t *testing.T) { claimRulesAuthor(t, x) })
	t.Run("Pins", func(t *testing.T) { claimRulesPins(t, x, revision) })
	t.Run("PreemptStates", func(t *testing.T) { claimRulesPreemptStates(t, x, cancelled) })
}

// claimRulesClaim is one claim with a session and a client token that the
// case chooses separately. An empty token claims without one.
func claimRulesClaim(session, token string) core.WorkOrderClaim {
	if token != "" {
		token = "claimRules-token-" + token
	}
	return core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("claim-rules"), SessionID: "claimRules-" + session, ClientToken: token,
		Agent: "codex", Model: "model-" + session, Lease: time.Hour, ExecutionTimeout: 2 * time.Hour}
}

// claimRulesRecord is everything a refused act must leave as it was.
type claimRulesRecord struct {
	Task       core.Task
	Jobs       []core.Job
	Stored     []core.WorkOrder
	Public     []core.WorkOrder
	Events     []core.Event
	Identities []store.ClaimIdentity
	// Encoded holds the parts as JSON at read time, so a later write through
	// a shared pointer cannot change this record too.
	Encoded map[string]string
}

func claimRulesRead(t *testing.T, x Fixture, taskID string) claimRulesRecord {
	t.Helper()
	st, ctx := x.Backend, x.Context
	var record claimRulesRecord
	var err error
	record.Task, err = st.GetTask(ctx, taskID)
	requireOK(t, err)
	record.Jobs, err = st.ListJobs(ctx, taskID)
	requireOK(t, err)
	record.Stored, err = st.ListTaskWorkOrdersStored(ctx, taskID)
	requireOK(t, err)
	record.Public, err = st.ListTaskWorkOrders(ctx, taskID)
	requireOK(t, err)
	record.Events, err = st.ListEvents(ctx, taskID)
	requireOK(t, err)
	record.Identities, err = x.ClaimIdentities(ctx, taskID)
	requireOK(t, err)
	slices.SortFunc(record.Jobs, func(a, b core.Job) int { return strings.Compare(a.ID, b.ID) })
	for _, orders := range [][]core.WorkOrder{record.Stored, record.Public} {
		slices.SortFunc(orders, func(a, b core.WorkOrder) int { return strings.Compare(a.ID, b.ID) })
	}
	slices.SortFunc(record.Identities, func(a, b store.ClaimIdentity) int { return strings.Compare(a.AttemptID, b.AttemptID) })
	record.Encoded = map[string]string{}
	for part, value := range map[string]any{"task": record.Task, "jobs": record.Jobs, "stored orders": record.Stored, "public orders": record.Public, "events": record.Events, "claim identities": record.Identities} {
		raw, err := json.Marshal(value)
		requireOK(t, err)
		record.Encoded[part] = string(raw)
	}
	return record
}

// order is one stored order of the record.
func (r claimRulesRecord) order(t *testing.T, id string) core.WorkOrder {
	t.Helper()
	for _, order := range r.Stored {
		if order.ID == id {
			return order
		}
	}
	t.Fatalf("order %s is missing from the stored orders", id)
	return core.WorkOrder{}
}

func (r claimRulesRecord) job(t *testing.T, id string) core.Job {
	t.Helper()
	for _, job := range r.Jobs {
		if job.ID == id {
			return job
		}
	}
	t.Fatalf("job %s is missing from the task's jobs", id)
	return core.Job{}
}

// count is the number of events of one kind on one job. An empty job counts
// the kind on the whole task.
func (r claimRulesRecord) count(kind, jobID string) int {
	n := 0
	for _, event := range r.Events {
		if event.Kind == kind && (jobID == "" || event.JobID == jobID) {
			n++
		}
	}
	return n
}

func claimRulesUnchanged(t *testing.T, what string, before, after claimRulesRecord) {
	t.Helper()
	if len(after.Events) != len(before.Events) {
		t.Fatalf("%s wrote events: %d before, %d after", what, len(before.Events), len(after.Events))
	}
	for part, encoded := range before.Encoded {
		if after.Encoded[part] != encoded {
			t.Fatalf("%s changed the %s:\nbefore %s\nafter  %s", what, part, encoded, after.Encoded[part])
		}
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("%s changed a field that no JSON form shows:\nbefore %+v\nafter  %+v", what, before, after)
	}
}

// claimRulesRefuse makes one act that must be refused, checks its answer, and
// then requires that the act wrote nothing on the task.
func claimRulesRefuse(t *testing.T, x Fixture, what, taskID string, act func() error, check func(error) string) {
	t.Helper()
	before := claimRulesRead(t, x, taskID)
	err := act()
	if err == nil {
		t.Fatalf("%s was admitted, want a refusal", what)
	}
	if fault := check(err); fault != "" {
		t.Fatalf("%s: %s: %v", what, fault, err)
	}
	claimRulesUnchanged(t, what, before, claimRulesRead(t, x, taskID))
}

// claimRulesRefuseClaim refuses one claim with one typed code.
func claimRulesRefuseClaim(t *testing.T, x Fixture, what string, order core.WorkOrder, claim core.WorkOrderClaim, code string) {
	t.Helper()
	claimRulesRefuse(t, x, what, order.TaskID, func() error {
		_, err := ClaimWorkOrder(x.Context, x.Backend, order.ID, claim)
		return err
	}, claimRulesCode(code))
}

func claimRulesCode(code string) func(error) string {
	return func(err error) string {
		if got := store.RefusalCode(err); got != code {
			return fmt.Sprintf("refusal code %q, want %q", got, code)
		}
		return ""
	}
}

func claimRulesIs(want error) func(error) string {
	return func(err error) string {
		if !errors.Is(err, want) {
			return fmt.Sprintf("the error chain does not hold %q", want)
		}
		return ""
	}
}

// claimRulesAdmit makes one claim that must be admitted, and requires its
// stored row, its one claim event, and its one row in the claim ledger.
func claimRulesAdmit(t *testing.T, x Fixture, what string, order core.WorkOrder, claim core.WorkOrderClaim) core.WorkOrder {
	t.Helper()
	before := claimRulesRead(t, x, order.TaskID)
	if state := before.order(t, order.ID).State; state != core.WorkOrderQueued {
		t.Fatalf("%s starts from a %s order, want queued", what, state)
	}
	claimed, err := ClaimWorkOrder(x.Context, x.Backend, order.ID, claim)
	if err != nil {
		t.Fatalf("%s was refused: %v", what, err)
	}
	after := claimRulesRead(t, x, order.TaskID)
	stored := after.order(t, order.ID)
	if stored.State != core.WorkOrderClaimed || stored.SessionID != claim.SessionID || stored.AttemptID == "" || stored.AttemptID != claimed.AttemptID || !stored.LeaseExpiresAt.After(time.Now()) {
		t.Fatalf("%s stored %s by %q attempt %q until %s, want a live claim by %q", what, stored.State, stored.SessionID, stored.AttemptID, stored.LeaseExpiresAt, claim.SessionID)
	}
	if was, is := before.count("work_order.claimed", order.JobID), after.count("work_order.claimed", order.JobID); is != was+1 {
		t.Fatalf("%s left %d claim events, want one more than %d", what, is, was)
	}
	claimRulesLedgerDelta(t, what, before, after, stored, claim)
	return stored
}

// claimRulesLedgerDelta requires that one accepted claim added exactly one
// ledger row, with the identity the claim used and the token hash its order
// row now holds. Only a claim without a token stores an empty hash.
func claimRulesLedgerDelta(t *testing.T, what string, before, after claimRulesRecord, stored core.WorkOrder, claim core.WorkOrderClaim) {
	t.Helper()
	var added []store.ClaimIdentity
	for _, identity := range after.Identities {
		if !slices.ContainsFunc(before.Identities, func(prior store.ClaimIdentity) bool { return reflect.DeepEqual(prior, identity) }) {
			added = append(added, identity)
		}
	}
	if len(added) != 1 || len(after.Identities) != len(before.Identities)+1 {
		t.Fatalf("%s: ledger went from %d to %d rows with %d new, want exactly one new row", what, len(before.Identities), len(after.Identities), len(added))
	}
	row := added[0]
	if row.TaskID != stored.TaskID || row.WorkOrderID != stored.ID || row.AttemptID != stored.AttemptID || row.Stage != stored.Stage || row.SessionID != claim.SessionID {
		t.Fatalf("%s: ledger mismatch: row = %s/%s attempt %q stage %s session %q, want %s/%s attempt %q stage %s session %q", what,
			row.TaskID, row.WorkOrderID, row.AttemptID, row.Stage, row.SessionID, stored.TaskID, stored.ID, stored.AttemptID, stored.Stage, claim.SessionID)
	}
	if row.ClientTokenHash != stored.ClientTokenHash || (row.ClientTokenHash == "") != (claim.ClientToken == "") {
		t.Fatalf("%s: ledger mismatch: the row's token hash is %d characters and the order's is %d, want the same hash, empty only for a claim without a token (token given: %t)", what,
			len(row.ClientTokenHash), len(stored.ClientTokenHash), claim.ClientToken != "")
	}
}

// claimRulesRelease ends one claim with a plain release and requires that the
// order row no longer holds the session or the token hash.
func claimRulesRelease(t *testing.T, x Fixture, claimed core.WorkOrder) core.WorkOrder {
	t.Helper()
	_, err := ReleaseWorkerClaim(x.Context, x.Backend, claimed.ID, "", core.WorkOrderRelease{SessionID: claimed.SessionID, Reason: "claim rules release",
		Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased})
	requireOK(t, err)
	released := storedOrder(t, x, claimed)
	if released.State != core.WorkOrderQueued || released.SessionID != "" || released.ClientTokenHash != "" || released.LastAttemptID != claimed.AttemptID {
		t.Fatalf("release stored %s session %q token hash of %d characters last attempt %q, want a queued order without an identity after attempt %q",
			released.State, released.SessionID, len(released.ClientTokenHash), released.LastAttemptID, claimed.AttemptID)
	}
	return released
}

// claimRulesRecoverErr is a person's recovery with a fresh request ID, a
// reason, no task to wait for, and no changed policy.
func claimRulesRecoverErr(x Fixture, order core.WorkOrder) error {
	person := store.WithActor(x.Context, store.Actor{ID: store.UserActorID("claim-rules-person"), Role: core.ActorUser})
	_, err := RecoverWorkOrderWithDirection(person, x.Backend, order.ID, "claim-rules-"+core.NewTaskID(), "claim rules recovery", time.Hour)
	return err
}

func claimRulesRecover(t *testing.T, x Fixture, order core.WorkOrder) {
	t.Helper()
	requireOK(t, claimRulesRecoverErr(x, order))
	if recovered := storedOrder(t, x, order); recovered.State != core.WorkOrderQueued || recovered.RetrySuppressed || !recovered.ClaimableAt(time.Now()) {
		t.Fatalf("recovery stored %s suppressed=%t, want a claimable queued order", recovered.State, recovered.RetrySuppressed)
	}
}

func claimRulesPreempt(x Fixture, order core.WorkOrder) error {
	_, err := taskops.ExecuteWorkOrder(x.Context, x.Backend, order.TaskID, core.WorkOrderCmdPreempt, func(lease taskops.TaskLease) (store.WorkOrderPreemptResult, error) {
		return x.Backend.PreemptWorkOrderCommand(x.Context, lease, store.WorkOrderPreemptRequest{WorkOrderID: order.ID, RequestID: "claim-rules-" + core.NewTaskID(), Reason: "claim rules preempt"})
	})
	return err
}

// claimRulesPreemptLive preempts a live claim and requires the queued row and
// the one event that show it.
func claimRulesPreemptLive(t *testing.T, x Fixture, claimed core.WorkOrder) {
	t.Helper()
	before := claimRulesRead(t, x, claimed.TaskID)
	requireOK(t, claimRulesPreempt(x, claimed))
	after := claimRulesRead(t, x, claimed.TaskID)
	if stored := after.order(t, claimed.ID); stored.State != core.WorkOrderQueued || stored.LastAttemptID != claimed.AttemptID || stored.LastAttemptOutcome != core.WorkOrderOutcomePreempted {
		t.Fatalf("preempt stored %s after attempt %q with outcome %q, want attempt %q preempted and queued", stored.State, stored.LastAttemptID, stored.LastAttemptOutcome, claimed.AttemptID)
	}
	if was, is := before.count("work_order.preempted", claimed.JobID), after.count("work_order.preempted", claimed.JobID); is != was+1 {
		t.Fatalf("preempt left %d preemption events, want one more than %d", is, was)
	}
}

// claimRulesStart claims a queued task's first implement order: the claim
// starts the job, then the task, with one event (component-work-orders, Claim
// admission). The release and the derived claimable flag reuse the order.
func claimRulesStart(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	task := lifecycleRulesTask(t, x, func(task *core.Task) { task.State = core.TaskQueued })
	order := seedQueuedTaskOrder(t, x, task, task.CreatedAt, task.CreatedAt)
	before := claimRulesRead(t, x, task.ID)
	if job := before.job(t, order.JobID); before.Task.State != core.TaskQueued || job.State != core.JobPending || !job.StartedAt.IsZero() || before.count("task.state_changed", "") != 0 {
		t.Fatalf("fixture task is %s with a %s job started at %s and %d state changes, want a queued task and an unstarted job", before.Task.State, job.State, job.StartedAt, before.count("task.state_changed", ""))
	}
	claimed := claimRulesAdmit(t, x, "the first implement claim", order, claimRulesClaim("start", "start"))
	after := claimRulesRead(t, x, task.ID)
	if job := after.job(t, order.JobID); job.State != core.JobRunning || job.StartedAt.IsZero() {
		t.Fatalf("job not running after the claim: %s started at %s", job.State, job.StartedAt)
	}
	if after.Task.State != core.TaskRunning {
		t.Fatalf("task not running after the claim: %s", after.Task.State)
	}
	var moves []map[string]any
	for _, event := range after.Events {
		if event.Kind == "task.state_changed" {
			moves = append(moves, lifecycleRulesPayload(t, event))
		}
	}
	if len(moves) != 1 || moves[0]["command"] != string(core.TaskOrderClaim) || moves[0]["from"] != string(core.TaskQueued) || moves[0]["to"] != string(core.TaskRunning) {
		t.Fatalf("task.state_changed events after the claim = %v, want exactly one %s from queued to running", moves, core.TaskOrderClaim)
	}

	t.Run("Release", func(t *testing.T) {
		interval := claimed.QueueDeadline.Sub(claimed.QueueEnteredAt)
		if interval != queueWindow || claimed.ExecutionStartedAt.IsZero() {
			t.Fatalf("claimed order has a queue interval of %s and started at %s, want %s and a start", interval, claimed.ExecutionStartedAt, queueWindow)
		}
		released := claimRulesRelease(t, x, claimed)
		if !released.QueueEnteredAt.After(claimed.ExecutionStartedAt) {
			t.Fatalf("queue entry after the release = %s, want a time after the claim at %s", released.QueueEnteredAt, claimed.ExecutionStartedAt)
		}
		if got := released.QueueDeadline.Sub(released.QueueEnteredAt); got != interval {
			t.Fatalf("queue interval after the release = %s, want the first interval %s", got, interval)
		}
		if job := claimRulesRead(t, x, task.ID).job(t, order.JobID); job.State != core.JobPending || !job.StartedAt.IsZero() || !job.EndedAt.IsZero() {
			t.Fatalf("job after the release is %s with start %s and end %s, want pending with neither", job.State, job.StartedAt, job.EndedAt)
		}
	})

	t.Run("Derived", func(t *testing.T) {
		requireReads := func(what string, want bool) {
			t.Helper()
			one := func(order core.WorkOrder, err error) ([]core.WorkOrder, error) { return []core.WorkOrder{order}, err }
			for _, read := range []struct {
				name string
				list func() ([]core.WorkOrder, error)
			}{
				{"GetWorkOrder", func() ([]core.WorkOrder, error) { return one(st.GetWorkOrder(ctx, order.ID)) }},
				{"GetWorkOrderWithoutSnapshots", func() ([]core.WorkOrder, error) { return one(st.GetWorkOrderWithoutSnapshots(ctx, order.ID)) }},
				{"ListTaskWorkOrders", func() ([]core.WorkOrder, error) { return st.ListTaskWorkOrders(ctx, task.ID) }},
				{"ListTaskWorkOrdersSnapshot", func() ([]core.WorkOrder, error) { return st.ListTaskWorkOrdersSnapshot(ctx, task.ID) }},
				{"ListWorkOrdersForTasks", func() ([]core.WorkOrder, error) { return st.ListWorkOrdersForTasks(ctx, []string{task.ID}) }},
				{"ListWorkOrders", func() ([]core.WorkOrder, error) { return st.ListWorkOrders(ctx) }},
				{"ListLiveWorkOrders", func() ([]core.WorkOrder, error) { return st.ListLiveWorkOrders(ctx) }},
				{"ListLiveWorkOrderPage", func() ([]core.WorkOrder, error) {
					orders, _, err := st.ListLiveWorkOrderPage(ctx, store.LiveWorkOrderQuery{Now: time.Now().UTC(), Limit: 10_000})
					return orders, err
				}},
			} {
				orders, err := read.list()
				requireOK(t, err)
				index := slices.IndexFunc(orders, func(candidate core.WorkOrder) bool { return candidate.ID == order.ID })
				if index < 0 {
					t.Fatalf("%s: %s does not return the order", what, read.name)
				}
				if got := orders[index]; got.State != core.WorkOrderQueued || got.Claimable != want || got.ClaimableAt(time.Now()) != want {
					t.Fatalf("%s: %s shows a %s order with claimable=%t and ClaimableAt=%t, want queued and %t for both", what, read.name, got.State, got.Claimable, got.ClaimableAt(time.Now()), want)
				}
			}
		}
		if current := storedOrder(t, x, order); current.State == core.WorkOrderClaimed {
			claimRulesRelease(t, x, current)
		}
		claimRulesRecover(t, x, order)
		requireReads("a queued order", true)
		// A claim without a token goes straight to the store: it shows the
		// ledger's one empty hash, which no public claim can store.
		current := claimRulesAdmit(t, x, "a claim of a queued order without a client token", order, claimRulesClaim("tokenless", ""))
		released := claimRulesRelease(t, x, current)
		if !released.RetrySuppressed {
			t.Fatal("the plain release did not suppress the retry")
		}
		requireReads("a released order", false)
		claimRulesRefuseClaim(t, x, "a claim of a released order", order, claimRulesClaim("too-soon", "too-soon"), store.RefusalPlainReleaseWait)
	})
}

// claimRulesRevision is one order whose session requested a plan revision,
// with the stored pins right before and right after that request.
type claimRulesRevision struct {
	order       core.WorkOrder
	before, now ClaimRulePins
}

// claimRulesRequestedRevision makes the revision that the Pending case and the
// PlanRevision pin row both read. Neither changes it.
func claimRulesRequestedRevision(t *testing.T, x Fixture) claimRulesRevision {
	t.Helper()
	fixture := newPlanRevisionFixture(t, x.Backend, x.Context, core.StageImplement, true, true)
	x.SeedClaimRulePins(t, x.Context, fixture.order.ID, claimRulesPinned())
	revision := claimRulesRevision{order: fixture.order, before: x.StoredClaimRulePins(t, x.Context, fixture.order.ID)}
	_, err := requestPlanRevision(x.Context, x.Backend, fixture.order.TaskID, fixture.order.ID, fixture.workerID, fixture.sessionID, "the approved plan contradicts the code")
	requireOK(t, err)
	revision.now = x.StoredClaimRulePins(t, x.Context, fixture.order.ID)
	return revision
}

// claimRulesPending refuses a claim while a readable plan revision request
// waits for its decision.
func claimRulesPending(t *testing.T, x Fixture, revision claimRulesRevision) {
	record := claimRulesRead(t, x, revision.order.TaskID)
	request, pending, err := store.PlanRevisionGateState(record.Task, record.Events)
	if err != nil || !pending || request.WorkOrderID != revision.order.ID || request.AttemptID != revision.order.AttemptID {
		t.Fatalf("plan revision request = %+v pending=%t err=%v, want a readable request of attempt %s", request, pending, err, revision.order.AttemptID)
	}
	if stored := record.order(t, revision.order.ID); stored.State != core.WorkOrderQueued || stored.SessionID != "" || stored.LastAttemptID != revision.order.AttemptID {
		t.Fatalf("order after the request is %s by %q after attempt %q, want it released", stored.State, stored.SessionID, stored.LastAttemptID)
	}
	// The same order took a claim before the request.
	if claims := record.count("work_order.claimed", revision.order.JobID); claims != 1 || len(record.Identities) != 1 || record.Identities[0].AttemptID != revision.order.AttemptID {
		t.Fatalf("the order holds %d claim events and identities %+v, want its one earlier claim", claims, record.Identities)
	}
	claimRulesRefuseClaim(t, x, "a claim during a pending plan revision", revision.order, claimRulesClaim("pending", "pending"), store.RefusalPlanRevisionPending)
}

// claimRulesUnreadable refuses a person's recovery at a plan revision gate
// that no readable request explains.
func claimRulesUnreadable(t *testing.T, x Fixture) {
	order := newAggregateOrder(t, x)
	claimRulesRelease(t, x, claimRulesAdmit(t, x, "the claim before the first recovery", order, claimRulesClaim("unreadable-1", "unreadable-1")))
	recovered := claimRulesRead(t, x, order.TaskID).count("work_order.redispatched", order.JobID)
	claimRulesRecover(t, x, order)
	if got := claimRulesRead(t, x, order.TaskID).count("work_order.redispatched", order.JobID); got != recovered+1 {
		t.Fatalf("the recovery before the gate left %d recovery events, want one more than %d", got, recovered)
	}
	claimRulesRelease(t, x, claimRulesAdmit(t, x, "the claim before the gate", order, claimRulesClaim("unreadable-2", "unreadable-2")))
	lifecycleRulesPerform(t, x, order.TaskID, taskops.Command{Kind: core.TaskGatePlanRevision})
	record := claimRulesRead(t, x, order.TaskID)
	if _, pending, err := store.PlanRevisionGateState(record.Task, record.Events); !pending || err == nil || record.count(store.PlanRevisionRequestedEventKind, "") != 0 {
		t.Fatalf("plan revision gate pending=%t err=%v, want a pending gate with no readable request", pending, err)
	}
	claimRulesRefuse(t, x, "a recovery at an unreadable plan revision gate", order.TaskID, func() error { return claimRulesRecoverErr(x, order) }, claimRulesCode(core.PlanRevisionUnreadableCode))
}

// claimRulesExclusive refuses a verify claim and a second implement claim
// while the first implement order is claimed.
func claimRulesExclusive(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	const head = "submitted-head"
	task := lifecycleRulesTask(t, x, func(task *core.Task) {
		task.ReviewedHeadSHA, task.SetupContract.VerifyStage = head, true
	})
	implement := seedQueuedTaskOrder(t, x, task, task.CreatedAt, task.CreatedAt)
	claimed := claimRulesAdmit(t, x, "the implement claim", implement, claimRulesClaim("exclusive-implement", "exclusive-implement"))
	requireOK(t, ProjectTaskNextStage(ctx, st, task.ID, core.StageVerify))
	task.NextStage = core.StageVerify
	verify := seedQueuedTaskOrder(t, x, task, task.CreatedAt.Add(time.Second), task.CreatedAt.Add(time.Second))
	requireLive := func() {
		t.Helper()
		if stored := storedOrder(t, x, implement); stored.State != core.WorkOrderClaimed || stored.AttemptID != claimed.AttemptID || !stored.LeaseExpiresAt.After(time.Now()) {
			t.Fatalf("the implement order is %s with attempt %q until %s, want the live claim %q", stored.State, stored.AttemptID, stored.LeaseExpiresAt, claimed.AttemptID)
		}
	}
	requireLive()
	claimRulesRefuseClaim(t, x, "a verify claim beside a live implement claim", verify, claimRulesClaim("exclusive-verify", "exclusive-verify"), store.RefusalExecutorClaimConflict)

	// A merge conflict is the one path that queues a second implement order.
	id := task.ID + "-implement-conflict-1"
	second, err := taskops.ExecuteWorkOrder(ctx, st, task.ID, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (store.ConflictFixResult, error) {
		return st.CreateConflictFixCommand(ctx, lease, store.ConflictFixRequest{TaskID: task.ID, Job: core.Job{ID: id, TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending},
			WorkOrder:    core.WorkOrder{ID: id, JobID: id, TaskID: task.ID, Stage: core.StageImplement, ReasonCode: "merge-conflict", CreatedAt: implement.CreatedAt.Add(2 * time.Second)},
			Intervention: core.Intervention{TaskID: task.ID, Action: core.InterventionRedirect, ReasonCode: "merge-conflict"}})
	})
	requireOK(t, err)
	if second.WorkOrder.ID != id || second.WorkOrder.State != core.WorkOrderQueued {
		t.Fatalf("second implement order = %s %s, want %s queued", second.WorkOrder.ID, second.WorkOrder.State, id)
	}
	requireLive()
	claimRulesRefuseClaim(t, x, "a second implement claim beside a live one", second.WorkOrder, claimRulesClaim("exclusive-second", "exclusive-second"), store.RefusalSameStageClaimActive)

	// The verify order takes the claim it was refused once no implement order
	// is claimed.
	claimRulesRelease(t, x, claimed)
	requireOK(t, ProjectTaskNextStage(ctx, st, task.ID, core.StageVerify))
	claimRulesAdmit(t, x, "the verify claim after the release", verify, claimRulesClaim("exclusive-verify", "exclusive-verify"))
}

// claimRulesRiskBeside claims a risk order beside a live implement claim, past
// an unmerged dependency, and before the implement claim.
func claimRulesRiskBeside(t *testing.T, x Fixture) {
	requireBoth := func(t *testing.T, claims ...core.WorkOrder) {
		t.Helper()
		record := claimRulesRead(t, x, claims[0].TaskID)
		for _, claim := range claims {
			if stored := record.order(t, claim.ID); stored.State != core.WorkOrderClaimed || stored.AttemptID != claim.AttemptID || !stored.LeaseExpiresAt.After(time.Now()) {
				t.Fatalf("%s order is %s with attempt %q until %s, want the live claim %q", stored.Stage, stored.State, stored.AttemptID, stored.LeaseExpiresAt, claim.AttemptID)
			}
		}
	}
	t.Run("ImplementFirst", func(t *testing.T) {
		task := newCompanionRiskTask(t, x)
		implement := claimRulesAdmit(t, x, "the implement claim", newCompanionRiskImplementOrder(t, x, task), claimRulesClaim("beside-implement", "beside-implement"))
		risk := claimRulesAdmit(t, x, "the risk claim beside a live implement claim", companionRiskOrder(t, x, task), claimRulesClaim("beside-risk", "beside-risk"))
		requireBoth(t, implement, risk)
	})
	t.Run("DependencyUnmerged", func(t *testing.T) {
		task, blocker := newCompanionRiskTask(t, x), newAggregateTask(t, x)
		implement := newCompanionRiskImplementOrder(t, x, task)
		_, err := x.Backend.AddTaskDependency(x.Context, store.DependencyAdditionRequest{TaskID: task.ID, DependsOnTaskID: blocker.ID, Reason: "claim rules dependency", RequestID: "claim-rules-" + core.NewTaskID()})
		requireOK(t, err)
		blocking, err := x.Backend.ListBlockingTaskIDs(x.Context, task.ID)
		requireOK(t, err)
		if !slices.Equal(blocking, []string{blocker.ID}) {
			t.Fatalf("blocking tasks = %v, want %s", blocking, blocker.ID)
		}
		claimRulesRefuseClaim(t, x, "an implement claim behind an unmerged dependency", implement, claimRulesClaim("blocked-implement", "blocked-implement"), store.RefusalDependenciesUnmerged)
		claimRulesAdmit(t, x, "a risk claim behind an unmerged dependency", companionRiskOrder(t, x, task), claimRulesClaim("blocked-risk", "blocked-risk"))
	})

	task := newCompanionRiskTask(t, x)
	risk := claimRulesAdmit(t, x, "the first claim, of the risk order", companionRiskOrder(t, x, task), claimRulesClaim("first-risk", "first-risk"))
	implement := claimRulesAdmit(t, x, "the implement claim beside a live risk claim", newCompanionRiskImplementOrder(t, x, task), claimRulesClaim("second-implement", "second-implement"))
	requireBoth(t, risk, implement)

	t.Run("Rating", func(t *testing.T) {
		if job := claimRulesRead(t, x, task.ID).job(t, risk.JobID); job.State != core.JobRunning || !job.EndedAt.IsZero() {
			t.Fatalf("risk job before the rating is %s with end %s, want running with none", job.State, job.EndedAt)
		}
		rating, err := taskops.ExecuteWorkOrder(x.Context, x.Backend, task.ID, core.WorkOrderCmdSubmitRiskRating, func(lease taskops.TaskLease) (core.RiskRating, error) {
			return x.Backend.CompleteRiskOrderCommand(x.Context, lease, store.RiskOrderCompleteRequest{WorkOrderID: risk.ID,
				Claim: core.WorkOrderClaimIdentity{ClaimantID: risk.ClaimantID, SessionID: risk.SessionID}, Tier: riskpolicy.TierLow, Reason: "claim rules rating"})
		})
		requireOK(t, err)
		if rating.TaskID != task.ID || rating.Tier != riskpolicy.TierLow || rating.Reason != "claim rules rating" {
			t.Fatalf("rating = %+v, want the agent's low tier and reason", rating)
		}
		record := claimRulesRead(t, x, task.ID)
		if stored := record.order(t, risk.ID); stored.State != core.WorkOrderCompleted {
			t.Fatalf("risk order after the rating is %s, want completed", stored.State)
		}
		if job := record.job(t, risk.JobID); job.State != core.JobDone || job.EndedAt.IsZero() {
			t.Fatalf("risk job after the rating is %s with end %s, want done with an end time", job.State, job.EndedAt)
		}
	})
}

// claimRulesRetiredOrder is one implement order that took a claim, lost it to
// a preempt, and was then retired from the queue. The Cancelled and
// PreemptStates cases only call acts on it that must be refused.
func claimRulesRetiredOrder(t *testing.T, x Fixture) core.WorkOrder {
	t.Helper()
	order := newAggregateOrder(t, x)
	claimRulesPreemptLive(t, x, claimRulesAdmit(t, x, "the claim before the retirement", order, claimRulesClaim("retired", "retired")))
	requireOK(t, claimRulesPreempt(x, order))
	return order
}

// claimRulesRequireRetired proves the retired order's state and the admitted
// claim, preempt, and retirement that led to it.
func claimRulesRequireRetired(t *testing.T, x Fixture, order core.WorkOrder) {
	t.Helper()
	record := claimRulesRead(t, x, order.TaskID)
	if stored := record.order(t, order.ID); stored.State != core.WorkOrderCancelled {
		t.Fatalf("retired order is %s, want cancelled", stored.State)
	}
	for _, kind := range []string{"work_order.claimed", "work_order.preempted", "work_order.retired"} {
		if n := record.count(kind, order.JobID); n != 1 {
			t.Fatalf("the retired order holds %d %s events, want 1", n, kind)
		}
	}
}

func claimRulesCancelled(t *testing.T, x Fixture, order core.WorkOrder) {
	claimRulesRequireRetired(t, x, order)
	claimRulesRefuse(t, x, "a claim of a cancelled order", order.TaskID, func() error {
		_, err := ClaimWorkOrder(x.Context, x.Backend, order.ID, claimRulesClaim("cancelled", "cancelled"))
		return err
	}, func(err error) string {
		if fault := claimRulesCode(store.RefusalOrderNotClaimable)(err); fault != "" {
			return fault
		}
		if message := refusalOf(err).Message; !strings.Contains(message, "is "+string(core.WorkOrderCancelled)+",") {
			return fmt.Sprintf("the message %q does not name the state cancelled", message)
		}
		return ""
	})
}

// claimRulesReview refuses a review seat to the implementing session and to
// its token while the implement claim is live, and to the session alone after
// the release: a token is compared only with the identities that order rows
// hold now, and a session also with earlier claim events
// (component-work-orders rule 4).
func claimRulesReview(t *testing.T, x Fixture) {
	order := newAggregateOrder(t, x)
	implement := claimRulesAdmit(t, x, "the implement claim", order, claimRulesClaim("S1", "T1"))
	round := func(t *testing.T, taskID string) []core.WorkOrder {
		t.Helper()
		jobs, seats := reviewRound(taskID, 1)
		requireOK(t, CreateReviewRound(x.Context, x.Backend, taskID, jobs, seats))
		return seats
	}
	seats := round(t, order.TaskID)

	t.Run("LiveReview", func(t *testing.T) {
		if stored := storedOrder(t, x, order); stored.State != core.WorkOrderClaimed || stored.SessionID != implement.SessionID || stored.ClientTokenHash == "" {
			t.Fatalf("the implement order is %s by %q, want the live claim of S1 and T1", stored.State, stored.SessionID)
		}
		claimRulesRefuseClaim(t, x, "a seat claim with the live implementer's session alone", seats[0], claimRulesClaim("S1", "live-new"), store.RefusalReviewNotIndependent)
		claimRulesRefuseClaim(t, x, "a seat claim with the live implementer's token alone", seats[0], claimRulesClaim("live-new", "T1"), store.RefusalReviewNotIndependent)
		claimRulesAdmit(t, x, "an independent seat claim beside the live implementer", seats[1], claimRulesClaim("live-peer", "live-peer"))
	})

	t.Run("PastReview", func(t *testing.T) {
		requirePast := func(t *testing.T, past core.WorkOrder) {
			t.Helper()
			record := claimRulesRead(t, x, past.TaskID)
			if stored := record.order(t, past.ID); stored.State != core.WorkOrderQueued || stored.SessionID != "" || stored.ClientTokenHash != "" {
				t.Fatalf("the released order is %s by %q with a token hash of %d characters, want no identity", stored.State, stored.SessionID, len(stored.ClientTokenHash))
			}
			for _, event := range record.Events {
				if event.Kind != "work_order.claimed" || event.JobID != past.JobID {
					continue
				}
				if payload := lifecycleRulesPayload(t, event); payload["session_id"] == past.SessionID {
					return
				}
			}
			t.Fatalf("no claim event keeps the session %s", past.SessionID)
		}
		claimRulesRelease(t, x, implement)
		requirePast(t, implement)
		claimRulesRefuseClaim(t, x, "a seat claim with the past implementer's session", seats[0], claimRulesClaim("S1", "past-new"), store.RefusalReviewNotIndependent)
		seat := claimRulesAdmit(t, x, "a seat claim with the past implementer's token", seats[0], claimRulesClaim("past-new", "T1"))

		// A seat's own earlier session does not exclude it.
		claimRulesRelease(t, x, seat)
		claimRulesRecover(t, x, seat)
		claimRulesAdmit(t, x, "a seat's second claim with its own earlier session", seats[0], claimRulesClaim("past-new", "past-own"))

		// Independence is judged inside one task.
		elsewhere := round(t, newAggregateTask(t, x, core.StageReview).ID)
		claimRulesAdmit(t, x, "a seat claim of another task with the implementer's session", elsewhere[0], claimRulesClaim("S1", "elsewhere"))

		// A released peer seat of the same round counts as the implementer did.
		peers := round(t, newAggregateTask(t, x, core.StageReview).ID)
		peer := claimRulesAdmit(t, x, "the peer seat's claim", peers[0], claimRulesClaim("S2", "T2"))
		claimRulesRelease(t, x, peer)
		requirePast(t, peer)
		claimRulesRefuseClaim(t, x, "a seat claim with a past peer's session", peers[1], claimRulesClaim("S2", "peer-new"), store.RefusalReviewNotIndependent)
		claimRulesAdmit(t, x, "a seat claim with a past peer's token", peers[1], claimRulesClaim("peer-new", "T2"))
	})
}

// claimRulesAuthor lets the session that wrote the plan implement it, and
// refuses that session and its token the task's risk order
// (req-delegated-execution REQ-2; req-risk-based-review).
func claimRulesAuthor(t *testing.T, x Fixture) {
	task := newCompanionRiskTask(t, x)
	requireOK(t, ProjectTaskNextStage(x.Context, x.Backend, task.ID, core.StageSpec))
	task.NextStage = core.StageSpec
	author := claimRulesClaim("author", "author")
	plan := claimRulesAdmit(t, x, "the plan claim", seedQueuedTaskOrder(t, x, task, task.CreatedAt, task.CreatedAt), author)
	claimRulesRelease(t, x, plan)
	requireOK(t, ProjectTaskNextStage(x.Context, x.Backend, task.ID, core.StageImplement))

	t.Run("Risk", func(t *testing.T) {
		risk := companionRiskOrder(t, x, task)
		for _, row := range []struct {
			what  string
			claim core.WorkOrderClaim
		}{
			{"a risk claim with the plan author's session", claimRulesClaim("author", "risk-new")},
			{"a risk claim with the plan author's token", claimRulesClaim("risk-new", "author")},
		} {
			claimRulesRefuse(t, x, row.what, task.ID, func() error {
				_, err := ClaimWorkOrder(x.Context, x.Backend, risk.ID, row.claim)
				return err
			}, claimRulesIs(store.ErrRiskOrderNotIndependent))
		}
		claimRulesAdmit(t, x, "an independent risk claim", risk, claimRulesClaim("risk-independent", "risk-independent"))
	})

	implement := claimRulesAdmit(t, x, "the plan author's implement claim", newCompanionRiskImplementOrder(t, x, task), author)
	if implement.AttemptID == plan.AttemptID || implement.SessionID != plan.SessionID {
		t.Fatalf("the author's implement claim has attempt %q and session %q, want a new attempt after %q by the same session", implement.AttemptID, implement.SessionID, plan.AttemptID)
	}
}

// claimRulesPreemptStates refuses to preempt an order that no session holds
// because it ended or waits for a review.
func claimRulesPreemptStates(t *testing.T, x Fixture, cancelled core.WorkOrder) {
	for _, row := range []struct {
		state core.WorkOrderState
		stage core.Stage
		reach func(t *testing.T, claimed core.WorkOrder)
	}{
		{core.WorkOrderTimedOut, core.StageImplement, func(t *testing.T, claimed core.WorkOrder) {
			tickTask(t, x, claimed.TaskID, claimed.ExecutionDeadline.Add(time.Second))
		}},
		{core.WorkOrderSubmitted, core.StageImplement, func(t *testing.T, claimed core.WorkOrder) {
			claimed.State = core.WorkOrderSubmitted
			requireOK(t, UpdateWorkOrder(x.Context, x.Backend, claimed))
		}},
		{core.WorkOrderCompleted, core.StageVerify, func(t *testing.T, claimed core.WorkOrder) {
			claimed.State = core.WorkOrderCompleted
			requireOK(t, UpdateWorkOrder(x.Context, x.Backend, claimed, core.WorkOrderCmdSubmitVerification))
		}},
		{core.WorkOrderCancelled, core.StageImplement, nil},
	} {
		t.Run(string(row.state), func(t *testing.T) {
			order := cancelled
			if row.reach == nil {
				claimRulesRequireRetired(t, x, order)
			} else {
				order = newAggregateOrder(t, x, row.stage)
				first, second := "preempt-first-"+string(row.state), "preempt-second-"+string(row.state)
				claimRulesPreemptLive(t, x, claimRulesAdmit(t, x, "the claim before the preempt", order, claimRulesClaim(first, first)))
				row.reach(t, claimRulesAdmit(t, x, "the claim after the preempt", order, claimRulesClaim(second, second)))
			}
			if stored := storedOrder(t, x, order); stored.State != row.state {
				t.Fatalf("stored order is %s, want %s", stored.State, row.state)
			}
			claimRulesRefuse(t, x, "a preempt of a "+string(row.state)+" order", order.TaskID, func() error { return claimRulesPreempt(x, order) }, claimRulesIs(store.ErrWorkOrderPreemptConflict))
		})
	}
}

// claimRulesPinned is a full set of pins in which no value repeats another
// pin's value.
func claimRulesPinned() ClaimRulePins {
	return ClaimRulePins{Model: "pinned-model", Harness: "pinned-harness", Effort: "high", HarnessConfig: &core.HarnessSnapshot{
		Name: "pinned-harness-config", MCPTransport: "http", MCPAttachment: "config", Command: []string{"pinned", "exec"}, ModelArgs: []string{"--model"},
		DefaultModelSentinels: []string{"default"}, EffortArgs: map[string][]string{"high": {"--effort", "high"}}, Effort: "high", EffortArgv: []string{"--effort", "high"},
		ProbeCommand: []string{"pinned", "--version"}, ProbeTimeoutText: "10s", StallTimeoutText: "20m",
	}}
}

// claimRulesPinFaults compares the four pins one by one.
func claimRulesPinFaults(got, want ClaimRulePins) []string {
	var faults []string
	for _, pin := range []struct {
		name      string
		got, want any
	}{
		{"model", got.Model, want.Model}, {"harness", got.Harness, want.Harness}, {"effort", got.Effort, want.Effort}, {"harness configuration", got.HarnessConfig, want.HarnessConfig},
	} {
		if !reflect.DeepEqual(pin.got, pin.want) {
			faults = append(faults, fmt.Sprintf("%s pin = %+v, want %+v", pin.name, pin.got, pin.want))
		}
	}
	return faults
}

// claimRulesRequirePins checks the raw pins and the order that the stored
// read returns.
func claimRulesRequirePins(t *testing.T, x Fixture, what string, order core.WorkOrder, want ClaimRulePins) {
	t.Helper()
	if faults := claimRulesPinFaults(x.StoredClaimRulePins(t, x.Context, order.ID), want); len(faults) > 0 {
		t.Fatalf("%s: stored %s", what, strings.Join(faults, "; "))
	}
	stored := storedOrder(t, x, order)
	read := ClaimRulePins{stored.RequiredModel, stored.RequiredHarness, stored.RequiredEffort, stored.RequiredHarnessConfig}
	if faults := claimRulesPinFaults(read, want); len(faults) > 0 {
		t.Fatalf("%s: the stored read returns %s", what, strings.Join(faults, "; "))
	}
}

// claimRulesPins proves which acts keep the four execution pins of an order
// and which clear them. It judges every act by the stored pins, never by an
// event name (component-work-orders rule 9).
func claimRulesPins(t *testing.T, x Fixture, revision claimRulesRevision) {
	st, ctx := x.Backend, x.Context
	pinned, cleared := claimRulesPinned(), ClaimRulePins{}
	current := func(t *testing.T, order core.WorkOrder, state core.WorkOrderState) core.WorkOrder {
		t.Helper()
		stored := storedOrder(t, x, order)
		if stored.State != state {
			t.Fatalf("stored order is %s, want %s", stored.State, state)
		}
		return stored
	}
	// claim takes the order with a session of its own.
	sessions := 0
	claim := func(t *testing.T, order core.WorkOrder) {
		t.Helper()
		sessions++
		session := fmt.Sprintf("pins-%d", sessions)
		claimRulesAdmit(t, x, "the claim of a pinned order", order, claimRulesClaim(session, session))
	}
	release := func(t *testing.T, order core.WorkOrder) {
		t.Helper()
		claimRulesRelease(t, x, current(t, order, core.WorkOrderClaimed))
	}
	normalize := func(t *testing.T, order core.WorkOrder) {
		t.Helper()
		current(t, order, core.WorkOrderStale)
		if acted := tickTask(t, x, order.TaskID, time.Now().UTC()); acted != 1 {
			t.Fatalf("normalizing tick acted %d times, want 1", acted)
		}
		current(t, order, core.WorkOrderQueued)
		if n := claimRulesRead(t, x, order.TaskID).count("work_order.redispatched", order.JobID); n != 1 {
			t.Fatalf("normalization left %d redispatched events, want 1", n)
		}
	}
	stale := func(t *testing.T, order core.WorkOrder) { seedStoredStale(t, x, order, false, time.Time{}) }

	type step struct {
		name string
		// ready brings the order to the state the act starts from. The case
		// then seeds all four pins and reads them back before the act.
		ready func(*testing.T, core.WorkOrder)
		act   func(*testing.T, core.WorkOrder)
		want  ClaimRulePins
	}
	for _, row := range []struct {
		name  string
		steps []step
		// reclaim ends the row with a claim of the cleared order.
		reclaim bool
	}{
		{name: "ClaimRenewReleaseRecover", reclaim: true, steps: []step{
			{name: "a claim", act: claim, want: pinned},
			{name: "a renewal", want: pinned, act: func(t *testing.T, order core.WorkOrder) {
				held := current(t, order, core.WorkOrderClaimed)
				_, err := RenewWorkerClaim(ctx, st, order.ID, "", held.SessionID, 90*time.Minute)
				requireOK(t, err)
				if renewed := current(t, order, core.WorkOrderClaimed); renewed.AttemptID != held.AttemptID || !renewed.LeaseExpiresAt.After(held.LeaseExpiresAt) {
					t.Fatalf("renewal stored attempt %q until %s, want attempt %q past %s", renewed.AttemptID, renewed.LeaseExpiresAt, held.AttemptID, held.LeaseExpiresAt)
				}
			}},
			{name: "a release", act: release, want: cleared},
			{name: "a person's recovery of a stopped order", want: cleared, act: func(t *testing.T, order core.WorkOrder) {
				if stopped := current(t, order, core.WorkOrderQueued); !stopped.RetrySuppressed {
					t.Fatal("the released order is not stopped")
				}
				claimRulesRecover(t, x, order)
			}},
		}},
		{name: "LeaseExpiry", steps: []step{{name: "a lease expiry", ready: claim, want: cleared, act: func(t *testing.T, order core.WorkOrder) {
			held := current(t, order, core.WorkOrderClaimed)
			at := held.LeaseExpiresAt.Add(time.Second)
			if !at.Before(held.ExecutionDeadline) {
				t.Fatalf("the lease ends at %s and the execution at %s, want the lease first", held.LeaseExpiresAt, held.ExecutionDeadline)
			}
			tickTask(t, x, order.TaskID, at)
			if expired := current(t, order, core.WorkOrderQueued); expired.LastAttemptID != held.AttemptID || expired.LastAttemptOutcome != core.WorkOrderOutcomeExpired {
				t.Fatalf("expiry stored attempt %q with outcome %q, want attempt %q expired", expired.LastAttemptID, expired.LastAttemptOutcome, held.AttemptID)
			}
		}}}},
		{name: "Preempt", reclaim: true, steps: []step{{name: "a preempt of a live claim", ready: claim, want: cleared, act: func(t *testing.T, order core.WorkOrder) {
			claimRulesPreemptLive(t, x, current(t, order, core.WorkOrderClaimed))
		}}}},
		{name: "RecoverTimedOut", steps: []step{{name: "a person's recovery of a timed-out order", want: cleared, ready: func(t *testing.T, order core.WorkOrder) {
			claim(t, order)
			tickTask(t, x, order.TaskID, current(t, order, core.WorkOrderClaimed).ExecutionDeadline.Add(time.Second))
		}, act: func(t *testing.T, order core.WorkOrder) {
			current(t, order, core.WorkOrderTimedOut)
			claimRulesRecover(t, x, order)
		}}}},
		{name: "StaleNormalized", steps: []step{{name: "the legacy stale normalization", ready: stale, act: normalize, want: pinned}}},
		{name: "StaleRedispatch", steps: []step{
			{name: "a refused standalone redispatch", ready: stale, want: pinned, act: func(t *testing.T, order core.WorkOrder) {
				current(t, order, core.WorkOrderStale)
				projected, err := st.GetWorkOrder(ctx, order.ID)
				requireOK(t, err)
				if projected.State != core.WorkOrderQueued {
					t.Fatalf("a read shows the stored stale order as %s, want queued", projected.State)
				}
				claimRulesRefuse(t, x, "a standalone redispatch of a stored stale order", order.TaskID, func() error {
					_, err := RedispatchWorkOrder(ctx, st, order.ID, time.Hour)
					return err
				}, claimRulesCode(core.OrderNotStaleCode))
				current(t, order, core.WorkOrderStale)
			}},
			{name: "the normalization after the refusal", act: normalize, want: pinned},
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			order := newAggregateOrder(t, x)
			for _, step := range row.steps {
				if step.ready != nil {
					step.ready(t, order)
				}
				x.SeedClaimRulePins(t, ctx, order.ID, pinned)
				if faults := claimRulesPinFaults(x.StoredClaimRulePins(t, ctx, order.ID), pinned); len(faults) > 0 {
					t.Fatalf("before %s: %s", step.name, strings.Join(faults, "; "))
				}
				step.act(t, order)
				claimRulesRequirePins(t, x, "after "+step.name, order, step.want)
			}
			if row.reclaim {
				claim(t, order)
				claimRulesRequirePins(t, x, "after the next claim", order, cleared)
			}
		})
	}
	t.Run("PlanRevision", func(t *testing.T) {
		if faults := claimRulesPinFaults(revision.before, pinned); len(faults) > 0 {
			t.Fatalf("before the plan revision request: %s", strings.Join(faults, "; "))
		}
		if faults := claimRulesPinFaults(revision.now, cleared); len(faults) > 0 {
			t.Fatalf("after the plan revision request: stored %s", strings.Join(faults, "; "))
		}
		claimRulesRequirePins(t, x, "after the plan revision request", revision.order, cleared)
	})
}
