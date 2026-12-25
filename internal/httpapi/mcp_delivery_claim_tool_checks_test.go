package httpapi

// Checks of the agent connection's claim tools that only code holds: the
// permission each tool asks for, whose session it accepts, the lease a claim
// gets, what a release records, which order a caller may claim, and that no
// answer carries a claim's secret (component-mcp-protocol;
// component-work-orders). Each refusal is compared with whole stored records,
// and the same test then runs the call that is allowed.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

const (
	wo49946cOtherTask    = "wo49946c-other"
	wo49946cOtherSession = "wo49946c-other-session"
	wo49946cNoSession    = "wo49946c-unused-session"
	wo49946cTranscript   = "a plain transcript"
)

// wo49946cSessionTools are the tools that check the caller's session the same
// way. The list is written by hand, so a tool that leaves the check fails
// here.
var wo49946cSessionTools = []string{
	"report_usage", "upload_transcript", "submit_plan", "submit_for_review", "submit_review_verdict",
	"request_plan_revision", "refresh_work_order_context", "submit_risk_rating",
}

// wo49946cClaim is one order of workspace alpha, its holder, and a tool's
// valid arguments. The holder is a maintainer.
type wo49946cClaim struct {
	ctx     context.Context
	st      store.Store
	reads   *storetest.WorkOrderReadRecorder
	members *wo49946cMembers
	server  *Server
	person  core.AuthenticatedCredential
	task    string
	order   string
	args    map[string]any
}

// wo49946cConfig gives every stage one hour.
func wo49946cConfig() *config.Config {
	hour := config.StageRoute{Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"}
	return &config.Config{Workspace: "alpha", MaxBounces: 3, WorkOrderQueueTimeout: time.Hour, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)},
		Repos:   []config.Repo{{Name: "app", URL: "https://github.com/acme/app.git", GitHub: "acme/app", Base: "main"}},
		Routing: config.Routing{Stages: map[string]config.StageRoute{"spec": hour, "implement": hour, "review": hour}}}
}

// wo49946cStore is the read recorder with the store's own context
// observations, which the recorder's store interface leaves out.
type wo49946cStore struct {
	*storetest.WorkOrderReadRecorder
	store.ContextObservationStore
}

// wo49946cPack loads the repository's prompt pack once.
var wo49946cPack = sync.OnceValues(func() (*pack.Bundle, error) { return pack.Load("../../pack") })

// serve puts a server in front of the store. Its reads of work orders and its
// permission questions are recorded.
func (f *wo49946cClaim) serve(t *testing.T, user string, service *workorder.Service) {
	t.Helper()
	bundle, err := wo49946cPack()
	requireOKHTTP(t, err)
	f.person = f41292Person(user)
	f.reads = storetest.NewWorkOrderReadRecorder(f.st)
	recorded := wo49946cStore{WorkOrderReadRecorder: f.reads, ContextObservationStore: f.st.(store.ContextObservationStore)}
	service.Store, service.Pack = recorded, bundle
	f.members = &wo49946cMembers{membershipFixture: &membershipFixture{workspaces: []core.Workspace{{ID: "alpha"}},
		roles: map[string]map[string]core.WorkspaceRole{user: {"alpha": core.WorkspaceRoleMaintainer}}}}
	f.server = NewServer(recorded)
	f.server.Workspaces, f.server.Memberships = f.members, f.members
	f.server.Credentials = staticCredentialVerifier{"pat-" + user: f.person}
	f.server.ConfigProvider = service.ConfigProvider
	f.server.WorkOrders = service
}

// newWo49946cOrder is a queued implementation order that nobody holds yet.
func newWo49946cOrder(t *testing.T) *wo49946cClaim {
	t.Helper()
	f := &wo49946cClaim{st: store.NewMemory(), ctx: store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "alpha"), task: "wo49946c-order"}
	f.order = f.seed(t, f.task)
	cfg := wo49946cConfig()
	f.serve(t, "holder", &workorder.Service{ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }})
	f.args = map[string]any{"workspace_id": "alpha", "work_order_id": f.order, "session_id": "wo49946c-session", "client_token": "wo49946c-token", "agent": "codex", "model": "model"}
	return f
}

