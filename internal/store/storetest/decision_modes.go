package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const (
	modeAsk     = core.DecisionModeAsk
	modeAuto    = core.DecisionModeAuto
	modeProduct = core.DecisionModeProductOnly
	modeUnset   = core.DecisionMode("")
)

// decisionModeCase holds one workspace with a crate and a member task, and the
// person who sets the modes.
type decisionModeCase struct {
	Fixture
	person                 context.Context
	workspace, crate, task store.DecisionModeTarget
}

func runDecisionModes(t *testing.T, factory Factory) {
	for _, c := range []struct {
		name string
		run  func(*testing.T, decisionModeCase)
	}{
		{"Defaults", runDecisionModeDefaults},
		{"Precedence", runDecisionModePrecedence},
		{"Membership", runDecisionModeMembership},
		{"Refusals", runDecisionModeRefusals},
		{"Isolation", runDecisionModeIsolation},
		{"Events", runDecisionModeEvents},
		{"ConcurrentWrites", runDecisionModeConcurrentWrites},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := factory.fresh(t, nil)
			c.run(t, newDecisionModeCase(t, x, x.Context, x.Workspace))
		})
	}
}

func newDecisionModeCase(t *testing.T, x Fixture, ctx context.Context, workspace string) decisionModeCase {
	t.Helper()
	x.Context, x.Workspace = ctx, workspace
	w := decisionModeCase{Fixture: x, person: store.WithActor(ctx, store.Actor{ID: "user:usr-mode", Role: core.ActorHuman})}
	w.workspace = store.DecisionModeTarget{Scope: store.DecisionModeWorkspace, ID: workspace}
	w.crate = w.newCrate(t)
	w.task = w.newTask(t)
	w.join(t, w.task, w.crate)
	return w
}

func (w decisionModeCase) newCrate(t *testing.T) store.DecisionModeTarget {
	t.Helper()
	crate, err := w.Backend.CreateCrate(w.person, store.CrateInput{Name: "Modes " + core.NewTaskID()})
	requireOK(t, err)
	return store.DecisionModeTarget{Scope: store.DecisionModeCrate, ID: crate.ID}
}

func (w decisionModeCase) newTask(t *testing.T) store.DecisionModeTarget {
	t.Helper()
	id := core.NewTaskID()
	task := core.Task{ID: id, Workspace: w.Workspace, Title: "Modes", Repo: "app", BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskQueued}
	requireOK(t, w.Backend.CreateTask(w.person, task))
	return store.DecisionModeTarget{Scope: store.DecisionModeTask, ID: task.ID}
}

func (w decisionModeCase) join(t *testing.T, task, crate store.DecisionModeTarget) {
	t.Helper()
	_, err := w.Backend.SetTaskCrate(w.person, task.ID, crate.ID, nil)
	requireOK(t, err)
}

// set writes one level and requires the answer to equal the read after it.
func (w decisionModeCase) set(t *testing.T, target store.DecisionModeTarget, mode core.DecisionMode) {
	t.Helper()
	saved, err := w.Backend.SetDecisionMode(w.person, target, mode)
	if err != nil {
		t.Fatalf("set %s to %q: %v", target.Scope, mode, err)
	}
	read, err := w.Backend.GetDecisionMode(w.Context, target)
	requireOK(t, err)
	if !reflect.DeepEqual(saved, read) {
		t.Fatalf("set %s to %q answered %+v, and the next read gave %+v", target.Scope, mode, saved, read)
	}
}

func (w decisionModeCase) expect(t *testing.T, step string, target store.DecisionModeTarget, own, effective core.DecisionMode, source store.DecisionModeSource) {
	t.Helper()
	got, err := w.Backend.GetDecisionMode(w.Context, target)
	if err != nil {
		t.Fatalf("%s: read %s: %v", step, target.Scope, err)
	}
	local := modeUnset
	if got.Mode != nil {
		local = *got.Mode
	}
	if local != own || got.EffectiveMode != effective || got.Source != source {
		t.Fatalf("%s: %s = own %q, effective %q from %q, want own %q, effective %q from %q", step, target.Scope, local, got.EffectiveMode, got.Source, own, effective, source)
	}
}

