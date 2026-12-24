package store

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"reflect"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func recoveryPolicy(bound int, window time.Duration) config.RecoveryPolicy {
	policy := config.DefaultRecoveryPolicy()
	policy.AutomaticRecoveries = bound
	policy.Window = window
	policy.WindowText = window.String()
	return policy
}

func TestDecideAutomaticRecovery(t *testing.T) {
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	window := 24 * time.Hour
	policy := recoveryPolicy(2, window)
	due := now.Add(-time.Minute)
	future := now.Add(time.Minute)
	queued := func(order core.WorkOrder) core.WorkOrder {
		order.State = core.WorkOrderQueued
		return order
	}
	cases := []struct {
		name   string
		task   core.Task
		order  core.WorkOrder
		policy config.RecoveryPolicy
		now    time.Time
		want   configKind
	}{}
	_ = cases
	_ = queued
	_ = due
	_ = future
	_ = policy
	type row struct {
		name   string
		task   core.Task
		order  core.WorkOrder
		policy config.RecoveryPolicy
		now    time.Time
		want   AutomaticRecoveryKind
		at     time.Time
		number int
	}
	running := core.Task{State: core.TaskRunning}
	base := func(state core.WorkOrderState) core.WorkOrder {
		return core.WorkOrder{ID: "order", State: state, QueueEnteredAt: now.Add(-time.Hour)}
	}
	rows := []row{
		{name: "awaiting human", task: core.Task{State: core.TaskAwaiting}, order: base(core.WorkOrderTimedOut), policy: policy, now: now, want: AutomaticRecoveryNone},
		{name: "approved", task: core.Task{State: core.TaskApproved}, order: base(core.WorkOrderTimedOut), policy: policy, now: now, want: AutomaticRecoveryNone},
		{name: "merged", task: core.Task{State: core.TaskMerged}, order: base(core.WorkOrderTimedOut), policy: policy, now: now, want: AutomaticRecoveryNone},
		{name: "closed", task: core.Task{State: core.TaskClosed}, order: base(core.WorkOrderTimedOut), policy: policy, now: now, want: AutomaticRecoveryNone},
		{name: "live claim", task: running, order: func() core.WorkOrder {
			order := base(core.WorkOrderClaimed)
			order.LeaseExpiresAt = now.Add(time.Minute)
			order.NextAutomaticRecoveryAt = due
			return order
		}(), policy: policy, now: now, want: AutomaticRecoveryNone},
		{name: "zero lease claim", task: running, order: func() core.WorkOrder {
			order := base(core.WorkOrderClaimed)
			order.NextAutomaticRecoveryAt = due
			return order
		}(), policy: policy, now: now, want: AutomaticRecoveryNone},
		{name: "identical failure", task: running, order: func() core.WorkOrder {
			order := base(core.WorkOrderTimedOut)
			order.RetrySuppressionReason = core.IdenticalFailureSuppressionReason
			order.NextAutomaticRecoveryAt = due
			return order
		}(), policy: policy, now: now, want: AutomaticRecoveryNone},
		{name: "checkpoint reason", task: running, order: func() core.WorkOrder {
			order := base(core.WorkOrderTimedOut)
			order.RetrySuppressionReason = core.WorkOrderReleaseReasonOperatorCheckpointReached
			order.NextAutomaticRecoveryAt = due
			return order
		}(), policy: policy, now: now, want: AutomaticRecoveryNone},
		{name: "plan revision requested", task: running, order: func() core.WorkOrder {
			order := base(core.WorkOrderStale)
			order.RetrySuppressionReason = core.WorkOrderReleaseReasonPlanRevisionRequested
			order.NextAutomaticRecoveryAt = due
			return order
		}(), policy: policy, now: now, want: AutomaticRecoveryNone},
		{name: "superseded head", task: running, order: func() core.WorkOrder {
			order := base(core.WorkOrderTimedOut)
			order.RetrySuppressionReason = "superseded head"
			order.NextAutomaticRecoveryAt = due
			return order
		}(), policy: policy, now: now, want: AutomaticRecoveryNone},
		{name: "already exhausted", task: running, order: func() core.WorkOrder {
			order := base(core.WorkOrderTimedOut)
			order.RetrySuppressionReason = core.AutomaticRecoveryExhaustedReason
			order.NextAutomaticRecoveryAt = due
			return order
		}(), policy: policy, now: now, want: AutomaticRecoveryNone},
		{name: "checkpoint set", task: running, order: func() core.WorkOrder {
			order := base(core.WorkOrderTimedOut)
			order.Checkpoint = &core.WorkOrderCheckpoint{DecisionRequest: "wait"}
			order.NextAutomaticRecoveryAt = due
			return order
		}(), policy: policy, now: now, want: AutomaticRecoveryNone},
		{name: "recovery refusal", task: running, order: func() core.WorkOrder {
			order := base(core.WorkOrderTimedOut)
			order.RecoveryRefusal = "verify dispatch refused"
			order.NextAutomaticRecoveryAt = due
			return order
		}(), policy: policy, now: now, want: AutomaticRecoveryNone},
		{name: "bound zero", task: running, order: func() core.WorkOrder {
			order := base(core.WorkOrderTimedOut)
			order.NextAutomaticRecoveryAt = due
			return order
		}(), policy: recoveryPolicy(0, window), now: now, want: AutomaticRecoveryNone},
		// An agent's release with no decision request is a mechanical stop:
		// the first tick schedules its recovery after the backoff
		// (req-bounded-automatic-recovery AC-1.1, AC-1.6;
		// feature-stops-clear-themselves change 1; DEC-185(1)).
		{name: "ordinary release", task: running, order: func() core.WorkOrder {
			order := base(core.WorkOrderQueued)
			order.Stage = core.StageImplement
			order.LastAttemptOutcome = core.WorkOrderOutcomeReleased
			order.LastAttemptID = "attempt-1"
			order.RetrySuppressed = true
			return order
		}(), policy: policy, now: now, want: AutomaticRecoverySchedule, at: now.Add(time.Minute), number: 1},
		// Suppression alone is not a stop: an order with no released attempt
		// waits as it is.
		{name: "suppressed with no release", task: running, order: func() core.WorkOrder {
			order := base(core.WorkOrderQueued)
			order.RetrySuppressed = true
			order.NextAutomaticRecoveryAt = due
			return order
		}(), policy: policy, now: now, want: AutomaticRecoveryNone},
	}
	// A checkpoint release, a released review seat, a release that a plan
	// revision request made, and a release whose retry is not suppressed or
	// carries another reason stay out (req-bounded-automatic-recovery AC-2.1,
	// AC-2.2, AC-2.4; component-review invariant 29).
	plainRelease := func(mutate func(*core.WorkOrder)) core.WorkOrder {
		order := base(core.WorkOrderQueued)
		order.Stage = core.StageImplement
		order.LastAttemptOutcome = core.WorkOrderOutcomeReleased
		order.LastAttemptID = "attempt-1"
		order.RetrySuppressed = true
		order.NextAutomaticRecoveryAt = due
		if mutate != nil {
			mutate(&order)
		}
		return order
	}
	for _, excluded := range []struct {
		name   string
		mutate func(*core.WorkOrder)
	}{
		{"release with checkpoint", func(o *core.WorkOrder) {
			o.Checkpoint = &core.WorkOrderCheckpoint{DecisionRequest: "Which schema?"}
		}},
		{"release with authority checkpoint", func(o *core.WorkOrder) {
			o.Checkpoint = &core.WorkOrderCheckpoint{Class: core.WorkOrderCheckpointClassAuthorityConflict, DecisionRequest: "Confirm the revision?"}
		}},
		{"released review seat", func(o *core.WorkOrder) { o.Stage = core.StageReview }},
		{"release by plan revision request", func(o *core.WorkOrder) {
			o.RetrySuppressionReason = core.WorkOrderReleaseReasonPlanRevisionRequested
		}},
		{"release with identical failure", func(o *core.WorkOrder) {
			o.RetrySuppressionReason = core.IdenticalFailureSuppressionReason
		}},
		{"release already exhausted", func(o *core.WorkOrder) {
			o.RetrySuppressionReason = core.AutomaticRecoveryExhaustedReason
		}},
		{"release not suppressed", func(o *core.WorkOrder) { o.RetrySuppressed = false }},
		{"release refused by policy", func(o *core.WorkOrder) { o.RecoveryRefusal = "verify dispatch refused" }},
	} {
		rows = append(rows, row{name: excluded.name, task: running, order: plainRelease(excluded.mutate), policy: policy, now: now, want: AutomaticRecoveryNone})
	}
	rows = append(rows,
		row{name: "release bound zero", task: running, order: plainRelease(nil), policy: recoveryPolicy(0, window), now: now, want: AutomaticRecoveryNone},
		row{name: "release while awaiting human", task: core.Task{State: core.TaskAwaiting}, order: plainRelease(nil), policy: policy, now: now, want: AutomaticRecoveryNone},
		row{name: "released verify order", task: running, order: plainRelease(func(o *core.WorkOrder) { o.Stage = core.StageVerify }), policy: policy, now: now, want: AutomaticRecoveryRecover, number: 1},
	)
	// An order nobody has claimed since it entered the queue schedules and
	// counts nothing, however long it waited and whatever the retired queue
	// clock left on it. These rows replace the retired expectation that a
	// stale order schedules, redispatches, and exhausts like a timeout
	// (component-work-orders invariants 5 and 46; DEC-117(2)).
	waiting := base(core.WorkOrderQueued)
	waiting.QueueEnteredAt, waiting.QueueDeadline = now.Add(-48*time.Hour), now.Add(-24*time.Hour)
	waitingDue := waiting
	waitingDue.NextAutomaticRecoveryAt = due
	staleBound := base(core.WorkOrderStale)
	staleBound.AutomaticRecoveryCount = 2
	staleBound.AutomaticRecoveryWindowStartedAt = now.Add(-time.Hour)
	staleBound.NextAutomaticRecoveryAt = due
	staleDue := base(core.WorkOrderStale)
	staleDue.NextAutomaticRecoveryAt = due
	rows = append(rows,
		row{name: "waiting past the former queue deadline", task: running, order: waiting, policy: policy, now: now, want: AutomaticRecoveryNone},
		row{name: "waiting with a legacy schedule due", task: running, order: waitingDue, policy: policy, now: now, want: AutomaticRecoveryNone},
		row{name: "stale unscheduled", task: running, order: base(core.WorkOrderStale), policy: policy, now: now, want: AutomaticRecoveryNone},
		row{name: "stale due", task: running, order: staleDue, policy: policy, now: now, want: AutomaticRecoveryNone},
		row{name: "stale at bound", task: running, order: staleBound, policy: policy, now: now, want: AutomaticRecoveryNone},
	)
	for _, state := range []core.WorkOrderState{core.WorkOrderTimedOut} {
		state := state
		wantAct := AutomaticRecoveryRecover
		rows = append(rows,
			row{name: string(state) + " unscheduled", task: running, order: base(state), policy: policy, now: now, want: AutomaticRecoverySchedule, at: now.Add(time.Minute), number: 1},
			row{name: string(state) + " future", task: running, order: func() core.WorkOrder {
				order := base(state)
				order.NextAutomaticRecoveryAt = future
				return order
			}(), policy: policy, now: now, want: AutomaticRecoveryNone},
			row{name: string(state) + " due", task: running, order: func() core.WorkOrder {
				order := base(state)
				order.NextAutomaticRecoveryAt = due
				return order
			}(), policy: policy, now: now, want: wantAct, number: 1},
			row{name: string(state) + " at bound", task: running, order: func() core.WorkOrder {
				order := base(state)
				order.AutomaticRecoveryCount = 2
				order.AutomaticRecoveryWindowStartedAt = now.Add(-time.Hour)
				order.NextAutomaticRecoveryAt = due
				return order
			}(), policy: policy, now: now, want: AutomaticRecoveryExhausted, number: 2},
		)
	}
	expired := base(core.WorkOrderQueued)
	expired.LastAttemptOutcome = core.WorkOrderOutcomeExpired
	retryLimit := base(core.WorkOrderQueued)
	retryLimit.RetrySuppressed = true
	retryLimit.RetrySuppressionReason = core.AttemptRetriesExhaustedReason
	lostClaim := base(core.WorkOrderClaimed)
	lostClaim.LeaseExpiresAt = now.Add(-time.Second)
	for _, sample := range []struct {
		name  string
		order core.WorkOrder
	}{{"queued expired", expired}, {"queued retry limit", retryLimit}, {"expired lease claim", lostClaim}, {"queued plain release", plainRelease(func(o *core.WorkOrder) { o.NextAutomaticRecoveryAt = time.Time{} })}} {
		unscheduled := sample.order
		futureOrder := sample.order
		futureOrder.NextAutomaticRecoveryAt = future
		dueOrder := sample.order
		dueOrder.NextAutomaticRecoveryAt = due
		boundOrder := sample.order
		boundOrder.AutomaticRecoveryCount = 2
		boundOrder.AutomaticRecoveryWindowStartedAt = now.Add(-time.Hour)
		boundOrder.NextAutomaticRecoveryAt = due
		rows = append(rows,
			row{name: sample.name + " unscheduled", task: running, order: unscheduled, policy: policy, now: now, want: AutomaticRecoverySchedule, at: now.Add(time.Minute), number: 1},
			row{name: sample.name + " future", task: running, order: futureOrder, policy: policy, now: now, want: AutomaticRecoveryNone},
			row{name: sample.name + " due", task: running, order: dueOrder, policy: policy, now: now, want: AutomaticRecoveryRecover, number: 1},
			row{name: sample.name + " at bound", task: running, order: boundOrder, policy: policy, now: now, want: AutomaticRecoveryExhausted, number: 2},
		)
	}
	rows = append(rows,
		row{name: "delay second", task: running, order: func() core.WorkOrder {
			order := base(core.WorkOrderTimedOut)
			order.AutomaticRecoveryCount = 1
			order.AutomaticRecoveryWindowStartedAt = now.Add(-time.Hour)
			return order
		}(), policy: policy, now: now, want: AutomaticRecoverySchedule, at: now.Add(5 * time.Minute), number: 2},
		row{name: "delay third", task: running, order: func() core.WorkOrder {
			order := base(core.WorkOrderTimedOut)
			order.AutomaticRecoveryCount = 2
			order.AutomaticRecoveryWindowStartedAt = now.Add(-time.Hour)
			return order
		}(), policy: recoveryPolicy(10, window), now: now, want: AutomaticRecoverySchedule, at: now.Add(25 * time.Minute), number: 3},
		row{name: "delay cap", task: running, order: func() core.WorkOrder {
			order := base(core.WorkOrderTimedOut)
			order.AutomaticRecoveryCount = 3
			order.AutomaticRecoveryWindowStartedAt = now.Add(-time.Hour)
			return order
		}(), policy: recoveryPolicy(10, window), now: now, want: AutomaticRecoverySchedule, at: now.Add(time.Hour), number: 4},
		row{name: "window exact reset", task: running, order: func() core.WorkOrder {
			order := base(core.WorkOrderTimedOut)
			order.AutomaticRecoveryCount = 2
			order.AutomaticRecoveryWindowStartedAt = now.Add(-window)
			return order
		}(), policy: policy, now: now, want: AutomaticRecoverySchedule, at: now.Add(time.Minute), number: 1},
		row{name: "window not yet reset", task: running, order: func() core.WorkOrder {
			order := base(core.WorkOrderTimedOut)
			order.AutomaticRecoveryCount = 2
			order.AutomaticRecoveryWindowStartedAt = now.Add(-window + time.Nanosecond)
			order.NextAutomaticRecoveryAt = due
			return order
		}(), policy: policy, now: now, want: AutomaticRecoveryExhausted, number: 2},
		row{name: "bound one due", task: running, order: func() core.WorkOrder {
			order := base(core.WorkOrderTimedOut)
			order.NextAutomaticRecoveryAt = due
			return order
		}(), policy: recoveryPolicy(1, window), now: now, want: AutomaticRecoveryRecover, number: 1},
		row{name: "bound ten at bound", task: running, order: func() core.WorkOrder {
			order := base(core.WorkOrderTimedOut)
			order.AutomaticRecoveryCount = 10
			order.AutomaticRecoveryWindowStartedAt = now.Add(-time.Hour)
			order.NextAutomaticRecoveryAt = due
			return order
		}(), policy: recoveryPolicy(10, window), now: now, want: AutomaticRecoveryExhausted, number: 10},
	)
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			got := DecideAutomaticRecovery(row.policy, row.task, row.order, row.now)
			if got.Kind != row.want || got.Number != row.number || (!row.at.IsZero() && !got.At.Equal(row.at)) {
				t.Fatalf("got kind=%s at=%s number=%d want kind=%s at=%s number=%d", got.Kind, got.At, got.Number, row.want, row.at, row.number)
			}
		})
	}

	// The expired claim of an order whose stop a person answered.
	expiredOrder := func(checkpoint *core.WorkOrderCheckpoint) core.WorkOrder {
		order := base(core.WorkOrderQueued)
		order.Stage, order.LastAttemptOutcome, order.LastAttemptID, order.RetrySuppressed = core.StageImplement, core.WorkOrderOutcomeExpired, "attempt-2", true
		order.Checkpoint = checkpoint
		return order
	}
	question := core.WorkOrderCheckpoint{DecisionRequest: "Which provider?"}
	answered := question
	answered.Answer = &core.WorkOrderCheckpointAnswer{ActorID: "user:operator", At: now.Add(-time.Hour)}
	t.Run("AnsweredLease", func(t *testing.T) {
		order := expiredOrder(&answered)
		if !RecoverableStop(order, now) {
			t.Fatal("an answered stop still holds the expired order")
		}
		if got := DecideAutomaticRecovery(policy, running, order, now); got.Kind != AutomaticRecoverySchedule || got.Number != 1 || !got.At.Equal(now.Add(time.Minute)) {
			t.Fatalf("first tick=%+v, want the first backoff scheduled", got)
		}
		order.NextAutomaticRecoveryAt = future
		if got := DecideAutomaticRecovery(policy, running, order, now); got.Kind != AutomaticRecoveryNone {
			t.Fatalf("tick before the due time=%+v, want none", got)
		}
		if got := DecideAutomaticRecovery(policy, running, order, future); got.Kind != AutomaticRecoveryRecover || got.Number != 1 {
			t.Fatalf("due tick=%+v, want the first recovery", got)
		}
	})
	t.Run("OpenLease", func(t *testing.T) {
		if control := expiredOrder(&answered); !RecoverableStop(control, now) || DecideAutomaticRecovery(policy, running, control, now).Kind != AutomaticRecoverySchedule {
			t.Fatal("the answered control does not schedule")
		}
		stored := func(answer string) *core.WorkOrderCheckpoint {
			t.Helper()
			var checkpoint core.WorkOrderCheckpoint
			if err := json.Unmarshal([]byte(`{"decision_request":"Which provider?","answer":`+answer+`}`), &checkpoint); err != nil || checkpoint.DecisionRequest != question.DecisionRequest {
				t.Fatalf("checkpoint with answer %s read as %+v err=%v", answer, checkpoint, err)
			}
			return &checkpoint
		}
		if control := stored(string(core.JSONPayload(answered.Answer))); !reflect.DeepEqual(control, &answered) || control.Open() {
			t.Fatalf("a whole stored mark read as %+v, want %+v", control, answered)
		}
		for name, checkpoint := range map[string]*core.WorkOrderCheckpoint{
			"no mark":            &question,
			"null mark":          stored(`null`),
			"no actor":           stored(`{"at":"2026-10-12T08:00:00Z"}`),
			"blank actor":        stored(`{"actor_id":" ","at":"2026-10-12T08:00:00Z"}`),
			"no time":            stored(`{"actor_id":"user:operator"}`),
			"zero time":          stored(`{"actor_id":"user:operator","at":"0001-01-01T00:00:00Z"}`),
			"unreadable time":    stored(`{"actor_id":"user:operator","at":"soon"}`),
			"time in local form": stored(`{"actor_id":"user:operator","at":"2026-10-12T10:00:00+02:00"}`),
			"numeric actor":      stored(`{"actor_id":7,"at":"2026-10-12T08:00:00Z"}`),
			"mark of text":       stored(`"answered"`),
		} {
			for _, order := range []core.WorkOrder{expiredOrder(checkpoint), func() core.WorkOrder { o := expiredOrder(checkpoint); o.NextAutomaticRecoveryAt = due; return o }()} {
				if RecoverableStop(order, now) {
					t.Errorf("%s: the unanswered stop reads as recoverable", name)
				}
				if got := DecideAutomaticRecovery(policy, running, order, now); got.Kind != AutomaticRecoveryNone {
					t.Errorf("%s: decision=%+v, want none", name, got)
				}
			}
		}
	})
	t.Run("AnsweredGuards", func(t *testing.T) {
		if got := DecideAutomaticRecovery(policy, running, expiredOrder(&answered), now); got.Kind != AutomaticRecoverySchedule {
			t.Fatalf("control decision=%+v, want a schedule", got)
		}
		for name, tc := range map[string]struct {
			task   core.TaskState
			bound  int
			mutate func(*core.WorkOrder)
		}{
			"recovery refusal": {core.TaskRunning, 2, func(o *core.WorkOrder) { o.RecoveryRefusal = "verify dispatch refused" }},
			"live claim": {core.TaskRunning, 2, func(o *core.WorkOrder) {
				o.State, o.LeaseExpiresAt = core.WorkOrderClaimed, future
			}},
			"identical failure": {core.TaskRunning, 2, func(o *core.WorkOrder) { o.RetrySuppressionReason = core.IdenticalFailureSuppressionReason }},
			"new question":      {core.TaskRunning, 2, func(o *core.WorkOrder) { o.Checkpoint = &question }},
			"checkpoint reason": {core.TaskRunning, 2, func(o *core.WorkOrder) {
				o.RetrySuppressionReason = core.WorkOrderReleaseReasonOperatorCheckpointReached
			}},
			"already exhausted":  {core.TaskRunning, 2, func(o *core.WorkOrder) { o.RetrySuppressionReason = core.AutomaticRecoveryExhaustedReason }},
			"task at a gate":     {core.TaskAwaiting, 2, func(*core.WorkOrder) {}},
			"closed task":        {core.TaskClosed, 2, func(*core.WorkOrder) {}},
			"recovery is off":    {core.TaskRunning, 0, func(*core.WorkOrder) {}},
			"order never broken": {core.TaskRunning, 2, func(o *core.WorkOrder) { o.LastAttemptOutcome, o.RetrySuppressed = "", false }},
		} {
			order := expiredOrder(&answered)
			tc.mutate(&order)
			if got := DecideAutomaticRecovery(recoveryPolicy(tc.bound, window), core.Task{State: tc.task}, order, now); got.Kind != AutomaticRecoveryNone {
				t.Errorf("%s: decision=%+v, want none", name, got)
			}
		}
	})
}

