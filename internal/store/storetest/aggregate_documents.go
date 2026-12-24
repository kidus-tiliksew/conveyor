package storetest

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func runDecisions(t *testing.T, x Fixture) {
	t.Run("decision citations", func(t *testing.T) { runDecisionCitations(t, x) })
	st, ctx := x.Backend, x.Context
	if x.WorkspaceEvents == nil {
		t.Fatal("factory must provide WorkspaceEvents for decision sweep conformance")
	}
	first, err := st.ProposeDecision(ctx, core.Decision{Statement: "Use mechanism one.", Context: "Fixture decision.", AlternativesRejected: "No decision.", Origin: core.DecisionOriginOperator})
	requireOK(t, err)
	_, err = st.ConfirmDecision(ctx, first.ID)
	requireOK(t, err)
	req, version, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-sweep", Title: "Sweep"}, core.RequirementVersion{Content: "# " + first.ID + " governs this requirement.", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Keep citations current."}}, Origin: core.RequirementOriginOperator})
	requireOK(t, err)
	_, _, err = st.ConfirmRequirementVersion(ctx, req.ID, version.Version)
	requireOK(t, err)
	second, err := st.ProposeDecision(ctx, core.Decision{Statement: "Use mechanism two.", Context: "Replace prior mechanism.", AlternativesRejected: "Two conflicting choices.", Origin: core.DecisionOriginOperator, Supersedes: first.ID})
	requireOK(t, err)
	second, err = st.ConfirmDecision(ctx, second.ID)
	requireOK(t, err)
	if len(second.Sweep.Entries) != 1 || second.Sweep.Clean {
		t.Fatal("supersession did not open citation sweep")
	}
	requireSweepTransitions(t, x, second.ID, req.ID, sweepCounts{opened: 1})
	prior, err := st.GetDecision(ctx, first.ID)
	requireOK(t, err)
	if prior.Status != core.DecisionSuperseded || prior.SupersededBy != second.ID {
		t.Fatal("prior decision was not superseded")
	}
	version.Content = "# The current choice governs this requirement."
	version.RequirementID = req.ID
	version, err = st.ProposeRequirementVersion(ctx, version)
	requireOK(t, err)
	_, _, err = st.ConfirmRequirementVersion(ctx, req.ID, version.Version)
	requireOK(t, err)
	second, err = st.GetDecision(ctx, second.ID)
	requireOK(t, err)
	if !second.Sweep.Clean || second.Sweep.Entries[0].Status != core.DecisionSweepAutoCleared {
		t.Fatal("removed citation did not clear sweep")
	}
	requireSweepTransitions(t, x, second.ID, req.ID, sweepCounts{opened: 1, autoCleared: 1})
	version.Content = "# " + first.ID + " is cited again."
	version, err = st.ProposeRequirementVersion(ctx, version)
	requireOK(t, err)
	_, _, err = st.ConfirmRequirementVersion(ctx, req.ID, version.Version)
	requireOK(t, err)
	requireSweepTransitions(t, x, second.ID, req.ID, sweepCounts{opened: 1, reopened: 1, autoCleared: 1})
	// A recompute that finds the row already open appends nothing.
	version.Content = "# " + first.ID + " remains cited."
	version, err = st.ProposeRequirementVersion(ctx, version)
	requireOK(t, err)
	_, _, err = st.ConfirmRequirementVersion(ctx, req.ID, version.Version)
	requireOK(t, err)
	requireSweepTransitions(t, x, second.ID, req.ID, sweepCounts{opened: 1, reopened: 1, autoCleared: 1})
	entry, err := st.DismissDecisionSupersessionSweep(ctx, second.ID, core.DecisionSweepTierRequirement, req.ID)
	requireOK(t, err)
	if entry.Status != core.DecisionSweepDismissed {
		t.Fatal("sweep dismissal missing")
	}
	// A dismissed row neither clears nor reopens on later revisions.
	for _, content := range []string{"# The current choice governs this requirement.", "# " + first.ID + " is cited once more."} {
		version.Content = content
		version, err = st.ProposeRequirementVersion(ctx, version)
		requireOK(t, err)
		_, _, err = st.ConfirmRequirementVersion(ctx, req.ID, version.Version)
		requireOK(t, err)
		requireSweepTransitions(t, x, second.ID, req.ID, sweepCounts{opened: 1, reopened: 1, autoCleared: 1, dismissed: 1})
	}
	current, err := st.GetDecision(ctx, second.ID)
	requireOK(t, err)
	if len(current.Sweep.Entries) != 1 || current.Sweep.Entries[0].Status != core.DecisionSweepDismissed {
		t.Fatalf("dismissed sweep row changed: %+v", current.Sweep.Entries)
	}

	// System Design and reference-document revisions follow the same
	// transitions: first insert opens, clearing auto-clears, and a returning
	// citation reopens (component-document-corpus).
	design, designVersion, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-sweep", Title: "Sweep design", Category: "Component design"}, core.SystemDesignVersion{Content: designContent("cites " + first.ID), Origin: core.SystemDesignOriginOperator})
	requireOK(t, err)
	_, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, designVersion.Version)
	requireOK(t, err)
	requireSweepTransitions(t, x, second.ID, design.ID, sweepCounts{opened: 1})
	for i, content := range []string{designContent("cites nothing"), designContent("cites " + first.ID + " again")} {
		designVersion, err = st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: design.ID, Content: content, Origin: core.SystemDesignOriginOperator})
		requireOK(t, err)
		_, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, designVersion.Version)
		requireOK(t, err)
		requireSweepTransitions(t, x, second.ID, design.ID, sweepCounts{opened: 1, autoCleared: 1, reopened: i})
	}
	reference, _, err := st.CreateReferenceDocument(ctx, core.ReferenceDocument{ID: "ref-sweep", Name: "Sweep reference"}, core.ReferenceDocumentVersion{Filename: "sweep.md", ContentType: "text/markdown", Content: "# Notes\n\n" + first.ID + " applies."})
	requireOK(t, err)
	requireSweepTransitions(t, x, second.ID, reference.ID, sweepCounts{opened: 1})
	for i, content := range []string{"# Notes\n\nNothing superseded.", "# Notes\n\n" + first.ID + " applies again."} {
		_, err = st.SupersedeReferenceDocument(ctx, reference.ID, core.ReferenceDocumentVersion{Filename: "sweep.md", ContentType: "text/markdown", Content: content})
		requireOK(t, err)
		requireSweepTransitions(t, x, second.ID, reference.ID, sweepCounts{opened: 1, autoCleared: 1, reopened: i})
	}
	if _, err := st.DismissDecisionSupersessionSweep(ctx, first.ID, core.DecisionSweepTierRequirement, req.ID); err == nil {
		t.Fatal("unrelated sweep dismissal succeeded")
	}
	draft, err := st.ProposeDecision(ctx, core.Decision{Statement: "Discard this proposal.", Context: "Fixture.", AlternativesRejected: "Keep it.", Origin: core.DecisionOriginOperator})
	requireOK(t, err)
	dismissed, err := st.DismissDecision(ctx, draft.ID)
	requireOK(t, err)
	if dismissed.Status != core.DecisionDismissed {
		t.Fatal("decision was not dismissed")
	}
	decisions, err := st.ListDecisions(ctx)
	requireOK(t, err)
	if len(decisions) != 3 {
		t.Fatal("decision history was lost")
	}

	// The archive cases run in workspaces of their own on this database.
	t.Run("ArchiveFlags", func(t *testing.T) { runArchiveFlags(t, x) })
	t.Run("ProposalFlags", func(t *testing.T) { runProposalFlags(t, x) })
	t.Run("RepeatFlags", func(t *testing.T) { runRepeatFlags(t, x) })
	t.Run("RepairArchives", func(t *testing.T) { runRepairArchives(t, x) })
}

