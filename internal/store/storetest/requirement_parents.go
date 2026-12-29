package storetest

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// parentWorld writes requirements that differ only in their place in the tree.
type parentWorld struct {
	st  store.Store
	ctx context.Context
}

func (w parentWorld) version(id string, parent *string) core.RequirementVersion {
	version := core.RequirementVersion{RequirementID: id, Content: "# Tree " + id, Origin: core.RequirementOriginOperator,
		Statements: []core.RequirementStatement{requirementStatement("REQ-1", "One place in the tree.")}}
	if parent != nil {
		version.ParentID, version.ParentIDSet = *parent, true
	}
	return version
}

func (w parentWorld) create(id string, parent *string) error {
	// The identity's own parent is never an input.
	_, _, err := w.st.CreateRequirement(w.ctx, core.Requirement{ID: id, Title: "Tree " + id, ParentID: "req-ignored"}, w.version(id, parent))
	return err
}

func (w parentWorld) propose(t *testing.T, id string, parent *string) core.RequirementVersion {
	t.Helper()
	version, err := w.st.ProposeRequirementVersion(w.ctx, w.version(id, parent))
	if err != nil {
		t.Fatalf("propose %s: %v", id, err)
	}
	return version
}

func (w parentWorld) confirm(id string, version int) error {
	_, _, err := w.st.ConfirmRequirementVersion(w.ctx, id, version)
	return err
}

// add creates and confirms a requirement and returns its ID.
func (w parentWorld) add(t *testing.T, parent string) string {
	t.Helper()
	id := "req-" + core.NewTaskID()
	if err := w.create(id, &parent); err != nil {
		t.Fatalf("create under %q: %v", parent, err)
	}
	if err := w.confirm(id, 1); err != nil {
		t.Fatalf("confirm under %q: %v", parent, err)
	}
	return id
}