// The mark names the person of the act once. It never changes the checkpoint
// that a receipt or an earlier read holds, and no other actor answers.
func TestAnswerCheckpoint(t *testing.T) {
	at := time.Date(2026, 12, 24, 9, 0, 0, 123456789, time.FixedZone("local", 3600))
	person := WithActor(context.Background(), Actor{ID: "user:operator", Role: core.ActorHuman})
	question := &core.WorkOrderCheckpoint{DecisionRequest: "Which provider?"}
	answered := AnswerCheckpoint(person, question, at)
	if answered.Open() || answered.Answer.ActorID != "user:operator" || !answered.Answer.At.Equal(at.Truncate(time.Microsecond)) || answered.Answer.At.Location() != time.UTC || answered.DecisionRequest != question.DecisionRequest {
		t.Fatalf("answered=%+v, want the question with the person and the UTC time", answered)
	}
	if question.Answer != nil {
		t.Fatal("the mark changed the shared question")
	}
	if again := AnswerCheckpoint(WithActor(context.Background(), Actor{ID: "user:other", Role: core.ActorHuman}), answered, at.Add(time.Hour)); again != answered {
		t.Fatalf("a second answer=%+v, want the first one kept", again)
	}
	if AnswerCheckpoint(person, nil, at) != nil {
		t.Fatal("an order without a question got an answer")
	}
	for name, actor := range map[string]Actor{"system": SystemActor("queue:o"), "agent": {ID: "agent", Role: core.ActorAgent}, "companion": core.CompanionActor("c", "u", ""), "unnamed person": {ID: " ", Role: core.ActorHuman}} {
		if got := AnswerCheckpoint(WithActor(context.Background(), actor), question, at); got != question || !got.Open() {
			t.Fatalf("%s answered the question: %+v", name, got)
		}
	}
	if released := ReleasedCheckpoint(answered); released.Answer != nil || !released.Open() || answered.Open() {
		t.Fatalf("a release kept the answer: %+v", released)
	}
}