// seed stores a running task with one queued implementation order.
func (f *wo49946cClaim) seed(t *testing.T, task string) string {
	t.Helper()
	order, now := task+"-implement-1", time.Now().UTC()
	requireOKHTTP(t, f.st.CreateTask(f.ctx, core.Task{ID: task, Workspace: "alpha", Repo: "app", Title: task, BaseBranch: "main", Branch: "conveyor/task-" + task, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: now}))
	requireOKHTTP(t, f.st.CreateJob(f.ctx, core.Job{ID: order, TaskID: task, Stage: core.StageImplement, State: core.JobPending}))
	requireOKHTTP(t, storetest.For(f.st).CreateWorkOrder(f.ctx, core.WorkOrder{ID: order, TaskID: task, JobID: order, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour)}))
	return order
}

// holdOther gives the same person a live claim on a second order of the
// workspace, under a session of its own.
func (f *wo49946cClaim) holdOther(t *testing.T) {
	t.Helper()
	order := f.seed(t, wo49946cOtherTask)
	_, err := storetest.For(f.st).ClaimWorkOrder(f.ctx, order, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID(f.person.OwnerUserID), OwnerUserID: f.person.OwnerUserID,
		SessionID: wo49946cOtherSession, ClientToken: "wo49946c-other-token", Agent: "codex", Model: "model", Lease: time.Hour, ExecutionTimeout: time.Hour})
	requireOKHTTP(t, err)
}

// deliver claims an order of the stage through the delivery fixture.
func (f *wo49946cClaim) deliver(t *testing.T, stage core.Stage, args map[string]any) {
	t.Helper()
	delivery := newFa2ddeDelivery(t, stage)
	f.ctx, f.st, f.task, f.order, f.args = delivery.ctx, delivery.st, delivery.task.ID, delivery.orderID, delivery.claimed(args)
	cfg := wo49946cConfig()
	f.serve(t, "executor", &workorder.Service{Dispatcher: delivery.dispatcher, PublicURL: "https://conveyor.example", ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil },
		DiscoverDocumentationPolicy: func(_ context.Context, _, revision string) github.DocumentationPolicyDiscovery {
			return github.DocumentationPolicyDiscovery{Revision: revision, State: "absent"}
		},
		DiscoverRiskDeclaration: func(context.Context, string, string) riskpolicy.DeclarationInput {
			return riskpolicy.DeclarationInput{State: riskpolicy.DeclarationAbsent}
		},
		SubmissionPR: func(context.Context, string, string) (github.SubmissionPullRequest, error) {
			pr := github.SubmissionPullRequest{Number: 7, URL: "https://github.com/acme/app/pull/7"}
			pr.Head.SHA, pr.Head.Ref = fa2ddeHead, delivery.task.Branch
			pr.Base.SHA, pr.Base.Ref = fa2ddeBase, "main"
			return pr, nil
		},
		SubmissionChangedPaths: func(context.Context, *config.Config, core.Task) ([]string, error) {
			return []string{"internal/plain.go"}, nil
		},
		ReviewDiffBetween:     func(context.Context, string, string, string) (string, error) { return "diff", nil },
		ReconcileSubmissionPR: func(context.Context, string, github.SubmissionPullRequest, string) error { return nil },
		SubmissionPRWait:      func(context.Context, time.Duration) error { return nil },
	})
}

// rate claims the risk order of a pushed change through the risk fixture.
func (f *wo49946cClaim) rate(t *testing.T, args map[string]any) {
	t.Helper()
	const session = "wo49946c-rater"
	risk := newRiskOrderFixture(t)
	risk.claim(t, risk.headOrder, session, "rater-model")
	f.ctx, f.st, f.task, f.order = risk.ctx, risk.store, riskOrderTaskID, risk.headOrder
	f.serve(t, "operator", risk.service)
	f.args = map[string]any{"workspace_id": "alpha", "work_order_id": f.order, "session_id": session}
	maps.Copy(f.args, args)
}