func (w decisionModeCase) events(t *testing.T) []core.Event {
	t.Helper()
	events, err := w.WorkspaceEvents(w.Context, store.DecisionModeChangedEvent)
	requireOK(t, err)
	history, err := w.Backend.ListEvents(w.Context, w.task.ID)
	requireOK(t, err)
	for _, event := range history {
		if event.Kind == store.DecisionModeChangedEvent {
			events = append(events, event)
		}
	}
	return events
}

// A workspace that nobody set up is Ask at every level.
func runDecisionModeDefaults(t *testing.T, w decisionModeCase) {
	for _, target := range []store.DecisionModeTarget{w.workspace, w.crate, w.task, w.newTask(t)} {
		w.expect(t, "nothing set", target, modeUnset, modeAsk, "default")
	}
	modes, err := w.Backend.TaskDecisionModes(w.Context, w.task.ID)
	if err != nil || modes != (core.DecisionModes{}) {
		t.Fatalf("task levels = %+v, %v, want none", modes, err)
	}
}

func runDecisionModePrecedence(t *testing.T, w decisionModeCase) {
	all := []core.DecisionMode{modeAsk, modeAuto, modeProduct}
	for _, mode := range all {
		w.set(t, w.workspace, mode)
		w.expect(t, "workspace only", w.workspace, mode, mode, "workspace")
		w.expect(t, "workspace only", w.crate, modeUnset, mode, "workspace")
		w.expect(t, "workspace only", w.task, modeUnset, mode, "workspace")
	}
	for _, mode := range all {
		w.set(t, w.crate, mode)
		w.expect(t, "crate over workspace", w.crate, mode, mode, "crate")
		w.expect(t, "crate over workspace", w.task, modeUnset, mode, "crate")
	}
	for _, mode := range all {
		w.set(t, w.task, mode)
		w.expect(t, "task over crate", w.task, mode, mode, "task")
	}
	// An explicit Ask holds against a parent that allows more.
	w.set(t, w.task, modeAsk)
	w.expect(t, "explicit Ask", w.task, modeAsk, modeAsk, "task")
	modes, err := w.Backend.TaskDecisionModes(w.Context, w.task.ID)
	if want := (core.DecisionModes{Task: modeAsk, Crate: modeProduct, Workspace: modeProduct}); err != nil || modes != want {
		t.Fatalf("task levels = %+v, %v, want %+v", modes, err, want)
	}
	w.expect(t, "a task's mode stays its own", w.crate, modeProduct, modeProduct, "crate")
	w.set(t, w.crate, modeAuto)
	w.set(t, w.task, modeUnset)
	w.expect(t, "task cleared", w.task, modeUnset, modeAuto, "crate")
	w.set(t, w.crate, modeUnset)
	w.expect(t, "crate cleared", w.task, modeUnset, modeProduct, "workspace")
	w.set(t, w.workspace, modeAsk)
	w.expect(t, "workspace back to Ask", w.task, modeUnset, modeAsk, "workspace")
}

// A task takes the mode of the crate it is in now. A closed crate still counts.
func runDecisionModeMembership(t *testing.T, w decisionModeCase) {
	other, task := w.newCrate(t), w.newTask(t)
	w.set(t, w.workspace, modeProduct)
	w.set(t, w.crate, modeAuto)
	w.set(t, other, modeAsk)
	w.expect(t, "no crate", task, modeUnset, modeProduct, "workspace")
	w.join(t, task, w.crate)
	w.expect(t, "joined", task, modeUnset, modeAuto, "crate")
	w.join(t, task, other)
	w.expect(t, "moved", task, modeUnset, modeAsk, "crate")
	closed := store.CrateClosed
	_, err := w.Backend.UpdateCrate(w.person, other.ID, store.CratePatch{State: &closed})
	requireOK(t, err)
	w.expect(t, "crate closed", task, modeUnset, modeAsk, "crate")
	_, err = w.Backend.ClearTaskCrate(w.person, task.ID)
	requireOK(t, err)
	w.expect(t, "left", task, modeUnset, modeProduct, "workspace")
}