// No command reaches the redispatch of a stale order any more, because a
// stored stale order reads as queued. The kept branch still tells a person's
// act from the clock's.
func TestRedispatchOrderLockedAnswersForAPersonOnly(t *testing.T) {
	now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	question := &core.WorkOrderCheckpoint{DecisionRequest: "Which provider?"}
	for _, automatic := range []bool{false, true} {
		m := NewMemory().(*memory)
		order := core.WorkOrder{ID: "o", TaskID: "t", JobID: "j", Stage: core.StageReview, State: core.WorkOrderStale, Checkpoint: question}
		m.tasks["t"], m.workOrders["o"] = core.Task{ID: "t", Workspace: "ws", State: core.TaskRunning}, order
		ctx := WithActor(WithWorkspace(context.Background(), "ws"), Actor{ID: "user:operator", Role: core.ActorHuman})
		got, err := m.redispatchOrderLocked(ctx, order, time.Hour, now, automatic, recoveryPolicy(2, time.Hour), "request")
		if err != nil || got.State != core.WorkOrderQueued {
			t.Fatalf("automatic=%v redispatch=%+v err=%v", automatic, got, err)
		}
		if got.Checkpoint.Open() != automatic || question.Answer != nil {
			t.Fatalf("automatic=%v left the question %+v, want an answer from the person alone", automatic, got.Checkpoint)
		}
	}
}

