package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/notifications"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// ensureOps returns the subscription writes the log holds.
func (h *participationHarness) ensureOps() []string {
	return slices.DeleteFunc(h.log.snapshot(), func(op string) bool { return !strings.HasPrefix(op, "ensure ") })
}

// routedOrRead reports whether anything was routed or any task's
// subscriptions were read.
func (h *participationHarness) routedOrRead() bool {
	return h.jobs.count() != 0 || slices.ContainsFunc(h.log.snapshot(), func(op string) bool { return strings.HasPrefix(op, "list ") })
}

// TestUnchangedWritesSubscribeNobody runs, with mail on and off, each act
// whose request writes nothing: attaching the branch the task already uses,
// an empty context change, repeating a context proposal decision another
// person already made, replaying a dependency request by its request ID,
// and approving a bundle another person already approved. Each answers as
// it did before this rule and attempts no subscription, so a person who
// changed nothing is not subscribed (req-operator-notifications AC-5.4;
// component-operator-notifications invariant 17). first is the act that
// commits; its answer is the reference for a repeat of the same request.
func TestUnchangedWritesSubscribeNobody(t *testing.T) {
	type request struct{ token, method, path, body string }
	cases := []struct {
		name   string
		setup  func(h *participationHarness) (taskIDs []string, first *request, repeat request)
		status int
	}{
		{"attach the branch the task already uses", func(h *participationHarness) ([]string, *request, request) {
			task := h.task("branch", nil)
			return []string{task.ID}, nil, request{peerToken, http.MethodPost, "/v1/tasks/branch/branch", mustJSONText(h.t, map[string]string{"branch": task.Branch})}
		}, http.StatusOK},
		{"empty context change", func(h *participationHarness) ([]string, *request, request) {
			h.task("context", nil)
			return []string{"context"}, nil, request{peerToken, http.MethodPost, "/v1/tasks/context/context", `{}`}
		}, http.StatusOK},
		{"repeat a confirmation", func(h *participationHarness) ([]string, *request, request) {
			h.proposalTask("confirm")
			path := "/v1/tasks/confirm/context/proposals/requirement/req-proposal/confirm"
			return []string{"confirm"}, &request{participantToken, http.MethodPost, path, ""}, request{peerToken, http.MethodPost, path, ""}
		}, http.StatusOK},
		{"repeat a dismissal", func(h *participationHarness) ([]string, *request, request) {
			h.proposalTask("dismiss")
			path := "/v1/tasks/dismiss/context/proposals/requirement/req-proposal/dismiss"
			return []string{"dismiss"}, &request{participantToken, http.MethodPost, path, ""}, request{peerToken, http.MethodPost, path, ""}
		}, http.StatusOK},
		{"replay a dependency addition", func(h *participationHarness) ([]string, *request, request) {
			h.task("blocker", nil)
			h.task("dependent", func(task *core.Task) { task.State = core.TaskQueued })
			replay := request{participantToken, http.MethodPost, "/v1/tasks/dependent/dependencies", `{"depends_on_task_id":"blocker","reason":"Needs it.","request_id":"dep-1"}`}
			return []string{"dependent"}, &replay, replay
		}, http.StatusOK},
		{"replay a dependency removal", func(h *participationHarness) ([]string, *request, request) {
			h.task("blocker", nil)
			h.task("dependent", func(task *core.Task) { task.State = core.TaskQueued })
			_, err := h.st.AddTaskDependency(h.ctx, store.DependencyAdditionRequest{TaskID: "dependent", DependsOnTaskID: "blocker", Reason: "Needs it.", RequestID: "dep-seed"})
			requireOKHTTP(h.t, err)
			replay := request{participantToken, http.MethodDelete, "/v1/tasks/dependent/dependencies/blocker", `{"reason":"Not needed.","request_id":"dep-2"}`}
			return []string{"dependent"}, &replay, replay
		}, http.StatusOK},
		{"approve an approved bundle", func(h *participationHarness) ([]string, *request, request) {
			bundle := h.bundle("approved")
			path := "/v1/planning-bundles/" + bundle.ID + "/approve"
			return bundleTaskIDs(bundle), &request{participantToken, http.MethodPost, path, ""}, request{peerToken, http.MethodPost, path, ""}
		}, http.StatusOK},
	}
	for _, tc := range cases {
		for _, mail := range []bool{true, false} {
			label := fmt.Sprintf("%s, mail=%v", tc.name, mail)
			h := newParticipationHarness(t, mail)
			taskIDs, first, repeat := tc.setup(h)
			var reference *httptest.ResponseRecorder
			if first != nil {
				reference = h.do(first.token, first.method, first.path, first.body)
				if reference.Code != tc.status {
					t.Fatalf("%s: the first act answered %d %s", label, reference.Code, reference.Body)
				}
			}
			before := len(h.ensureOps())
			response := h.do(repeat.token, repeat.method, repeat.path, repeat.body)
			if response.Code != tc.status {
				t.Errorf("%s: status=%d body=%s, want %d", label, response.Code, response.Body, tc.status)
			}
			want := ""
			if reference != nil {
				// A removal replay answers the stored task with removed
				// false, as it did before this rule.
				want = strings.Replace(reference.Body.String(), `"removed":true`, `"removed":false`, 1)
			}
			if reference != nil && response.Body.String() != want {
				t.Errorf("%s: the repeat answered %s, want %s", label, response.Body, want)
			}
			if ops := h.ensureOps()[before:]; len(ops) != 0 {
				t.Errorf("%s: an act that changed nothing attempted subscriptions %v", label, ops)
			}
			for _, taskID := range taskIDs {
				if got := h.state(taskID, "usr_peer"); got != "" {
					t.Errorf("%s: the person who changed nothing holds %q on %s", label, got, taskID)
				}
			}
			if !mail && h.routedOrRead() {
				t.Errorf("%s: mail off routed or read subscriptions", label)
			}
		}
	}
}