// runDecisionCitations proves that ListDecisionCitations derives citations
// from each live document's current confirmed version with the whole-token
// rule, keeps only the workspace's own decisions in any state, and orders the
// items by decision number, tier, and title on every backend
// (component-document-corpus, Decision citations;
// req-document-operating-surfaces AC-8.5).
func runDecisionCitations(t *testing.T, x Fixture) {
	st := x.Backend
	suffix := core.NewTaskID()[:6]
	bind := func(name string) context.Context {
		workspace := x.Workspace + "-" + name + "-" + suffix
		ctx := store.WithWorkspace(x.Context, workspace)
		_, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: x.Config.Repos})
		requireOK(t, err)
		return ctx
	}
	ctx, foreign := bind("citations"), bind("citations-foreign")
	decide := func(ctx context.Context, id, supersedes string, confirm bool) {
		t.Helper()
		_, err := st.ProposeDecision(ctx, core.Decision{ID: id, Statement: "Fixture " + id + ".", Context: "Citation fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator, Supersedes: supersedes})
		requireOK(t, err)
		if confirm {
			_, err = st.ConfirmDecision(ctx, id)
			requireOK(t, err)
		}
	}
	requirement := func(ctx context.Context, id, title, body string, confirm bool) {
		t.Helper()
		_, version, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Title: title}, core.RequirementVersion{Content: "# " + title + "\n\n" + body, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Cite decisions."}}, Origin: core.RequirementOriginOperator})
		requireOK(t, err)
		if confirm {
			_, _, err = st.ConfirmRequirementVersion(ctx, id, version.Version)
			requireOK(t, err)
		}
	}
	// requirementSlug names a title and a slug that differ, so two documents
	// can share a title without colliding where the fixture proves the
	// document-ID tie-break.
	requirementSlug := func(ctx context.Context, id, slug, title, body string, confirm bool) {
		t.Helper()
		_, version, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Title: title, Slug: slug}, core.RequirementVersion{Content: "# " + title + "\n\n" + body, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Cite decisions."}}, Origin: core.RequirementOriginOperator})
		requireOK(t, err)
		if confirm {
			_, _, err = st.ConfirmRequirementVersion(ctx, id, version.Version)
			requireOK(t, err)
		}
	}
	designText := func(title, body string) string {
		return "# " + title + "\n\n" + body + "\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/store/**\n```"
	}
	design := func(ctx context.Context, id, title, body string) {
		t.Helper()
		_, version, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: id, Title: title, Category: "Component design"}, core.SystemDesignVersion{Content: designText(title, body), Origin: core.SystemDesignOriginOperator})
		requireOK(t, err)
		_, _, err = st.ConfirmSystemDesignVersion(ctx, id, version.Version)
		requireOK(t, err)
	}
	read := func(ctx context.Context) []core.DecisionCitation {
		t.Helper()
		items, err := st.ListDecisionCitations(ctx)
		requireOK(t, err)
		if items == nil {
			t.Fatal("ListDecisionCitations returned nil, want a non-nil list")
		}
		return items
	}

	if items := read(ctx); len(items) != 0 {
		t.Fatalf("empty workspace citations = %+v", items)
	}
	// DEC-4 and DEC-40 coexist, so a substring match would cross them. DEC-7
	// is superseded by DEC-8, DEC-9 is dismissed, and DEC-40 stays proposed:
	// a decision of any state is citable. DEC-5 exists only in the foreign
	// workspace.
	decide(ctx, "DEC-4", "", true)
	decide(ctx, "DEC-40", "", false)
	decide(ctx, "DEC-7", "", true)
	decide(ctx, "DEC-8", "DEC-7", true)
	decide(ctx, "DEC-9", "", false)
	_, err := st.DismissDecision(ctx, "DEC-9")
	requireOK(t, err)
	decide(foreign, "DEC-5", "", true)
	decide(foreign, "DEC-4", "", true)

	requirement(ctx, "req-cite-four", "Alpha", "Follows DEC-4 and the superseded DEC-7.", true)
	requirement(ctx, "req-cite-forty", "Beta", "Follows DEC-40, the dismissed DEC-9, DEC-5 of another workspace, and the unknown DEC-99; DEC-400x and xDEC-4 are not tokens.", true)
	requirement(ctx, "req-pending-only", "Pending", "Follows DEC-4 before any confirmation.", false)
	design(ctx, "design-cite", "Gamma", "Follows DEC-4 and DEC-40.")
	design(ctx, "design-archived", "Archived", "Follows DEC-4.")
	requireOK(t, st.ArchiveSystemDesign(ctx, "design-archived", "operator", nil))
	_, _, err = st.CreateReferenceDocument(ctx, core.ReferenceDocument{ID: "ref-cite", Name: "Citing reference"}, core.ReferenceDocumentVersion{Filename: "cite.md", ContentType: "text/markdown", Content: "# Notes\n\nFollows DEC-4."})
	requireOK(t, err)
	// A pending version that adds a token changes nothing until confirmed.
	_, err = st.ProposeRequirementVersion(ctx, core.RequirementVersion{RequirementID: "req-cite-four", Content: "# Alpha\n\nFollows DEC-4, DEC-7, and DEC-40.", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Cite decisions."}}, Origin: core.RequirementOriginOperator})
	requireOK(t, err)
	requirement(foreign, "req-cite-four", "Alpha", "Follows DEC-4 and DEC-5.", true)

	req, sd := core.DecisionSweepTierRequirement, core.DecisionSweepTierSystemDesign
	want := []core.DecisionCitation{
		{DecisionID: "DEC-4", Tier: req, DocumentID: "req-cite-four", Title: "Alpha", Version: 1},
		{DecisionID: "DEC-4", Tier: sd, DocumentID: "design-cite", Title: "Gamma", Version: 1},
		{DecisionID: "DEC-7", Tier: req, DocumentID: "req-cite-four", Title: "Alpha", Version: 1},
		{DecisionID: "DEC-9", Tier: req, DocumentID: "req-cite-forty", Title: "Beta", Version: 1},
		{DecisionID: "DEC-40", Tier: req, DocumentID: "req-cite-forty", Title: "Beta", Version: 1},
		{DecisionID: "DEC-40", Tier: sd, DocumentID: "design-cite", Title: "Gamma", Version: 1},
	}
	if got := read(ctx); !reflect.DeepEqual(got, want) {
		t.Fatalf("citations = %+v\nwant %+v", got, want)
	}

	// A confirmed revision that drops a token clears that citation on the next
	// read and reports the new current version.
	version, err := st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: "design-cite", Content: designText("Gamma", "Follows DEC-4 only."), Origin: core.SystemDesignOriginOperator})
	requireOK(t, err)
	_, _, err = st.ConfirmSystemDesignVersion(ctx, "design-cite", version.Version)
	requireOK(t, err)
	want = []core.DecisionCitation{want[0], {DecisionID: "DEC-4", Tier: sd, DocumentID: "design-cite", Title: "Gamma", Version: 2}, want[2], want[3], want[4]}
	if got := read(ctx); !reflect.DeepEqual(got, want) {
		t.Fatalf("citations after revision = %+v\nwant %+v", got, want)
	}

	foreignWant := []core.DecisionCitation{
		{DecisionID: "DEC-4", Tier: req, DocumentID: "req-cite-four", Title: "Alpha", Version: 1},
		{DecisionID: "DEC-5", Tier: req, DocumentID: "req-cite-four", Title: "Alpha", Version: 1},
	}
	if got := read(foreign); !reflect.DeepEqual(got, foreignWant) {
		t.Fatalf("foreign citations = %+v\nwant %+v", got, foreignWant)
	}

	// Token boundaries: only a whole, case-exact ASCII token counts.
	// Parentheses, punctuation, slashes, tabs, newlines, and non-ASCII
	// characters separate tokens; an underscore, letter, or digit does not; a
	// non-breaking hyphen is not the ID's hyphen; and repeated tokens make
	// one citation.
	decide(ctx, "DEC-10", "", true)
	requirement(ctx, "req-cite-tokens", "Tokens", "Cites (DEC-4), DEC-4, DEC-4/DEC-4, DEC-4\tDEC-4, _DEC-40_, DEC-4_DEC-9, DEC-4DEC-9, DEC-40x, xDEC-4, DEC 4, dec-4, and DEC\u20114.", true)
	design(ctx, "design-cite-tokens", "Token design", "Cites DEC-4é, éDEC-10, and DEC-10.")
	citationsOf := func(documents ...string) []core.DecisionCitation {
		t.Helper()
		wanted := map[string]bool{}
		for _, document := range documents {
			wanted[document] = true
		}
		items := []core.DecisionCitation{}
		for _, citation := range read(ctx) {
			if wanted[citation.DocumentID] {
				items = append(items, citation)
			}
		}
		return items
	}
	tokenWant := []core.DecisionCitation{
		{DecisionID: "DEC-4", Tier: req, DocumentID: "req-cite-tokens", Title: "Tokens", Version: 1},
		{DecisionID: "DEC-4", Tier: sd, DocumentID: "design-cite-tokens", Title: "Token design", Version: 1},
		{DecisionID: "DEC-10", Tier: sd, DocumentID: "design-cite-tokens", Title: "Token design", Version: 1},
	}
	if got := citationsOf("req-cite-tokens", "design-cite-tokens"); !reflect.DeepEqual(got, tokenWant) {
		t.Fatalf("token citations = %+v\nwant %+v", got, tokenWant)
	}
	// Ordering compares titles and then document IDs in byte order, so a
	// database collation cannot change which citation comes first. Explicit
	// slugs keep the case documents apart from the earlier "Alpha"/"Beta"
	// titles whose derived slugs they would otherwise repeat.
	requirement(ctx, "req-cite-archived", "Archived", "Cites DEC-10.", true)
	requireOK(t, st.ArchiveRequirement(ctx, "req-cite-archived", "operator", nil))
	requirementSlug(ctx, "Zed", "case-zed", "Zed", "Cites DEC-10.", true)
	requirementSlug(ctx, "alpha", "case-alpha", "alpha", "Cites DEC-10.", true)
	requirementSlug(ctx, "beta", "case-beta", "Beta", "Cites DEC-10.", true)
	requirementSlug(ctx, "same-Zed", "same-zed", "Same", "Cites DEC-10.", true)
	requirementSlug(ctx, "same-alpha", "same-alpha", "Same", "Cites DEC-10.", true)
	orderWant := []core.DecisionCitation{
		{DecisionID: "DEC-10", Tier: req, DocumentID: "beta", Title: "Beta", Version: 1},
		{DecisionID: "DEC-10", Tier: req, DocumentID: "same-Zed", Title: "Same", Version: 1},
		{DecisionID: "DEC-10", Tier: req, DocumentID: "same-alpha", Title: "Same", Version: 1},
		{DecisionID: "DEC-10", Tier: req, DocumentID: "Zed", Title: "Zed", Version: 1},
		{DecisionID: "DEC-10", Tier: req, DocumentID: "alpha", Title: "alpha", Version: 1},
	}
	if got := citationsOf("req-cite-archived", "Zed", "alpha", "beta", "same-Zed", "same-alpha"); !reflect.DeepEqual(got, orderWant) {
		t.Fatalf("ordered citations = %+v\nwant %+v", got, orderWant)
	}
}

