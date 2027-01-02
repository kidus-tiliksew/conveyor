package workorder

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// TestStaleContextClaims proves the service side of stale context. Under the
// block policy a list shows the order as not claimable and the claim is
// refused before any write. Under the default warn policy the claim goes
// ahead, and its answer and its contract name the change that the claim saw.
// A task in a crate gets the same answer as one in no crate.
func TestStaleContextClaims(t *testing.T) {
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "demo"), store.Actor{ID: store.UserActorID("owner"), Role: core.ActorUser})
	st := store.NewMemory()
	cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "app", Base: "main"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"implement": {Execution: config.ExecutionMCP, TimeoutText: "4h", Timeout: 4 * time.Hour}}}}
	const designID = "design-stale-claim"
	content := func(version string) string {
		return "# Stale claim " + version + "\n\n```conveyor:governs\n- repo: elsewhere\n  paths:\n    - internal/**\n```"
	}
	if _, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: designID, Title: "Stale claim", Category: "Component design"}, core.SystemDesignVersion{Content: content("v1"), Origin: core.SystemDesignOriginOperator}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ConfirmSystemDesignVersion(ctx, designID, 1, 0); err != nil {
		t.Fatal(err)
	}
	crate, err := st.(store.CrateStore).CreateCrate(ctx, store.CrateInput{Name: "Stale crate"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := pack.Load("")
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{Store: st, Pack: p, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }}
	orders := map[string]string{}
	for _, id := range []string{"stale-claim-plain", "stale-claim-crate"} {
		task := core.Task{ID: id, Workspace: "demo", Repo: "app", BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
		if id == "stale-claim-crate" {
			task.Crate = &core.TaskCrate{ID: crate.ID, Name: crate.Name}
		}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		if _, err := st.UpdateTaskContext(ctx, id, store.TaskContextChange{Add: store.TaskContextInput{DesignIDs: []string{designID}}}); err != nil {
			t.Fatal(err)
		}
		job := core.Job{ID: id + "-implement-1", TaskID: id, Stage: core.StageImplement, State: core.JobPending}
		if _, err := storetest.CreateStageWorkOrder(ctx, st, job, core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: id, Stage: core.StageImplement, State: core.WorkOrderQueued, CreatedAt: task.CreatedAt}); err != nil {
			t.Fatal(err)
		}
		orders[id] = job.ID
	}
	if _, err := st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: designID, Content: content("v2"), Origin: core.SystemDesignOriginOperator}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ConfirmSystemDesignVersion(ctx, designID, 2, 1); err != nil {
		t.Fatal(err)
	}
	want := core.StaleContextChange{Kind: core.StaleContextSystemDesign, ID: designID, PinnedVersion: 1, CurrentVersion: 2, Reason: core.StaleContextReasonNewVersion}
	claimant := core.TaskRunClaimantID("owner")

	if _, err := st.SetStaleContextPolicy(ctx, core.StaleContextBlock); err != nil {
		t.Fatal(err)
	}
	page, err := s.ListPage(ctx, store.LiveWorkOrderQuery{Limit: 50}, func(_ context.Context, items []core.WorkOrder) []core.WorkOrder { return items })
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range page.Items {
		if item.Claimable || item.StaleContext == nil || item.StaleContext.Policy != core.StaleContextBlock || len(item.StaleContext.Changes) != 1 || item.StaleContext.Changes[0] != want || item.ClaimRefusalReason == "" {
			t.Fatalf("listed order under block = %+v", item)
		}
	}
	for id, orderID := range orders {
		_, err := s.Claim(ctx, orderID, core.WorkOrderClaim{ClaimantID: claimant, SessionID: "blocked-" + id, ClientToken: "blocked-token-" + id, Agent: "claude-code", Model: "model", Lease: time.Hour})
		var refusal *core.Refusal
		if !errors.As(err, &refusal) || refusal.Code != core.StaleContextRefusalCode || refusal.NextStep == nil || refusal.NextStep.Actor != core.RefusalOperator || !strings.Contains(refusal.Message, designID) {
			t.Fatalf("%s: claim under block = %v, want a stale_context refusal naming %s", id, err, designID)
		}
		stored, err := st.GetWorkOrder(ctx, orderID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.State != core.WorkOrderQueued || stored.AttemptID != "" {
			t.Fatalf("%s: refused claim changed the order: %+v", id, stored)
		}
	}

	if _, err := st.SetStaleContextPolicy(ctx, core.StaleContextWarn); err != nil {
		t.Fatal(err)
	}
	for id, orderID := range orders {
		session := "warned-" + id
		claimed, err := s.Claim(ctx, orderID, core.WorkOrderClaim{ClaimantID: claimant, SessionID: session, ClientToken: "warned-token-" + id, Agent: "claude-code", Model: "model", Lease: time.Hour})
		if err != nil {
			t.Fatalf("%s: claim under warn: %v", id, err)
		}
		if claimed.StaleContextAtClaim == nil || len(claimed.StaleContextAtClaim.Changes) != 1 || claimed.StaleContextAtClaim.Changes[0] != want || claimed.StaleContextAtClaim.AttemptID != claimed.AttemptID {
			t.Fatalf("%s: claim answer = %+v, want the warned change", id, claimed.StaleContextAtClaim)
		}
		contract, err := s.Get(ctx, orderID, session)
		if err != nil {
			t.Fatal(err)
		}
		if contract.Order.StaleContextAtClaim == nil || contract.Order.StaleContextAtClaim.Changes[0] != want {
			t.Fatalf("%s: contract order = %+v, want the warned change", id, contract.Order.StaleContextAtClaim)
		}
		if prompt := contract.Outbound().RolePrompt; !strings.Contains(prompt, "# Stale context") || !strings.Contains(prompt, "System Design "+designID+" moved from version 1 to version 2.") {
			t.Fatalf("%s: role prompt does not name the change:\n%s", id, prompt)
		}
	}
}
