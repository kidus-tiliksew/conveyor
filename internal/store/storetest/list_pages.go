package storetest

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// runListPages pins the page reads behind the REST list routes: each backend
// serves the unpaged read's order one page at a time with a task-wide or
// query-wide total, states the total past the end, refuses an unrepresentable
// page, and keeps another workspace's rows out (DEC-105(4); DEC-38;
// component-http-api invariants 13, 19).
func runListPages(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	now := time.Now().UTC().Truncate(time.Millisecond)
	task := core.Task{ID: "list-pages-" + core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", Branch: "list-pages-" + core.NewTaskID(), State: core.TaskRunning, CreatedAt: now}
	requireOK(t, st.CreateTask(ctx, task))
	other := core.Task{ID: "list-pages-" + core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", Branch: "list-pages-" + core.NewTaskID(), State: core.TaskRunning, CreatedAt: now}
	requireOK(t, st.CreateTask(ctx, other))

	t.Run("jobs", func(t *testing.T) {
		for i := range 3 {
			requireOK(t, st.CreateJob(ctx, core.Job{ID: fmt.Sprintf("%s-job-%d", task.ID, i), TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending, StartedAt: now.Add(time.Duration(i) * time.Second)}))
		}
		requireOK(t, st.CreateJob(ctx, core.Job{ID: other.ID + "-job", TaskID: other.ID, Stage: core.StageImplement, State: core.JobPending, StartedAt: now}))
		whole, err := st.ListJobs(ctx, task.ID)
		requireOK(t, err)
		if len(whole) != 3 {
			t.Fatalf("whole jobs = %+v", whole)
		}
		var paged []core.Job
		for offset := range 3 {
			page, err := st.ListJobPage(ctx, task.ID, store.PageQuery{Limit: 1, Offset: offset})
			requireOK(t, err)
			if page.Total != 3 || len(page.Jobs) != 1 {
				t.Fatalf("offset %d page = %+v", offset, page)
			}
			paged = append(paged, page.Jobs...)
		}
		if !reflect.DeepEqual(jobIDs(paged), jobIDs(whole)) {
			t.Fatalf("paged order %v, whole order %v", jobIDs(paged), jobIDs(whole))
		}
		past, err := st.ListJobPage(ctx, task.ID, store.PageQuery{Limit: 2, Offset: store.MaxTaskOperationsOffset})
		requireOK(t, err)
		if past.Total != 3 || len(past.Jobs) != 0 {
			t.Fatalf("past-the-end page = %+v", past)
		}
		absent, err := st.ListJobPage(ctx, "absent-"+task.ID, store.PageQuery{Limit: 2})
		requireOK(t, err)
		if absent.Total != 0 || len(absent.Jobs) != 0 {
			t.Fatalf("absent task page = %+v", absent)
		}
	})

	t.Run("events", func(t *testing.T) {
		for i := range 3 {
			requireOK(t, st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "list.page", ActorID: "dispatcher", ActorRole: core.ActorSystem, At: now.Add(time.Duration(i) * time.Second)}))
		}
		requireOK(t, st.AppendEvent(ctx, core.Event{TaskID: other.ID, Kind: "list.page", ActorID: "dispatcher", ActorRole: core.ActorSystem, At: now}))
		whole, err := st.ListEvents(ctx, task.ID)
		requireOK(t, err)
		if len(whole) < 3 {
			t.Fatalf("whole events = %+v", whole)
		}
		var paged []core.Event
		for offset := 0; offset < len(whole); offset += 2 {
			page, err := st.ListEventPage(ctx, task.ID, store.PageQuery{Limit: 2, Offset: offset})
			requireOK(t, err)
			if page.Total != len(whole) {
				t.Fatalf("offset %d total = %d, want %d", offset, page.Total, len(whole))
			}
			paged = append(paged, page.Events...)
		}
		if !reflect.DeepEqual(eventIDs(paged), eventIDs(whole)) {
			t.Fatalf("paged order %v, whole order %v", eventIDs(paged), eventIDs(whole))
		}
		past, err := st.ListEventPage(ctx, task.ID, store.PageQuery{Limit: 2, Offset: store.MaxTaskOperationsOffset})
		requireOK(t, err)
		if past.Total != len(whole) || len(past.Events) != 0 {
			t.Fatalf("past-the-end page = %+v", past)
		}
	})

	t.Run("compact window and revision", func(t *testing.T) {
		reviser, ok := st.(store.EventPageReviser)
		if !ok {
			t.Fatal("event page revision is required")
		}
		before, err := reviser.EventPageRevision(ctx, task.ID)
		requireOK(t, err)
		payload := json.RawMessage(`{"id":"wo-1","governance_snapshot":{"notes":["secret"]},"served_requirement_snapshot":[{"id":"req-1"}]}`)
		requireOK(t, st.AppendEvent(ctx, core.Event{
			TaskID: task.ID, Kind: "work_order.claimed", ActorID: "dispatcher", ActorRole: core.ActorSystem,
			At: now.Add(time.Minute), Payload: payload,
		}))
		after, err := reviser.EventPageRevision(ctx, task.ID)
		requireOK(t, err)
		if after.Count != before.Count+1 || after.MaxID <= before.MaxID {
			t.Fatalf("revision after append = %+v, before %+v", after, before)
		}
		query := store.TaskEventWindowQuery{TaskID: task.ID, Limit: 50, MaxBytes: store.TaskEventWindowMaxBytes}
		full, err := st.ReadTaskEventWindow(ctx, query)
		requireOK(t, err)
		compact, err := st.ReadTaskEventWindow(ctx, store.TaskEventWindowQuery{TaskID: task.ID, Limit: 50, MaxBytes: store.TaskEventWindowMaxBytes, Compact: true})
		requireOK(t, err)
		if !reflect.DeepEqual(eventIDs(full.Events), eventIDs(compact.Events)) {
			t.Fatalf("compact membership %v, full %v", eventIDs(compact.Events), eventIDs(full.Events))
		}
		var sawSnapshot bool
		for _, event := range compact.Events {
			if !strings.HasPrefix(event.Kind, "work_order.") {
				continue
			}
			if strings.Contains(string(event.Payload), "governance_snapshot") || strings.Contains(string(event.Payload), "served_requirement_snapshot") {
				t.Fatalf("compact payload=%s", event.Payload)
			}
			if !compact.AuditKeysOmitted[event.ID] {
				t.Fatalf("audit metadata missing for %d", event.ID)
			}
			sawSnapshot = true
		}
		if !sawSnapshot {
			t.Fatal("compact window omitted the snapshot event")
		}
		for _, event := range full.Events {
			if event.Kind == "work_order.claimed" && !strings.Contains(string(event.Payload), "governance_snapshot") {
				t.Fatalf("default read stripped snapshots: %s", event.Payload)
			}
		}
		marker := strings.Repeat("S", 20000)
		requireOK(t, st.AppendEvent(ctx, core.Event{
			TaskID: task.ID, Kind: "work_order.compact_budget", ActorID: "dispatcher", ActorRole: core.ActorSystem,
			At: now.Add(2 * time.Minute), Payload: json.RawMessage(`{"kept":"index-field","governance_snapshot":"` + marker + `"}`),
		}))
		_, err = st.ReadTaskEventWindow(ctx, store.TaskEventWindowQuery{
			TaskID: task.ID, Kind: "work_order.compact_budget", Limit: 1, MaxBytes: 4000, Compact: true,
		})
		var tooLarge *store.TaskEventTooLargeError
		if !errors.As(err, &tooLarge) {
			t.Fatalf("compact window charged compact length, err=%v", err)
		}
	})

	t.Run("recovery acts", func(t *testing.T) {
		since := now.Add(-time.Hour)
		for _, event := range []core.Event{
			{TaskID: task.ID, Kind: "work_order.recovered", ActorID: "clock", ActorRole: core.ActorSystem, At: now},
			{TaskID: other.ID, Kind: "merge.conflict_fix_dispatched", ActorID: "dispatcher", ActorRole: core.ActorSystem, At: now.Add(time.Second)},
			{TaskID: task.ID, Kind: "task.retry_accepted", ActorID: "dispatcher", ActorRole: core.ActorSystem, At: now.Add(2 * time.Second)},
			// Each of these three fails one predicate of the query.
			{TaskID: task.ID, Kind: "work_order.recovered", ActorID: "agent", ActorRole: core.ActorAgent, At: now.Add(3 * time.Second)},
			{TaskID: task.ID, Kind: "work_order.expired", ActorID: "clock", ActorRole: core.ActorSystem, At: now.Add(4 * time.Second)},
			{TaskID: task.ID, Kind: "work_order.recovery_scheduled", ActorID: "clock", ActorRole: core.ActorSystem, At: since.Add(-time.Second)},
		} {
			requireOK(t, st.AppendEvent(ctx, event))
		}
		first, err := st.ListRecoveryActPage(ctx, store.RecoveryActQuery{Since: since, Page: store.PageQuery{Limit: 2}})
		requireOK(t, err)
		if first.Total != 3 || len(first.Acts) != 2 {
			t.Fatalf("first page = %+v", first)
		}
		if act := first.Acts[0]; act.Kind != "retry_accepted" || act.TaskID != task.ID || !act.Automatic || act.ID == 0 || !act.At.Equal(now.Add(2*time.Second)) {
			t.Fatalf("newest act = %+v", act)
		}
		if act := first.Acts[1]; act.Kind != "conflict_fix_dispatched" || act.TaskID != other.ID {
			t.Fatalf("second act = %+v", act)
		}
		second, err := st.ListRecoveryActPage(ctx, store.RecoveryActQuery{Since: since, Page: store.PageQuery{Limit: 2, Offset: 2}})
		requireOK(t, err)
		if second.Total != 3 || len(second.Acts) != 1 || second.Acts[0].Kind != "recovered" {
			t.Fatalf("second page = %+v", second)
		}
		past, err := st.ListRecoveryActPage(ctx, store.RecoveryActQuery{Since: since, Page: store.PageQuery{Limit: 2, Offset: store.MaxTaskOperationsOffset}})
		requireOK(t, err)
		if past.Total != 3 || len(past.Acts) != 0 {
			t.Fatalf("past-the-end page = %+v", past)
		}
	})

	t.Run("refuses an unrepresentable page", func(t *testing.T) {
		for _, page := range []store.PageQuery{{Limit: 0}, {Limit: store.MaxTaskOperationsLimit + 1}, {Limit: 1, Offset: -1}, {Limit: 1, Offset: store.MaxTaskOperationsOffset + 1}} {
			if _, err := st.ListJobPage(ctx, task.ID, page); err == nil {
				t.Fatalf("ListJobPage accepted %+v", page)
			}
			if _, err := st.ListEventPage(ctx, task.ID, page); err == nil {
				t.Fatalf("ListEventPage accepted %+v", page)
			}
			if _, err := st.ListRecoveryActPage(ctx, store.RecoveryActQuery{Page: page}); err == nil {
				t.Fatalf("ListRecoveryActPage accepted %+v", page)
			}
		}
	})

	t.Run("another workspace reads nothing", func(t *testing.T) {
		isolated := x.Workspace + "-pages-" + core.NewTaskID()
		iso := store.WithWorkspace(ctx, isolated)
		jobs, err := st.ListJobPage(iso, task.ID, store.PageQuery{Limit: 10})
		requireOK(t, err)
		if jobs.Total != 0 || len(jobs.Jobs) != 0 {
			t.Fatalf("jobs across workspaces = %+v", jobs)
		}
		events, err := st.ListEventPage(iso, task.ID, store.PageQuery{Limit: 10})
		requireOK(t, err)
		if events.Total != 0 || len(events.Events) != 0 {
			t.Fatalf("events across workspaces = %+v", events)
		}
		acts, err := st.ListRecoveryActPage(iso, store.RecoveryActQuery{Since: now.Add(-time.Hour), Page: store.PageQuery{Limit: 10}})
		requireOK(t, err)
		if acts.Total != 0 || len(acts.Acts) != 0 {
			t.Fatalf("acts across workspaces = %+v", acts)
		}
	})
}