// newWo49946cClaim is an order at the stage a tool works on, with the tool's
// valid arguments. Every tool but claim_work_order finds it claimed.
func newWo49946cClaim(t *testing.T, tool string) *wo49946cClaim {
	t.Helper()
	f := &wo49946cClaim{}
	none := func() []any { return []any{} }
	switch tool {
	case "claim_work_order":
		return newWo49946cOrder(t)
	case "submit_risk_rating":
		f.rate(t, map[string]any{"tier": "medium", "reason": "Touches the CI workflow."})
	case "read_review_material":
		f.rate(t, map[string]any{"part": "diff", "byte_offset": float64(0)})
	case "submit_plan":
		f.deliver(t, core.StageSpec, map[string]any{"markdown": fa2ddePlan, "decomposition": none()})
	case "submit_review_verdict":
		f.deliver(t, core.StageReview, map[string]any{
			"verdict": "changes_requested", "reason_code": "tests", "summary": "One case has no test.", "feedback": "Add the case.",
			"findings":               []any{map[string]any{"severity": "p2", "problem": "missing case", "requested_fix": "add the case"}},
			"requirement_citations":  map[string]any{"applicable": false, "cited_ids": none(), "unknown_ids": none(), "unserved_ids": none(), "conflicts": none()},
			"done_criteria_coverage": map[string]any{"applicable": false, "summary": "The task has no plan.", "satisfied": none(), "unsatisfied": none(), "unverified": none(), "conflicts": none()},
			"governance_assessment":  map[string]any{"design_applicable": false, "decision_citable": false, "cited_ids": none(), "unknown_ids": none(), "ungoverned_ids": none(), "superseded_ids": none(), "conflicts": none()},
		})
	case "submit_for_review":
		f.deliver(t, core.StageImplement, map[string]any{"head_sha": fa2ddeHead})
	case "await_review":
		// The review is already over, so the allowed call answers at once.
		f.deliver(t, core.StageImplement, map[string]any{"timeout_seconds": 0.001})
		order, err := f.st.GetWorkOrder(f.ctx, f.order)
		requireOKHTTP(t, err)
		order.State = core.WorkOrderSubmitted
		requireOKHTTP(t, storetest.For(f.st).UpdateWorkOrder(f.ctx, order, core.WorkOrderCmdSubmitForReview))
		requireOKHTTP(t, f.st.AppendEvent(f.ctx, core.Event{TaskID: f.task, JobID: f.order, Kind: "review.completed", Payload: core.JSONPayload(map[string]any{"verdict": "approve"})}))
	case "read_artifact":
		f.deliver(t, core.StageImplement, nil)
		artifact, err := f.st.CreateArtifact(f.ctx, core.Artifact{Name: "note.md", ContentType: "text/markdown", TaskID: f.task}, []byte("a note"))
		requireOKHTTP(t, err)
		f.args["artifact_id"] = artifact.ID
	case "report_usage":
		f.deliver(t, core.StageImplement, map[string]any{"tokens_in": float64(11), "tokens_out": float64(7)})
	case "upload_transcript":
		f.deliver(t, core.StageImplement, map[string]any{"transcript": wo49946cTranscript})
	case "request_plan_revision":
		f.deliver(t, core.StageImplement, map[string]any{"rationale": "The code contradicts the plan."})
		plan, err := f.st.CreateSpecVersion(f.ctx, core.SpecVersion{TaskID: f.task, Content: fa2ddePlan})
		requireOKHTTP(t, err)
		requireOKHTTP(t, f.st.ApproveSpecVersion(f.ctx, f.task, plan.Version))
	case "report_progress":
		f.deliver(t, core.StageImplement, map[string]any{"message": "The first step is done."})
	case "release_work_order":
		f.deliver(t, core.StageImplement, map[string]any{"reason": "The session ends here."})
	case "renew_work_order":
		f.deliver(t, core.StageImplement, map[string]any{"lease_seconds": float64(120)})
	case "get_work_order", "refresh_work_order_context":
		f.deliver(t, core.StageImplement, nil)
	default:
		t.Fatalf("no arguments for tool %s", tool)
	}
	return f
}

// call runs a tool as the holder. Only this call's order reads and permission
// questions stay recorded.
func (f *wo49946cClaim) call(t *testing.T, tool string, args map[string]any) (any, error) {
	t.Helper()
	f.members.reset()
	f.reads.Reset()
	return f41292Call(t, f.server, f.person, tool, args)
}

func (f *wo49946cClaim) with(extra map[string]any) map[string]any {
	args := maps.Clone(f.args)
	maps.Copy(args, extra)
	return args
}

func (f *wo49946cClaim) records(t *testing.T, more ...string) wo49946cRecords {
	t.Helper()
	return wo49946cRead(t, f.ctx, f.st, append([]string{f.task}, more...)...)
}