// bundle creates a pending planning bundle with two member tasks.
func (h *participationHarness) bundle(id string) core.PlanningBundle {
	h.t.Helper()
	session, err := h.st.CreatePlanningSession(h.ctx, core.PlanningSession{ID: id + "-session", Goal: core.PlanningGoalBundle})
	requireOKHTTP(h.t, err)
	decision, err := h.st.ProposeDecision(h.ctx, core.Decision{Statement: "Keep one queue " + id + ".", Context: "Bundle fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator})
	requireOKHTTP(h.t, err)
	bundle, err := h.st.CreatePlanningBundle(h.ctx, core.PlanningBundle{ID: id, SessionID: session.ID, Title: "Bundle " + id,
		Documents: []core.PlanningBundleDocument{{Kind: core.PlanningBundleDecision, ID: decision.ID}},
		Tasks:     []core.PlanningBundleTask{{MemberID: "one", Repo: "api", Title: "One", Body: "First"}, {MemberID: "two", Repo: "api", Title: "Two", Body: "Second"}}})
	requireOKHTTP(h.t, err)
	return bundle
}

func bundleTaskIDs(bundle core.PlanningBundle) []string {
	ids := make([]string, 0, len(bundle.Tasks))
	for _, member := range bundle.Tasks {
		ids = append(ids, member.CreatedTaskID)
	}
	return ids
}

// pendingReadsStore holds each planning bundle read until two requests
// have read it, so both approvals read the bundle pending before either
// approves it.
type pendingReadsStore struct {
	crateBackend
	reads sync.WaitGroup
}

func (s *pendingReadsStore) GetPlanningBundle(ctx context.Context, id string) (core.PlanningBundle, error) {
	bundle, err := s.crateBackend.GetPlanningBundle(ctx, id)
	s.reads.Done()
	s.reads.Wait()
	return bundle, err
}

// Two people approve the same pending bundle at once, and both read it
// pending. Only the approval that changed it to approved under the store's
// lock created the member tasks, so only that person is subscribed to them.
// The other approval answers the same approved bundle and subscribes
// nobody (req-operator-notifications AC-5.2; component-operator-
// notifications invariant 17).
func TestConcurrentBundleApprovalsSubscribeOnlyTheApprover(t *testing.T) {
	for _, mail := range []bool{true, false} {
		var wrapped *pendingReadsStore
		h := newParticipationHarness(t, mail, func(st store.Store) store.Store {
			wrapped = &pendingReadsStore{crateBackend: st.(crateBackend)}
			return wrapped
		})
		bundle := h.bundle("race")
		wrapped.reads.Add(2)
		path := "/v1/planning-bundles/" + bundle.ID + "/approve"
		tokens := map[string]string{"usr_op": participantToken, "usr_peer": peerToken}
		responses := map[string]*httptest.ResponseRecorder{}
		var mu sync.Mutex
		var wait sync.WaitGroup
		for user, token := range tokens {
			wait.Add(1)
			go func() {
				defer wait.Done()
				response := h.do(token, http.MethodPost, path, "")
				mu.Lock()
				defer mu.Unlock()
				responses[user] = response
			}()
		}
		wait.Wait()
		var approved core.PlanningBundle
		if responses["usr_op"].Code != http.StatusOK || responses["usr_peer"].Code != http.StatusOK ||
			responses["usr_op"].Body.String() != responses["usr_peer"].Body.String() || json.Unmarshal(responses["usr_op"].Body.Bytes(), &approved) != nil {
			t.Fatalf("mail=%v: answers op=%d %s peer=%d %s", mail, responses["usr_op"].Code, responses["usr_op"].Body, responses["usr_peer"].Code, responses["usr_peer"].Body)
		}
		winner, ok := strings.CutPrefix(approved.DecidedBy, "user:")
		if !ok || tokens[winner] == "" {
			t.Fatalf("mail=%v: decided_by=%q", mail, approved.DecidedBy)
		}
		loser := map[string]string{"usr_op": "usr_peer", "usr_peer": "usr_op"}[winner]
		for _, taskID := range bundleTaskIDs(approved) {
			if got := h.state(taskID, winner); got != store.TaskSubscriptionSubscribed {
				t.Errorf("mail=%v: the approving person holds %q on %s", mail, got, taskID)
			}
			if got := h.state(taskID, loser); got != "" {
				t.Errorf("mail=%v: the losing approval subscribed its person (%q) on %s", mail, got, taskID)
			}
		}
		for _, op := range h.ensureOps() {
			if strings.HasSuffix(op, " "+loser) {
				t.Errorf("mail=%v: the losing approval attempted %q", mail, op)
			}
		}
	}
}

// startOverWorkerStore stands in for a durable backend's start over: it
// records the automatic subscriptions with the committed successor, as the
// PostgreSQL and SingleStore transactions do, and then a worker with its own
// context, outside the request's routing barrier, routes an occurrence of
// the successor before the handler continues.
type startOverWorkerStore struct {
	crateBackend
	notes  store.NotificationStore
	worker func(successorID string)
}

func (s *startOverWorkerStore) StartOverTaskCommand(ctx context.Context, lease taskops.TaskLease, r core.TaskStartOverRequest) (core.TaskStartOverResult, error) {
	backend := s.crateBackend.(interface {
		StartOverTaskCommand(context.Context, taskops.TaskLease, core.TaskStartOverRequest) (core.TaskStartOverResult, error)
	})
	result, err := backend.StartOverTaskCommand(ctx, lease, r)
	if err != nil || !result.Created {
		return result, err
	}
	for _, write := range store.StartOverSubscriptions(ctx, result.Task, result.Successor) {
		if err := s.notes.EnsureTaskSubscription(ctx, write.WorkspaceID, write.TaskID, write.UserID, write.Override, result.Successor.CreatedAt); err != nil {
			return result, err
		}
	}
	store.NoteSubscriptionsRecorded(ctx)
	s.worker(result.Successor.ID)
	return result, nil
}

// A worker that claims the successor's dispatch right after the start over
// commits routes the successor's plan approval in its own context. The
// creator's subscription committed with the successor, so the worker's
// routing reads it and emails the creator; the handler writes no second
// subscription. With mail off the subscriptions still record and nothing
// routes (req-operator-notifications AC-5.2, AC-5.4;
// component-operator-notifications invariants 11 and 17).
func TestStartOverSubscriptionsPrecedeWorkerRouting(t *testing.T) {
	for _, mail := range []bool{true, false} {
		var wrapped *startOverWorkerStore
		h := newParticipationHarness(t, mail, func(st store.Store) store.Store {
			wrapped = &startOverWorkerStore{crateBackend: st.(crateBackend)}
			return wrapped
		})
		wrapped.notes = h.log
		workerCtx := store.WithWorkspace(store.WithActor(context.Background(), store.SystemActor("worker")), "alpha")
		wrapped.worker = func(successorID string) {
			h.server.Notifier.Notify(workerCtx, notifications.Event{WorkspaceID: "alpha", Key: notifications.TaskEventKey(successorID, "plan_approval", "worker"),
				Category: notifications.CategoryApprovals, SubjectType: notifications.SubjectTask, SubjectID: successorID, Title: "Plan", Summary: "Plan",
				TargetPath: notifications.TaskPath("alpha", successorID)})
		}
		h.task("restart", nil)
		response := h.do(participantToken, http.MethodPost, "/v1/tasks/restart/restart", `{"request_id":"restart-1","reason":"Fresh start"}`)
		var result core.TaskStartOverResult
		if response.Code != http.StatusCreated || json.Unmarshal(response.Body.Bytes(), &result) != nil || !result.Created {
			t.Fatalf("mail=%v: start over status=%d body=%s", mail, response.Code, response.Body)
		}
		successor := result.Successor.ID
		for _, taskID := range []string{"restart", successor} {
			if got := h.state(taskID, "usr_op"); got != store.TaskSubscriptionSubscribed {
				t.Errorf("mail=%v: the person holds %q on %s", mail, got, taskID)
			}
			if n := slices.Index(h.ensureOps(), "ensure "+taskID+" usr_op"); n < 0 || slices.Index(h.ensureOps()[n+1:], "ensure "+taskID+" usr_op") >= 0 {
				t.Errorf("mail=%v: subscription writes for %s: %v", mail, taskID, h.ensureOps())
			}
		}
		switch {
		case !mail:
			if h.routedOrRead() {
				t.Errorf("mail off routed or read subscriptions")
			}
		case !h.ensuredBeforeListed(successor, "usr_op") || h.emailedTo(successor, "usr_op") != 1:
			t.Errorf("the worker routed the successor before its creator's subscription: %v", h.log.snapshot())
		}
	}
}