type sweepCounts struct{ opened, reopened, autoCleared, dismissed int }

// requireSweepTransitions counts one sweep row's transition events by kind.
// A historical ledger may record a reopen as _opened; new transitions use
// _reopened, so the counts pin both kinds exactly.
func requireSweepTransitions(t *testing.T, x Fixture, decisionID, documentID string, want sweepCounts) {
	t.Helper()
	events, err := x.WorkspaceEvents(x.Context, "decision.supersession_sweep_")
	requireOK(t, err)
	var got sweepCounts
	for _, event := range events {
		var entry core.DecisionSupersessionSweepEntry
		if json.Unmarshal(event.Payload, &entry) != nil || entry.DecisionID != decisionID || entry.DocumentID != documentID {
			continue
		}
		switch event.Kind {
		case "decision.supersession_sweep_opened":
			got.opened++
		case "decision.supersession_sweep_reopened":
			got.reopened++
		case "decision.supersession_sweep_auto_cleared":
			got.autoCleared++
		case "decision.supersession_sweep_dismissed":
			got.dismissed++
		default:
			t.Fatalf("unknown sweep event kind %q", event.Kind)
		}
	}
	if got != want {
		t.Fatalf("sweep %s/%s transitions=%+v want %+v", decisionID, documentID, got, want)
	}
}

// archiveTestStore is what each store's test binary adds for the archive cases.
type archiveTestStore interface {
	// WorkspaceEventsForTest returns the bound workspace's events without a
	// task whose kind starts with kindPrefix.
	WorkspaceEventsForTest(ctx context.Context, kindPrefix string) ([]core.Event, error)
	// SelectArchiveRepairForTest runs the start-up repair's first read and
	// returns its write step, so a case can restore a document in between.
	SelectArchiveRepairForTest(ctx context.Context) (func(context.Context) error, error)
}

const (
	archiveReq    = core.DecisionSweepTierRequirement
	archiveDesign = core.DecisionSweepTierSystemDesign
)

// archiveWorld is one workspace of the archive cases. It remembers every
// decision, document and drift it created, so record reads all of them back.
type archiveWorld struct {
	st        store.Store
	monitor   monitor.Store
	test      archiveTestStore
	base      context.Context
	workspace string

	decisions []string
	documents []archiveDoc
	drifts    []monitor.Drift
	// foreign is another workspace that no step of this one may change.
	foreign *archiveWorld
}

type archiveDoc struct{ tier, id string }

func newArchiveWorld(t *testing.T, st store.Store, base context.Context, name string) *archiveWorld {
	t.Helper()
	bootstrap, ok := st.(interface {
		BootstrapWorkspaceConfig(context.Context, *config.Config) (bool, error)
	})
	if !ok {
		t.Fatal("store cannot bootstrap a workspace for the archive cases")
	}
	reader, ok := st.(archiveTestStore)
	if !ok {
		t.Fatal("the store's test binary must provide WorkspaceEventsForTest and SelectArchiveRepairForTest")
	}
	drifts, ok := st.(monitor.Store)
	if !ok {
		t.Fatal("store does not implement monitor.Store")
	}
	workspace := "archive-" + name + "-" + core.NewTaskID()
	w := &archiveWorld{st: st, monitor: drifts, test: reader, workspace: workspace, base: store.WithWorkspace(base, workspace)}
	_, err := bootstrap.BootstrapWorkspaceConfig(w.as("setup"), &config.Config{Workspace: workspace, Repos: requirementConformanceRepos})
	requireOK(t, err)
	return w
}

// as binds a named person, so an event shows whose act wrote it.
func (w *archiveWorld) as(person string) context.Context {
	return store.WithActor(w.base, store.Actor{ID: person, Role: core.ActorHuman})
}

// startup binds the actor that the daemon's start-up repair runs as.
func (w *archiveWorld) startup() context.Context {
	return store.WithActor(w.base, store.SystemActor("startup-check"))
}

// nobody binds an empty actor, which every store refuses to write for.
func (w *archiveWorld) nobody() context.Context {
	return store.WithActor(w.base, store.Actor{})
}

func (w *archiveWorld) propose(t *testing.T, supersedes string) string {
	t.Helper()
	decision, err := w.st.ProposeDecision(w.as("setup"), core.Decision{Statement: "Archive fixture.", Context: "Fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator, Supersedes: supersedes})
	requireOK(t, err)
	w.decisions = append(w.decisions, decision.ID)
	return decision.ID
}

func (w *archiveWorld) confirmDecision(t *testing.T, person, id string) {
	t.Helper()
	_, err := w.st.ConfirmDecision(w.as(person), id)
	requireOK(t, err)
}

// decide confirms a new decision that replaces supersedes when it is set.
func (w *archiveWorld) decide(t *testing.T, person, supersedes string) string {
	t.Helper()
	id := w.propose(t, supersedes)
	w.confirmDecision(t, person, id)
	return id
}

func archiveContent(tier string, cites []string) string {
	content := "# Archive fixture\n\nFollows " + strings.Join(append([]string{"no other rule"}, cites...), ", ") + "."
	if tier == archiveDesign {
		content += "\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/store/**\n```"
	}
	return content
}

// document creates a document whose first proposal cites the given decisions.
func (w *archiveWorld) document(t *testing.T, tier, id string, confirm bool, cites ...string) archiveDoc {
	t.Helper()
	ctx, content, err := w.as("setup"), archiveContent(tier, cites), error(nil)
	if tier == archiveReq {
		_, _, err = w.st.CreateRequirement(ctx, core.Requirement{ID: id, Title: id}, core.RequirementVersion{Content: content, Statements: archiveStatements, Origin: core.RequirementOriginOperator})
	} else {
		_, _, err = w.st.CreateSystemDesign(ctx, core.SystemDesign{ID: id, Title: id, Category: "Component design"}, core.SystemDesignVersion{Content: content, Origin: core.SystemDesignOriginOperator})
	}
	requireOK(t, err)
	doc := archiveDoc{tier, id}
	w.documents = append(w.documents, doc)
	if confirm {
		w.confirmVersion(t, doc, 1)
	}
	return doc
}

var archiveStatements = []core.RequirementStatement{{ID: "REQ-1", Statement: "Archive intent safely."}}

func (w *archiveWorld) revise(t *testing.T, doc archiveDoc, confirm bool, cites ...string) {
	t.Helper()
	ctx, content, version := w.as("setup"), archiveContent(doc.tier, cites), 0
	if doc.tier == archiveReq {
		proposed, err := w.st.ProposeRequirementVersion(ctx, core.RequirementVersion{RequirementID: doc.id, Content: content, Statements: archiveStatements, Origin: core.RequirementOriginOperator})
		requireOK(t, err)
		version = proposed.Version
	} else {
		proposed, err := w.st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: doc.id, Content: content, Origin: core.SystemDesignOriginOperator})
		requireOK(t, err)
		version = proposed.Version
	}
	if confirm {
		w.confirmVersion(t, doc, version)
	}
}