// orderReads counts the reads that the session check of a tool can make.
func (f *wo49946cClaim) orderReads() int {
	total := 0
	for _, method := range []string{"GetWorkOrder", "GetWorkOrderWithoutSnapshots", "OtherWorkOrderHoldsSession", "ListWorkOrders", "ListLiveWorkOrders", "ListTaskWorkOrders", "ListTaskWorkOrdersStored", "ListTaskWorkOrdersSnapshot", "ListWorkOrdersForTasks"} {
		total += f.reads.Calls(method)
	}
	return total
}

// wo49946cAnswers states what each allowed call returns at one path of its
// JSON answer, and the record of the task that it writes. A read that writes
// nothing names no record.
var wo49946cAnswers = map[string]struct {
	path  string
	value func(*wo49946cClaim) any
	wrote string
}{
	"claim_work_order":           {"id", func(f *wo49946cClaim) any { return f.order }, "orders"},
	"get_work_order":             {"work_order.id", func(f *wo49946cClaim) any { return f.order }, "events"},
	"refresh_work_order_context": {"observation_recorded", func(*wo49946cClaim) any { return true }, "events"},
	"read_artifact":              {"artifact.id", func(f *wo49946cClaim) any { return f.args["artifact_id"] }, "events"},
	"read_review_material":       {"head_sha", func(*wo49946cClaim) any { return riskHead }, ""},
	"report_usage":               {"tokens_in", func(*wo49946cClaim) any { return float64(11) }, "orders"},
	"upload_transcript":          {"name", func(f *wo49946cClaim) any { return f.order + "-self-reported-transcript.txt" }, "events"},
	"submit_plan":                {"version", func(*wo49946cClaim) any { return float64(1) }, "plan"},
	"submit_risk_rating":         {"rating.tier", func(*wo49946cClaim) any { return "medium" }, "ratings"},
	"await_review":               {"verdict", func(*wo49946cClaim) any { return "approve" }, ""},
	"submit_for_review":          {"await_review", func(*wo49946cClaim) any { return true }, "orders"},
	"submit_review_verdict":      {"verdict", func(*wo49946cClaim) any { return "changes_requested" }, "orders"},
	"request_plan_revision":      {"rationale", func(f *wo49946cClaim) any { return f.args["rationale"] }, "orders"},
	"report_progress":            {"progress", func(f *wo49946cClaim) any { return f.args["message"] }, "orders"},
	"release_work_order":         {"state", func(*wo49946cClaim) any { return "queued" }, "orders"},
	"renew_work_order":           {"state", func(*wo49946cClaim) any { return "claimed" }, "orders"},
}

// requireAllowed runs the tool with its valid arguments, and checks its answer
// and what it wrote.
func (f *wo49946cClaim) requireAllowed(t *testing.T, tool string) {
	t.Helper()
	want, ok := wo49946cAnswers[tool]
	if !ok {
		t.Fatalf("no expected answer for tool %s", tool)
	}
	before := f.records(t)
	result, err := f.call(t, tool, f.args)
	if err != nil {
		t.Fatalf("allowed %s: %v", tool, err)
	}
	if f.orderReads() == 0 {
		t.Fatalf("allowed %s read no order", tool)
	}
	var value any
	requireOKHTTP(t, json.Unmarshal([]byte(f41292JSON(t, result)), &value))
	for _, key := range strings.Split(want.path, ".") {
		object, _ := value.(map[string]any)
		value = object[key]
	}
	if value != want.value(f) {
		t.Fatalf("allowed %s: %s = %v, want %v in %s", tool, want.path, value, want.value(f), f41292JSON(t, result))
	}
	changed := before.changed(f.records(t))
	if want.wrote == "" && len(changed) != 0 || want.wrote != "" && !slices.Contains(changed, f.task+" "+want.wrote) {
		t.Fatalf("allowed %s changed %v, want its %q record", tool, changed, want.wrote)
	}
}

