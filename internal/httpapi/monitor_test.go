package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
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

func TestMonitorObservationUsesNormalIntakeAndExposesDrift(t *testing.T) {
	st := store.NewMemory()
	server := NewServer(st)
	server.Workspace, server.Repos, server.BearerToken = "demo", []string{"conveyor"}, "secret"
	server.ConfigProvider = func(context.Context) (*config.Config, error) {
		return &config.Config{
			Workspace: "demo", MaxBounces: 4, Repos: []config.Repo{{Name: "conveyor", Base: "main"}},
			Routing: config.Routing{Stages: map[string]config.StageRoute{
				"spec": {TimeoutText: "30m"}, "implement": {TimeoutText: "4h"}, "review": {TimeoutText: "1h"},
			}},
			Review:    config.ReviewPanel{Seats: []config.ReviewSeat{{}}},
			Execution: config.ExecutionPolicy{DefaultPlanState: "needed", MergeApproval: true},
		}, nil
	}
	server.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Reconcile outside change", nil }
	enqueued := 0
	server.OnCreate = func(context.Context, string) { enqueued++ }
	server.Monitor = &monitor.Service{
		Store: st.(monitor.Store), WorkspaceID: "demo", Enabled: true,
		Repositories: map[string]struct{}{"conveyor": {}},
	}
	server.Monitor.Intake = server.CreateMonitorTask
	handler := server.Handler()
	if response := func() *httptest.ResponseRecorder {
		payload, _ := json.Marshal(monitor.Observation{
			Repository: "conveyor", Kind: monitor.DirectPush, OccurrenceID: "commit:missing",
			SourceURL: "https://github.com/acme/conveyor/commit/missing", CommitSHA: "missing",
			RequirementID: "req-does-not-exist",
		})
		request := httptest.NewRequest(http.MethodPost, "/v1/monitor/observations", bytes.NewReader(payload))
		request.Header.Set("Authorization", "Bearer secret")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}(); response.Code != http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), "req-does-not-exist") {
		t.Fatalf("unknown requirement status=%d body=%s", response.Code, response.Body.String())
	}
	if _, _, err := st.CreateRequirement(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo"), core.Requirement{ID: "req-runtime", Title: "Runtime"}, core.RequirementVersion{
		Content:    "# Runtime requirement.\n\n```conveyor:requirements\n- id: REQ-1\n  statement: Runtime references are valid.\n```",
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Runtime references are valid."}},
		Origin:     core.RequirementOriginChat, OriginSessionID: "monitor-test",
	}); err != nil {
		t.Fatal(err)
	}
	hints, err := monitor.ParseHints([]byte("version: 1\ntriage_areas: [control-plane]\n"), "abc")
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(monitor.Observation{
		Repository: "conveyor", Kind: monitor.DirectPush, OccurrenceID: "commit:abc",
		SourceURL: "https://github.com/acme/conveyor/commit/abc", CommitSHA: "abc",
		RequirementID: "req-runtime", Hints: &hints,
	})
	post := func() *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/v1/monitor/observations", bytes.NewReader(payload))
		request.Header.Set("Authorization", "Bearer secret")
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	first, second := post(), post()
	if first.Code != http.StatusAccepted || second.Code != http.StatusAccepted {
		t.Fatalf("first=%d %s second=%d %s", first.Code, first.Body.String(), second.Code, second.Body.String())
	}
	tasks, err := st.ListTasks(store.WithWorkspace(store.WithActor(context.Background(), store.SystemActor()), "demo"))
	if err != nil || len(tasks) != 1 {
		t.Fatalf("tasks=%+v err=%v", tasks, err)
	}
	if enqueued != 1 || tasks[0].NextStage != core.StageTriage || tasks[0].Source != "monitor:direct_push" ||
		tasks[0].SetupName != "" || tasks[0].SetupContract.MaxBounces != 4 || tasks[0].SetupContract.StageTimeouts.Implement != "4h" ||
		!tasks[0].SpecApproval || !tasks[0].MergeApproval {
		t.Fatalf("enqueued=%d task=%+v", enqueued, tasks[0])
	}
	events, err := st.ListEvents(store.WithWorkspace(store.WithActor(context.Background(), store.SystemActor()), "demo"), tasks[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]bool{}
	for _, event := range events {
		kinds[event.Kind] = true
	}
	for _, kind := range []string{"repository_hints.loaded", "monitor.observed", "monitor.classified", "monitor.drift_detected", "monitor.observation_deduplicated"} {
		if !kinds[kind] {
			t.Fatalf("missing audit event %s in %+v", kind, events)
		}
	}
	statusRequest := httptest.NewRequest(http.MethodGet, "/v1/monitor", nil)
	authenticatedMemoryRead(server, statusRequest)
	statusResponse := httptest.NewRecorder()
	handler.ServeHTTP(statusResponse, statusRequest)
	if statusResponse.Code != http.StatusOK {
		t.Fatalf("status=%d %s", statusResponse.Code, statusResponse.Body.String())
	}
	var status monitor.Status
	if err = json.Unmarshal(statusResponse.Body.Bytes(), &status); err != nil ||
		status.DriftCount != 1 || len(status.Drift) != 1 ||
		status.Drift[0].RequirementID != "req-runtime" || status.Drift[0].DetectedAt.IsZero() {
		t.Fatalf("status=%+v err=%v", status, err)
	}
	var rawStatus struct {
		Drift []map[string]json.RawMessage `json:"drift"`
	}
	if err = json.Unmarshal(statusResponse.Body.Bytes(), &rawStatus); err != nil || len(rawStatus.Drift) != 1 || len(rawStatus.Drift[0]["detected_at"]) == 0 {
		t.Fatalf("monitor drift detected_at missing: body=%s err=%v", statusResponse.Body.String(), err)
	}
}