func (w *archiveWorld) confirmVersion(t *testing.T, doc archiveDoc, version int) {
	t.Helper()
	var err error
	if doc.tier == archiveReq {
		_, _, err = w.st.ConfirmRequirementVersion(w.as("setup"), doc.id, version)
	} else {
		_, _, err = w.st.ConfirmSystemDesignVersion(w.as("setup"), doc.id, version)
	}
	requireOK(t, err)
}

func (w *archiveWorld) archive(ctx context.Context, doc archiveDoc, replacements ...string) error {
	person := store.ActorFromContext(ctx).ID
	if doc.tier == archiveReq {
		return w.st.ArchiveRequirement(ctx, doc.id, person, replacements)
	}
	return w.st.ArchiveSystemDesign(ctx, doc.id, person, replacements)
}

func (w *archiveWorld) restore(ctx context.Context, doc archiveDoc) error {
	person := store.ActorFromContext(ctx).ID
	if doc.tier == archiveReq {
		return w.st.RestoreRequirement(ctx, doc.id, person)
	}
	return w.st.RestoreSystemDesign(ctx, doc.id, person)
}

func (w *archiveWorld) dismiss(ctx context.Context, doc archiveDoc, version int) error {
	var err error
	if doc.tier == archiveReq {
		_, _, err = w.st.DismissRequirementVersion(ctx, doc.id, version)
	} else {
		_, _, err = w.st.DismissSystemDesignVersion(ctx, doc.id, version)
	}
	return err
}

// drift records one open drift on a task of its own. Both IDs can be empty.
func (w *archiveWorld) drift(t *testing.T, name string, kind monitor.SignalKind, requirementID, designID string) monitor.Drift {
	t.Helper()
	ctx := w.as("setup")
	task := createDriftTask(t, w.st, ctx, w.workspace, name)
	seed := monitor.Drift{
		ID: name, WorkspaceID: w.workspace, Repository: "conveyor", Kind: kind, SourceURL: "https://example.test/" + name,
		RequirementID: requirementID, SystemDesignID: designID, TaskID: task.ID, DetectedAt: time.Now().UTC().Truncate(time.Microsecond),
	}
	if designID != "" {
		seed.SystemDesignVersion, seed.MatchingPaths = 1, []string{"internal/store/store.go"}
	}
	if recorded, fresh, err := w.monitor.RecordDrift(ctx, seed); err != nil || !fresh || recorded.RequirementID != requirementID || recorded.SystemDesignID != designID {
		t.Fatalf("record drift %s=%+v fresh=%t err=%v", name, recorded, fresh, err)
	}
	w.drifts = append(w.drifts, seed)
	return seed
}

// archiveRecord is everything the archive cases can observe in one workspace.
type archiveRecord struct {
	rows   map[string]string // each row's name and its whole stored record
	flags  map[string]core.DecisionSupersessionSweepEntry
	drifts map[string]monitor.Drift
	events []core.Event // the workspace and task ledgers in ID order
}

func archiveFlagKey(decision string, doc archiveDoc) string {
	return "flag " + decision + " " + doc.tier + " " + doc.id
}

func (w *archiveWorld) record(t *testing.T) archiveRecord {
	t.Helper()
	ctx := w.as("reader")
	r := archiveRecord{rows: map[string]string{}, flags: map[string]core.DecisionSupersessionSweepEntry{}, drifts: map[string]monitor.Drift{}}
	keep := func(name string, value any) {
		encoded, err := json.Marshal(value)
		requireOK(t, err)
		r.rows[name] = string(encoded)
	}
	for _, id := range w.decisions {
		decision, err := w.st.GetDecision(ctx, id)
		requireOK(t, err)
		for _, entry := range decision.Sweep.Entries {
			key := archiveFlagKey(id, archiveDoc{entry.DocumentTier, entry.DocumentID})
			r.flags[key] = entry
			keep(key, entry)
		}
		decision.Sweep = core.DecisionSupersessionSweep{}
		keep("decision "+id, decision)
	}
	for _, doc := range w.documents {
		if doc.tier == archiveReq {
			requirement, err := w.st.GetRequirement(ctx, doc.id)
			requireOK(t, err)
			versions, err := w.st.ListRequirementVersions(ctx, doc.id)
			requireOK(t, err)
			keep("document "+doc.id, requirement)
			keep("versions "+doc.id, versions)
			continue
		}
		design, err := w.st.GetSystemDesign(ctx, doc.id)
		requireOK(t, err)
		versions, err := w.st.ListSystemDesignVersions(ctx, doc.id)
		requireOK(t, err)
		keep("document "+doc.id, design)
		keep("versions "+doc.id, versions)
	}

	// The stored drift, the open list, the monitor page and the design counts
	// must agree about which drift is open.
	open := map[string]bool{}
	unresolved, err := w.monitor.ListUnresolvedDrift(ctx)
	requireOK(t, err)
	for _, drift := range unresolved {
		open[drift.ID] = true
	}
	status, err := w.monitor.MonitorStatus(ctx, true, time.Now().UTC())
	requireOK(t, err)
	if status.DriftCount != len(open) {
		t.Fatalf("monitor counts %d open drift, the open list holds %d", status.DriftCount, len(open))
	}
	counts, err := w.st.ListActiveSystemDesignDriftCounts(ctx)
	requireOK(t, err)
	wantCounts := map[string]int{}
	tasks := map[string]bool{}
	for _, seed := range w.drifts {
		// RecordDrift on an existing identity reports the stored record.
		stored, fresh, err := w.monitor.RecordDrift(ctx, seed)
		if err != nil || fresh {
			t.Fatalf("read drift %s fresh=%t err=%v", seed.ID, fresh, err)
		}
		if stored.ResolvedAt.IsZero() != open[seed.ID] || stored.ResolvedAt.IsZero() != (stored.Outcome == "") {
			t.Fatalf("drift %s=%+v, in the open list=%t", seed.ID, stored, open[seed.ID])
		}
		if open[seed.ID] && stored.SystemDesignID != "" {
			wantCounts[stored.SystemDesignID]++
		}
		r.drifts[seed.ID] = stored
		keep("drift "+seed.ID, stored)
		tasks[seed.TaskID] = true
	}
	for _, doc := range w.documents {
		if doc.tier == archiveDesign && counts[doc.id] != wantCounts[doc.id] {
			t.Fatalf("design %s counts %d open drift, want %d", doc.id, counts[doc.id], wantCounts[doc.id])
		}
	}

	r.events, err = w.test.WorkspaceEventsForTest(ctx, "")
	requireOK(t, err)
	for task := range tasks {
		events, err := w.st.ListEvents(ctx, task)
		requireOK(t, err)
		for _, event := range events {
			event.TaskID = task
			r.events = append(r.events, event)
		}
	}
	slices.SortFunc(r.events, func(a, b core.Event) int { return cmp.Compare(a.ID, b.ID) })
	return r
}

// archiveEvent is one event a step must write. A value of anyArchiveTime
// matches any time.
type archiveEvent struct {
	task, kind, actor string
	payload           any
}

const anyArchiveTime = "any time"

func archiveJSON(t *testing.T, value any) any {
	t.Helper()
	encoded, ok := value.(json.RawMessage)
	if !ok {
		var err error
		encoded, err = json.Marshal(value)
		requireOK(t, err)
	}
	var decoded any
	requireOK(t, json.Unmarshal(encoded, &decoded))
	return decoded
}

// sameArchiveJSON compares decoded JSON: the same keys, times to the microsecond
// that every store keeps, and an absent list equal to an empty one.
func sameArchiveJSON(got, want any) bool {
	switch want := want.(type) {
	case map[string]any:
		got, ok := got.(map[string]any)
		if !ok || len(got) != len(want) {
			return false
		}
		for key, value := range want {
			if held, ok := got[key]; !ok || !sameArchiveJSON(held, value) {
				return false
			}
		}
		return true
	case string:
		text, ok := got.(string)
		if !ok {
			return false
		}
		at, err := time.Parse(time.RFC3339Nano, text)
		if want == anyArchiveTime {
			return err == nil && !at.IsZero()
		}
		if wantAt, wantErr := time.Parse(time.RFC3339Nano, want); err == nil && wantErr == nil {
			return sameInstant(at, wantAt)
		}
		return text == want
	case []any:
		if len(want) == 0 {
			list, ok := got.([]any)
			return got == nil || ok && len(list) == 0
		}
	}
	return reflect.DeepEqual(got, want)
}

