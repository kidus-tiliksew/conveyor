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

	// A caller that already read the whole ledger selects a window from that
	// copy, so the copy must yield exactly the page, boundary, continuation,
	// and omitted payload lengths that the backend window read returns.
	t.Run("ledger window matches backend window", func(t *testing.T) {
		ledgerTask := core.Task{ID: "list-pages-" + core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", Branch: "list-pages-" + core.NewTaskID(), State: core.TaskRunning, CreatedAt: now}
		requireOK(t, st.CreateTask(ctx, ledgerTask))
		large := `{"text":"` + strings.Repeat("L", 600) + `"}`
		for i := range 9 {
			kind, payload := "ledger.shown", `{"step":`+fmt.Sprint(i)+`}`
			switch {
			case i%3 == 1:
				kind = "ledger.hidden"
			case i%4 == 0:
				payload = large
			}
			// Two events share each instant so the ID breaks the tie.
			requireOK(t, st.AppendEvent(ctx, core.Event{TaskID: ledgerTask.ID, Kind: kind, ActorID: "dispatcher", ActorRole: core.ActorSystem, At: now.Add(time.Duration(i/2) * time.Second), Payload: json.RawMessage(payload)}))
		}
		ledger, err := st.ListEvents(ctx, ledgerTask.ID)
		requireOK(t, err)
		shown := []string{"ledger.shown"}
		queries := []store.TaskEventWindowQuery{
			{TaskID: ledgerTask.ID, Kinds: shown, Descending: true, Limit: 3, MaxBytes: store.TaskEventWindowMaxBytes, PayloadLimit: 100},
			{TaskID: ledgerTask.ID, Kinds: shown, Descending: true, Limit: 50, MaxBytes: store.TaskEventWindowMaxBytes, PayloadLimit: 100},
			{TaskID: ledgerTask.ID, Limit: 4, MaxBytes: store.TaskEventWindowMaxBytes},
			{TaskID: ledgerTask.ID, Kind: "ledger.hidden", Limit: 50, MaxBytes: store.TaskEventWindowMaxBytes},
			{TaskID: ledgerTask.ID, Descending: true, Limit: 50, MaxBytes: 1000},
		}
		for i, query := range queries {
			want, err := st.ReadTaskEventWindow(ctx, query)
			requireOK(t, err)
			got, err := store.SelectTaskEventWindow(query, ledger)
			requireOK(t, err)
			requireSameTaskEventWindow(t, fmt.Sprintf("query %d", i), got, want)
			if !want.More || len(want.Events) == 0 {
				continue
			}
			// The captured boundary continues through the backend exactly as a
			// boundary the backend captured itself.
			next := query
			next.Boundary = &got.Boundary
			if query.Descending {
				next.Before = &store.TaskEventPosition{At: got.Events[0].At, ID: got.Events[0].ID}
			} else {
				last := got.Events[len(got.Events)-1]
				next.After = &store.TaskEventPosition{At: last.At, ID: last.ID}
			}
			want, err = st.ReadTaskEventWindow(ctx, next)
			requireOK(t, err)
			got, err = store.SelectTaskEventWindow(next, ledger)
			requireOK(t, err)
			requireSameTaskEventWindow(t, fmt.Sprintf("query %d continuation", i), got, want)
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
		page: func(ctx context.Context, page store.PageQuery) ([]core.Decision, int, error) {
			return st.ListDecisionPage(ctx, page, store.DecisionPageFilter{})
		},
		whole: st.ListDecisions,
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
			rows, _, err := st.ListDecisionPage(ctx, store.PageQuery{Limit: 40, Offset: offset}, store.DecisionPageFilter{})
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
		rows, _, err := st.ListDecisionPage(away, store.PageQuery{Limit: 1, Offset: 1}, store.DecisionPageFilter{})
		requireOK(t, err)
		if got := statuses(rows[0].Sweep); !slices.Equal(got, []string{"requirement req-window-a open", "system_design design-window-a open"}) {
			t.Fatalf("second workspace records = %v", got)
		}
	})

	t.Run("decisions by origin task", func(t *testing.T) { runCorpusWindowDecisionOrigin(t, x, away) })
	t.Run("drift of one page", func(t *testing.T) { runCorpusWindowDrift(t, x, away) })
}

// runCorpusWindowDecisionOrigin pins the origin task filter of the decision
// page. It runs after the 101 operator decisions exist, so the filter must
// pick the few task decisions out of a list longer than one page. Each
// backend keeps the unfiltered order, counts only the matching decisions,
// and stays in its workspace even where another workspace holds a decision
// that names the same task ID.
func runCorpusWindowDecisionOrigin(t *testing.T, x Fixture, away context.Context) {
	st, ctx := x.Backend, x.Context
	recorder, other, silent := newAggregateTask(t, x), newAggregateTask(t, x), newAggregateTask(t, x)
	record := func(ctx context.Context, id, taskID string, confirm bool) {
		t.Helper()
		_, err := st.ProposeDecision(ctx, core.Decision{ID: id, Statement: "Origin " + id + ".", Context: "Origin fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginImplementation, OriginTaskID: taskID})
		requireOK(t, err)
		if confirm {
			_, err = st.ConfirmDecision(ctx, id)
			requireOK(t, err)
		}
	}
	// DEC-110 sorts after DEC-102 by number even though it sorts first as
	// text, so the filtered page keeps the numeric order.
	record(ctx, "DEC-110", recorder.ID, false)
	record(ctx, "DEC-102", recorder.ID, true)
	record(ctx, "DEC-105", other.ID, true)
	record(ctx, "DEC-103", recorder.ID, false)
	_, err := st.DismissDecision(ctx, "DEC-103")
	requireOK(t, err)
	record(away, "DEC-104", recorder.ID, true)

	ids := func(rows []core.Decision) []string {
		out := make([]string, len(rows))
		for i, row := range rows {
			out[i] = row.ID
		}
		return out
	}
	byRecorder := store.DecisionPageFilter{OriginTaskID: recorder.ID}
	for _, c := range []struct {
		name   string
		ctx    context.Context
		filter store.DecisionPageFilter
		page   store.PageQuery
		want   []string
		total  int
	}{
		{name: "whole list", ctx: ctx, filter: byRecorder, page: store.PageQuery{Limit: 200}, want: []string{"DEC-102", "DEC-103", "DEC-110"}, total: 3},
		{name: "first window", ctx: ctx, filter: byRecorder, page: store.PageQuery{Limit: 2}, want: []string{"DEC-102", "DEC-103"}, total: 3},
		{name: "second window", ctx: ctx, filter: byRecorder, page: store.PageQuery{Limit: 2, Offset: 2}, want: []string{"DEC-110"}, total: 3},
		{name: "past the end", ctx: ctx, filter: byRecorder, page: store.PageQuery{Limit: 2, Offset: 3}, want: []string{}, total: 3},
		{name: "another task", ctx: ctx, filter: store.DecisionPageFilter{OriginTaskID: other.ID}, page: store.PageQuery{Limit: 200}, want: []string{"DEC-105"}, total: 1},
		{name: "task without decisions", ctx: ctx, filter: store.DecisionPageFilter{OriginTaskID: silent.ID}, page: store.PageQuery{Limit: 200}, want: []string{}, total: 0},
		{name: "unknown task", ctx: ctx, filter: store.DecisionPageFilter{OriginTaskID: "task-absent"}, page: store.PageQuery{Limit: 200}, want: []string{}, total: 0},
		{name: "second workspace", ctx: away, filter: byRecorder, page: store.PageQuery{Limit: 200}, want: []string{"DEC-104"}, total: 1},
	} {
		rows, total, err := st.ListDecisionPage(c.ctx, c.page, c.filter)
		requireOK(t, err)
		if got := ids(rows); rows == nil || !slices.Equal(got, c.want) || total != c.total {
			t.Fatalf("%s: rows %v of %d, want %v of %d", c.name, got, total, c.want, c.total)
		}
	}

	// A filtered row is the same record that the unfiltered page serves,
	// supersession records included.
	filtered, _, err := st.ListDecisionPage(ctx, store.PageQuery{Limit: 200}, byRecorder)
	requireOK(t, err)
	for _, row := range filtered {
		if row.OriginTaskID != recorder.ID || row.Origin != core.DecisionOriginImplementation {
			t.Fatalf("%s: origin %s task %q, want implementation by %s", row.ID, row.Origin, row.OriginTaskID, recorder.ID)
		}
		single, err := st.GetDecision(ctx, row.ID)
		requireOK(t, err)
		if !reflect.DeepEqual(row, single) {
			t.Fatalf("%s: filtered page row %+v, single read %+v", row.ID, row, single)
		}
	}

	// The zero filter still serves every decision of the workspace.
	_, total, err := st.ListDecisionPage(ctx, store.PageQuery{Limit: 1}, store.DecisionPageFilter{})
	requireOK(t, err)
	if total != 105 {
		t.Fatalf("unfiltered total = %d, want 105", total)
	}
	if _, total, err = st.ListDecisionPage(away, store.PageQuery{Limit: 1}, store.DecisionPageFilter{}); err != nil || total != 3 {
		t.Fatalf("second workspace unfiltered total = %d, err %v, want 3", total, err)
	}
	for _, page := range []store.PageQuery{{Limit: 0}, {Limit: 1, Offset: -1}} {
		if rows, total, err := st.ListDecisionPage(ctx, page, byRecorder); err == nil || rows != nil || total != 0 {
			t.Fatalf("page %+v: rows %v of %d, err %v, want a refusal", page, ids(rows), total, err)
		}
	}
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

// runHistoryLinksWindow pins the paged artifact, crate, and blueprint reads and
// the three reads that one page of blueprints joins. Each page keeps the
// unpaged read's rows and order, counts the whole list, and stays in its
// workspace (DEC-197 rule 5; component-persistence; component-http-api).
// Each expected order is stated here, apart from the backends' own sorting.
func runHistoryLinksWindow(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	suffix := core.NewTaskID()[:6] + core.NewTaskID()[7:]
	awayWorkspace := x.Workspace + "-history-" + suffix
	away := store.WithWorkspace(ctx, awayWorkspace)
	_, err := st.BootstrapWorkspaceConfig(away, &config.Config{Workspace: awayWorkspace, Repos: x.Config.Repos})
	requireOK(t, err)
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

	// Task IDs are unique across workspaces on PostgreSQL, so each workspace
	// has its own tasks. Requirement, session, and artifact IDs repeat.
	taskID := func(name string) string { return "history-" + suffix + "-" + name }
	task := func(scope context.Context, name, parent, sub string, version int, state core.TaskState, created time.Time, dependencies ...string) string {
		t.Helper()
		workspace, _ := store.WorkspaceFromContext(scope)
		id := taskID(name)
		if parent != "" {
			parent = taskID(parent)
		}
		requireOK(t, st.CreateTaskWithDependencies(scope, core.Task{
			ID: id, Workspace: workspace, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/" + id, Title: name, Body: "Body of " + name,
			State: state, NextStage: core.StageImplement, CreatedAt: created, ParentTaskID: parent, OriginSpecVersion: version, OriginSubID: sub,
		}, dependencies))
		return id
	}
	blocker := task(ctx, "blocker", "", "", 0, core.TaskQueued, at)
	// Two anchors share a creation time, and the later ID is stored first.
	task(ctx, "anchor-b", "", "", 0, core.TaskQueued, at.Add(time.Hour))
	task(ctx, "anchor-a", "", "", 0, core.TaskQueued, at.Add(time.Hour), blocker)
	task(ctx, "anchor-new", "", "", 0, core.TaskMerged, at.Add(2*time.Hour))
	task(ctx, "leaf", "", "", 0, core.TaskQueued, at.Add(3*time.Hour))
	// PostgreSQL keeps one live child per sub ID, so the children that share a
	// version and a sub ID, which only their IDs order, are closed.
	task(ctx, "child-z", "anchor-a", "SUB-1", 1, core.TaskClosed, at.Add(4*time.Hour))
	task(ctx, "child-y", "anchor-a", "SUB-2", 1, core.TaskMerged, at.Add(4*time.Hour))
	task(ctx, "child-x", "anchor-a", "SUB-1", 2, core.TaskQueued, at.Add(4*time.Hour))
	task(ctx, "child-w", "anchor-a", "SUB-1", 1, core.TaskClosed, at.Add(4*time.Hour))
	task(ctx, "child-b", "anchor-b", "SUB-1", 1, core.TaskQueued, at.Add(4*time.Hour))
	task(ctx, "child-new", "anchor-new", "SUB-1", 1, core.TaskMerged, at.Add(4*time.Hour))
	// A child can be an anchor itself.
	task(ctx, "grandchild", "child-x", "SUB-1", 1, core.TaskQueued, at.Add(5*time.Hour))
	task(away, "away-anchor", "", "", 0, core.TaskQueued, at.Add(time.Hour))
	task(away, "away-child", "away-anchor", "SUB-1", 1, core.TaskQueued, at.Add(time.Hour))
	requireOK(t, st.QueueGitHubLifecycle(ctx, core.GitHubLifecycle{TaskID: taskID("anchor-a"), Repository: "acme/conveyor", SpecVersion: 1}))

	requirement := func(scope context.Context, id, title string) {
		t.Helper()
		_, version, err := st.CreateRequirement(scope, core.Requirement{ID: id, Slug: id, Title: title}, core.RequirementVersion{Content: "# " + title, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Page the list."}}, Origin: core.RequirementOriginOperator})
		requireOK(t, err)
		_, _, err = st.ConfirmRequirementVersion(scope, id, version.Version)
		requireOK(t, err)
	}
	for _, id := range []string{"req-history-d", "req-history-c", "req-history-b", "req-history-a"} {
		requirement(ctx, id, "Home "+id)
	}
	requirement(away, "req-history-a", "Away req-history-a")
	requirement(away, "req-history-away", "Away only")
	_, design, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-history", Slug: "design-history", Title: "Design", Category: "component design"}, core.SystemDesignVersion{Content: "# Design\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator})
	requireOK(t, err)
	_, _, err = st.ConfirmSystemDesignVersion(ctx, "design-history", design.Version)
	requireOK(t, err)

	t.Run("artifacts", func(t *testing.T) { runHistoryLinksArtifacts(t, st, ctx, away, at, taskID) })
	t.Run("crates", func(t *testing.T) { runHistoryLinksCrates(t, x, away) })

	taskKey := func(row core.Task) string { return row.ID }
	anchors := []string{taskID("child-x"), taskID("anchor-new"), taskID("anchor-a"), taskID("anchor-b")}
	corpusWindowRead[core.Task]{name: "blueprints", limit: 3, key: taskKey, want: anchors, away: []string{taskID("away-anchor")},
		page: st.ListBlueprintPage,
		whole: func(ctx context.Context) ([]core.Task, error) {
			workspace, _ := store.WorkspaceFromContext(ctx)
			tasks, err := st.ListTasks(ctx)
			tasks = slices.DeleteFunc(tasks, func(task core.Task) bool {
				return task.Workspace != workspace || !core.BlueprintAnchor(task)
			})
			// The memory store leaves the order of equal sub IDs open.
			for i := range tasks {
				slices.SortFunc(tasks[i].Children, func(a, b core.TaskRelation) int {
					return cmp.Or(cmp.Compare(a.OriginSpecVersion, b.OriginSpecVersion), cmp.Compare(a.OriginSubID, b.OriginSubID), cmp.Compare(a.ID, b.ID))
				})
			}
			return tasks, err
		},
	}.run(t, ctx, away)

	t.Run("blueprint relations", func(t *testing.T) {
		rows, _, err := st.ListBlueprintPage(ctx, store.PageQuery{Limit: 200})
		requireOK(t, err)
		children := map[string][]string{}
		for _, row := range rows {
			for _, child := range row.Children {
				children[row.ID] = append(children[row.ID], child.ID)
			}
		}
		if want := map[string][]string{
			taskID("child-x"):    {taskID("grandchild")},
			taskID("anchor-new"): {taskID("child-new")},
			taskID("anchor-a"):   {taskID("child-w"), taskID("child-z"), taskID("child-y"), taskID("child-x")},
			taskID("anchor-b"):   {taskID("child-b")},
		}; !reflect.DeepEqual(children, want) {
			t.Fatalf("children %v, want %v", children, want)
		}
		row := rows[2]
		if row.Body != "Body of anchor-a" || row.GitHub == nil || !slices.Equal(row.BlockingTaskIDs, []string{blocker}) {
			t.Fatalf("anchor %+v lacks its body, forge record, or blocker", row)
		}
		// A child in another workspace makes no anchor here. The databases
		// refuse such a child, and the memory store keeps it.
		foreign := core.Task{ID: taskID("foreign-child"), Workspace: awayWorkspace, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/" + taskID("foreign-child"),
			Title: "foreign", State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: at, ParentTaskID: taskID("leaf")}
		if refused := st.CreateTask(away, foreign); refused == nil {
			kept, err := st.GetTask(away, foreign.ID)
			requireOK(t, err)
			if kept.ParentTaskID != taskID("leaf") {
				t.Fatalf("foreign child = %+v, want it under the leaf", kept)
			}
		}
		again, total, err := st.ListBlueprintPage(ctx, store.PageQuery{Limit: 200})
		requireOK(t, err)
		if total != len(anchors) || !reflect.DeepEqual(again, rows) {
			t.Fatalf("a child in another workspace changed the page to %d rows of %d", len(again), total)
		}
	})

	t.Run("links of one page", func(t *testing.T) {
		propose := func(scope context.Context, task, requirement string, confirm bool) {
			t.Helper()
			_, err := st.ProposeRequirementServes(scope, taskID(task), requirement, core.RequirementServesPlanning, confirm)
			requireOK(t, err)
		}
		propose(ctx, "anchor-a", "req-history-c", true)
		propose(ctx, "anchor-a", "req-history-b", false)
		propose(ctx, "anchor-a", "req-history-a", true)
		propose(ctx, "anchor-a", "req-history-d", false)
		_, err := st.DismissRequirementServes(ctx, taskID("anchor-a"), "req-history-d")
		requireOK(t, err)
		propose(ctx, "anchor-b", "req-history-a", true)
		propose(ctx, "leaf", "req-history-b", true)
		propose(away, "away-anchor", "req-history-a", true)
		_, _, err = st.ProposeTaskContext(ctx, core.TaskContextProposalInput{TaskID: taskID("anchor-a"), TargetKind: core.TaskContextProposalSystemDesign, TargetID: "design-history", Source: core.TaskContextProposalPlanning, Justification: "Another target kind."})
		requireOK(t, err)

		read := func(scope context.Context, names ...string) map[string][]core.RequirementServesLink {
			t.Helper()
			ids := make([]string, len(names))
			for i, name := range names {
				ids[i] = taskID(name)
			}
			links, err := st.ListBlueprintLinks(scope, ids)
			requireOK(t, err)
			byTask := map[string][]core.RequirementServesLink{}
			for _, link := range links {
				byTask[link.BlueprintTaskID] = append(byTask[link.BlueprintTaskID], link)
			}
			return byTask
		}
		whole, err := st.ListRequirementServes(ctx)
		requireOK(t, err)
		want := map[string][]core.RequirementServesLink{}
		for _, link := range whole {
			if link.BlueprintTaskID != taskID("leaf") {
				want[link.BlueprintTaskID] = append(want[link.BlueprintTaskID], link)
			}
		}
		// The selection repeats an ID and names the other workspace's anchor.
		got := read(ctx, "anchor-b", "anchor-a", "anchor-b", "away-anchor")
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("links %+v, want %+v", got, want)
		}
		states := []string{}
		for _, link := range got[taskID("anchor-a")] {
			states = append(states, link.RequirementID+" "+string(link.State))
		}
		if want := []string{"req-history-a confirmed", "req-history-b proposed", "req-history-c confirmed", "req-history-d dismissed"}; !slices.Equal(states, want) {
			t.Fatalf("links of one anchor %v, want %v", states, want)
		}
		other := read(away, "anchor-a", "anchor-b", "away-anchor")
		if len(other) != 1 || len(other[taskID("away-anchor")]) != 1 {
			t.Fatalf("second workspace links = %+v, want its own link only", other)
		}
	})

	t.Run("requirements of one page", func(t *testing.T) {
		requireOK(t, st.ArchiveRequirement(ctx, "req-history-c", "operator", nil))
		selection := []string{"req-history-d", "req-history-c", "req-history-away", "req-history-a", "req-history-absent", "req-history-a"}
		for _, scope := range []struct {
			ctx  context.Context
			want []string
		}{{ctx, []string{"req-history-a", "req-history-d"}}, {away, []string{"req-history-a", "req-history-away"}}} {
			rows, err := st.ListBlueprintRequirements(scope.ctx, selection)
			requireOK(t, err)
			got := make([]string, len(rows))
			for i, row := range rows {
				got[i] = row.ID
				single, err := st.GetRequirement(scope.ctx, row.ID)
				requireOK(t, err)
				if !reflect.DeepEqual(row, single) {
					t.Fatalf("requirement %+v, single read %+v", row, single)
				}
			}
			if !slices.Equal(got, scope.want) {
				t.Fatalf("requirements %v, want %v", got, scope.want)
			}
		}
	})

	t.Run("sessions of one page", func(t *testing.T) {
		session := func(scope context.Context, id, task string) {
			t.Helper()
			_, err := st.CreatePlanningSession(scope, core.PlanningSession{ID: id, Title: id, Goal: core.PlanningGoalBlueprint})
			requireOK(t, err)
			if task != "" {
				_, err = st.FinalizePlanningSession(scope, store.PlanningFinalizeRequest{SessionID: id, TaskID: taskID(task)})
				requireOK(t, err)
			}
		}
		session(ctx, "session-history-b", "anchor-a")
		session(ctx, "session-history-a", "anchor-a")
		session(ctx, "session-history-c", "anchor-b")
		session(ctx, "session-history-leaf", "leaf")
		session(ctx, "session-history-open", "")
		session(away, "session-history-a", "away-anchor")
		selection := []string{taskID("anchor-b"), taskID("away-anchor"), taskID("anchor-a"), taskID("anchor-a")}
		whole, err := st.ListPlanningSessions(ctx)
		requireOK(t, err)
		want := slices.DeleteFunc(whole, func(session core.PlanningSession) bool {
			return !slices.Contains(selection, session.ProducedTaskID)
		})
		got, err := st.ListBlueprintSessions(ctx, selection)
		requireOK(t, err)
		if len(got) != 3 || !reflect.DeepEqual(got, want) {
			t.Fatalf("sessions %+v, want %+v", got, want)
		}
		other, err := st.ListBlueprintSessions(away, selection)
		requireOK(t, err)
		if len(other) != 1 || other[0].ID != "session-history-a" || other[0].ProducedTaskID != taskID("away-anchor") {
			t.Fatalf("second workspace sessions = %+v, want its own session only", other)
		}
	})

	t.Run("empty selection", func(t *testing.T) {
		for _, ids := range [][]string{nil, {""}} {
			links, linksErr := st.ListBlueprintLinks(ctx, ids)
			requirements, requirementsErr := st.ListBlueprintRequirements(ctx, ids)
			sessions, sessionsErr := st.ListBlueprintSessions(ctx, ids)
			if err := errors.Join(linksErr, requirementsErr, sessionsErr); err != nil || links == nil || requirements == nil || sessions == nil || len(links)+len(requirements)+len(sessions) != 0 {
				t.Fatalf("no ID selects links %v, requirements %v, sessions %v, err %v", links, requirements, sessions, err)
			}
		}
	})
}

// historyLinksArtifactKey is the reader key of one artifact row: its link.
func historyLinksArtifactKey(row core.Artifact) string {
	return strings.Join([]string{row.ID, string(row.Role), row.TaskID, row.RequirementID, row.PlanningSessionID}, "|")
}

// runHistoryLinksArtifacts lists linked, unlinked, and repeatedly linked files.
func runHistoryLinksArtifacts(t *testing.T, st store.Backend, ctx, away context.Context, at time.Time, taskID func(string) string) {
	for _, scope := range []context.Context{ctx, away} {
		_, err := st.CreatePlanningSession(scope, core.PlanningSession{ID: "session-history-files", Title: "Files", Goal: core.PlanningGoalBlueprint})
		requireOK(t, err)
	}
	type stored struct {
		created time.Time
		row     core.Artifact
	}
	save := func(scope context.Context, content string, created time.Time, links ...core.Artifact) []stored {
		t.Helper()
		out := []stored{}
		for _, link := range links {
			link.Name, link.ContentType, link.CreatedAt = "file.txt", "text/plain", created
			row, err := st.CreateArtifact(scope, link, []byte(content))
			requireOK(t, err)
			out = append(out, stored{created, row})
		}
		return out
	}
	owners := func(a, b core.Artifact) int {
		return cmp.Or(cmp.Compare(a.TaskID, b.TaskID), cmp.Compare(a.RequirementID, b.RequirementID), cmp.Compare(a.PlanningSessionID, b.PlanningSessionID))
	}
	keys := func(rows ...[]stored) []string {
		all := slices.Concat(rows...)
		// Creation time, ID, role, task, requirement, then session, bytewise.
		slices.SortFunc(all, func(a, b stored) int {
			return cmp.Or(a.created.Compare(b.created), cmp.Compare(a.row.ID, b.row.ID), cmp.Compare(a.row.Role, b.row.Role), owners(a.row, b.row))
		})
		out := make([]string, len(all))
		for i, item := range all {
			out[i] = historyLinksArtifactKey(item.row)
		}
		return out
	}
	const input, audit = core.ArtifactRoleTaskContext, core.ArtifactRoleGeneratedAudit
	// One file has six links, stored in the reverse of the served order.
	shared := []core.Artifact{
		{Role: input, TaskID: taskID("anchor-b")}, {Role: input, TaskID: taskID("anchor-a")},
		{Role: input, RequirementID: "req-history-b"}, {Role: input, RequirementID: "req-history-a"},
		{Role: input, PlanningSessionID: "session-history-files"}, {Role: audit, TaskID: taskID("anchor-b")},
	}
	want := keys(
		save(ctx, "shared", at.Add(time.Minute), shared...),
		save(ctx, "unlinked", at.Add(time.Minute), core.Artifact{Role: input}),
		save(ctx, "newest", at.Add(time.Hour), core.Artifact{Role: input, TaskID: taskID("leaf")}),
		save(ctx, "oldest", at, core.Artifact{Role: input, TaskID: taskID("leaf")}),
	)
	awayKeys := keys(
		save(away, "shared", at.Add(2*time.Minute), core.Artifact{Role: input, TaskID: taskID("away-anchor")}, core.Artifact{Role: input, RequirementID: "req-history-a"}),
		save(away, "away", at.Add(24*time.Hour), core.Artifact{Role: input}),
	)
	corpusWindowRead[core.Artifact]{name: "links", limit: 4, key: historyLinksArtifactKey, want: want, away: awayKeys,
		page: st.ListArtifactPage,
		whole: func(ctx context.Context) ([]core.Artifact, error) {
			rows, err := st.ListArtifacts(ctx)
			// The unpaged read leaves the order of links that share a role open.
			slices.SortStableFunc(rows, func(a, b core.Artifact) int {
				if !a.CreatedAt.Equal(b.CreatedAt) || a.ID != b.ID || a.Role != b.Role {
					return 0
				}
				return owners(a, b)
			})
			return rows, err
		},
	}.run(t, ctx, away)
}

// runHistoryLinksCrates lists crates whose dates and names only a bytewise
// order separates, under each state filter.
func runHistoryLinksCrates(t *testing.T, x Fixture, away context.Context) {
	st, ctx := x.Backend, x.Context
	type stored struct {
		name, date, id string
		closed         bool
	}
	crate := func(scope context.Context, name, date string, closed bool, requirements ...string) stored {
		t.Helper()
		input := store.CrateInput{Name: name, RequirementIDs: requirements}
		if date != "" {
			input.TargetDate = crateText(date)
		}
		created, err := st.CreateCrate(scope, input)
		requireOK(t, err)
		return stored{name, date, created.ID, closed}
	}
	// This is the served order, except that the twins are ordered by ID below.
	home := []stored{
		crate(ctx, "Shut early", "2026-01-01", true, "req-history-a"),
		crate(ctx, "Zulu", "2027-01-01", false, "req-history-b", "req-history-a"),
		crate(ctx, "able", "2027-01-01", false),
		crate(ctx, "Alpha", "2027-06-01", false, "req-history-c"),
		crate(ctx, "Bravo", "", false),
		crate(ctx, "alpha", "", false),
		crate(ctx, "twin", "", false),
		crate(ctx, "twin", "", false),
		crate(ctx, "\u00c9tude", "", true),
	}
	if home[6].id > home[7].id {
		home[6], home[7] = home[7], home[6]
	}
	other := []stored{crate(away, "Zulu", "2025-01-01", false, "req-history-a"), crate(away, "alpha", "", true)}
	for i, row := range slices.Concat(home, other) {
		scope := x
		if i >= len(home) {
			scope.Context = away
			scope.Workspace, _ = store.WorkspaceFromContext(away)
		}
		if i%2 == 0 {
			crateTask(t, scope, core.TaskQueued, row.id)
			crateTask(t, scope, core.TaskMerged, row.id)
		}
		if i%3 == 0 {
			_, err := st.RecordCrateBriefing(scope.Context, store.CrateBriefing{CrateID: row.id, Fingerprint: "fp-" + row.id, Headline: "Headline " + row.id, Account: "Account.", Model: "m", GeneratedBy: "user:usr_history"})
			requireOK(t, err)
		}
		if row.closed {
			closed := store.CrateClosed
			_, err := st.UpdateCrate(scope.Context, row.id, store.CratePatch{State: &closed})
			requireOK(t, err)
		}
	}
	for _, state := range []store.CrateState{store.CrateOpen, store.CrateClosed, ""} {
		selected := func(rows []stored) []string {
			ids := []string{}
			for _, row := range rows {
				if state == "" || row.closed == (state == store.CrateClosed) {
					ids = append(ids, row.id)
				}
			}
			return ids
		}
		query := store.CrateListQuery{State: state}
		corpusWindowRead[store.CrateListRow]{name: "state=" + string(state), limit: 3, want: selected(home), away: selected(other),
			key: func(row store.CrateListRow) string { return row.ID },
			page: func(ctx context.Context, page store.PageQuery) ([]store.CrateListRow, int, error) {
				return st.ListCrateWithBriefingsPage(ctx, query, page)
			},
			whole: func(ctx context.Context) ([]store.CrateListRow, error) {
				return st.ListCratesWithBriefings(ctx, query)
			},
		}.run(t, ctx, away)
	}
	rows, _, err := st.ListCrateWithBriefingsPage(ctx, store.CrateListQuery{}, store.PageQuery{Limit: 2})
	requireOK(t, err)
	if len(rows) != 2 || rows[0].Briefing == nil || rows[0].Briefing.Headline != "Headline "+home[0].id || rows[1].Briefing != nil ||
		rows[0].OpenTaskCount != 1 || rows[0].MergedTaskCount != 1 || rows[0].TotalTaskCount != 2 || rows[1].TotalTaskCount != 0 ||
		!slices.Equal(rows[1].RequirementIDs, []string{"req-history-a", "req-history-b"}) {
		t.Fatalf("first page %+v lacks its counts, declared list, or headline", rows)
	}
}

// HistoryLinksScope is the operator context that SeedHistoryLinks writes with.
func HistoryLinksScope(t *testing.T, workspace string) context.Context {
	t.Helper()
	return store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: "operator", Role: core.ActorHuman}), workspace)
}

// SeedHistoryLinks stores anchors blueprints with one child and an approved
// plan each, and returns the newest. The newest also has two links, of which
// one is confirmed, one file, and one planning session. The oldest blueprint, a
// task with no child, and a second workspace hold the same kinds of rows, which
// no page of the first anchors reads.
func SeedHistoryLinks(t *testing.T, st store.Backend, home string, anchors int) string {
	t.Helper()
	ctx, away := HistoryLinksScope(t, home), HistoryLinksScope(t, home+"-away")
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for _, workspace := range []string{home, home + "-away"} {
		_, err := st.BootstrapWorkspaceConfig(HistoryLinksScope(t, workspace), &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", Base: "main"}}})
		requireOK(t, err)
	}
	suffix := core.NewTaskID()
	id := func(name string, n int) string { return fmt.Sprintf("history-%s-%s-%03d", suffix, name, n) }
	task := func(scope context.Context, id, parent string, n int) error {
		workspace, _ := store.WorkspaceFromContext(scope)
		return st.CreateTask(scope, core.Task{ID: id, Workspace: workspace, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/" + id, Title: id,
			State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: at.Add(time.Duration(n) * time.Second), ParentTaskID: parent})
	}
	blueprint := func(scope context.Context, name string, n int) error {
		if err := task(scope, id(name, n), "", n); err != nil {
			return err
		}
		if err := task(scope, id(name+"-child", n), id(name, n), n); err != nil {
			return err
		}
		plan, err := st.CreateSpecVersion(scope, core.SpecVersion{TaskID: id(name, n), Content: "# Plan", Acceptance: json.RawMessage(`[]`), Decomposition: json.RawMessage(`[]`)})
		if err != nil {
			return err
		}
		return st.ApproveSpecVersion(scope, id(name, n), plan.Version)
	}
	// Four writers keep the seed short. Each writes its own tasks.
	failures := make(chan error, 4)
	for writer := range cap(failures) {
		go func() {
			var err error
			for n := writer + 1; n <= anchors && err == nil; n += cap(failures) {
				err = blueprint(ctx, "anchor", n)
			}
			failures <- err
		}()
	}
	for range cap(failures) {
		requireOK(t, <-failures)
	}
	requireOK(t, blueprint(away, "away", 1))
	requireOK(t, task(ctx, id("leaf", 1), "", anchors+1))
	for _, scope := range []context.Context{ctx, away} {
		for _, requirement := range []string{"req-history-1", "req-history-2", "req-history-3"} {
			_, version, err := st.CreateRequirement(scope, core.Requirement{ID: requirement, Slug: requirement, Title: requirement}, core.RequirementVersion{Content: "# " + requirement, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Bound the read."}}, Origin: core.RequirementOriginOperator})
			requireOK(t, err)
			_, _, err = st.ConfirmRequirementVersion(scope, requirement, version.Version)
			requireOK(t, err)
		}
	}
	for _, owner := range []struct {
		scope context.Context
		task  string
	}{{ctx, id("anchor", anchors)}, {ctx, id("anchor", 1)}, {ctx, id("leaf", 1)}, {away, id("away", 1)}} {
		for _, requirement := range []string{"req-history-1", "req-history-2"} {
			_, err := st.ProposeRequirementServes(owner.scope, owner.task, requirement, core.RequirementServesPlanning, requirement == "req-history-1")
			requireOK(t, err)
		}
		_, err := st.CreateArtifact(owner.scope, core.Artifact{Name: "file.txt", ContentType: "text/plain", TaskID: owner.task, CreatedAt: at}, []byte(owner.task))
		requireOK(t, err)
		session := "session-" + owner.task
		_, err = st.CreatePlanningSession(owner.scope, core.PlanningSession{ID: session, Title: session, Goal: core.PlanningGoalBlueprint})
		requireOK(t, err)
		_, err = st.FinalizePlanningSession(owner.scope, store.PlanningFinalizeRequest{SessionID: session, TaskID: owner.task})
		requireOK(t, err)
	}
	// A second link of one file makes four artifact rows.
	_, err := st.CreateArtifact(ctx, core.Artifact{Name: "file.txt", ContentType: "text/plain", RequirementID: "req-history-1", CreatedAt: at}, []byte(id("leaf", 1)))
	requireOK(t, err)
	for n, scope := range []context.Context{ctx, ctx, ctx, away} {
		crate, err := st.CreateCrate(scope, store.CrateInput{Name: fmt.Sprintf("Crate %d", n), RequirementIDs: []string{"req-history-1"}})
		requireOK(t, err)
		_, err = st.RecordCrateBriefing(scope, store.CrateBriefing{CrateID: crate.ID, Fingerprint: "fp", Headline: "Headline.", Account: "Account.", Model: "m", GeneratedBy: "user:usr_history"})
		requireOK(t, err)
	}
	return id("anchor", anchors)
}

func requireSameTaskEventWindow(t *testing.T, label string, got, want store.TaskEventWindow) {
	t.Helper()
	if got.Boundary != want.Boundary || got.More != want.More || !reflect.DeepEqual(eventIDs(got.Events), eventIDs(want.Events)) {
		t.Fatalf("%s: ledger window boundary=%+v more=%v ids=%v, backend boundary=%+v more=%v ids=%v", label, got.Boundary, got.More, eventIDs(got.Events), want.Boundary, want.More, eventIDs(want.Events))
	}
	if len(got.OmittedPayloadBytes)+len(want.OmittedPayloadBytes) > 0 && !reflect.DeepEqual(got.OmittedPayloadBytes, want.OmittedPayloadBytes) {
		t.Fatalf("%s: ledger omitted %v, backend omitted %v", label, got.OmittedPayloadBytes, want.OmittedPayloadBytes)
	}
	for i := range want.Events {
		g, w := got.Events[i], want.Events[i]
		if g.Kind != w.Kind || g.ActorID != w.ActorID || g.ActorRole != w.ActorRole || g.JobID != w.JobID || !g.At.Equal(w.At) || string(g.Payload) != string(w.Payload) {
			t.Fatalf("%s: event %d differs: ledger %+v, backend %+v", label, w.ID, g, w)
		}
	}
}
