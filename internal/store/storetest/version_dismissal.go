package storetest

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// draftView is the part of a requirement or System Design that the dismissed
// draft cases compare.
type draftView struct {
	id, slug, title, category, reason, note, archivedBy string
	current                                             int
	archived                                            bool
	successors                                          int
	archivedAt                                          bool
}

type draftVersionView struct {
	number               int
	content              string
	confirmed, dismissed bool
}

// draftTier drives one document tier through the shared cases.
type draftTier struct {
	name         string
	slugConflict error
	exists       func(error) bool
	archived     func(error) bool
	create       func(ctx context.Context, id, title, category, content string) (draftView, int, error)
	// createAt creates a document under an explicit slug.
	createAt func(ctx context.Context, id, title, slug, content string) error
	// recreate sends the stored document back to the creation with new text.
	recreate func(ctx context.Context, id, content string) (draftView, int, error)
	propose  func(ctx context.Context, id, content string) (int, error)
	confirm  func(ctx context.Context, id string, version int) error
	dismiss  func(ctx context.Context, id string, version int) error
	archive  func(ctx context.Context, id string) error
	restore  func(ctx context.Context, id string) error
	get      func(ctx context.Context, id string) (draftView, error)
	listed   func(ctx context.Context) ([]string, error)
	versions func(ctx context.Context, id string) ([]draftVersionView, error)
	events   func(ctx context.Context, id string) ([]core.Event, error)
}

func draftErrorAs[T error](err error) bool {
	var want T
	return errors.As(err, &want)
}

func requirementDraftTier(st store.Store) draftTier {
	statements := []core.RequirementStatement{requirementStatement("REQ-1", "A draft can be tried again.")}
	version := func(id, content string) core.RequirementVersion {
		return core.RequirementVersion{RequirementID: id, Content: content, Statements: statements, Origin: core.RequirementOriginOperator}
	}
	view := func(d core.Requirement) draftView {
		return draftView{id: d.ID, slug: d.Slug, title: d.Title, reason: d.ArchiveReason, note: d.ArchiveNote, archivedBy: d.ArchivedBy, current: d.CurrentVersion, archived: d.Archived, successors: len(d.SupersededBy), archivedAt: !d.ArchivedAt.IsZero()}
	}
	return draftTier{
		name: "requirement", slugConflict: store.ErrRequirementSlugConflict,
		exists: draftErrorAs[*store.RequirementExistsError], archived: draftErrorAs[*store.RequirementArchivedError],
		create: func(ctx context.Context, id, title, _, content string) (draftView, int, error) {
			document, first, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Title: title}, version(id, content))
			return view(document), first.Version, err
		},
		createAt: func(ctx context.Context, id, title, slug, content string) error {
			_, _, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Title: title, Slug: slug}, version(id, content))
			return err
		},
		recreate: func(ctx context.Context, id, content string) (draftView, int, error) {
			stored, err := st.GetRequirement(ctx, id)
			if err != nil {
				return draftView{}, 0, err
			}
			// A caller can hold successor links from an earlier archive too.
			stored.SupersededBy = []string{"successor"}
			document, next, err := st.CreateRequirement(ctx, stored, version(id, content))
			return view(document), next.Version, err
		},
		propose: func(ctx context.Context, id, content string) (int, error) {
			next, err := st.ProposeRequirementVersion(ctx, version(id, content))
			return next.Version, err
		},
		confirm: func(ctx context.Context, id string, number int) error {
			_, _, err := st.ConfirmRequirementVersion(ctx, id, number)
			return err
		},
		dismiss: func(ctx context.Context, id string, number int) error {
			_, _, err := st.DismissRequirementVersion(ctx, id, number)
			return err
		},
		archive: func(ctx context.Context, id string) error {
			return st.ArchiveRequirement(ctx, id, requirementConformanceActor, nil)
		},
		restore: func(ctx context.Context, id string) error {
			return st.RestoreRequirement(ctx, id, requirementConformanceActor)
		},
		get: func(ctx context.Context, id string) (draftView, error) {
			document, err := st.GetRequirement(ctx, id)
			return view(document), err
		},
		listed: func(ctx context.Context) ([]string, error) {
			documents, err := st.ListRequirements(ctx, false)
			var ids []string
			for _, document := range documents {
				ids = append(ids, document.ID)
			}
			return ids, err
		},
		versions: func(ctx context.Context, id string) ([]draftVersionView, error) {
			versions, err := st.ListRequirementVersions(ctx, id)
			var out []draftVersionView
			for _, v := range versions {
				out = append(out, draftVersionView{v.Version, v.Content, v.Confirmed, v.Retired})
			}
			return out, err
		},
		events: st.ListRequirementEvents,
	}
}