// Every claim tool asks last for claim_work. A maintainer without that one
// permission is refused as if the workspace did not exist, and nothing changes
// (component-mcp-protocol).
func TestWO49946cCapability(t *testing.T) {
	for _, tool := range []string{
		"claim_work_order", "get_work_order", "refresh_work_order_context", "read_artifact", "read_review_material",
		"report_usage", "upload_transcript", "submit_plan", "submit_risk_rating", "await_review",
	} {
		t.Run(tool, func(t *testing.T) {
			if capability := mcpCapability(tool); capability != core.CapabilityClaimWork {
				t.Errorf("mcpCapability(%s) = %q, want claim_work", tool, capability)
			}
			f := newWo49946cClaim(t, tool)
			f.members.withhold(f.person.OwnerUserID, core.CapabilityClaimWork)
			before := f.records(t)
			result, err := f.call(t, tool, f.args)
			f.members.requireLast(t, wo49946cCheck{user: f.person.OwnerUserID, workspace: "alpha", capability: core.CapabilityClaimWork})
			var refusal *core.Refusal
			if result != nil || !errors.Is(err, errWorkspaceNotVisible) || !errors.As(err, &refusal) || refusal.Code != "workspace_not_found" {
				t.Fatalf("without claim_work: result=%v err=%v, want workspace_not_found", result, err)
			}
			if changed := before.changed(f.records(t)); len(changed) != 0 {
				t.Fatalf("refused %s changed %v", tool, changed)
			}
			f.members.withhold("", "")
			f.requireAllowed(t, tool)
			f.members.requireLast(t, wo49946cCheck{user: f.person.OwnerUserID, workspace: "alpha", capability: core.CapabilityClaimWork, allowed: true})
		})
	}
}

// A claim takes a lease of 1 to 3600 seconds. Every other value, and none,
// gets the default of five minutes (component-work-orders).
func TestWO49946cLease(t *testing.T) {
	if core.DefaultWorkOrderClaimLease != 300*time.Second {
		t.Fatalf("default claim lease = %s, want five minutes", core.DefaultWorkOrderClaimLease)
	}
	for _, test := range []struct {
		name  string
		value any
		want  time.Duration
	}{
		{"120", float64(120), 120 * time.Second},
		{"0", float64(0), core.DefaultWorkOrderClaimLease},
		{"-1", float64(-1), core.DefaultWorkOrderClaimLease},
		{"3601", float64(3601), core.DefaultWorkOrderClaimLease},
		{"abc", "abc", core.DefaultWorkOrderClaimLease},
		{"absent", nil, core.DefaultWorkOrderClaimLease},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newWo49946cOrder(t)
			if test.value != nil {
				f.args["lease_seconds"] = test.value
			}
			before := time.Now()
			result, err := f.call(t, "claim_work_order", f.args)
			after := time.Now()
			requireOKHTTP(t, err)
			returned, ok := result.(workorder.OrderDelivery)
			if !ok {
				t.Fatalf("claim result = %T", result)
			}
			stored, err := f.st.GetWorkOrder(f.ctx, f.order)
			requireOKHTTP(t, err)
			within := func(at time.Time, length time.Duration) bool {
				return !at.Before(before.Add(length)) && !at.After(after.Add(length))
			}
			// The hour of the stage is longer than every lease in the table,
			// so it shortens none of them.
			if !within(stored.ExecutionDeadline, time.Hour) {
				t.Fatalf("execution deadline = %s, want one hour after the claim at %s", stored.ExecutionDeadline, before)
			}
			for name, order := range map[string]core.WorkOrder{"returned": returned.WorkOrder, "stored": stored} {
				if order.State != core.WorkOrderClaimed || !within(order.LeaseExpiresAt, test.want) {
					t.Fatalf("%s order is %s with a lease of %s, want claimed with %s", name, order.State, order.LeaseExpiresAt.Sub(before), test.want)
				}
			}
		})
	}
}

