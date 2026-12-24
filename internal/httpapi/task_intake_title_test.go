package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// intakeDoor files one task on one surface: JSON REST, multipart REST, or MCP
// create_task. JSON REST carries no idempotency key.
type intakeDoor struct {
	name  string
	keyed bool
	file  func(t *testing.T, key string, fields map[string]any) (task core.Task, created bool, refusal string)
}

func (f *sessionIntakeFixture) intakeDoors(token string) []intakeDoor {
	rest := func(result restIntakeResult) (core.Task, bool, string) {
		if result.status == http.StatusCreated || result.status == http.StatusOK {
			return result.task, result.status == http.StatusCreated, ""
		}
		return core.Task{}, false, http.StatusText(result.status) + ": " + result.body
	}
	return []intakeDoor{
		{"json", false, func(t *testing.T, _ string, fields map[string]any) (core.Task, bool, string) {
			return rest(f.postTaskJSON(t, token, intakeFields(fields)))
		}},
		{"multipart", true, func(t *testing.T, key string, fields map[string]any) (core.Task, bool, string) {
			return rest(f.postTaskMultipart(t, token, intakeFields(fields), key))
		}},
		{"mcp", true, func(t *testing.T, key string, fields map[string]any) (core.Task, bool, string) {
			result := f.callMCP(t, token, "create_task", intakeArgs(key, fields))
			return result.task, result.created, result.errText
		}},
	}
}

// TestIntakeExplicitTitle proves each surface trims and stores an explicit
// title, calls no generator, keeps the body, counts the bound in UTF-8 bytes,
// and works with no generator configured (req-intake-and-triage REQ-1,
// AC-1.2, AC-1.3; DEC-176).
func TestIntakeExplicitTitle(t *testing.T) {
	f := newSessionIntakeFixture(t)
	f.server.GenerateTaskTitle = nil
	const body = "# A heading that is not the title\n\n  Body text.  \n"
	for _, door := range f.intakeDoors(humanIntakeToken(core.WorkspaceRoleOperator)) {
		for name, tc := range map[string]struct{ given, want string }{
			"plain":                 {"Add the batch route", "Add the batch route"},
			"trimmed":               {" \t Add the batch route \n", "Add the batch route"},
			"200 bytes":             {strings.Repeat("a", 200), strings.Repeat("a", 200)},
			"200 bytes after trim":  {"  " + strings.Repeat("a", 200) + "  ", strings.Repeat("a", 200)},
			"200 bytes of two-byte": {strings.Repeat("é", 100), strings.Repeat("é", 100)},
			"markdown stays text":   {"# Not a heading `x`", "# Not a heading `x`"},
		} {
			task, created, refusal := door.file(t, "title-"+door.name+"-"+name, map[string]any{"title": tc.given, "body": body})
			if refusal != "" || !created || task.Title != tc.want || task.Body != body {
				t.Fatalf("%s %s: created=%t title=%q body=%q refusal=%q", door.name, name, created, task.Title, task.Body, refusal)
			}
			events := f.createdEvents(t, task.ID)
			var recorded store.TaskCreatedEvent
			if len(events) != 1 || json.Unmarshal(events[0].Payload, &recorded) != nil || !recorded.ExplicitTitle || strings.Contains(string(events[0].Payload), tc.want) {
				t.Fatalf("%s %s: task.created=%+v", door.name, name, events)
			}
		}
		if _, _, refusal := door.file(t, "no-title-"+door.name, nil); !strings.Contains(refusal, "task title generation is unavailable") {
			t.Fatalf("%s: an omitted title without a generator: %q", door.name, refusal)
		}
	}
}

