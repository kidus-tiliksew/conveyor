package workorder_test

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

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/httpapi"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

const (
	planRiskDeliveryWorkspace = "alpha"
	planRiskDeliveryToken     = "operator-token"
	planRiskDeliveryKey       = "approved_spec_risk_tier"
	planRiskDeliveryOwnerV1   = "## Approach\nOWNER-PLAN-ONE\n"
	planRiskDeliveryOwnerV2   = "## Approach\nOWNER-PLAN-TWO\n"
	planRiskDeliveryChildV1   = "## Approach\nCHILD-PLAN-ONE\n"
)

var (
	planRiskDeliveryBase   = strings.Repeat("b", 40)
	planRiskDeliveryHead   = strings.Repeat("a", 40)
	planRiskDeliveryStages = []core.Stage{core.StageImplement, core.StageReview, core.StageVerify}
)

// planRiskDeliveryView is the store that the server reads. It can show a task
// under another risk mode, add ratings that no current path can record, list
// the ratings in reverse, and fail the ratings read. The records below it stay as they are.
type planRiskDeliveryView struct {
	store.Store
	policies map[string]*riskpolicy.Policy
	planted  map[string][]core.RiskRating
	reversed bool
	fail     error
	lists    []string
}

func (v *planRiskDeliveryView) GetTask(ctx context.Context, id string) (core.Task, error) {
	task, err := v.Store.GetTask(ctx, id)
	if policy, ok := v.policies[id]; ok && err == nil {
		task.SetupContract.Risk = policy
	}
	return task, err
}

func (v *planRiskDeliveryView) ListTaskRiskRatings(ctx context.Context, id string) ([]core.RiskRating, error) {
	v.lists = append(v.lists, id)
	if v.fail != nil {
		return nil, v.fail
	}
	ratings, err := v.Store.ListTaskRiskRatings(ctx, id)
	if err != nil {
		return nil, err
	}
	ratings = append(ratings, v.planted[id]...)
	if v.reversed {
		slices.Reverse(ratings)
	}
	return ratings, nil
}

// planRiskDeliveryAccess admits the one operator of the test workspace. Any
// other membership call would reach the nil interface and stop the test.
type planRiskDeliveryAccess struct {
	store.MembershipStore
	store.WorkspaceControlStore
}

func (planRiskDeliveryAccess) GetWorkspace(_ context.Context, id string) (core.Workspace, error) {
	if id != planRiskDeliveryWorkspace {
		return core.Workspace{}, store.ErrNotFound
	}
	return core.Workspace{ID: id}, nil
}

func (planRiskDeliveryAccess) ListWorkspaces(context.Context) ([]core.Workspace, error) {
	return []core.Workspace{{ID: planRiskDeliveryWorkspace}}, nil
}

func (planRiskDeliveryAccess) AuthorizeWorkspace(_ context.Context, user, workspace string, _ core.Capability) (bool, error) {
	return user == "operator" && workspace == planRiskDeliveryWorkspace, nil
}

func (a planRiskDeliveryAccess) AuthorizeWorkspaceUsers(ctx context.Context, users []string, workspace string, capability core.Capability) (map[string]bool, error) {
	out := map[string]bool{}
	for _, user := range users {
		out[user], _ = a.AuthorizeWorkspace(ctx, user, workspace, capability)
	}
	return out, nil
}

func (a planRiskDeliveryAccess) AuthorizeWorkspaceCapabilities(ctx context.Context, user, workspace string, capabilities []core.Capability) (map[core.Capability]bool, error) {
	out := map[core.Capability]bool{}
	for _, capability := range capabilities {
		out[capability], _ = a.AuthorizeWorkspace(ctx, user, workspace, capability)
	}
	return out, nil
}

func (planRiskDeliveryAccess) ListWorkspacesForUser(context.Context, string) ([]core.Workspace, error) {
	return []core.Workspace{{ID: planRiskDeliveryWorkspace}}, nil
}

type planRiskDeliveryCredentials struct{}

func (planRiskDeliveryCredentials) VerifyCredential(_ context.Context, token string) (core.AuthenticatedCredential, error) {
	if token != planRiskDeliveryToken {
		return core.AuthenticatedCredential{}, core.ErrInvalidCredential
	}
	return core.AuthenticatedCredential{ID: "pat_operator", OwnerUserID: "operator", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}, nil
}

// planRiskDeliveryFixture is a fresh memory store behind an authenticated MCP
// server.
type planRiskDeliveryFixture struct {
	t     *testing.T
	ctx   context.Context
	st    store.Store
	view  *planRiskDeliveryView
	url   string
	stage core.Stage
}