func runDecisionModeRefusals(t *testing.T, w decisionModeCase) {
	missing := func(scope store.DecisionModeScope) store.DecisionModeTarget {
		return store.DecisionModeTarget{Scope: scope, ID: "missing"}
	}
	w.set(t, w.workspace, modeAuto)
	before := len(w.events(t))
	for name, c := range map[string]struct {
		ctx    context.Context
		target store.DecisionModeTarget
		mode   core.DecisionMode
		want   error
	}{
		"unknown mode":            {w.person, w.task, "free", store.ErrDecisionModeInvalid},
		"other letter case":       {w.person, w.task, "Auto", store.ErrDecisionModeInvalid},
		"command line spelling":   {w.person, w.task, "product-only", store.ErrDecisionModeInvalid},
		"workspace without mode":  {w.person, w.workspace, modeUnset, store.ErrDecisionModeInvalid},
		"unknown level":           {w.person, store.DecisionModeTarget{Scope: "requirement", ID: "req"}, modeAuto, store.ErrDecisionModeInvalid},
		"missing workspace":       {w.person, missing(store.DecisionModeWorkspace), modeAuto, store.ErrNotFound},
		"missing crate":           {w.person, missing(store.DecisionModeCrate), modeAuto, store.ErrNotFound},
		"missing task":            {w.person, missing(store.DecisionModeTask), modeAuto, store.ErrNotFound},
		"clear of a missing task": {w.person, missing(store.DecisionModeTask), modeUnset, store.ErrNotFound},
		"crate ID as a task":      {w.person, store.DecisionModeTarget{Scope: store.DecisionModeTask, ID: w.crate.ID}, modeAuto, store.ErrNotFound},
		"Companion":               {store.WithActor(w.Context, store.Actor{ID: "companion:one", Role: core.ActorCompanion, CompanionID: "one", OwnerUserID: "usr-mode"}), w.task, modeAuto, store.ErrDecisionModeActor},
		"system":                  {store.WithActor(w.Context, store.SystemActor()), w.task, modeAuto, store.ErrDecisionModeActor},
		"retired worker":          {store.WithActor(w.Context, store.Actor{ID: "worker:one", Role: core.ActorRunner}), w.task, modeAuto, store.ErrRetiredWorkerActor},
	} {
		if _, err := w.Backend.SetDecisionMode(c.ctx, c.target, c.mode); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	for _, scope := range []store.DecisionModeScope{store.DecisionModeWorkspace, store.DecisionModeCrate, store.DecisionModeTask} {
		if _, err := w.Backend.GetDecisionMode(w.Context, missing(scope)); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("read of a missing %s: %v, want not found", scope, err)
		}
	}
	if _, err := w.Backend.TaskDecisionModes(w.Context, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("levels of a missing task: %v, want not found", err)
	}
	if after := len(w.events(t)); after != before {
		t.Errorf("refused writes recorded %d events", after-before)
	}
	w.expect(t, "after refusals", w.workspace, modeAuto, modeAuto, "workspace")
	w.expect(t, "after refusals", w.task, modeUnset, modeAuto, "workspace")
}

func runDecisionModeIsolation(t *testing.T, w decisionModeCase) {
	workspace := w.Workspace + "-other"
	ctx := store.WithWorkspace(w.Context, workspace)
	_, err := w.Backend.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: w.Config.Repos})
	requireOK(t, err)
	other := newDecisionModeCase(t, w.Fixture, ctx, workspace)
	for _, target := range []store.DecisionModeTarget{w.workspace, w.crate, w.task} {
		w.set(t, target, modeAuto)
		if _, err := w.Backend.SetDecisionMode(other.person, target, modeProduct); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("write of another workspace's %s: %v, want not found", target.Scope, err)
		}
		if _, err := w.Backend.GetDecisionMode(ctx, target); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("read of another workspace's %s: %v, want not found", target.Scope, err)
		}
	}
	for _, target := range []store.DecisionModeTarget{other.workspace, other.crate, other.task} {
		other.expect(t, "the other workspace", target, modeUnset, modeAsk, "default")
	}
	w.expect(t, "the first workspace", w.task, modeAuto, modeAuto, "task")
}