// newArchiveEvents returns what the ledgers gained between two records, in ID
// order, and fails when an earlier event is missing or changed.
func newArchiveEvents(t *testing.T, label string, before, after archiveRecord) []core.Event {
	t.Helper()
	known := map[int64]string{}
	for _, event := range before.events {
		known[event.ID] = event.Kind + string(event.Payload)
	}
	var gained []core.Event
	for _, event := range after.events {
		held, ok := known[event.ID]
		if !ok {
			gained = append(gained, event)
			continue
		}
		if held != event.Kind+string(event.Payload) {
			t.Fatalf("%s: recorded event %d changed", label, event.ID)
		}
		delete(known, event.ID)
	}
	if len(known) != 0 {
		t.Fatalf("%s: %d recorded events are gone", label, len(known))
	}
	return gained
}

// step runs one act and proves its whole effect. want checks the rows the act
// must change and names the events it must write. Every other row, in this
// workspace and the foreign one, stays as it was, and no other event appears.
func (w *archiveWorld) step(t *testing.T, label string, act func(), changed []string, want func(after archiveRecord) []archiveEvent) archiveRecord {
	t.Helper()
	var foreignBefore archiveRecord
	if w.foreign != nil {
		foreignBefore = w.foreign.record(t)
	}
	before := w.record(t)
	act()
	after := w.record(t)
	var wanted []archiveEvent
	if want != nil {
		wanted = want(after)
	}
	requireArchiveRows(t, label, before, after, changed)
	gained := newArchiveEvents(t, label, before, after)
	left := slices.Clone(gained)
	for _, event := range wanted {
		payload := archiveJSON(t, event.payload)
		at := slices.IndexFunc(left, func(got core.Event) bool {
			return got.TaskID == event.task && got.Kind == event.kind && got.ActorID == event.actor && sameArchiveJSON(archiveJSON(t, got.Payload), payload)
		})
		if at < 0 {
			t.Fatalf("%s: missing event %s task=%q actor=%s payload=%v\ngained %s", label, event.kind, event.task, event.actor, payload, describeArchiveEvents(gained))
		}
		left = slices.Delete(left, at, at+1)
	}
	if len(left) != 0 {
		t.Fatalf("%s: %d events beyond the %d wanted: %s", label, len(left), len(wanted), describeArchiveEvents(left))
	}
	if w.foreign != nil {
		foreignAfter := w.foreign.record(t)
		requireArchiveRows(t, label+" in the other workspace", foreignBefore, foreignAfter, nil)
		for _, event := range newArchiveEvents(t, label, foreignBefore, foreignAfter) {
			// A flag event names no workspace, and the in-memory ledger is one
			// list, so only the unchanged flag rows speak for flags.
			if !strings.HasPrefix(event.Kind, "decision.supersession_sweep_") {
				t.Fatalf("%s: event in the other workspace: %s", label, describeArchiveEvents([]core.Event{event}))
			}
		}
	}
	return after
}

// quiet proves that an act changes nothing and writes nothing.
func (w *archiveWorld) quiet(t *testing.T, label string, act func()) {
	t.Helper()
	w.step(t, label, act, nil, nil)
}

func requireArchiveRows(t *testing.T, label string, before, after archiveRecord, changed []string) {
	t.Helper()
	names := maps.Clone(before.rows)
	maps.Copy(names, after.rows)
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if same := before.rows[name] == after.rows[name]; same == slices.Contains(changed, name) {
			t.Fatalf("%s: row %q changed=%t, want %t\nbefore %s\n after %s", label, name, !same, same, before.rows[name], after.rows[name])
		}
	}
	for _, name := range changed {
		if _, ok := names[name]; !ok {
			t.Fatalf("%s: row %q does not exist", label, name)
		}
	}
}

func describeArchiveEvents(events []core.Event) string {
	var out strings.Builder
	for _, event := range events {
		fmt.Fprintf(&out, "\n  %d %s task=%q actor=%s %s", event.ID, event.Kind, event.TaskID, event.ActorID, event.Payload)
	}
	return out.String()
}

// flagged checks one flag's resulting row and returns its event, which carries
// the whole entry.
func (w *archiveWorld) flagged(t *testing.T, after archiveRecord, transition, actor, decision, superseded string, doc archiveDoc) archiveEvent {
	t.Helper()
	entry, ok := after.flags[archiveFlagKey(decision, doc)]
	if !ok {
		t.Fatalf("flag of %s on %s is absent, want %s", decision, doc.id, transition)
	}
	if entry.SupersededDecisionID != superseded {
		t.Fatalf("flag of %s on %s=%+v, want superseded %s", decision, doc.id, entry, superseded)
	}
	if transition == "auto_cleared" {
		if entry.Status != core.DecisionSweepAutoCleared || entry.ResolvedBy != actor || entry.ResolvedAt.IsZero() || entry.DetectedBy == actor {
			t.Fatalf("flag of %s on %s=%+v, want cleared by %s with its detector kept", decision, doc.id, entry, actor)
		}
	} else if entry.Status != core.DecisionSweepOpen || entry.DetectedBy != actor || entry.DetectedAt.IsZero() || entry.ResolvedBy != "" || !entry.ResolvedAt.IsZero() {
		t.Fatalf("flag of %s on %s=%+v, want open and found by %s", decision, doc.id, entry, actor)
	}
	return archiveEvent{kind: "decision.supersession_sweep_" + transition, actor: actor, payload: entry}
}

// closed checks one drift that the archive of doc closed and returns its
// events: one on its task under the archived document's own key, and one for
// the design the drift names, always under that design's ID.
func (w *archiveWorld) closed(t *testing.T, after archiveRecord, actor string, seed monitor.Drift, doc archiveDoc) []archiveEvent {
	t.Helper()
	drift := after.drifts[seed.ID]
	if drift.Outcome != "document_archived" || drift.ResolvedAt.IsZero() {
		t.Fatalf("drift %s is still open after the archive of %s: %+v", seed.ID, doc.id, drift)
	}
	key := "requirement_id"
	if doc.tier == archiveDesign {
		key = "document_id"
	}
	events := []archiveEvent{{task: drift.TaskID, kind: "monitor.drift_reconciled", actor: actor, payload: map[string]any{
		"drift_id": drift.ID, "outcome": "document_archived", "resolved_at": drift.ResolvedAt, key: doc.id,
	}}}
	if drift.SystemDesignID != "" {
		events = append(events, archiveEvent{kind: "system_design.drift_resolved", actor: actor, payload: map[string]any{
			"workspace_id": w.workspace, "document_id": drift.SystemDesignID, "drift_id": drift.ID, "outcome": "document_archived", "resolved_at": drift.ResolvedAt,
		}})
	}
	return events
}

// audited returns the document event of an archive or a restore.
func (w *archiveWorld) audited(act, actor string, doc archiveDoc, version int) archiveEvent {
	key := "document_id"
	if doc.tier == archiveReq {
		key = "requirement_id"
	}
	return archiveEvent{kind: doc.tier + "." + act, actor: actor, payload: map[string]any{
		"workspace_id": w.workspace, key: doc.id, "version": version, "actor": actor, "at": anyArchiveTime, "superseded_by": []string{},
	}}
}

// dismissed returns the two document events of a dismissal archive.
func (w *archiveWorld) dismissed(actor string, doc archiveDoc, version int) []archiveEvent {
	archived := w.audited("archived", actor, doc, 0)
	payload := archived.payload.(map[string]any)
	payload["reason"] = core.ArchiveReasonOnlyProposalDismissed
	key := "document_id"
	if doc.tier == archiveReq {
		key = "requirement_id"
	}
	return []archiveEvent{{kind: doc.tier + ".version_dismissed", actor: actor, payload: map[string]any{
		"workspace_id": w.workspace, key: doc.id, "version": version, "dismissed_by": actor,
	}}, archived}
}

func requireArchiveError[T error](t *testing.T, label string, err error) {
	t.Helper()
	var want T
	if !errors.As(err, &want) {
		t.Fatalf("%s error=%v, want %T", label, err, want)
	}
}

// eachArchiveTier runs a case for a requirement and for a design.
func eachArchiveTier(t *testing.T, x Fixture, name string, run func(t *testing.T, w *archiveWorld, tier string)) {
	for _, tier := range []string{archiveReq, archiveDesign} {
		t.Run(tier, func(t *testing.T) { run(t, newArchiveWorld(t, x.Backend, x.Context, name), tier) })
	}
}

