package storetest

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// storyStatement is a complete new-format statement. Criterion m of the result
// has the text "Result m of <label>.".
func storyStatement(label string, number, criteria int) core.RequirementStatement {
	statement := core.RequirementStatement{ID: numbered("REQ", number), Statement: "The promise of " + label + ".",
		UserStory: &core.RequirementUserStory{AsA: "reader", IWant: label, SoThat: "the tree stays small"}}
	for m := 1; m <= criteria; m++ {
		statement.AcceptanceCriteria = append(statement.AcceptanceCriteria, core.AcceptanceCriterion{ID: numbered("AC", number, m), Statement: "Result " + numbered("", m) + " of " + label + "."})
	}
	return statement
}

// numbered writes REQ-n, AC-n.m, or a bare number for an empty prefix.
func numbered(prefix string, numbers ...int) string {
	digits := make([]string, len(numbers))
	for i, n := range numbers {
		digits[i] = string(rune('0' + n))
	}
	if prefix != "" {
		prefix += "-"
	}
	return prefix + strings.Join(digits, ".")
}

func replaced(source, target, criterion string) core.RequirementReplacement {
	return core.RequirementReplacement{SourceID: source, TargetRequirementID: target, TargetCriterionID: criterion}
}

// metadataVersion is a proposal of id with the given text and metadata.
func metadataVersion(id string, metadata core.RequirementMetadata, statements ...core.RequirementStatement) core.RequirementVersion {
	return core.RequirementVersion{RequirementID: id, Content: "# Tree " + id, Origin: core.RequirementOriginOperator, Statements: statements, RequirementMetadata: metadata}
}

func (w parentWorld) proposeVersion(t *testing.T, version core.RequirementVersion) core.RequirementVersion {
	t.Helper()
	stored, err := w.st.ProposeRequirementVersion(w.ctx, version)
	if err != nil {
		t.Fatalf("propose %s: %v", version.RequirementID, err)
	}
	return stored
}

// publish proposes and confirms one version and returns the confirmed value.
func (w parentWorld) publish(t *testing.T, version core.RequirementVersion) core.RequirementVersion {
	t.Helper()
	stored := w.proposeVersion(t, version)
	_, confirmed, err := w.st.ConfirmRequirementVersion(w.ctx, stored.RequirementID, stored.Version)
	if err != nil {
		t.Fatalf("confirm %s v%d: %v", stored.RequirementID, stored.Version, err)
	}
	return confirmed
}

// addStory creates and confirms a new-format requirement below parent.
func (w parentWorld) addStory(t *testing.T, parent, label string, criteria int) string {
	t.Helper()
	id := "req-" + core.NewTaskID()
	version := metadataVersion(id, core.RequirementMetadata{Format: core.RequirementFormatStory}, storyStatement(label, 1, criteria))
	version.ParentID = parent
	if _, _, err := w.st.CreateRequirement(w.ctx, core.Requirement{ID: id, Title: "Tree " + id}, version); err != nil {
		t.Fatal(err)
	}
	if err := w.confirm(id, 1); err != nil {
		t.Fatal(err)
	}
	return id
}

// addLegacy creates and confirms REQ-1 with AC-1.1, and REQ-2 with AC-2.1.
func (w parentWorld) addLegacy(t *testing.T) string {
	t.Helper()
	id := "req-" + core.NewTaskID()
	if _, _, err := w.st.CreateRequirement(w.ctx, core.Requirement{ID: id, Title: "Tree " + id}, metadataVersion(id, core.RequirementMetadata{}, legacyStatements()...)); err != nil {
		t.Fatal(err)
	}
	if err := w.confirm(id, 1); err != nil {
		t.Fatal(err)
	}
	return id
}

func legacyStatements() []core.RequirementStatement {
	return []core.RequirementStatement{
		{ID: "REQ-1", Statement: "Old one.", AcceptanceCriteria: []core.AcceptanceCriterion{{ID: "AC-1.1", Statement: "Old result one."}}},
		{ID: "REQ-2", Statement: "Old two.", AcceptanceCriteria: []core.AcceptanceCriterion{{ID: "AC-2.1", Statement: "Old result two."}}},
	}
}