// newPlanRiskDeliveryFixture creates tasks whose next stage is stage, because
// a verify order of another stage's task takes no claim.
func newPlanRiskDeliveryFixture(t *testing.T, stage core.Stage) *planRiskDeliveryFixture {
	t.Helper()
	bundle, err := pack.Load("../../pack")
	planRiskDeliveryOK(t, err)
	st := store.NewMemory()
	view := &planRiskDeliveryView{Store: st, policies: map[string]*riskpolicy.Policy{}, planted: map[string][]core.RiskRating{}}
	route := config.StageRoute{Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"}
	cfg := &config.Config{Workspace: planRiskDeliveryWorkspace, MaxBounces: 3,
		Repos:   []config.Repo{{Name: "conveyor", URL: "https://github.com/org/conveyor", GitHub: "org/conveyor", Base: "main"}},
		Routing: config.Routing{Stages: map[string]config.StageRoute{"spec": route, "implement": route, "review": route, "verify": route}}}
	provider := func(context.Context) (*config.Config, error) { return cfg, nil }
	server := httpapi.NewServer(view)
	server.Workspaces, server.Memberships, server.Credentials = planRiskDeliveryAccess{}, planRiskDeliveryAccess{}, planRiskDeliveryCredentials{}
	server.ConfigProvider = provider
	server.WorkOrders = &workorder.Service{Store: view, Pack: bundle, ConfigProvider: provider,
		ReviewDiffBetween: func(context.Context, string, string, string) (string, error) {
			return "diff --git a/a.go b/a.go\n", nil
		},
		ReviewPRDescription: func(context.Context, string, string) (string, error) { return "Pull request text.", nil },
	}
	listener := httptest.NewServer(server.Handler())
	t.Cleanup(listener.Close)
	return &planRiskDeliveryFixture{t: t, stage: stage, st: st, view: view, url: listener.URL + "/mcp",
		ctx: store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), planRiskDeliveryWorkspace)}
}

func planRiskDeliveryOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func planRiskDeliveryPolicy(mode riskpolicy.Mode) *riskpolicy.Policy {
	return &riskpolicy.Policy{Mode: mode, Tiers: riskpolicy.DefaultTable()}
}

// task creates one task under an explicit risk mode. A task with a parent
// receives version 1 of the parent's plan.
func (f *planRiskDeliveryFixture) task(id string, mode riskpolicy.Mode, parent string) {
	f.t.Helper()
	task := core.Task{ID: id, Workspace: planRiskDeliveryWorkspace, Repo: "conveyor", Title: "Task " + id, Body: "Body of " + id + ".", BaseBranch: "main",
		Branch: "conveyor/task-" + id, State: core.TaskRunning, NextStage: f.stage, PolicyVersion: 1, ReviewedHeadSHA: planRiskDeliveryHead, CreatedAt: time.Now().UTC()}
	task.SetupContract = config.PolicyContract{MaxBounces: 3, VerifyStage: true, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)}, Risk: planRiskDeliveryPolicy(mode)}
	if parent != "" {
		task.ParentTaskID, task.OriginSpecVersion, task.OriginSubID = parent, 1, id
	}
	planRiskDeliveryOK(f.t, f.st.CreateTask(f.ctx, task))
}

func (f *planRiskDeliveryFixture) plan(id, content string, version int) {
	f.t.Helper()
	spec, err := f.st.CreateSpecVersion(f.ctx, core.SpecVersion{TaskID: id, Content: content, Origin: core.PlanOriginPlanOrder})
	planRiskDeliveryOK(f.t, err)
	if spec.Version != version {
		f.t.Fatalf("plan version of %s = %d, want %d", id, spec.Version, version)
	}
}

func (f *planRiskDeliveryFixture) approve(id string, version int) {
	f.t.Helper()
	planRiskDeliveryOK(f.t, f.st.ApproveSpecVersion(f.ctx, id, version))
}

// owner creates the task "owner" with an approved plan. A nonempty tier is
// the rating that a risk agent completes before the approval. The unrated
// risk orders are returned for a case that completes one later.
func (f *planRiskDeliveryFixture) owner(mode riskpolicy.Mode, content string, tier riskpolicy.Tier) (planOrder, headOrder string) {
	f.t.Helper()
	f.task("owner", mode, "")
	f.plan("owner", content, 1)
	planOrder = f.riskOrder("owner", core.RiskOrderSubject{PlanVersion: 1})
	headOrder = f.riskOrder("owner", core.RiskOrderSubject{HeadSHA: planRiskDeliveryHead, BaseSHA: planRiskDeliveryBase})
	if tier != "" {
		f.rate(planOrder, tier)
		f.ratings("owner", core.RiskSourceRiskAgent, tier)
	}
	f.approve("owner", 1)
	return planOrder, headOrder
}