// The event names the delay of the next recovery number, also when the window
// ends sooner, and nothing when the bound is spent.
func TestNextAutomaticRecoveryRecord(t *testing.T) {
	at := time.Date(2026, 12, 24, 9, 0, 0, 1500, time.UTC)
	for _, tc := range []struct {
		bound, number int
		want          any
	}{{2, 1, "2026-12-24T09:05:00.000001Z"}, {10, 2, "2026-12-24T09:25:00.000001Z"}, {10, 9, "2026-12-24T10:00:00.000001Z"}, {2, 2, nil}, {1, 1, nil}} {
		if got := NextAutomaticRecoveryRecord(recoveryPolicy(tc.bound, time.Minute), tc.number, at); got != tc.want {
			t.Errorf("recovery %d of %d: next=%v want %v", tc.number, tc.bound, got, tc.want)
		}
	}
}

func TestAutomaticRecoveryDelay(t *testing.T) {
	if AutomaticRecoveryDelay(1) != time.Minute || AutomaticRecoveryDelay(2) != 5*time.Minute || AutomaticRecoveryDelay(3) != 25*time.Minute {
		t.Fatalf("series 1m=%s 5m=%s 25m=%s", AutomaticRecoveryDelay(1), AutomaticRecoveryDelay(2), AutomaticRecoveryDelay(3))
	}
	if AutomaticRecoveryDelay(4) != time.Hour || AutomaticRecoveryDelay(10) != time.Hour {
		t.Fatalf("cap n4=%s n10=%s", AutomaticRecoveryDelay(4), AutomaticRecoveryDelay(10))
	}
}

