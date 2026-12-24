package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// documentCategoryState is everything a category change must leave alone,
// plus the category it moves.
type documentCategoryState struct {
	category       string
	updatedAt      time.Time
	currentVersion int
}

// documentCategoryTier adapts the requirement and System Design APIs to the
// shared category cases.
type documentCategoryTier struct {
	name, kind, idKey string
	set               func(context.Context, store.Store, string, string) (string, bool, error)
	get               func(context.Context, store.Store, string) (documentCategoryState, error)
	events            func(context.Context, store.Store, string) ([]core.Event, error)
	archive           func(context.Context, store.Store, string) error
}

func documentCategoryTiers() []documentCategoryTier {
	return []documentCategoryTier{
		{
			name: "requirement", kind: store.RequirementCategoryChangedEvent, idKey: "requirement_id",
			set: func(ctx context.Context, st store.Store, id, category string) (string, bool, error) {
				document, changed, err := st.SetRequirementCategory(ctx, id, category, requirementConformanceActor)
				return document.Category, changed, err
			},
			get: func(ctx context.Context, st store.Store, id string) (documentCategoryState, error) {
				document, err := st.GetRequirement(ctx, id)
				return documentCategoryState{document.Category, document.UpdatedAt, document.CurrentVersion}, err
			},
			events: func(ctx context.Context, st store.Store, id string) ([]core.Event, error) {
				return st.ListRequirementEvents(ctx, id)
			},
			archive: func(ctx context.Context, st store.Store, id string) error {
				return st.ArchiveRequirement(ctx, id, requirementConformanceActor, nil)
			},
		},
		{
			name: "system design", kind: store.SystemDesignCategoryChangedEvent, idKey: "document_id",
			set: func(ctx context.Context, st store.Store, id, category string) (string, bool, error) {
				document, changed, err := st.SetSystemDesignCategory(ctx, id, category, requirementConformanceActor)
				return document.Category, changed, err
			},
			get: func(ctx context.Context, st store.Store, id string) (documentCategoryState, error) {
				document, err := st.GetSystemDesign(ctx, id)
				return documentCategoryState{document.Category, document.UpdatedAt, document.CurrentVersion}, err
			},
			events: func(ctx context.Context, st store.Store, id string) ([]core.Event, error) {
				return st.ListSystemDesignEvents(ctx, id)
			},
			archive: func(ctx context.Context, st store.Store, id string) error {
				return st.ArchiveSystemDesign(ctx, id, requirementConformanceActor, nil)
			},
		},
	}
}