func (f *planRiskDeliveryFixture) riskOrder(id string, subject core.RiskOrderSubject) string {
	f.t.Helper()
	order, err := taskops.ExecuteWorkOrder(f.ctx, f.st, id, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (core.WorkOrder, error) {
		request := store.RiskOrderCreateRequest{TaskID: id, Subject: subject}
		if subject.HeadSHA != "" {
			request.ChangedPaths = []string{"a.go"}
		}
		order, made, err := f.st.CreateRiskOrderCommand(f.ctx, lease, request)
		if err == nil && !made {
			err = errors.New("risk order was not created")
		}
		return order, err
	})
	planRiskDeliveryOK(f.t, err)
	return order.ID
}

// rate claims a risk order and completes it, as an independent risk agent
// does.
func (f *planRiskDeliveryFixture) rate(orderID string, tier riskpolicy.Tier) {
	f.t.Helper()
	order, err := f.st.GetWorkOrder(f.ctx, orderID)
	planRiskDeliveryOK(f.t, err)
	session := "rater-" + orderID
	_, err = storetest.For(f.st).ClaimWorkOrder(f.ctx, orderID, core.WorkOrderClaim{ClaimantID: "run:risk-agent", SessionID: session, ClientToken: session + "-token",
		Agent: "claude-code", Model: "risk-model", Lease: time.Hour, ExecutionTimeout: time.Hour})
	planRiskDeliveryOK(f.t, err)
	rating, err := taskops.ExecuteWorkOrder(f.ctx, f.st, order.TaskID, core.WorkOrderCmdSubmitRiskRating, func(lease taskops.TaskLease) (core.RiskRating, error) {
		return f.st.CompleteRiskOrderCommand(f.ctx, lease, store.RiskOrderCompleteRequest{WorkOrderID: orderID,
			Claim: core.WorkOrderClaimIdentity{ClaimantID: "run:risk-agent", SessionID: session}, Tier: tier, Reason: "Rated by a risk agent."})
	})
	planRiskDeliveryOK(f.t, err)
	if rating.Tier != tier || rating.Source != core.RiskSourceRiskAgent {
		f.t.Fatalf("risk agent rating = %+v", rating)
	}
}

// history records a rating from before risk orders existed.
func (f *planRiskDeliveryFixture) history(id string, version int, tier riskpolicy.Tier) {
	f.t.Helper()
	_, inserted, err := f.st.RecordRiskRating(f.ctx, core.RiskRating{TaskID: id, Key: core.PlanRiskKey(version), Source: core.RiskSourcePlan, Tier: tier, PlanVersion: version, Reason: "Stated in the plan."})
	planRiskDeliveryOK(f.t, err)
	if !inserted {
		f.t.Fatalf("historical rating of %s version %d was not recorded", id, version)
	}
}

// ratings lists what the server sees for the task and requires a rating of
// the source at the tier, so a case cannot pass on an input that is missing.
func (f *planRiskDeliveryFixture) ratings(id string, source core.RiskSource, tier riskpolicy.Tier) []core.RiskRating {
	f.t.Helper()
	ratings, err := f.view.ListTaskRiskRatings(f.ctx, id)
	planRiskDeliveryOK(f.t, err)
	if !slices.ContainsFunc(ratings, func(r core.RiskRating) bool { return r.Source == source && r.Tier == tier }) {
		f.t.Fatalf("task %s has no %s rating at %s: %+v", id, source, tier, ratings)
	}
	return ratings
}

// unrated requires that the server sees no rating of the task.
func (f *planRiskDeliveryFixture) unrated(id string) {
	f.t.Helper()
	ratings, err := f.view.ListTaskRiskRatings(f.ctx, id)
	planRiskDeliveryOK(f.t, err)
	if len(ratings) != 0 {
		f.t.Fatalf("ratings of %s = %+v, want none", id, ratings)
	}
}

// order creates an order of the stage and claims it through the MCP tool.
func (f *planRiskDeliveryFixture) order(id string, stage core.Stage) string {
	f.t.Helper()
	job := core.Job{ID: id + "-" + string(stage) + "-1", TaskID: id, Stage: stage, State: core.JobPending}
	planRiskDeliveryOK(f.t, f.st.CreateJob(f.ctx, job))
	order := core.WorkOrder{ID: job.ID, TaskID: id, JobID: job.ID, Stage: stage, State: core.WorkOrderQueued}
	if stage == core.StageReview || stage == core.StageVerify {
		order.ReviewRound, order.ReviewSeat, order.BaselineSHA, order.HeadSHA = 1, 1, planRiskDeliveryBase, planRiskDeliveryHead
	}
	planRiskDeliveryOK(f.t, storetest.For(f.st).CreateWorkOrder(f.ctx, order))
	f.claim(job.ID)
	return job.ID
}