func TestStampAutomaticRecoveryRollsAtWindowEnd(t *testing.T) {
	now := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	window := 24 * time.Hour
	policy := recoveryPolicy(2, window)
	order := core.WorkOrder{AutomaticRecoveryCount: 2, AutomaticRecoveryWindowStartedAt: now.Add(-window)}
	number, start := StampAutomaticRecovery(&order, policy, now)
	if number != 1 || order.AutomaticRecoveryCount != 1 || !start.Equal(now) || !order.AutomaticRecoveryWindowStartedAt.Equal(now) {
		t.Fatalf("at window end number=%d count=%d start=%s window=%s", number, order.AutomaticRecoveryCount, start, order.AutomaticRecoveryWindowStartedAt)
	}
	original := now.Add(-window + time.Nanosecond)
	inside := core.WorkOrder{AutomaticRecoveryCount: 2, AutomaticRecoveryWindowStartedAt: original}
	number, start = StampAutomaticRecovery(&inside, policy, now)
	if number != 3 || inside.AutomaticRecoveryCount != 3 || !start.Equal(original) {
		t.Fatalf("inside window number=%d count=%d start=%s", number, inside.AutomaticRecoveryCount, start)
	}
}

func TestDecideAutomaticRecoveryProperty(t *testing.T) {
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	rng := rand.New(rand.NewPCG(261011, 4))
	states := []core.TaskState{core.TaskQueued, core.TaskRunning, core.TaskClaiming, core.TaskAwaiting, core.TaskApproved, core.TaskParked, core.TaskMerged, core.TaskClosed}
	stages := []core.Stage{core.StageSpec, core.StageImplement, core.StageVerify, core.StageReview}
	for range 200 {
		bound := rng.IntN(11)
		count := rng.IntN(12)
		window := time.Duration(rng.IntN(48)+1) * time.Hour
		started := now.Add(-time.Duration(rng.IntN(72)) * time.Hour)
		state := states[rng.IntN(len(states))]
		stage := stages[rng.IntN(len(stages))]
		policy := recoveryPolicy(bound, window)
		order := core.WorkOrder{State: core.WorkOrderTimedOut, Stage: stage, AutomaticRecoveryCount: count, AutomaticRecoveryWindowStartedAt: started, NextAutomaticRecoveryAt: now.Add(-time.Minute)}
		got := DecideAutomaticRecovery(policy, core.Task{State: state}, order, now)
		if state != core.TaskQueued && state != core.TaskRunning || core.TaskTerminal(state) {
			if got.Kind != AutomaticRecoveryNone {
				t.Fatalf("state %s kind=%s", state, got.Kind)
			}
			continue
		}
		inWindow := now.Before(started.Add(window))
		switch {
		case bound == 0 && got.Kind != AutomaticRecoveryNone:
			t.Fatalf("disabled kind=%s", got.Kind)
		case bound != 0 && !inWindow && got.Kind != AutomaticRecoveryRecover:
			t.Fatalf("expired window stage=%s kind=%s", stage, got.Kind)
		case bound != 0 && inWindow && count >= bound && got.Kind != AutomaticRecoveryExhausted:
			t.Fatalf("bound count=%d bound=%d kind=%s", count, bound, got.Kind)
		case bound != 0 && inWindow && count < bound && got.Kind != AutomaticRecoveryRecover:
			t.Fatalf("inside bound stage=%s kind=%s count=%d bound=%d", stage, got.Kind, count, bound)
		}
	}
}