// raceArchive starts every act at once and returns their errors in order.
func raceArchive(acts ...func() error) []error {
	errs, start := make([]error, len(acts)), make(chan struct{})
	var wg sync.WaitGroup
	for i, act := range acts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs[i] = act()
		}()
	}
	close(start)
	wg.Wait()
	return errs
}

// runArchiveFlags proves that a person's archive clears only the open flags of
// the document, and that a restore checks its confirmed text against every
// confirmed replacing decision, including one confirmed during the archive.
func runArchiveFlags(t *testing.T, x Fixture) {
	eachArchiveTier(t, x, "flags", func(t *testing.T, w *archiveWorld, tier string) {
		old := make([]string, 8)
		for i := range old {
			old[i] = w.decide(t, "setup", "")
		}
		// The foreign workspace holds the same decision and document IDs.
		w.foreign = newArchiveWorld(t, x.Backend, x.Context, "flags-foreign")
		for range old {
			w.foreign.decide(t, "setup", "")
		}
		w.foreign.document(t, tier, "flagged", true, w.foreign.decisions...)
		w.foreign.decide(t, "detector", w.foreign.decisions[0])

		doc := w.document(t, tier, "flagged", true, old[:7]...)
		// The twin cites the same decisions and stays live, so each flag that
		// the archived document does not get is seen to open here.
		twin := w.document(t, tier, "twin", true, old[:7]...)
		open := w.decide(t, "detector", old[0])
		dismissed := w.decide(t, "detector", old[1])
		removed := w.decide(t, "detector", old[2])
		second := w.decide(t, "detector", old[3])
		_, err := w.st.DismissDecisionSupersessionSweep(w.as("setup"), dismissed, tier, doc.id)
		requireOK(t, err)
		w.revise(t, doc, true, old[0], old[1], old[3], old[4], old[5], old[6])
		// The pending revision drops an open citation and brings back the
		// removed one. Only confirmed text may decide.
		w.revise(t, doc, false, old[1], old[2])
		seeded := w.record(t)
		for decision, want := range map[string]core.DecisionSupersessionSweepStatus{open: core.DecisionSweepOpen, second: core.DecisionSweepOpen, dismissed: core.DecisionSweepDismissed, removed: core.DecisionSweepAutoCleared} {
			if got := seeded.flags[archiveFlagKey(decision, doc)]; got.Status != want {
				t.Fatalf("seeded flag of %s=%+v, want %s", decision, got, want)
			}
		}

		flags := []string{archiveFlagKey(open, doc), archiveFlagKey(second, doc)}
		archived := append([]string{"document " + doc.id}, flags...)
		w.step(t, "archive", func() { requireOK(t, w.archive(w.as("archiver"), doc)) }, archived, func(after archiveRecord) []archiveEvent {
			return []archiveEvent{
				w.flagged(t, after, "auto_cleared", "archiver", open, old[0], doc),
				w.flagged(t, after, "auto_cleared", "archiver", second, old[3], doc),
				w.audited("archived", "archiver", doc, 2),
			}
		})
		w.quiet(t, "quiet repeat archive", func() { requireOK(t, w.archive(w.as("second archiver"), doc)) })

		// Decisions confirmed during the archive reach the twin alone. The
		// first of them is itself replaced before the restore.
		during := w.propose(t, old[4])
		w.step(t, "decision during the archive", func() { w.confirmDecision(t, "decider", during) },
			[]string{"decision " + during, "decision " + old[4], archiveFlagKey(during, twin)}, func(after archiveRecord) []archiveEvent {
				return []archiveEvent{
					{kind: "decision.confirmed", actor: "decider", payload: map[string]any{"workspace_id": w.workspace, "decision_id": during, "confirmed_by": "decider", "supersedes": old[4]}},
					w.flagged(t, after, "opened", "decider", during, old[4], twin),
				}
			})
		w.decide(t, "decider", during)
		late := w.decide(t, "decider", old[5])

		restored := append([]string{archiveFlagKey(during, doc), archiveFlagKey(late, doc)}, archived...)
		w.step(t, "restore", func() { requireOK(t, w.restore(w.as("restorer"), doc)) }, restored, func(after archiveRecord) []archiveEvent {
			return []archiveEvent{
				w.audited("restored", "restorer", doc, 2),
				w.flagged(t, after, "reopened", "restorer", open, old[0], doc),
				w.flagged(t, after, "reopened", "restorer", second, old[3], doc),
				w.flagged(t, after, "opened", "restorer", during, old[4], doc),
				w.flagged(t, after, "opened", "restorer", late, old[5], doc),
			}
		})
		w.quiet(t, "quiet repeat restore", func() { requireOK(t, w.restore(w.as("restorer"), doc)) })

		// A decision confirmed after the restore finds the document itself.
		next := w.decide(t, "decider", old[6])
		if entry := w.record(t).flags[archiveFlagKey(next, doc)]; entry.Status != core.DecisionSweepOpen || entry.DetectedBy != "decider" {
			t.Fatalf("flag after the restore=%+v, want open and found by the decision", entry)
		}

		// A refused archive and an act without a person change nothing.
		w.quiet(t, "archive refused for its replacement", func() {
			requireArchiveError[*store.SupersededByInvalidError](t, "unknown replacement", w.archive(w.as("archiver"), doc, "no-such-document"))
		})
		w.quiet(t, "archive without an actor", func() {
			if err := w.archive(w.nobody(), doc); err == nil {
				t.Fatal("an archive without an actor succeeded")
			}
		})
	})

	t.Run("beside a confirmation", func(t *testing.T) { runArchiveConfirmationRace(t, x) })
}

// runArchiveConfirmationRace confirms a replacing decision beside an archive
// and beside a restore.
func runArchiveConfirmationRace(t *testing.T, x Fixture) {
	// Each round uses fresh rows. Whichever act commits first, no open flag
	// stays on an archived document, and a restored one is flagged once.
	eachArchiveTier(t, x, "flag-race", func(t *testing.T, w *archiveWorld, tier string) {
		for round := range 4 {
			old := w.decide(t, "setup", "")
			doc := w.document(t, tier, fmt.Sprintf("raced-%d", round), true, old)
			twin := w.document(t, tier, fmt.Sprintf("raced-twin-%d", round), true, old)
			replacement := w.propose(t, old)
			restoring := round%2 == 1
			act := func() error { return w.archive(w.as("archiver"), doc) }
			if restoring {
				requireOK(t, w.archive(w.as("archiver"), doc))
				act = func() error { return w.restore(w.as("restorer"), doc) }
			}
			before := w.record(t)
			for _, err := range raceArchive(act, func() error { _, err := w.st.ConfirmDecision(w.as("decider"), replacement); return err }) {
				requireOK(t, err)
			}
			after := w.record(t)
			if entry := after.flags[archiveFlagKey(replacement, twin)]; entry.Status != core.DecisionSweepOpen {
				t.Fatalf("round %d: the live twin's flag=%+v, want open", round, entry)
			}
			opened, cleared := 0, 0
			for _, event := range newArchiveEvents(t, "race", before, after) {
				var entry core.DecisionSupersessionSweepEntry
				if strings.HasPrefix(event.Kind, "decision.supersession_sweep_") && json.Unmarshal(event.Payload, &entry) == nil && entry.DocumentID == doc.id {
					switch event.Kind {
					case "decision.supersession_sweep_opened":
						opened++
					case "decision.supersession_sweep_auto_cleared":
						cleared++
					default:
						t.Fatalf("round %d: unexpected %s", round, event.Kind)
					}
				}
			}
			entry, exists := after.flags[archiveFlagKey(replacement, doc)]
			if restoring {
				if entry.Status != core.DecisionSweepOpen || opened != 1 || cleared != 0 {
					t.Fatalf("round %d: restored flag=%+v opened=%d cleared=%d, want one open flag", round, entry, opened, cleared)
				}
			} else if exists && entry.Status != core.DecisionSweepAutoCleared || opened != cleared || exists != (opened == 1) {
				t.Fatalf("round %d: archived flag=%+v exists=%t opened=%d cleared=%d, want none open", round, entry, exists, opened, cleared)
			}
		}
	})
}

