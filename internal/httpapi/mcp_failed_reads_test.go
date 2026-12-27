package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// faultReadStore answers one named read with err and counts how often that
// read ran. Every other read reaches the real store.
type faultReadStore struct {
	store.Store
	read string
	err  error
	hits int
}

func (s *faultReadStore) fault(method, id string) error {
	if s.read != method+" "+id {
		return nil
	}
	s.hits++
	return s.err
}

func (s *faultReadStore) GetTask(ctx context.Context, id string) (core.Task, error) {
	if err := s.fault("GetTask", id); err != nil {
		return core.Task{}, err
	}
	return s.Store.GetTask(ctx, id)
}

func (s *faultReadStore) GetDecision(ctx context.Context, id string) (core.Decision, error) {
	if err := s.fault("GetDecision", id); err != nil {
		return core.Decision{}, err
	}
	return s.Store.GetDecision(ctx, id)
}

func (s *faultReadStore) GetRequirement(ctx context.Context, id string) (core.Requirement, error) {
	if err := s.fault("GetRequirement", id); err != nil {
		return core.Requirement{}, err
	}
	return s.Store.GetRequirement(ctx, id)
}

func (s *faultReadStore) GetRequirementVersion(ctx context.Context, id string, version int) (core.RequirementVersion, error) {
	if err := s.fault("GetRequirementVersion", id); err != nil {
		return core.RequirementVersion{}, err
	}
	return s.Store.GetRequirementVersion(ctx, id, version)
}

func (s *faultReadStore) GetSystemDesign(ctx context.Context, id string) (core.SystemDesign, error) {
	if err := s.fault("GetSystemDesign", id); err != nil {
		return core.SystemDesign{}, err
	}
	return s.Store.GetSystemDesign(ctx, id)
}

func (s *faultReadStore) GetSystemDesignVersion(ctx context.Context, id string, version int) (core.SystemDesignVersion, error) {
	if err := s.fault("GetSystemDesignVersion", id); err != nil {
		return core.SystemDesignVersion{}, err
	}
	return s.Store.GetSystemDesignVersion(ctx, id, version)
}

func (s *faultReadStore) GetReferenceDocument(ctx context.Context, id string) (core.ReferenceDocument, error) {
	if err := s.fault("GetReferenceDocument", id); err != nil {
		return core.ReferenceDocument{}, err
	}
	return s.Store.GetReferenceDocument(ctx, id)
}

func (s *faultReadStore) GetReferenceDocumentVersion(ctx context.Context, id string, version int) (core.ReferenceDocumentVersion, error) {
	if err := s.fault("GetReferenceDocumentVersion", id); err != nil {
		return core.ReferenceDocumentVersion{}, err
	}
	return s.Store.GetReferenceDocumentVersion(ctx, id, version)
}

const failedReadRequestID = "host/failed-read-1"

func failedReadCall(t *testing.T, handler http.Handler, tool string, args map[string]any) (string, bool) {
	t.Helper()
	arguments := map[string]any{"workspace_id": "demo"}
	maps.Copy(arguments, args)
	wire, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": arguments}})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(string(wire)))
	request.Header.Set("Authorization", "Bearer reader")
	request.Header.Set("X-Request-Id", failedReadRequestID)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return decodeMCPToolText(t, response.Body.Bytes())
}