// TestIntakeInvalidTitleRecordsNothing proves each refused title on each
// surface writes nothing and calls no generator, also under a key that names
// a task (req-intake-and-triage AC-1.3).
func TestIntakeInvalidTitleRecordsNothing(t *testing.T) {
	f := newSessionIntakeFixture(t)
	for _, door := range f.intakeDoors(humanIntakeToken(core.WorkspaceRoleOperator)) {
		used := "used-" + door.name
		if _, created, refusal := door.file(t, used, nil); refusal != "" || !created {
			t.Fatalf("%s: first task: %q", door.name, refusal)
		}
		for name, title := range map[string]any{
			"null":                 nil,
			"number":               7,
			"boolean":              true,
			"list":                 []any{"Title"},
			"empty":                "",
			"blank":                " \t\n ",
			"line feed":            "First\nsecond",
			"carriage return":      "First\rsecond",
			"201 bytes":            strings.Repeat("a", 201),
			"201 bytes, 101 runes": strings.Repeat("é", 100) + "a",
		} {
			for _, key := range []string{"fresh-" + door.name, used} {
				tasks, titles, notified := f.taskCount(t), f.titles.Load(), f.notified.Load()
				_, _, refusal := door.file(t, key, map[string]any{"title": title})
				if !strings.Contains(refusal, invalidTaskTitle) || (door.name != "mcp" && !strings.HasPrefix(refusal, "Bad Request: ")) {
					t.Fatalf("%s %s key %s: refusal=%q", door.name, name, key, refusal)
				}
				f.requireNoSideEffects(t, door.name+" "+name, tasks, titles, notified)
			}
		}
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/tasks?workspace_id=alpha", strings.NewReader(`{"body":"Two titles","repo":"api","title":"One","TITLE":"Two"}`))
	request.Header.Set("Authorization", "Bearer "+humanIntakeToken(core.WorkspaceRoleOperator))
	if result := f.serveIntake(t, request); result.status != http.StatusBadRequest || result.code() != invalidTaskTitle {
		t.Fatalf("two spellings: status=%d body=%s", result.status, result.body)
	}
}

// TestIntakeTitleRetry proves a keyed retry compares whether a title was
// stated and its normalized text, returns the original task with no new title,
// and refuses every other request (req-intake-and-triage AC-1.3, AC-2.1,
// AC-2.2).
func TestIntakeTitleRetry(t *testing.T) {
	f := newSessionIntakeFixture(t)
	for _, door := range f.intakeDoors(humanIntakeToken(core.WorkspaceRoleOperator)) {
		if !door.keyed {
			continue
		}
		explicit, generated := "explicit-"+door.name, "generated-"+door.name
		first, _, refusal := door.file(t, explicit, map[string]any{"title": "Keep this title"})
		if refusal != "" {
			t.Fatal(refusal)
		}
		plain, _, refusal := door.file(t, generated, nil)
		if refusal != "" {
			t.Fatal(refusal)
		}
		tasks, titles, notified := f.taskCount(t), f.titles.Load(), f.notified.Load()
		for _, title := range []string{"Keep this title", "  Keep this title\n"} {
			if again, created, refusal := door.file(t, explicit, map[string]any{"title": title}); refusal != "" || created || again.ID != first.ID || again.Title != first.Title {
				t.Fatalf("%s: retry with %q: task=%s created=%t refusal=%q", door.name, title, again.ID, created, refusal)
			}
		}
		if again, created, refusal := door.file(t, generated, nil); refusal != "" || created || again.ID != plain.ID {
			t.Fatalf("%s: retry without a title: task=%s created=%t refusal=%q", door.name, again.ID, created, refusal)
		}
		for name, tc := range map[string]struct {
			key    string
			fields map[string]any
		}{
			"another title":                     {explicit, map[string]any{"title": "Another title"}},
			"another case":                      {explicit, map[string]any{"title": "keep this title"}},
			"an omitted title":                  {explicit, nil},
			"a title after a generated one":     {generated, map[string]any{"title": "Mine"}},
			"the generated title, now explicit": {generated, map[string]any{"title": plain.Title}},
		} {
			if _, _, refusal := door.file(t, tc.key, tc.fields); !strings.Contains(refusal, "already used by a different task") {
				t.Fatalf("%s: %s: refusal=%q", door.name, name, refusal)
			}
		}
		f.requireNoSideEffects(t, door.name+" retries", tasks, titles, notified)
	}
}

// TestIntakeExplicitTitleRedaction proves an explicit title is redacted and
// bounded before it is stored, that its retry returns the original task, and
// that an unreadable secret source refuses the creation and a retry that needs
// it, but not a retry of a title that held no secret (req-intake-and-triage
// AC-1.3; req-security-boundaries REQ-3).
func TestIntakeExplicitTitleRedaction(t *testing.T) {
	f := newSessionIntakeFixture(t)
	secrets := &workorder.Service{RedactionSecrets: titleSecrets{values: []string{titleStoredKey}}}
	f.server.WorkOrders = secrets
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "alpha")
	for _, door := range f.intakeDoors(humanIntakeToken(core.WorkspaceRoleOperator)) {
		secrets.RedactionSecrets = titleSecrets{values: []string{titleStoredKey}}
		held := map[string]any{"title": "Rotate " + titleStoredKey, "body": "Body keeps " + titleStoredKey}
		task, _, refusal := door.file(t, "secret-"+door.name, held)
		if refusal != "" || strings.Contains(task.Title, titleStoredKey) || !strings.HasPrefix(task.Title, "Rotate ") || task.Body != held["body"] {
			t.Fatalf("%s: title=%q refusal=%q", door.name, task.Title, refusal)
		}
		if stats := createdEventRedactions(t, f.store, ctx, task.ID); stats == nil || *stats != (core.RedactionStats{Exact: 1}) {
			t.Fatalf("%s: task.created redactions=%+v", door.name, stats)
		}
		// Short keys grow when placeholders replace them, so the stored title
		// is cut again at the bound.
		long, _, refusal := door.file(t, "long-"+door.name, map[string]any{"title": titleStoredKey + " " + strings.Repeat("é", (199-len(titleStoredKey))/2)})
		if refusal != "" || len(long.Title) > core.MaxTaskTitleBytes || strings.Contains(long.Title, titleStoredKey) {
			t.Fatalf("%s: long title has %d bytes: %q refusal=%q", door.name, len(long.Title), long.Title, refusal)
		}
		clean, _, refusal := door.file(t, "clean-"+door.name, map[string]any{"title": "No secret here"})
		if refusal != "" {
			t.Fatal(refusal)
		}
		if door.keyed {
			if again, created, refusal := door.file(t, "secret-"+door.name, held); refusal != "" || created || again.ID != task.ID {
				t.Fatalf("%s: retry of a redacted title: created=%t refusal=%q", door.name, created, refusal)
			}
		}

		secrets.RedactionSecrets = titleSecrets{err: errors.New("secrets unavailable")}
		tasks, titles, notified := f.taskCount(t), f.titles.Load(), f.notified.Load()
		keys := []string{"unreadable-" + door.name}
		if door.keyed {
			keys = append(keys, "secret-"+door.name)
			if again, created, refusal := door.file(t, "clean-"+door.name, map[string]any{"title": "No secret here"}); refusal != "" || created || again.ID != clean.ID {
				t.Fatalf("%s: retry of a clean title: created=%t refusal=%q", door.name, created, refusal)
			}
		}
		for _, key := range keys {
			_, _, refusal := door.file(t, key, held)
			// An agent's tool result keeps its fixed text. A person's request gets
			// the generic error of every store failure.
			want := "Internal Server Error: internal server error\n"
			if door.name == "mcp" {
				want = "task title redaction is unavailable"
			}
			if refusal != want {
				t.Fatalf("%s %s: refusal=%q", door.name, key, refusal)
			}
		}
		f.requireNoSideEffects(t, door.name+" unreadable secrets", tasks, titles, notified)
	}
}