func TestMonitorPostMergeAttemptsReuseOneTaskAndKeepDistinctObservations(t *testing.T) {
	st := store.NewMemory()
	server := NewServer(st)
	server.Workspace, server.Repos, server.BearerToken = "demo", []string{"conveyor"}, "secret"
	server.ConfigProvider = func(context.Context) (*config.Config, error) {
		return &config.Config{
			Workspace: "demo", Repos: []config.Repo{{Name: "conveyor", Base: "main"}},
			Routing:   config.Routing{Stages: map[string]config.StageRoute{"implement": {TimeoutText: "4h"}, "review": {TimeoutText: "1h"}}},
			Review:    config.ReviewPanel{Seats: []config.ReviewSeat{{}}},
			Execution: config.ExecutionPolicy{DefaultPlanState: "needed"},
		}, nil
	}
	server.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Repair post-merge failure", nil }
	enqueued := 0
	server.OnCreate = func(context.Context, string) { enqueued++ }
	server.Monitor = &monitor.Service{
		Store: st.(monitor.Store), WorkspaceID: "demo", Enabled: true,
		Repositories: map[string]struct{}{"conveyor": {}},
	}
	server.Monitor.Intake = server.CreateMonitorTask
	handler := server.Handler()
	post := func(commit, attempt, check string) monitor.ObservationRecord {
		t.Helper()
		payload, err := json.Marshal(monitor.Observation{
			Repository: "conveyor", Kind: monitor.PostMergeFailure,
			OccurrenceID: "commit:" + commit + ":attempt:" + attempt, CommitSHA: commit,
			Attempt: func() int {
				if attempt == "2" {
					return 2
				}
				return 1
			}(),
			SourceURL: "https://github.com/acme/conveyor/check/" + check,
			Context:   map[string]string{"failed_check_runs": "- ci (check run " + check + ")"},
		})
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "/v1/monitor/observations", bytes.NewReader(payload))
		request.Header.Set("Authorization", "Bearer secret")
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusAccepted {
			t.Fatalf("attempt %s status=%d body=%s", attempt, response.Code, response.Body.String())
		}
		var record monitor.ObservationRecord
		if err = json.Unmarshal(response.Body.Bytes(), &record); err != nil {
			t.Fatal(err)
		}
		return record
	}

	first := post("abc", "1", "11")
	second := post("def", "2", "22")
	redelivered := post("def", "2", "22")
	if first.TaskID == "" || second.TaskID != first.TaskID || redelivered.TaskID != first.TaskID ||
		second.TaskOutcome != "reused" || redelivered.DeduplicatedCount != 1 {
		t.Fatalf("first=%+v second=%+v redelivered=%+v", first, second, redelivered)
	}
	tasks, err := st.ListTasks(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo"))
	if err != nil || len(tasks) != 1 || enqueued != 1 {
		t.Fatalf("tasks=%+v enqueued=%d err=%v", tasks, enqueued, err)
	}
	if !strings.Contains(tasks[0].Body, "check run 11") || strings.Contains(tasks[0].Body, "check run 22") {
		t.Fatalf("first task body was not preserved: %q", tasks[0].Body)
	}
	status, err := server.Monitor.Status(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo"))
	if err != nil || len(status.Observations) != 2 {
		t.Fatalf("status=%+v err=%v", status, err)
	}
	for _, observation := range status.Observations {
		if observation.TaskID != first.TaskID {
			t.Fatalf("observation not linked to shared task: %+v", observation)
		}
	}
	events, err := st.ListEvents(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo"), first.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	created, reused, occurrences := 0, 0, 0
	for _, event := range events {
		switch event.Kind {
		case "monitor.task_created":
			created++
		case "monitor.task_reused":
			reused++
		case "monitor.occurrence_observed":
			occurrences++
		}
	}
	if created != 1 || reused != 1 || occurrences != 2 {
		t.Fatalf("audit counts created=%d reused=%d occurrences=%d events=%+v", created, reused, occurrences, events)
	}
}

// requirements_amended proposes the revision atomically and leaves the drift
// open; confirming that version through the operator route closes it once
// (DEC-46; req-delivery-and-forge AC-4.2, AC-4.3).
func TestResolveDriftProposesRequirementAmendmentUntilConfirmed(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	requirement, _, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-runtime", Title: "Runtime contract"}, core.RequirementVersion{
		Content:    "# Runtime changes remain aligned.",
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Out-of-pipeline changes are reconciled."}},
		Origin:     core.RequirementOriginChat, OriginSessionID: "session-runtime",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, 1); err != nil {
		t.Fatal(err)
	}
	task := core.Task{ID: "drift-task", Workspace: "demo", Title: "Reconcile runtime", State: core.TaskQueued}
	if err = st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	drift := monitor.Drift{
		ID: "drift-runtime", WorkspaceID: "demo", Repository: "conveyor", Kind: monitor.DirectPush,
		SourceURL: "https://github.com/acme/conveyor/commit/abc", CommitSHA: "abc",
		TaskID: task.ID, DetectedAt: time.Now().UTC(),
	}
	if _, _, err = st.(monitor.Store).RecordDrift(ctx, drift); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	server.Monitor = &monitor.Service{Store: st.(monitor.Store), WorkspaceID: "demo", Enabled: true}
	resolve := func(id, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/v1/monitor/drift/"+id+"/resolve", strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer token")
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		return response
	}
	body := `{"outcome":"requirements_amended","requirement_id":"` + requirement.ID + `"}`
	response := resolve(drift.ID, body)
	if response.Code != http.StatusOK {
		t.Fatalf("resolve status=%d body=%s", response.Code, response.Body.String())
	}
	var open monitor.Drift
	if err = json.Unmarshal(response.Body.Bytes(), &open); err != nil || open.ID != drift.ID || open.Outcome != "" ||
		!open.ResolvedAt.IsZero() || open.RequirementID != requirement.ID {
		t.Fatalf("amendment response drift=%+v err=%v", open, err)
	}
	versions, err := st.ListRequirementVersions(ctx, requirement.ID)
	if err != nil || len(versions) != 2 || versions[1].Origin != core.RequirementOriginDriftAmendment ||
		versions[1].OriginDriftID != drift.ID || versions[1].Confirmed || !strings.Contains(versions[1].Content, drift.SourceURL) {
		t.Fatalf("drift versions=%+v err=%v", versions, err)
	}
	if response := resolve(drift.ID, body); response.Code != http.StatusOK {
		t.Fatalf("repeat status=%d body=%s", response.Code, response.Body.String())
	}
	if versions, err = st.ListRequirementVersions(ctx, requirement.ID); err != nil || len(versions) != 2 {
		t.Fatalf("retry versions=%+v err=%v", versions, err)
	}
	events, err := st.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, event := range events {
		kinds[event.Kind]++
	}
	if kinds["monitor.drift_reconciled"] != 0 {
		t.Fatalf("open amendment reconciled drift: %+v", events)
	}
	status, err := st.(monitor.Store).MonitorStatus(ctx, true, time.Now().UTC())
	if err != nil || status.DriftCount != 1 || status.Drift[0].ID != drift.ID {
		t.Fatalf("amendment proposal lowered drift count: %+v err=%v", status.Drift, err)
	}
	for _, activity := range status.Activity {
		if activity.Kind == "monitor.drift_reconciled" {
			t.Fatalf("open amendment audited as reconciled: %+v", activity)
		}
	}
	confirmRequest := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/v1/requirements/%s/versions/%d/confirm", requirement.ID, versions[1].Version), nil)
	confirmRequest.Header.Set("Authorization", "Bearer token")
	confirmRequest.Header.Set("X-Conveyor-Actor", "alice")
	confirmed := httptest.NewRecorder()
	server.Handler().ServeHTTP(confirmed, confirmRequest)
	if confirmed.Code != http.StatusOK {
		t.Fatalf("confirm status=%d body=%s", confirmed.Code, confirmed.Body.String())
	}
	if events, err = st.ListEvents(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	clear(kinds)
	for _, event := range events {
		kinds[event.Kind]++
	}
	if kinds["monitor.drift_reconciled"] != 1 {
		t.Fatalf("confirmed amendment events=%+v", events)
	}
	if response = resolve(drift.ID, body); response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &open) != nil ||
		open.Outcome != "requirements_amended" || open.ResolvedAt.IsZero() {
		t.Fatalf("closed replay status=%d body=%s", response.Code, response.Body.String())
	}

	missing := monitor.Drift{ID: "drift-no-requirement", WorkspaceID: "demo", Repository: "conveyor", Kind: monitor.Revert,
		SourceURL: "https://github.com/acme/conveyor/commit/def", TaskID: task.ID, DetectedAt: time.Now().UTC()}
	if _, _, err = st.(monitor.Store).RecordDrift(ctx, missing); err != nil {
		t.Fatal(err)
	}
	if response := resolve(missing.ID, `{"outcome":"requirements_amended"}`); response.Code != http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), "requirement_id is missing") {
		t.Fatalf("missing requirement status=%d body=%s", response.Code, response.Body.String())
	}
	if response := resolve(missing.ID, `{"outcome":"conflict_resolved","requirement_id":"`+requirement.ID+`"}`); response.Code != http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), "only allowed") {
		t.Fatalf("irrelevant requirement status=%d body=%s", response.Code, response.Body.String())
	}
	if response := resolve(missing.ID, `{"outcome":"requirements_amended","requirement_id":"req-missing"}`); response.Code != http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), "unknown monitor requirement_id") {
		t.Fatalf("unknown requirement status=%d body=%s", response.Code, response.Body.String())
	}
	status, err = st.(monitor.Store).MonitorStatus(ctx, true, time.Now().UTC())
	if err != nil || status.DriftCount != 1 || status.Drift[0].ID != missing.ID {
		t.Fatalf("unresolved missing-reference drift=%+v err=%v", status.Drift, err)
	}
}

