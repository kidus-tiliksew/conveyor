package httpapi

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

const (
	quietTaskBody = "  People see the new label.\r\n\r\n- It is short.\n\n"
	// The white space around the text proves that advice never rewrites it.
	warnedTaskBody = "  People see the new label in docs/tasks.md.\r\n\r\n- It is short.\n\n"
)

var warnedTaskAdvice = []string{"The task description holds implementation detail, such as a file path, a route list or a code value. Move it to the execution plan."}

// taskWarningRecord is everything a creation call may write: the whole stored
// task, its events, and the number of triage requests.
type taskWarningRecord struct {
	task   core.Task
	events []core.Event
	queued int32
	total  int
}

func (f *crateFixture) taskWarningRecord(t *testing.T, id string) taskWarningRecord {
	t.Helper()
	task, err := f.store.GetTask(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	events, err := f.store.ListEvents(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return taskWarningRecord{task: task, events: events, queued: f.notified.Load(), total: f.taskCount(t)}
}

// requireCreated checks that a creation call stored the body byte for byte in
// a queued task, wrote its first event, and asked for triage once.
func (f *crateFixture) requireCreated(t *testing.T, before int32, id, body string) taskWarningRecord {
	t.Helper()
	record := f.taskWarningRecord(t, id)
	if record.task.Body != body || record.task.State != core.TaskQueued {
		t.Fatalf("stored body %q in state %q, want %q in state queued", record.task.Body, record.task.State, body)
	}
	if len(record.events) == 0 || record.events[0].Kind != "task.created" || record.queued != before+1 {
		t.Fatalf("events=%d, triage requests=%d, want the created event and %d", len(record.events), record.queued, before+1)
	}
	return record
}

func (f *crateFixture) requireUnchanged(t *testing.T, label string, want taskWarningRecord) {
	t.Helper()
	if got := f.taskWarningRecord(t, want.task.ID); !reflect.DeepEqual(got, want) {
		t.Fatalf("%s changed the record:\n got %+v\nwant %+v", label, got, want)
	}
}

// splitTaskAdvice takes size_warnings out of a reply. What is left must be the
// reply that clients read before the advice existed: the same fields at the
// same place, byte for byte.
func splitTaskAdvice(t *testing.T, raw []byte) (reply map[string]json.RawMessage, advice []string, present bool) {
	t.Helper()
	if err := json.Unmarshal(raw, &reply); err != nil {
		t.Fatalf("decode reply %s: %v", raw, err)
	}
	if value, ok := reply["size_warnings"]; ok {
		present = true
		if err := json.Unmarshal(value, &advice); err != nil {
			t.Fatalf("size_warnings is not a string array: %s", value)
		}
		delete(reply, "size_warnings")
	}
	return reply, advice, present
}

// requireLegacyTask checks a task object against the literal fields that the
// reply held before the advice, and against the bytes of a plain task.
func requireLegacyTask(t *testing.T, raw []byte, stored core.Task, crateID, crateName, source string) {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	decoded := func(value any) (result any) {
		if err := json.Unmarshal([]byte(jsonText(t, value)), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	want := map[string]any{
		"id": stored.ID, "workspace": "alpha", "source": source, "title": "Generated title", "body": stored.Body,
		"class": "", "level": "", "crate": map[string]any{"id": crateID, "name": crateName},
		"plan_state": "needed", "merge_approval": true, "policy_version": float64(stored.PolicyVersion), "policy_contract": decoded(stored.SetupContract),
		"repo": "api", "base_branch": "main", "branch": "conveyor/task-" + stored.ID, "state": "queued",
		"context": decoded(stored.Context), "created_at": decoded(stored.CreatedAt),
	}
	if stored.NextStage != "" {
		want["next_stage"] = string(stored.NextStage)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("task fields:\n got %v\nwant %v", got, want)
	}
	var plain core.Task
	if err := json.Unmarshal(raw, &plain); err != nil {
		t.Fatal(err)
	}
	if text := jsonText(t, plain); text != string(raw) {
		t.Errorf("task bytes:\n got %s\nwant %s", raw, text)
	}
}

func jsonText(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// requireRESTTask checks a REST reply: flat task fields, and advice only when
// the body earns it.
func (f *crateFixture) requireRESTTask(t *testing.T, raw []byte, advice []string, crateID string) string {
	t.Helper()
	raw = bytes.TrimSpace(raw)
	reply, got, present := splitTaskAdvice(t, raw)
	if present != (advice != nil) || !slices.Equal(got, advice) {
		t.Fatalf("size_warnings present=%v %q, want %q in %s", present, got, advice, raw)
	}
	var id string
	if err := json.Unmarshal(reply["id"], &id); err != nil || id == "" {
		t.Fatalf("the reply holds no top-level task ID: %s", raw)
	}
	stored, err := f.store.GetTask(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	legacy := string(raw)
	if present {
		suffix := `,"size_warnings":` + jsonText(t, advice) + "}"
		head, found := strings.CutSuffix(legacy, suffix)
		if !found {
			t.Fatalf("size_warnings does not follow the task fields: %s", raw)
		}
		legacy = head + "}"
	}
	requireLegacyTask(t, []byte(legacy), stored, crateID, "Label work", "api")
	return id
}

func (f *crateFixture) postTaskForm(t *testing.T, key string, task map[string]any) (int, []byte) {
	t.Helper()
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	for name, value := range map[string]string{"task": jsonText(t, task), "idempotency_key": key} {
		if err := writer.WriteField(name, value); err != nil {
			t.Fatal(err)
		}
	}
	part, err := writer.CreateFormFile("attachments", "brief.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("brief")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/tasks?workspace_id=alpha", &form)
	request.Header.Set("Authorization", "Bearer "+f.editor)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response := httptest.NewRecorder()
	f.handler.ServeHTTP(response, request)
	return response.Code, response.Body.Bytes()
}

func TestRESTTaskWarnings(t *testing.T) {
	type call struct {
		body   string
		advice []string
	}
	warned, quiet := call{warnedTaskBody, warnedTaskAdvice}, call{quietTaskBody, nil}
	// Each case sends both bodies through the same call, so neither a missing
	// key nor a present one can come from the fixture.
	for name, calls := range map[string][]call{"json": {quiet, warned}, "quiet": {warned, quiet}} {
		t.Run(name, func(t *testing.T) {
			f := newCrateFixture(t)
			crate := f.createCrate(t, f.editor, map[string]any{"name": "Label work"})
			for _, call := range calls {
				before := f.notified.Load()
				status, raw := f.do(t, f.editor, http.MethodPost, "/v1/tasks", map[string]any{"body": call.body, "repo": "api", "crate_id": crate.ID})
				if status != http.StatusCreated {
					t.Fatalf("status=%d body=%s", status, raw)
				}
				id := f.requireRESTTask(t, raw, call.advice, crate.ID)
				f.requireCreated(t, before, id, call.body)
			}
		})
	}

	t.Run("multipart", func(t *testing.T) {
		f := newCrateFixture(t)
		crate := f.createCrate(t, f.editor, map[string]any{"name": "Label work"})
		for key, call := range map[string]call{"warned": warned, "quiet": quiet} {
			task := map[string]any{"body": call.body, "repo": "api", "crate_id": crate.ID}
			before := f.notified.Load()
			status, first := f.postTaskForm(t, key, task)
			if status != http.StatusCreated {
				t.Fatalf("%s: status=%d body=%s", key, status, first)
			}
			id := f.requireRESTTask(t, first, call.advice, crate.ID)
			record := f.requireCreated(t, before, id, call.body)

			status, replay := f.postTaskForm(t, key, task)
			if status != http.StatusOK {
				t.Fatalf("%s: replay status=%d body=%s", key, status, replay)
			}
			if again := f.requireRESTTask(t, replay, call.advice, crate.ID); again != id {
				t.Fatalf("%s: replay named task %s, want %s", key, again, id)
			}
			f.requireUnchanged(t, key+" replay", record)

			task["body"] = call.body + "Another src/app.ts.\n"
			status, refused := f.postTaskForm(t, key, task)
			if status != http.StatusConflict || !strings.Contains(string(refused), "idempotency_key is already used by a different task") || strings.Contains(string(refused), "size_warnings") {
				t.Fatalf("%s: conflicting body status=%d body=%s", key, status, refused)
			}
			f.requireUnchanged(t, key+" conflict", record)
		}
	})
}