func (f *planRiskDeliveryFixture) claim(orderID string) {
	f.t.Helper()
	text, isError := f.call("claim_work_order", map[string]any{"workspace_id": planRiskDeliveryWorkspace, "work_order_id": orderID, "session_id": "session-" + orderID,
		"client_token": "token-" + orderID, "agent": "codex", "model": "test-model", "lease_seconds": 600})
	if isError {
		f.t.Fatalf("claim %s: %s", orderID, text)
	}
}

func (f *planRiskDeliveryFixture) get(orderID string) (string, bool) {
	f.t.Helper()
	return f.call("get_work_order", map[string]any{"workspace_id": planRiskDeliveryWorkspace, "work_order_id": orderID, "session_id": "session-" + orderID})
}

// call posts one tools/call to the server and returns the text of the result.
func (f *planRiskDeliveryFixture) call(tool string, arguments map[string]any) (string, bool) {
	f.t.Helper()
	payload, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": arguments}})
	planRiskDeliveryOK(f.t, err)
	request, err := http.NewRequestWithContext(f.t.Context(), http.MethodPost, f.url, bytes.NewReader(payload))
	planRiskDeliveryOK(f.t, err)
	request.Header.Set("Authorization", "Bearer "+planRiskDeliveryToken)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	planRiskDeliveryOK(f.t, err)
	defer response.Body.Close()
	var envelope struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err = json.NewDecoder(response.Body).Decode(&envelope); err != nil || response.StatusCode != http.StatusOK || len(envelope.Result.Content) != 1 {
		f.t.Fatalf("%s status=%d result=%+v err=%v", tool, response.StatusCode, envelope.Result, err)
	}
	return envelope.Result.Content[0].Text, envelope.Result.IsError
}

func (f *planRiskDeliveryFixture) fields(orderID string, stage core.Stage) map[string]json.RawMessage {
	f.t.Helper()
	text, isError := f.get(orderID)
	if isError {
		f.t.Fatalf("get_work_order %s: %s", orderID, text)
	}
	var fields map[string]json.RawMessage
	planRiskDeliveryOK(f.t, json.Unmarshal([]byte(text), &fields))
	var order core.WorkOrder
	planRiskDeliveryOK(f.t, json.Unmarshal(fields["work_order"], &order))
	if order.ID != orderID || order.Stage != stage || order.State != core.WorkOrderClaimed {
		f.t.Fatalf("delivered order = %s stage %s state %s, want claimed %s order %s", order.ID, order.Stage, order.State, stage, orderID)
	}
	return fields
}

// expect reads the claimed order and requires the whole approved plan of the
// owner first, then the tier beside it. An empty tier means the key is
// absent from the serialized order. The read changes no plan and no rating.
func (f *planRiskDeliveryFixture) expect(orderID string, stage core.Stage, owner string, version int, content string, tier riskpolicy.Tier) {
	f.t.Helper()
	planBefore, ratingsBefore := f.records(owner, version)
	fields := f.fields(orderID, stage)
	raw, ok := fields["approved_spec"]
	if !ok {
		f.t.Fatalf("%s order carries no approved_spec", stage)
	}
	var plan core.SpecVersion
	planRiskDeliveryOK(f.t, json.Unmarshal(raw, &plan))
	if plan.TaskID != owner || plan.Version != version || plan.Content != content || !plan.Approved {
		f.t.Fatalf("%s approved_spec = %+v, want approved version %d of %s", stage, plan, version, owner)
	}
	task, err := f.st.GetTask(f.ctx, owner)
	planRiskDeliveryOK(f.t, err)
	want := planBefore
	want.MaterializedChildren = task.Children
	planRiskDeliverySameJSON(f.t, "approved_spec", raw, want)
	if _, ok = fields["risk_order"]; ok {
		f.t.Fatalf("%s order carries a risk subject", stage)
	}
	got, present := fields[planRiskDeliveryKey]
	switch {
	case tier == "" && present:
		f.t.Fatalf("%s order of an unrated plan carries %s = %s, want no key", stage, planRiskDeliveryKey, got)
	case tier != "" && !present:
		f.t.Fatalf("%s order lacks %s, want %q", stage, planRiskDeliveryKey, tier)
	case tier != "" && string(got) != `"`+string(tier)+`"`:
		f.t.Fatalf("%s order %s = %s, want %q", stage, planRiskDeliveryKey, got, tier)
	}
	planAfter, ratingsAfter := f.records(owner, version)
	if !reflect.DeepEqual(planAfter, planBefore) || !reflect.DeepEqual(ratingsAfter, ratingsBefore) {
		f.t.Fatalf("the read changed records: plan %+v -> %+v, ratings %+v -> %+v", planBefore, planAfter, ratingsBefore, ratingsAfter)
	}
}

