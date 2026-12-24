package workorder

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// TestImplementClaimDesignPins proves the session reads the design version
// confirmed between queue entry and claim: the claim response and the
// contract both name v2, a pending v3 is never taken, and a confirmation under
// the live claim changes neither a refresh, a renewal, nor a later contract
// (DEC-185(2); feature-stops-clear-themselves change 2). The design governs
// another repository, so only the attachment can deliver it.
func TestImplementClaimDesignPins(t *testing.T) {
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "demo"), store.Actor{ID: store.UserActorID("owner"), Role: core.ActorUser})
	st := store.NewMemory()
	cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "app", Base: "main"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"implement": {Execution: config.ExecutionMCP, TimeoutText: "4h", Timeout: 4 * time.Hour}}}}
	const designID = "design-claim-pin"
	content := func(version string) string {
		// Each version cites its own decision: v1 DEC-1, v2 DEC-2, v3 DEC-3.
		return "# Claim pin " + version + "\n\nDEC-" + strings.TrimPrefix(version, "v") + "\n\n```conveyor:governs\n- repo: elsewhere\n  paths:\n    - internal/**\n```"
	}
	confirm := func(version int) {
		t.Helper()
		if _, _, err := st.ConfirmSystemDesignVersion(ctx, designID, version, version-1); err != nil {
			t.Fatal(err)
		}
	}
	propose := func(version string) {
		t.Helper()
		if _, err := st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: designID, Content: content(version), Origin: core.SystemDesignOriginOperator}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: designID, Title: "Claim pin", Category: "Component design"}, core.SystemDesignVersion{Content: content("v1"), Origin: core.SystemDesignOriginOperator}); err != nil {
		t.Fatal(err)
	}
	confirm(1)
	for range 4 {
		decision, err := st.ProposeDecision(ctx, core.Decision{Statement: "Fixture rule.", Context: "Fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = st.ConfirmDecision(ctx, decision.ID); err != nil {
			t.Fatal(err)
		}
	}
	task := core.Task{ID: "implement-claim-pins", Workspace: "demo", Repo: "app", BaseBranch: "main", Branch: "conveyor/task-implement-claim-pins", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateTaskContext(ctx, task.ID, store.TaskContextChange{Add: store.TaskContextInput{DesignIDs: []string{designID}}}); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if _, err := storetest.CreateStageWorkOrder(ctx, st, job, core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: task.ID, Stage: core.StageImplement, State: core.WorkOrderQueued, CreatedAt: task.CreatedAt}); err != nil {
		t.Fatal(err)
	}
	// A revision is confirmed while the order waits, and a newer one stays
	// pending.
	propose("v2")
	confirm(2)
	propose("v3")

	p, err := pack.Load("")
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{Store: st, Pack: p, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }}
	const session = "implement-claim-pins-session"
	claimant := core.TaskRunClaimantID("owner")
	order, err := s.Claim(ctx, job.ID, core.WorkOrderClaim{ClaimantID: claimant, SessionID: session, ClientToken: "implement-claim-pins-token", Agent: "claude-code", Model: "model", Lease: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	requireDelivered := func(label string, references *core.GovernanceView, decisions string, omitted int, note string) {
		t.Helper()
		if references == nil {
			t.Fatalf("%s: no governance references", label)
		}
		if got := string(core.JSONPayload(references.Decisions)); got != decisions || references.OmittedDecisionCount != omitted || references.DecisionListNote != note {
			t.Fatalf("%s: decisions %s, count %d, note %q; want %s, %d, %q", label, got, references.OmittedDecisionCount, references.DecisionListNote, decisions, omitted, note)
		}
		for _, design := range references.Designs {
			if design.ID == designID {
				if design.Version != 2 || design.Group != core.GovernanceDesignAttached {
					t.Fatalf("%s: delivered %s v%d group %q, want v2 attached", label, designID, design.Version, design.Group)
				}
				return
			}
		}
		t.Fatalf("%s: %s missing from %+v", label, designID, references.Designs)
	}
	requireContract := func(label string) {
		t.Helper()
		contract, getErr := s.Get(ctx, order.ID, session)
		if getErr != nil {
			t.Fatal(getErr)
		}
		prompt := contract.Outbound().RolePrompt
		if !strings.Contains(prompt, "- "+designID+" v2:") || strings.Contains(prompt, designID+" v1:") || strings.Contains(prompt, designID+" v3:") {
			t.Fatalf("%s: contract does not list %s v2 alone:\n%s", label, designID, prompt)
		}
		// The attached v2 cites DEC-2. The v1 before the claim cites DEC-1 and
		// the v3 beside it cites DEC-3.
		if !strings.Contains(prompt, "- DEC-2: Fixture rule.\n") || strings.Contains(prompt, "- DEC-1:") || strings.Contains(prompt, "- DEC-3:") || strings.Contains(prompt, "- DEC-4:") ||
			!strings.Contains(prompt, "Confirmed decisions left out of this list: 3. "+core.ClaimDecisionReadNote) {
			t.Fatalf("%s: contract does not list DEC-2 alone:\n%s", label, prompt)
		}
	}
	delivery := s.DeliverOrder(ctx, order, DeliverClaim)
	if delivery.GovernanceReferencesError != "" {
		t.Fatalf("claim delivery error = %s", delivery.GovernanceReferencesError)
	}
	requireDelivered("claim response", delivery.GovernanceReferences, `[{"id":"DEC-2","status":"confirmed","summary":"Fixture rule."}]`, 3, core.ClaimDecisionReadNote)
	requireContract("contract after claim")

	// Confirming the pending v3 under the live claim moves nothing the
	// session reads.
	confirm(3)
	refreshed, err := s.RefreshContext(ctx, order.ID, session, "")
	if err != nil {
		t.Fatal(err)
	}
	requireDelivered("refresh response", s.DeliverFreshness(ctx, order.ID, refreshed).GovernanceReferences, `[]`, 4, core.UnlistedDecisionNote)
	renewed, err := s.RenewClaimWithLease(ctx, core.WorkOrderClaimIdentity{ClaimantID: claimant, SessionID: session}, order.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	requireDelivered("renewal response", s.DeliverOrder(ctx, renewed, RenewalDeliveryMode(renewed.State)).GovernanceReferences, `[]`, 4, core.UnlistedDecisionNote)
	requireContract("contract under a live claim")
	events, err := st.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	adds := 0
	for _, event := range events {
		if event.Kind == store.TaskContextDesignAdded {
			adds++
		}
	}
	if adds != 2 {
		t.Fatalf("design add events = %d, want the attachment and the claim advance", adds)
	}
}