type configKind = AutomaticRecoveryKind

// The decision reads a release that a plan revision request made as that
// cause, matched by order and attempt, and never writes the cause back. An
// earlier request does not hold back a later plain release of the same order
// (req-bounded-automatic-recovery AC-2.4).
func TestAutomaticRecoveryDecisionOrder(t *testing.T) {
	now := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	released := core.WorkOrder{ID: "o", TaskID: "t", Stage: core.StageImplement, State: core.WorkOrderQueued,
		LastAttemptOutcome: core.WorkOrderOutcomeReleased, LastAttemptID: "attempt-2", RetrySuppressed: true,
		LastFailureMessage: core.WorkOrderReleaseReasonPlanRevisionRequested, QueueEnteredAt: now.Add(-time.Hour)}
	requested := PlanRevisionAttempts{{WorkOrderID: "o", AttemptID: "attempt-2"}: {}}
	for _, tc := range []struct {
		name      string
		order     core.WorkOrder
		requested PlanRevisionAttempts
		marked    bool
	}{
		{"request of this attempt", released, requested, true},
		{"no request read", released, nil, false},
		{"earlier attempt's request", released, PlanRevisionAttempts{{WorkOrderID: "o", AttemptID: "attempt-1"}: {}}, false},
		{"another order's request", released, PlanRevisionAttempts{{WorkOrderID: "other", AttemptID: "attempt-2"}: {}}, false},
		{"recovered order", func() core.WorkOrder { o := released; o.LastAttemptOutcome = ""; return o }(), requested, false},
		{"verify order", func() core.WorkOrder { o := released; o.Stage = core.StageVerify; return o }(), requested, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := AutomaticRecoveryDecisionOrder(tc.order, tc.requested)
			if tc.order.RetrySuppressionReason != "" {
				t.Fatal("the decision copy changed the caller's order")
			}
			if marked := got.RetrySuppressionReason == core.WorkOrderReleaseReasonPlanRevisionRequested; marked != tc.marked {
				t.Fatalf("marked=%v want %v", marked, tc.marked)
			}
			decision := DecideAutomaticRecovery(recoveryPolicy(2, 24*time.Hour), core.Task{State: core.TaskRunning}, got, now)
			want := AutomaticRecoverySchedule
			if tc.marked || !PlainReleaseStop(tc.order) {
				want = AutomaticRecoveryNone
			}
			if decision.Kind != want {
				t.Fatalf("decision=%s want %s", decision.Kind, want)
			}
		})
	}
	// A plain release whose reason reads like a revision request is still a
	// plain release: only the request event names the cause.
	if got := DecideAutomaticRecovery(recoveryPolicy(2, 24*time.Hour), core.Task{State: core.TaskRunning}, AutomaticRecoveryDecisionOrder(released, nil), now); got.Kind != AutomaticRecoverySchedule {
		t.Fatalf("plain release with the revision words decision=%s", got.Kind)
	}
}

