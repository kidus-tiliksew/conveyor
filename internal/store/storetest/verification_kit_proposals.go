package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

type kitProposalCase struct {
	Fixture
	proposer, approver context.Context
}

func runVerificationKitProposals(t *testing.T, factory Factory) {
	for _, c := range []struct {
		name string
		run  func(*testing.T, kitProposalCase)
	}{
		{"Lifecycle", runKitProposalLifecycle},
		{"Baseline", runKitProposalBaseline},
		{"StaleTargets", runKitProposalStaleTargets},
		{"List", runKitProposalList},
		{"Refusals", runKitProposalRefusals},
		{"WorkspaceIsolation", runKitProposalWorkspaceIsolation},
		{"Races", runKitProposalRaces},
		{"WholeBaseline", runKitProposalWholeBaseline},
		{"MergedChanges", runKitProposalMergedChanges},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := factory.fresh(t, nil)
			SeedKitProposalTargets(t, x.Context, x.Backend)
			c.run(t, kitProposalCase{x, store.WithActor(x.Context, store.Actor{ID: "user:usr-proposer", Role: core.ActorHuman}), store.WithActor(x.Context, store.Actor{ID: "user:usr-approver", Role: core.ActorHuman})})
		})
	}
}

// KitProposalInput is a valid proposal, with text that a lossy column or codec
// would change.
func KitProposalInput() store.VerificationKitProposalInput {
	return store.VerificationKitProposalInput{
		Repository: "app", SourceSHA: strings.Repeat("a", 40), KitID: "checkout", KitDigest: strings.Repeat("1", 64),
		Scenario:       "  A buyer pays \"once\".\r\nCaf\u00e9 \U0001F6D2 <b>&</b> \u2028 '; -- \\n ",
		ExpectedResult: "The shop shows one receipt.",
		Targets: []store.VerificationKitTarget{
			{Pin: verification.Pin{Kind: verification.PinAcceptanceCriterion, DocumentID: "req-checkout", Version: 2, AcceptanceCriterionID: "AC-1.1"}, Title: "Checkout", Statement: "The shop charges a buyer <once>."},
			{Pin: verification.Pin{Kind: verification.PinRequirement, DocumentID: "req-checkout", Version: 2}, Title: "Checkout"},
		},
		Kit: json.RawMessage(`{"id":"checkout","exercises":[ {"argv":["./check.sh","\u003cb\u003e"]} ]}`),
	}
}

func kitRequirementVersion(id, note string, criteria ...string) core.RequirementVersion {
	statement := core.RequirementStatement{ID: "REQ-1", Statement: "A buyer checks out."}
	for _, criterion := range criteria {
		statement.AcceptanceCriteria = append(statement.AcceptanceCriteria, core.AcceptanceCriterion{ID: criterion, Statement: "The shop keeps " + criterion + "."})
	}
	return core.RequirementVersion{RequirementID: id, Content: "# Checkout " + note, Statements: []core.RequirementStatement{statement}, Origin: core.RequirementOriginOperator}
}

// SeedKitProposalTargets confirms the two versions of the requirement that
// KitProposalInput pins.
func SeedKitProposalTargets(t *testing.T, ctx context.Context, backend store.Backend) {
	t.Helper()
	ctx = store.WithActor(ctx, store.SystemActor())
	_, _, err := backend.CreateRequirement(ctx, core.Requirement{ID: "req-checkout", Title: "Checkout"}, kitRequirementVersion("", "one", "AC-1.1"))
	requireOK(t, err)
	_, _, err = backend.ConfirmRequirementVersion(ctx, "req-checkout", 1)
	requireOK(t, err)
	ConfirmKitProposalTarget(t, ctx, backend, "two", "AC-1.1")
}

// ConfirmKitProposalTarget confirms a next version of that requirement, which
// holds exactly the named criteria.
func ConfirmKitProposalTarget(t *testing.T, ctx context.Context, backend store.Backend, note string, criteria ...string) {
	t.Helper()
	ctx = store.WithActor(ctx, store.SystemActor())
	version, err := backend.ProposeRequirementVersion(ctx, kitRequirementVersion("req-checkout", note, criteria...))
	requireOK(t, err)
	_, _, err = backend.ConfirmRequirementVersion(ctx, "req-checkout", version.Version)
	requireOK(t, err)
}