// An archived requirement cannot confirm an amendment, so the route refuses one
// with a conflict that names the requirement and changes nothing. A live
// requirement still takes the proposal.
func TestResolveDriftArchivedRequirementConflict(t *testing.T) {
	for _, row := range []struct {
		name      string
		dismissed bool // archived by dismissing its only proposal
		linked    bool // the drift names the requirement; otherwise the request does
	}{
		{name: "request supplies a manually archived requirement"},
		{name: "drift is linked to a requirement whose only proposal was dismissed", dismissed: true, linked: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
			st := store.NewMemory()
			create := func(id string) {
				t.Helper()
				if _, _, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Title: "Contract " + id}, core.RequirementVersion{
					Content:    "# Runtime changes remain aligned.",
					Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Out-of-pipeline changes are reconciled."}},
					Origin:     core.RequirementOriginChat, OriginSessionID: "session-runtime",
				}); err != nil {
					t.Fatal(err)
				}
			}
			confirm := func(id string) {
				t.Helper()
				if _, _, err := st.ConfirmRequirementVersion(ctx, id, 1); err != nil {
					t.Fatal(err)
				}
			}
			create("req-live")
			confirm("req-live")
			create("req-runtime")
			if row.dismissed {
				if _, _, err := st.DismissRequirementVersion(ctx, "req-runtime", 1); err != nil {
					t.Fatal(err)
				}
			} else {
				confirm("req-runtime")
				if err := st.ArchiveRequirement(ctx, "req-runtime", "alice", nil); err != nil {
					t.Fatal(err)
				}
			}
			record := func(id, requirementID string) monitor.Drift {
				t.Helper()
				task := core.Task{ID: "task-" + id, Workspace: "demo", Title: "Reconcile runtime", State: core.TaskQueued}
				if err := st.CreateTask(ctx, task); err != nil {
					t.Fatal(err)
				}
				drift := monitor.Drift{
					ID: id, WorkspaceID: "demo", Repository: "conveyor", Kind: monitor.DirectPush,
					SourceURL: "https://github.com/acme/conveyor/commit/abc", CommitSHA: "abc",
					RequirementID: requirementID, TaskID: task.ID, DetectedAt: time.Now().UTC(),
				}
				if _, fresh, err := st.(monitor.Store).RecordDrift(ctx, drift); err != nil || !fresh {
					t.Fatalf("record drift fresh=%t err=%v", fresh, err)
				}
				return drift
			}
			server := NewServer(st)
			server.Workspace, server.BearerToken = "demo", "token"
			server.Monitor = &monitor.Service{Store: st.(monitor.Store), WorkspaceID: "demo", Enabled: true}
			resolve := func(id, body string) *httptest.ResponseRecorder {
				request := httptest.NewRequest(http.MethodPost, "/v1/monitor/drift/"+id+"/resolve", strings.NewReader(body))
				request.Header.Set("Authorization", "Bearer token")
				response := httptest.NewRecorder()
				server.Handler().ServeHTTP(response, request)
				return response
			}
			// Records are kept as JSON text, so a snapshot shares no memory
			// with the store. Each entry names what it covers.
			type archivedDriftAmendmentState struct {
				records                                           [][2]string
				open                                              bool
				link                                              string
				versions, requirementEvents, taskEvents, reported int
			}
			observe := func(drift monitor.Drift, requirementID string) archivedDriftAmendmentState {
				t.Helper()
				var state archivedDriftAmendmentState
				add := func(name string, value any) {
					t.Helper()
					encoded, err := json.Marshal(value)
					if err != nil {
						t.Fatal(err)
					}
					state.records = append(state.records, [2]string{name, string(encoded)})
				}
				stored, fresh, err := st.(monitor.Store).RecordDrift(ctx, drift)
				if err != nil || fresh {
					t.Fatalf("read drift fresh=%t err=%v", fresh, err)
				}
				add("drift", stored)
				state.link = stored.RequirementID
				unresolved, err := st.(monitor.Store).ListUnresolvedDrift(ctx)
				if err != nil {
					t.Fatal(err)
				}
				state.open = slices.ContainsFunc(unresolved, func(d monitor.Drift) bool { return d.ID == drift.ID })
				add("open drift", unresolved)
				requirement, err := st.GetRequirement(ctx, requirementID)
				if err != nil {
					t.Fatal(err)
				}
				add("requirement", requirement)
				versions, err := st.ListRequirementVersions(ctx, requirementID)
				if err != nil {
					t.Fatal(err)
				}
				add("requirement versions", versions)
				state.versions = len(versions)
				requirementEvents, err := st.ListRequirementEvents(ctx, requirementID)
				if err != nil {
					t.Fatal(err)
				}
				add("requirement events", requirementEvents)
				state.requirementEvents = len(requirementEvents)
				taskEvents, err := st.ListEvents(ctx, drift.TaskID)
				if err != nil {
					t.Fatal(err)
				}
				add("task events", taskEvents)
				state.taskEvents = len(taskEvents)
				status, err := st.(monitor.Store).MonitorStatus(ctx, true, drift.DetectedAt)
				if err != nil {
					t.Fatal(err)
				}
				state.reported = status.DriftCount
				return state
			}

			link, body := "", `{"outcome":"requirements_amended","requirement_id":"req-runtime"}`
			if row.linked {
				link, body = "req-runtime", `{"outcome":"requirements_amended"}`
			}
			drift := record("drift-runtime", link)
			before := observe(drift, "req-runtime")
			if !before.open || before.link != link || before.versions != 1 || before.requirementEvents == 0 || before.taskEvents == 0 || before.reported != 1 {
				t.Fatalf("archived fixture=%+v", before)
			}
			response := resolve(drift.ID, body)
			if response.Code != http.StatusConflict {
				t.Fatalf("archived requirement status=%d body=%s, want %d", response.Code, response.Body.String(), http.StatusConflict)
			}
			if got, want := response.Body.String(), "requirement req-runtime is archived\n"; got != want {
				t.Fatalf("archived requirement body=%q, want %q", got, want)
			}
			if after := observe(drift, "req-runtime"); !reflect.DeepEqual(after, before) {
				t.Fatalf("refused amendment changed state:\n got %+v\nwant %+v", after, before)
			}

			// The same route and reads see a live requirement take a proposal.
			live := record("drift-live", "")
			unproposed := observe(live, "req-live")
			if response = resolve(live.ID, `{"outcome":"requirements_amended","requirement_id":"req-live"}`); response.Code != http.StatusOK {
				t.Fatalf("live requirement status=%d body=%s", response.Code, response.Body.String())
			}
			proposed := observe(live, "req-live")
			if unproposed.link != "" || proposed.link != "req-live" || !proposed.open || proposed.versions != unproposed.versions+1 ||
				proposed.requirementEvents != unproposed.requirementEvents+1 || proposed.reported != 2 {
				t.Fatalf("live amendment before=%+v after=%+v", unproposed, proposed)
			}
		})
	}
}

func TestResolveDriftDecodesGeneratedDesignDriftID(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	drift := monitor.Drift{
		ID:          "design:design-http-api:lineaged_merge:conveyor:pr:390",
		WorkspaceID: "demo",
		Repository:  "conveyor",
		Kind:        monitor.LineagedMerge,
		SourceURL:   "https://github.com/acme/conveyor/pull/390",
		DetectedAt:  time.Now().UTC(),
	}
	if _, _, err := st.(monitor.Store).RecordDrift(ctx, drift); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	server.Monitor = &monitor.Service{Store: st.(monitor.Store), WorkspaceID: "demo", Enabled: true}

	request := httptest.NewRequest(
		http.MethodPost,
		"/v1/monitor/drift/design%3Adesign-http-api%3Alineaged_merge%3Aconveyor%3Apr%3A390/resolve",
		strings.NewReader(`{"outcome":"conflict_resolved"}`),
	)
	request.Header.Set("Authorization", "Bearer token")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("resolve status=%d body=%s", response.Code, response.Body.String())
	}

	// A resolved drift must still serialise resolved_at as RFC 3339 — omitzero
	// only drops the key while the value is the Go zero time (review).
	var resolved map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &resolved); err != nil {
		t.Fatalf("unmarshal resolved drift: %v", err)
	}
	rawResolvedAt, ok := resolved["resolved_at"]
	if !ok {
		t.Fatal("resolved drift JSON missing resolved_at")
	}
	var resolvedAt string
	if err := json.Unmarshal(rawResolvedAt, &resolvedAt); err != nil {
		t.Fatalf("unmarshal resolved_at: %v", err)
	}
	if _, err := time.Parse(time.RFC3339, resolvedAt); err != nil {
		t.Errorf("resolved_at=%q is not RFC 3339: %v", resolvedAt, err)
	}
}