// A tool that needs a live claim refuses every session but the order's own,
// before it writes. A session that another order holds is unauthorized, and an
// unused one is lost, also for an order that does not exist
// (component-mcp-protocol; component-work-orders).
func TestWO49946cSessions(t *testing.T) {
	for _, tool := range wo49946cSessionTools {
		for _, test := range []struct {
			name, order, session string
			want, other          error
		}{
			{"live order and unused session", "", wo49946cNoSession, store.ErrWorkOrderClaimLost, store.ErrWorkOrderClaimUnauthorized},
			{"live order and session of another order", "", wo49946cOtherSession, store.ErrWorkOrderClaimUnauthorized, store.ErrWorkOrderClaimLost},
			{"missing order and unused session", "wo49946c-missing", wo49946cNoSession, store.ErrWorkOrderClaimLost, store.ErrWorkOrderClaimUnauthorized},
			{"missing order and session of another order", "wo49946c-missing", wo49946cOtherSession, store.ErrWorkOrderClaimUnauthorized, store.ErrWorkOrderClaimLost},
		} {
			t.Run(tool+"/"+test.name, func(t *testing.T) {
				f := newWo49946cClaim(t, tool)
				f.holdOther(t)
				order := f.order
				if test.order != "" {
					order = test.order
				}
				before := f.records(t, wo49946cOtherTask)
				result, err := f.call(t, tool, f.with(map[string]any{"work_order_id": order, "session_id": test.session}))
				if result != nil || !errors.Is(err, test.want) || errors.Is(err, test.other) {
					t.Fatalf("%s: result=%v err=%v, want %v", tool, result, err, test.want)
				}
				if legacy := storetest.LegacyClaimSessionAnswer(f.ctx, f.st, order, test.session); !errors.Is(err, legacy) {
					t.Fatalf("%s: err=%v, want the former answer %v", tool, err, legacy)
				}
				if changed := before.changed(f.records(t, wo49946cOtherTask)); len(changed) != 0 {
					t.Fatalf("refused %s changed %v", tool, changed)
				}
				f.requireAllowed(t, tool)
			})
		}
	}
}

// An empty session is refused before any order is read.
// refresh_work_order_context checks its arguments first and names the missing
// one. Every other tool answers that the claim is lost.
func TestWO49946cBlankSession(t *testing.T) {
	for _, tool := range wo49946cSessionTools {
		t.Run(tool, func(t *testing.T) {
			f := newWo49946cClaim(t, tool)
			before := f.records(t)
			result, err := f.call(t, tool, f.with(map[string]any{"session_id": ""}))
			reads := f.orderReads()
			var argument *invalidToolArgumentError
			if tool == "refresh_work_order_context" {
				if result != nil || !errors.As(err, &argument) || err.Error() != "session_id is required" {
					t.Fatalf("%s: result=%v err=%v, want the invalid argument session_id is required", tool, result, err)
				}
			} else if result != nil || !errors.Is(err, store.ErrWorkOrderClaimLost) || errors.As(err, &argument) {
				t.Fatalf("%s: result=%v err=%v, want %v", tool, result, err, store.ErrWorkOrderClaimLost)
			}
			if reads != 0 {
				t.Fatalf("%s read %d orders for an empty session", tool, reads)
			}
			if changed := before.changed(f.records(t)); len(changed) != 0 {
				t.Fatalf("refused %s changed %v", tool, changed)
			}
			// The allowed call reads the order through the same counter.
			f.requireAllowed(t, tool)
		})
	}
}

// An order that a retired worker claimed keeps its worker, so it matches no
// caller. Each tool answers the plain lost claim, also to the claim's own
// session, and names no cause (component-mcp-protocol).
func TestWO49946cWorker(t *testing.T) {
	for _, tool := range append(slices.Clone(wo49946cSessionTools), "report_progress", "release_work_order", "renew_work_order") {
		t.Run(tool, func(t *testing.T) {
			f := newWo49946cClaim(t, tool)
			mark := func(worker string) {
				t.Helper()
				order, err := f.st.GetWorkOrder(f.ctx, f.order)
				requireOKHTTP(t, err)
				want := taskRouteRulesCopy(order)
				order.WorkerID, want.WorkerID = worker, worker
				requireOKHTTP(t, storetest.For(f.st).UpdateWorkOrder(f.ctx, order))
				stored, err := f.st.GetWorkOrder(f.ctx, f.order)
				requireOKHTTP(t, err)
				want.UpdatedAt = stored.UpdatedAt
				if stored.WorkerID != worker || !reflect.DeepEqual(taskRouteRulesCopy(stored), want) {
					t.Fatalf("marked order = %+v, want only its worker changed to %q", stored, worker)
				}
			}
			mark("historical-worker")
			before := f.records(t)
			result, err := f.call(t, tool, f.args)
			// The exact value, because a refusal with a cause wraps it.
			if result != nil || err != store.ErrWorkOrderClaimLost {
				t.Fatalf("%s on a worker's order: result=%v err=%v, want exactly %v", tool, result, err, store.ErrWorkOrderClaimLost)
			}
			if changed := before.changed(f.records(t)); len(changed) != 0 {
				t.Fatalf("refused %s changed %v", tool, changed)
			}
			mark("")
			f.requireAllowed(t, tool)
		})
	}
}