func TestPlanRevisionAttemptOf(t *testing.T) {
	event := core.Event{ID: 7, Kind: PlanRevisionRequestedEventKind, Payload: PlanRevisionRequestedPayload("o", "attempt-1", "s", "replan", 1)}
	if got, ok, err := PlanRevisionAttemptOf(event); err != nil || !ok || got != (PlanRevisionAttempt{WorkOrderID: "o", AttemptID: "attempt-1"}) {
		t.Fatalf("attempt=%+v ok=%v err=%v", got, ok, err)
	}
	if _, ok, err := PlanRevisionAttemptOf(core.Event{Kind: "work_order.released", Payload: event.Payload}); ok || err != nil {
		t.Fatalf("another kind ok=%v err=%v", ok, err)
	}
	if _, ok, err := PlanRevisionAttemptOf(core.Event{Kind: PlanRevisionRequestedEventKind, Payload: []byte(`{"work_order_id":"o"}`)}); ok || err != nil {
		t.Fatalf("no attempt ok=%v err=%v", ok, err)
	}
	if _, _, err := PlanRevisionAttemptOf(core.Event{ID: 9, Kind: PlanRevisionRequestedEventKind, Payload: []byte(`{`)}); err == nil {
		t.Fatal("an unreadable request event read as no request")
	}
}