// TestMonitorStatusOmitsUnsetTimestamps verifies that GET /v1/monitor omits the
// last_successful_observation and backoff_until keys when the monitor has no
// history, and includes them with correct values once history is recorded.
//
// This guards against encoding/json's omitempty silently serialising zero
// time.Time values as "0001-01-01T00:00:00Z" — the monitor.Status struct now
// uses omitzero (Go 1.24) so IsZero() is the omission predicate.
func TestMonitorStatusOmitsUnsetTimestamps(t *testing.T) {
	st := store.NewMemory()
	server := NewServer(st)
	server.Workspace, server.Repos, server.BearerToken = "demo", []string{"conveyor"}, "secret"
	server.Monitor = &monitor.Service{Store: st.(monitor.Store), WorkspaceID: "demo", Enabled: true}
	handler := server.Handler()

	getStatus := func() map[string]json.RawMessage {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/v1/monitor", nil)
		authenticatedMemoryRead(server, request)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("GET /v1/monitor status=%d body=%s", response.Code, response.Body.String())
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(response.Body.Bytes(), &raw); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return raw
	}

	// With no monitor history, both timestamp keys must be absent from the JSON
	// response (not "0001-01-01T00:00:00Z").
	raw := getStatus()
	if _, ok := raw["last_successful_observation"]; ok {
		t.Errorf("last_successful_observation present in zero-history response; want key absent, got %s", raw["last_successful_observation"])
	}
	if _, ok := raw["backoff_until"]; ok {
		t.Errorf("backoff_until present in zero-history response; want key absent, got %s", raw["backoff_until"])
	}

	// After recording a success, last_successful_observation must appear with
	// the correct RFC 3339 value and backoff_until must still be absent.
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	successAt := time.Date(2026, 10, 13, 9, 0, 0, 0, time.UTC)
	if err := st.(monitor.Store).RecordMonitorSuccess(ctx, "conveyor", successAt); err != nil {
		t.Fatal(err)
	}
	raw = getStatus()
	if _, ok := raw["last_successful_observation"]; !ok {
		t.Error("last_successful_observation missing after RecordMonitorSuccess")
	} else {
		var got string
		if err := json.Unmarshal(raw["last_successful_observation"], &got); err != nil {
			t.Fatalf("unmarshal last_successful_observation: %v", err)
		}
		parsed, err := time.Parse(time.RFC3339, got)
		if err != nil || !parsed.Equal(successAt) {
			t.Errorf("last_successful_observation=%q want %s", got, successAt.Format(time.RFC3339))
		}
	}
	if _, ok := raw["backoff_until"]; ok {
		t.Errorf("backoff_until present after success; want key absent, got %s", raw["backoff_until"])
	}

	// After recording a failure with a real backoff time, backoff_until must
	// appear with the expected value.
	backoff := time.Date(2026, 10, 13, 9, 5, 0, 0, time.UTC)
	if err := st.(monitor.Store).RecordMonitorFailure(ctx, "conveyor", "forge_status", "rate limited", backoff); err != nil {
		t.Fatal(err)
	}
	raw = getStatus()
	if _, ok := raw["backoff_until"]; !ok {
		t.Error("backoff_until missing after RecordMonitorFailure")
	} else {
		var got string
		if err := json.Unmarshal(raw["backoff_until"], &got); err != nil {
			t.Fatalf("unmarshal backoff_until: %v", err)
		}
		parsed, err := time.Parse(time.RFC3339, got)
		if err != nil || !parsed.Equal(backoff) {
			t.Errorf("backoff_until=%q want %s", got, backoff.Format(time.RFC3339))
		}
	}

	// An open drift carries a zero ResolvedAt; omitzero must keep the key out
	// of its JSON so the resolve response never advertises a year-1 date
	// (review: Drift.ResolvedAt had the same omitempty bug).
	drift := monitor.Drift{
		ID: "drift-open", WorkspaceID: "demo", Repository: "conveyor", Kind: monitor.DirectPush,
		SourceURL: "https://github.com/acme/conveyor/commit/abc", CommitSHA: "abc",
		TaskID: "task-open", DetectedAt: time.Now().UTC(),
	}
	if _, _, err := st.(monitor.Store).RecordDrift(ctx, drift); err != nil {
		t.Fatal(err)
	}
	raw = getStatus()
	var driftEntries []map[string]json.RawMessage
	if err := json.Unmarshal(raw["drift"], &driftEntries); err != nil {
		t.Fatalf("unmarshal drift: %v", err)
	}
	if len(driftEntries) != 1 {
		t.Fatalf("drift entries=%d want 1", len(driftEntries))
	}
	if resolvedAt, ok := driftEntries[0]["resolved_at"]; ok {
		t.Errorf("open drift serialises resolved_at; want key absent, got %s", resolvedAt)
	}
	if _, ok := driftEntries[0]["detected_at"]; !ok {
		t.Error("open drift JSON missing detected_at")
	}
}

// TestMonitorStatusReportsRepositories proves GET /v1/monitor lists each
// repository's status and keeps the top-level fields as their summary
// (req-delivery-and-forge AC-4.5; component-monitor-drift invariant 15).
func TestMonitorStatusReportsRepositories(t *testing.T) {
	st := store.NewMemory()
	server := NewServer(st)
	server.Workspace, server.Repos, server.BearerToken = "demo", []string{"conveyor", "web"}, "secret"
	server.Monitor = &monitor.Service{Store: st.(monitor.Store), WorkspaceID: "demo", Enabled: true}
	handler := server.Handler()
	read := func() monitor.Status {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/v1/monitor", nil)
		authenticatedMemoryRead(server, request)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("GET /v1/monitor status=%d body=%s", response.Code, response.Body.String())
		}
		if !strings.Contains(response.Body.String(), `"repositories":`) {
			t.Fatalf("no repositories field: %s", response.Body.String())
		}
		var status monitor.Status
		if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil {
			t.Fatal(err)
		}
		return status
	}
	if status := read(); len(status.Repositories) != 0 {
		t.Fatalf("repositories=%+v", status.Repositories)
	}
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	older := time.Date(2026, 10, 13, 9, 0, 0, 0, time.UTC)
	newer := older.Add(time.Hour)
	monitorStore := st.(monitor.Store)
	if err := monitorStore.RecordMonitorSuccess(ctx, "conveyor", newer); err != nil {
		t.Fatal(err)
	}
	if err := monitorStore.RecordMonitorSuccess(ctx, "web", older); err != nil {
		t.Fatal(err)
	}
	if err := monitorStore.RecordMonitorFailure(ctx, "web", "forge_status", "web failed", newer); err != nil {
		t.Fatal(err)
	}
	// A pass over conveyor leaves web's error standing.
	if err := monitorStore.RecordMonitorSuccess(ctx, "conveyor", newer); err != nil {
		t.Fatal(err)
	}
	status := read()
	if len(status.Repositories) != 2 || status.Repositories[0].Repository != "conveyor" || status.Repositories[0].CurrentError != "" ||
		status.Repositories[1].Repository != "web" || status.Repositories[1].CurrentError != "web failed" {
		t.Fatalf("repositories=%+v", status.Repositories)
	}
	if status.CurrentError != "web failed" || status.ForgeErrorCategory != "forge_status" || !status.LastSuccessfulAt.Equal(older) {
		t.Fatalf("summary=%+v", status)
	}
}

// pagedMonitorStore counts the bounded status reads that reach the store and
// can fail them with a partial status, as a store failing after its first
// statement would.
type pagedMonitorStore struct {
	monitor.Store
	pages int
	fail  error
}

func (s *pagedMonitorStore) MonitorStatusPage(ctx context.Context, enabled bool, now time.Time, page monitor.StatusPageQuery) (monitor.Status, error) {
	s.pages++
	if s.fail != nil {
		partial := monitor.Status{WorkspaceID: "demo", Observations: []monitor.ObservationRecord{{State: "partial"}}, Drift: []monitor.Drift{{ID: "partial"}}, DriftCount: 1}
		partial.SetHistoryTotals(1, 1)
		return partial, s.fail
	}
	return s.Store.MonitorStatusPage(ctx, enabled, now, page)
}

