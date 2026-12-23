package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/inprocess"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

type issueTitleSecrets struct {
	values []string
	err    error
}

func (s issueTitleSecrets) ListGitHubAppKeysForRedaction(context.Context) ([]string, error) {
	return s.values, s.err
}

func issueTitleDispatcher(t *testing.T, secrets issueTitleSecrets) (*Dispatcher, store.Store, context.Context, *int) {
	t.Helper()
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(context.Background(), store.SystemActor("dispatcher")), "demo")
	d := New(st, &config.Config{Workspace: "demo"}, nil)
	d.DisableMemoryQueueForTest()
	d.RedactionSecrets = secrets
	moved := 0
	d.MarkIssueDispatched = func(context.Context, string, int, string) error {
		moved++
		return nil
	}
	return d, st, ctx, &moved
}

var issueTitleRepo = config.Repo{Name: "api", GitHub: "acme/api", Base: "main"}

const issueTitleStoredKey = "fixture-stored-github-app-key-value"

// TestTakeInReadyIssueRedactsTitleAndRecordsCounts covers the intake body, with
// a stored secret only the source knows, and shows the raw form would fail
// (req-security-boundaries REQ-3, AC-3.1).
func TestTakeInReadyIssueRedactsTitleAndRecordsCounts(t *testing.T) {
	d, st, ctx, moved := issueTitleDispatcher(t, issueTitleSecrets{values: []string{issueTitleStoredKey}})
	body := "Body keeps " + issueTitleStoredKey
	if err := d.TakeInReadyIssue(ctx, ctx, "demo", issueTitleRepo, github.Issue{Number: 7, Title: "Fix " + issueTitleStoredKey, Body: body}); err != nil {
		t.Fatal(err)
	}
	tasks, err := st.ListTasksFiltered(ctx, store.TaskFilter{Query: "github:acme/api#7"})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("tasks = %d err = %v", len(tasks), err)
	}
	task := tasks[0]
	if strings.Contains(task.Title, issueTitleStoredKey) || !strings.Contains(task.Title, "[REDACTED:exact]") {
		t.Fatal("the stored title was not redacted")
	}
	// The body is read through the single-task detail read: list reads state
	// no body (component-web-task-surfaces invariant 15).
	detail, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Body != body {
		t.Fatal("the body did not stay as submitted")
	}
	if *moved != 1 {
		t.Fatalf("label moves = %d", *moved)
	}
	// Issue intake alone records the issue as the source, byte for byte
	// (req-intake-and-triage REQ-4).
	if detail.Source != "github:acme/api#7" {
		t.Fatalf("source = %q, want %q", detail.Source, "github:acme/api#7")
	}
	// The recorded source makes a repeated intake skip the issue once the task
	// left claiming: no second dispatch and no second task.
	if detail.State == core.TaskClaiming {
		t.Fatal("intake left the task claiming")
	}
	if err := d.TakeInReadyIssue(ctx, ctx, "demo", issueTitleRepo, github.Issue{Number: 7, Title: "Fix " + issueTitleStoredKey, Body: body}); err != nil {
		t.Fatal(err)
	}
	if *moved != 1 {
		t.Fatalf("dispatch calls after a repeated intake = %d, want 1", *moved)
	}
	all, err := st.ListTasks(ctx)
	if err != nil || len(all) != 1 || all[0].ID != task.ID {
		t.Fatalf("tasks after a repeated intake = %d err = %v, want the first task", len(all), err)
	}
	events, err := st.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range events {
		if strings.Contains(string(event.Payload), issueTitleStoredKey) {
			t.Fatalf("event %s holds the secret", event.Kind)
		}
		if event.Kind != "task.created" {
			continue
		}
		found = true
		var created store.TaskCreatedEvent
		if err := json.Unmarshal(event.Payload, &created); err != nil {
			t.Fatal(err)
		}
		if created.Redactions == nil || *created.Redactions != (core.RedactionStats{Exact: 1}) {
			t.Fatalf("task.created redactions = %+v", created.Redactions)
		}
	}
	if !found {
		t.Fatal("no task.created event")
	}
	// Control: a clean title stays as written and records no count.
	if err := d.TakeInReadyIssue(ctx, ctx, "demo", issueTitleRepo, github.Issue{Number: 8, Title: "Plain issue", Body: "Plain"}); err != nil {
		t.Fatal(err)
	}
	clean, err := st.ListTasksFiltered(ctx, store.TaskFilter{Query: "github:acme/api#8"})
	if err != nil || len(clean) != 1 || clean[0].Title != "Plain issue" {
		t.Fatalf("clean issue: tasks = %d err = %v", len(clean), err)
	}
	events, err = st.ListEvents(ctx, clean[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Kind == "task.created" && strings.Contains(string(event.Payload), "redactions") {
			t.Fatal("a clean title recorded a count")
		}
	}
}

// triageIntakeTitleAgent counts title model calls and answers each with title.
type triageIntakeTitleAgent struct {
	title string
	calls int
}

func (a *triageIntakeTitleAgent) Run(context.Context, string, inprocess.Input) (inprocess.Result, error) {
	a.calls++
	return inprocess.Result{Output: a.title}, nil
}