func designDraftTier(st store.Store) draftTier {
	version := func(id, content string) core.SystemDesignVersion {
		content += "\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/drafts/**\n```"
		return core.SystemDesignVersion{DocumentID: id, Content: content, Origin: core.SystemDesignOriginOperator}
	}
	view := func(d core.SystemDesign) draftView {
		return draftView{id: d.ID, slug: d.Slug, title: d.Title, category: d.Category, reason: d.ArchiveReason, note: d.ArchiveNote, archivedBy: d.ArchivedBy, current: d.CurrentVersion, archived: d.Archived, successors: len(d.SupersededBy), archivedAt: !d.ArchivedAt.IsZero()}
	}
	return draftTier{
		name: "system design", slugConflict: store.ErrSystemDesignSlugConflict,
		exists:   func(err error) bool { return errors.Is(err, store.ErrSystemDesignIDConflict) },
		archived: draftErrorAs[*store.SystemDesignArchivedError],
		create: func(ctx context.Context, id, title, category, content string) (draftView, int, error) {
			document, first, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: id, Title: title, Category: category}, version(id, content))
			return view(document), first.Version, err
		},
		createAt: func(ctx context.Context, id, title, slug, content string) error {
			_, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: id, Title: title, Slug: slug, Category: "Architecture"}, version(id, content))
			return err
		},
		recreate: func(ctx context.Context, id, content string) (draftView, int, error) {
			stored, err := st.GetSystemDesign(ctx, id)
			if err != nil {
				return draftView{}, 0, err
			}
			// A caller can hold successor links from an earlier archive too.
			stored.SupersededBy = []string{"successor"}
			document, next, err := st.CreateSystemDesign(ctx, stored, version(id, content))
			return view(document), next.Version, err
		},
		propose: func(ctx context.Context, id, content string) (int, error) {
			next, err := st.ProposeSystemDesignVersion(ctx, version(id, content))
			return next.Version, err
		},
		confirm: func(ctx context.Context, id string, number int) error {
			_, _, err := st.ConfirmSystemDesignVersion(ctx, id, number)
			return err
		},
		dismiss: func(ctx context.Context, id string, number int) error {
			_, _, err := st.DismissSystemDesignVersion(ctx, id, number)
			return err
		},
		archive: func(ctx context.Context, id string) error {
			return st.ArchiveSystemDesign(ctx, id, requirementConformanceActor, nil)
		},
		restore: func(ctx context.Context, id string) error {
			return st.RestoreSystemDesign(ctx, id, requirementConformanceActor)
		},
		get: func(ctx context.Context, id string) (draftView, error) {
			document, err := st.GetSystemDesign(ctx, id)
			return view(document), err
		},
		listed: func(ctx context.Context) ([]string, error) {
			documents, err := st.ListSystemDesigns(ctx, false)
			var ids []string
			for _, document := range documents {
				ids = append(ids, document.ID)
			}
			return ids, err
		},
		versions: func(ctx context.Context, id string) ([]draftVersionView, error) {
			versions, err := st.ListSystemDesignVersions(ctx, id)
			var out []draftVersionView
			for _, v := range versions {
				out = append(out, draftVersionView{v.Version, v.Content, v.Confirmed, v.Dismissed})
			}
			return out, err
		},
		events: st.ListSystemDesignEvents,
	}
}