func (w kitProposalCase) propose(t *testing.T, change func(*store.VerificationKitProposalInput)) store.VerificationKitProposal {
	t.Helper()
	in := KitProposalInput()
	if change != nil {
		change(&in)
	}
	p, created, err := w.Backend.CreateVerificationKitProposal(w.proposer, in)
	if err != nil || !created {
		t.Fatalf("propose: created %t, %v", created, err)
	}
	return p
}

func (w kitProposalCase) decide(t *testing.T, p store.VerificationKitProposal, state store.VerificationKitProposalState, reason string) store.VerificationKitProposal {
	t.Helper()
	decided, err := w.Backend.DecideVerificationKitProposal(w.approver, store.VerificationKitDecision{ProposalID: p.ID, KitDigest: p.KitDigest, State: state, Reason: reason})
	requireOK(t, err)
	return decided
}

func (w kitProposalCase) expect(t *testing.T, want store.VerificationKitProposal) {
	t.Helper()
	backends := []store.VerificationKitProposalStore{w.Backend}
	if w.ReopenVerification != nil {
		backends = append(backends, w.ReopenVerification(t))
	}
	for _, from := range backends {
		got, err := from.GetVerificationKitProposal(w.Context, want.ID)
		requireOK(t, err)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("read %+v, want %+v", got, want)
		}
	}
}

func (w kitProposalCase) audits(t *testing.T) []core.Event {
	t.Helper()
	events, err := w.WorkspaceEvents(w.Context, "verification_kit.")
	requireOK(t, err)
	return events
}

// approved reads the baseline for the fixture kit at each digest.
func (w kitProposalCase) approved(t *testing.T, repository string, kits ...store.VerificationKitRef) map[store.VerificationKitRef]store.VerificationKitProposal {
	t.Helper()
	out, err := w.Backend.ApprovedVerificationKits(w.Context, repository, kits)
	requireOK(t, err)
	return out
}

func kitRef(p store.VerificationKitProposal) store.VerificationKitRef {
	return store.VerificationKitRef{KitID: p.KitID, Digest: p.KitDigest}
}

func runKitProposalLifecycle(t *testing.T, w kitProposalCase) {
	in := KitProposalInput()
	first := w.propose(t, nil)
	if first.State != store.VerificationKitPending || first.WorkspaceID != w.Workspace || first.ProposedBy != "user:usr-proposer" || first.DecidedAt != nil || !reflect.DeepEqual(first.VerificationKitProposalInput, in) {
		t.Fatalf("proposed %+v", first)
	}
	w.expect(t, first)
	// A retry changes nothing, whoever sends it.
	again, created, err := w.Backend.CreateVerificationKitProposal(w.approver, in)
	if err != nil || created || !reflect.DeepEqual(again, first) {
		t.Fatalf("retry: created %t %+v, %v", created, again, err)
	}
	approved := w.decide(t, first, store.VerificationKitApproved, "")
	want := first
	want.State, want.DecidedBy, want.DecidedAt = store.VerificationKitApproved, "user:usr-approver", approved.DecidedAt
	if approved.DecidedAt == nil || !reflect.DeepEqual(approved, want) {
		t.Fatalf("approved %+v, want %+v", approved, want)
	}
	w.expect(t, approved)
	if repeat := w.decide(t, first, store.VerificationKitApproved, ""); !reflect.DeepEqual(repeat, approved) {
		t.Fatalf("repeat %+v", repeat)
	}
	other := w.propose(t, func(in *store.VerificationKitProposalInput) { in.Scenario = "Another scenario." })
	rejected := w.decide(t, other, store.VerificationKitRejected, "It proves nothing.")
	if rejected.State != store.VerificationKitRejected || rejected.DecisionReason != "It proves nothing." {
		t.Fatalf("rejected %+v", rejected)
	}
	w.expect(t, rejected)
	// A proposal after its rejection returns the rejection.
	in.Scenario = "Another scenario."
	if again, created, err := w.Backend.CreateVerificationKitProposal(w.proposer, in); err != nil || created || !reflect.DeepEqual(again, rejected) {
		t.Fatalf("proposal after rejection: created %t %+v, %v", created, again, err)
	}

	type audit struct{ kind, actor, proposal string }
	got := []audit{}
	for _, event := range w.audits(t) {
		var payload map[string]string
		requireOK(t, json.Unmarshal(event.Payload, &payload))
		got = append(got, audit{event.Kind, event.ActorID, payload["proposal_id"]})
		delete(payload, "proposal_id")
		if want := map[string]string{"repository": in.Repository, "source_sha": in.SourceSHA, "kit_id": in.KitID, "kit_digest": in.KitDigest}; !reflect.DeepEqual(payload, want) || event.ActorRole != core.ActorHuman {
			t.Fatalf("%s event by %s holds %v", event.Kind, event.ActorRole, payload)
		}
	}
	wantAudits := []audit{
		{store.VerificationKitProposedEvent, "user:usr-proposer", first.ID}, {store.VerificationKitApprovedEvent, "user:usr-approver", first.ID},
		{store.VerificationKitProposedEvent, "user:usr-proposer", other.ID}, {store.VerificationKitRejectedEvent, "user:usr-approver", other.ID},
	}
	order := func(a, b audit) int { return strings.Compare(a.proposal+a.kind, b.proposal+b.kind) }
	slices.SortFunc(got, order)
	slices.SortFunc(wantAudits, order)
	if !reflect.DeepEqual(got, wantAudits) {
		t.Fatalf("audit events %v, want %v", got, wantAudits)
	}
}