// runProposalFlags proves that a document with no confirmed version never gets
// a flag: its text is a proposal, not authority.
func runProposalFlags(t *testing.T, x Fixture) {
	eachArchiveTier(t, x, "proposal", func(t *testing.T, w *archiveWorld, tier string) {
		old := w.decide(t, "setup", "")
		doc := w.document(t, tier, "only-proposed", false, old)
		paused := w.document(t, tier, "paused", false, old)
		twin := w.document(t, tier, "twin", true, old)
		replacement := w.decide(t, "detector", old)
		if flags := w.record(t).flags; len(flags) != 1 || flags[archiveFlagKey(replacement, twin)].Status != core.DecisionSweepOpen {
			t.Fatalf("seeded flags=%+v, want only the live twin's", flags)
		}
		requirementID, designID := doc.id, ""
		if tier == archiveDesign {
			requirementID, designID = "", doc.id
		}
		drift := w.drift(t, "names-the-proposal", monitor.DirectPush, requirementID, designID)

		w.step(t, "dismissal archive", func() { requireOK(t, w.dismiss(w.as("dismisser"), doc, 1)) },
			[]string{"document " + doc.id, "versions " + doc.id, "drift " + drift.ID}, func(after archiveRecord) []archiveEvent {
				if entry, ok := after.flags[archiveFlagKey(replacement, doc)]; ok {
					t.Fatalf("the dismissed proposal got a flag: %+v", entry)
				}
				return append(w.dismissed("dismisser", doc, 1), w.closed(t, after, "dismisser", drift, doc)...)
			})
		w.quiet(t, "refused restore", func() {
			requireArchiveError[*store.DocumentRestoreConflict](t, "restore of a dismissal archive", w.restore(w.as("restorer"), doc))
		})

		// A person can archive and restore a document that only has a proposal.
		w.step(t, "archive of a proposal", func() { requireOK(t, w.archive(w.as("archiver"), paused)) }, []string{"document " + paused.id}, func(archiveRecord) []archiveEvent {
			return []archiveEvent{w.audited("archived", "archiver", paused, 0)}
		})
		w.step(t, "restore of a proposal", func() { requireOK(t, w.restore(w.as("restorer"), paused)) }, []string{"document " + paused.id}, func(after archiveRecord) []archiveEvent {
			if entry, ok := after.flags[archiveFlagKey(replacement, paused)]; ok {
				t.Fatalf("a restored proposal got a flag: %+v", entry)
			}
			return []archiveEvent{w.audited("restored", "restorer", paused, 0)}
		})
	})
}

func requireSeedStoredArchive(t *testing.T, x Fixture) func(*testing.T, context.Context, string, string) {
	t.Helper()
	if x.SeedStoredArchive == nil {
		t.Fatal("conformance fixture must provide SeedStoredArchive for the archive repair cases")
	}
	return x.SeedStoredArchive
}

// runRepeatFlags proves that a repeat archive clears the flags that an earlier
// release left open, and that a step that fails leaves no part of its work.
func runRepeatFlags(t *testing.T, x Fixture) {
	seed := requireSeedStoredArchive(t, x)
	eachArchiveTier(t, x, "repeat", func(t *testing.T, w *archiveWorld, tier string) {
		first, second := w.decide(t, "setup", ""), w.decide(t, "setup", "")
		doc := w.document(t, tier, "legacy", true, first, second)
		w.document(t, tier, "twin", true, first, second)
		open, other := w.decide(t, "detector", first), w.decide(t, "detector", second)
		seed(t, w.as("setup"), tier, doc.id)
		before := w.record(t)
		for _, decision := range []string{open, other} {
			if entry := before.flags[archiveFlagKey(decision, doc)]; entry.Status != core.DecisionSweepOpen {
				t.Fatalf("seeded flag of %s=%+v, want open", decision, entry)
			}
		}
		// The flag rows change before their events, and an event without an
		// actor is refused, so the refusal must undo the rows as well.
		w.quiet(t, "repeat archive without an actor", func() {
			if err := w.archive(w.nobody(), doc); err == nil {
				t.Fatal("a repeat archive without an actor succeeded")
			}
		})
		w.step(t, "repeat archive", func() { requireOK(t, w.archive(w.as("archiver"), doc)) },
			[]string{archiveFlagKey(open, doc), archiveFlagKey(other, doc)}, func(after archiveRecord) []archiveEvent {
				return []archiveEvent{
					w.flagged(t, after, "auto_cleared", "archiver", open, first, doc),
					w.flagged(t, after, "auto_cleared", "archiver", other, second, doc),
				}
			})
		w.quiet(t, "second repeat archive", func() { requireOK(t, w.archive(w.as("archiver"), doc)) })
	})
}

// legacyArchive is a document that an earlier release archived with one open
// flag and its drift left open, beside a live twin in the same state.
type legacyArchive struct {
	doc, twin        archiveDoc
	old, replacement string
	drifts           []monitor.Drift
}

// legacy seeds one such document. A requirement gets repository drift that
// names it alone and drift that also names a design. A design gets one drift.
func (w *archiveWorld) legacy(t *testing.T, x Fixture, tier, name string) legacyArchive {
	t.Helper()
	l := legacyArchive{old: w.decide(t, "setup", "")}
	l.doc = w.document(t, tier, name, true, l.old)
	l.twin = w.document(t, tier, name+"-twin", true, l.old)
	l.replacement = w.decide(t, "detector", l.old)
	if tier == archiveReq {
		design := w.document(t, archiveDesign, name+"-design", true)
		l.drifts = []monitor.Drift{
			w.drift(t, name+"-repository", monitor.DirectPush, l.doc.id, ""),
			w.drift(t, name+"-linked", monitor.LineagedMerge, l.doc.id, design.id),
		}
		w.drift(t, name+"-twin-drift", monitor.DirectPush, l.twin.id, "")
	} else {
		l.drifts = []monitor.Drift{w.drift(t, name+"-only", monitor.Revert, "", l.doc.id)}
		w.drift(t, name+"-twin-drift", monitor.Revert, "", l.twin.id)
	}
	requireSeedStoredArchive(t, x)(t, w.as("setup"), tier, l.doc.id)
	before := w.record(t)
	if entry := before.flags[archiveFlagKey(l.replacement, l.doc)]; entry.Status != core.DecisionSweepOpen {
		t.Fatalf("seeded flag=%+v, want open", entry)
	}
	for _, drift := range l.drifts {
		if !before.drifts[drift.ID].ResolvedAt.IsZero() {
			t.Fatalf("seeded drift=%+v, want open", before.drifts[drift.ID])
		}
	}
	return l
}

func (l legacyArchive) rows() []string {
	names := []string{archiveFlagKey(l.replacement, l.doc)}
	for _, drift := range l.drifts {
		names = append(names, "drift "+drift.ID)
	}
	return names
}

func (l legacyArchive) repaired(t *testing.T, w *archiveWorld, after archiveRecord) []archiveEvent {
	t.Helper()
	events := []archiveEvent{w.flagged(t, after, "auto_cleared", "startup-check", l.replacement, l.old, l.doc)}
	for _, drift := range l.drifts {
		events = append(events, w.closed(t, after, "startup-check", drift, l.doc)...)
	}
	return events
}