func (f *planRiskDeliveryFixture) records(owner string, version int) (core.SpecVersion, []core.RiskRating) {
	f.t.Helper()
	plan, ok, err := f.st.GetSpecVersion(f.ctx, owner, version)
	planRiskDeliveryOK(f.t, err)
	if !ok || !plan.Approved {
		f.t.Fatalf("stored plan %s version %d = %+v, want an approved one", owner, version, plan)
	}
	ratings, err := f.st.ListTaskRiskRatings(f.ctx, owner)
	planRiskDeliveryOK(f.t, err)
	return plan, ratings
}

func planRiskDeliverySameJSON(t *testing.T, name string, got json.RawMessage, want any) {
	t.Helper()
	encoded, err := json.Marshal(want)
	planRiskDeliveryOK(t, err)
	var left, right any
	planRiskDeliveryOK(t, json.Unmarshal(got, &left))
	planRiskDeliveryOK(t, json.Unmarshal(encoded, &right))
	if !reflect.DeepEqual(left, right) {
		t.Fatalf("%s = %s, want %s", name, got, encoded)
	}
}

// inherit creates the parent "owner" with an approved version 1, and a child
// that receives that version. The child has a version 1 of its own, which
// nobody approved, with its own rating.
func (f *planRiskDeliveryFixture) inherit(ownerTier, childTier riskpolicy.Tier) {
	f.t.Helper()
	f.owner(riskpolicy.ModeRecord, planRiskDeliveryOwnerV1, ownerTier)
	f.task("child", riskpolicy.ModeRecord, "owner")
	f.plan("child", planRiskDeliveryChildV1, 1)
	f.rate(f.riskOrder("child", core.RiskOrderSubject{PlanVersion: 1}), childTier)
	f.ratings("owner", core.RiskSourceRiskAgent, ownerTier)
	f.ratings("child", core.RiskSourceRiskAgent, childTier)
	parent, err := f.st.GetTask(f.ctx, "owner")
	planRiskDeliveryOK(f.t, err)
	if len(parent.Children) != 1 || parent.Children[0].ID != "child" {
		f.t.Fatalf("children of the plan owner = %+v", parent.Children)
	}
}

