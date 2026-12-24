package singlestore

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// answerRace is one stopped order, alone or as a review seat, and the act by
// which a person answers it.
type answerRace struct {
	*clockRace
	// audit is the one event kind that each successful act writes.
	audit string
	act   func(ctx context.Context, request string) error
	// refused reports the answer that a recovery gets when nothing is left to
	// recover.
	refused func(error) bool
}

func (a *answerRace) ask(t *testing.T) {
	t.Helper()
	a.claim(t, time.Hour, 2*time.Hour)
	if _, err := storetest.ReleaseWorkerClaim(a.ctx, a.st, a.order, "worker", core.WorkOrderRelease{SessionID: "race-session", Reason: core.WorkOrderReleaseReasonOperatorCheckpointReached,
		Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased, Checkpoint: &core.WorkOrderCheckpoint{DecisionRequest: "Which provider should the export use?"}}); err != nil {
		t.Fatal(err)
	}
	if stopped := a.read(t, core.WorkOrderQueued); !stopped.Checkpoint.Open() || !stopped.RetrySuppressed {
		t.Fatalf("release stored %+v, want an open question", stopped)
	}
}

func newAnsweredOrderRace(t *testing.T, st *Store) *answerRace {
	t.Helper()
	a := &answerRace{clockRace: newClockRace(t, st), audit: "work_order.redispatched", refused: func(err error) bool { return core.RefusalCodeOf(err) != "" && !errors.Is(err, store.ErrRetryable) }}
	a.act = func(ctx context.Context, request string) error {
		_, err := storetest.RecoverWorkOrder(ctx, st, a.order, request, time.Hour)
		return err
	}
	a.ask(t)
	return a
}