// runDismissedDraftReuse proves that a document whose never-confirmed draft was
// dismissed holds neither its ID nor its title slug, and that every other
// archived document still waits for a restore.
func runDismissedDraftReuse(t *testing.T, factory RequirementFactory) {
	st, base, _ := newRequirementFixture(t, factory)
	noted, err := store.WithDocumentDismissalNote(base, "Try again")
	requireOK(t, err)
	for _, tier := range []draftTier{requirementDraftTier(st), designDraftTier(st)} {
		// dismissed creates a document and dismisses its only proposal.
		dismissed := func(t *testing.T, title string) string {
			t.Helper()
			id := "design-" + core.NewTaskID()
			_, number, err := tier.create(base, id, title, "Architecture", "# "+title)
			requireOK(t, err)
			if number != 1 {
				t.Fatalf("first version=%d", number)
			}
			requireOK(t, tier.dismiss(noted, id, 1))
			return id
		}
		// reopened checks the live document and its complete history.
		reopened := func(t *testing.T, id, title, slug string, contents ...string) {
			t.Helper()
			got, err := tier.get(base, id)
			requireOK(t, err)
			if got.archived || got.reason != "" || got.note != "" || got.archivedBy != "" || got.archivedAt || got.successors != 0 || got.current != 0 || got.title != title || got.slug != slug {
				t.Fatalf("reopened document=%+v, want live %q with slug %q", got, title, slug)
			}
			ids, err := tier.listed(base)
			requireOK(t, err)
			if !slices.Contains(ids, id) {
				t.Fatalf("active list %v lacks reopened %s", ids, id)
			}
			versions, err := tier.versions(base, id)
			requireOK(t, err)
			if len(versions) != len(contents) {
				t.Fatalf("history=%+v, want %d versions", versions, len(contents))
			}
			for i, version := range versions {
				if version.number != i+1 || !strings.HasPrefix(version.content, contents[i]) || version.confirmed || version.dismissed != (i < len(contents)-1) {
					t.Fatalf("version %d=%+v, want %q", i+1, version, contents[i])
				}
			}
			events, err := tier.events(base, id)
			requireOK(t, err)
			kinds := map[string]int{}
			for _, event := range events {
				kinds[event.Kind]++
			}
			prefix := map[string]string{"requirement": "requirement.", "system design": "system_design."}[tier.name]
			if kinds[prefix+"created"] != 1 || kinds[prefix+"version_proposed"] != len(contents) || kinds[prefix+"archived"] != len(contents)-1 || kinds[prefix+"restored"] != 0 {
				t.Fatalf("event kinds=%v", kinds)
			}
		}

		t.Run(tier.name+" dismissal archives and refuses restore", func(t *testing.T) {
			title := "Archived " + core.NewTaskID()
			id := dismissed(t, title)
			got, err := tier.get(base, id)
			requireOK(t, err)
			if !got.archived || got.reason != core.ArchiveReasonOnlyProposalDismissed || got.note != "Try again" {
				t.Fatalf("dismissed document=%+v", got)
			}
			ids, err := tier.listed(base)
			requireOK(t, err)
			if slices.Contains(ids, id) {
				t.Fatalf("active list holds dismissed %s", id)
			}
			requireArchiveError[*store.DocumentRestoreConflict](t, "restore", tier.restore(base, id))
			versions, err := tier.versions(base, id)
			requireOK(t, err)
			if len(versions) != 1 || !versions[0].dismissed {
				t.Fatalf("history=%+v", versions)
			}
		})

		t.Run(tier.name+" create reopens the same ID", func(t *testing.T) {
			title := "Created again " + core.NewTaskID()
			id := dismissed(t, title)
			renamed := title + " better"
			got, number, err := tier.create(base, id, renamed, "Feature design", "# "+renamed)
			requireOK(t, err)
			if number != 2 || got.archived || got.title != renamed {
				t.Fatalf("created=%+v version=%d", got, number)
			}
			reopened(t, id, renamed, core.RequirementSlug(renamed), "# "+title, "# "+renamed)
			if stored, err := tier.get(base, id); err != nil || stored.category != got.category || (tier.name == "system design" && stored.category != "Feature design") {
				t.Fatalf("category=%q err=%v", stored.category, err)
			}
			if _, _, err = tier.create(base, id, renamed, "Architecture", "# "+renamed); !tier.exists(err) {
				t.Fatalf("create on the reopened document: err=%v, want the ID conflict", err)
			}
			// The reopened draft can be dismissed, tried again and confirmed.
			requireOK(t, tier.dismiss(base, id, 2))
			number, err = tier.propose(base, id, "# "+renamed)
			requireOK(t, err)
			if number != 3 {
				t.Fatalf("third version=%d", number)
			}
			requireOK(t, tier.confirm(base, id, 3))
			if stored, err := tier.get(base, id); err != nil || stored.current != 3 || stored.archived {
				t.Fatalf("confirmed=%+v err=%v", stored, err)
			}
		})

		t.Run(tier.name+" proposal reopens the document", func(t *testing.T) {
			title := "Proposed again " + core.NewTaskID()
			id := dismissed(t, title)
			number, err := tier.propose(base, id, "# "+title+"\n\nBetter text.")
			requireOK(t, err)
			if number != 2 {
				t.Fatalf("version=%d, want 2", number)
			}
			reopened(t, id, title, core.RequirementSlug(title), "# "+title, "# "+title+"\n\nBetter text.")

			renamed := "Renamed " + title
			other := dismissed(t, title+" other")
			_, err = tier.propose(base, other, "# "+renamed)
			requireOK(t, err)
			reopened(t, other, renamed, core.RequirementSlug(renamed), "# "+title+" other", "# "+renamed)
		})

		t.Run(tier.name+" another document takes the slug", func(t *testing.T) {
			title := "Shared " + core.NewTaskID()
			slug := core.RequirementSlug(title)
			first := dismissed(t, title)
			second := "design-" + core.NewTaskID()
			got, number, err := tier.create(base, second, title, "Architecture", "# "+title)
			requireOK(t, err)
			if number != 1 || got.slug != slug {
				t.Fatalf("second=%+v version=%d, want slug %q", got, number, slug)
			}
			moved, err := tier.get(base, first)
			requireOK(t, err)
			if !moved.archived || moved.title != title || moved.slug != core.ReleasedDraftSlug(slug, first, 1) {
				t.Fatalf("dismissed holder=%+v", moved)
			}
			// The live document keeps the slug against the older draft.
			if _, err = tier.propose(base, first, "# "+title); !errors.Is(err, tier.slugConflict) {
				t.Fatalf("propose under a held slug: err=%v", err)
			}
			if _, _, err = tier.create(base, first, title, "Architecture", "# "+title); !errors.Is(err, tier.slugConflict) || tier.exists(err) {
				t.Fatalf("create under a held slug: err=%v, want only the slug conflict", err)
			}
			if after, err := tier.get(base, first); err != nil || after != moved {
				t.Fatalf("refused reopening changed the draft: %+v err=%v", after, err)
			}
			// Once the second draft is dismissed too, the first takes it back.
			requireOK(t, tier.dismiss(base, second, 1))
			_, err = tier.propose(base, first, "# "+title)
			requireOK(t, err)
			reopened(t, first, title, slug, "# "+title, "# "+title)
		})

		t.Run(tier.name+" create accepts the document it reopens", func(t *testing.T) {
			title := "Sent back " + core.NewTaskID()
			id := dismissed(t, title)
			got, number, err := tier.recreate(base, id, "# "+title+"\n\nBetter text.")
			requireOK(t, err)
			stored, err := tier.get(base, id)
			requireOK(t, err)
			if number != 2 || got != stored {
				t.Fatalf("version=%d returned=%+v stored=%+v, want version 2 and one state", number, got, stored)
			}
			reopened(t, id, title, core.RequirementSlug(title), "# "+title, "# "+title+"\n\nBetter text.")
			if _, _, err = tier.recreate(base, id, "# "+title); !tier.exists(err) {
				t.Fatalf("second create: err=%v, want the ID conflict", err)
			}

			// A draft that lost its slug does not ask for the placeholder.
			taker := "design-" + core.NewTaskID()
			requireOK(t, tier.dismiss(base, id, 2))
			_, _, err = tier.create(base, taker, title, "Architecture", "# "+title)
			requireOK(t, err)
			if _, _, err = tier.recreate(base, id, "# "+title); !errors.Is(err, tier.slugConflict) {
				t.Fatalf("create with a placeholder slug: err=%v, want the slug conflict", err)
			}
		})

		t.Run(tier.name+" release skips a taken placeholder slug", func(t *testing.T) {
			title := "Crowded " + strings.Repeat("long ", 12) + core.NewTaskID()
			slug := core.RequirementSlug(title)
			first := dismissed(t, title)
			taken := map[string]string{}
			for ordinal := 1; ordinal <= 2; ordinal++ {
				id := "design-" + core.NewTaskID()
				taken[id] = core.ReleasedDraftSlug(slug, first, ordinal)
				requireOK(t, tier.createAt(base, id, "Holder "+id, taken[id], "# Holder "+id))
			}
			second := "design-" + core.NewTaskID()
			got, _, err := tier.create(base, second, title, "Architecture", "# "+title)
			requireOK(t, err)
			if got.slug != slug {
				t.Fatalf("second=%+v, want slug %q", got, slug)
			}
			taken[first], taken[second] = core.ReleasedDraftSlug(slug, first, 3), slug
			for id, want := range taken {
				if stored, err := tier.get(base, id); err != nil || stored.slug != want || len(want) > 80 {
					t.Fatalf("%s slug=%q err=%v, want %q", id, stored.slug, err, want)
				}
			}
			// The placeholder still gives way to the title once it is free.
			requireOK(t, tier.dismiss(base, second, 1))
			_, err = tier.propose(base, first, "# "+title)
			requireOK(t, err)
			reopened(t, first, title, slug, "# "+title, "# "+title)
		})

		t.Run(tier.name+" one of two creations reopens the draft", func(t *testing.T) {
			title := "Raced " + core.NewTaskID()
			id := dismissed(t, title)
			create := func() error {
				_, _, err := tier.create(base, id, title, "Architecture", "# "+title)
				return err
			}
			errs := raceArchive(create, create)
			if errs[0] != nil {
				errs[0], errs[1] = errs[1], errs[0]
			}
			if errs[0] != nil || !tier.exists(errs[1]) {
				t.Fatalf("race: %v and %v, want one success and one ID conflict", errs[0], errs[1])
			}
			reopened(t, id, title, core.RequirementSlug(title), "# "+title, "# "+title)
		})

		t.Run(tier.name+" two drafts swap titles at the same moment", func(t *testing.T) {
			for round := 0; round < 5; round++ {
				one, two := "One "+core.NewTaskID(), "Two "+core.NewTaskID()
				first, second := dismissed(t, one), dismissed(t, two)
				rename := func(id, title string) func() error {
					return func() error { _, err := tier.propose(base, id, "# "+title); return err }
				}
				if errs := raceArchive(rename(first, two), rename(second, one)); errs[0] != nil || errs[1] != nil {
					t.Fatalf("round %d: %v and %v, want both reopened", round, errs[0], errs[1])
				}
				reopened(t, first, two, core.RequirementSlug(two), "# "+one, "# "+two)
				reopened(t, second, one, core.RequirementSlug(one), "# "+two, "# "+one)
			}
		})

		t.Run(tier.name+" confirmed document stays blocked until restore", func(t *testing.T) {
			title := "Confirmed " + core.NewTaskID()
			id := "design-" + core.NewTaskID()
			_, _, err := tier.create(base, id, title, "Architecture", "# "+title)
			requireOK(t, err)
			requireOK(t, tier.confirm(base, id, 1))
			requireOK(t, tier.archive(base, id))
			if _, err = tier.propose(base, id, "# "+title); !tier.archived(err) {
				t.Fatalf("propose on an archived document: err=%v", err)
			}
			if _, _, err = tier.create(base, id, title, "Architecture", "# "+title); !tier.exists(err) {
				t.Fatalf("create on an archived document: err=%v", err)
			}
			if _, _, err = tier.create(base, "design-"+core.NewTaskID(), title, "Architecture", "# "+title); !errors.Is(err, tier.slugConflict) {
				t.Fatalf("slug of an archived document: err=%v", err)
			}
			requireOK(t, tier.restore(base, id))
			number, err := tier.propose(base, id, "# "+title)
			requireOK(t, err)
			if number != 2 {
				t.Fatalf("version after restore=%d", number)
			}
		})

		t.Run(tier.name+" archived by a person before confirmation stays blocked", func(t *testing.T) {
			title := "Shelved " + core.NewTaskID()
			id := "design-" + core.NewTaskID()
			_, _, err := tier.create(base, id, title, "Architecture", "# "+title)
			requireOK(t, err)
			requireOK(t, tier.archive(base, id))
			if _, err = tier.propose(base, id, "# "+title); !tier.archived(err) {
				t.Fatalf("propose on a shelved document: err=%v", err)
			}
		})
	}

	t.Run("dismissed statement numbers are free beside a pending version", func(t *testing.T) {
		id := "req-" + core.NewTaskID()
		numbered := func(statements ...core.RequirementStatement) core.RequirementVersion {
			return core.RequirementVersion{RequirementID: id, Content: "# Beside " + id, Statements: statements, Origin: core.RequirementOriginOperator}
		}
		_, _, err := st.CreateRequirement(base, core.Requirement{ID: id, Title: "Beside " + id}, numbered(criterionStatement("REQ-1", "Dismissed.", "AC-1.1")))
		requireOK(t, err)
		_, err = st.ProposeRequirementVersion(base, numbered(criterionStatement("REQ-5", "Pending.", "AC-5.5")))
		requireOK(t, err)
		_, _, err = st.DismissRequirementVersion(base, id, 1)
		requireOK(t, err)
		third, err := st.ProposeRequirementVersion(base, numbered(criterionStatement("REQ-1", "Used again.", "AC-1.1")))
		if err != nil || third.Version != 3 {
			t.Fatalf("dismissed number beside a pending version: version=%d err=%v", third.Version, err)
		}
		// A pending version still bounds a number that no version used.
		if _, err = st.ProposeRequirementVersion(base, numbered(requirementStatement("REQ-4", "Never used."))); !errors.Is(err, store.ErrRefusal) {
			t.Fatalf("unused number below a pending one: err=%v, want a refusal", err)
		}
	})

	t.Run("dismissed statement numbers are free until a confirmation", func(t *testing.T) {
		numbered := func(id string, statements ...core.RequirementStatement) core.RequirementVersion {
			return core.RequirementVersion{RequirementID: id, Content: "# Numbers " + id, Statements: statements, Origin: core.RequirementOriginOperator}
		}
		id := "req-" + core.NewTaskID()
		_, _, err := st.CreateRequirement(base, core.Requirement{ID: id, Title: "Numbers " + id}, numbered(id,
			criterionStatement("REQ-1", "First meaning.", "AC-1.3"), requirementStatement("REQ-5", "Later number.")))
		requireOK(t, err)
		_, _, err = st.DismissRequirementVersion(base, id, 1)
		requireOK(t, err)
		// Both new numbers are below the highest that the dismissed draft used.
		second, err := st.ProposeRequirementVersion(base, numbered(id,
			criterionStatement("REQ-1", "Second meaning.", "AC-1.1"), requirementStatement("REQ-2", "Lower number.")))
		requireOK(t, err)
		document, err := st.GetRequirement(base, id)
		requireOK(t, err)
		if second.Version != 2 || document.StatementHighWaterMark != 5 {
			t.Fatalf("version=%d mark=%d, want 2 and 5", second.Version, document.StatementHighWaterMark)
		}
		_, _, err = st.ConfirmRequirementVersion(base, id, 2)
		requireOK(t, err)
		_, err = st.ProposeRequirementVersion(base, numbered(id, requirementStatement("REQ-1", "Second meaning."), requirementStatement("REQ-4", "A number below the mark.")))
		if !errors.Is(err, store.ErrRefusal) {
			t.Fatalf("number below the mark after a confirmation: err=%v, want a refusal", err)
		}
	})
}

func criterionStatement(id, text, criterion string) core.RequirementStatement {
	statement := requirementStatement(id, text)
	statement.AcceptanceCriteria = []core.AcceptanceCriterion{{ID: criterion, Statement: "The system shall " + text}}
	return statement
}