// state is everything that a refused write must leave alone.
func (w parentWorld) state(t *testing.T, ids ...string) any {
	t.Helper()
	type document struct {
		Requirement core.Requirement
		Versions    []core.RequirementVersion
		Events      int
	}
	var out []document
	for _, id := range ids {
		requirement, err := w.st.GetRequirement(w.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		versions, err := w.st.ListRequirementVersions(w.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		events, err := w.st.ListRequirementEvents(w.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, document{requirement, versions, len(events)})
	}
	return out
}

// want checks the confirmed parent and every version's parent in each read.
func (w parentWorld) want(t *testing.T, id, current string, versions ...string) {
	t.Helper()
	requirement, err := w.st.GetRequirement(w.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if requirement.ParentID != current {
		t.Fatalf("%s has parent %q, want %q", id, requirement.ParentID, current)
	}
	list, err := w.st.ListRequirements(w.ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	page, _, err := w.st.ListRequirementPage(w.ctx, true, store.PageQuery{Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	for name, read := range map[string][]core.Requirement{"list": list, "page": page} {
		found := false
		for _, item := range read {
			if item.ID == id {
				found = true
				if item.ParentID != current {
					t.Fatalf("the %s gives %s parent %q, want %q", name, id, item.ParentID, current)
				}
			}
		}
		if !found {
			t.Fatalf("the %s has no %s", name, id)
		}
	}
	all, err := w.st.ListRequirementVersions(w.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	paged, _, err := w.st.ListRequirementVersionPage(w.ctx, id, store.PageQuery{Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	summaries, err := w.st.ListRequirementVersionSummaries(w.ctx, []store.DocumentVersionSelection{{ID: id, CurrentVersion: requirement.CurrentVersion}})
	if err != nil {
		t.Fatal(err)
	}
	for name, read := range map[string][]core.RequirementVersion{"versions": all, "version page": paged, "summaries": summaries[id]} {
		var got []string
		for _, version := range read {
			got = append(got, version.ParentID)
			if version.ParentIDSet {
				t.Fatalf("the %s read of %s v%d returns the input flag", name, id, version.Version)
			}
		}
		if !reflect.DeepEqual(got, versions) {
			t.Fatalf("the %s of %s have parents %q, want %q", name, id, got, versions)
		}
	}
	for i, parent := range versions {
		version, err := w.st.GetRequirementVersion(w.ctx, id, i+1)
		if err != nil || version.ParentID != parent {
			t.Fatalf("%s v%d has parent %q, want %q, err %v", id, i+1, version.ParentID, parent, err)
		}
	}
}

func runRequirementParents(t *testing.T, factory RequirementFactory) {
	st, ctx, workspace := newRequirementFixture(t, factory)
	w := parentWorld{st, ctx}
	text := func(value string) *string { return &value }

	t.Run("moves and history", func(t *testing.T) {
		root := w.add(t, "")
		area := w.add(t, root)
		sibling := w.add(t, root)
		leaf := w.add(t, area)
		w.want(t, root, "", "")
		w.want(t, area, root, root)
		w.want(t, sibling, root, root)
		w.want(t, leaf, area, area)

		flat := "req-" + core.NewTaskID()
		if err := w.create(flat, nil); err != nil {
			t.Fatal(err)
		}
		w.want(t, flat, "", "")

		// A proposal does not move the requirement. Its dismissal changes nothing.
		moved := w.propose(t, leaf, &sibling)
		if moved.ParentID != sibling || moved.ParentIDSet {
			t.Fatalf("proposal=%+v, want parent %s", moved, sibling)
		}
		w.want(t, leaf, area, area, sibling)
		if _, _, err := st.DismissRequirementVersion(ctx, leaf, moved.Version); err != nil {
			t.Fatal(err)
		}
		w.want(t, leaf, area, area, sibling)

		moved = w.propose(t, leaf, &sibling)
		before, err := st.GetRequirementVersion(ctx, leaf, 1)
		if err != nil {
			t.Fatal(err)
		}
		requirement, confirmed, err := st.ConfirmRequirementVersion(ctx, leaf, moved.Version)
		if err != nil || requirement.ParentID != sibling || confirmed.ParentID != sibling {
			t.Fatalf("confirmed move=%+v %+v err=%v", requirement, confirmed, err)
		}
		if confirmed.Content != before.Content || !reflect.DeepEqual(confirmed.Statements, before.Statements) || requirement.ID != leaf {
			t.Fatalf("a move changed the text: %+v, want that of %+v", confirmed, before)
		}
		// A repeated confirmation succeeds and writes nothing.
		held := w.state(t, leaf)
		if err := w.confirm(leaf, moved.Version); err != nil {
			t.Fatal(err)
		}
		if got := w.state(t, leaf); !reflect.DeepEqual(got, held) {
			t.Fatalf("a repeated confirmation changed the requirement:\n%+v\nwant\n%+v", got, held)
		}

		// A revision that states no parent keeps the confirmed one, and a stated
		// empty parent makes a root.
		kept := w.propose(t, leaf, nil)
		if err := w.confirm(leaf, kept.Version); err != nil {
			t.Fatal(err)
		}
		w.want(t, leaf, sibling, area, sibling, sibling, sibling)
		detached := w.propose(t, leaf, text(""))
		if err := w.confirm(leaf, detached.Version); err != nil {
			t.Fatal(err)
		}
		w.want(t, leaf, "", area, sibling, sibling, sibling, "")
	})

	t.Run("equal text with another parent is another proposal", func(t *testing.T) {
		first, second := w.add(t, ""), w.add(t, "")
		child := w.add(t, first)
		propose := func(parent *string) core.RequirementVersion {
			version := w.version(child, parent)
			version.Origin, version.OriginTaskID = core.RequirementOriginImplementation, "task-parents"
			stored, err := st.ProposeRequirementVersion(ctx, version)
			if err != nil {
				t.Fatal(err)
			}
			return stored
		}
		inherited, moved, detached := propose(nil), propose(&second), propose(text(""))
		if inherited.Version != 2 || moved.Version != 3 || detached.Version != 4 || inherited.Deduplicated || moved.Deduplicated || detached.Deduplicated {
			t.Fatalf("proposals=%+v %+v %+v, want three versions", inherited, moved, detached)
		}
		for _, again := range []struct {
			parent *string
			want   int
		}{{&first, 2}, {nil, 2}, {&second, 3}, {text(""), 4}} {
			if got := propose(again.parent); got.Version != again.want || !got.Deduplicated {
				t.Fatalf("repeated proposal=%+v, want version %d again", got, again.want)
			}
		}
	})

	t.Run("refused links", func(t *testing.T) {
		foreign := newArchiveWorld(t, st, ctx, "parents-foreign")
		elsewhere := parentWorld{st, foreign.as("setup")}.add(t, "")
		root := w.add(t, "")
		middle := w.add(t, root)
		leaf := w.add(t, middle)
		archived := w.add(t, "")
		if err := st.ArchiveRequirement(ctx, archived, requirementConformanceActor, nil); err != nil {
			t.Fatal(err)
		}
		for name, c := range map[string]struct {
			child, parent string
			want          error
		}{
			"missing":           {root, "req-absent", store.ErrNotFound},
			"another workspace": {root, elsewhere, store.ErrNotFound},
			"itself":            {root, root, store.ErrRefusal},
			"its child":         {root, middle, store.ErrRefusal},
			"its descendant":    {root, leaf, store.ErrRefusal},
			"archived":          {root, archived, store.ErrRefusal},
		} {
			before := w.state(t, root, middle, leaf)
			_, err := st.ProposeRequirementVersion(ctx, w.version(c.child, &c.parent))
			requireTyped(t, "propose "+name, err, c.want)
			if got := w.state(t, root, middle, leaf); !reflect.DeepEqual(got, before) {
				t.Fatalf("%s: a refused proposal changed the tree:\n%+v\nwant\n%+v", name, got, before)
			}
		}
		fresh := "req-" + core.NewTaskID()
		for name, c := range map[string]struct {
			parent string
			want   error
		}{"missing": {"req-absent", store.ErrNotFound}, "another workspace": {elsewhere, store.ErrNotFound}, "itself": {fresh, store.ErrRefusal}, "archived": {archived, store.ErrRefusal}} {
			requireTyped(t, "create "+name, w.create(fresh, &c.parent), c.want)
			if _, err := st.GetRequirement(ctx, fresh); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("create %s: a refused creation left the requirement: %v", name, err)
			}
		}
		// The ID and the title of a refused creation stay free.
		if err := w.create(fresh, &root); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a dismissed draft reopens only under a usable parent", func(t *testing.T) {
		draft, parent, absent := "req-"+core.NewTaskID(), w.add(t, ""), "req-absent"
		if err := w.create(draft, &parent); err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.DismissRequirementVersion(ctx, draft, 1); err != nil {
			t.Fatal(err)
		}
		before := w.state(t, draft)
		requireTyped(t, "recreate", w.create(draft, &absent), store.ErrNotFound)
		_, err := st.ProposeRequirementVersion(ctx, w.version(draft, &absent))
		requireTyped(t, "reopen", err, store.ErrNotFound)
		// A dismissed draft is archived, so it is no parent either.
		_, err = st.ProposeRequirementVersion(ctx, w.version(parent, &draft))
		requireTyped(t, "dismissed parent", err, store.ErrRefusal)
		if got := w.state(t, draft); !reflect.DeepEqual(got, before) {
			t.Fatalf("a refused reopening changed the draft:\n%+v\nwant\n%+v", got, before)
		}
		// It never had a confirmed parent, so an omitted parent makes a root.
		if err := w.create(draft, nil); err != nil {
			t.Fatal(err)
		}
		w.want(t, draft, "", parent, "")
	})

	t.Run("a child waits for its draft parent", func(t *testing.T) {
		parent, child := "req-"+core.NewTaskID(), "req-"+core.NewTaskID()
		if err := w.create(parent, nil); err != nil {
			t.Fatal(err)
		}
		if err := w.create(child, &parent); err != nil {
			t.Fatal(err)
		}
		before := w.state(t, parent, child)
		requireTyped(t, "confirm under a draft", w.confirm(child, 1), store.ErrRefusal)
		if got := w.state(t, parent, child); !reflect.DeepEqual(got, before) {
			t.Fatalf("a refused confirmation changed the drafts:\n%+v\nwant\n%+v", got, before)
		}
		if err := w.confirm(parent, 1); err != nil {
			t.Fatal(err)
		}
		if err := w.confirm(child, 1); err != nil {
			t.Fatal(err)
		}
		w.want(t, child, parent, parent)
	})

	t.Run("a later confirmation can close the loop", func(t *testing.T) {
		a, b := w.add(t, ""), w.add(t, "")
		w.propose(t, a, nil)
		up, down := w.propose(t, a, &b), w.propose(t, b, &a)
		if err := w.confirm(b, down.Version); err != nil {
			t.Fatal(err)
		}
		before := w.state(t, a, b)
		requireTyped(t, "confirm the second move", w.confirm(a, up.Version), store.ErrRefusal)
		if got := w.state(t, a, b); !reflect.DeepEqual(got, before) {
			t.Fatalf("a refused confirmation changed the tree:\n%+v\nwant\n%+v", got, before)
		}
	})

	t.Run("a parent archived after the proposal", func(t *testing.T) {
		parent, child := w.add(t, ""), w.add(t, "")
		move := w.propose(t, child, &parent)
		held := w.add(t, parent)
		if err := st.ArchiveRequirement(ctx, parent, requirementConformanceActor, nil); err != nil {
			t.Fatal(err)
		}
		requireTyped(t, "confirm a new link", w.confirm(child, move.Version), store.ErrRefusal)
		// A link that holds already does not block a text revision.
		if err := w.confirm(held, w.propose(t, held, nil).Version); err != nil {
			t.Fatal(err)
		}
		w.want(t, held, parent, parent, parent)
	})

	t.Run("opposite moves at the same moment", func(t *testing.T) {
		for range 5 {
			a, b := w.add(t, ""), w.add(t, "")
			up, down := w.propose(t, a, &b), w.propose(t, b, &a)
			errs := raceArchive(func() error { return w.confirm(a, up.Version) }, func() error { return w.confirm(b, down.Version) })
			if (errs[0] == nil) == (errs[1] == nil) {
				t.Fatalf("results %v and %v, want exactly one confirmed move", errs[0], errs[1])
			}
			if errs[0] == nil {
				w.want(t, a, b, "", b)
				w.want(t, b, "", "", a)
			} else {
				w.want(t, a, "", "", b)
				w.want(t, b, a, "", a)
			}
		}
	})

	t.Run("a task receives every parent up to the root", func(t *testing.T) {
		newTask := func(requirements ...string) string {
			t.Helper()
			id := core.NewTaskID()
			if err := st.CreateTask(ctx, core.Task{ID: id, Workspace: workspace, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskRunning, CreatedAt: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			if len(requirements) > 0 {
				if _, err := st.UpdateTaskContext(ctx, id, store.TaskContextChange{Add: store.TaskContextInput{RequirementIDs: requirements}}); err != nil {
					t.Fatal(err)
				}
			}
			return id
		}
		// check compares the whole delivered set with the confirmed records.
		check := func(name, taskID string, want map[string]int) {
			t.Helper()
			served, err := store.ServedRequirementsForTask(ctx, st, taskID)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			got := map[string]int{}
			for i, requirement := range served.Requirements {
				got[requirement.ID] = requirement.Version
				if i > 0 && served.Requirements[i-1].ID >= requirement.ID {
					t.Fatalf("%s: %s follows %s", name, requirement.ID, served.Requirements[i-1].ID)
				}
				version, err := st.GetRequirementVersion(ctx, requirement.ID, requirement.Version)
				if err != nil {
					t.Fatal(err)
				}
				if requirement.Title != "Tree "+requirement.ID || !reflect.DeepEqual(requirement.Statements, version.Statements) {
					t.Fatalf("%s: delivered %+v, want the text of %+v", name, requirement, version)
				}
			}
			if !reflect.DeepEqual(got, want) || len(served.Requirements) != len(want) {
				t.Fatalf("%s: delivered %v, want %v", name, got, want)
			}
		}
		root := w.add(t, "")
		area := w.add(t, root)
		left, right := w.add(t, area), w.add(t, area)
		w.add(t, left)
		other := w.add(t, "")
		otherChild := w.add(t, other)
		// A mention in the text is no link to another branch.
		revision := w.version(left, nil)
		revision.Content += "\n\nSee " + otherChild + "."
		revision.Statements = []core.RequirementStatement{requirementStatement("REQ-1", "The second text, beside "+otherChild+".")}
		stored, err := st.ProposeRequirementVersion(ctx, revision)
		if err != nil {
			t.Fatal(err)
		}
		if err = w.confirm(left, stored.Version); err != nil {
			t.Fatal(err)
		}

		check("no link", newTask(), map[string]int{})
		check("a flat requirement", newTask(other), map[string]int{other: 1})
		siblings := newTask(left, right)
		check("two children", siblings, map[string]int{left: 2, right: 1, area: 1, root: 1})
		check("an explicit link to another branch", newTask(left, otherChild), map[string]int{left: 2, area: 1, root: 1, otherChild: 1, other: 1})

		// A proposed link is no authority until a person confirms it.
		proposed := newTask()
		if _, err = st.ProposeRequirementServes(ctx, proposed, left, core.RequirementServesPlanning, false); err != nil {
			t.Fatal(err)
		}
		check("a proposed link", proposed, map[string]int{})

		// A move counts only from its confirmation.
		move := w.propose(t, left, &other)
		check("a proposed move", siblings, map[string]int{left: 2, right: 1, area: 1, root: 1})
		if err = w.confirm(left, move.Version); err != nil {
			t.Fatal(err)
		}
		check("a confirmed move", siblings, map[string]int{left: move.Version, other: 1, right: 1, area: 1, root: 1})

		// An archived parent stays in the chain and shows its state, and its
		// successor does not join.
		if err = st.ArchiveRequirement(ctx, area, requirementConformanceActor, []string{otherChild}); err != nil {
			t.Fatal(err)
		}
		held := newTask(right)
		check("an archived parent", held, map[string]int{right: 1, area: 1, root: 1})
		served, err := store.ServedRequirementsForTask(ctx, st, held)
		if err != nil {
			t.Fatal(err)
		}
		for _, requirement := range served.Requirements {
			var successors []string
			if requirement.ID == area {
				successors = []string{otherChild}
			}
			if requirement.Archived != (requirement.ID == area) || !slices.Equal(requirement.SupersededBy, successors) {
				t.Fatalf("delivered %+v, want only %s archived with its successor", requirement, area)
			}
		}

		// The limit counts parents, and a set over it delivers nothing.
		const limit = 8
		leaf := w.add(t, "")
		for range limit - 1 {
			leaf = w.add(t, leaf)
		}
		served, err = store.ServedRequirementsForTask(ctx, st, newTask(leaf), limit)
		if err != nil || len(served.Requirements) != limit {
			t.Fatalf("a chain at the limit delivered %d requirements: %v", len(served.Requirements), err)
		}
		var budget *store.AuthorityBudgetError
		served, err = store.ServedRequirementsForTask(ctx, st, newTask(w.add(t, leaf)), limit)
		if !errors.As(err, &budget) || budget.Limit != limit || len(served.Requirements) != 0 {
			t.Fatalf("a chain over the limit delivered %+v: %v", served.Requirements, err)
		}
	})

	t.Run("a drift amendment keeps the parent", func(t *testing.T) {
		x := newDriftAmendmentFixture(t, factory)
		tree := parentWorld{x.st, x.ctx}
		parent := tree.add(t, "")
		current, err := x.st.GetRequirementVersion(x.ctx, x.requirement.ID, 1)
		if err != nil {
			t.Fatal(err)
		}
		move := core.RequirementVersion{RequirementID: x.requirement.ID, Content: current.Content, Statements: current.Statements, Origin: core.RequirementOriginOperator, ParentID: parent}
		if move, err = x.st.ProposeRequirementVersion(x.ctx, move); err != nil {
			t.Fatal(err)
		}
		if err = tree.confirm(x.requirement.ID, move.Version); err != nil {
			t.Fatal(err)
		}
		drift := x.recordDrift(t, true)
		if _, err = x.monitor.ResolveDrift(x.ctx, drift.ID, "requirements_amended", x.requirement.ID); err != nil {
			t.Fatal(err)
		}
		amendment, err := x.st.GetRequirementVersion(x.ctx, x.requirement.ID, move.Version+1)
		if err != nil || amendment.Origin != core.RequirementOriginDriftAmendment || amendment.ParentID != parent {
			t.Fatalf("amendment=%+v err=%v, want parent %s", amendment, err, parent)
		}
	})
}