// runRepairArchives proves the start-up repair of documents that were archived
// without the archive effects, and its order against a person's restore.
func runRepairArchives(t *testing.T, x Fixture) {
	world := func(t *testing.T, name string) *archiveWorld {
		return newArchiveWorld(t, x.Backend, x.Context, name)
	}
	repair := func(t *testing.T, w *archiveWorld) func() {
		return func() { t.Helper(); requireOK(t, w.st.CloseArchivedSystemDesignDrift(w.startup())) }
	}
	for _, tier := range []string{archiveReq, archiveDesign} {
		t.Run("one "+tier, func(t *testing.T) {
			w := world(t, "repair")
			w.foreign = world(t, "repair-foreign")
			w.foreign.legacy(t, x, tier, "legacy")
			l := w.legacy(t, x, tier, "legacy")
			w.quiet(t, "repair without an actor", func() {
				if err := w.st.CloseArchivedSystemDesignDrift(w.nobody()); err == nil {
					t.Fatal("a repair without an actor succeeded")
				}
			})
			w.step(t, "first repair", repair(t, w), l.rows(), func(after archiveRecord) []archiveEvent { return l.repaired(t, w, after) })
			w.quiet(t, "second repair", repair(t, w))
			// The other workspace was archived the same way, so its own repair
			// shows that it had work which the first repair left alone.
			foreign := w.foreign
			foreignRows := []string{}
			for name := range foreign.record(t).rows {
				if strings.HasPrefix(name, "flag ") && strings.HasSuffix(name, " legacy") || strings.HasPrefix(name, "drift legacy") && name != "drift legacy-twin-drift" {
					foreignRows = append(foreignRows, name)
				}
			}
			before := foreign.record(t)
			repair(t, foreign)()
			requireArchiveRows(t, "repair of the other workspace", before, foreign.record(t), foreignRows)
		})
	}

	t.Run("drift on both", func(t *testing.T) {
		w := world(t, "repair-shared")
		requirement := w.document(t, archiveReq, "shared-requirement", true)
		design := w.document(t, archiveDesign, "shared-design", true)
		shared := w.drift(t, "shared", monitor.ExternalPRMerge, requirement.id, design.id)
		only := w.drift(t, "design-only", monitor.LineagedMerge, "", design.id)
		neither := w.drift(t, "neither", monitor.DirectPush, "", "")
		seed := requireSeedStoredArchive(t, x)
		seed(t, w.as("setup"), archiveReq, requirement.id)
		seed(t, w.as("setup"), archiveDesign, design.id)
		if drifts := w.record(t).drifts; !drifts[shared.ID].ResolvedAt.IsZero() || !drifts[only.ID].ResolvedAt.IsZero() || !drifts[neither.ID].ResolvedAt.IsZero() {
			t.Fatalf("seeded drift=%+v, want all open", drifts)
		}
		w.step(t, "first repair", repair(t, w), []string{"drift " + shared.ID, "drift " + only.ID}, func(after archiveRecord) []archiveEvent {
			return append(w.closed(t, after, "startup-check", shared, requirement), w.closed(t, after, "startup-check", only, design)...)
		})
		w.quiet(t, "second repair", repair(t, w))
	})

	t.Run("two first repairs", func(t *testing.T) {
		w := world(t, "repair-race")
		requirement, design := w.legacy(t, x, archiveReq, "legacy-r"), w.legacy(t, x, archiveDesign, "legacy-d")
		one := func() error { return w.st.CloseArchivedSystemDesignDrift(w.startup()) }
		w.step(t, "two repairs at once", func() {
			for _, err := range raceArchive(one, one) {
				requireOK(t, err)
			}
		}, append(requirement.rows(), design.rows()...), func(after archiveRecord) []archiveEvent {
			return append(requirement.repaired(t, w, after), design.repaired(t, w, after)...)
		})
	})

	// The in-memory store has no lock that another transaction can hold.
	if x.Backend.IsDurable() {
		t.Run("held document row", func(t *testing.T) { runRepairBehindHeldRow(t, x) })
	}

	for _, tier := range []string{archiveReq, archiveDesign} {
		t.Run("order against a restore of one "+tier, func(t *testing.T) {
			w := world(t, "repair-restore")
			// Repair first: the flag clears and the drift closes. The restore
			// finds the citation again and leaves the drift closed.
			first := w.legacy(t, x, tier, "repaired-first")
			w.step(t, "repair before the restore", repair(t, w), first.rows(), func(after archiveRecord) []archiveEvent { return first.repaired(t, w, after) })
			flag := archiveFlagKey(first.replacement, first.doc)
			w.step(t, "restore after the repair", func() { requireOK(t, w.restore(w.as("restorer"), first.doc)) }, []string{"document " + first.doc.id, flag}, func(after archiveRecord) []archiveEvent {
				return []archiveEvent{w.audited("restored", "restorer", first.doc, 1), w.flagged(t, after, "reopened", "restorer", first.replacement, first.old, first.doc)}
			})
			w.quiet(t, "repair after both", repair(t, w))

			// Restore first: the document is live, so its open flag and drift
			// are current again and the repair leaves them alone.
			second := w.legacy(t, x, tier, "restored-first")
			w.step(t, "restore before the repair", func() { requireOK(t, w.restore(w.as("restorer"), second.doc)) }, []string{"document " + second.doc.id}, func(archiveRecord) []archiveEvent {
				return []archiveEvent{w.audited("restored", "restorer", second.doc, 1)}
			})
			w.quiet(t, "repair of a restored document", repair(t, w))

			// Restore between the repair's list and its writes: the repair must
			// check again. The other document of the same list is repaired, so
			// the write step is seen to run.
			restored, kept := w.legacy(t, x, tier, "restored-between"), w.legacy(t, x, tier, "still-archived")
			write, err := w.test.SelectArchiveRepairForTest(w.startup())
			requireOK(t, err)
			w.step(t, "restore between the list and the writes", func() { requireOK(t, w.restore(w.as("restorer"), restored.doc)) }, []string{"document " + restored.doc.id}, func(archiveRecord) []archiveEvent {
				return []archiveEvent{w.audited("restored", "restorer", restored.doc, 1)}
			})
			w.step(t, "writes from the old list", func() { requireOK(t, write(w.startup())) }, kept.rows(), func(after archiveRecord) []archiveEvent { return kept.repaired(t, w, after) })

			// At once: the result is one of the two orders above, never a mix.
			for round := range 3 {
				raced := w.legacy(t, x, tier, fmt.Sprintf("raced-%d", round))
				before := w.record(t)
				for _, err := range raceArchive(
					func() error { return w.st.CloseArchivedSystemDesignDrift(w.startup()) },
					func() error { return w.restore(w.as("restorer"), raced.doc) },
				) {
					requireOK(t, err)
				}
				after := w.record(t)
				kinds := map[string]int{}
				for _, event := range newArchiveEvents(t, "race", before, after) {
					kinds[event.Kind]++
				}
				want := map[string]int{tier + ".restored": 1}
				repairedFirst := !after.drifts[raced.drifts[0].ID].ResolvedAt.IsZero()
				if repairedFirst {
					want["decision.supersession_sweep_auto_cleared"], want["decision.supersession_sweep_reopened"] = 1, 1
					want["monitor.drift_reconciled"], want["system_design.drift_resolved"] = len(raced.drifts), 1
				}
				for _, drift := range raced.drifts {
					if after.drifts[drift.ID].ResolvedAt.IsZero() == repairedFirst {
						t.Fatalf("round %d: drift %s closed=%t, want %t", round, drift.ID, !repairedFirst, repairedFirst)
					}
				}
				if entry := after.flags[archiveFlagKey(raced.replacement, raced.doc)]; entry.Status != core.DecisionSweepOpen || !reflect.DeepEqual(kinds, want) {
					t.Fatalf("round %d: flag=%+v events=%v, want an open flag and %v", round, entry, kinds, want)
				}
			}
		})
	}
}

// archiveLockStore is what a durable store's test binary adds for the held row
// case.
type archiveLockStore interface {
	// HoldDocumentRowForTest locks one document's row in a transaction of its
	// own. waiting returns once the database reports that a statement which
	// locks a row of that document's table waits for this transaction, and
	// fails when done yields first. release ends the transaction.
	HoldDocumentRowForTest(t *testing.T, ctx context.Context, tier, documentID string) (waiting func(done <-chan error), release func())
}

// heldRepairLimit is the deadline of the repair that meets a held row. The
// database must report the wait before it passes.
const heldRepairLimit = 3 * time.Second

// runRepairBehindHeldRow proves that the start-up repair stops at its deadline
// when another transaction holds a document's row, that the interrupted repair
// writes nothing, and that the next one does the whole work.
func runRepairBehindHeldRow(t *testing.T, x Fixture) {
	locks, ok := x.Backend.(archiveLockStore)
	if !ok {
		t.Fatal("a durable store's test binary must provide HoldDocumentRowForTest")
	}
	for _, tier := range []string{archiveReq, archiveDesign} {
		t.Run(tier, func(t *testing.T) {
			w := newArchiveWorld(t, x.Backend, x.Context, "repair-held")
			// The repair locks the requirement first, so behind a held design
			// it already holds another document when its time ends.
			requirement, design := w.legacy(t, x, archiveReq, "held-r"), w.legacy(t, x, archiveDesign, "held-d")
			held := requirement.doc
			if tier == archiveDesign {
				held = design.doc
			}
			waiting, release := locks.HoldDocumentRowForTest(t, w.as("setup"), held.tier, held.id)
			w.quiet(t, "repair behind the held row", func() {
				ctx, cancel := context.WithTimeout(w.startup(), heldRepairLimit)
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- w.st.CloseArchivedSystemDesignDrift(ctx) }()
				waiting(done)
				if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("repair behind the held row error=%v, want %v", err, context.DeadlineExceeded)
				}
				// A server can keep the interrupted session in the row's queue
				// after its caller has gone. The release lets that session go
				// on, so the read after it shows that it commits nothing.
				release()
			})
			w.step(t, "repair after the release", func() {
				ctx, cancel := context.WithTimeout(w.startup(), time.Minute)
				defer cancel()
				requireOK(t, w.st.CloseArchivedSystemDesignDrift(ctx))
			}, append(requirement.rows(), design.rows()...), func(after archiveRecord) []archiveEvent {
				return append(requirement.repaired(t, w, after), design.repaired(t, w, after)...)
			})
		})
	}
}