// missedIntakeKeyStore answers the first lookup of each key as if no task held
// it, so the creation loses the unique-key race to the task already stored.
type missedIntakeKeyStore struct {
	store.Store
	missed map[string]bool
}

func (s *missedIntakeKeyStore) GetTaskByIntakeKey(ctx context.Context, key string) (core.Task, bool, error) {
	if !s.missed[key] {
		s.missed[key] = true
		return core.Task{}, false, nil
	}
	return s.Store.GetTaskByIntakeKey(ctx, key)
}

// TestIntakeTitleRetryAfterKeyCollision proves the retry that loses the
// unique-key race compares the title and the seat count as an ordinary retry
// does (req-intake-and-triage AC-1.3, AC-2.1, AC-2.2; req-task-plan-state
// AC-2.7).
func TestIntakeTitleRetryAfterKeyCollision(t *testing.T) {
	f := newSessionIntakeFixture(t)
	race := &missedIntakeKeyStore{Store: f.store, missed: map[string]bool{}}
	for _, door := range f.intakeDoors(humanIntakeToken(core.WorkspaceRoleOperator)) {
		if !door.keyed {
			continue
		}
		f.server.Store = f.store
		key := "race-" + door.name
		fields := map[string]any{"title": "Keep this title", "plan": intakeTestPlan, "plan_review_seats": 2}
		first, _, refusal := door.file(t, key, fields)
		if refusal != "" {
			t.Fatal(refusal)
		}
		tasks, titles, notified := f.taskCount(t), f.titles.Load(), f.notified.Load()
		f.server.Store = race
		clear(race.missed)
		if again, created, refusal := door.file(t, key, fields); refusal != "" || created || again.ID != first.ID || again.Title != first.Title {
			t.Fatalf("%s: created=%t task=%s refusal=%q", door.name, created, again.ID, refusal)
		}
		for name, changed := range map[string]map[string]any{
			"another title": {"title": "Another title", "plan": intakeTestPlan, "plan_review_seats": 2},
			"another count": {"title": "Keep this title", "plan": intakeTestPlan, "plan_review_seats": 3},
		} {
			clear(race.missed)
			if _, _, refusal := door.file(t, key, changed); !strings.Contains(refusal, "already used by a different task") {
				t.Fatalf("%s %s: refusal=%q", door.name, name, refusal)
			}
		}
		f.requireNoSideEffects(t, door.name+" collisions", tasks, titles, notified)
	}
}
