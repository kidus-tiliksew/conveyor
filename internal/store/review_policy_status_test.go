package store

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
)

// legacyPolicyStatusFixture is a memory store with one enforcing task. seed
// writes a revision 1 row with class straight into the store's map, as a row
// held before the author class existed has none.
func legacyPolicyStatusFixture(t *testing.T) (st *volatileMemory, ctx context.Context, taskID string, seed func(head string, state core.ReviewPolicyStatusState, class core.ForgeAuthorClass) core.ReviewPolicyStatus) {
	t.Helper()
	const ws = "policy-status-legacy"
	st = NewVolatileBackend().(*volatileMemory)
	t.Cleanup(st.Close)
	ctx = WithActor(WithWorkspace(t.Context(), ws), SystemActor())
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: ws, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	taskID = core.NewTaskID()
	if err := st.CreateTask(ctx, core.Task{ID: taskID, Workspace: ws, Repo: "conveyor", Title: taskID, BaseBranch: "main", Branch: "conveyor/task-" + taskID,
		State: core.TaskRunning, NextStage: core.StageReview, PolicyVersion: 1, CreatedAt: time.Now().UTC(),
		SetupContract: config.PolicyContract{MaxBounces: 3, Risk: &riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()}, Review: config.ReviewPanel{Seats: []config.ReviewSeat{{}}}}}); err != nil {
		t.Fatal(err)
	}
	return st, ctx, taskID, func(head string, state core.ReviewPolicyStatusState, class core.ForgeAuthorClass) core.ReviewPolicyStatus {
		now := time.Now().UTC()
		row := core.ReviewPolicyStatus{TaskID: taskID, HeadSHA: head, Desired: core.PolicyStatusPending, State: state, ForgeAuthorClass: class, Revision: 1, CreatedAt: now, UpdatedAt: now}
		if state == core.ReviewPolicyStatusPublished {
			row.Published = core.PolicyStatusPending
		}
		st.mu.Lock()
		defer st.mu.Unlock()
		key := memoryScopedKey{workspace: ws, id: taskID}
		if st.reviewPolicyStatuses == nil {
			st.reviewPolicyStatuses = map[memoryScopedKey]map[string]core.ReviewPolicyStatus{}
		}
		if st.reviewPolicyStatuses[key] == nil {
			st.reviewPolicyStatuses[key] = map[string]core.ReviewPolicyStatus{}
		}
		st.reviewPolicyStatuses[key][head] = row
		return row
	}
}

// storedPolicyStatus returns the row the memory store holds, not a read of it.
func storedPolicyStatus(ctx context.Context, st *volatileMemory, taskID, head string) core.ReviewPolicyStatus {
	st.mu.RLock()
	defer st.mu.RUnlock()
	workspace, _ := WorkspaceFromContext(ctx)
	return st.reviewPolicyStatuses[memoryScopedKey{workspace: workspace, id: taskID}][head]
}