// An agent's own release is recorded as released by an act of its operator's
// session, not as a session that went away (component-work-orders).
func TestWO49946cRelease(t *testing.T) {
	f := newWo49946cClaim(t, "release_work_order")
	claimed, err := f.st.GetWorkOrder(f.ctx, f.order)
	requireOKHTTP(t, err)
	releases := func() []map[string]any {
		t.Helper()
		events, err := f.st.ListEvents(f.ctx, f.task)
		requireOKHTTP(t, err)
		out := []map[string]any{}
		for _, event := range events {
			if event.Kind != "work_order.released" {
				continue
			}
			payload := map[string]any{}
			requireOKHTTP(t, json.Unmarshal(event.Payload, &payload))
			out = append(out, payload)
		}
		return out
	}
	if before := releases(); len(before) != 0 {
		t.Fatalf("release events before the release = %v", before)
	}
	f.requireAllowed(t, "release_work_order")
	recorded := releases()
	if len(recorded) != 1 || recorded[0]["attempt_id"] != claimed.AttemptID || recorded[0]["reason"] != f.args["reason"] {
		t.Fatalf("release events = %v, want one for attempt %s with its reason", recorded, claimed.AttemptID)
	}
	if outcome := recorded[0]["outcome"]; outcome != "released" {
		t.Fatalf("release outcome = %v, want released", outcome)
	}
	if cause := recorded[0]["release_cause"]; cause != "operator_action" {
		t.Fatalf("release cause = %v, want operator_action", cause)
	}
}

// The list shows a risk order as claimable to the person who implements the
// task, because it judges the person and not the session. The claim itself
// refuses the implementer's session (component-work-orders;
// component-risk-review).
func TestWO49946cRiskList(t *testing.T) {
	risk := newRiskOrderFixture(t)
	f := &wo49946cClaim{ctx: risk.ctx, st: risk.store, task: riskOrderTaskID, order: risk.headOrder}
	f.serve(t, "operator", risk.service)
	claim := func(order, session string) (any, error) {
		t.Helper()
		return f.call(t, "claim_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": order, "session_id": session,
			"client_token": "token-for-" + order + "-" + session, "agent": "codex", "model": "model-" + session})
	}
	requireListed := func(when string) {
		t.Helper()
		result, err := f.call(t, "list_work_orders", map[string]any{"workspace_id": "alpha"})
		requireOKHTTP(t, err)
		orders, ok := result.([]core.WorkOrder)
		if !ok {
			t.Fatalf("list result = %T", result)
		}
		index := slices.IndexFunc(orders, func(order core.WorkOrder) bool { return order.ID == risk.headOrder })
		if index < 0 || orders[index].Stage != core.StageRisk || !orders[index].Claimable {
			t.Fatalf("list %s = %+v, want risk order %s claimable", when, orders, risk.headOrder)
		}
	}
	const implementer = "wo49946c-implementer"
	if _, err := claim(risk.implOrder, implementer); err != nil {
		t.Fatal(err)
	}
	requireListed("before the refused claim")
	before := f.records(t)
	result, err := claim(risk.headOrder, implementer)
	var refusal *core.Refusal
	if result != nil || !errors.As(err, &refusal) || refusal.Code != store.RefusalRiskNotIndependent {
		t.Fatalf("implementer's claim: result=%v err=%v, want %s", result, err, store.RefusalRiskNotIndependent)
	}
	if changed := before.changed(f.records(t)); len(changed) != 0 {
		t.Fatalf("refused claim changed %v", changed)
	}
	requireListed("after the refused claim")
	result, err = claim(risk.headOrder, "wo49946c-independent")
	requireOKHTTP(t, err)
	if order, ok := result.(workorder.OrderDelivery); !ok || order.ID != risk.headOrder || order.State != core.WorkOrderClaimed {
		t.Fatalf("independent claim = %+v, want the claimed risk order", result)
	}
}