// TestPlanRiskDeliveryByStage reads claimed implement, review, and verify
// orders through get_work_order. Beside the delivered plan, the order states
// the highest tier recorded for exactly that plan version, and it states
// nothing when nobody rated that version or the owner's risk mode is off.
func TestPlanRiskDeliveryByStage(t *testing.T) {
	const low, medium, high = riskpolicy.TierLow, riskpolicy.TierMedium, riskpolicy.TierHigh
	cases := []struct {
		name string
		run  func(t *testing.T, stage core.Stage)
	}{
		{"agent", func(t *testing.T, stage core.Stage) {
			f := newPlanRiskDeliveryFixture(t, stage)
			f.owner(riskpolicy.ModeRecord, planRiskDeliveryOwnerV1, medium)
			f.expect(f.order("owner", stage), stage, "owner", 1, planRiskDeliveryOwnerV1, medium)
		}},
		{"max", func(t *testing.T, stage core.Stage) {
			for _, row := range []struct{ agent, history riskpolicy.Tier }{{medium, high}, {high, medium}} {
				f := newPlanRiskDeliveryFixture(t, stage)
				f.owner(riskpolicy.ModeRecord, planRiskDeliveryOwnerV1, row.agent)
				f.history("owner", 1, row.history)
				orderID := f.order("owner", stage)
				for _, reversed := range []bool{false, true} {
					f.view.reversed = reversed
					f.ratings("owner", core.RiskSourceRiskAgent, row.agent)
					if stored := f.ratings("owner", core.RiskSourcePlan, row.history); len(stored) != 2 || (stored[0].Source == core.RiskSourcePlan) != reversed {
						t.Fatalf("listed ratings = %+v, want two with the historical one first = %t", stored, reversed)
					}
					f.expect(orderID, stage, "owner", 1, planRiskDeliveryOwnerV1, high)
				}
			}
		}},
		{"late", func(t *testing.T, stage core.Stage) {
			f := newPlanRiskDeliveryFixture(t, stage)
			planOrder, _ := f.owner(riskpolicy.ModeRecord, planRiskDeliveryOwnerV1, "")
			f.unrated("owner")
			orderID := f.order("owner", stage)
			f.expect(orderID, stage, "owner", 1, planRiskDeliveryOwnerV1, "")
			f.rate(planOrder, medium)
			plan, _ := f.records("owner", 1)
			if stored := f.ratings("owner", core.RiskSourceRiskAgent, medium); !stored[0].CreatedAt.After(plan.ApprovedAt) {
				t.Fatalf("rating at %s is not after the approval at %s", stored[0].CreatedAt, plan.ApprovedAt)
			}
			f.expect(orderID, stage, "owner", 1, planRiskDeliveryOwnerV1, medium)
		}},
		{"child", func(t *testing.T, stage core.Stage) {
			f := newPlanRiskDeliveryFixture(t, stage)
			f.inherit(medium, high)
			f.expect(f.order("child", stage), stage, "owner", 1, planRiskDeliveryOwnerV1, medium)
		}},
		{"childNewer", func(t *testing.T, stage core.Stage) {
			f := newPlanRiskDeliveryFixture(t, stage)
			f.inherit(medium, low)
			f.plan("owner", planRiskDeliveryOwnerV2, 2)
			f.rate(f.riskOrder("owner", core.RiskOrderSubject{PlanVersion: 2}), high)
			if stored := f.ratings("owner", core.RiskSourceRiskAgent, high); len(stored) != 2 || stored[1].PlanVersion != 2 || stored[1].Tier != high {
				t.Fatalf("parent ratings = %+v, want a higher one of version 2", stored)
			}
			f.expect(f.order("child", stage), stage, "owner", 1, planRiskDeliveryOwnerV1, medium)
		}},
		{"legacy", func(t *testing.T, stage core.Stage) {
			f := newPlanRiskDeliveryFixture(t, stage)
			f.owner(riskpolicy.ModeRecord, planRiskDeliveryOwnerV1, "")
			f.history("owner", 1, medium)
			if stored := f.ratings("owner", core.RiskSourcePlan, medium); len(stored) != 1 {
				t.Fatalf("stored ratings = %+v, want the historical one only", stored)
			}
			f.expect(f.order("owner", stage), stage, "owner", 1, planRiskDeliveryOwnerV1, medium)
		}},
		{"text", func(t *testing.T, stage core.Stage) {
			const content = "## Approach\nOWNER-PLAN-ONE\n\n## Risks\n\nRisk tier: high — the plan says so.\n"
			f := newPlanRiskDeliveryFixture(t, stage)
			planOrder, _ := f.owner(riskpolicy.ModeRecord, content, "")
			f.unrated("owner")
			orderID := f.order("owner", stage)
			f.expect(orderID, stage, "owner", 1, content, "")
			f.rate(planOrder, low)
			f.expect(orderID, stage, "owner", 1, content, low)
		}},
		{"nonPlan", func(t *testing.T, stage core.Stage) {
			planRiskDeliveryDistractor(t, stage, core.RiskRating{Key: core.PersonRiskKey(high), Source: core.RiskSourcePerson, ActorID: "user:operator", PreviousTier: low})
		}},
		{"path", func(t *testing.T, stage core.Stage) {
			planRiskDeliveryDistractor(t, stage, core.RiskRating{Key: core.PathRiskKey(planRiskDeliveryHead), Source: core.RiskSourcePathRule, HeadSHA: planRiskDeliveryHead, BaseSHA: planRiskDeliveryBase})
		}},
		{"reviewer", func(t *testing.T, stage core.Stage) {
			planRiskDeliveryDistractor(t, stage, core.RiskRating{Key: core.ReviewerRiskKey("owner-review-old"), Source: core.RiskSourceReviewer, ReviewWorkOrderID: "owner-review-old", ReviewRound: 1, ReviewSeat: 1})
		}},
		{"enforce", func(t *testing.T, stage core.Stage) {
			f := newPlanRiskDeliveryFixture(t, stage)
			f.owner(riskpolicy.ModeEnforce, planRiskDeliveryOwnerV1, medium)
			if task, err := f.view.GetTask(f.ctx, "owner"); err != nil || !task.SetupContract.Risk.Enforcing() {
				t.Fatalf("risk policy = %+v err=%v, want enforce", task.SetupContract.Risk, err)
			}
			f.expect(f.order("owner", stage), stage, "owner", 1, planRiskDeliveryOwnerV1, medium)
		}},
		{"empty", func(t *testing.T, stage core.Stage) {
			f := newPlanRiskDeliveryFixture(t, stage)
			planOrder, _ := f.owner(riskpolicy.ModeRecord, planRiskDeliveryOwnerV1, "")
			f.unrated("owner")
			orderID := f.order("owner", stage)
			f.expect(orderID, stage, "owner", 1, planRiskDeliveryOwnerV1, "")
			f.rate(planOrder, low)
			f.expect(orderID, stage, "owner", 1, planRiskDeliveryOwnerV1, low)
		}},
		{"other", func(t *testing.T, stage core.Stage) {
			f := newPlanRiskDeliveryFixture(t, stage)
			f.owner(riskpolicy.ModeRecord, planRiskDeliveryOwnerV1, medium)
			f.plan("owner", planRiskDeliveryOwnerV2, 2)
			f.approve("owner", 2)
			if stored := f.ratings("owner", core.RiskSourceRiskAgent, medium); len(stored) != 1 || stored[0].PlanVersion != 1 {
				t.Fatalf("stored ratings = %+v, want one of version 1", stored)
			}
			orderID := f.order("owner", stage)
			f.expect(orderID, stage, "owner", 2, planRiskDeliveryOwnerV2, "")
			f.rate(f.riskOrder("owner", core.RiskOrderSubject{PlanVersion: 2}), low)
			f.expect(orderID, stage, "owner", 2, planRiskDeliveryOwnerV2, low)
		}},
		{"head", func(t *testing.T, stage core.Stage) {
			alone := newPlanRiskDeliveryFixture(t, stage)
			_, headOrder := alone.owner(riskpolicy.ModeRecord, planRiskDeliveryOwnerV1, "")
			alone.rate(headOrder, high)
			if stored := alone.ratings("owner", core.RiskSourceRiskAgent, high); len(stored) != 1 || stored[0].HeadSHA != planRiskDeliveryHead || stored[0].PlanVersion != 0 {
				t.Fatalf("stored ratings = %+v, want one of the head", stored)
			}
			alone.expect(alone.order("owner", stage), stage, "owner", 1, planRiskDeliveryOwnerV1, "")

			above := newPlanRiskDeliveryFixture(t, stage)
			_, headOrder = above.owner(riskpolicy.ModeRecord, planRiskDeliveryOwnerV1, medium)
			above.rate(headOrder, high)
			if stored := above.ratings("owner", core.RiskSourceRiskAgent, high); len(stored) != 2 || stored[1].HeadSHA != planRiskDeliveryHead || stored[1].Tier != high {
				t.Fatalf("stored ratings = %+v, want a higher one of the head", stored)
			}
			above.expect(above.order("owner", stage), stage, "owner", 1, planRiskDeliveryOwnerV1, medium)
		}},
		{"off", func(t *testing.T, stage core.Stage) {
			f := newPlanRiskDeliveryFixture(t, stage)
			f.owner(riskpolicy.ModeRecord, planRiskDeliveryOwnerV1, medium)
			recorded := f.ratings("owner", core.RiskSourceRiskAgent, medium)
			orderID := f.order("owner", stage)
			f.expect(orderID, stage, "owner", 1, planRiskDeliveryOwnerV1, medium)
			for _, policy := range []*riskpolicy.Policy{planRiskDeliveryPolicy(riskpolicy.ModeOff), nil} {
				f.view.policies["owner"] = policy
				if stored := f.ratings("owner", core.RiskSourceRiskAgent, medium); !reflect.DeepEqual(stored, recorded) {
					t.Fatalf("ratings with the mode off = %+v, want %+v", stored, recorded)
				}
				f.expect(orderID, stage, "owner", 1, planRiskDeliveryOwnerV1, "")
			}
			delete(f.view.policies, "owner")
			f.expect(orderID, stage, "owner", 1, planRiskDeliveryOwnerV1, medium)
		}},
		{"ownerMode", func(t *testing.T, stage core.Stage) {
			f := newPlanRiskDeliveryFixture(t, stage)
			f.inherit(medium, high)
			orderID := f.order("child", stage)
			f.view.policies["child"] = planRiskDeliveryPolicy(riskpolicy.ModeOff)
			f.expect(orderID, stage, "owner", 1, planRiskDeliveryOwnerV1, medium)
			f.view.policies["owner"] = planRiskDeliveryPolicy(riskpolicy.ModeOff)
			delete(f.view.policies, "child")
			f.expect(orderID, stage, "owner", 1, planRiskDeliveryOwnerV1, "")
		}},
	}
	for _, tc := range cases {
		for _, stage := range planRiskDeliveryStages {
			t.Run(tc.name+"/"+string(stage), func(t *testing.T) {
				t.Parallel()
				tc.run(t, stage)
			})
		}
	}
	// A plan order and both kinds of risk order carry neither the approved
	// plan nor its tier, while an implement order of the same task does.
	t.Run("excluded", func(t *testing.T) {
		t.Parallel()
		f := newPlanRiskDeliveryFixture(t, core.StageSpec)
		planOrder, headOrder := f.owner(riskpolicy.ModeRecord, planRiskDeliveryOwnerV1, "")
		f.history("owner", 1, medium)
		f.ratings("owner", core.RiskSourcePlan, medium)
		f.expect(f.order("owner", core.StageImplement), core.StageImplement, "owner", 1, planRiskDeliveryOwnerV1, medium)
		absent := func(name string, fields map[string]json.RawMessage) {
			t.Helper()
			for _, key := range []string{"approved_spec", planRiskDeliveryKey} {
				if raw, ok := fields[key]; ok {
					t.Fatalf("%s order carries %s = %s", name, key, raw)
				}
			}
		}
		spec := f.fields(f.order("owner", core.StageSpec), core.StageSpec)
		stored, _ := f.records("owner", 1)
		planRiskDeliverySameJSON(t, "prior_spec", spec["prior_spec"], stored)
		absent("plan", spec)
		for _, row := range []struct {
			name, orderID string
			subject       core.RiskOrderSubject
		}{
			{"plan risk", planOrder, core.RiskOrderSubject{PlanVersion: 1}},
			{"head risk", headOrder, core.RiskOrderSubject{HeadSHA: planRiskDeliveryHead, BaseSHA: planRiskDeliveryBase}},
		} {
			f.claim(row.orderID)
			fields := f.fields(row.orderID, core.StageRisk)
			var contract workorder.RiskContract
			planRiskDeliveryOK(t, json.Unmarshal(fields["risk_order"], &contract))
			if contract.Subject != row.subject {
				t.Fatalf("%s subject = %+v, want %+v", row.name, contract.Subject, row.subject)
			}
			absent(row.name, fields)
		}
	})
}