// TestMonitorStatusPaging proves GET /v1/monitor pages observations, activity,
// and open drift on their own, the histories newest first and drift oldest
// first, with a default page of 50, both history totals, and the three paging
// headers. The drift count, the oldest age, health, and errors stay whole on
// every page. An invalid page answers 400 before any store read, and a valid
// offset past a list's end answers an empty page (component-monitor-drift;
// component-http-api; DEC-197).
func TestMonitorStatusPaging(t *testing.T) {
	st := store.NewMemory()
	paged := &pagedMonitorStore{Store: st.(monitor.Store)}
	server := NewServer(st)
	server.Workspace, server.Repos, server.BearerToken = "demo", []string{"conveyor"}, "secret"
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	server.Monitor = &monitor.Service{Store: paged, WorkspaceID: "demo", Enabled: true, Now: func() time.Time { return now }}
	handler := server.Handler()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	monitorStore := st.(monitor.Store)
	const observations, activity, drift = 57, 63, 52
	for i := range observations {
		occurrence := fmt.Sprintf("commit-%03d", i)
		if _, _, err := monitorStore.Observe(ctx, monitor.Observation{WorkspaceID: "demo", Repository: "conveyor", Kind: monitor.DirectPush, OccurrenceID: occurrence, SourceURL: "https://example.test/" + occurrence, CommitSHA: occurrence, ObservedAt: now.Add(-time.Hour).Add(time.Duration(i) * time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range activity {
		if err := monitorStore.AuditMonitor(ctx, "monitor.observed", map[string]any{"index": i}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range drift + 1 {
		if _, _, err := monitorStore.RecordDrift(ctx, monitor.Drift{ID: fmt.Sprintf("drift-%03d", i), WorkspaceID: "demo", Repository: "conveyor", Kind: monitor.DirectPush, SourceURL: "https://example.test/drift", TaskID: "task", DetectedAt: now.Add(-time.Duration(i+1) * time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := monitorStore.ResolveDrift(ctx, fmt.Sprintf("drift-%03d", drift), "conflict_resolved", ""); err != nil {
		t.Fatal(err)
	}
	if err := monitorStore.RecordMonitorFailure(ctx, "conveyor", "forge_status", "fixture failure", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	full, err := monitorStore.MonitorStatus(ctx, true, now)
	if err != nil {
		t.Fatal(err)
	}
	get := func(query string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/v1/monitor"+query, nil)
		authenticatedMemoryRead(server, request)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	read := func(query string, limit, offset int) monitor.Status {
		t.Helper()
		response := get(query)
		if response.Code != http.StatusOK {
			t.Fatalf("GET /v1/monitor%s status=%d body=%s", query, response.Code, response.Body.String())
		}
		for header, want := range map[string]int{"X-Conveyor-Total": observations, "X-Conveyor-Limit": limit, "X-Conveyor-Offset": offset} {
			if got := response.Header().Get(header); got != fmt.Sprint(want) {
				t.Fatalf("%s %s=%q, want %d", query, header, got, want)
			}
		}
		var status monitor.Status
		if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil {
			t.Fatal(err)
		}
		if status.ObservationsTotal == nil || *status.ObservationsTotal != observations || status.ActivityTotal == nil || *status.ActivityTotal != activity {
			t.Fatalf("%s totals=%v/%v", query, status.ObservationsTotal, status.ActivityTotal)
		}
		// The count and the oldest age cover every open record, whatever the
		// page. drift-051 is the oldest record and drift-000 the newest.
		if status.DriftCount != drift || status.OldestDriftAge != time.Duration(drift)*time.Minute {
			t.Fatalf("%s drift count=%d oldest=%s, want %d and %dm", query, status.DriftCount, status.OldestDriftAge, drift, drift)
		}
		wantDrift := make([]string, 0, limit)
		for i := drift - 1 - offset; i >= 0 && len(wantDrift) < limit; i-- {
			wantDrift = append(wantDrift, fmt.Sprintf("drift-%03d", i))
		}
		gotDrift := make([]string, 0, len(status.Drift))
		for _, record := range status.Drift {
			gotDrift = append(gotDrift, record.ID)
		}
		if status.Drift == nil || !slices.Equal(gotDrift, wantDrift) {
			t.Fatalf("%s drift records=%d %v, want %d %v", query, len(gotDrift), gotDrift, len(wantDrift), wantDrift)
		}
		if status.CurrentError != "fixture failure" || len(status.Repositories) != 1 || status.Observations == nil || status.Activity == nil {
			t.Fatalf("%s status=%+v", query, status)
		}
		return status
	}

	// The default page: 50 of each history, newest first.
	first := read("", defaultMonitorPageLimit, 0)
	if len(first.Observations) != 50 || len(first.Activity) != 50 ||
		first.Observations[0].OccurrenceID != "commit-056" || first.Activity[0].ID != full.Activity[activity-1].ID {
		t.Fatalf("default page observations=%d activity=%d first=%s/%d", len(first.Observations), len(first.Activity), first.Observations[0].OccurrenceID, first.Activity[0].ID)
	}
	// The default page holds the 50 oldest open drift records, and the next
	// page holds the last two.
	if len(first.Drift) != 50 || first.Drift[0].ID != "drift-051" || first.Drift[49].ID != "drift-002" {
		t.Fatalf("default page drift=%d", len(first.Drift))
	}
	if rest := read("?limit=10&offset=50", 10, 50); len(rest.Drift) != 2 || rest.Drift[0].ID != "drift-001" || rest.Drift[1].ID != "drift-000" {
		t.Fatalf("limit 10 offset 50 drift=%+v", rest.Drift)
	}
	// A REST walk with unequal totals ends when both are exhausted, and
	// returns each row once, as the full read holds it.
	var walkedObservations []monitor.ObservationRecord
	var walkedActivity []monitor.Activity
	for offset := 0; offset < observations || offset < activity; offset += 20 {
		page := read(fmt.Sprintf("?limit=20&offset=%d", offset), 20, offset)
		walkedObservations = append(walkedObservations, page.Observations...)
		walkedActivity = append(walkedActivity, page.Activity...)
	}
	wantObservations := slices.Clone(full.Observations)
	slices.Reverse(wantObservations)
	wantActivity := slices.Clone(full.Activity)
	slices.Reverse(wantActivity)
	for name, pair := range map[string][2]any{"observations": {walkedObservations, wantObservations}, "activity": {walkedActivity, wantActivity}} {
		got, _ := json.Marshal(pair[0])
		want, _ := json.Marshal(pair[1])
		if !bytes.Equal(got, want) {
			t.Fatalf("%s walk differs from the full read\n got %s\nwant %s", name, got, want)
		}
	}
	// Offsets past one history's end, past both, and at the bounds.
	if page := read("?limit=10&offset=57", 10, 57); len(page.Observations) != 0 || len(page.Activity) != 6 {
		t.Fatalf("offset 57 observations=%d activity=%d", len(page.Observations), len(page.Activity))
	}
	for _, valid := range []struct {
		query         string
		limit, offset int
		rows          int
	}{
		{"?limit=1", 1, 0, 1},
		{"?limit=200", 200, 0, observations},
		{"?limit=1&offset=0", 1, 0, 1},
		{"?limit=200&offset=2147483647", 200, 2147483647, 0},
	} {
		if page := read(valid.query, valid.limit, valid.offset); len(page.Observations) != valid.rows {
			t.Fatalf("%s observations=%d, want %d", valid.query, len(page.Observations), valid.rows)
		}
	}
	if body := get("?limit=200&offset=2147483647").Body.String(); !strings.Contains(body, `"observations":[]`) || !strings.Contains(body, `"activity":[]`) || !strings.Contains(body, `"drift":[]`) {
		t.Fatalf("an empty page is not an array: %s", body)
	}

	// Every invalid page answers 400 and reads nothing.
	before := paged.pages
	for _, query := range []string{
		"?limit=0", "?limit=201", "?limit=-1", "?limit=abc", "?limit=1.5", "?limit=", "?limit=1&limit=2",
		"?offset=1", "?offset=0", "?limit=1&offset=-1", "?limit=1&offset=2147483648", "?limit=1&offset=x",
		"?limit=1&offset=1&offset=2", "?limit=%zz", "?limit=1&offset=%2", "?other=%zz",
	} {
		if response := get(query); response.Code != http.StatusBadRequest || response.Header().Get("X-Conveyor-Total") != "" {
			t.Fatalf("GET /v1/monitor%s status=%d headers=%v body=%s", query, response.Code, response.Header(), response.Body.String())
		}
	}
	if paged.pages != before {
		t.Fatalf("invalid pages reached the store %d times", paged.pages-before)
	}

	// A server with no monitor still answers 501.
	server.Monitor = nil
	if response := get(""); response.Code != http.StatusNotImplemented {
		t.Fatalf("no monitor status=%d", response.Code)
	}
}

// TestMonitorStatusPagingStoreFailure proves a failed count or page read
// answers a generic 500 with no partial body, no paging headers, and no error
// text, and logs the redacted cause (DEC-197; component-http-api).
func TestMonitorStatusPagingStoreFailure(t *testing.T) {
	const private = "monitor-private-driver-text"
	for _, failure := range []string{"count", "page"} {
		t.Run(failure, func(t *testing.T) {
			st := store.NewMemory()
			paged := &pagedMonitorStore{Store: st.(monitor.Store), fail: fmt.Errorf("%s statement: %s", failure, private)}
			server := NewServer(st)
			server.Workspace, server.Repos, server.BearerToken = "demo", []string{"conveyor"}, "secret"
			server.Monitor = &monitor.Service{Store: paged, WorkspaceID: "demo", Enabled: true}
			var logged bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logged)
			t.Cleanup(func() { log.SetOutput(previous) })
			request := httptest.NewRequest(http.MethodGet, "/v1/monitor?limit=5&offset=5", nil)
			authenticatedMemoryRead(server, request)
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, request)
			if response.Code != http.StatusInternalServerError || response.Body.String() != "internal server error\n" {
				t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
			}
			if strings.Contains(response.Body.String(), private) || response.Header().Get("X-Conveyor-Total") != "" || paged.pages != 1 {
				t.Fatalf("failure leaked: headers=%v pages=%d", response.Header(), paged.pages)
			}
			if !strings.Contains(logged.String(), "store failure") || !strings.Contains(logged.String(), private) {
				t.Fatalf("log=%q", logged.String())
			}
		})
	}
}

// TestMonitorSubmittedCauseBoundary: only the merge step can name the merge
// behind a change, because a named merge can spare a design its drift. The
// route refuses a submitted cause in every spelling that the observation
// decoder reads, and it records nothing. The same request with no cause is
// recorded as a change with no known merge.
func TestMonitorSubmittedCauseBoundary(t *testing.T) {
	const (
		heldDesign, otherDesign = "DESIGN-held", "DESIGN-other"
		changedPath             = "internal/dispatch/dispatch.go"
		mergeHead               = "lineaged-head"
		sourceURL               = "https://example.test/pull/520"
		refusal                 = "Do not submit causal_event_id.\n"
	)
	now := time.Date(2026, 8, 13, 8, 0, 0, 0, time.UTC)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	text := func(t *testing.T, value any) string {
		t.Helper()
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}

	type fixture struct {
		st                         store.Store
		server                     *Server
		handler                    http.Handler
		delivery                   string
		merge                      int64
		counting                   bool
		intakeCalls, processStarts int
	}
	// The delivery holds only the first design. The second design is created
	// after the attachment, so the same merge judges one and drifts the other.
	newFixture := func(t *testing.T) *fixture {
		t.Helper()
		f := &fixture{st: store.NewMemory()}
		f.server = NewServer(f.st)
		f.server.Workspace, f.server.Repos, f.server.BearerToken = "demo", []string{"conveyor"}, "secret"
		f.server.ConfigProvider = func(context.Context) (*config.Config, error) {
			return &config.Config{
				Workspace: "demo", MaxBounces: 4, Repos: []config.Repo{{Name: "conveyor", Base: "main"}},
				Routing: config.Routing{Stages: map[string]config.StageRoute{
					"spec": {TimeoutText: "30m"}, "implement": {TimeoutText: "4h"}, "review": {TimeoutText: "1h"},
				}},
				Review:    config.ReviewPanel{Seats: []config.ReviewSeat{{}}},
				Execution: config.ExecutionPolicy{DefaultPlanState: "needed", MergeApproval: true},
			}, nil
		}
		f.server.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Reconcile outside change", nil }
		f.server.Monitor = &monitor.Service{
			Store: f.st.(monitor.Store), Now: func() time.Time { return now },
			// Processing starts by reading the scope. A status read does the same,
			// so only calls made while counting is on are counted.
			ResolveScope: func(context.Context) (string, bool, map[string]struct{}, error) {
				if f.counting {
					f.processStarts++
				}
				return "demo", true, map[string]struct{}{"conveyor": {}}, nil
			},
			Intake: func(ctx context.Context, request monitor.TaskRequest) (monitor.IntakeResult, error) {
				if f.counting {
					f.intakeCalls++
				}
				return f.server.CreateMonitorTask(ctx, request)
			},
		}
		f.handler = f.server.Handler()

		f.delivery = core.NewTaskID()
		if err := f.st.CreateTask(ctx, core.Task{
			ID: f.delivery, Workspace: "demo", Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + f.delivery,
			Title: "lineaged-delivery", State: core.TaskQueued, NextStage: core.StageTriage, CreatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		confirmDesign := func(id string) {
			_, version, err := f.st.CreateSystemDesign(ctx, core.SystemDesign{ID: id, Title: id, Category: "Architecture"}, core.SystemDesignVersion{
				Content: "# Design\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/dispatch/**\n```", Origin: core.SystemDesignOriginOperator,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err = f.st.ConfirmSystemDesignVersion(ctx, id, version.Version, 0); err != nil {
				t.Fatal(err)
			}
		}
		confirmDesign(heldDesign)
		attached, err := f.st.AttachSubmissionGovernance(ctx, f.delivery, "conveyor", []string{changedPath}, store.SubmissionGovernanceAttribution{
			WorkOrderID: f.delivery + "-implement", SessionID: "worker-session",
		})
		if err != nil || len(attached.Attached) != 1 || attached.Attached[0].ID != heldDesign {
			t.Fatalf("attached=%+v err=%v", attached, err)
		}
		confirmDesign(otherDesign)
		if err = f.st.AppendEvent(ctx, core.Event{TaskID: f.delivery, Kind: "merge.confirmed", Payload: core.JSONPayload(map[string]any{
			"repository": "kidus-tiliksew/conveyor", "head_sha": mergeHead,
		})}); err != nil {
			t.Fatal(err)
		}
		events, err := f.st.ListEvents(ctx, f.delivery)
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range events {
			if event.Kind == "merge.confirmed" {
				f.merge = event.ID
			}
		}
		if f.merge <= 0 {
			t.Fatalf("the delivery has no merge event: %+v", events)
		}
		return f
	}

	// records holds copies of everything that a report can change.
	type records struct {
		page    string
		headers []string
		status  monitor.Status
		// The JSON form of a task leaves some fields out, so tasks are kept both
		// as values and as text.
		tasks    []core.Task
		taskText string
		events   map[string][]string
		designs  map[string][]string
	}
	read := func(t *testing.T, f *fixture) records {
		t.Helper()
		out := records{events: map[string][]string{}, designs: map[string][]string{}}
		request := authenticatedMemoryRead(f.server, httptest.NewRequest(http.MethodGet, "/v1/monitor", nil))
		response := httptest.NewRecorder()
		f.handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("monitor status=%d body=%s", response.Code, response.Body.String())
		}
		out.page = response.Body.String()
		for _, name := range []string{"X-Conveyor-Total", "X-Conveyor-Limit", "X-Conveyor-Offset"} {
			out.headers = append(out.headers, response.Header().Get(name))
		}
		if err := json.Unmarshal([]byte(out.page), &out.status); err != nil {
			t.Fatal(err)
		}
		// Each list must be whole, or a new row could hide outside the page.
		if out.status.ObservationsTotal == nil || *out.status.ObservationsTotal != len(out.status.Observations) ||
			out.status.ActivityTotal == nil || *out.status.ActivityTotal != len(out.status.Activity) ||
			out.status.DriftCount != len(out.status.Drift) || out.headers[0] != fmt.Sprint(len(out.status.Observations)) {
			t.Fatalf("the monitor page is not whole: headers=%q body=%s", out.headers, out.page)
		}
		var err error
		if out.tasks, err = f.st.ListTasks(ctx); err != nil {
			t.Fatal(err)
		}
		slices.SortFunc(out.tasks, func(a, b core.Task) int { return strings.Compare(a.ID, b.ID) })
		out.taskText = text(t, out.tasks)
		eventTexts := func(events []core.Event, err error) []string {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			texts := make([]string, 0, len(events))
			for _, event := range events {
				texts = append(texts, text(t, event))
			}
			return texts
		}
		// The empty ID holds the events that belong to no task.
		out.events[""] = eventTexts(f.st.ListEvents(ctx, ""))
		for _, task := range out.tasks {
			out.events[task.ID] = eventTexts(f.st.ListEvents(ctx, task.ID))
		}
		for _, id := range []string{heldDesign, otherDesign} {
			out.designs[id] = eventTexts(f.st.ListSystemDesignEvents(ctx, id))
		}
		if len(out.events[""]) == 0 || !strings.Contains(strings.Join(out.events[f.delivery], "\n"), fmt.Sprintf(`{"id":%d,`, f.merge)) ||
			len(out.designs[heldDesign]) == 0 || len(out.designs[otherDesign]) == 0 {
			t.Fatalf("the seeded events are missing: events=%q designs=%q", out.events, out.designs)
		}
		return out
	}
	requireSameTasks := func(t *testing.T, before, after records) {
		t.Helper()
		if after.taskText != before.taskText || !reflect.DeepEqual(after.tasks, before.tasks) {
			t.Fatalf("tasks changed: before=%s after=%s", before.taskText, after.taskText)
		}
	}
	requireSameRecords := func(t *testing.T, before, after records) {
		t.Helper()
		if after.page != before.page || !slices.Equal(after.headers, before.headers) {
			t.Fatalf("monitor page changed: before=%q %s after=%q %s", before.headers, before.page, after.headers, after.page)
		}
		requireSameTasks(t, before, after)
		if !reflect.DeepEqual(after.events, before.events) {
			t.Fatalf("task events changed: before=%q after=%q", before.events, after.events)
		}
		if !reflect.DeepEqual(after.designs, before.designs) {
			t.Fatalf("design events changed: before=%q after=%q", before.designs, after.designs)
		}
	}
	// addedEvents returns the events that follow the earlier ones, which must
	// all still be there.
	addedEvents := func(t *testing.T, before, after []string) []core.Event {
		t.Helper()
		if len(after) < len(before) || !slices.Equal(after[:len(before)], before) {
			t.Fatalf("earlier events changed: before=%q after=%q", before, after)
		}
		var added []core.Event
		for _, encoded := range after[len(before):] {
			var event core.Event
			if err := json.Unmarshal([]byte(encoded), &event); err != nil {
				t.Fatal(err)
			}
			added = append(added, event)
		}
		return added
	}

	post := func(f *fixture, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/v1/monitor/observations", strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer secret")
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		f.intakeCalls, f.processStarts, f.counting = 0, 0, true
		f.handler.ServeHTTP(response, request)
		f.counting = false
		return response
	}
	decode := func(t *testing.T, body string) monitor.Observation {
		t.Helper()
		var observation monitor.Observation
		if err := json.NewDecoder(strings.NewReader(body)).Decode(&observation); err != nil {
			t.Fatal(err)
		}
		return observation
	}
	// members is the literal request without its braces, so that a row can add
	// a repeated key, an escaped key or a null.
	members := func(kind monitor.SignalKind) string {
		return fmt.Sprintf(`"repository":"conveyor","kind":%q,"occurrence_id":"pr:520","source_url":%q,"commit_sha":%q,"changed_paths":[%q]`, kind, sourceURL, mergeHead, changedPath)
	}
	requireDrift := func(t *testing.T, status monitor.Status, want ...monitor.Drift) {
		t.Helper()
		got := slices.Clone(status.Drift)
		slices.SortFunc(got, func(a, b monitor.Drift) int { return strings.Compare(a.ID, b.ID) })
		slices.SortFunc(want, func(a, b monitor.Drift) int { return strings.Compare(a.ID, b.ID) })
		if text(t, got) != text(t, want) {
			t.Fatalf("drift=%s, want %s", text(t, got), text(t, want))
		}
	}
	requireActivity := func(t *testing.T, before, after monitor.Status, want ...string) {
		t.Helper()
		var kinds []string
		for _, activity := range after.Activity[:len(after.Activity)-len(before.Activity)] {
			kinds = append(kinds, activity.Kind)
		}
		slices.Sort(kinds)
		slices.Sort(want)
		if !slices.Equal(kinds, want) {
			t.Fatalf("activity=%q, want %q", kinds, want)
		}
	}
	requireDesignDrift := func(t *testing.T, added []core.Event, designID, driftID string, cause int64) {
		t.Helper()
		if len(added) != 1 || added[0].Kind != "system_design.drift_detected" {
			t.Fatalf("%s events=%+v, want one drift", designID, added)
		}
		var payload struct {
			DocumentID    string `json:"document_id"`
			DriftID       string `json:"drift_id"`
			CausalEventID int64  `json:"causal_event_id"`
		}
		if err := json.Unmarshal(added[0].Payload, &payload); err != nil || payload.DocumentID != designID || payload.DriftID != driftID || payload.CausalEventID != cause {
			t.Fatalf("%s drift payload=%+v err=%v", designID, payload, err)
		}
	}

	// requireAccepted posts a request that names no cause and proves that every
	// watched record moves when a report is recorded.
	requireAccepted := func(t *testing.T, f *fixture, kind monitor.SignalKind, body string) {
		t.Helper()
		before := read(t, f)
		response := post(f, body)
		intakeCalls, processStarts := f.intakeCalls, f.processStarts
		if response.Code != http.StatusAccepted {
			t.Fatalf("without a cause: status=%d body=%s, want 202", response.Code, response.Body.String())
		}
		after := read(t, f)
		if len(after.status.Observations) != 1 {
			t.Fatalf("observations=%+v, want one", after.status.Observations)
		}
		stored := after.status.Observations[0]
		observation := monitor.Observation{
			WorkspaceID: "demo", Repository: "conveyor", Kind: kind, OccurrenceID: "pr:520", SourceURL: sourceURL,
			CommitSHA: mergeHead, ChangedPaths: []string{changedPath}, ObservedAt: now,
		}
		want := monitor.ObservationRecord{
			Observation: observation, TaskID: stored.TaskID, TaskOutcome: "created", State: "task_linked",
			CreatedAt: now, UpdatedAt: stored.UpdatedAt,
		}
		written := httptest.NewRecorder()
		writeJSON(written, http.StatusAccepted, want)
		if response.Body.String() != written.Body.String() {
			t.Fatalf("body=%s, want %s", response.Body.String(), written.Body.String())
		}
		// The monitor itself gives the same record for the same report.
		normal, err := newFixture(t).server.Monitor.Process(ctx, decode(t, body))
		if err != nil {
			t.Fatal(err)
		}
		normal.TaskID, normal.UpdatedAt = stored.TaskID, stored.UpdatedAt
		if text(t, normal) != text(t, want) {
			t.Fatalf("service record=%s, want %s", text(t, normal), text(t, want))
		}
		if intakeCalls != 1 || processStarts != 1 {
			t.Fatalf("intake calls=%d process starts=%d, want 1 and 1", intakeCalls, processStarts)
		}

		if text(t, stored) != text(t, want) || !slices.Equal(after.headers, []string{"1", "50", "0"}) {
			t.Fatalf("stored observation=%s headers=%q, want %s", text(t, stored), after.headers, text(t, want))
		}
		requireActivity(t, before.status, after.status, "monitor.observed", "monitor.task_created", "monitor.drift_detected",
			"system_design.drift_detected", "system_design.drift_detected")
		identity := observation.Identity()
		drift := monitor.Drift{
			ID: identity, WorkspaceID: "demo", Repository: "conveyor", Kind: kind, SourceURL: sourceURL,
			CommitSHA: mergeHead, TaskID: stored.TaskID, DetectedAt: now,
		}
		held, other := drift, drift
		held.ID, held.SystemDesignID = "design:"+heldDesign+":"+identity, heldDesign
		other.ID, other.SystemDesignID = "design:"+otherDesign+":"+identity, otherDesign
		held.SystemDesignVersion, other.SystemDesignVersion = 1, 1
		held.MatchingPaths, other.MatchingPaths = []string{changedPath}, []string{changedPath}
		requireDrift(t, after.status, drift, held, other)

		var kept []core.Task
		for _, task := range after.tasks {
			if task.ID != stored.TaskID {
				kept = append(kept, task)
			} else if task.Source != "monitor:"+string(kind) || task.Repo != "conveyor" {
				t.Fatalf("monitor task=%+v", task)
			}
		}
		if len(after.tasks) != len(before.tasks)+1 || !reflect.DeepEqual(kept, before.tasks) || text(t, kept) != before.taskText {
			t.Fatalf("tasks=%s, want one more than %s", after.taskText, before.taskText)
		}

		if !slices.Equal(after.events[f.delivery], before.events[f.delivery]) {
			t.Fatalf("delivery events changed: before=%q after=%q", before.events[f.delivery], after.events[f.delivery])
		}
		var taskKinds []string
		for _, event := range addedEvents(t, nil, after.events[stored.TaskID]) {
			if strings.HasPrefix(event.Kind, "monitor.") {
				taskKinds = append(taskKinds, event.Kind)
			}
		}
		wantKinds := []string{"monitor.classified", "monitor.drift_detected", "monitor.observed", "monitor.task_created"}
		if kind.ReusesOpenTask() {
			wantKinds = append(wantKinds, "monitor.occurrence_observed")
		}
		slices.Sort(taskKinds)
		slices.Sort(wantKinds)
		if !slices.Equal(taskKinds, wantKinds) {
			t.Fatalf("monitor task events=%q, want %q", taskKinds, wantKinds)
		}

		// One drift event and nothing else also shows that no merge was judged.
		requireDesignDrift(t, addedEvents(t, before.designs[heldDesign], after.designs[heldDesign]), heldDesign, held.ID, 0)
		requireDesignDrift(t, addedEvents(t, before.designs[otherDesign], after.designs[otherDesign]), otherDesign, other.ID, 0)
	}

	// Each row posts to its own fixture. A refused row then posts the same
	// report with no cause and no other fault to that fixture.
	for _, row := range []struct {
		name string
		kind monitor.SignalKind
		// body builds the request from its ordinary members and the ID of the
		// merge. A nil body posts the members alone.
		body func(members string, merge int64) string
		// readsCause marks a body from which the observation decoder reads the
		// merge, so that its refusal closes a way in that works.
		readsCause bool
		// status and answer are the refusal. A zero status is a recorded report.
		status        int
		answer        string
		processStarts int
		// control is the accepted twin, when it is not the members alone.
		control func(members string) string
	}{
		{name: "real", kind: monitor.LineagedMerge, readsCause: true, status: http.StatusBadRequest, answer: refusal,
			body: func(members string, merge int64) string {
				return fmt.Sprintf(`{"causal_event_id":%d,%s}`, merge, members)
			}},
		{name: "zero", kind: monitor.LineagedMerge, status: http.StatusBadRequest, answer: refusal,
			body: func(members string, _ int64) string { return `{"causal_event_id":0,` + members + `}` }},
		{name: "null", kind: monitor.LineagedMerge, status: http.StatusBadRequest, answer: refusal,
			body: func(members string, _ int64) string { return `{"causal_event_id":null,` + members + `}` }},
		{name: "mixed case", kind: monitor.LineagedMerge, readsCause: true, status: http.StatusBadRequest, answer: refusal,
			body: func(members string, merge int64) string {
				return fmt.Sprintf(`{"Causal_Event_ID":%d,%s}`, merge, members)
			}},
		{name: "long s", kind: monitor.LineagedMerge, readsCause: true, status: http.StatusBadRequest, answer: refusal,
			body: func(members string, merge int64) string {
				return fmt.Sprintf("{\"cau\u017fal_event_id\":%d,%s}", merge, members)
			}},
		{name: "escaped", kind: monitor.LineagedMerge, readsCause: true, status: http.StatusBadRequest, answer: refusal,
			body: func(members string, merge int64) string {
				return fmt.Sprintf(`{"cau\u0073al_event_id":%d,%s}`, merge, members)
			}},
		{name: "duplicate", kind: monitor.LineagedMerge, readsCause: true, status: http.StatusBadRequest, answer: refusal,
			body: func(members string, merge int64) string {
				return fmt.Sprintf(`{"causal_event_id":%d,"causal_event_id":null,%s}`, merge, members)
			}},
		{name: "direct", kind: monitor.DirectPush, readsCause: true, status: http.StatusBadRequest, answer: refusal,
			body: func(members string, merge int64) string {
				return fmt.Sprintf(`{"causal_event_id":%d,%s}`, merge, members)
			}},
		{name: "object cause", kind: monitor.LineagedMerge, status: http.StatusBadRequest, answer: refusal,
			body: func(members string, _ int64) string { return `{"causal_event_id":{},` + members + `}` }},
		{name: "object cause with an invalid attempt", kind: monitor.LineagedMerge, status: http.StatusBadRequest, answer: refusal,
			body: func(members string, _ int64) string {
				return `{"attempt":"x","causal_event_id":{},` + members + `}`
			}},
		{name: "cause with an unknown requirement", kind: monitor.DirectPush, readsCause: true, status: http.StatusBadRequest, answer: refusal,
			body: func(members string, merge int64) string {
				return fmt.Sprintf(`{"requirement_id":"req-x","causal_event_id":%d,%s}`, merge, members)
			}},

		{name: "absent", kind: monitor.LineagedMerge},
		{name: "nested", kind: monitor.LineagedMerge,
			body: func(members string, merge int64) string {
				return fmt.Sprintf(`{"extra":{"causal_event_id":%d},%s}`, merge, members)
			}},
		{name: "text", kind: monitor.LineagedMerge,
			body: func(members string, _ int64) string { return `{"note":"causal_event_id",` + members + `}` }},
		{name: "second object", kind: monitor.LineagedMerge,
			body: func(members string, merge int64) string {
				return fmt.Sprintf(`{%s} {"causal_event_id":%d}`, members, merge)
			}},

		{name: "unknown requirement", kind: monitor.DirectPush, status: http.StatusUnprocessableEntity,
			answer: "observe signal: unknown monitor requirement_id: req-x\n", processStarts: 1,
			body: func(members string, _ int64) string { return `{"requirement_id":"req-x",` + members + `}` }},
		{name: "invalid attempt", kind: monitor.LineagedMerge, status: http.StatusBadRequest,
			answer: "json: cannot unmarshal string into Go struct field Observation.attempt of type int\n",
			body:   func(members string, _ int64) string { return `{"attempt":"x",` + members + `}` }},
		{name: "oversized", kind: monitor.LineagedMerge, status: http.StatusRequestEntityTooLarge, answer: "request body exceeds the size limit\n",
			body: func(members string, merge int64) string {
				return fmt.Sprintf(`{"causal_event_id":%d,%s}`, merge, members) + strings.Repeat(" ", taskRouteBodyLimit)
			},
			control: func(members string) string {
				return `{` + members + `}` + strings.Repeat(" ", taskRouteBodyLimit-len(members)-2)
			}},
		{name: "truncated after the cause", kind: monitor.LineagedMerge, status: http.StatusBadRequest, answer: "unexpected EOF\n",
			body: func(members string, merge int64) string {
				return fmt.Sprintf(`{%s,"causal_event_id":%d`, members, merge)
			}},
		{name: "empty", kind: monitor.LineagedMerge, status: http.StatusBadRequest, answer: "EOF\n",
			body: func(string, int64) string { return "" }},
		{name: "array", kind: monitor.LineagedMerge, status: http.StatusBadRequest,
			answer: "json: cannot unmarshal array into Go value of type monitor.Observation\n",
			body: func(members string, merge int64) string {
				return fmt.Sprintf(`[{"causal_event_id":%d,%s}]`, merge, members)
			}},
		{name: "null body", kind: monitor.LineagedMerge, status: http.StatusBadRequest, processStarts: 1,
			answer: "observe signal: repository, supported kind, occurrence_id, and source_url are required\n",
			body:   func(string, int64) string { return "null" }},
	} {
		t.Run(row.name, func(t *testing.T) {
			f := newFixture(t)
			plain := `{` + members(row.kind) + `}`
			body := plain
			if row.body != nil {
				body = row.body(members(row.kind), f.merge)
			}
			if row.readsCause {
				if cause := decode(t, body).CausalEventID; cause != f.merge {
					t.Fatalf("the observation decoder reads cause %d from %s, want %d", cause, body, f.merge)
				}
			}
			if row.status == 0 {
				requireAccepted(t, f, row.kind, body)
				return
			}
			before := read(t, f)
			response := post(f, body)
			if response.Code != row.status {
				t.Fatalf("status=%d body=%s, want %d", response.Code, response.Body.String(), row.status)
			}
			if response.Body.String() != row.answer {
				t.Fatalf("body=%q, want %q", response.Body.String(), row.answer)
			}
			if f.intakeCalls != 0 {
				t.Fatalf("intake calls=%d, want 0", f.intakeCalls)
			}
			if f.processStarts != row.processStarts {
				t.Fatalf("process starts=%d, want %d", f.processStarts, row.processStarts)
			}
			requireSameRecords(t, before, read(t, f))
			control := plain
			if row.control != nil {
				control = row.control(members(row.kind))
			}
			requireAccepted(t, f, row.kind, control)
		})
	}

	// The body that the first row refuses names a cause that works: from the
	// merge step the same report spares the held design its drift.
	t.Run("trusted twin", func(t *testing.T) {
		f := newFixture(t)
		observation := decode(t, fmt.Sprintf(`{"causal_event_id":%d,%s}`, f.merge, members(monitor.LineagedMerge)))
		before := read(t, f)
		f.counting = true
		record, err := f.server.Monitor.ProcessDesignMerge(ctx, observation, f.delivery)
		f.counting = false
		if err != nil {
			t.Fatal(err)
		}
		observation.WorkspaceID, observation.ObservedAt = "demo", now
		want := monitor.ObservationRecord{Observation: observation, State: "observed", CreatedAt: now, UpdatedAt: now}
		if observation.CausalEventID != f.merge || text(t, record) != text(t, want) {
			t.Fatalf("record=%s, want %s", text(t, record), text(t, want))
		}
		if f.intakeCalls != 0 || f.processStarts != 1 {
			t.Fatalf("intake calls=%d scope reads=%d, want 0 and 1", f.intakeCalls, f.processStarts)
		}
		after := read(t, f)
		if text(t, after.status.Observations) != text(t, []monitor.ObservationRecord{want}) {
			t.Fatalf("observations=%s, want %s", text(t, after.status.Observations), text(t, want))
		}
		requireActivity(t, before.status, after.status, "system_design.drift_evaluated", "system_design.drift_detected")
		driftID := "design:" + otherDesign + ":" + observation.Identity()
		requireDrift(t, after.status, monitor.Drift{
			ID: driftID, WorkspaceID: "demo", Repository: "conveyor", Kind: monitor.LineagedMerge, SourceURL: sourceURL,
			CommitSHA: mergeHead, SystemDesignID: otherDesign, SystemDesignVersion: 1, CausalEventID: f.merge,
			MatchingPaths: []string{changedPath}, TaskID: f.delivery, DetectedAt: now,
		})
		requireSameTasks(t, before, after)
		if !slices.Equal(after.events[f.delivery], before.events[f.delivery]) {
			t.Fatalf("delivery events changed: before=%q after=%q", before.events[f.delivery], after.events[f.delivery])
		}
		judged := addedEvents(t, before.designs[heldDesign], after.designs[heldDesign])
		if len(judged) != 1 || judged[0].Kind != "system_design.merge_judged" {
			t.Fatalf("held design events=%+v, want one merge judgment", judged)
		}
		var payload struct {
			Version        int      `json:"version"`
			DeliveryTaskID string   `json:"delivery_task_id"`
			MergeEventID   int64    `json:"merge_event_id"`
			MergeHeadSHA   string   `json:"merge_head_sha"`
			MatchingPaths  []string `json:"matching_paths"`
		}
		if err = json.Unmarshal(judged[0].Payload, &payload); err != nil || payload.Version != 1 || payload.DeliveryTaskID != f.delivery ||
			payload.MergeEventID != f.merge || payload.MergeHeadSHA != mergeHead || !slices.Equal(payload.MatchingPaths, []string{changedPath}) {
			t.Fatalf("judgment=%+v err=%v", payload, err)
		}
		requireDesignDrift(t, addedEvents(t, before.designs[otherDesign], after.designs[otherDesign]), otherDesign, driftID, f.merge)
	})
}