// Each real change records one event with its person. A repeat records none, and
// no write touches the task itself.
func runDecisionModeEvents(t *testing.T, w decisionModeCase) {
	task, err := w.Backend.GetTask(w.Context, w.task.ID)
	requireOK(t, err)
	for _, target := range []store.DecisionModeTarget{w.workspace, w.crate, w.task} {
		kind, taskID := changes.Workspace, ""
		if target.Scope == store.DecisionModeTask {
			kind, taskID = changes.Task, target.ID
		}
		notices := w.Backend.Changes().Subscribe(w.Workspace, kind)
		settle(notices)
		start := len(w.events(t))
		w.set(t, target, modeAuto)
		select {
		case <-notices.C():
		case <-time.After(3 * time.Second):
			t.Errorf("a change of the %s raised no notice", target.Scope)
		}
		notices.Close()
		w.set(t, target, modeAuto)
		w.set(t, target, modeProduct)
		want := []map[string]any{{"from": nil, "to": "auto"}, {"from": "auto", "to": "product_only"}}
		if target.Scope != store.DecisionModeWorkspace {
			w.set(t, target, modeUnset)
			w.set(t, target, modeUnset)
			want = append(want, map[string]any{"from": "product_only", "to": nil})
		}
		var got []core.Event
		for _, event := range w.events(t) {
			if strings.Contains(string(event.Payload), target.ID) && event.TaskID == taskID {
				got = append(got, event)
			}
		}
		if len(got) != len(want) || len(w.events(t)) != start+len(want) {
			t.Fatalf("%s recorded %d events, want %d", target.Scope, len(got), len(want))
		}
		for i, event := range got {
			var payload map[string]any
			requireOK(t, json.Unmarshal(event.Payload, &payload))
			want[i]["scope"], want[i]["id"] = string(target.Scope), target.ID
			if !reflect.DeepEqual(payload, want[i]) || event.ActorID != "user:usr-mode" || event.ActorRole != core.ActorHuman {
				t.Errorf("%s event %d = %v by %s (%s), want %v by the person", target.Scope, i, payload, event.ActorID, event.ActorRole, want[i])
			}
		}
	}
	after, err := w.Backend.GetTask(w.Context, w.task.ID)
	requireOK(t, err)
	if after.State != task.State || after.MergeApproval != task.MergeApproval || after.PlanState != task.PlanState || after.NextStage != task.NextStage {
		t.Errorf("a mode change altered the task: %+v, was %+v", after, task)
	}
}

// Writers of one unset level queue on its row. The events form one chain that
// starts unset and ends at the stored value, so no writer missed another.
func runDecisionModeConcurrentWrites(t *testing.T, w decisionModeCase) {
	for _, target := range []store.DecisionModeTarget{w.workspace, w.crate, w.task} {
		modes := []core.DecisionMode{modeAsk, modeAuto, modeProduct, modeAsk, modeAuto, modeProduct}
		errs := make([]error, len(modes))
		var wg sync.WaitGroup
		for i, mode := range modes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 20 {
					if _, errs[i] = w.Backend.SetDecisionMode(w.person, target, mode); !errors.Is(errs[i], store.ErrRetryable) {
						return
					}
				}
			}()
		}
		wg.Wait()
		requireOK(t, errors.Join(errs...))
		next := map[string]string{}
		count := 0
		for _, event := range w.events(t) {
			var payload struct{ ID, From, To string }
			requireOK(t, json.Unmarshal(event.Payload, &payload))
			if payload.ID != target.ID {
				continue
			}
			count++
			// A chain leaves each value as often as it reaches it, except at
			// its two ends.
			next[payload.From] += "-"
			next[payload.To] += "+"
		}
		stored, err := w.Backend.GetDecisionMode(w.Context, target)
		requireOK(t, err)
		if count == 0 || stored.Mode == nil {
			t.Fatalf("%s: %d events, stored %+v", target.Scope, count, stored)
		}
		for value, moves := range next {
			balance := strings.Count(moves, "+") - strings.Count(moves, "-")
			want := 0
			if value == "" {
				want = -1
			} else if value == string(*stored.Mode) {
				want = 1
			}
			if balance != want {
				t.Errorf("%s: events reach %q %d times more than they leave it, want %d", target.Scope, value, balance, want)
			}
		}
	}
}