func jobIDs(jobs []core.Job) []string {
	ids := make([]string, len(jobs))
	for i, job := range jobs {
		ids[i] = job.ID
	}
	return ids
}

// corpusWindowRead is one paged document read as the window table drives it:
// the page read, the unpaged read of the same rows, each row's reader key, and
// the keys in the order every backend serves.
type corpusWindowRead[T any] struct {
	name  string
	limit int
	page  func(context.Context, store.PageQuery) ([]T, int, error)
	whole func(context.Context) ([]T, error)
	key   func(T) string
	want  []string
	// away is what the same read serves in the second workspace.
	away []string
	// strip removes what the unpaged read leaves out of a row.
	strip func(T) T
}

// run walks the whole list one window at a time, then past its end, refuses
// each unrepresentable page, and repeats the read in the second workspace.
func (r corpusWindowRead[T]) run(t *testing.T, ctx, away context.Context) {
	t.Run(r.name, func(t *testing.T) {
		keys := func(rows []T) []string {
			out := make([]string, len(rows))
			for i, row := range rows {
				out[i] = r.key(row)
			}
			return out
		}
		walk := func(ctx context.Context, want []string) {
			t.Helper()
			var walked []T
			for offset := 0; offset < len(want); offset += r.limit {
				rows, total, err := r.page(ctx, store.PageQuery{Limit: r.limit, Offset: offset})
				requireOK(t, err)
				if window := want[offset:min(offset+r.limit, len(want))]; total != len(want) || !slices.Equal(keys(rows), window) {
					t.Fatalf("offset %d: rows %v of %d, want %v of %d", offset, keys(rows), total, window, len(want))
				}
				walked = append(walked, rows...)
			}
			whole, err := r.whole(ctx)
			requireOK(t, err)
			if !slices.Equal(keys(whole), want) {
				t.Fatalf("whole list = %v, want %v", keys(whole), want)
			}
			for i := range whole {
				paged, unpaged := walked[i], whole[i]
				if r.strip != nil {
					paged, unpaged = r.strip(paged), r.strip(unpaged)
				}
				if !reflect.DeepEqual(paged, unpaged) {
					t.Fatalf("row %s: page read %+v, unpaged read %+v", want[i], paged, unpaged)
				}
			}
			for _, offset := range []int{len(want), store.MaxTaskOperationsOffset} {
				rows, total, err := r.page(ctx, store.PageQuery{Limit: r.limit, Offset: offset})
				requireOK(t, err)
				if len(rows) != 0 || total != len(want) {
					t.Fatalf("offset %d past the end: rows %v of %d, want none of %d", offset, keys(rows), total, len(want))
				}
			}
		}
		walk(ctx, r.want)
		for _, page := range []store.PageQuery{{Limit: 0}, {Limit: store.MaxTaskOperationsLimit + 1}, {Limit: 1, Offset: -1}, {Limit: 1, Offset: store.MaxTaskOperationsOffset + 1}} {
			if rows, total, err := r.page(ctx, page); err == nil || rows != nil || total != 0 {
				t.Fatalf("page %+v: rows %v of %d, err %v, want a refusal", page, keys(rows), total, err)
			}
		}
		// The second workspace holds documents with the same IDs. Neither
		// workspace's rows nor its count include the other's.
		walk(away, r.away)
	})
}