// runDocumentCategoryConformance proves that every backend stores a category
// on both document kinds, records each change once, and changes nothing else.
func runDocumentCategoryConformance(t *testing.T, factory RequirementFactory) {
	t.Helper()
	statements := []core.RequirementStatement{{ID: "REQ-1", Statement: "Group the document."}}
	governs := "\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```"
	createRequirement := func(t *testing.T, ctx context.Context, st store.Store, category string) core.Requirement {
		t.Helper()
		id := "req-category-" + core.NewTaskID()
		document, _, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Title: id, Category: category}, core.RequirementVersion{Content: "# " + id, Origin: core.RequirementOriginOperator, Statements: statements})
		requireOK(t, err)
		return document
	}
	createDesign := func(t *testing.T, ctx context.Context, st store.Store, category string) core.SystemDesign {
		t.Helper()
		id := "design-category-" + core.NewTaskID()
		document, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: id, Title: id, Category: category}, core.SystemDesignVersion{Content: "# " + id + governs, Origin: core.SystemDesignOriginOperator})
		requireOK(t, err)
		return document
	}
	requireState := func(t *testing.T, ctx context.Context, st store.Store, tier documentCategoryTier, id string, want documentCategoryState) {
		t.Helper()
		got, err := tier.get(ctx, st, id)
		requireOK(t, err)
		if got.category != want.category || got.currentVersion != want.currentVersion || !got.updatedAt.Equal(want.updatedAt) {
			t.Fatalf("%s state=%+v, want %+v", tier.name, got, want)
		}
	}
	listEvents := func(t *testing.T, ctx context.Context, st store.Store, tier documentCategoryTier, id string) []core.Event {
		t.Helper()
		events, err := tier.events(ctx, st, id)
		requireOK(t, err)
		return events
	}
	categoryEvents := func(t *testing.T, ctx context.Context, st store.Store, tier documentCategoryTier, id string) []core.Event {
		t.Helper()
		return slices.DeleteFunc(listEvents(t, ctx, st, tier, id), func(event core.Event) bool { return event.Kind != tier.kind })
	}
	requireEvent := func(t *testing.T, event core.Event, tier documentCategoryTier, workspace, id, old, updated string) {
		t.Helper()
		var payload map[string]any
		requireOK(t, json.Unmarshal(event.Payload, &payload))
		want := map[string]any{"workspace_id": workspace, tier.idKey: id, "old_category": old, "new_category": updated, "changed_by": requirementConformanceActor}
		if !reflect.DeepEqual(payload, want) || event.ActorID != requirementConformanceActor || event.TaskID != "" {
			t.Fatalf("category event actor=%q task=%q payload=%v, want %v", event.ActorID, event.TaskID, payload, want)
		}
	}

	t.Run("requirement category is stored on create and stays optional", func(t *testing.T) {
		st, ctx, _ := newRequirementFixture(t, factory)
		categorized := createRequirement(t, ctx, st, "  Billing ")
		plain := createRequirement(t, ctx, st, "")
		if categorized.Category != "Billing" || plain.Category != "" {
			t.Fatalf("created categories=%q and %q", categorized.Category, plain.Category)
		}
		listed, err := st.ListRequirements(ctx, false)
		requireOK(t, err)
		stored := map[string]string{}
		for _, document := range listed {
			stored[document.ID] = document.Category
		}
		if !reflect.DeepEqual(stored, map[string]string{categorized.ID: "Billing", plain.ID: ""}) {
			t.Fatalf("listed categories=%v", stored)
		}
		read, err := st.GetRequirement(ctx, categorized.ID)
		requireOK(t, err)
		if read.Category != "Billing" {
			t.Fatalf("read category=%q", read.Category)
		}
	})

	t.Run("category change records one event and changes nothing else", func(t *testing.T) {
		st, ctx, workspace := newRequirementFixture(t, factory)
		requirement := createRequirement(t, ctx, st, "")
		_, _, err := st.ConfirmRequirementVersion(ctx, requirement.ID, 1)
		requireOK(t, err)
		design := createDesign(t, ctx, st, "Architecture")
		_, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, 1)
		requireOK(t, err)
		governing, err := st.GetSystemDesignVersion(ctx, design.ID, 1)
		requireOK(t, err)

		taskID := core.NewTaskID()
		requireOK(t, st.CreateTaskWithDependenciesAndContext(ctx, core.Task{ID: taskID, Workspace: workspace, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + taskID, State: core.TaskRunning, CreatedAt: time.Now().UTC()},
			nil, store.TaskContextInput{RequirementIDs: []string{requirement.ID}, DesignIDs: []string{design.ID}}))
		pins, err := store.TaskContextForTask(ctx, st, taskID)
		requireOK(t, err)
		proposals, err := st.ListPendingProposals(ctx)
		requireOK(t, err)

		ids := map[string]string{"requirement": requirement.ID, "system design": design.ID}
		previous := map[string]string{"requirement": "", "system design": "Architecture"}
		for _, tier := range documentCategoryTiers() {
			id, old := ids[tier.name], previous[tier.name]
			before, err := tier.get(ctx, st, id)
			requireOK(t, err)
			history := len(listEvents(t, ctx, st, tier, id))

			category, changed, err := tier.set(ctx, st, id, " Tracking ")
			requireOK(t, err)
			if category != "Tracking" || !changed {
				t.Fatalf("%s change returned category=%q changed=%t", tier.name, category, changed)
			}
			want := before
			want.category = "Tracking"
			requireState(t, ctx, st, tier, id, want)
			events := categoryEvents(t, ctx, st, tier, id)
			if len(events) != 1 || len(listEvents(t, ctx, st, tier, id)) != history+1 {
				t.Fatalf("%s change events=%+v, want one added event", tier.name, events)
			}
			requireEvent(t, events[0], tier, workspace, id, old, "Tracking")

			category, changed, err = tier.set(ctx, st, id, "Tracking  ")
			requireOK(t, err)
			if category != "Tracking" || changed {
				t.Fatalf("%s repeat returned category=%q changed=%t", tier.name, category, changed)
			}
			requireState(t, ctx, st, tier, id, want)
			if got := len(listEvents(t, ctx, st, tier, id)); got != history+1 {
				t.Fatalf("%s repeat left %d events, want %d", tier.name, got, history+1)
			}
		}

		unchanged, err := st.GetSystemDesignVersion(ctx, design.ID, 1)
		requireOK(t, err)
		if !reflect.DeepEqual(unchanged.Governs, governing.Governs) || unchanged.Content != governing.Content {
			t.Fatalf("design version changed: %+v", unchanged)
		}
		after, err := store.TaskContextForTask(ctx, st, taskID)
		requireOK(t, err)
		if !reflect.DeepEqual(after, pins) {
			t.Fatalf("task pins=%+v, want %+v", after, pins)
		}
		pending, err := st.ListPendingProposals(ctx)
		requireOK(t, err)
		if len(pending) != len(proposals) {
			t.Fatalf("category change added a proposal: %+v", pending)
		}
	})

	t.Run("requirement category clears and design category cannot", func(t *testing.T) {
		st, ctx, workspace := newRequirementFixture(t, factory)
		tiers := documentCategoryTiers()
		requirement := createRequirement(t, ctx, st, "Billing")
		category, changed, err := tiers[0].set(ctx, st, requirement.ID, "  ")
		requireOK(t, err)
		if category != "" || !changed {
			t.Fatalf("clear returned category=%q changed=%t", category, changed)
		}
		cleared, err := tiers[0].get(ctx, st, requirement.ID)
		requireOK(t, err)
		if cleared.category != "" {
			t.Fatalf("cleared requirement kept %q", cleared.category)
		}
		events := categoryEvents(t, ctx, st, tiers[0], requirement.ID)
		if len(events) != 1 {
			t.Fatalf("clear events=%+v", events)
		}
		requireEvent(t, events[0], tiers[0], workspace, requirement.ID, "Billing", "")

		design := createDesign(t, ctx, st, "Architecture")
		before, err := tiers[1].get(ctx, st, design.ID)
		requireOK(t, err)
		history := len(listEvents(t, ctx, st, tiers[1], design.ID))
		for _, value := range []string{"", "   "} {
			if _, changed, err = tiers[1].set(ctx, st, design.ID, value); !errors.Is(err, store.ErrInvalidCategory) || changed {
				t.Fatalf("empty design category %q: changed=%t err=%v", value, changed, err)
			}
		}
		requireState(t, ctx, st, tiers[1], design.ID, before)
		if got := len(listEvents(t, ctx, st, tiers[1], design.ID)); got != history {
			t.Fatalf("refused change left %d events, want %d", got, history)
		}
	})

	t.Run("archived documents change category", func(t *testing.T) {
		st, ctx, _ := newRequirementFixture(t, factory)
		ids := []string{createRequirement(t, ctx, st, "").ID, createDesign(t, ctx, st, "Architecture").ID}
		for index, tier := range documentCategoryTiers() {
			requireOK(t, tier.archive(ctx, st, ids[index]))
			before, err := tier.get(ctx, st, ids[index])
			requireOK(t, err)
			_, changed, err := tier.set(ctx, st, ids[index], "Retired")
			requireOK(t, err)
			if !changed {
				t.Fatalf("archived %s did not change", tier.name)
			}
			before.category = "Retired"
			requireState(t, ctx, st, tier, ids[index], before)
		}
	})

	t.Run("category changes stay inside their workspace", func(t *testing.T) {
		st, ctx, _ := newRequirementFixture(t, factory)
		otherWorkspace := "category-other-" + core.NewTaskID()
		if control, ok := st.(store.WorkspaceControlStore); ok {
			_, err := control.CreateWorkspace(ctx, otherWorkspace, "Category other", &config.Config{Workspace: otherWorkspace, Repos: requirementConformanceRepos})
			requireOK(t, err)
		}
		otherCtx := store.WithWorkspace(ctx, otherWorkspace)
		ids := []string{createRequirement(t, ctx, st, "Billing").ID, createDesign(t, ctx, st, "Architecture").ID}
		for index, tier := range documentCategoryTiers() {
			before, err := tier.get(ctx, st, ids[index])
			requireOK(t, err)
			history := len(listEvents(t, ctx, st, tier, ids[index]))
			if _, changed, err := tier.set(otherCtx, st, ids[index], "Stolen"); !errors.Is(err, store.ErrNotFound) || changed {
				t.Fatalf("%s from another workspace: changed=%t err=%v", tier.name, changed, err)
			}
			requireState(t, ctx, st, tier, ids[index], before)
			if got := len(listEvents(t, ctx, st, tier, ids[index])); got != history {
				t.Fatalf("%s foreign change left %d events, want %d", tier.name, got, history)
			}
		}
	})
}