// requireLegacyPolicyStatusWrite checks that head's row and its one policy
// status event, of kind at revision 2, both name the workspace.
func requireLegacyPolicyStatusWrite(t *testing.T, ctx context.Context, st *volatileMemory, taskID, head, kind string) {
	t.Helper()
	if row := storedPolicyStatus(ctx, st, taskID, head); row.ForgeAuthorClass != core.ForgeAuthorWorkspace || row.Revision != 2 {
		t.Fatalf("stored row of %s has author class %q at revision %d, want workspace at 2", head, row.ForgeAuthorClass, row.Revision)
	}
	events, err := st.ListEvents(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, event := range events {
		if !strings.HasPrefix(event.Kind, "review_policy_status.") {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload["head_sha"] != head {
			continue
		}
		n++
		if event.Kind != kind || payload["revision"] != 2.0 || payload["forge_author_class"] != "workspace" {
			t.Fatalf("event of %s is %s with forge_author_class %v, want %s by workspace: %s", head, event.Kind, payload["forge_author_class"], kind, event.Payload)
		}
	}
	if n != 1 {
		t.Fatalf("policy status events of %s=%d, want 1", head, n)
	}
}

// TestMemoryReviewPolicyStatusLegacyRows: a row the memory store holds without
// an author class reads as written by the workspace, a read or no-op queue
// rewrites nothing, and the row's next write records the class. A fresh row is
// stored with the class (req-delivery-and-forge AC-3.4; component-git-delivery).
func TestMemoryReviewPolicyStatusLegacyRows(t *testing.T) {
	t.Run("StoresFreshRow", func(t *testing.T) {
		st, ctx, taskID, _ := legacyPolicyStatusFixture(t)
		if _, _, err := st.QueueReviewPolicyStatus(ctx, taskID, "head", core.PolicyStatusPending); err != nil {
			t.Fatal(err)
		}
		if row := storedPolicyStatus(ctx, st, taskID, "head"); row.ForgeAuthorClass != core.ForgeAuthorWorkspace {
			t.Fatalf("stored fresh row has author class %q, want workspace", row.ForgeAuthorClass)
		}
	})

	t.Run("ReadsThenUpdates", func(t *testing.T) {
		st, ctx, taskID, seed := legacyPolicyStatusFixture(t)
		row := seed("head", core.ReviewPolicyStatusQueued, "")
		got, ok, err := st.GetReviewPolicyStatus(ctx, taskID, "head")
		if err != nil || !ok || got.ForgeAuthorClass != core.ForgeAuthorWorkspace {
			t.Fatalf("get=%+v ok=%t err=%v, want workspace", got, ok, err)
		}
		list, err := st.ListReviewPolicyStatuses(ctx, taskID)
		if err != nil || len(list) != 1 || list[0].ForgeAuthorClass != core.ForgeAuthorWorkspace {
			t.Fatalf("list=%+v err=%v, want workspace", list, err)
		}
		open, err := st.ListOpenReviewPolicyStatuses(ctx)
		if err != nil || len(open) != 1 || open[0].ForgeAuthorClass != core.ForgeAuthorWorkspace {
			t.Fatalf("open list=%+v err=%v, want workspace", open, err)
		}
		queued, wrote, err := st.QueueReviewPolicyStatus(ctx, taskID, "head", core.PolicyStatusPending)
		if err != nil || wrote || queued.ForgeAuthorClass != core.ForgeAuthorWorkspace {
			t.Fatalf("no-op queue=%+v wrote=%t err=%v, want workspace", queued, wrote, err)
		}
		if stored := storedPolicyStatus(ctx, st, taskID, "head"); stored != row {
			t.Fatalf("a read or no-op queue rewrote the row: %+v, want %+v", stored, row)
		}
		row.State = core.ReviewPolicyStatusRetrying
		updated, err := st.UpdateReviewPolicyStatus(ctx, row)
		if err != nil || updated.ForgeAuthorClass != core.ForgeAuthorWorkspace {
			t.Fatalf("update=%+v err=%v, want workspace", updated, err)
		}
		requireLegacyPolicyStatusWrite(t, ctx, st, taskID, "head", core.ReviewPolicyStatusRetryEvent)
	})

	t.Run("Requeues", func(t *testing.T) {
		st, ctx, taskID, seed := legacyPolicyStatusFixture(t)
		seed("head", core.ReviewPolicyStatusFailed, "")
		row, wrote, err := st.QueueReviewPolicyStatus(ctx, taskID, "head", core.PolicyStatusPending)
		if err != nil || !wrote || row.ForgeAuthorClass != core.ForgeAuthorWorkspace {
			t.Fatalf("requeue=%+v wrote=%t err=%v, want workspace", row, wrote, err)
		}
		requireLegacyPolicyStatusWrite(t, ctx, st, taskID, "head", core.ReviewPolicyStatusQueuedEvent)
	})

	t.Run("TierRaiseReopens", func(t *testing.T) {
		st, ctx, taskID, seed := legacyPolicyStatusFixture(t)
		seed("head", core.ReviewPolicyStatusPublished, "")
		if _, err := st.RaiseTaskRiskTier(ctx, core.RiskRating{TaskID: taskID, Tier: riskpolicy.TierHigh, Reason: "touches billing", ActorID: "user:operator"}, RiskSeatSettings{}); err != nil {
			t.Fatal(err)
		}
		requireLegacyPolicyStatusWrite(t, ctx, st, taskID, "head", core.ReviewPolicyStatusQueuedEvent)
	})
}

// TestMemoryReviewPolicyStatusRefusesAnotherStoredClass: a stored class other
// than workspace fails every read and write and is never replaced, and a tier
// raise that meets one records no rating, reopens no row, and appends no event.
func TestMemoryReviewPolicyStatusRefusesAnotherStoredClass(t *testing.T) {
	st, ctx, taskID, seed := legacyPolicyStatusFixture(t)
	row := seed("head-wrong", core.ReviewPolicyStatusFailed, core.ForgeAuthorExecutingUser)
	good := seed("head-good", core.ReviewPolicyStatusPublished, core.ForgeAuthorWorkspace)
	eventsBefore, err := st.ListEvents(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	update := row
	update.State, update.ForgeAuthorClass = core.ReviewPolicyStatusRetrying, core.ForgeAuthorWorkspace
	for name, call := range map[string]func() error{
		"get":       func() error { _, _, err := st.GetReviewPolicyStatus(ctx, taskID, "head-wrong"); return err },
		"list":      func() error { _, err := st.ListReviewPolicyStatuses(ctx, taskID); return err },
		"open list": func() error { _, err := st.ListOpenReviewPolicyStatuses(ctx); return err },
		"queue": func() error {
			_, _, err := st.QueueReviewPolicyStatus(ctx, taskID, "head-wrong", core.PolicyStatusPending)
			return err
		},
		"update": func() error { _, err := st.UpdateReviewPolicyStatus(ctx, update); return err },
		"raise": func() error {
			_, err := st.RaiseTaskRiskTier(ctx, core.RiskRating{TaskID: taskID, Tier: riskpolicy.TierHigh, Reason: "touches billing", ActorID: "user:operator"}, RiskSeatSettings{})
			return err
		},
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), `author class "executing_user"`) {
			t.Errorf("%s of a row by executing_user err=%v, want its author class refused", name, err)
		}
	}
	eventsAfter, err := st.ListEvents(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	ratings, err := st.ListTaskRiskRatings(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if storedPolicyStatus(ctx, st, taskID, "head-wrong") != row || storedPolicyStatus(ctx, st, taskID, "head-good") != good || len(eventsAfter) != len(eventsBefore) || len(ratings) != 0 {
		t.Fatalf("the refused calls changed the store: rows %+v and %+v, %d events, want %d, ratings %+v",
			storedPolicyStatus(ctx, st, taskID, "head-wrong"), storedPolicyStatus(ctx, st, taskID, "head-good"), len(eventsAfter), len(eventsBefore), ratings)
	}
}
