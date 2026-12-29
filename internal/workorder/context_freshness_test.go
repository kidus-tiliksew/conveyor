package workorder

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

type freshnessFixtureStore struct {
	store.Store
	failFetch, failObservation, removeOnFetch bool
	hidden                                    string
	afterFetch                                func(core.WorkOrder) core.WorkOrder
	fetched                                   bool
}

func (s *freshnessFixtureStore) GetWorkOrder(ctx context.Context, id string) (core.WorkOrder, error) {
	o, e := s.Store.GetWorkOrder(ctx, id)
	if e == nil && s.fetched && s.afterFetch != nil {
		o = s.afterFetch(o)
	}
	return o, e
}

func (s *freshnessFixtureStore) GetArtifact(ctx context.Context, id string) (core.Artifact, []byte, error) {
	if s.failFetch {
		return core.Artifact{}, nil, errors.New("private-storage-token=never-return-this")
	}
	a, b, e := s.Store.GetArtifact(ctx, id)
	s.fetched = true
	if s.removeOnFetch {
		s.hidden = id
	}
	return a, b, e
}

func TestArtifactFetchRechecksAttemptAndDeadline(t *testing.T) {
	for _, change := range []struct {
		name   string
		mutate func(core.WorkOrder) core.WorkOrder
	}{
		{"attempt", func(o core.WorkOrder) core.WorkOrder { o.AttemptID = "replacement"; return o }},
		{"deadline", func(o core.WorkOrder) core.WorkOrder { o.ExecutionDeadline = time.Now().Add(-time.Minute); return o }},
		{"lease", func(o core.WorkOrder) core.WorkOrder { o.LeaseExpiresAt = time.Now().Add(-time.Minute); return o }},
	} {
		t.Run(change.name, func(t *testing.T) {
			ctx, s, st, order := freshnessService(t)
			a, e := st.CreateArtifact(ctx, core.Artifact{Name: "context.md", ContentType: "text/markdown", TaskID: order.TaskID}, []byte("context"))
			if e != nil {
				t.Fatal(e)
			}
			st.afterFetch = change.mutate
			r, e := s.ReadArtifact(ctx, order.ID, order.SessionID, a.ID)
			if e == nil || r.Data != "" || r.FetchReceipt != nil {
				t.Fatal("stale read delivered content")
			}
			events, _ := st.ListEvents(ctx, order.TaskID)
			for _, event := range events {
				if event.Kind == "context.artifact_fetch_observed" {
					t.Fatal("stale read recorded fetch")
				}
			}
		})
	}
}
func (s *freshnessFixtureStore) ListArtifactsForLineage(ctx context.Context, nodes []core.LineageNode) ([]core.Artifact, error) {
	artifacts, e := s.Store.ListArtifactsForLineage(ctx, nodes)
	if s.hidden == "" {
		return artifacts, e
	}
	out := artifacts[:0]
	for _, a := range artifacts {
		if a.ID != s.hidden {
			out = append(out, a)
		}
	}
	return out, e
}
func (s *freshnessFixtureStore) RecordContextObservation(ctx context.Context, l taskops.TaskLease, o core.ContextObservation) (core.ContextObservation, error) {
	if s.failObservation {
		return core.ContextObservation{}, errors.New("private observation exception")
	}
	return s.Store.(store.ContextObservationStore).RecordContextObservation(ctx, l, o)
}
func (s *freshnessFixtureStore) RecordInProcessContextObservation(ctx context.Context, l taskops.TaskLease, o core.ContextObservation) (core.ContextObservation, error) {
	return s.Store.(store.ContextObservationStore).RecordInProcessContextObservation(ctx, l, o)
}
func freshnessService(t *testing.T) (context.Context, *Service, *freshnessFixtureStore, core.WorkOrder) {
	t.Helper()
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "demo"), store.Actor{ID: store.UserActorID("owner"), Role: core.ActorUser})
	st := store.NewMemory()
	task := core.Task{ID: "fresh-task", Workspace: "demo", State: core.TaskRunning, Repo: "conveyor", Branch: "task-branch"}
	if e := st.CreateTask(ctx, task); e != nil {
		t.Fatal(e)
	}
	job := core.Job{ID: "fresh-order", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if e := st.CreateJob(ctx, job); e != nil {
		t.Fatal(e)
	}
	if e := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: job.Stage, State: core.WorkOrderQueued}); e != nil {
		t.Fatal(e)
	}
	order, e := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("owner"), SessionID: "session", ClientToken: "secret", Lease: time.Minute})
	if e != nil {
		t.Fatal(e)
	}
	wrapper := &freshnessFixtureStore{Store: st}
	p, e := pack.Load("")
	if e != nil {
		t.Fatal(e)
	}
	return ctx, &Service{Store: wrapper, Pack: p}, wrapper, order
}
func TestContextRefreshCorrectionFetchFailureReplayAndAttemptIsolation(t *testing.T) {
	ctx, s, st, order := freshnessService(t)
	initial, e := s.Get(ctx, order.ID, order.SessionID)
	first := initial.ContextFreshness
	if e != nil || !first.ObservationRecorded || first.ComparisonStatus != "unavailable" {
		t.Fatalf("first=%+v error=%v", first, e)
	}
	a, e := st.CreateArtifact(ctx, core.Artifact{Name: "correction.md", ContentType: "text/markdown", TaskID: order.TaskID}, []byte("later correction"))
	if e != nil {
		t.Fatal(e)
	}
	next, e := s.RefreshContext(ctx, order.ID, order.SessionID, first.SelectionRevision)
	if e != nil || next.ComparisonStatus != "changed" || next.Additions.Count != 1 || next.UnfetchedAdditions != 1 || next.Additions.Items[0].ArtifactID != a.ID {
		t.Fatalf("next=%+v error=%v", next, e)
	}
	st.failFetch = true
	failed, e := s.ReadArtifact(ctx, order.ID, order.SessionID, a.ID)
	if e != nil || failed.Data != "" || failed.FetchReceipt == nil || failed.FetchReceipt.Outcome != "fetch_failed" || failed.FetchReceipt.ContentDigest != "" {
		t.Fatalf("failure=%+v error=%v", failed, e)
	}
	st.failFetch = false
	read, e := s.ReadArtifact(ctx, order.ID, order.SessionID, a.ID)
	if e != nil || read.FetchReceipt == nil || read.FetchReceipt.Outcome != "fetched" || read.FetchReceipt.ContentDigest != a.ID || read.FetchReceipt.ReturnedBytes != a.SizeBytes {
		t.Fatalf("read=%+v err=%v", read, e)
	}
	again, e := s.ReadArtifact(ctx, order.ID, order.SessionID, a.ID)
	if e != nil || again.FetchReceipt.ID != read.FetchReceipt.ID || !again.FetchReceipt.ObservedAt.Equal(read.FetchReceipt.ObservedAt) {
		t.Fatal("fetch replay changed receipt")
	}
	refreshed, e := s.RefreshContext(ctx, order.ID, order.SessionID, next.SelectionRevision)
	if e != nil || refreshed.SelectionRevision != next.SelectionRevision || refreshed.ComparisonStatus != "unchanged" || !refreshed.Deliveries[0].Fetched || !refreshed.Deliveries[0].Failed || refreshed.AcknowledgementSupported || refreshed.Deliveries[0].Acknowledgement != "not_recorded" {
		t.Fatalf("refresh=%+v error=%v", refreshed, e)
	}
	events, _ := st.ListEvents(ctx, order.TaskID)
	fetches := 0
	for _, ev := range events {
		if ev.Kind == "context.artifact_fetch_observed" {
			fetches++
			if strings.Contains(string(ev.Payload), "later correction") || strings.Contains(string(ev.Payload), "never-return") {
				t.Fatal("event leaked bytes or exception")
			}
		}
	}
	if fetches != 2 {
		t.Fatalf("fetch count %d", fetches)
	}
	successor := order
	successor.AttemptID = "successor"
	if len(store.ContextHistory(events, successor)) != 0 {
		t.Fatal("prior attempt became fetched")
	}
	st.failObservation = true
	read, e = s.ReadArtifact(ctx, order.ID, order.SessionID, a.ID)
	if e != nil || read.ContextFreshness.ObservationRecorded || read.FetchReceipt != nil || read.ContextFreshness.Diagnostic != "observation_unavailable" {
		t.Fatal("unavailable observation presented as receipt")
	}
	for _, test := range []struct {
		ctx         context.Context
		id, session string
	}{{store.WithWorkspace(ctx, "foreign"), order.ID, order.SessionID}, {store.WithActor(ctx, store.Actor{ID: "user:foreign", Role: core.ActorUser}), order.ID, order.SessionID}, {ctx, order.ID, "other"}, {ctx, "missing", order.SessionID}} {
		if _, err := s.RefreshContext(test.ctx, test.id, test.session, first.SelectionRevision); err == nil {
			t.Fatal("foreign scope admitted")
		}
	}
	unknown, e := s.RefreshContext(ctx, order.ID, order.SessionID, strings.Repeat("f", 64))
	if e != nil || unknown.ComparisonStatus != "unavailable" || unknown.Additions.Count != 0 {
		t.Fatal("unknown baseline treated as known")
	}
}