// wantMetadata checks one version in every read that returns versions.
func (w parentWorld) wantMetadata(t *testing.T, id string, version int, want core.RequirementMetadata) {
	t.Helper()
	one, err := w.st.GetRequirementVersion(w.ctx, id, version)
	requireOK(t, err)
	all, err := w.st.ListRequirementVersions(w.ctx, id)
	requireOK(t, err)
	page, _, err := w.st.ListRequirementVersionPage(w.ctx, id, store.PageQuery{Limit: 200})
	requireOK(t, err)
	summaries, err := w.st.ListRequirementVersionSummaries(w.ctx, []store.DocumentVersionSelection{{ID: id, CurrentVersion: version}})
	requireOK(t, err)
	for name, got := range map[string]core.RequirementVersion{"version": one, "list": all[version-1], "page": page[version-1], "summary": summaries[id][version-1]} {
		if !reflect.DeepEqual(got.RequirementMetadata, want) {
			t.Fatalf("the %s read of %s v%d has metadata %+v, want %+v", name, id, version, got.RequirementMetadata, want)
		}
	}
}

func (w parentWorld) resolve(t *testing.T, id, localID string, version int) core.RequirementResolution {
	t.Helper()
	resolution, err := store.ResolveRequirementLocalID(w.ctx, w.st, id, localID, version)
	if err != nil {
		t.Fatalf("resolve %s %s v%d: %v", id, localID, version, err)
	}
	if resolution.RequirementID != id || resolution.LocalID != localID || (resolution.Statement == nil) == (resolution.Criterion == nil) {
		t.Fatalf("resolve %s %s: %+v, want the asked ID and one target", id, localID, resolution)
	}
	return resolution
}

// wantResolved compares the target of one lookup.
func (w parentWorld) wantResolved(t *testing.T, id, localID string, version int, target string, targetVersion int, text string, active bool) {
	t.Helper()
	got := w.resolve(t, id, localID, version)
	found := ""
	if got.Statement != nil {
		found = got.Statement.Statement
	} else {
		found = got.Criterion.Statement
	}
	if got.TargetRequirementID != target || got.TargetVersion != targetVersion || found != text || got.ActiveAuthority != active {
		t.Fatalf("resolve %s %s v%d = %+v (%q), want %s v%d %q active=%t", id, localID, version, got, found, target, targetVersion, text, active)
	}
}

func (w parentWorld) refuseResolve(t *testing.T, id, localID string, version int, want error) {
	t.Helper()
	_, err := store.ResolveRequirementLocalID(w.ctx, w.st, id, localID, version)
	requireTyped(t, "resolve "+localID, err, want)
}