// planRiskDeliveryDistractor adds a high rating of a source that rates no
// plan. The row names the delivered version by mistake. It still never beats
// the plan's own rating, and alone it gives no tier.
func planRiskDeliveryDistractor(t *testing.T, stage core.Stage, stray core.RiskRating) {
	t.Helper()
	stray.Seq, stray.TaskID, stray.Tier, stray.PlanVersion, stray.Reason, stray.CreatedAt = 99, "owner", riskpolicy.TierHigh, 1, "Rates no plan.", time.Now().UTC()
	planRiskDeliveryOK(t, stray.Validate())
	for _, rated := range []riskpolicy.Tier{riskpolicy.TierMedium, ""} {
		f := newPlanRiskDeliveryFixture(t, stage)
		f.owner(riskpolicy.ModeRecord, planRiskDeliveryOwnerV1, rated)
		f.view.planted["owner"] = []core.RiskRating{stray}
		want := 1
		if rated != "" {
			f.ratings("owner", core.RiskSourceRiskAgent, rated)
			want = 2
		}
		if listed := f.ratings("owner", stray.Source, riskpolicy.TierHigh); len(listed) != want {
			t.Fatalf("listed ratings = %+v, want %d", listed, want)
		}
		f.expect(f.order("owner", stage), stage, "owner", 1, planRiskDeliveryOwnerV1, rated)
	}
}

// TestPlanRiskDeliveryReadError makes only the ratings read fail. The order
// must return that error and never show the plan as unrated.
func TestPlanRiskDeliveryReadError(t *testing.T) {
	for _, stage := range planRiskDeliveryStages {
		t.Run(string(stage), func(t *testing.T) {
			t.Parallel()
			f := newPlanRiskDeliveryFixture(t, stage)
			f.inherit(riskpolicy.TierMedium, riskpolicy.TierHigh)
			orderID := f.order("child", stage)
			f.expect(orderID, stage, "owner", 1, planRiskDeliveryOwnerV1, riskpolicy.TierMedium)

			f.view.fail, f.view.lists = errors.New("ratings-read-sentinel"), nil
			text, isError := f.get(orderID)
			if !slices.Equal(f.view.lists, []string{"owner"}) {
				t.Fatalf("ratings reads = %v, want one of the plan owner", f.view.lists)
			}
			if !isError || !strings.Contains(text, "ratings-read-sentinel") {
				t.Fatalf("get_work_order with a failed ratings read: error=%t text=%.200s", isError, text)
			}

			f.view.fail = nil
			f.expect(orderID, stage, "owner", 1, planRiskDeliveryOwnerV1, riskpolicy.TierMedium)
		})
	}
}