func TestArtifactRemovalDuringFetchDoesNotReturnBytesOrReceipt(t *testing.T) {
	ctx, s, st, order := freshnessService(t)
	a, e := st.CreateArtifact(ctx, core.Artifact{Name: "removed.md", ContentType: "text/markdown", TaskID: order.TaskID}, []byte("removed"))
	if e != nil {
		t.Fatal(e)
	}
	st.removeOnFetch = true
	read, e := s.ReadArtifact(ctx, order.ID, order.SessionID, a.ID)
	if e == nil || read.Data != "" || read.FetchReceipt != nil {
		t.Fatal("removed attachment retained capability")
	}
	events, _ := st.ListEvents(ctx, order.TaskID)
	for _, e := range events {
		if e.Kind == "context.artifact_fetch_observed" {
			t.Fatal("unauthorized target-specific receipt")
		}
	}
}
func TestContextRefreshPreservesPinnedAuthorityAndReportsReferenceChanges(t *testing.T) {
	ctx, s, st, order := freshnessService(t)
	// Pure authority decoration retains exact provided pins, independent of delivery receipts.
	lineage, e := s.lineageForOrder(ctx, order)
	if e != nil {
		t.Fatal(e)
	}
	req := []core.ServedRequirementContext{{ID: "req-pin", Version: 2}}
	gov := &core.GovernanceSnapshot{Designs: []core.GovernanceDesignContext{{ID: "design-pin", Version: 3}}}
	first := core.WithContextAuthority(lineage.Snapshot, "pinned", req, gov)
	order.Stage = core.StageReview
	order.ServedRequirementSnapshot = req
	order.GovernanceSnapshot = gov
	pinned, e := s.freshnessSnapshot(ctx, order, lineage.Snapshot)
	if e != nil || pinned.Revision != first.Revision {
		t.Fatalf("pin changed: %v", e)
	}
	changed := core.WithContextAuthority(lineage.Snapshot, "live", []core.ServedRequirementContext{{ID: "req-pin", Version: 4}}, gov)
	f := core.CompareContext(changed, &pinned)
	if !f.AuthorityReferenceChanged || f.PriorAuthoritySource != "pinned" || f.PriorAuthorityDigest != pinned.AuthorityDigest || len(f.PriorAuthorityReferences) != 2 || order.ServedRequirementSnapshot[0].Version != 2 || order.GovernanceSnapshot.Designs[0].Version != 3 {
		t.Fatal("authority drift changed pins")
	}
	_ = st
}