// runCorpusWindow pins the paged document reads and the two drift reads that
// one page of them joins. Each page keeps the unpaged read's rows and order,
// counts the whole list, and stays in its workspace (DEC-197 rule 5; DEC-261;
// component-persistence; component-http-api). Titles and names here sort alike
// on every backend.
func runCorpusWindow(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	awayWorkspace := x.Workspace + "-window-" + core.NewTaskID()[:6]
	away := store.WithWorkspace(ctx, awayWorkspace)
	_, err := st.BootstrapWorkspaceConfig(away, &config.Config{Workspace: awayWorkspace, Repos: x.Config.Repos})
	requireOK(t, err)

	requirement := func(ctx context.Context, id, title, body string) {
		t.Helper()
		_, version, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Slug: id, Title: title}, core.RequirementVersion{Content: "# " + title + "\n\n" + body, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Page the list."}}, Origin: core.RequirementOriginOperator})
		requireOK(t, err)
		_, _, err = st.ConfirmRequirementVersion(ctx, id, version.Version)
		requireOK(t, err)
	}
	// Confirmation takes a document's title from its first heading, so each
	// heading here names the title.
	designText := func(title, body string) string {
		return "# " + title + "\n\n" + body + "\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```"
	}
	design := func(ctx context.Context, id, category, title, body string) {
		t.Helper()
		_, version, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: id, Slug: id, Title: title, Category: category}, core.SystemDesignVersion{Content: designText(title, body), Origin: core.SystemDesignOriginOperator})
		requireOK(t, err)
		_, _, err = st.ConfirmSystemDesignVersion(ctx, id, version.Version)
		requireOK(t, err)
	}
	reference := func(ctx context.Context, id, name string, versions int, deleted bool) {
		t.Helper()
		upload := func(n int) core.ReferenceDocumentVersion {
			return core.ReferenceDocumentVersion{Filename: "window.md", ContentType: "text/markdown", Content: fmt.Sprintf("# %s %d", id, n)}
		}
		_, _, err := st.CreateReferenceDocument(ctx, core.ReferenceDocument{ID: id, Name: name}, upload(1))
		requireOK(t, err)
		for n := 2; n <= versions; n++ {
			_, err = st.SupersedeReferenceDocument(ctx, id, upload(n))
			requireOK(t, err)
		}
		if deleted {
			requireOK(t, st.DeleteReferenceDocument(ctx, id))
		}
	}
	decide := func(ctx context.Context, id, supersedes string, confirm bool) {
		t.Helper()
		_, err := st.ProposeDecision(ctx, core.Decision{ID: id, Statement: "Window " + id + ".", Context: "Window fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator, Supersedes: supersedes})
		requireOK(t, err)
		if confirm {
			_, err = st.ConfirmDecision(ctx, id)
			requireOK(t, err)
		}
	}

	// Two rows of each kind share a title or a name, so only the ID orders them.
	requirement(ctx, "req-window-b", "alpha", "Cites DEC-1 and DEC-2.")
	requirement(ctx, "req-window-a", "alpha", "Cites DEC-1.")
	requirement(ctx, "req-window-c", "beta", "Cites nothing.")
	requirement(ctx, "req-window-d", "gamma", "Cites nothing.")
	requireOK(t, st.ArchiveRequirement(ctx, "req-window-c", "operator", nil))
	design(ctx, "design-window-b", "component design", "alpha", "cites DEC-1")
	design(ctx, "design-window-a", "component design", "alpha", "cites nothing")
	design(ctx, "design-window-d", "component design", "beta", "cites nothing")
	design(ctx, "design-window-c", "architecture", "zeta", "cites nothing")
	requireOK(t, st.ArchiveSystemDesign(ctx, "design-window-d", "operator", nil))
	reference(ctx, "ref-window-d", "guide", 1, true)
	reference(ctx, "ref-window-b", "guide", 3, true)
	reference(ctx, "ref-window-a", "guide", 1, false)
	reference(ctx, "ref-window-c", "manual", 1, false)
	for _, content := range []string{"dismissed", "pending"} {
		version, err := st.ProposeRequirementVersion(ctx, core.RequirementVersion{RequirementID: "req-window-a", Content: "# " + content, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Page the list."}}, Origin: core.RequirementOriginOperator})
		requireOK(t, err)
		revision, err := st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: "design-window-a", Content: designText("alpha", content), Origin: core.SystemDesignOriginOperator})
		requireOK(t, err)
		if content == "dismissed" {
			_, _, err = st.DismissRequirementVersion(ctx, "req-window-a", version.Version)
			requireOK(t, err)
			_, _, err = st.DismissSystemDesignVersion(ctx, "design-window-a", revision.Version)
			requireOK(t, err)
		}
	}
	requirement(away, "req-window-a", "alpha", "Away cites DEC-1.")
	requirement(away, "req-window-away", "beta", "Away.")
	design(away, "design-window-a", "component design", "alpha", "away cites DEC-1")
	reference(away, "ref-window-b", "guide", 2, false)

	// 101 decisions, one more than the default page. DEC-1 and DEC-2 are
	// superseded, and each successor holds supersession records.
	const decisions = 101
	decisionIDs := make([]string, decisions)
	for i := range decisionIDs {
		decisionIDs[i] = fmt.Sprintf("DEC-%d", i+1)
		switch i + 1 {
		case 50:
			decide(ctx, decisionIDs[i], "DEC-2", true)
		case decisions:
			decide(ctx, decisionIDs[i], "DEC-1", true)
		default:
			decide(ctx, decisionIDs[i], "", i+1 <= 2)
		}
	}
	_, err = st.DismissDecision(ctx, "DEC-3")
	requireOK(t, err)
	_, err = st.DismissDecisionSupersessionSweep(ctx, "DEC-101", core.DecisionSweepTierRequirement, "req-window-a")
	requireOK(t, err)
	decide(away, "DEC-1", "", true)
	decide(away, "DEC-101", "DEC-1", true)

	requirementKey := func(row core.Requirement) string { return row.ID }
	designKey := func(row core.SystemDesign) string { return row.ID }
	referenceKey := func(row core.ReferenceDocument) string { return row.ID }
	for _, archived := range []bool{false, true} {
		requirements, designs, references := []string{"req-window-a", "req-window-b", "req-window-d"}, []string{"design-window-c", "design-window-a", "design-window-b"}, []string{"ref-window-a", "ref-window-c"}
		if archived {
			requirements = []string{"req-window-a", "req-window-b", "req-window-c", "req-window-d"}
			designs = append(designs, "design-window-d")
			references = []string{"ref-window-a", "ref-window-b", "ref-window-d", "ref-window-c"}
		}
		corpusWindowRead[core.Requirement]{name: fmt.Sprintf("requirements archived=%t", archived), limit: 2, key: requirementKey, want: requirements, away: []string{"req-window-a", "req-window-away"},
			page: func(ctx context.Context, page store.PageQuery) ([]core.Requirement, int, error) {
				return st.ListRequirementPage(ctx, archived, page)
			},
			whole: func(ctx context.Context) ([]core.Requirement, error) { return st.ListRequirements(ctx, archived) },
		}.run(t, ctx, away)
		corpusWindowRead[core.SystemDesign]{name: fmt.Sprintf("designs archived=%t", archived), limit: 2, key: designKey, want: designs, away: []string{"design-window-a"},
			page: func(ctx context.Context, page store.PageQuery) ([]core.SystemDesign, int, error) {
				return st.ListSystemDesignPage(ctx, archived, page)
			},
			whole: func(ctx context.Context) ([]core.SystemDesign, error) { return st.ListSystemDesigns(ctx, archived) },
		}.run(t, ctx, away)
		corpusWindowRead[core.ReferenceDocument]{name: fmt.Sprintf("references deleted=%t", archived), limit: 1, key: referenceKey, want: references, away: []string{"ref-window-b"},
			page: func(ctx context.Context, page store.PageQuery) ([]core.ReferenceDocument, int, error) {
				return st.ListReferenceDocumentPage(ctx, archived, page)
			},
			whole: func(ctx context.Context) ([]core.ReferenceDocument, error) {
				rows, err := st.ListReferenceDocuments(ctx, archived)
				// The unpaged read leaves the order of equal names open.
				slices.SortStableFunc(rows, func(a, b core.ReferenceDocument) int {
					return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
				})
				return rows, err
			},
		}.run(t, ctx, away)
	}
	versionKeys := func(id string, count int) []string {
		keys := make([]string, count)
		for i := range keys {
			keys[i] = fmt.Sprintf("%s v%d", id, i+1)
		}
		return keys
	}
	corpusWindowRead[core.RequirementVersion]{name: "requirement versions", limit: 2, want: versionKeys("req-window-a", 3), away: versionKeys("req-window-a", 1),
		page: func(ctx context.Context, page store.PageQuery) ([]core.RequirementVersion, int, error) {
			return st.ListRequirementVersionPage(ctx, "req-window-a", page)
		},
		whole: func(ctx context.Context) ([]core.RequirementVersion, error) {
			return st.ListRequirementVersions(ctx, "req-window-a")
		},
		key: func(row core.RequirementVersion) string { return fmt.Sprintf("%s v%d", row.RequirementID, row.Version) },
	}.run(t, ctx, away)
	corpusWindowRead[core.SystemDesignVersion]{name: "design versions", limit: 2, want: versionKeys("design-window-a", 3), away: versionKeys("design-window-a", 1),
		page: func(ctx context.Context, page store.PageQuery) ([]core.SystemDesignVersion, int, error) {
			return st.ListSystemDesignVersionPage(ctx, "design-window-a", page)
		},
		whole: func(ctx context.Context) ([]core.SystemDesignVersion, error) {
			return st.ListSystemDesignVersions(ctx, "design-window-a")
		},
		key: func(row core.SystemDesignVersion) string { return fmt.Sprintf("%s v%d", row.DocumentID, row.Version) },
	}.run(t, ctx, away)
	// The parent of these versions is deleted in the first workspace.
	corpusWindowRead[core.ReferenceDocumentVersion]{name: "reference versions", limit: 2, want: versionKeys("ref-window-b", 3), away: versionKeys("ref-window-b", 2),
		page: func(ctx context.Context, page store.PageQuery) ([]core.ReferenceDocumentVersion, int, error) {
			return st.ListReferenceDocumentVersionPage(ctx, "ref-window-b", page)
		},
		whole: func(ctx context.Context) ([]core.ReferenceDocumentVersion, error) {
			return st.ListReferenceDocumentVersions(ctx, "ref-window-b")
		},
		key: func(row core.ReferenceDocumentVersion) string {
			return fmt.Sprintf("%s v%d", row.DocumentID, row.Version)
		},
	}.run(t, ctx, away)
	corpusWindowRead[core.Decision]{name: "decisions", limit: 40, key: func(row core.Decision) string { return row.ID }, want: decisionIDs, away: []string{"DEC-1", "DEC-101"},
		page: st.ListDecisionPage, whole: st.ListDecisions,
		// SingleStore's unpaged read loads no supersession record. The next
		// case compares the records.
		strip: func(row core.Decision) core.Decision { row.Sweep = core.DecisionSupersessionSweep{}; return row },
	}.run(t, ctx, away)

	t.Run("versions of a missing document", func(t *testing.T) {
		page := store.PageQuery{Limit: 2}
		requirements, total, err := st.ListRequirementVersionPage(ctx, "req-window-absent", page)
		requireOK(t, err)
		if len(requirements) != 0 || total != 0 {
			t.Fatalf("requirement versions = %+v of %d", requirements, total)
		}
		designs, total, err := st.ListSystemDesignVersionPage(ctx, "design-window-absent", page)
		requireOK(t, err)
		if len(designs) != 0 || total != 0 {
			t.Fatalf("design versions = %+v of %d", designs, total)
		}
		if references, total, err := st.ListReferenceDocumentVersionPage(ctx, "ref-window-absent", page); !errors.Is(err, store.ErrNotFound) || references != nil || total != 0 {
			t.Fatalf("reference versions = %+v of %d, err %v, want not found", references, total, err)
		}
	})

	t.Run("decision supersession records", func(t *testing.T) {
		statuses := func(sweep core.DecisionSupersessionSweep) []string {
			out := []string{}
			for _, entry := range sweep.Entries {
				out = append(out, entry.DocumentTier+" "+entry.DocumentID+" "+string(entry.Status))
			}
			return out
		}
		want := map[string][]string{
			"DEC-50": {"requirement req-window-b open"},
			"DEC-101": {"requirement req-window-a dismissed", "requirement req-window-b open",
				"system_design design-window-b open"},
		}
		for offset := 0; offset < decisions; offset += 40 {
			rows, _, err := st.ListDecisionPage(ctx, store.PageQuery{Limit: 40, Offset: offset})
			requireOK(t, err)
			for _, row := range rows {
				if got := statuses(row.Sweep); !slices.Equal(got, want[row.ID]) || row.Sweep.Clean != (want[row.ID] == nil) {
					t.Fatalf("%s: clean %t with records %v, want %v", row.ID, row.Sweep.Clean, got, want[row.ID])
				}
				single, err := st.GetDecision(ctx, row.ID)
				requireOK(t, err)
				if !reflect.DeepEqual(row.Sweep, single.Sweep) {
					t.Fatalf("%s: page records %+v, single read %+v", row.ID, row.Sweep, single.Sweep)
				}
			}
		}
		rows, _, err := st.ListDecisionPage(away, store.PageQuery{Limit: 1, Offset: 1})
		requireOK(t, err)
		if got := statuses(rows[0].Sweep); !slices.Equal(got, []string{"requirement req-window-a open", "system_design design-window-a open"}) {
			t.Fatalf("second workspace records = %v", got)
		}
	})

	t.Run("drift of one page", func(t *testing.T) { runCorpusWindowDrift(t, x, away) })
}

// runCorpusWindowDrift pins the drift reads that a requirement page and a
// design page join. The workspaces share requirement and design IDs.
func runCorpusWindowDrift(t *testing.T, x Fixture, away context.Context) {
	st, ctx := x.Backend, x.Context
	awayWorkspace, _ := store.WorkspaceFromContext(away)
	awayFixture := x
	awayFixture.Context, awayFixture.Workspace = away, awayWorkspace
	reachable, other, awayTask := newAggregateTask(t, x), newAggregateTask(t, x), newAggregateTask(t, awayFixture)
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	record := func(ctx context.Context, workspace, id, requirementID, designID, taskID string, minute int) {
		t.Helper()
		drift := monitor.Drift{ID: id, WorkspaceID: workspace, Repository: "conveyor", Kind: monitor.DirectPush, SourceURL: "https://example.test/commit/" + id, CommitSHA: id, MatchingPaths: []string{"internal/a.go"}, RequirementID: requirementID, SystemDesignID: designID, TaskID: taskID, DetectedAt: at.Add(time.Duration(minute) * time.Minute)}
		if designID != "" {
			drift.SystemDesignVersion = 1
		}
		_, fresh, err := st.RecordDrift(ctx, drift)
		requireOK(t, err)
		if !fresh {
			t.Fatalf("drift %s already exists", id)
		}
	}
	record(ctx, x.Workspace, "window-direct", "req-window-a", "", other.ID, 4)
	record(ctx, x.Workspace, "window-reachable", "", "design-window-a", reachable.ID, 2)
	// This record matches both ways and shares its time with the one above.
	record(ctx, x.Workspace, "window-both", "req-window-a", "design-window-b", reachable.ID, 2)
	record(ctx, x.Workspace, "window-off-page", "req-window-b", "design-window-b", other.ID, 1)
	record(ctx, x.Workspace, "window-resolved", "req-window-a", "design-window-a", reachable.ID, 3)
	record(away, awayWorkspace, "window-away", "req-window-a", "design-window-a", awayTask.ID, 0)

	check := func(label string, ctx context.Context, requirements, tasks, want []string) {
		t.Helper()
		drift, err := st.ListRequirementPageDrift(ctx, requirements, tasks)
		requireOK(t, err)
		got := make([]string, len(drift))
		for i, item := range drift {
			got[i] = item.ID
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s: drift %v, want %v", label, got, want)
		}
		unresolved, err := st.ListUnresolvedDrift(ctx)
		requireOK(t, err)
		for _, item := range drift {
			if !slices.ContainsFunc(unresolved, func(whole monitor.Drift) bool { return reflect.DeepEqual(whole, item) }) {
				t.Fatalf("%s: drift %+v differs from the whole read", label, item)
			}
		}
	}
	count := func(label string, ctx context.Context, designs []string, want map[string]int) {
		t.Helper()
		got, err := st.ListPageDesignDriftCounts(ctx, designs)
		requireOK(t, err)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: design drift counts %v, want %v", label, got, want)
		}
	}
	page, tasks := []string{"req-window-a"}, []string{reachable.ID}
	designs := []string{"design-window-a", "design-window-b", "design-window-c"}
	check("before the resolution", ctx, page, tasks, []string{"window-both", "window-reachable", "window-resolved", "window-direct"})
	count("before the resolution", ctx, designs, map[string]int{"design-window-a": 2, "design-window-b": 2})
	_, err := st.ResolveDrift(ctx, "window-resolved", "change_reverted", "")
	requireOK(t, err)
	check("requirement or task", ctx, page, tasks, []string{"window-both", "window-reachable", "window-direct"})
	check("repeated IDs", ctx, []string{"req-window-a", "req-window-a"}, []string{reachable.ID, "", reachable.ID}, []string{"window-both", "window-reachable", "window-direct"})
	check("requirement only", ctx, page, nil, []string{"window-both", "window-direct"})
	check("task only", ctx, nil, tasks, []string{"window-both", "window-reachable"})
	check("another page", ctx, []string{"req-window-b"}, nil, []string{"window-off-page"})
	check("no ID", ctx, nil, nil, []string{})
	check("blank IDs", ctx, []string{""}, []string{""}, []string{})
	// The other workspace's task ID selects none of its drift here.
	check("other workspace's task", ctx, nil, []string{awayTask.ID}, []string{})
	check("second workspace", away, page, []string{awayTask.ID, reachable.ID}, []string{"window-away"})
	count("designs of the page", ctx, designs, map[string]int{"design-window-a": 1, "design-window-b": 2})
	count("one design", ctx, designs[:1], map[string]int{"design-window-a": 1})
	count("no design", ctx, nil, map[string]int{})
	count("second workspace", away, designs, map[string]int{"design-window-a": 1})
}