// Only an approval of exactly this content is in the baseline.
func runKitProposalBaseline(t *testing.T, w kitProposalCase) {
	digest := func(c string) func(*store.VerificationKitProposalInput) {
		return func(in *store.VerificationKitProposalInput) { in.KitDigest = strings.Repeat(c, 64) }
	}
	first := w.propose(t, nil)
	if got := w.approved(t, "app", kitRef(first)); len(got) != 0 {
		t.Fatalf("a pending proposal is approved: %+v", got)
	}
	first = w.decide(t, first, store.VerificationKitApproved, "")
	changed, rejected := w.propose(t, digest("2")), w.propose(t, digest("3"))
	w.decide(t, rejected, store.VerificationKitRejected, "")
	// The same content under another kit ID, and in another repository.
	renamed := w.propose(t, func(in *store.VerificationKitProposalInput) { in.KitID = "Checkout" })
	elsewhere := w.propose(t, func(in *store.VerificationKitProposalInput) { in.Repository = "elsewhere" })
	summary := func(p store.VerificationKitProposal) store.VerificationKitProposal { p.Kit = nil; return p }
	all := []store.VerificationKitRef{kitRef(first), kitRef(changed), kitRef(rejected), kitRef(renamed), kitRef(first)}
	if got, want := w.approved(t, "app", all...), (map[store.VerificationKitRef]store.VerificationKitProposal{kitRef(first): summary(first)}); !reflect.DeepEqual(got, want) {
		t.Fatalf("baseline %+v, want %+v", got, want)
	}
	if got := w.approved(t, "elsewhere", kitRef(elsewhere)); len(got) != 0 {
		t.Fatalf("an approval crossed repositories: %+v", got)
	}
	if got := w.approved(t, "app"); got == nil || len(got) != 0 {
		t.Fatalf("baseline of no kit: %+v", got)
	}
	// A rejected or pending rival with another scenario takes nothing away. The
	// historical approval stays after a newer kit version is approved.
	rival := w.propose(t, func(in *store.VerificationKitProposalInput) { in.Scenario = "A weaker scenario." })
	w.decide(t, rival, store.VerificationKitRejected, "")
	changed = w.decide(t, changed, store.VerificationKitApproved, "")
	want := map[store.VerificationKitRef]store.VerificationKitProposal{kitRef(first): summary(first), kitRef(changed): summary(changed)}
	if got := w.approved(t, "app", all...); !reflect.DeepEqual(got, want) {
		t.Fatalf("baseline %+v, want %+v", got, want)
	}
	// Two approvals of one digest answer with the later one.
	later := w.propose(t, func(in *store.VerificationKitProposalInput) {
		in.ExpectedResult = "The shop shows one receipt with a date."
	})
	later = w.decide(t, later, store.VerificationKitApproved, "")
	if got := w.approved(t, "app", kitRef(first))[kitRef(first)]; later.DecidedAt.After(*first.DecidedAt) && !reflect.DeepEqual(got, summary(later)) {
		t.Fatalf("latest approval %+v, want %+v", got, later)
	}
}