// TestVerifyRefreshReportsLiveAuthorityDivergence proves that a refresh of a
// claimed verify order compares its pins with the task's live authority and
// reports each difference without repinning (component-context-freshness,
// Pinned verify authority).
func TestVerifyRefreshReportsLiveAuthorityDivergence(t *testing.T) {
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "demo"), store.Actor{ID: store.UserActorID("owner"), Role: core.ActorUser})
	st := store.NewMemory()
	cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "app", Base: "main"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"verify": {Execution: config.ExecutionMCP, TimeoutText: "1h", Timeout: time.Hour}}}}
	designContent := func(note string) string {
		return "# Design\n\n" + note + "\n\n```conveyor:governs\n- repo: app\n  paths:\n    - internal/**\n```"
	}
	if _, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-live", Title: "Live design", Category: "Architecture"}, core.SystemDesignVersion{Content: designContent("First."), Origin: core.SystemDesignOriginOperator}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ConfirmSystemDesignVersion(ctx, "design-live", 1); err != nil {
		t.Fatal(err)
	}
	task := core.Task{ID: "verify-divergence", Workspace: "demo", Repo: "app", State: core.TaskRunning, NextStage: core.StageVerify, ReviewedHeadSHA: strings.Repeat("a", 40), CreatedAt: time.Now().UTC()}
	task.SetupContract.VerifyStage = true
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: task.ID + "-verify-1", TaskID: task.ID, Stage: core.StageVerify, State: core.JobPending}
	if _, err := storetest.CreateStageWorkOrder(ctx, st, job, core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: task.ID, Stage: core.StageVerify, State: core.WorkOrderQueued, HeadSHA: task.ReviewedHeadSHA, CreatedAt: task.CreatedAt}); err != nil {
		t.Fatal(err)
	}
	p, err := pack.Load("")
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{Store: st, Pack: p, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }}
	order, err := s.Claim(ctx, job.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("owner"), SessionID: "verify-session", ClientToken: "verify-token", Lease: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Get(ctx, order.ID, "verify-session"); err != nil {
		t.Fatal(err)
	}
	same, err := s.RefreshContext(ctx, order.ID, "verify-session", "")
	if err != nil || same.ComparisonStatus != "unchanged" || len(same.AuthorityDivergence) != 0 || same.AuthorityDivergenceRemedy != "" {
		t.Fatalf("refresh with equal authority = %+v, %v", same, err)
	}

	// The operator attaches a requirement and a newer design version is
	// confirmed while the claim is live.
	requirement := core.RequirementVersion{Content: "# req-late\n\n```conveyor:requirements\n- id: REQ-1\n  statement: Observe the late requirement.\n```", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Observe the late requirement."}}, Origin: core.RequirementOriginOperator}
	if _, _, err = st.CreateRequirement(ctx, core.Requirement{ID: "req-late", Title: "Late"}, requirement); err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, "req-late", 1); err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ProposeTaskContext(ctx, core.TaskContextProposalInput{TaskID: task.ID, TargetKind: core.TaskContextProposalRequirement, TargetID: "req-late", Source: core.TaskContextProposalTriage, Justification: "The task changes the late behavior."}); err != nil {
		t.Fatal(err)
	}
	if _, err = st.ConfirmTaskContextProposal(ctx, task.ID, core.TaskContextProposalRequirement, "req-late"); err != nil {
		t.Fatal(err)
	}
	if _, err = st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: "design-live", Content: designContent("Second."), Origin: core.SystemDesignOriginOperator}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, "design-live", 2); err != nil {
		t.Fatal(err)
	}

	diverged, err := s.RefreshContext(ctx, order.ID, "verify-session", "")
	if err != nil {
		t.Fatal(err)
	}
	want := []core.ContextAuthorityDivergence{{Kind: "requirement", DocumentID: "req-late", PinnedVersion: 0, LiveVersion: 1}, {Kind: "system_design", DocumentID: "design-live", PinnedVersion: 1, LiveVersion: 2}}
	if diverged.ComparisonStatus != core.ContextAuthorityDiverged || diverged.AuthorityDivergenceCount != 2 || diverged.AuthorityDivergenceRemedy != core.ContextAuthorityDivergenceRemedy || !reflect.DeepEqual(diverged.AuthorityDivergence, want) {
		t.Fatalf("diverged refresh = status %q count %d remedy %q entries %+v", diverged.ComparisonStatus, diverged.AuthorityDivergenceCount, diverged.AuthorityDivergenceRemedy, diverged.AuthorityDivergence)
	}
	// The remedy gives the order back with a plain release before the seal,
	// names the factory's own recovery after a delay up to the retry limit,
	// quotes the next-step summaries that recovery shows while it waits and at
	// the limit, and keeps the sealed context warning and both pin exceptions
	// (feature-stops-clear-themselves changes 1 and 4; DEC-185(1), DEC-185(4)).
	waitingEntry, ok := nextaction.Lookup(nextaction.KindStalled, nextaction.StallRetrySuppressed, "", "")
	if !ok {
		t.Fatal("no next step for a suppressed retry")
	}
	exhaustedEntry, ok := nextaction.Lookup(nextaction.KindStalled, nextaction.StallAutomaticRecoveryExhausted, "", "")
	if !ok {
		t.Fatal("no next step for exhausted recovery")
	}
	// The summary at the limit carries a count and the release reason, so the
	// remedy describes it and quotes only the waiting sentence.
	waiting, exhausted := waitingEntry.Summary(nextaction.Vars{}), exhaustedEntry.Summary(nextaction.Vars{Recoveries: 2, LastFailure: "authority moved"})
	for _, sentence := range []string{
		"If the change affects kit selection, use release_work_order before you seal the context.",
		"Give the reason without a checkpoint or decision request, even if a context exists.",
		"The factory recovers the order after a delay until it reaches the retry limit.",
		"While it waits, the next step says \"" + waiting + "\"",
		"At the limit, the next step gives the number of recoveries and shows the release reason.",
		"The next claim uses current versions unless a record binds the old versions.",
		"A sealed context, including a checkpoint, binds them.",
		"An unresolved operation or an unused recovery authorization also binds them.",
	} {
		if !strings.Contains(diverged.AuthorityDivergenceRemedy, sentence) {
			t.Fatalf("remedy %q lacks %q", diverged.AuthorityDivergenceRemedy, sentence)
		}
	}
	if waiting != "No one can claim this order yet. Conveyor waits before it recovers a plain release." || exhausted != "Automatic recovery stopped after 2 recoveries. Last failure: authority moved." {
		t.Fatalf("recovery next steps changed: %q and %q; update the quoted remedy", waiting, exhausted)
	}
	for _, retired := range []string{"Automatic recovery is exhausted", "After an operator recovers the order", "operator checkpoint reached", "Wait for Conveyor to recover a plain release, or for an operator"} {
		if strings.Contains(diverged.AuthorityDivergenceRemedy, retired) {
			t.Fatalf("remedy %q still holds %q", diverged.AuthorityDivergenceRemedy, retired)
		}
	}
	stored, err := st.GetWorkOrder(ctx, order.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.ServedRequirementSnapshot) != 0 || stored.GovernanceSnapshot == nil || len(stored.GovernanceSnapshot.Designs) != 1 || stored.GovernanceSnapshot.Designs[0].Version != 1 {
		t.Fatalf("refresh repinned the claim: requirements=%+v governance=%+v", stored.ServedRequirementSnapshot, stored.GovernanceSnapshot)
	}
	events, err := st.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	recorded := ""
	for _, e := range events {
		if e.Kind == "context.refresh_observed" {
			var payload struct {
				ComparisonStatus string `json:"comparison_status"`
			}
			if err = json.Unmarshal(e.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			recorded = payload.ComparisonStatus
		}
	}
	if recorded != core.ContextAuthorityDiverged {
		t.Fatalf("recorded refresh status = %q", recorded)
	}
}

