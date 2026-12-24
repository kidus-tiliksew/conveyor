package lineagecontext

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func TestSelectionFreshnessAfterAttachmentAndZeroBudget(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	task := core.Task{ID: "fresh", Workspace: "demo", State: core.TaskRunning}
	if e := st.CreateTask(ctx, task); e != nil {
		t.Fatal(e)
	}
	roots := []core.LineageNode{{Type: core.LineageTask, ID: task.ID}}
	budget := Budget{Depth: 5, Nodes: 32, Links: 128, RenderableBytes: 65536, ArtifactRefs: 64, AuthorityNodes: 256}
	read := func(b Budget) Result {
		r, e := AssembleWithBudget(ctx, st, b, roots, task.ID, true)
		if e != nil {
			t.Fatal(e)
		}
		return r
	}
	first := read(budget)
	if read(budget).Snapshot.Revision != first.Snapshot.Revision {
		t.Fatal("unstable snapshot")
	}
	a, e := st.CreateArtifact(ctx, core.Artifact{Name: "correction.md", ContentType: "text/markdown", TaskID: task.ID}, []byte("correction"))
	if e != nil {
		t.Fatal(e)
	}
	next := read(budget)
	wire, e := json.Marshal(next)
	if e != nil {
		t.Fatal(e)
	}
	var legacy map[string]json.RawMessage
	if e = json.Unmarshal(wire, &legacy); e != nil {
		t.Fatal(e)
	}
	if _, duplicated := legacy["snapshot"]; duplicated {
		t.Fatal("internal snapshot bypassed the bounded freshness envelope")
	}
	delta := core.CompareContext(next.Snapshot, &first.Snapshot)
	if delta.Additions.Count != 1 || delta.Additions.Items[0].ArtifactID != a.ID || next.Snapshot.Revision == first.Snapshot.Revision {
		t.Fatal(delta)
	}
	// Observational ledger writes do not project edges or invalidate selection.
	if e = st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "context.refresh_observed", Payload: core.JSONPayload(map[string]string{"selection_revision": next.Snapshot.Revision})}); e != nil {
		t.Fatal(e)
	}
	if read(budget).Snapshot.Revision != next.Snapshot.Revision {
		t.Fatal("self-invalidating observation")
	}
	budget.ArtifactRefs = 0
	zero := read(budget)
	if zero.Snapshot.Omissions.Count != 1 || zero.Snapshot.Omissions.Items[0].ArtifactID != a.ID || len(zero.Artifacts) != 0 {
		t.Fatal(zero.Snapshot)
	}
	prior := zero.Snapshot.Revision
	_, e = st.CreateArtifact(ctx, core.Artifact{Name: "second.md", ContentType: "text/markdown", TaskID: task.ID}, []byte("second"))
	if e != nil {
		t.Fatal(e)
	}
	if read(budget).Snapshot.Revision == prior {
		t.Fatal("known omitted addition not detected")
	}
	budget.ArtifactRefs = 64
	budget.RenderableBytes = 0
	zero = read(budget)
	if zero.Snapshot.Omissions.Count != 2 || zero.Snapshot.Omissions.Items[0].OmissionReason != "renderable_bytes" {
		t.Fatal(zero.Snapshot)
	}
}

// TestCitedParentBudget assembles a child task's context once from its parent
// plan and once from the descriptor that a claim saves. At a budget that holds
// the parent item exactly, and at one byte less, both give the same selection,
// omissions, and digests. The plan holds a long backtick run, so its fence is
// part of the size.
func TestCitedParentBudget(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	parent := core.Task{ID: "budget-parent", Workspace: "demo", State: core.TaskRunning}
	child := core.Task{ID: "budget-child", Workspace: "demo", State: core.TaskRunning, ParentTaskID: parent.ID, OriginSpecVersion: 1, OriginSubID: "SUB-1"}
	for _, task := range []core.Task{parent, child} {
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: parent.ID, Content: citedParentPlan}); err != nil {
		t.Fatal(err)
	}
	saved, err := DescribeParentItem(ctx, st, child)
	if err != nil {
		t.Fatal(err)
	}
	roots := []core.LineageNode{{Type: core.LineageTask, ID: child.ID}}
	budget := Budget{Depth: 5, Nodes: 32, Links: 128, RenderableBytes: 65536, ArtifactRefs: 64, AuthorityNodes: 256}
	assemble := func(bytes int, options Options) Result {
		t.Helper()
		limited := budget
		limited.RenderableBytes = bytes
		result, err := AssembleWithOptions(ctx, st, limited, roots, child.ID, true, options)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	full := assemble(budget.RenderableBytes, Options{})
	if len(full.Items) != 1 || !strings.Contains(full.Items[0].Content, "PARENT-INTENT") || !saved.Present || saved.Bytes != len(full.Items[0].Content) || saved.FenceBytes != 8 {
		t.Fatalf("fixture item %+v and descriptor %+v", full.Items, saved)
	}
	thin := Options{Task: &core.Task{ID: child.ID, Workspace: "demo", ParentTaskID: parent.ID, OriginSpecVersion: 1, OriginSubID: "SUB-1"}, ParentItem: &saved}
	for _, tc := range []struct {
		name    string
		bytes   int
		omitted int
	}{{"exact fit", full.RenderedBytes, 0}, {"one byte short", full.RenderedBytes - 1, 1}} {
		want, got := assemble(tc.bytes, Options{}), assemble(tc.bytes, thin)
		if want.Omissions.RenderableBytes != tc.omitted || got.Omissions.RenderableBytes != tc.omitted {
			t.Fatalf("%s omits %d items from the plan and %d from the descriptor, want %d", tc.name, want.Omissions.RenderableBytes, got.Omissions.RenderableBytes, tc.omitted)
		}
		if !reflect.DeepEqual(got.Snapshot, want.Snapshot) || got.RenderedBytes != want.RenderedBytes || got.OmittedCount != want.OmittedCount || !reflect.DeepEqual(got.ExhaustionReasons, want.ExhaustionReasons) {
			t.Fatalf("%s: descriptor selection\n%+v\nwant\n%+v", tc.name, got.Snapshot, want.Snapshot)
		}
	}

	// A missing parent version has no item, by either way.
	orphan := child
	orphan.OriginSpecVersion = 9
	none, err := DescribeParentItem(ctx, st, orphan)
	if err != nil || none != (core.ParentItemDescriptor{}) {
		t.Fatalf("missing parent version = %+v, %v", none, err)
	}
	if got := assemble(budget.RenderableBytes, Options{Task: &orphan, ParentItem: &none}); len(got.Items) != 0 || got.Snapshot.Revision == full.Snapshot.Revision {
		t.Fatalf("missing parent version selected %+v", got.Items)
	}
}

const citedParentPlan = "## Intent\nPARENT-INTENT\n\n```````text\nquoted\n```````\n\n## Non-goals\nNothing else.\n\n```conveyor:acceptance\n- id: AC-1\n  criterion: Tests pass\n  verify: test\n  ref: ./...\n```\n\n```conveyor:decomposition\n- id: SUB-1\n  repo: conveyor\n  summary: Do the first part\n  depends_on: []\n```"