func newAnsweredRoundRace(t *testing.T, st *Store) *answerRace {
	t.Helper()
	a := &answerRace{clockRace: newClockRace(t, st), audit: "review.round_recovered", refused: func(err error) bool { return errors.Is(err, store.ErrReviewRetryConflict) }}
	a.act = func(ctx context.Context, request string) error {
		_, err := storetest.RecoverInterruptedReviewRound(ctx, st, store.InterruptedReviewRecoveryRequest{TaskID: a.taskID, RequestID: request, Round: 1}, time.Hour)
		return err
	}
	now := time.Now().UTC()
	a.order = a.taskID + "-review"
	if err := storetest.CreateReviewRound(a.ctx, st, a.taskID, []core.Job{{ID: a.order, TaskID: a.taskID, Stage: core.StageReview, State: core.JobPending}},
		[]core.WorkOrder{{ID: a.order, TaskID: a.taskID, JobID: a.order, Stage: core.StageReview, ReviewRound: 1, ReviewSeat: 1, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	a.ask(t)
	return a
}

// newAnsweredWaitRace answers by a recovery that also makes the task wait for
// another one, which takes more locks before the order rows. That act needs a
// person with an account and a role.
func newAnsweredWaitRace(t *testing.T, st *Store) *answerRace {
	t.Helper()
	a := newAnsweredOrderRace(t, st)
	const token = "answer-race-bootstrap"
	if _, err := st.BootstrapIdentity(a.ctx, config.FirstOperatorIdentity{OrganizationName: "Answer race", Email: "owner@example.test", DisplayName: "Owner"}, token); err != nil {
		t.Fatal(err)
	}
	owner, err := st.VerifyPersonalAccessToken(a.ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	asOwner := func(ctx context.Context) context.Context {
		ctx = store.WithCredential(ctx, core.AuthenticatedCredential{ID: "bootstrap", OwnerUserID: owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator})
		return store.WithActor(ctx, store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorHuman})
	}
	if caller, callerErr := st.GetCallerIdentity(asOwner(a.ctx), owner.ID, clockRaceWorkspace); callerErr != nil || caller.Role != core.WorkspaceRoleOperator {
		if _, err = st.GrantWorkspaceRole(asOwner(a.ctx), owner.Email, clockRaceWorkspace, core.WorkspaceRoleOperator); err != nil {
			t.Fatal(err)
		}
	}
	target := core.NewTaskID()
	if err = st.CreateTask(a.ctx, core.Task{ID: target, Workspace: clockRaceWorkspace, Repo: "repo", BaseBranch: "main", Branch: "conveyor/task-" + target, Title: target, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	a.act = func(ctx context.Context, request string) error {
		_, err := storetest.RecoverWorkOrderWithDirection(store.WithRecoveryWait(asOwner(ctx), target), st, a.order, request, "Needs the fix.", time.Hour)
		return err
	}
	return a
}

func answerRacePerson(ctx context.Context, name string) context.Context {
	return store.WithActor(ctx, store.Actor{ID: "user:" + name, Role: core.ActorHuman})
}

// overlap starts the second person's recovery while the first one holds what
// it read and has written nothing. A commit that spans partitions opens the
// same window: the task lock is free, and the first answer is not visible yet.
// With the row lock, the server reports the second recovery blocked. On the old
// read, both hold the unanswered stop. The first one then finishes before the
// second one goes on, so no timing decides the outcome.
func (a *answerRace) overlap(t *testing.T, oldRead bool) (errFirst, errSecond error) {
	t.Helper()
	ctx := a.withoutTaskOperationLock(a.ctx)
	// A failed step still ends both recoveries before the next case starts.
	var running sync.WaitGroup
	defer running.Wait()
	start := func(name string) (read, done <-chan error, resume func()) {
		reached, finished, gate := make(chan error, 1), make(chan error, 1), make(chan struct{})
		observed := observeClockOrderReads(answerRacePerson(ctx, name), &clockOrderReadObserver{unlockedRead: oldRead, read: func(point clockOrderRead) {
			if point == clockOrderReadOperator {
				reached <- errors.New("it read the order")
				<-gate
			}
		}})
		running.Add(1)
		go func() {
			defer running.Done()
			finished <- a.act(observed, "answer-"+name)
		}()
		return reached, finished, sync.OnceFunc(func() { close(gate) })
	}
	await := func(read, done <-chan error, what string) {
		t.Helper()
		select {
		case <-read:
		case err := <-done:
			t.Fatalf("%s finished without reading the order: %v", what, err)
		case <-a.ctx.Done():
			t.Fatalf("%s never read the order: %v", what, a.ctx.Err())
		}
	}
	firstRead, firstDone, letFirstGo := start("first")
	defer letFirstGo()
	await(firstRead, firstDone, "the first recovery")
	secondRead, secondDone, letSecondGo := start("second")
	defer letSecondGo()
	if oldRead {
		await(secondRead, secondDone, "the second recovery")
	} else {
		a.awaitWaiting(t, secondRead, "SELECT id FROM work_orders WHERE workspace_id=", a.taskID, "FOR UPDATE")
	}
	letFirstGo()
	errFirst = a.finish(t, firstDone, "the first recovery")
	letSecondGo()
	return errFirst, a.finish(t, secondDone, "the second recovery")
}

// audits returns the acts of the race's audit kind in order.
func (a *answerRace) audits(t *testing.T) []core.Event {
	t.Helper()
	events, err := a.st.ListEvents(a.ctx, a.taskID)
	if err != nil {
		t.Fatal(err)
	}
	var out []core.Event
	for _, event := range events {
		if event.Kind == a.audit {
			out = append(out, event)
		}
	}
	return out
}

// TestAnsweredStopOverlappingRecoveriesIntegration proves that a second
// person's recovery never replaces the first answer. The control runs the same
// steps on the read without the row lock and shows the replaced answer, so the
// barrier does reach the window.
func TestAnsweredStopOverlappingRecoveriesIntegration(t *testing.T) {
	st := integrationStore(t)
	for _, path := range []struct {
		name string
		seed func(*testing.T, *Store) *answerRace
	}{{"order", newAnsweredOrderRace}, {"round", newAnsweredRoundRace}} {
		t.Run(path.name+"/control old read", func(t *testing.T) {
			integrationStore(t)
			a := path.seed(t, st)
			errFirst, errSecond := a.overlap(t, true)
			if errFirst != nil || errSecond != nil {
				t.Fatalf("recoveries on the old read: first=%v second=%v, want both to write", errFirst, errSecond)
			}
			if acts, got := a.audits(t), a.read(t, core.WorkOrderQueued).Checkpoint.Answer; len(acts) != 2 || got == nil || got.ActorID != "user:second" {
				t.Fatalf("old read left %d acts and answer %+v, want two acts and the second person", len(acts), got)
			}
		})
		t.Run(path.name+"/locked read", func(t *testing.T) {
			integrationStore(t)
			a := path.seed(t, st)
			errFirst, errSecond := a.overlap(t, false)
			if errFirst != nil {
				t.Fatalf("the first recovery: %v", errFirst)
			}
			if !a.refused(errSecond) {
				t.Fatalf("the second recovery err=%v, want a refusal because the stop is answered", errSecond)
			}
			acts, stored := a.audits(t), a.read(t, core.WorkOrderQueued)
			if len(acts) != 1 || acts[0].ActorID != "user:first" {
				t.Fatalf("recovery acts=%+v, want one by the first person", acts)
			}
			answer := stored.Checkpoint.Answer
			if answer == nil || answer.ActorID != "user:first" || !answer.At.Equal(acts[0].At) || stored.Checkpoint.DecisionRequest != "Which provider should the export use?" {
				t.Fatalf("answer=%+v on %+v, want the first person at %s", answer, stored.Checkpoint, acts[0].At)
			}
		})
	}
}

// TestAnsweredStopRecoveryRetryableIntegration holds the order rows until the
// bounded wait of each command runs out. The command returns the retryable
// error and writes nothing. The same request then does its whole act.
func TestAnsweredStopRecoveryRetryableIntegration(t *testing.T) {
	previous := clockOrderLockWait
	clockOrderLockWait = 500 * time.Millisecond
	t.Cleanup(func() { clockOrderLockWait = previous })
	st := integrationStore(t)
	for _, path := range []struct {
		name string
		seed func(*testing.T, *Store) *answerRace
	}{
		{"order", newAnsweredOrderRace},
		{"round", newAnsweredRoundRace},
		{"redispatch", func(t *testing.T, st *Store) *answerRace {
			a := newAnsweredOrderRace(t, st)
			a.act = func(ctx context.Context, _ string) error {
				_, err := storetest.RedispatchWorkOrder(ctx, st, a.order, time.Hour)
				return err
			}
			return a
		}},
		{"order that waits for a task", newAnsweredWaitRace},
	} {
		t.Run(path.name, func(t *testing.T) {
			integrationStore(t)
			a := path.seed(t, st)
			person := answerRacePerson(a.ctx, "first")
			before := a.snapshot(t)
			holder, err := st.db.BeginTx(a.ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer holder.Rollback()
			var held string
			if err = holder.QueryRowContext(a.ctx, `SELECT id FROM work_orders WHERE workspace_id=? AND id=? FOR UPDATE`, clockRaceWorkspace, a.order).Scan(&held); err != nil {
				t.Fatal(err)
			}
			if err = a.act(person, "answer"); !errors.Is(err, store.ErrRetryable) {
				t.Fatalf("recovery while the order rows are held err=%v, want %v", err, store.ErrRetryable)
			}
			if after := a.snapshot(t); after != before {
				t.Fatalf("a retryable recovery wrote\nbefore %s\nafter  %s", before, after)
			}
			if err = holder.Rollback(); err != nil {
				t.Fatal(err)
			}
			err = a.act(person, "answer")
			if path.name == "redispatch" {
				// A queued stop is not stale, so the command refuses after its read.
				if core.RefusalCodeOf(err) != core.OrderNotStaleCode {
					t.Fatalf("redispatch after the wait err=%v, want code %s", err, core.OrderNotStaleCode)
				}
				return
			}
			if err != nil {
				t.Fatalf("the repeated recovery: %v", err)
			}
			if stored, acts := a.read(t, core.WorkOrderQueued), a.audits(t); stored.Checkpoint.Open() || len(acts) != 1 || acts[0].ActorID != stored.Checkpoint.Answer.ActorID {
				t.Fatalf("the repeated recovery stored %+v with acts %+v, want one answer", stored.Checkpoint, acts)
			}
		})
	}
}

// snapshot freezes the task's rows and events as the public reads show them.
func (a *answerRace) snapshot(t *testing.T) string {
	t.Helper()
	task, err := a.st.GetTask(a.ctx, a.taskID)
	if err != nil {
		t.Fatal(err)
	}
	orders, err := a.st.ListTaskWorkOrdersStored(a.ctx, a.taskID)
	if err != nil {
		t.Fatal(err)
	}
	events, err := a.st.ListEvents(a.ctx, a.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if len(orders) == 0 || len(events) == 0 || reflect.DeepEqual(task, core.Task{}) {
		t.Fatalf("snapshot read %d orders and %d events", len(orders), len(events))
	}
	raw, err := json.Marshal([]any{task, orders, events, a.ledgerRows(t)})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