// No answer about a claimed order carries the secret that its session sent, or
// the stored digest of it (component-work-orders).
func TestWO49946cToken(t *testing.T) {
	const secret = "claim-secret"
	sum := sha256.Sum256([]byte(secret))
	digest := hex.EncodeToString(sum[:])
	f := newWo49946cOrder(t)
	handler := f.server.Handler()
	send := func(method, path, body string) []byte {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer pat-holder")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("%s %s: status=%d body=%s", method, path, response.Code, response.Body)
		}
		return slices.Clone(response.Body.Bytes())
	}
	rest := func(path string) func() ([]byte, []byte) {
		return func() ([]byte, []byte) {
			raw := send(http.MethodGet, path+"?workspace_id=alpha", "")
			return raw, raw
		}
	}
	// tool returns the bytes on the wire and the answer inside them.
	tool := func(name string, args map[string]any) func() ([]byte, []byte) {
		return func() ([]byte, []byte) {
			raw := send(http.MethodPost, "/mcp", f41292JSON(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}}))
			var envelope struct {
				Result struct {
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
					IsError bool `json:"isError"`
				} `json:"result"`
				Error *rpcError `json:"error"`
			}
			requireOKHTTP(t, json.Unmarshal(raw, &envelope))
			if envelope.Error != nil || envelope.Result.IsError || len(envelope.Result.Content) != 1 {
				t.Fatalf("%s failed: %s", name, raw)
			}
			return raw, []byte(envelope.Result.Content[0].Text)
		}
	}
	type row struct {
		ID    string              `json:"id"`
		State core.WorkOrderState `json:"state"`
	}
	one := func(answer []byte) (rows []row, err error) {
		var order row
		err = json.Unmarshal(answer, &order)
		return []row{order}, err
	}
	list := func(answer []byte) (rows []row, err error) {
		err = json.Unmarshal(answer, &rows)
		return rows, err
	}
	for index, test := range []struct {
		name   string
		read   func() ([]byte, []byte)
		orders func([]byte) ([]row, error)
	}{
		{"claim_work_order", tool("claim_work_order", f.with(map[string]any{"client_token": secret})), one},
		{"get_work_order", tool("get_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": f.order, "session_id": f.args["session_id"]}), func(answer []byte) ([]row, error) {
			var contract struct {
				Order row `json:"work_order"`
			}
			err := json.Unmarshal(answer, &contract)
			return []row{contract.Order}, err
		}},
		{"list_work_orders", tool("list_work_orders", map[string]any{"workspace_id": "alpha"}), list},
		{"GET /v1/work-orders", rest("/v1/work-orders"), list},
		{"GET /v1/work-orders/{id}", rest("/v1/work-orders/" + f.order), one},
		{"GET /v1/tasks/{id}", rest("/v1/tasks/" + f.task), func(answer []byte) ([]row, error) {
			// The task names its live order inside the next action.
			var task struct {
				ID         string `json:"id"`
				NextAction struct {
					CurrentOrder row `json:"current_order"`
				} `json:"next_action"`
			}
			err := json.Unmarshal(answer, &task)
			if err == nil && task.ID != f.task {
				err = errors.New("the answer names task " + task.ID)
			}
			return []row{task.NextAction.CurrentOrder}, err
		}},
		{"GET /v1/tasks/{id}/activity", rest("/v1/tasks/" + f.task + "/activity"), func(answer []byte) ([]row, error) {
			// The task's activity lists its work orders whole.
			var activity struct {
				Orders []row `json:"work_orders"`
			}
			err := json.Unmarshal(answer, &activity)
			return activity.Orders, err
		}},
	} {
		raw, answer := test.read()
		if index == 0 {
			// The store holds the digest that the reads must leave out.
			order, err := f.st.GetWorkOrder(f.ctx, f.order)
			requireOKHTTP(t, err)
			if order.ClientTokenHash != digest {
				t.Fatalf("stored token digest = %q, want %q", order.ClientTokenHash, digest)
			}
		}
		orders, err := test.orders(answer)
		if want := []row{{ID: f.order, State: core.WorkOrderClaimed}}; err != nil || !reflect.DeepEqual(orders, want) {
			t.Fatalf("%s orders = %+v err=%v, want %+v in %s", test.name, orders, err, want, raw)
		}
		for name, value := range map[string]string{"secret": secret, "digest": digest} {
			if strings.Contains(string(raw), value) {
				t.Errorf("%s carries the claim's %s: %s", test.name, name, raw)
			}
		}
	}
}
