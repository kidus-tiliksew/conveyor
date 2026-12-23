package storetest

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// citationWindow seeds one workspace of the paged citation cases and reads it.
type citationWindow struct {
	st  store.Backend
	ctx context.Context
}

func (w citationWindow) decide(t *testing.T, ids ...string) {
	t.Helper()
	for _, id := range ids {
		_, err := w.st.ProposeDecision(w.ctx, core.Decision{ID: id, Statement: "Fixture " + id + ".", Context: "Citation fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator})
		requireOK(t, err)
	}
}

// A document's ID is its slug too, so two documents can share a title.
// Confirmation takes the title from the first heading.
func (w citationWindow) requirementText(title, body string) core.RequirementVersion {
	return core.RequirementVersion{Content: "# " + title + "\n\n" + body, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Cite decisions."}}, Origin: core.RequirementOriginOperator}
}

func (w citationWindow) requirement(t *testing.T, id, title, body string) core.DecisionCitation {
	t.Helper()
	_, version, err := w.st.CreateRequirement(w.ctx, core.Requirement{ID: id, Slug: id, Title: title}, w.requirementText(title, body))
	requireOK(t, err)
	_, _, err = w.st.ConfirmRequirementVersion(w.ctx, id, version.Version)
	requireOK(t, err)
	return core.DecisionCitation{Tier: core.DecisionSweepTierRequirement, DocumentID: id, Title: title, Version: 1}
}

func (w citationWindow) design(t *testing.T, id, title, body string) core.DecisionCitation {
	t.Helper()
	_, version, err := w.st.CreateSystemDesign(w.ctx, core.SystemDesign{ID: id, Slug: id, Title: title, Category: "Component design"},
		core.SystemDesignVersion{Content: "# " + title + "\n\n" + body + "\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/store/**\n```", Origin: core.SystemDesignOriginOperator})
	requireOK(t, err)
	_, _, err = w.st.ConfirmSystemDesignVersion(w.ctx, id, version.Version)
	requireOK(t, err)
	return core.DecisionCitation{Tier: core.DecisionSweepTierSystemDesign, DocumentID: id, Title: title, Version: 1}
}

// cites is document's citation of one decision.
func cites(decisionID string, document core.DecisionCitation) core.DecisionCitation {
	document.DecisionID = decisionID
	return document
}

// expect walks the list limit rows at a time and past its end, and compares
// every page's complete rows and count with want.
func (w citationWindow) expect(t *testing.T, step string, limit int, want []core.DecisionCitation) {
	t.Helper()
	for offset := 0; offset <= len(want)+limit; offset += limit {
		rows, total, err := w.st.ListDecisionCitationPage(w.ctx, store.PageQuery{Limit: limit, Offset: offset})
		requireOK(t, err)
		window := want[min(offset, len(want)):min(offset+limit, len(want))]
		if rows == nil || !slices.Equal(rows, window) {
			t.Fatalf("%s: offset %d limit %d: rows %+v\nwant %+v", step, offset, limit, rows, window)
		}
		if total != len(want) {
			t.Fatalf("%s: offset %d limit %d: total %d, want %d", step, offset, limit, total, len(want))
		}
	}
}

// runDecisionCitationWindow pins the paged citation read on every backend: its
// rows and whole count, its order, whole-token matching, the current confirmed
// version of a live document, and the workspace (component-document-corpus;
// DEC-197 rule 5).
func runDecisionCitationWindow(t *testing.T, x Fixture) {
	st, suffix := x.Backend, core.NewTaskID()[:6]
	bind := func(t *testing.T, name string) citationWindow {
		t.Helper()
		workspace := x.Workspace + "-" + name + "-" + suffix
		ctx := store.WithWorkspace(x.Context, workspace)
		_, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: x.Config.Repos})
		requireOK(t, err)
		return citationWindow{st, ctx}
	}

	t.Run("rows, count and order", func(t *testing.T) {
		w := bind(t, "citation-order")
		w.expect(t, "empty workspace", 2, []core.DecisionCitation{})
		w.decide(t, "DEC-2147483647", "DEC-10", "DEC-9")
		// Titles in byte order are Same, Zulu, alpha, Éclair. A collation that
		// ignores case or accents orders them in another way. The two
		// documents of each equal title are written last ID first.
		b := w.requirement(t, "req-order-b", "Same", "Follows DEC-9 and DEC-10.")
		a := w.requirement(t, "req-order-a", "Same", "Follows DEC-10 and DEC-2147483647.")
		accent := w.requirement(t, "req-order-c", "Éclair", "Follows DEC-10.")
		lower := w.requirement(t, "req-order-d", "alpha", "Follows DEC-10.")
		upper := w.requirement(t, "req-order-e", "Zulu", "Follows DEC-10.")
		designB := w.design(t, "design-order-b", "Same", "Follows DEC-10.")
		designA := w.design(t, "design-order-a", "Same", "Follows DEC-10.")
		first := w.design(t, "design-order-c", "Aardvark", "Follows DEC-10.")
		want := []core.DecisionCitation{
			cites("DEC-9", b),
			cites("DEC-10", a), cites("DEC-10", b), cites("DEC-10", upper), cites("DEC-10", lower), cites("DEC-10", accent),
			cites("DEC-10", first), cites("DEC-10", designA), cites("DEC-10", designB),
			cites("DEC-2147483647", a),
		}
		w.expect(t, "several rows", 4, want)
		w.expect(t, "single rows", 1, want)
		for _, page := range []store.PageQuery{{Limit: 0}, {Limit: store.MaxTaskOperationsLimit + 1}, {Limit: 1, Offset: -1}, {Limit: 1, Offset: store.MaxTaskOperationsOffset + 1}} {
			if rows, total, err := st.ListDecisionCitationPage(w.ctx, page); err == nil || rows != nil || total != 0 {
				t.Fatalf("page %+v: rows %+v of %d, err %v, want a refusal", page, rows, total, err)
			}
		}
		// No command stores a number above int32 or an ID with a leading zero.
		// The database tests insert such rows. This is the answer that they
		// compare with.
		derived := core.DeriveDecisionCitations(
			[]string{"DEC-04", "DEC-4", "DEC-18446744073709551617", "DEC-18446744073709551616", "DEC-9"},
			[]core.DecisionCitationSource{{Tier: core.DecisionSweepTierRequirement, DocumentID: "req-long", Title: "Long", Version: 1,
				Content: "Follows DEC-18446744073709551617, DEC-04, DEC-9, DEC-4 and DEC-18446744073709551616."}})
		ids := make([]string, len(derived))
		for i := range derived {
			ids[i] = derived[i].DecisionID
		}
		if !slices.Equal(ids, []string{"DEC-4", "DEC-9", "DEC-18446744073709551616", "DEC-18446744073709551617"}) {
			t.Fatalf("derived order = %v, want numeric order without DEC-04", ids)
		}
	})

	t.Run("whole words", func(t *testing.T) {
		w := bind(t, "citation-words")
		w.decide(t, "DEC-4", "DEC-40")
		repeated := w.requirement(t, "req-word-repeated", "Repeated", "Follows DEC-4, (DEC-4) and DEC-4.")
		hyphen := w.requirement(t, "req-word-hyphen", "Hyphen", "Follows pre-DEC-4-post.")
		unicode := w.requirement(t, "req-word-unicode", "Unicode", "Follows éDEC-4é.")
		forty := w.requirement(t, "req-word-forty", "Forty", "Follows DEC-40.")
		w.requirement(t, "req-word-none", "None", "Follows DEC-4_next, _DEC-4, xDEC-4, DEC-4x, dec-4 and Dec-4.")
		w.expect(t, "whole words", 2, []core.DecisionCitation{
			cites("DEC-4", hyphen), cites("DEC-4", repeated), cites("DEC-4", unicode), cites("DEC-40", forty),
		})
	})

	t.Run("current confirmed version", func(t *testing.T) {
		w := bind(t, "citation-versions")
		w.decide(t, "DEC-4")
		live := w.requirement(t, "req-version-live", "Live", "Follows DEC-4.")
		dropped := w.requirement(t, "req-version-dropped", "Was cited", "Follows DEC-4.")
		w.expect(t, "both first versions cite", 1, []core.DecisionCitation{cites("DEC-4", live), cites("DEC-4", dropped)})

		without := w.requirementText("Was cited", "Follows no decision.")
		without.RequirementID = "req-version-dropped"
		second, err := st.ProposeRequirementVersion(w.ctx, without)
		requireOK(t, err)
		_, _, err = st.ConfirmRequirementVersion(w.ctx, "req-version-dropped", second.Version)
		requireOK(t, err)
		w.expect(t, "the current version does not cite", 1, []core.DecisionCitation{cites("DEC-4", live)})

		again := w.requirementText("Was cited", "Follows DEC-4 again.")
		again.RequirementID = "req-version-dropped"
		_, err = st.ProposeRequirementVersion(w.ctx, again)
		requireOK(t, err)
		_, _, err = st.CreateRequirement(w.ctx, core.Requirement{ID: "req-version-new", Slug: "req-version-new", Title: "New"}, w.requirementText("New", "Follows DEC-4."))
		requireOK(t, err)
		_, _, err = st.CreateReferenceDocument(w.ctx, core.ReferenceDocument{ID: "ref-version", Name: "Reference"}, core.ReferenceDocumentVersion{Filename: "reference.md", ContentType: "text/markdown", Content: "# Reference\n\nFollows DEC-4."})
		requireOK(t, err)
		w.expect(t, "proposals and a reference document cite", 1, []core.DecisionCitation{cites("DEC-4", live)})
	})

	t.Run("live documents of one workspace", func(t *testing.T) {
		home, away := bind(t, "citation-home"), bind(t, "citation-away")
		// Both workspaces hold DEC-4 and documents with the same IDs. Only away
		// holds DEC-5, which a document of home names.
		home.decide(t, "DEC-4")
		away.decide(t, "DEC-4", "DEC-5")
		homeRequirement := home.requirement(t, "req-shared", "Home requirement", "Follows DEC-4 and DEC-5.")
		homeDesign := home.design(t, "design-shared", "Home design", "Follows DEC-4.")
		awayRequirement := away.requirement(t, "req-shared", "Away requirement", "Follows DEC-4 and DEC-5.")
		awayDesign := away.design(t, "design-shared", "Away design", "Follows DEC-5.")
		away.expect(t, "away", 1, []core.DecisionCitation{cites("DEC-4", awayRequirement), cites("DEC-5", awayRequirement), cites("DEC-5", awayDesign)})
		home.expect(t, "home", 1, []core.DecisionCitation{cites("DEC-4", homeRequirement), cites("DEC-4", homeDesign)})

		requireOK(t, st.ArchiveSystemDesign(home.ctx, "design-shared", "operator", nil))
		home.expect(t, "home after the archive", 1, []core.DecisionCitation{cites("DEC-4", homeRequirement)})
		away.expect(t, "away after the archive", 1, []core.DecisionCitation{cites("DEC-4", awayRequirement), cites("DEC-5", awayRequirement), cites("DEC-5", awayDesign)})

		whole, err := st.ListDecisionCitations(home.ctx)
		requireOK(t, err)
		if want := []core.DecisionCitation{cites("DEC-4", homeRequirement)}; !reflect.DeepEqual(whole, want) {
			t.Fatalf("unpaged read = %+v, want the same rows %+v", whole, want)
		}
	})
}
