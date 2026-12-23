package storetest

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// runPlanningHistoryWindows pins the paged reads of planning sessions, their
// messages, planning bundles, and pending document proposals. Each page keeps
// the unpaged read's rows and order, counts the whole list, and stays in its
// workspace (DEC-197 rule 5; component-persistence; component-http-api). Both
// workspaces hold the same IDs, so a read that drops its workspace filter
// serves or counts the other workspace's rows.
func runPlanningHistoryWindows(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	awayWorkspace := x.Workspace + "-planning-" + core.NewTaskID()[:6]
	away := store.WithWorkspace(ctx, awayWorkspace)
	_, err := st.BootstrapWorkspaceConfig(away, &config.Config{Workspace: awayWorkspace, Repos: x.Config.Repos})
	requireOK(t, err)
	past := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	future := time.Date(2126, 12, 1, 9, 0, 0, 0, time.UTC)

	session := func(ctx context.Context, id string) {
		t.Helper()
		_, err := st.CreatePlanningSession(ctx, core.PlanningSession{ID: id, Title: "Window " + id, Goal: core.PlanningGoalBundle, Model: "model-" + id, PrimaryRepo: "conveyor", PinnedRevisions: map[string]string{"conveyor": id}})
		requireOK(t, err)
	}
	message := func(ctx context.Context, sessionID string, seq int) {
		t.Helper()
		text := fmt.Sprintf("%s says %d", sessionID, seq)
		stored, err := st.AppendPlanningMessage(ctx, core.PlanningMessage{SessionID: sessionID, Role: core.PlanningMessageUser, Content: text, Parts: json.RawMessage(`[{"type": "text", "text": "` + text + `"}]`)})
		requireOK(t, err)
		if stored.Seq != seq {
			t.Fatalf("message of %s got seq %d, want %d", sessionID, stored.Seq, seq)
		}
	}
	revision := func(id string, at time.Time) core.RequirementVersion {
		return core.RequirementVersion{RequirementID: id, Content: "# Window " + id, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Page the list."}}, Origin: core.RequirementOriginOperator, CreatedAt: at}
	}
	requirement := func(ctx context.Context, id string, at time.Time) {
		t.Helper()
		_, _, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Slug: id, Title: "Window " + id}, revision(id, at))
		requireOK(t, err)
	}
	reviseRequirement := func(ctx context.Context, id string, at time.Time) {
		t.Helper()
		_, err := st.ProposeRequirementVersion(ctx, revision(id, at))
		requireOK(t, err)
	}
	confirmRequirement := func(ctx context.Context, id string, version int) {
		t.Helper()
		_, _, err := st.ConfirmRequirementVersion(ctx, id, version)
		requireOK(t, err)
	}
	designText := func(id string) core.SystemDesignVersion {
		return core.SystemDesignVersion{DocumentID: id, Content: "# Window " + id + "\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator}
	}
	design := func(ctx context.Context, id string) {
		t.Helper()
		_, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: id, Slug: id, Title: "Window " + id, Category: "Architecture"}, designText(id))
		requireOK(t, err)
	}
	reviseDesign := func(ctx context.Context, id string) {
		t.Helper()
		_, err := st.ProposeSystemDesignVersion(ctx, designText(id))
		requireOK(t, err)
	}
	confirmDesign := func(ctx context.Context, id string) {
		t.Helper()
		_, _, err := st.ConfirmSystemDesignVersion(ctx, id, 1)
		requireOK(t, err)
	}
	decision := func(ctx context.Context, id string) {
		t.Helper()
		_, err := st.ProposeDecision(ctx, core.Decision{ID: id, Statement: "Window " + id + ".", Context: "Window fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator})
		requireOK(t, err)
	}
	bundle := func(ctx context.Context, id string, at time.Time) {
		t.Helper()
		_, err := st.CreatePlanningBundle(ctx, core.PlanningBundle{ID: id, SessionID: "session-window-a", Title: "Window " + id, CreatedAt: at,
			Documents: []core.PlanningBundleDocument{{Kind: core.PlanningBundleRequirement, ID: "req-window-a", Version: 1}},
			Tasks:     []core.PlanningBundleTask{{MemberID: "one", Title: "Window task", Body: "Fixture.", Repo: "conveyor"}}})
		requireOK(t, err)
	}

	// The backend sets a proposal's time, except a requirement version's. The
	// three revisions of the past time tie, so ID and then version order them.
	requirement(ctx, "req-window-b", past)
	requirement(ctx, "req-window-a", past)
	reviseRequirement(ctx, "req-window-a", past)
	requirement(ctx, "req-window-late", future)
	design(ctx, "design-window-b")
	decision(ctx, "DEC-2")
	design(ctx, "design-window-a")
	decision(ctx, "DEC-1")
	// None of the next proposals is pending.
	requirement(ctx, "req-window-confirmed", past)
	confirmRequirement(ctx, "req-window-confirmed", 1)
	requirement(ctx, "req-window-retired", past)
	reviseRequirement(ctx, "req-window-retired", past)
	confirmRequirement(ctx, "req-window-retired", 2)
	requirement(ctx, "req-window-archived", past)
	confirmRequirement(ctx, "req-window-archived", 1)
	reviseRequirement(ctx, "req-window-archived", past)
	requireOK(t, st.ArchiveRequirement(ctx, "req-window-archived", "operator", nil))
	design(ctx, "design-window-archived")
	confirmDesign(ctx, "design-window-archived")
	reviseDesign(ctx, "design-window-archived")
	requireOK(t, st.ArchiveSystemDesign(ctx, "design-window-archived", "operator", nil))
	design(ctx, "design-window-dismissed")
	confirmDesign(ctx, "design-window-dismissed")
	reviseDesign(ctx, "design-window-dismissed")
	_, _, err = st.DismissSystemDesignVersion(ctx, "design-window-dismissed", 2)
	requireOK(t, err)
	decision(ctx, "DEC-3")
	_, err = st.ConfirmDecision(ctx, "DEC-3")
	requireOK(t, err)
	decision(ctx, "DEC-4")
	_, err = st.DismissDecision(ctx, "DEC-4")
	requireOK(t, err)
	// The proposed context of an open task is in the queue and in no page.
	task := core.Task{ID: "planning-window-" + core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", Branch: "planning-window-" + core.NewTaskID(), State: core.TaskRunning, CreatedAt: past}
	requireOK(t, st.CreateTask(ctx, task))
	_, suppressed, err := st.ProposeTaskContext(ctx, core.TaskContextProposalInput{TaskID: task.ID, TargetKind: core.TaskContextProposalRequirement, TargetID: "req-window-confirmed", Source: core.TaskContextProposalTriage, Justification: "Window context."})
	requireOK(t, err)
	if suppressed {
		t.Fatal("the context proposal was suppressed")
	}
	requirement(away, "req-window-a", past)
	design(away, "design-window-a")
	decision(away, "DEC-1")

	// A session's latest message moves it to the front.
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		session(ctx, "session-window-"+id)
	}
	for seq := 1; seq <= 2; seq++ {
		message(ctx, "session-window-d", seq)
	}
	for seq := 1; seq <= 5; seq++ {
		message(ctx, "session-window-b", seq)
	}
	session(away, "session-window-b")
	session(away, "session-window-a")
	session(away, "session-window-away")
	for seq := 1; seq <= 3; seq++ {
		message(away, "session-window-b", seq)
	}

	// Two bundles of one time meet at a page boundary, and only the ID orders
	// them.
	bundle(ctx, "bundle-window-old", past.Add(-time.Hour))
	bundle(ctx, "bundle-window-c", past)
	bundle(ctx, "bundle-window-b", past)
	bundle(ctx, "bundle-window-a", past)
	bundle(ctx, "bundle-window-new", past.Add(time.Hour))
	bundle(away, "bundle-window-a", past)
	bundle(away, "bundle-window-c", past.Add(time.Hour))

	corpusWindowRead[core.PlanningSession]{name: "sessions", limit: 2, page: st.ListPlanningSessionPage, whole: st.ListPlanningSessions,
		key:  func(row core.PlanningSession) string { return row.ID },
		want: []string{"session-window-b", "session-window-d", "session-window-e", "session-window-c", "session-window-a"},
		away: []string{"session-window-b", "session-window-away", "session-window-a"},
	}.run(t, ctx, away)
	t.Run("sessions are copies", func(t *testing.T) {
		first := store.PageQuery{Limit: 1}
		rows, _, err := st.ListPlanningSessionPage(ctx, first)
		requireOK(t, err)
		rows[0].PinnedRevisions["conveyor"] = "changed"
		if rows, _, err = st.ListPlanningSessionPage(ctx, first); err != nil || rows[0].PinnedRevisions["conveyor"] != "session-window-b" {
			t.Fatalf("a caller changed the stored session: %+v, err %v", rows, err)
		}
	})
	messageKeys := func(sessionID string, count int) []string {
		keys := make([]string, count)
		for i := range keys {
			keys[i] = fmt.Sprintf("%s %d", sessionID, i+1)
		}
		return keys
	}
	corpusWindowRead[core.PlanningMessage]{name: "messages", limit: 2, want: messageKeys("session-window-b", 5), away: messageKeys("session-window-b", 3),
		page: func(ctx context.Context, page store.PageQuery) ([]core.PlanningMessage, int, error) {
			return st.ListPlanningMessagePage(ctx, "session-window-b", page)
		},
		whole: func(ctx context.Context) ([]core.PlanningMessage, error) {
			return st.ListPlanningMessages(ctx, "session-window-b")
		},
		key: func(row core.PlanningMessage) string { return fmt.Sprintf("%s %d", row.SessionID, row.Seq) },
	}.run(t, ctx, away)
	t.Run("messages of another session", func(t *testing.T) {
		page := store.PageQuery{Limit: 200}
		rows, total, err := st.ListPlanningMessagePage(ctx, "session-window-d", page)
		requireOK(t, err)
		if len(rows) != 2 || total != 2 || rows[1].Content != "session-window-d says 2" {
			t.Fatalf("second session = %+v of %d", rows, total)
		}
		// The second workspace has no session of this ID, and no workspace
		// has the last one.
		for _, read := range []struct {
			ctx context.Context
			id  string
		}{{away, "session-window-d"}, {ctx, "session-window-absent"}} {
			if rows, total, err = st.ListPlanningMessagePage(read.ctx, read.id, page); err != nil || rows == nil || len(rows) != 0 || total != 0 {
				t.Fatalf("messages of %s = %+v of %d, err %v, want an empty list", read.id, rows, total, err)
			}
		}
	})
	corpusWindowRead[core.PlanningBundle]{name: "bundles", limit: 2, page: st.ListPlanningBundlePage, whole: st.ListPlanningBundles,
		key:  func(row core.PlanningBundle) string { return row.ID },
		want: []string{"bundle-window-new", "bundle-window-a", "bundle-window-b", "bundle-window-c", "bundle-window-old"},
		away: []string{"bundle-window-c", "bundle-window-a"},
	}.run(t, ctx, away)

	isContext := func(row core.PendingProposal) bool { return row.Tier == "task_context" }
	corpusWindowRead[core.PendingProposal]{name: "pending", limit: 3, page: st.PendingProposalsProjectionPage,
		whole: func(ctx context.Context) ([]core.PendingProposal, error) {
			rows, err := st.ListPendingProposals(ctx)
			return slices.DeleteFunc(rows, isContext), err
		},
		key: func(row core.PendingProposal) string {
			return fmt.Sprintf("%s %s v%d", row.Tier, row.ID, row.Version)
		},
		want: []string{"requirement req-window-a v1", "requirement req-window-a v2", "requirement req-window-b v1",
			"system_design design-window-b v1", "decision DEC-2 v0", "system_design design-window-a v1", "decision DEC-1 v0",
			"requirement req-window-late v1"},
		away: []string{"requirement req-window-a v1", "system_design design-window-a v1", "decision DEC-1 v0"},
	}.run(t, ctx, away)
	t.Run("unpaged queue keeps task context", func(t *testing.T) {
		queue, err := st.PendingProposalsProjection(ctx)
		requireOK(t, err)
		at := slices.IndexFunc(queue.Items, isContext)
		if len(queue.Items) != 9 || at < 0 || queue.Items[at].ID != "req-window-confirmed" || queue.Items[at].OriginID != task.ID {
			t.Fatalf("unpaged queue = %+v, want the 8 document proposals and the task's context", queue.Items)
		}
	})
}