// A confirmed move changes the parents that a refresh compares. A verify claim
// reports the difference and keeps its fixed versions, and an implement claim
// sees changed authority.
func TestRefreshComparesParentRequirements(t *testing.T) {
	fixture := func(t *testing.T, stage core.Stage) (context.Context, *Service, store.Store, core.WorkOrder) {
		t.Helper()
		ctx := store.WithActor(store.WithWorkspace(t.Context(), "demo"), store.Actor{ID: store.UserActorID("owner"), Role: core.ActorUser})
		st := store.NewMemory()
		scopeTree(t, ctx, st, [2]string{"req-1", ""}, [2]string{"req-2", "req-1"}, [2]string{"req-3", "req-2"}, [2]string{"req-5", ""})
		task := core.Task{ID: "parents-" + string(stage), Workspace: "demo", Repo: "app", State: core.TaskRunning, NextStage: stage, CreatedAt: time.Now().UTC()}
		order := core.WorkOrder{ID: task.ID + "-1", JobID: task.ID + "-1", TaskID: task.ID, Stage: stage, State: core.WorkOrderQueued, CreatedAt: task.CreatedAt}
		if stage == core.StageVerify {
			task.SetupContract.VerifyStage = true
			task.ReviewedHeadSHA = strings.Repeat("a", 40)
			order.HeadSHA = task.ReviewedHeadSHA
		}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		serveRequirement(t, ctx, st, task.ID, "req-3")
		if _, err := storetest.CreateStageWorkOrder(ctx, st, core.Job{ID: order.JobID, TaskID: task.ID, Stage: stage, State: core.JobPending}, order); err != nil {
			t.Fatal(err)
		}
		p, err := pack.Load("")
		if err != nil {
			t.Fatal(err)
		}
		cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "app", Base: "main"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{string(stage): {Execution: config.ExecutionMCP, TimeoutText: "1h", Timeout: time.Hour}}}}
		s := &Service{Store: st, Pack: p, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }}
		claimed, err := s.Claim(ctx, order.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("owner"), SessionID: "parents-session", ClientToken: "parents-token", Lease: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		return ctx, s, st, claimed
	}

	t.Run("verify", func(t *testing.T) {
		ctx, s, st, order := fixture(t, core.StageVerify)
		if _, err := s.Get(ctx, order.ID, order.SessionID); err != nil {
			t.Fatal(err)
		}
		same, err := s.RefreshContext(ctx, order.ID, order.SessionID, "")
		if err != nil || same.ComparisonStatus != "unchanged" || len(same.AuthorityDivergence) != 0 {
			t.Fatalf("refresh with equal parents=%+v err=%v", same, err)
		}
		moveScopeRequirement(t, ctx, st, "req-3", "req-5")
		moved, err := s.RefreshContext(ctx, order.ID, order.SessionID, "")
		want := []core.ContextAuthorityDivergence{
			{Kind: "requirement", DocumentID: "req-1", PinnedVersion: 1, LiveVersion: 0},
			{Kind: "requirement", DocumentID: "req-2", PinnedVersion: 1, LiveVersion: 0},
			{Kind: "requirement", DocumentID: "req-3", PinnedVersion: 1, LiveVersion: 2},
			{Kind: "requirement", DocumentID: "req-5", PinnedVersion: 0, LiveVersion: 1},
		}
		if err != nil || moved.ComparisonStatus != core.ContextAuthorityDiverged || !reflect.DeepEqual(moved.AuthorityDivergence, want) {
			t.Fatalf("refresh after a move=%+v err=%v, want %+v", moved, err, want)
		}
		stored, err := st.GetWorkOrder(ctx, order.ID)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]int{}
		for _, requirement := range stored.ServedRequirementSnapshot {
			got[requirement.ID] = requirement.Version
		}
		if !reflect.DeepEqual(got, map[string]int{"req-1": 1, "req-2": 1, "req-3": 1}) {
			t.Fatalf("the refresh changed the fixed requirements: %v", got)
		}
	})

	t.Run("implement", func(t *testing.T) {
		ctx, s, st, order := fixture(t, core.StageImplement)
		first, err := s.Get(ctx, order.ID, order.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		same, err := s.RefreshContext(ctx, order.ID, order.SessionID, first.ContextFreshness.SelectionRevision)
		if err != nil || same.AuthorityReferenceChanged {
			t.Fatalf("refresh with equal parents=%+v err=%v", same, err)
		}
		// Only the root gets a new version, so the served child stays equal.
		moveScopeRequirement(t, ctx, st, "req-1", "req-5")
		moved, err := s.RefreshContext(ctx, order.ID, order.SessionID, first.ContextFreshness.SelectionRevision)
		if err != nil || !moved.AuthorityReferenceChanged {
			t.Fatalf("refresh after a parent changed=%+v err=%v", moved, err)
		}
	})
}