// seedFailedReads stores one task with an attached requirement and design, a
// proposed requirement and design, a decision, and a reference document.
func seedFailedReads(t *testing.T, st store.Store, ctx context.Context) {
	t.Helper()
	for _, id := range []string{"req-attached", "req-proposed"} {
		_, version, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Title: id}, core.RequirementVersion{Content: "# " + id, Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Keep it."}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = st.ConfirmRequirementVersion(ctx, id, version.Version); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"design-attached", "design-proposed"} {
		_, version, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: id, Title: id, Category: "Component"}, core.SystemDesignVersion{Content: "# " + id + "\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/" + id + "/**\n```", Origin: core.SystemDesignOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = st.ConfirmSystemDesignVersion(ctx, id, version.Version); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := st.CreateReferenceDocument(ctx, core.ReferenceDocument{ID: "ref-notes", Name: "Notes"}, core.ReferenceDocumentVersion{Content: "# Notes", Filename: "notes.md", ContentType: "text/markdown"}); err != nil {
		t.Fatal(err)
	}
	decision, err := st.ProposeDecision(ctx, core.Decision{ID: "DEC-1", Statement: "Keep it.", Context: "Fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.ConfirmDecision(ctx, decision.ID); err != nil {
		t.Fatal(err)
	}
	task := core.Task{ID: "read-task", Workspace: "demo", Repo: "conveyor", Title: "Read", State: core.TaskQueued}
	if err = st.CreateTaskWithDependenciesAndContext(ctx, task, nil, store.TaskContextInput{RequirementIDs: []string{"req-attached"}, DesignIDs: []string{"design-attached"}}); err != nil {
		t.Fatal(err)
	}
	proposer := store.WithActor(ctx, store.Actor{ID: "agent:triage", Role: core.ActorAgent})
	for kind, id := range map[core.TaskContextProposalTargetKind]string{core.TaskContextProposalRequirement: "req-proposed", core.TaskContextProposalSystemDesign: "design-proposed"} {
		if _, _, err = st.ProposeTaskContext(proposer, core.TaskContextProposalInput{TaskID: task.ID, TargetKind: kind, TargetID: id, Source: core.TaskContextProposalTriage, Justification: "fixture"}); err != nil {
			t.Fatal(err)
		}
	}
}

// TestMCPFailedReadsAreNotMissingRecords fails each store read behind the
// single-record read tools. A backend or context failure answers the internal
// error with the request ID, a missing record keeps its own answer, and the
// same call succeeds once the store reads again.
func TestMCPFailedReadsAreNotMissingRecords(t *testing.T) {
	document := func(kind, id string, extra map[string]any) map[string]any {
		args := map[string]any{"kind": kind, "document_id": id}
		maps.Copy(args, extra)
		return args
	}
	outline, section := map[string]any{"outline": true}, map[string]any{"section_id": "s0"}
	contextArgs := map[string]any{"task_id": "read-task", "proposal_state": "all"}
	notFound := func(t *testing.T, text string, isError bool) {
		t.Helper()
		if !isError || text != store.ErrNotFound.Error() {
			t.Fatalf("missing record isError=%v text=%q", isError, text)
		}
	}
	// A context read lists every other document and says nothing false about
	// the missing one: an attachment is left out, a proposal is marked.
	contextItems := func(t *testing.T, text string) map[string]bool {
		t.Helper()
		var page struct {
			Items []struct {
				ID       string `json:"id"`
				Missing  bool   `json:"target_missing"`
				Proposal struct {
					TargetID string `json:"target_id"`
				} `json:"proposal"`
			} `json:"items"`
		}
		if err := json.Unmarshal([]byte(text), &page); err != nil {
			t.Fatalf("context %q: %v", text, err)
		}
		items := map[string]bool{}
		for _, item := range page.Items {
			items[item.ID+item.Proposal.TargetID] = item.Missing
		}
		return items
	}
	all := map[string]bool{"req-attached": false, "design-attached": false, "req-proposed": false, "design-proposed": false}
	leftOut := func(id string) func(*testing.T, string, bool) {
		return func(t *testing.T, text string, isError bool) {
			t.Helper()
			want := maps.Clone(all)
			delete(want, id)
			if got := contextItems(t, text); isError || !maps.Equal(got, want) {
				t.Fatalf("context with %s missing isError=%v items=%v want %v", id, isError, got, want)
			}
		}
	}
	marked := func(id string) func(*testing.T, string, bool) {
		return func(t *testing.T, text string, isError bool) {
			t.Helper()
			want := maps.Clone(all)
			want[id] = true
			if got := contextItems(t, text); isError || !maps.Equal(got, want) {
				t.Fatalf("context with target %s missing isError=%v items=%v want %v", id, isError, got, want)
			}
		}
	}
	for _, tc := range []struct {
		name, tool string
		args       map[string]any
		read       string
		missing    func(*testing.T, string, bool)
	}{
		{"requirement", "get_document", document("requirement", "req-attached", nil), "GetRequirement req-attached", notFound},
		{"requirement version", "get_document", document("requirement", "req-attached", nil), "GetRequirementVersion req-attached", notFound},
		{"requirement outline", "get_document", document("requirement", "req-attached", outline), "GetRequirement req-attached", notFound},
		{"requirement section version", "get_document", document("requirement", "req-attached", section), "GetRequirementVersion req-attached", notFound},
		{"design", "get_document", document("system_design", "design-attached", nil), "GetSystemDesign design-attached", notFound},
		{"design version", "get_document", document("system_design", "design-attached", nil), "GetSystemDesignVersion design-attached", notFound},
		{"design outline version", "get_document", document("system_design", "design-attached", outline), "GetSystemDesignVersion design-attached", notFound},
		{"design section", "get_document", document("system_design", "design-attached", section), "GetSystemDesign design-attached", notFound},
		{"reference", "get_document", document("reference", "ref-notes", nil), "GetReferenceDocument ref-notes", notFound},
		{"reference version", "get_document", document("reference", "ref-notes", nil), "GetReferenceDocumentVersion ref-notes", notFound},
		{"reference section", "get_document", document("reference", "ref-notes", section), "GetReferenceDocument ref-notes", notFound},
		{"document events", "list_document_events", document("system_design", "design-attached", nil), "GetSystemDesign design-attached", notFound},
		{"task status", "get_task_status", map[string]any{"task_id": "read-task"}, "GetTask read-task", notFound},
		{"task", "get_task", map[string]any{"task_id": "read-task"}, "GetTask read-task", notFound},
		{"task context", "get_task_context", contextArgs, "GetTask read-task", notFound},
		{"decision", "get_decision", map[string]any{"decision_id": "DEC-1"}, "GetDecision DEC-1", notFound},
		{"attached requirement", "get_task_context", contextArgs, "GetRequirement req-attached", leftOut("req-attached")},
		{"attached design", "get_task_context", contextArgs, "GetSystemDesign design-attached", leftOut("design-attached")},
		{"proposed requirement", "get_task_context", contextArgs, "GetRequirement req-proposed", marked("req-proposed")},
		{"proposed design", "get_task_context", contextArgs, "GetSystemDesign design-proposed", marked("design-proposed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, ctx := newMCPReadFixture(t)
			seedFailedReads(t, server.Store, ctx)
			faults := &faultReadStore{Store: server.Store, read: tc.read}
			server.Store = faults
			server.WorkOrders = &workorder.Service{Store: faults}
			handler := server.Handler()
			call := func(err error) (string, bool) {
				t.Helper()
				faults.err, faults.hits = err, 0
				text, isError := failedReadCall(t, handler, tc.tool, tc.args)
				if faults.hits == 0 {
					t.Fatalf("%s never ran %s: %s", tc.tool, tc.read, text)
				}
				return text, isError
			}
			suffix := " (request_id " + failedReadRequestID + ")"
			for _, failure := range []struct {
				err  error
				want string
			}{
				{fmt.Errorf("PostgreSQL %w", store.ErrBackendOperation), "PostgreSQL database operation failed" + suffix},
				{context.Canceled, "database operation failed: context canceled" + suffix},
				{fmt.Errorf("read: %w", context.DeadlineExceeded), "database operation failed: read: context deadline exceeded" + suffix},
			} {
				if text, isError := call(failure.err); !isError || text != failure.want {
					t.Fatalf("store error %q isError=%v text=%q, want %q", failure.err, isError, text, failure.want)
				}
			}
			text, isError := call(fmt.Errorf("%w: store detail", store.ErrNotFound))
			tc.missing(t, text, isError)
			text, isError = call(nil)
			if isError {
				t.Fatalf("restored read failed: %s", text)
			}
			if tc.tool == "get_task_context" {
				if got := contextItems(t, text); !maps.Equal(got, all) {
					t.Fatalf("restored context=%v want %v", got, all)
				}
			}
		})
	}
}

// TestMCPArchivedDocumentKeepsItsAnswer reads an archived document in each
// mode. It is refused with the advice to ask for it, never as missing.
func TestMCPArchivedDocumentKeepsItsAnswer(t *testing.T) {
	server, ctx := newMCPReadFixture(t)
	seedFailedReads(t, server.Store, ctx)
	if err := server.Store.ArchiveSystemDesign(ctx, "design-proposed", "operator", nil); err != nil {
		t.Fatal(err)
	}
	handler := server.Handler()
	for name, extra := range map[string]map[string]any{"whole": {}, "outline": {"outline": true}, "section": {"section_id": "s0"}} {
		args := map[string]any{"kind": "system_design", "document_id": "design-proposed"}
		maps.Copy(args, extra)
		if text, isError := failedReadCall(t, handler, "get_document", args); !isError || text != "archived document: explicit include_archived required" {
			t.Fatalf("%s isError=%v text=%q", name, isError, text)
		}
		args["include_archived"] = true
		if text, isError := failedReadCall(t, handler, "get_document", args); isError || !strings.Contains(text, `"archived":true`) {
			t.Fatalf("%s with include_archived isError=%v text=%q", name, isError, text)
		}
	}
}

// TestMCPCreateTaskRefusesMistypedLists sends each list of create_task in a
// wrong and in a right form. A wrong form is refused by field name and files
// nothing, and its idempotency key stays free.
func TestMCPCreateTaskRefusesMistypedLists(t *testing.T) {
	stored := map[string]func(core.Task, core.TaskContext) []string{
		"depends_on": func(task core.Task, _ core.TaskContext) []string {
			ids := []string{}
			for _, dependency := range task.Dependencies {
				ids = append(ids, dependency.ID)
			}
			return ids
		},
		"requirement_ids": func(_ core.Task, attached core.TaskContext) []string {
			ids := []string{}
			for _, requirement := range attached.Requirements {
				ids = append(ids, requirement.ID)
			}
			return ids
		},
		"system_design_ids": func(_ core.Task, attached core.TaskContext) []string {
			ids := []string{}
			for _, design := range attached.Designs {
				ids = append(ids, design.ID)
			}
			return ids
		},
	}
	for field, read := range stored {
		t.Run(field, func(t *testing.T) {
			f := newSessionIntakeFixture(t)
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "alpha")
			_, version, err := f.store.CreateRequirement(ctx, core.Requirement{ID: "req-list", Title: "List"}, core.RequirementVersion{Content: "# List", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Keep it."}}})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err = f.store.ConfirmRequirementVersion(ctx, "req-list", version.Version); err != nil {
				t.Fatal(err)
			}
			_, designVersion, err := f.store.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-list", Title: "List", Category: "Component"}, core.SystemDesignVersion{Content: "# List\n\n```conveyor:governs\n- repo: api\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err = f.store.ConfirmSystemDesignVersion(ctx, "design-list", designVersion.Version); err != nil {
				t.Fatal(err)
			}
			first := f.callMCPRaw(t, intakeArgs("first", nil))
			if first.isError || !first.created {
				t.Fatalf("first task: %q", first.text)
			}
			id := map[string]string{"depends_on": first.task.ID, "requirement_ids": "req-list", "system_design_ids": "design-list"}[field]

			refusal := field + " must be an array of strings; omit it or send null for an empty list"
			before := f.record(t)
			for _, wrong := range []any{id, "", []any{id, 7}, []any{nil}, map[string]any{"id": id}, true} {
				requireToolRefusal(t, f.callMCPRaw(t, intakeArgs("list", map[string]any{field: wrong})), refusal)
				f.requireNothingRecorded(t, before)
			}

			for _, right := range []struct {
				key   string
				extra map[string]any
				want  []string
			}{
				{"list", map[string]any{field: []any{id}}, []string{id}},
				{"empty", map[string]any{field: []any{}}, nil},
				{"null", map[string]any{field: nil}, nil},
				{"omitted", nil, nil},
			} {
				call := f.callMCPRaw(t, intakeArgs(right.key, right.extra))
				if len(call.rpcError) != 0 || call.isError || !call.created {
					t.Fatalf("%s: rpc error=%s text=%q, want a new task", right.key, call.rpcError, call.text)
				}
				task, err := f.store.GetTask(ctx, call.task.ID)
				if err != nil {
					t.Fatal(err)
				}
				attached, err := store.TaskContextForTask(ctx, f.store, task.ID)
				if err != nil {
					t.Fatal(err)
				}
				if got := read(task, attached); !slices.Equal(got, right.want) {
					t.Fatalf("%s stored %v, want %v", right.key, got, right.want)
				}
			}
		})
	}
}