func runRequirementMetadata(t *testing.T, factory RequirementFactory) {
	st, ctx, workspace := newRequirementFixture(t, factory)
	w := parentWorld{st, ctx}
	legacy, story := core.RequirementMetadata{Format: core.RequirementFormatLegacy}, core.RequirementMetadata{Format: core.RequirementFormatStory}

	t.Run("story shape", func(t *testing.T) {
		complete := storyStatement("shape", 1, 1)
		with := func(change func(*core.RequirementStatement)) []core.RequirementStatement {
			statement := core.RequirementVersion{Statements: []core.RequirementStatement{complete}}.Clone().Statements[0]
			change(&statement)
			return []core.RequirementStatement{statement}
		}
		held := w.addStory(t, "", "held", 1)
		for name, statements := range map[string][]core.RequirementStatement{
			"no statement":      nil,
			"no story":          with(func(s *core.RequirementStatement) { s.UserStory = nil }),
			"incomplete story":  with(func(s *core.RequirementStatement) { s.UserStory.SoThat = " " }),
			"two stories":       {complete, storyStatement("second", 2, 1)},
			"second statement":  {complete, requirementStatement("REQ-2", "No story.")},
			"no criteria":       with(func(s *core.RequirementStatement) { s.AcceptanceCriteria = nil }),
			"empty criterion":   with(func(s *core.RequirementStatement) { s.AcceptanceCriteria[0].Statement = " " }),
			"foreign criterion": with(func(s *core.RequirementStatement) { s.AcceptanceCriteria[0].ID = "AC-2.1" }),
			"invalid ID":        with(func(s *core.RequirementStatement) { s.ID = "REQ-0" }),
		} {
			fresh := "req-" + core.NewTaskID()
			_, _, err := st.CreateRequirement(ctx, core.Requirement{ID: fresh, Title: "Tree " + fresh}, metadataVersion(fresh, story, statements...))
			requireTyped(t, "create "+name, err, store.ErrRefusal)
			if _, err = st.GetRequirement(ctx, fresh); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("%s: a refused creation left the requirement: %v", name, err)
			}
			before := w.state(t, held)
			// The format of the confirmed version applies when none is stated.
			_, err = st.ProposeRequirementVersion(ctx, metadataVersion(held, core.RequirementMetadata{}, statements...))
			requireTyped(t, "revise "+name, err, store.ErrRefusal)
			if got := w.state(t, held); !reflect.DeepEqual(got, before) {
				t.Fatalf("%s: a refused revision changed the requirement", name)
			}
		}
		fresh := "req-" + core.NewTaskID()
		_, _, err := st.CreateRequirement(ctx, core.Requirement{ID: fresh, Title: "Tree"}, metadataVersion(fresh, core.RequirementMetadata{Format: "epic"}, complete))
		requireTyped(t, "unknown format", err, store.ErrRefusal)
		// The Markdown block and the statements must agree for the story format too.
		mismatch := w.proposeVersion(t, metadataVersion(held, story, storyStatement("held", 1, 1)))
		mismatch.Statements = with(func(s *core.RequirementStatement) { s.Statement = "Other text." })
		_, err = st.ProposeRequirementVersion(ctx, mismatch)
		requireTyped(t, "mismatched text", err, store.ErrRefusal)
		// The parser reads the first YAML list and the fields that it knows. A
		// story proposal cannot keep other text in its block. The first line of
		// each case is a valid story alone.
		block := func(extra string) string {
			return "# Block\n\n```conveyor:requirements\n- id: REQ-1\n  statement: One.\n  user_story: {as_a: reader, i_want: one, so_that: it is clear}\n  acceptance_criteria: [{id: AC-1.1, statement: One shows.}]\n" + extra + "```"
		}
		one := []core.RequirementStatement{{ID: "REQ-1", Statement: "One.", UserStory: &core.RequirementUserStory{AsA: "reader", IWant: "one", SoThat: "it is clear"},
			AcceptanceCriteria: []core.AcceptanceCriterion{{ID: "AC-1.1", Statement: "One shows."}}}}
		second := "---\n- id: REQ-2\n  statement: Two.\n  user_story: {as_a: writer, i_want: two, so_that: it hides}\n  acceptance_criteria: [{id: AC-2.1, statement: Two shows.}]\n"
		for name, extra := range map[string]string{"second list": second, "second list after an end marker": "...\n" + second, "text after the list": "---\nmore text\n", "broken second list": "---\n- [\n", "unknown field": "  second_user_story: {as_a: writer, i_want: two, so_that: it hides}\n"} {
			fresh := "req-" + core.NewTaskID()
			hidden := metadataVersion(fresh, story, one...)
			hidden.Content = block(extra)
			_, _, err = st.CreateRequirement(ctx, core.Requirement{ID: fresh, Title: "Tree " + fresh}, hidden)
			requireTyped(t, "create with a "+name, err, store.ErrRefusal)
			for _, metadata := range []core.RequirementMetadata{story, {}} {
				hidden = metadataVersion(held, metadata, one...)
				hidden.Content = block(extra)
				before := w.state(t, held)
				_, err = st.ProposeRequirementVersion(ctx, hidden)
				requireTyped(t, "revise with a "+name, err, store.ErrRefusal)
				if got := w.state(t, held); !reflect.DeepEqual(got, before) {
					t.Fatalf("%s: a refused revision changed the requirement", name)
				}
			}
		}
		// A comment is no second list. A legacy document keeps the lenient reading.
		plain := metadataVersion(held, story, one...)
		plain.Content = block("# end of the list\n")
		w.proposeVersion(t, plain)
		lenient := metadataVersion(w.addLegacy(t), core.RequirementMetadata{}, one...)
		lenient.Content = block(second)
		w.publish(t, lenient)

		stored, err := st.GetRequirementVersion(ctx, held, 1)
		if err != nil || !reflect.DeepEqual(stored.Statements, []core.RequirementStatement{storyStatement("held", 1, 1)}) {
			t.Fatalf("stored story=%+v err=%v", stored, err)
		}
		w.wantMetadata(t, held, 1, story)
		// The advisory length limit never refuses a proposal.
		long := storyStatement("long", 1, 1)
		long.Statement = strings.Repeat("word ", 700) + "end."
		w.publish(t, metadataVersion(held, story, long))
		_, err = st.ProposeRequirementVersion(ctx, metadataVersion(held, legacy, long))
		requireTyped(t, "return to legacy", err, store.ErrRefusal)
	})

	t.Run("legacy stays as it was", func(t *testing.T) {
		id := w.addLegacy(t)
		w.wantMetadata(t, id, 1, legacy)
		mixed := legacyStatements()
		mixed[0].UserStory = &core.RequirementUserStory{AsA: "reader", IWant: "a story", SoThat: "it stays optional"}
		mixed[1].AcceptanceCriteria = nil
		w.publish(t, metadataVersion(id, core.RequirementMetadata{}, mixed...))
		w.wantMetadata(t, id, 2, legacy)
	})

	t.Run("links", func(t *testing.T) {
		foreign := newArchiveWorld(t, st, ctx, "metadata-foreign")
		elsewhere := parentWorld{st, foreign.as("setup")}.addStory(t, "", "foreign", 1)
		a, b, archived := w.addStory(t, "", "a", 1), w.addStory(t, "", "b", 1), w.addStory(t, "", "archived", 1)
		requireOK(t, st.ArchiveRequirement(ctx, archived, requirementConformanceActor, nil))
		link := func(id string, targets ...string) core.RequirementVersion {
			version := w.version(id, nil)
			version.Statements = []core.RequirementStatement{storyStatement("link", 1, 1)}
			version.RelatedRequirementIDs = targets
			return version
		}
		for name, c := range map[string]struct {
			target string
			want   error
		}{"missing": {"req-absent", store.ErrNotFound}, "another workspace": {elsewhere, store.ErrNotFound}, "itself": {a, store.ErrRefusal}, "archived": {archived, store.ErrRefusal}, "blank": {" ", store.ErrRefusal}} {
			before := w.state(t, a, b)
			_, err := st.ProposeRequirementVersion(ctx, link(a, b, c.target))
			requireTyped(t, "link "+name, err, c.want)
			if got := w.state(t, a, b); !reflect.DeepEqual(got, before) {
				t.Fatalf("%s: a refused link changed the requirement", name)
			}
		}
		// Two requirements can name each other. That is no loop in the tree.
		w.publish(t, link(a, " "+b+" ", b))
		w.publish(t, link(b, a))
		linked := core.RequirementMetadata{Format: core.RequirementFormatStory, RelatedRequirementIDs: []string{b}}
		w.wantMetadata(t, a, 2, linked)
		move := link(a)
		move.RelatedRequirementIDs = nil
		move.ParentID = b
		if moved := w.publish(t, move); moved.ParentID != b || !reflect.DeepEqual(moved.RequirementMetadata, linked) {
			t.Fatalf("moved=%+v, want parent %s and the links of %+v", moved, b, linked)
		}
		loop := link(b)
		loop.RelatedRequirementIDs, loop.ParentID = nil, a
		_, err := st.ProposeRequirementVersion(ctx, loop)
		requireTyped(t, "a loop of parents", err, store.ErrRefusal)

		// A link that holds stays valid after its target is archived, and only a
		// stated empty list removes it.
		c := w.addStory(t, "", "c", 1)
		w.publish(t, link(c, b))
		requireOK(t, st.ArchiveRequirement(ctx, b, requirementConformanceActor, nil))
		kept := link(c)
		kept.RelatedRequirementIDs = nil
		w.publish(t, kept)
		w.wantMetadata(t, c, 3, linked)
		cleared := link(c)
		cleared.RelatedRequirementIDs = []string{}
		pending := w.proposeVersion(t, cleared)
		w.wantMetadata(t, c, pending.Version, story)
		_, _, err = st.DismissRequirementVersion(ctx, c, pending.Version)
		requireOK(t, err)
		w.wantMetadata(t, c, 3, linked)
		w.publish(t, cleared)
		_, err = st.ProposeRequirementVersion(ctx, link(c, b))
		requireTyped(t, "a new link to an archived requirement", err, store.ErrRefusal)

		// A draft can be named, but the link is confirmed only after its target.
		draft := "req-" + core.NewTaskID()
		_, _, err = st.CreateRequirement(ctx, core.Requirement{ID: draft, Title: "Tree " + draft}, metadataVersion(draft, story, storyStatement("draft", 1, 1)))
		requireOK(t, err)
		waiting := w.proposeVersion(t, link(c, draft))
		before := w.state(t, c, draft)
		requireTyped(t, "a link to a draft", w.confirm(c, waiting.Version), store.ErrRefusal)
		if got := w.state(t, c, draft); !reflect.DeepEqual(got, before) {
			t.Fatal("a refused confirmation changed the requirements")
		}
		requireOK(t, w.confirm(draft, 1))
		requireOK(t, w.confirm(c, waiting.Version))
	})

	t.Run("equal text with other metadata is another proposal", func(t *testing.T) {
		id, target := w.addStory(t, "", "retry", 1), w.addStory(t, "", "target", 1)
		propose := func(related []string) core.RequirementVersion {
			version := metadataVersion(id, core.RequirementMetadata{RelatedRequirementIDs: related}, storyStatement("retry", 1, 1))
			version.Origin, version.OriginTaskID = core.RequirementOriginImplementation, "task-metadata"
			return w.proposeVersion(t, version)
		}
		if plain, linked := propose(nil), propose([]string{target}); plain.Version != 2 || linked.Version != 3 || linked.Deduplicated {
			t.Fatalf("proposals=%+v %+v, want two versions", plain, linked)
		}
		for want, related := range map[int][]string{2: {}, 3: {target, target}} {
			if again := propose(related); again.Version != want || !again.Deduplicated {
				t.Fatalf("repeated proposal=%+v, want version %d again", again, want)
			}
		}
	})

	t.Run("a returned version is a copy", func(t *testing.T) {
		target := w.addStory(t, "", "target", 1)
		id := w.addStory(t, "", "copy", 1)
		input := metadataVersion(id, core.RequirementMetadata{RelatedRequirementIDs: []string{target}}, storyStatement("copy", 1, 1))
		stored := w.proposeVersion(t, input)
		before := w.state(t, id)
		read, err := st.GetRequirementVersion(ctx, id, stored.Version)
		requireOK(t, err)
		for _, held := range []core.RequirementVersion{input, stored, read} {
			held.RelatedRequirementIDs[0] = "changed"
			held.Statements[0].UserStory.AsA = "changed"
			held.Statements[0].AcceptanceCriteria[0].Statement = "changed"
		}
		if got := w.state(t, id); !reflect.DeepEqual(got, before) {
			t.Fatalf("a caller changed the stored version:\n%+v\nwant\n%+v", got, before)
		}
	})

	t.Run("conversion", func(t *testing.T) {
		root, other := w.addLegacy(t), w.addLegacy(t)
		// A dropped statement of a draft was never citable. A confirmed one was.
		draft := append(legacyStatements(), requirementStatement("REQ-3", "Draft only."))
		dismissed := w.proposeVersion(t, metadataVersion(root, legacy, draft...))
		_, _, err := st.DismissRequirementVersion(ctx, root, dismissed.Version)
		requireOK(t, err)
		w.publish(t, metadataVersion(root, legacy, legacyStatements()[0]))
		child := w.addStory(t, root, "child", 2)
		outside := w.addStory(t, "", "outside", 2)
		legacyChild := w.add(t, root)
		foreign := newArchiveWorld(t, st, ctx, "conversion-foreign")
		elsewhere := parentWorld{st, foreign.as("setup")}.addLegacy(t)

		full := []core.RequirementReplacement{replaced("REQ-1", root, ""), replaced("AC-1.1", root, "AC-1.2"), replaced("REQ-2", child, ""), replaced("AC-2.1", child, "AC-1.2")}
		converted := []core.RequirementStatement{storyStatement("root", 1, 2)}
		convert := func(entries ...core.RequirementReplacement) core.RequirementVersion {
			return metadataVersion(root, core.RequirementMetadata{Format: core.RequirementFormatStory, LegacyReplacements: entries}, converted...)
		}
		// change replaces the entry for the same old ID.
		change := func(entry core.RequirementReplacement) []core.RequirementReplacement {
			out := slices.Clone(full)
			for i := range out {
				if out[i].SourceID == entry.SourceID {
					out[i] = entry
				}
			}
			return out
		}
		for name, c := range map[string]struct {
			entries []core.RequirementReplacement
			want    error
		}{
			"nothing":                      {nil, store.ErrRefusal},
			"a kept number left out":       {full[1:], store.ErrRefusal},
			"an earlier confirmed ID":      {full[:2], store.ErrRefusal},
			"an ID named twice":            {append(slices.Clone(full), replaced("REQ-1", child, "")), store.ErrRefusal},
			"an ID of a draft":             {append(slices.Clone(full), replaced("REQ-3", child, "")), store.ErrRefusal},
			"an ID that is no number":      {append(slices.Clone(full), replaced("REQ", child, "")), store.ErrRefusal},
			"no target":                    {change(replaced("REQ-2", "", "")), store.ErrRefusal},
			"a missing target":             {change(replaced("REQ-2", "req-absent", "")), store.ErrNotFound},
			"another workspace":            {change(replaced("REQ-2", elsewhere, "")), store.ErrNotFound},
			"a target outside the subtree": {change(replaced("REQ-2", outside, "")), store.ErrRefusal},
			"a legacy target":              {change(replaced("REQ-2", legacyChild, "")), store.ErrRefusal},
			"a statement to a criterion":   {change(replaced("REQ-2", child, "AC-1.1")), store.ErrRefusal},
			"a criterion to a requirement": {change(replaced("AC-2.1", child, "")), store.ErrRefusal},
			"a missing criterion":          {change(replaced("AC-2.1", child, "AC-1.3")), store.ErrRefusal},
			"a missing criterion here":     {change(replaced("AC-1.1", root, "AC-1.3")), store.ErrRefusal},
		} {
			before := w.state(t, root)
			_, err := st.ProposeRequirementVersion(ctx, convert(c.entries...))
			requireTyped(t, "convert with "+name, err, c.want)
			if got := w.state(t, root); !reflect.DeepEqual(got, before) {
				t.Fatalf("%s: a refused conversion changed the requirement", name)
			}
		}
		withLegacy := convert(full...)
		withLegacy.Format = core.RequirementFormatLegacy
		_, err = st.ProposeRequirementVersion(ctx, withLegacy)
		requireTyped(t, "replacements in the legacy format", err, store.ErrRefusal)

		// A legacy proposal waits while the conversion is confirmed.
		proposal := w.proposeVersion(t, convert(full...))
		stale := w.proposeVersion(t, metadataVersion(root, core.RequirementMetadata{}, legacyStatements()[0]))
		// The proposal answers no lookup. REQ-2 left the text before it.
		w.wantResolved(t, root, "REQ-1", 0, root, 3, "Old one.", true)
		w.refuseResolve(t, root, "REQ-2", 0, store.ErrNotFound)
		w.wantResolved(t, root, "REQ-1", proposal.Version, root, proposal.Version, "The promise of root.", false)

		requireOK(t, w.confirm(root, proposal.Version))
		stored := slices.Clone(full)
		stored[0].TargetVersion, stored[1].TargetVersion, stored[2].TargetVersion, stored[3].TargetVersion = proposal.Version, proposal.Version, 1, 1
		slices.SortFunc(stored, func(a, b core.RequirementReplacement) int { return strings.Compare(a.SourceID, b.SourceID) })
		done := core.RequirementMetadata{Format: core.RequirementFormatStory, LegacyReplacements: stored}
		w.wantMetadata(t, root, proposal.Version, done)
		before := w.state(t, root)
		requireTyped(t, "a legacy proposal from before the conversion", w.confirm(root, stale.Version), store.ErrRefusal)
		if got := w.state(t, root); !reflect.DeepEqual(got, before) {
			t.Fatal("a refused stale proposal changed the requirement")
		}

		lookups := func(rootVersion int) {
			t.Helper()
			w.wantResolved(t, root, "REQ-1", 0, root, rootVersion, "The promise of root.", true)
			w.wantResolved(t, root, "REQ-2", 0, child, 1, "The promise of child.", true)
			w.wantResolved(t, root, "AC-2.1", 0, child, 1, "Result 2 of child.", true)
		}
		lookups(proposal.Version)
		// The replacement answers before the new text that has the same number.
		w.wantResolved(t, root, "AC-1.1", 0, root, proposal.Version, "Result 2 of root.", true)
		w.wantResolved(t, root, "AC-1.2", 0, root, proposal.Version, "Result 2 of root.", true)
		// The same numbers of another requirement keep their own text.
		w.wantResolved(t, other, "REQ-2", 0, other, 1, "Old two.", true)
		// A named version from before the conversion keeps its text.
		w.wantResolved(t, root, "AC-2.1", 1, root, 1, "Old result two.", false)
		w.refuseResolve(t, root, "REQ-9", 0, store.ErrNotFound)
		w.refuseResolve(t, root, "REQ-3", 0, store.ErrNotFound)
		w.refuseResolve(t, root, "REQ-1", 99, store.ErrNotFound)
		w.refuseResolve(t, "req-absent", "REQ-1", 0, store.ErrNotFound)
		w.refuseResolve(t, elsewhere, "REQ-1", 0, store.ErrNotFound)
		for _, malformed := range []string{"", "1", "REQ-0", "REQ-1.1", "AC-1", "req-1"} {
			w.refuseResolve(t, root, malformed, 0, store.ErrRefusal)
		}

		// Later edits and moves carry the entries, and no edit can drop one.
		for name, entries := range map[string][]core.RequirementReplacement{"all": {}, "one": full[1:]} {
			_, err := st.ProposeRequirementVersion(ctx, convert(entries...))
			requireTyped(t, "drop "+name, err, store.ErrRefusal)
		}
		shorter := storyStatement("root", 1, 2)
		shorter.AcceptanceCriteria = shorter.AcceptanceCriteria[:1]
		edit := metadataVersion(root, core.RequirementMetadata{}, shorter)
		edit.ParentID = outside
		edited := w.publish(t, edit)
		w.wantMetadata(t, root, edited.Version, done)
		lookups(edited.Version)
		// The criterion left the text, so the version from the conversion shows it.
		w.wantResolved(t, root, "AC-1.1", 0, root, proposal.Version, "Result 2 of root.", false)
		w.refuseResolve(t, root, "AC-1.2", 0, store.ErrNotFound)

		// An entry can name another target. Only that entry records the version
		// that its target has now.
		childEdit := w.publish(t, metadataVersion(child, core.RequirementMetadata{}, storyStatement("child again", 1, 2)))
		retarget := w.publish(t, metadataVersion(root, core.RequirementMetadata{LegacyReplacements: change(replaced("AC-1.1", child, "AC-1.1"))}, shorter))
		if entry, _ := retarget.Replacement("AC-1.1"); entry.TargetVersion != childEdit.Version {
			t.Fatalf("new target=%+v, want version %d", entry, childEdit.Version)
		}
		if entry, _ := retarget.Replacement("AC-2.1"); entry.TargetVersion != 1 {
			t.Fatalf("carried target=%+v, want version 1", entry)
		}
		w.wantResolved(t, root, "AC-2.1", 0, child, childEdit.Version, "Result 2 of child again.", true)
		w.wantResolved(t, root, "AC-2.1", proposal.Version, child, 1, "Result 2 of child.", false)

		// An archived target stays readable and is no authority.
		requireOK(t, st.ArchiveRequirement(ctx, child, requirementConformanceActor, nil))
		w.wantResolved(t, root, "REQ-2", 0, child, childEdit.Version, "The promise of child again.", false)
		if got := w.resolve(t, root, "REQ-2", 0); !got.Archived || !got.Replaced || !got.Confirmed || got.Historical {
			t.Fatalf("archived target=%+v", got)
		}
	})

	t.Run("a proposal from before the conversion cannot drop it", func(t *testing.T) {
		id := w.addLegacy(t)
		all := func(criterion string) core.RequirementMetadata {
			return core.RequirementMetadata{Format: core.RequirementFormatStory, LegacyReplacements: []core.RequirementReplacement{
				replaced("REQ-1", id, ""), replaced("REQ-2", id, ""), replaced("AC-1.1", id, "AC-1.1"), replaced("AC-2.1", id, criterion)}}
		}
		first := w.proposeVersion(t, metadataVersion(id, all("AC-1.1"), storyStatement("first", 1, 2)))
		second := w.proposeVersion(t, metadataVersion(id, all("AC-1.2"), storyStatement("second", 1, 2)))
		requireOK(t, w.confirm(id, first.Version))
		requireOK(t, w.confirm(id, second.Version))
		want := all("AC-1.2")
		for i := range want.LegacyReplacements {
			want.LegacyReplacements[i].TargetVersion = first.Version
		}
		want.LegacyReplacements[3].TargetVersion = second.Version
		slices.SortFunc(want.LegacyReplacements, func(a, b core.RequirementReplacement) int { return strings.Compare(a.SourceID, b.SourceID) })
		w.wantMetadata(t, id, second.Version, want)
	})

	t.Run("two conversions at the same moment", func(t *testing.T) {
		id := w.addLegacy(t)
		var versions []int
		for _, label := range []string{"left", "right"} {
			versions = append(versions, w.proposeVersion(t, metadataVersion(id, core.RequirementMetadata{Format: core.RequirementFormatStory, LegacyReplacements: []core.RequirementReplacement{
				replaced("REQ-1", id, ""), replaced("REQ-2", id, ""), replaced("AC-1.1", id, "AC-1.1"), replaced("AC-2.1", id, "AC-1.1")}}, storyStatement(label, 1, 1))).Version)
		}
		confirm := func(version int) func() error {
			return func() error {
				_, _, err := st.ConfirmRequirementVersion(ctx, id, version, 1)
				return err
			}
		}
		errs := raceArchive(confirm(versions[0]), confirm(versions[1]))
		if (errs[0] == nil) == (errs[1] == nil) {
			t.Fatalf("results %v and %v, want exactly one conversion", errs[0], errs[1])
		}
		if got := w.resolve(t, id, "AC-2.1", 0); !got.Replaced || !got.ActiveAuthority {
			t.Fatalf("after the race REQ-2 resolves to %+v", got)
		}
	})

	t.Run("a task receives related requirements only when it names them", func(t *testing.T) {
		root := w.addStory(t, "", "root", 1)
		otherRoot := w.addStory(t, "", "other root", 1)
		otherLeaf := w.addStory(t, otherRoot, "other leaf", 1)
		leaf := w.addStory(t, root, "leaf", 1)
		w.publish(t, metadataVersion(leaf, core.RequirementMetadata{RelatedRequirementIDs: []string{otherLeaf}}, storyStatement("leaf", 1, 1)))
		task := core.NewTaskID()
		requireOK(t, st.CreateTask(ctx, core.Task{ID: task, Workspace: workspace, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + task, State: core.TaskRunning, CreatedAt: time.Now().UTC()}))
		attach := func(id string, want ...string) {
			t.Helper()
			_, err := st.UpdateTaskContext(ctx, task, store.TaskContextChange{Add: store.TaskContextInput{RequirementIDs: []string{id}}})
			requireOK(t, err)
			served, err := store.ServedRequirementsForTask(ctx, st, task)
			requireOK(t, err)
			var got []string
			for _, requirement := range served.Requirements {
				got = append(got, requirement.ID)
				if len(requirement.Statements) != 1 || requirement.Statements[0].UserStory == nil || len(requirement.Statements[0].AcceptanceCriteria) != 1 {
					t.Fatalf("delivered %+v, want its story and criterion", requirement)
				}
			}
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("delivered %v, want %v", got, want)
			}
		}
		attach(leaf, leaf, root)
		attach(otherLeaf, leaf, root, otherLeaf, otherRoot)
	})

	t.Run("a drift amendment keeps the metadata", func(t *testing.T) {
		x := newDriftAmendmentFixture(t, factory)
		tree := parentWorld{x.st, x.ctx}
		id, related := x.requirement.ID, tree.addStory(t, "", "related", 1)
		current, err := x.st.GetRequirementVersion(x.ctx, id, 1)
		requireOK(t, err)
		metadata := core.RequirementMetadata{Format: core.RequirementFormatStory, RelatedRequirementIDs: []string{related}}
		for _, statement := range current.Statements {
			for _, old := range core.RequirementStatementIDs(statement) {
				entry := replaced(old, id, "")
				if strings.HasPrefix(old, "AC-") {
					entry.TargetCriterionID = "AC-1.1"
				}
				metadata.LegacyReplacements = append(metadata.LegacyReplacements, entry)
			}
		}
		converted := tree.publish(t, metadataVersion(id, metadata, storyStatement("drift", 1, 1)))
		drift := x.recordDrift(t, true)
		_, err = x.monitor.ResolveDrift(x.ctx, drift.ID, "requirements_amended", id)
		requireOK(t, err)
		if len(converted.LegacyReplacements) == 0 {
			t.Fatal("the fixture has no replacement to keep")
		}
		tree.wantMetadata(t, id, converted.Version+1, converted.RequirementMetadata)
		requireOK(t, tree.confirm(id, converted.Version+1))
		tree.wantMetadata(t, id, converted.Version+1, converted.RequirementMetadata)
	})
}