// TestTakeInReadyIssueOutsideExplicitTitleLimits proves that issue intake
// records a title that common intake refuses, with the issue's own source,
// body and level, and asks no model for a title (req-intake-and-triage REQ-1,
// REQ-4).
func TestTakeInReadyIssueOutsideExplicitTitleLimits(t *testing.T) {
	d, st, ctx, moved := issueTitleDispatcher(t, issueTitleSecrets{values: []string{issueTitleStoredKey}})
	agent := &triageIntakeTitleAgent{title: "Generated title"}
	d.Agent = agent
	d.Cfg.Routing.Triage = config.TriageRoute{Model: "gpt"}
	first, second := "Rotate "+issueTitleStoredKey+" "+strings.Repeat("a", 120), strings.Repeat("b", 120)+" end"
	title, body := first+"\n"+second, "  \tKeep\r\nthis spacing.  \n\n"
	// Common intake refuses the line break, and the length without it.
	for _, refused := range []struct{ title, reason string }{{title, "one line"}, {first + " " + second, "at most 200 bytes"}} {
		if _, err := core.NormalizeTaskTitle(refused.title); err == nil || !strings.Contains(err.Error(), refused.reason) {
			t.Fatalf("explicit title error=%v, want a refusal that states %q", err, refused.reason)
		}
	}
	if err := d.TakeInReadyIssue(ctx, ctx, "demo", issueTitleRepo, github.Issue{Number: 11, Title: title, Body: body}); err != nil {
		t.Fatalf("intake of an issue outside the explicit title limits: %v", err)
	}
	tasks, err := st.ListTasks(ctx)
	if err != nil || len(tasks) != 1 || *moved != 1 {
		t.Fatalf("tasks=%d label moves=%d err=%v, want one of each", len(tasks), *moved, err)
	}
	task, err := st.GetTask(ctx, tasks[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if want := "github:acme/api#11"; task.Source != want {
		t.Errorf("source=%q, want %q", task.Source, want)
	}
	if task.Level != core.L2 {
		t.Errorf("level=%q, want %q", task.Level, core.L2)
	}
	if task.Body != body {
		t.Errorf("body=%q, want %q as the issue states it", task.Body, body)
	}
	if want := strings.Replace(title, issueTitleStoredKey, "[REDACTED:exact]", 1); task.Title != want {
		t.Errorf("title=%q, want only the stored key replaced: %q", task.Title, want)
	}
	if agent.calls != 0 {
		t.Errorf("title model calls during intake=%d, want 0", agent.calls)
	}
	// Control: the same dispatcher and counter see a title generation.
	before := agent.calls
	generated, err := d.GenerateTaskTitle(ctx, task)
	if err != nil || generated != agent.title || agent.calls != before+1 {
		t.Fatalf("generated title=%q model calls=%d err=%v, want %q from one more call", generated, agent.calls, err, agent.title)
	}
}

// A failed secret read stores nothing and moves no label, so the issue stays
// ready and the next poll or delivery takes it in (DEC-8).
func TestTakeInReadyIssueFailedSecretReadCreatesNoTask(t *testing.T) {
	errRead := errors.New("secrets unavailable")
	d, st, ctx, moved := issueTitleDispatcher(t, issueTitleSecrets{err: errRead})
	issue := github.Issue{Number: 9, Title: "Fix " + issueTitleStoredKey, Body: "Body", URL: "https://example.test/issues/9"}
	err := d.TakeInReadyIssue(ctx, ctx, "demo", issueTitleRepo, issue)
	if !errors.Is(err, errRead) {
		t.Fatalf("intake err = %v", err)
	}
	if strings.Contains(err.Error(), issueTitleStoredKey) {
		t.Fatal("the refusal echoes the issue title")
	}
	tasks, err := st.ListTasksFiltered(ctx, store.TaskFilter{Query: "github:acme/api#9"})
	if err != nil || len(tasks) != 0 {
		t.Fatalf("tasks = %d err = %v", len(tasks), err)
	}
	if *moved != 0 {
		t.Fatalf("label moves = %d", *moved)
	}
	d.RedactionSecrets = issueTitleSecrets{values: []string{issueTitleStoredKey}}
	if err := d.TakeInReadyIssue(ctx, ctx, "demo", issueTitleRepo, issue); err != nil {
		t.Fatal(err)
	}
	if tasks, err = st.ListTasksFiltered(ctx, store.TaskFilter{Query: "github:acme/api#9"}); err != nil || len(tasks) != 1 {
		t.Fatalf("the retry created %d task(s): %v", len(tasks), err)
	}
}

// The store's own secret source reaches intake without separate wiring, so a
// constructed dispatcher can't silently lose stored-key matching.
func TestNewTakesRedactionSecretsFromStore(t *testing.T) {
	st := store.NewVolatileBackend()
	t.Cleanup(st.Close)
	if d := New(st, &config.Config{Workspace: "demo"}, nil); d.RedactionSecrets == nil {
		t.Fatal("the dispatcher has no secret source")
	}
}