// An approval needs every pin to resolve when it commits. A rejection and the
// repeat of a stored approval need none.
func runKitProposalStaleTargets(t *testing.T, w kitProposalCase) {
	system := store.WithActor(w.Context, store.SystemActor())
	_, _, err := w.Backend.CreateSystemDesign(system, core.SystemDesign{ID: "design-checkout", Title: "Checkout design", Category: "Architecture"}, core.SystemDesignVersion{Content: "# Checkout\n\n```conveyor:governs\n- repo: app\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator})
	requireOK(t, err)
	target := func(kind, id string, version int, criterion string) store.VerificationKitTarget {
		return store.VerificationKitTarget{Pin: verification.Pin{Kind: kind, DocumentID: id, Version: version, AcceptanceCriterionID: criterion}}
	}
	pinning := func(name string, targets ...store.VerificationKitTarget) store.VerificationKitProposal {
		return w.propose(t, func(in *store.VerificationKitProposalInput) { in.KitID, in.Targets = name, targets })
	}
	criterion := target(verification.PinAcceptanceCriterion, "req-checkout", 2, "AC-1.1")
	design := target(verification.PinSystemDesign, "design-checkout", 1, "")
	refused := func(step string, p store.VerificationKitProposal, stale verification.Pin) {
		t.Helper()
		before := len(w.audits(t))
		var target *store.VerificationKitTargetError
		_, err := w.Backend.DecideVerificationKitProposal(w.approver, store.VerificationKitDecision{ProposalID: p.ID, KitDigest: p.KitDigest, State: store.VerificationKitApproved})
		if !errors.As(err, &target) || target.Pin != stale {
			t.Fatalf("%s: %v, want a refusal of %+v", step, err, stale)
		}
		w.expect(t, p)
		if got := w.approved(t, "app", kitRef(p)); len(got) != 0 || len(w.audits(t)) != before {
			t.Fatalf("%s left baseline %+v and %d audit events, want none and %d", step, got, len(w.audits(t)), before)
		}
	}
	for name, wrong := range map[string]store.VerificationKitTarget{
		"missing requirement": target(verification.PinRequirement, "req-missing", 1, ""), "missing design": target(verification.PinSystemDesign, "design-missing", 1, ""),
		"missing version": target(verification.PinRequirement, "req-checkout", 9, ""), "missing criterion": target(verification.PinAcceptanceCriterion, "req-checkout", 2, "AC-1.9"),
		"unconfirmed design": design,
	} {
		refused(name, pinning(name, criterion, wrong), wrong.Pin)
	}
	_, _, err = w.Backend.ConfirmSystemDesignVersion(system, "design-checkout", 1)
	requireOK(t, err)
	older := target(verification.PinAcceptanceCriterion, "req-checkout", 1, "AC-1.1")
	approved := w.decide(t, pinning("both", design, older, criterion), store.VerificationKitApproved, "")

	waiting, rejected := pinning("waiting", design, criterion), pinning("rejected", criterion)
	ConfirmKitProposalTarget(t, w.Context, w.Backend, "three", "AC-1.2")
	refused("dropped criterion", waiting, criterion.Pin)
	if repeat := w.decide(t, approved, store.VerificationKitApproved, ""); !reflect.DeepEqual(repeat, approved) {
		t.Fatalf("repeat of a stored approval %+v", repeat)
	}
	w.decide(t, rejected, store.VerificationKitRejected, "")
	archived := pinning("archived", design)
	requireOK(t, w.Backend.ArchiveSystemDesign(system, "design-checkout", "user:usr-approver", nil))
	refused("archived design", archived, design.Pin)
}

func runKitProposalList(t *testing.T, w kitProposalCase) {
	empty, err := w.Backend.ListVerificationKitProposals(w.Context, store.VerificationKitProposalQuery{})
	if err != nil || empty.Total != 0 || empty.Items == nil || len(empty.Items) != 0 {
		t.Fatalf("empty list %+v, %v", empty, err)
	}
	want := map[string]store.VerificationKitProposal{}
	for i, repository := range []string{"app", "app", "app", "docs", "docs"} {
		p := w.propose(t, func(in *store.VerificationKitProposalInput) {
			in.Repository, in.KitDigest = repository, strings.Repeat(string(rune('1'+i)), 64)
		})
		if i%2 == 0 {
			p = w.decide(t, p, store.VerificationKitApproved, "Good.")
		}
		p.Kit = nil
		want[p.ID] = p
	}
	list := func(query store.VerificationKitProposalQuery) store.VerificationKitProposalPage {
		t.Helper()
		page, err := w.Backend.ListVerificationKitProposals(w.Context, query)
		requireOK(t, err)
		return page
	}
	page := list(store.VerificationKitProposalQuery{Limit: 1000})
	if page.Total != 5 || len(page.Items) != 5 {
		t.Fatalf("list %+v", page)
	}
	for i, item := range page.Items {
		if !reflect.DeepEqual(item, want[item.ID]) {
			t.Fatalf("item %+v, want %+v", item, want[item.ID])
		}
		if i > 0 && (page.Items[i-1].CreatedAt.Before(item.CreatedAt) || page.Items[i-1].CreatedAt.Equal(item.CreatedAt) && page.Items[i-1].ID >= item.ID) {
			t.Fatalf("items %d and %d are out of order", i-1, i)
		}
	}
	for offset := 0; offset < 6; offset += 2 {
		if part := list(store.VerificationKitProposalQuery{Limit: 2, Offset: offset}); part.Total != 5 || !reflect.DeepEqual(part.Items, page.Items[offset:min(offset+2, 5)]) {
			t.Fatalf("page at %d %+v", offset, part)
		}
	}
	for _, c := range []struct {
		query store.VerificationKitProposalQuery
		total int
	}{
		{store.VerificationKitProposalQuery{State: store.VerificationKitPending}, 2}, {store.VerificationKitProposalQuery{State: store.VerificationKitApproved}, 3},
		{store.VerificationKitProposalQuery{State: store.VerificationKitRejected}, 0}, {store.VerificationKitProposalQuery{Repository: "docs"}, 2},
		{store.VerificationKitProposalQuery{Repository: "app", State: store.VerificationKitPending}, 1}, {store.VerificationKitProposalQuery{Repository: "missing"}, 0},
	} {
		if got := list(c.query); got.Total != c.total || len(got.Items) != c.total {
			t.Errorf("%+v lists %+v, want %d", c.query, got, c.total)
		}
	}
}

func runKitProposalRefusals(t *testing.T, w kitProposalCase) {
	pending := w.propose(t, nil)
	decidedBefore := w.decide(t, w.propose(t, func(in *store.VerificationKitProposalInput) { in.KitID = "decided" }), store.VerificationKitApproved, "Yes.")
	noActor := store.WithActor(w.Context, store.Actor{})
	system := store.WithActor(w.Context, store.SystemActor())
	companion := store.WithActor(w.Context, core.CompanionActor("cmp-kits", "usr-owner", ""))
	for name, change := range map[string]func(*store.VerificationKitProposalInput){
		"no repository":    func(in *store.VerificationKitProposalInput) { in.Repository = "" },
		"no kit":           func(in *store.VerificationKitProposalInput) { in.KitID = " " },
		"long kit":         func(in *store.VerificationKitProposalInput) { in.KitID = strings.Repeat("k", 256) },
		"short commit":     func(in *store.VerificationKitProposalInput) { in.SourceSHA = "abc123" },
		"branch":           func(in *store.VerificationKitProposalInput) { in.SourceSHA = strings.Repeat("z", 40) },
		"uppercase digest": func(in *store.VerificationKitProposalInput) { in.KitDigest = strings.Repeat("A", 64) },
		"blank scenario":   func(in *store.VerificationKitProposalInput) { in.Scenario = " \n" },
		"no result":        func(in *store.VerificationKitProposalInput) { in.ExpectedResult = "" },
		"long scenario": func(in *store.VerificationKitProposalInput) {
			in.Scenario = strings.Repeat("é", store.VerificationKitTextMax+1)
		},
		"NUL in the result": func(in *store.VerificationKitProposalInput) { in.ExpectedResult = "a\x00b" },
		"not UTF-8":         func(in *store.VerificationKitProposalInput) { in.Scenario = "a\xff" },
		"no target":         func(in *store.VerificationKitProposalInput) { in.Targets = nil },
		"no kit entry":      func(in *store.VerificationKitProposalInput) { in.Kit = nil },
	} {
		in := KitProposalInput()
		change(&in)
		if _, _, err := w.Backend.CreateVerificationKitProposal(w.proposer, in); !errors.Is(err, store.ErrVerificationKitProposalInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, c := range map[string]struct {
		ctx      context.Context
		decision store.VerificationKitDecision
		want     error
	}{
		"missing":           {w.approver, store.VerificationKitDecision{ProposalID: "vkp_missing", KitDigest: pending.KitDigest, State: store.VerificationKitApproved}, store.ErrNotFound},
		"other digest":      {w.approver, store.VerificationKitDecision{ProposalID: pending.ID, KitDigest: strings.Repeat("9", 64), State: store.VerificationKitApproved}, store.ErrVerificationKitProposalChanged},
		"back to pending":   {w.approver, store.VerificationKitDecision{ProposalID: pending.ID, KitDigest: pending.KitDigest, State: store.VerificationKitPending}, store.ErrVerificationKitProposalInvalid},
		"no state":          {w.approver, store.VerificationKitDecision{ProposalID: pending.ID, KitDigest: pending.KitDigest}, store.ErrVerificationKitProposalInvalid},
		"long reason":       {w.approver, store.VerificationKitDecision{ProposalID: pending.ID, KitDigest: pending.KitDigest, State: store.VerificationKitRejected, Reason: strings.Repeat("r", store.VerificationKitReasonMax+1)}, store.ErrVerificationKitProposalInvalid},
		"system":            {system, store.VerificationKitDecision{ProposalID: pending.ID, KitDigest: pending.KitDigest, State: store.VerificationKitApproved}, store.ErrVerificationKitProposalActor},
		"Companion":         {companion, store.VerificationKitDecision{ProposalID: pending.ID, KitDigest: pending.KitDigest, State: store.VerificationKitApproved}, store.ErrVerificationKitProposalActor},
		"no actor":          {noActor, store.VerificationKitDecision{ProposalID: pending.ID, KitDigest: pending.KitDigest, State: store.VerificationKitApproved}, nil},
		"opposite decision": {w.approver, store.VerificationKitDecision{ProposalID: decidedBefore.ID, KitDigest: decidedBefore.KitDigest, State: store.VerificationKitRejected, Reason: "Yes."}, store.ErrVerificationKitProposalDecided},
		"other reason":      {w.approver, store.VerificationKitDecision{ProposalID: decidedBefore.ID, KitDigest: decidedBefore.KitDigest, State: store.VerificationKitApproved}, store.ErrVerificationKitProposalDecided},
		"other person":      {w.proposer, store.VerificationKitDecision{ProposalID: decidedBefore.ID, KitDigest: decidedBefore.KitDigest, State: store.VerificationKitApproved, Reason: "Yes."}, store.ErrVerificationKitProposalDecided},
	} {
		if _, err := w.Backend.DecideVerificationKitProposal(c.ctx, c.decision); err == nil || c.want != nil && !errors.Is(err, c.want) {
			t.Errorf("%s decision: %v, want %v", name, err, c.want)
		}
	}
	for name, ctx := range map[string]context.Context{"no actor": noActor, "system": system, "Companion": companion} {
		if _, _, err := w.Backend.CreateVerificationKitProposal(ctx, KitProposalInput()); err == nil {
			t.Errorf("a proposal by %s succeeded", name)
		}
	}
	w.expect(t, pending)
	w.expect(t, decidedBefore)
	if page, err := w.Backend.ListVerificationKitProposals(w.Context, store.VerificationKitProposalQuery{}); err != nil || page.Total != 2 || len(w.audits(t)) != 3 {
		t.Fatalf("refused writes left %+v, %v and %d audit events", page, err, len(w.audits(t)))
	}
}

func runKitProposalWorkspaceIsolation(t *testing.T, w kitProposalCase) {
	pending := w.propose(t, nil)
	approved := w.decide(t, w.propose(t, func(in *store.VerificationKitProposalInput) { in.KitDigest = strings.Repeat("2", 64) }), store.VerificationKitApproved, "")
	other := w.Workspace + "-kits-other"
	foreign := store.WithWorkspace(w.approver, other)
	_, err := w.Backend.BootstrapWorkspaceConfig(foreign, &config.Config{Workspace: other, Repos: []config.Repo{{Name: "app", URL: "https://example.test/app", Base: "main"}}})
	requireOK(t, err)
	if _, err := w.Backend.GetVerificationKitProposal(foreign, pending.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("foreign read: %v", err)
	}
	if _, err := w.Backend.DecideVerificationKitProposal(foreign, store.VerificationKitDecision{ProposalID: pending.ID, KitDigest: pending.KitDigest, State: store.VerificationKitApproved}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("foreign decision: %v", err)
	}
	if page, err := w.Backend.ListVerificationKitProposals(foreign, store.VerificationKitProposalQuery{}); err != nil || page.Total != 0 {
		t.Fatalf("foreign list %+v, %v", page, err)
	}
	if got, err := w.Backend.ApprovedVerificationKits(foreign, "app", []store.VerificationKitRef{kitRef(approved)}); err != nil || len(got) != 0 {
		t.Fatalf("foreign baseline %+v, %v", got, err)
	}
	if _, _, err := w.Backend.CreateVerificationKitProposal(store.WithWorkspace(w.proposer, w.Workspace+"-absent"), KitProposalInput()); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("proposal in a missing workspace: %v", err)
	}
	// The same proposal in the other workspace is its own pending record.
	if p, created, err := w.Backend.CreateVerificationKitProposal(foreign, approved.VerificationKitProposalInput); err != nil || !created || p.State != store.VerificationKitPending {
		t.Fatalf("same proposal elsewhere: %+v created %t, %v", p, created, err)
	}
	w.expect(t, approved)
}

// Identical proposals sent at once store one row. Rival decisions sent at once
// store one of them.
func runKitProposalRaces(t *testing.T, w kitProposalCase) {
	const writers = 6
	together := func(act func(int)) {
		start := make(chan struct{})
		var group sync.WaitGroup
		for i := range writers {
			group.Add(1)
			go func() {
				defer group.Done()
				<-start
				act(i)
			}()
		}
		close(start)
		group.Wait()
	}
	proposals, createds, failures := make([]store.VerificationKitProposal, writers), make([]bool, writers), make([]error, writers)
	together(func(i int) {
		proposals[i], createds[i], failures[i] = w.Backend.CreateVerificationKitProposal(w.proposer, KitProposalInput())
	})
	count := 0
	for i, err := range failures {
		if err != nil || !reflect.DeepEqual(proposals[i], proposals[0]) {
			t.Fatalf("writer %d: %+v, %v", i, proposals[i], err)
		}
		if createds[i] {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("%d writers created the proposal, want 1", count)
	}
	decisions := make([]store.VerificationKitProposal, writers)
	together(func(i int) {
		state := store.VerificationKitApproved
		if i%2 == 1 {
			state = store.VerificationKitRejected
		}
		decisions[i], failures[i] = w.Backend.DecideVerificationKitProposal(w.approver, store.VerificationKitDecision{ProposalID: proposals[0].ID, KitDigest: proposals[0].KitDigest, State: state, Reason: string(rune('a' + i))})
	})
	winner := -1
	for i, err := range failures {
		switch {
		case err == nil && winner >= 0:
			t.Fatalf("decisions %d and %d both succeeded", winner, i)
		case err == nil:
			winner = i
		case !errors.Is(err, store.ErrVerificationKitProposalDecided):
			t.Fatalf("decision %d: %v", i, err)
		}
	}
	if winner < 0 {
		t.Fatal("no decision succeeded")
	}
	w.expect(t, decisions[winner])
	if got := w.approved(t, "app", kitRef(proposals[0])); (len(got) == 1) != (winner%2 == 0) {
		t.Fatalf("baseline %+v after decision %d", got, winner)
	}
	if events := w.audits(t); len(events) != 2 {
		t.Fatalf("%d audit events, want 2", len(events))
	}
}

// The whole baseline has no page limit, and it leaves out every proposal that
// no person approved.
func runKitProposalWholeBaseline(t *testing.T, w kitProposalCase) {
	want := []store.VerificationKitProposal{}
	for i := range store.VerificationKitProposalMaxLimit + 1 {
		p := w.decide(t, w.propose(t, func(in *store.VerificationKitProposalInput) { in.KitDigest = fmt.Sprintf("%064x", i) }), store.VerificationKitApproved, "")
		p.Kit = nil
		want = append(want, p)
	}
	w.propose(t, nil)
	w.decide(t, w.propose(t, func(in *store.VerificationKitProposalInput) { in.KitID = "rejected" }), store.VerificationKitRejected, "")
	w.decide(t, w.propose(t, func(in *store.VerificationKitProposalInput) { in.Repository = "elsewhere" }), store.VerificationKitApproved, "")
	got, err := w.Backend.ApprovedVerificationKitBaseline(w.Context, "app")
	requireOK(t, err)
	if want = store.SortVerificationKitBaseline(want); !reflect.DeepEqual(got, want) {
		t.Fatalf("baseline holds %d approvals, want %d", len(got), len(want))
	}
	if other, err := w.Backend.ApprovedVerificationKitBaseline(store.WithWorkspace(w.Context, w.Workspace+"-other"), "app"); err != nil || len(other) != 0 {
		t.Fatalf("another workspace reads %+v, %v", other, err)
	}
}

// Only a change that a person approved and that merged at the approved head
// carries its protection on.
func runKitProposalMergedChanges(t *testing.T, w kitProposalCase) {
	const head = "kit-change-head"
	run := func(ctx context.Context, repository, approvedHead string, merge bool) string {
		t.Helper()
		x := w.Fixture
		x.Context = w.approver
		task := lifecycleRulesTask(t, x, func(task *core.Task) {
			task.ReviewedHeadSHA, task.MergeApproval, task.PolicyVersion = head, true, 1
		})
		lifecycleRulesPerform(t, x, task.ID, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true})
		change := store.VerificationKitChange{WorkspaceID: w.Workspace, Repository: repository, TaskID: task.ID, PullRequest: 7, BaseSHA: "base", MergeBaseSHA: "branch-point", HeadSHA: approvedHead, ApprovalIDs: []string{"vkp_one"},
			Changes: []verification.KitChange{{KitID: "checkout", Kind: verification.KitItemFile, Name: "pay.sh", Change: verification.KitChangeEdited, Before: "100755 one", After: "100755 two"}}}
		event, err := store.VerificationKitChangeApprovalEvent(w.approver, change, "It is <stricter>.")
		requireOK(t, err)
		requireOK(t, w.Backend.AppendEvent(ctx, event))
		events, err := w.Backend.ListEvents(w.Context, task.ID)
		requireOK(t, err)
		if _, ok := store.VerificationKitChangeApprovalFor(events, change); ok != (ctx == w.approver) {
			t.Fatalf("decision by %s found: %t", store.ActorFromContext(ctx).ID, ok)
		}
		if merge {
			_, err = taskops.New(w.Backend).MergeAtGateWithApproval(w.approver, core.Intervention{TaskID: task.ID, Action: core.InterventionApprove, ReasonCode: "merge-at-gate"}, head,
				core.Event{TaskID: task.ID, Kind: "merge.confirmed", Payload: core.JSONPayload(map[string]any{"head_sha": head})}, nil)
			requireOK(t, err)
		}
		return task.ID
	}
	run(w.approver, "app", head, false)
	run(w.approver, "app", "another-head", true)
	run(w.approver, "elsewhere", head, true)
	run(store.WithActor(w.Context, store.SystemActor()), "app", head, true)
	want := []string{run(w.approver, "app", head, true), run(w.approver, "app", head, true)}
	got, err := w.Backend.MergedVerificationKitChanges(w.Context, "app")
	requireOK(t, err)
	ids := []string{}
	for _, approval := range got {
		ids = append(ids, approval.TaskID)
		if approval.ApprovedBy != "user:usr-approver" || approval.ApprovedAt.IsZero() || approval.Reason != "It is <stricter>." || approval.ChangeDigest != approval.Digest() || approval.Changes[0].After != "100755 two" {
			t.Fatalf("approval %+v", approval)
		}
	}
	if !slices.Equal(ids, want) {
		t.Fatalf("merged changes of %v, want %v", ids, want)
	}
	if other, err := w.Backend.MergedVerificationKitChanges(store.WithWorkspace(w.Context, w.Workspace+"-other"), "app"); err != nil || len(other) != 0 {
		t.Fatalf("another workspace reads %+v, %v", other, err)
	}
}
