package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

const auditTailWorkspace = "audit-tail"

func auditTailStore(t *testing.T, tasks ...string) (Backend, *memory, context.Context) {
	t.Helper()
	st := NewVolatileBackend()
	ctx := WithWorkspace(WithActor(t.Context(), SystemActor("startup-check")), auditTailWorkspace)
	for _, id := range tasks {
		if err := st.CreateTask(ctx, core.Task{ID: id, Workspace: auditTailWorkspace, State: core.TaskRunning}); err != nil {
			t.Fatal(err)
		}
	}
	return st, st.(*volatileMemory).memory, ctx
}

// auditTailMove is a task move at the given second after a fixed time.
func auditTailMove(id int64, task string, second int, from, to core.TaskState, command core.TaskCommand) core.Event {
	move := map[string]any{"from": from, "to": to}
	if command != "" {
		move["command"] = command
	}
	return core.Event{ID: id, TaskID: task, Kind: "task.state_changed", At: time.Date(2030, 1, 1, 0, 0, second, 0, time.UTC), Payload: core.JSONPayload(move)}
}

type auditTailSteps []LifecycleAuditStep

func (s auditTailSteps) full() bool { return slices.Contains(s, LifecycleAuditReadMaxID) }

func auditTailStart(t *testing.T, ctx context.Context, st LifecycleHistoryCorrector, want int) auditTailSteps {
	t.Helper()
	var steps auditTailSteps
	written, err := ResumeLifecycleHistoryCorrections(ctx, st, LifecycleAuditOptions{Observe: func(step LifecycleAuditStep, _ int) { steps = append(steps, step) }})
	if err != nil || written != want {
		t.Fatalf("written=%d err=%v steps=%v, want %d corrections", written, err, steps, want)
	}
	return steps
}

func requireAuditTailIdle(t *testing.T, ctx context.Context, st LifecycleHistoryCorrector) {
	t.Helper()
	if steps := auditTailStart(t, ctx, st, 0); len(steps) != 2 {
		t.Fatalf("a start with nothing new took the steps %v", steps)
	}
}

// auditTailCorrections returns the corrected event IDs of the workspace.
func auditTailCorrections(t *testing.T, m *memory) []int64 {
	t.Helper()
	m.mu.RLock()
	defer m.mu.RUnlock()
	var ids []int64
	for _, events := range m.events {
		for _, event := range events {
			if event.Kind == TaskHistoryCorrected {
				key, err := DecodeLifecycleCorrectionKey(event.Payload)
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, key.EventID)
			}
		}
	}
	slices.Sort(ids)
	return ids
}

// auditTailFacts is everything a refused page must leave alone.
func auditTailFacts(m *memory) string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	facts := []any{m.events, m.nextEventID}
	if audit := m.lifecycleAudits[auditTailWorkspace]; audit != nil {
		facts = append(facts, audit.mark, len(audit.states))
		for _, entity := range slices.SortedFunc(maps.Keys(audit.states), func(a, b LifecycleAuditEntity) int {
			return strings.Compare(string(a.Space)+a.ID, string(b.Space)+b.ID)
		}) {
			saved := audit.states[entity]
			facts = append(facts, saved.generation, saved.state)
		}
		var judged []string
		for entity := range audit.judged {
			judged = append(judged, string(entity.Space)+" "+entity.ID)
		}
		slices.Sort(judged)
		facts = append(facts, judged)
	}
	raw, err := json.Marshal(facts)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// auditTailTx runs a page of the volatile store with some of its reads
// replaced, for states that only a database can be in.
type auditTailTx struct {
	*memoryLifecyclePage
	counters func(LifecycleAuditCounters) LifecycleAuditCounters
	visible  func(after, through int64) error
}

func (p auditTailTx) Counters(ctx context.Context) (LifecycleAuditCounters, error) {
	counters, err := p.memoryLifecyclePage.Counters(ctx)
	if p.counters != nil {
		counters = p.counters(counters)
	}
	return counters, err
}

func (p auditTailTx) LockCounters(ctx context.Context) (LifecycleAuditCounters, error) {
	return p.Counters(ctx)
}

func (p auditTailTx) AwaitVisible(_ context.Context, after, through int64) error {
	if p.visible == nil {
		return nil
	}
	return p.visible(after, through)
}

type auditTailCorrector struct {
	m    *memory
	wrap func(*memoryLifecyclePage) LifecycleAuditTx
}

func (c auditTailCorrector) RecordLifecycleHistoryCorrections(ctx context.Context) (int, error) {
	c.m.mu.Lock()
	defer c.m.mu.Unlock()
	audit := c.m.lifecycleAudits[auditTailWorkspace]
	if audit == nil {
		audit = newMemoryLifecycleAudit()
	}
	p := &memoryLifecyclePage{m: c.m, workspace: auditTailWorkspace, audit: audit, stage: c.m.stageLifecycleCorrectionLocked}
	written, err := RunLifecycleAuditPage(ctx, auditTailWorkspace, LifecycleAuditPageFrom(ctx), c.wrap(p))
	if err != nil {
		return 0, err
	}
	p.commitLocked(ctx)
	return written, nil
}

// TestAuditTailDigest: a mark is good only for the rules that wrote it. Each
// part of the rules alone changes the digest, and a mark of other rules leads
// to a full check that finds what those rules had passed.
func TestAuditTailDigest(t *testing.T) {
	base := currentLifecycleAuditRules()
	if base.digest() != lifecycleAuditRulesDigest || currentLifecycleAuditRules().digest() != lifecycleAuditRulesDigest {
		t.Fatal("the digest of unchanged rules is not stable")
	}
	seen := map[string]string{lifecycleAuditRulesDigest: "the current rules"}
	for name, change := range map[string]func(*lifecycleAuditRules){
		"kind":    func(r *lifecycleAuditRules) { r.Kinds = append(slices.Clone(r.Kinds), "work_order.invented") },
		"command": func(r *lifecycleAuditRules) { r.Commands["work_order.updated"] = core.WorkOrderCmdClaim },
		"task transition": func(r *lifecycleAuditRules) {
			r.Tasks[core.TaskMerged] = []core.TransitionAlternative{{Command: "x", To: "queued"}}
		},
		"order transition": func(r *lifecycleAuditRules) {
			r.Orders[core.WorkOrderCompleted] = []core.TransitionAlternative{{Command: "x", To: "queued"}}
		},
		"audit reason":      func(r *lifecycleAuditRules) { r.Sources[0] = auditTailReworded(t, r.Sources[0], "edge is absent") },
		"correction source": func(r *lifecycleAuditRules) { r.Sources[1] = auditTailReworded(t, r.Sources[1], "corrected_event_id") },
		"transition message": func(r *lifecycleAuditRules) {
			r.Sources[2] = auditTailReworded(t, r.Sources[2], "ErrInvalidTransition")
		},
	} {
		rules := currentLifecycleAuditRules()
		rules.Commands, rules.Sources = maps.Clone(rules.Commands), slices.Clone(rules.Sources)
		change(&rules)
		if other, dup := seen[rules.digest()]; dup {
			t.Fatalf("a changed %s has the digest of %s", name, other)
		}
		seen[rules.digest()] = name
	}

	st, m, ctx := auditTailStore(t, "task")
	if err := st.AppendEvent(ctx, auditTailMove(0, "task", 1, core.TaskRunning, core.TaskClaiming, "")); err != nil {
		t.Fatal(err)
	}
	// An older release that accepted the edge left a mark that covers it.
	auditTailRewriteMark(t, m, ctx, st, 1, func(head *lifecycleAuditHead) { head.Rules = "older rules" })
	events := m.events["task"]
	if events[len(events)-1].Kind != TaskHistoryCorrected {
		t.Fatal("the newest event is not the correction")
	}
	m.events["task"] = events[:len(events)-1]
	m.lifecycleAuditSeeds++
	if steps := auditTailStart(t, ctx, st, 1); !steps.full() {
		t.Fatalf("steps=%v, want a full check under the new rules", steps)
	}
	requireAuditTailIdle(t, ctx, st)
}

func auditTailReworded(t *testing.T, source []byte, text string) []byte {
	t.Helper()
	changed := strings.Replace(string(source), text, text+"-reworded", 1)
	if changed == string(source) {
		t.Fatalf("the embedded source does not hold %q", text)
	}
	return []byte(changed)
}

// auditTailRewriteMark checks the history and then stores a changed mark with a
// right checksum.
func auditTailRewriteMark(t *testing.T, m *memory, ctx context.Context, st Backend, want int, change func(*lifecycleAuditHead)) {
	t.Helper()
	auditTailStart(t, ctx, st, want)
	m.mu.Lock()
	defer m.mu.Unlock()
	audit := m.lifecycleAudits[auditTailWorkspace]
	head := decodeLifecycleAuditHead(audit.mark, auditTailWorkspace, lifecycleAuditRulesDigest)
	if head == nil {
		t.Fatal("the stored mark is not readable")
	}
	change(head)
	mark, err := head.mark()
	if err != nil {
		t.Fatal(err)
	}
	audit.mark = mark
}

// TestAuditTailLowID: an event can commit after one with a higher ID. The
// highest ID does not move then, and the count alone shows the event.
func TestAuditTailLowID(t *testing.T) {
	st, m, ctx := auditTailStore(t, "early", "late")
	const base = 1000
	SeedEventsForTest(t, st, ctx, base, []core.Event{auditTailMove(20, "early", 1, core.TaskRunning, core.TaskQueued, "stage.advance")})
	auditTailStart(t, ctx, st, 0)
	requireAuditTailIdle(t, ctx, st)
	late := SeedEventsForTest(t, st, ctx, base, []core.Event{auditTailMove(10, "late", 2, core.TaskRunning, core.TaskClaiming, "")})[0]
	if steps := auditTailStart(t, ctx, st, 1); !steps.full() {
		t.Fatalf("steps=%v, want a full check", steps)
	}
	if got := auditTailCorrections(t, m); !slices.Equal(got, []int64{late.ID}) {
		t.Fatalf("corrected events=%v, want %d", got, late.ID)
	}
	requireAuditTailIdle(t, ctx, st)

	// One low and one high event together: the count of events above the
	// floor is one short, so the low one is not passed over.
	pair := SeedEventsForTest(t, st, ctx, base, []core.Event{
		auditTailMove(11, "late", 3, core.TaskClaiming, core.TaskMerged, ""), auditTailMove(30, "early", 3, core.TaskQueued, core.TaskRunning, "dispatch.start"),
	})
	if steps := auditTailStart(t, ctx, st, 1); !steps.full() {
		t.Fatalf("steps=%v, want a full check", steps)
	}
	if got := auditTailCorrections(t, m); !slices.Equal(got, []int64{late.ID, pair[0].ID}) {
		t.Fatalf("corrected events=%v, want %d and %d", got, late.ID, pair[0].ID)
	}
}

// TestAuditTailHidden: while a counted event cannot be read, a page changes
// nothing. The next start finds the event and corrects it. This is the twin of
// the SingleStore case, where the counter's partition commits first.
func TestAuditTailHidden(t *testing.T) {
	st, m, ctx := auditTailStore(t, "task")
	position, asked := int64(0), []string{}
	hidden := false
	corrector := auditTailCorrector{m: m, wrap: func(p *memoryLifecyclePage) LifecycleAuditTx {
		return auditTailTx{memoryLifecyclePage: p, counters: func(c LifecycleAuditCounters) LifecycleAuditCounters {
			c = c.At(position)
			if hidden {
				c.count, c.highest = c.count+1, c.highest+1
			}
			return c
		}, visible: func(after, through int64) error {
			asked = append(asked, fmt.Sprintf("%d-%d", after, through))
			if hidden {
				return fmt.Errorf("%w: hidden", ErrRetryable)
			}
			return nil
		}}
	}}
	position = 3
	auditTailStart(t, ctx, corrector, 0)
	requireAuditTailIdle(t, ctx, corrector)

	position, hidden = 4, true
	before := auditTailFacts(m)
	var steps auditTailSteps
	written, err := ResumeLifecycleHistoryCorrections(ctx, corrector, LifecycleAuditOptions{Observe: func(step LifecycleAuditStep, _ int) { steps = append(steps, step) }})
	if written != 0 || !errors.Is(err, ErrRetryable) || slices.Contains(steps, LifecycleAuditSaveHead) {
		t.Fatalf("written=%d err=%v steps=%v, want a refusal that saves nothing", written, err, steps)
	}
	if want := append([]string{"0-3"}, slices.Repeat([]string{"3-4"}, lifecycleAuditAttempts)...); !slices.Equal(asked, want) {
		t.Fatalf("waited for the positions %v, want %v", asked, want)
	}
	if auditTailFacts(m) != before {
		t.Fatal("a page that could not see an event changed the mark, the states or the ledger")
	}

	hidden = false
	if err := st.AppendEvent(ctx, auditTailMove(0, "task", 1, core.TaskRunning, core.TaskClaiming, "")); err != nil {
		t.Fatal(err)
	}
	if steps := auditTailStart(t, ctx, corrector, 1); steps.full() {
		t.Fatalf("steps=%v, want only the new event read", steps)
	}
}

// TestAuditTailAtomic: a refused correction takes the page's states, its mark
// and what it judged with it, and the next start writes all of them.
func TestAuditTailAtomic(t *testing.T) {
	st, m, ctx := auditTailStore(t, "first", "second")
	auditTailStart(t, ctx, st, 0)
	for _, id := range []string{"first", "second"} {
		if err := st.AppendEvent(ctx, auditTailMove(0, id, 1, core.TaskRunning, core.TaskClaiming, "")); err != nil {
			t.Fatal(err)
		}
	}
	// The refused page is also the first one that judges this order.
	order := LifecycleAuditEntity{Space: core.WorkOrderLifecycle, ID: "order"}
	if err := st.CreateJob(ctx, core.Job{ID: order.ID, TaskID: "first", Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendEvent(ctx, core.Event{TaskID: "first", JobID: order.ID, Kind: "work_order.created", Payload: core.JSONPayload(map[string]any{"state": core.WorkOrderQueued})}); err != nil {
		t.Fatal(err)
	}
	before, refused, staged := auditTailFacts(m), errors.New("refused"), 0
	page := &LifecycleAuditPage{passes: new(int)}
	written, err := m.recordLifecycleHistoryCorrections(context.WithValue(ctx, lifecycleAuditPageKey{}, page), func(pending PendingLifecycleCorrection) (core.Event, error) {
		if staged++; staged == 2 {
			return core.Event{}, refused
		}
		return m.stageLifecycleCorrectionLocked(pending)
	})
	if staged != 2 || written != 0 || !errors.Is(err, refused) {
		t.Fatalf("staged=%d written=%d err=%v, want the second of two refused", staged, written, err)
	}
	if auditTailFacts(m) != before {
		t.Fatal("a refused page changed the mark, the states or the ledger")
	}

	// A start that ends after its last write and before its commit.
	stopped, stop := context.WithCancel(ctx)
	defer stop()
	saved := 0
	written, err = ResumeLifecycleHistoryCorrections(stopped, st, LifecycleAuditOptions{Observe: func(step LifecycleAuditStep, _ int) {
		if step == LifecycleAuditSaveHead {
			saved++
			stop()
		}
	}})
	if saved != 1 || written != 0 || !errors.Is(err, context.Canceled) || auditTailFacts(m) != before {
		t.Fatalf("saved=%d written=%d err=%v, want an end that changes nothing", saved, written, err)
	}
	auditTailStart(t, ctx, st, 2)
	if got := auditTailCorrections(t, m); len(got) != 2 {
		t.Fatalf("corrected events=%v, want 2", got)
	}
	if !m.lifecycleAudits[auditTailWorkspace].judged[order] {
		t.Fatal("the committed page did not keep what it judged, so the comparisons above prove nothing")
	}
	requireAuditTailIdle(t, ctx, st)
}

// TestAuditTailVisits counts the events that the volatile store really looks at,
// step by step, and not only those a step returns. After a complete check no
// step of an ordinary change looks at an old event, whatever their number. A
// full check looks at each one, so the counter does see old events.
func TestAuditTailVisits(t *testing.T) {
	type visits struct{ old, added int }
	measure := func(t *testing.T, old int, change func(st Backend, ctx context.Context) int, full bool) map[LifecycleAuditStep]visits {
		t.Helper()
		st, m, ctx := auditTailStore(t, "task", "settled")
		if err := st.CreateJob(ctx, core.Job{ID: "old-order", TaskID: "task", Stage: core.StageImplement, State: core.JobPending}); err != nil {
			t.Fatal(err)
		}
		if err := st.AppendEvent(ctx, core.Event{TaskID: "task", JobID: "old-order", Kind: "work_order.created", Payload: core.JSONPayload(map[string]any{"state": core.WorkOrderQueued})}); err != nil {
			t.Fatal(err)
		}
		for i := range old {
			event := auditTailMove(0, "task", i, core.TaskRunning, core.TaskQueued, "stage.advance")
			if i%2 == 1 {
				event = auditTailMove(0, "task", i, core.TaskQueued, core.TaskRunning, "dispatch.start")
			}
			if err := st.AppendEvent(ctx, event); err != nil {
				t.Fatal(err)
			}
		}
		auditTailStart(t, ctx, st, 0)
		requireAuditTailIdle(t, ctx, st)
		audit, known := m.lifecycleAudits[auditTailWorkspace], map[int64]bool{}
		for _, events := range m.events {
			for _, event := range events {
				known[event.ID] = true
			}
		}
		corrections := change(st, ctx)
		if full {
			audit.mark = LifecycleAuditMark{}
		}
		// The observer hears of a step after it ended. What follows the last step
		// is the commit.
		steps, pending := map[LifecycleAuditStep]visits{}, visits{}
		flush := func(step LifecycleAuditStep) {
			total := steps[step]
			steps[step] = visits{total.old + pending.old, total.added + pending.added}
			pending = visits{}
		}
		audit.visit = func(event *core.Event) {
			if known[event.ID] {
				pending.old++
			} else {
				pending.added++
			}
		}
		began := false
		written, err := ResumeLifecycleHistoryCorrections(ctx, st, LifecycleAuditOptions{Observe: func(step LifecycleAuditStep, _ int) {
			began = began || step == LifecycleAuditReadMaxID
			flush(step)
		}})
		flush("commit")
		audit.visit = nil
		if err != nil || written != corrections || began != full {
			t.Fatalf("written=%d err=%v full check=%t, want %d and %t", written, err, began, corrections, full)
		}
		requireAuditTailIdle(t, ctx, st)
		return steps
	}
	appendAll := func(events ...core.Event) func(Backend, context.Context) int {
		return func(st Backend, ctx context.Context) int {
			t.Helper()
			for _, event := range events {
				if err := st.AppendEvent(ctx, event); err != nil {
					t.Fatal(err)
				}
			}
			return 0
		}
	}
	additions := func(st Backend, ctx context.Context) int {
		t.Helper()
		if err := st.CreateTask(ctx, core.Task{ID: "new", Workspace: auditTailWorkspace, State: core.TaskRunning}); err != nil {
			t.Fatal(err)
		}
		if err := st.CreateJob(ctx, core.Job{ID: "new-order", TaskID: "new", Stage: core.StageImplement, State: core.JobPending}); err != nil {
			t.Fatal(err)
		}
		return appendAll(core.Event{TaskID: "new", JobID: "new-order", Kind: "work_order.created", Payload: core.JSONPayload(map[string]any{"state": core.WorkOrderQueued})})(st, ctx)
	}
	for _, c := range []struct {
		name   string
		change func(Backend, context.Context) int
		asks   bool
	}{
		{"new task and order", additions, true},
		{"known task", appendAll(auditTailMove(0, "settled", 1000, core.TaskRunning, core.TaskQueued, "stage.advance")), false},
		{"known order", appendAll(core.Event{TaskID: "task", JobID: "old-order", Kind: "work_order.claimed"}), false},
		{"unaudited event", appendAll(core.Event{TaskID: "settled", Kind: "fixture.unrelated"}), false},
		{"violation", func(st Backend, ctx context.Context) int {
			appendAll(auditTailMove(0, "settled", 1000, core.TaskRunning, core.TaskClaiming, ""))(st, ctx)
			return 1
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			short, long := measure(t, 8, c.change, false), measure(t, 512, c.change, false)
			for step, seen := range long {
				if seen.old != 0 {
					t.Errorf("the step %s looked at %d old events", step, seen.old)
				}
			}
			if !maps.Equal(short, long) || long[LifecycleAuditReadKeys].added == 0 {
				t.Errorf("visits by step after 8 old events=%v and after 512=%v, want the same and the new events seen", short, long)
			}
			if _, asked := long[LifecycleAuditReadPrior]; asked != c.asks {
				t.Errorf("steps=%v, want the question about earlier events=%t", long, c.asks)
			}
			t.Logf("visits by step after 512 old events: %v", long)
		})
	}
	for _, old := range []int{8, 512} {
		if seen := measure(t, old, additions, true); seen[LifecycleAuditReadHistory].old < old {
			t.Errorf("a full check looked at %d old events, want at least %d: the counter misses old events", seen[LifecycleAuditReadHistory].old, old)
		}
	}
}

// TestAuditTailDamage: a mark or a state that cannot be trusted, and a counter
// that is missing or went back, all lead to a full check. The sentinel is a bad
// edge that the damaged mark claims to have covered.
func TestAuditTailDamage(t *testing.T) {
	reseal := func(change func(*lifecycleAuditHead)) func(*testing.T, *memoryLifecycleAudit) {
		return func(t *testing.T, audit *memoryLifecycleAudit) {
			head := decodeLifecycleAuditHead(audit.mark, auditTailWorkspace, lifecycleAuditRulesDigest)
			change(head)
			mark, err := head.mark()
			if err != nil {
				t.Fatal(err)
			}
			audit.mark = mark
		}
	}
	for _, c := range []struct {
		name   string
		damage func(*testing.T, *memoryLifecycleAudit)
		// touched damages a state, which only a new event of its task reads.
		touched bool
	}{
		{"control", func(*testing.T, *memoryLifecycleAudit) {}, false},
		{"missing", func(_ *testing.T, audit *memoryLifecycleAudit) { audit.mark = LifecycleAuditMark{} }, false},
		{"checksum", func(_ *testing.T, audit *memoryLifecycleAudit) {
			audit.mark.Progress = strings.Replace(audit.mark.Progress, `"judged":`, `"judged": `, 1)
		}, false},
		{"malformed", func(_ *testing.T, audit *memoryLifecycleAudit) {
			audit.mark = LifecycleAuditMark{Progress: "{", Checksum: "021fb596db81e6d02bf3d2586ee3981fe519f275c0ac9ca76bbcf2ebb4097d96"}
		}, false},
		{"workspace", reseal(func(head *lifecycleAuditHead) { head.Workspace = "another" }), false},
		{"format", reseal(func(head *lifecycleAuditHead) { head.Format++ }), false},
		{"floor", reseal(func(head *lifecycleAuditHead) { head.Floor = 0 }), false},
		{"count went back", reseal(func(head *lifecycleAuditHead) { head.Counters.count += 5 }), false},
		{"highest ID went back", reseal(func(head *lifecycleAuditHead) { head.Counters.highest += 5; head.Floor += 5 }), false},
		{"counter was missing", reseal(func(head *lifecycleAuditHead) { head.Counters.found = false }), false},
		{"state", func(_ *testing.T, audit *memoryLifecycleAudit) {
			for entity, saved := range audit.states {
				saved.state.State = string(core.TaskClaiming)
				audit.states[entity] = saved
			}
		}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, m, ctx := auditTailStore(t, "task")
			auditTailStart(t, ctx, st, 0)
			// The sentinel stands in the ledger as if the mark covered it.
			sentinel := SeedEventsForTest(t, st, ctx, 0, []core.Event{auditTailMove(1, "task", 1, core.TaskRunning, core.TaskClaiming, "")})[0]
			auditTailCover(t, m)
			if c.touched {
				if err := st.AppendEvent(ctx, auditTailMove(0, "task", 2, core.TaskClaiming, core.TaskQueued, "")); err != nil {
					t.Fatal(err)
				}
				auditTailRaiseMark(t, m)
			}
			m.mu.Lock()
			c.damage(t, m.lifecycleAudits[auditTailWorkspace])
			m.mu.Unlock()
			if c.name == "control" {
				requireAuditTailIdle(t, ctx, st)
				if got := auditTailCorrections(t, m); len(got) != 0 {
					t.Fatalf("corrected events=%v: the sentinel is not covered, so the cases prove nothing", got)
				}
				return
			}
			var steps auditTailSteps
			if _, err := ResumeLifecycleHistoryCorrections(ctx, st, LifecycleAuditOptions{Observe: func(step LifecycleAuditStep, _ int) { steps = append(steps, step) }}); err != nil {
				t.Fatal(err)
			}
			if got := auditTailCorrections(t, m); !steps.full() || !slices.Contains(got, sentinel.ID) {
				t.Fatalf("steps=%v corrected events=%v, want a full check that finds %d", steps, got, sentinel.ID)
			}
			requireAuditTailIdle(t, ctx, st)
		})
	}

	// A counter that the store does not have proves nothing, start after start.
	st, m, ctx := auditTailStore(t, "task")
	missing := auditTailCorrector{m: m, wrap: func(p *memoryLifecyclePage) LifecycleAuditTx {
		return auditTailTx{memoryLifecyclePage: p, counters: func(LifecycleAuditCounters) LifecycleAuditCounters { return LifecycleAuditCounters{} }}
	}}
	auditTailStart(t, ctx, missing, 0)
	if err := st.AppendEvent(ctx, auditTailMove(0, "task", 1, core.TaskRunning, core.TaskClaiming, "")); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{1, 0} {
		if steps := auditTailStart(t, ctx, missing, want); !steps.full() {
			t.Fatalf("steps=%v, want a full check without a counter", steps)
		}
	}
}

// auditTailCover makes the stored mark claim every event that is in the ledger.
func auditTailCover(t *testing.T, m *memory) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	audit := m.lifecycleAudits[auditTailWorkspace]
	head := decodeLifecycleAuditHead(audit.mark, auditTailWorkspace, lifecycleAuditRulesDigest)
	page := &memoryLifecyclePage{m: m, workspace: auditTailWorkspace, audit: audit}
	page.count()
	head.Counters, head.Floor = audit.counters, audit.counters.highest
	mark, err := head.mark()
	if err != nil {
		t.Fatal(err)
	}
	audit.mark, audit.covered = mark, maps.Clone(audit.lengths)
}

// auditTailRaiseMark lowers the floor to the event before the newest one, whose
// ordinary ID lies below the seeded sentinel, so the newest event is the only
// one the mark does not cover.
func auditTailRaiseMark(t *testing.T, m *memory) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	events := m.events["task"]
	newest := &events[len(events)-1]
	newest.ID = events[len(events)-2].ID + 1
	m.lifecycleAuditSeeds++
}

// TestAuditTailBusy: while other servers write, a start neither saves a mark
// that its comparison did not prove nor tries for ever. It keeps the parts it
// committed.
func TestAuditTailBusy(t *testing.T) {
	st, m, ctx := auditTailStore(t, "task")
	auditTailStart(t, ctx, st, 0)
	if err := st.AppendEvent(ctx, auditTailMove(0, "task", 1, core.TaskRunning, core.TaskClaiming, "")); err != nil {
		t.Fatal(err)
	}
	reads := int64(0)
	// The counter moves with every read, as if another server wrote between
	// any two of them.
	busy := auditTailCorrector{m: m, wrap: func(p *memoryLifecyclePage) LifecycleAuditTx {
		return auditTailTx{memoryLifecyclePage: p, counters: func(c LifecycleAuditCounters) LifecycleAuditCounters {
			reads++
			c.count, c.highest = c.count+reads, c.highest+reads
			return c
		}}
	}}
	before := auditTailFacts(m)
	pages := 0
	written, err := ResumeLifecycleHistoryCorrections(ctx, busy, LifecycleAuditOptions{Observe: func(step LifecycleAuditStep, _ int) {
		if step == LifecycleAuditReadHead {
			pages++
		}
	}})
	if written != 0 || !errors.Is(err, ErrRetryable) || pages != lifecycleAuditAttempts || auditTailFacts(m) != before {
		t.Fatalf("written=%d err=%v pages=%d, want %d tries that change nothing", written, err, pages, lifecycleAuditAttempts)
	}

	// The deadline ends the tries too, and the error says so.
	short, stop := context.WithCancel(ctx)
	defer stop()
	pages = 0
	if _, err = ResumeLifecycleHistoryCorrections(short, busy, LifecycleAuditOptions{Observe: func(step LifecycleAuditStep, _ int) {
		if step == LifecycleAuditReadHead {
			if pages++; pages == 2 {
				stop()
			}
		}
	}}); pages != 2 || !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v pages=%d, want an end at the second try", err, pages)
	}

	// Events below the floor keep coming. A start begins two full checks at
	// most, keeps the last one and leaves the rest.
	st, m, ctx = auditTailStore(t, "task", "other")
	rank, passes := int64(900), 0
	SeedEventsForTest(t, st, ctx, 1000, []core.Event{auditTailMove(rank, "other", 1, core.TaskRunning, core.TaskQueued, "stage.advance")})
	low := auditTailLowWriter{Backend: st, after: func() {
		passes++
		rank--
		SeedEventsForTest(t, st, ctx, 1000, []core.Event{{ID: rank, TaskID: "other", Kind: "fixture.low", At: time.Now()}})
	}}
	begun := 0
	written, err = ResumeLifecycleHistoryCorrections(ctx, low, LifecycleAuditOptions{PartEvents: 2, Observe: func(step LifecycleAuditStep, _ int) {
		if step == LifecycleAuditReadMaxID {
			begun++
		}
	}})
	if !errors.Is(err, ErrLifecycleAuditUnfinished) || written != 0 || passes < 2 || begun != 2 {
		t.Fatalf("written=%d err=%v pages=%d full checks=%d, want an unfinished check after two", written, err, passes, begun)
	}
	m.mu.RLock()
	head := decodeLifecycleAuditHead(m.lifecycleAudits[auditTailWorkspace].mark, auditTailWorkspace, lifecycleAuditRulesDigest)
	m.mu.RUnlock()
	if head == nil {
		t.Fatal("the start did not keep its last part")
	}
	auditTailStart(t, ctx, st, 0)
	requireAuditTailIdle(t, ctx, st)
}

// TestAuditTailPrefix: an event that joined the judged part of a stopped full
// check makes the next start judge the history from its beginning, before it
// reads on behind that part.
func TestAuditTailPrefix(t *testing.T) {
	for _, joins := range []bool{false, true} {
		st, m, ctx := auditTailStore(t, "task", "other")
		SeedEventsForTest(t, st, ctx, 1000, []core.Event{
			auditTailMove(10, "task", 1, core.TaskRunning, core.TaskQueued, "stage.advance"), auditTailMove(20, "task", 3, core.TaskQueued, core.TaskRunning, "dispatch.start"),
			auditTailMove(30, "task", 4, core.TaskRunning, core.TaskQueued, "stage.advance"), auditTailMove(40, "task", 5, core.TaskQueued, core.TaskRunning, "dispatch.start"),
		})
		stopped, stop := context.WithCancel(ctx)
		reads := 0
		_, err := ResumeLifecycleHistoryCorrections(stopped, st, LifecycleAuditOptions{PartEvents: 4, Observe: func(step LifecycleAuditStep, _ int) {
			if step == LifecycleAuditReadHistory {
				if reads++; reads == 2 {
					stop()
				}
			}
		}})
		if !errors.Is(err, context.Canceled) || reads != 2 {
			t.Fatalf("err=%v reads=%d, want an end in the second part", err, reads)
		}
		want := auditTailSteps{LifecycleAuditReadHead, LifecycleAuditReadPrefix, LifecycleAuditReadStates}
		corrections := 0
		if joins {
			SeedEventsForTest(t, st, ctx, 1000, []core.Event{auditTailMove(5, "other", 2, core.TaskRunning, core.TaskClaiming, "")})
			want, corrections = auditTailSteps{LifecycleAuditReadHead, LifecycleAuditReadPrefix, LifecycleAuditReadCounters, LifecycleAuditReadMaxID}, 1
		}
		if steps := auditTailStart(t, ctx, st, corrections); !slices.Equal(steps[:len(want)], want) {
			t.Fatalf("an event joined=%t: steps=%v, want them to begin with %v", joins, steps, want)
		}
		if got := auditTailCorrections(t, m); len(got) != corrections {
			t.Fatalf("corrected events=%v, want %d", got, corrections)
		}
		requireAuditTailIdle(t, ctx, st)
	}
}

// TestAuditTailJoined: one commit adds an event to the judged part of a stopped
// full check and a later event of the same task behind it, between the count of
// that part and the ordered read. Judged from the stored state, the later event
// looks wrong. The part writes nothing, and the check starts again and covers
// both events.
func TestAuditTailJoined(t *testing.T) {
	st, m, ctx := auditTailStore(t, "task", "other")
	SeedEventsForTest(t, st, ctx, 1000, []core.Event{
		auditTailMove(10, "other", 10, core.TaskRunning, core.TaskQueued, "stage.advance"), auditTailMove(90, "other", 30, core.TaskQueued, core.TaskRunning, "dispatch.start"),
	})
	pair := []core.Event{auditTailMove(1050, "task", 5, core.TaskRunning, core.TaskQueued, "stage.advance"), auditTailMove(1051, "task", 20, core.TaskQueued, core.TaskRunning, "dispatch.start")}
	var steps auditTailSteps
	var prefixes []int
	written, err := ResumeLifecycleHistoryCorrections(ctx, st, LifecycleAuditOptions{PartEvents: 3, Observe: func(step LifecycleAuditStep, rows int) {
		steps = append(steps, step)
		if step != LifecycleAuditReadPrefix {
			return
		}
		if prefixes = append(prefixes, rows); len(prefixes) == 1 {
			// The page holds the mutex and calls this between its two reads.
			m.events["task"] = append(m.events["task"], pair...)
			m.lifecycleAuditSeeds++
		}
	}})
	if err != nil || written != 0 {
		t.Fatalf("written=%d err=%v steps=%v, want no correction of a valid history", written, err, steps)
	}
	if want := []int{3, 4, 4}; len(prefixes) < 3 || !slices.Equal(prefixes[:3], want) {
		t.Fatalf("counts of the judged part=%v, want %v: before the read, after it, and at the next try", prefixes, want)
	}
	first := slices.Index(steps, LifecycleAuditReadPrefix)
	refused := auditTailSteps{LifecycleAuditReadPrefix, LifecycleAuditReadStates, LifecycleAuditReadRecorded, LifecycleAuditReadHistory, LifecycleAuditReadPrefix, LifecycleAuditReadHead}
	if !slices.Equal(steps[first:first+len(refused)], refused) {
		t.Fatalf("steps=%v, want the part to write nothing and to end with its second count", steps)
	}
	if got := auditTailStoredKeys(t, m); len(got) != 0 || len(auditTailExpected(m)) != 0 {
		t.Fatalf("corrections=%v and the full audit finds %v, want none", got, auditTailExpected(m))
	}
	m.mu.RLock()
	audit := m.lifecycleAudits[auditTailWorkspace]
	head := decodeLifecycleAuditHead(audit.mark, auditTailWorkspace, lifecycleAuditRulesDigest)
	last := audit.states[LifecycleAuditEntity{Space: core.TaskLifecycle, ID: "task"}].state.Last.ID
	m.mu.RUnlock()
	if head == nil || !head.Complete || head.Judged != 6 || last != pair[1].ID {
		t.Fatalf("mark=%+v last event of the task=%d, want all 6 events judged and %d the last", head, last, pair[1].ID)
	}
	requireAuditTailIdle(t, ctx, st)
}

// TestAuditTailLostState: a task or an order whose stored state is gone is not
// taken for a new one, also when the order's earlier events are on another task.
// A new one starts no full check.
func TestAuditTailLostState(t *testing.T) {
	order := func(id int64, task string, second int, kind, payload string) core.Event {
		return core.Event{ID: id, TaskID: task, JobID: "order", Kind: kind, At: time.Date(2030, 1, 1, 0, 0, second, 0, time.UTC), Payload: json.RawMessage(payload)}
	}
	created := order(10, "task", 1, "work_order.created", `{"state":"queued"}`)
	for _, c := range []struct {
		name          string
		before, after core.Event
		lost          LifecycleAuditEntity
		corrections   int
	}{
		{"task", auditTailMove(10, "task", 1, core.TaskQueued, core.TaskRunning, "dispatch.start"), auditTailMove(20, "task", 2, core.TaskQueued, core.TaskRunning, "dispatch.start"),
			LifecycleAuditEntity{Space: core.TaskLifecycle, ID: "task"}, 1},
		{"order", created, order(20, "task", 2, "work_order.claimed", `{}`), LifecycleAuditEntity{Space: core.WorkOrderLifecycle, ID: "order"}, 0},
		{"order on another task", created, order(20, "other", 2, "work_order.created", `{}`), LifecycleAuditEntity{Space: core.WorkOrderLifecycle, ID: "order"}, 1},
	} {
		for _, lose := range []bool{false, true} {
			st, m, ctx := auditTailStore(t, "task", "other")
			if err := st.AppendEvent(ctx, auditTailMove(0, "task", 0, core.TaskRunning, core.TaskQueued, "stage.advance")); err != nil {
				t.Fatal(err)
			}
			SeedEventsForTest(t, st, ctx, 1000, []core.Event{c.before})
			auditTailStart(t, ctx, st, 0)
			if lose {
				m.mu.Lock()
				states := m.lifecycleAudits[auditTailWorkspace].states
				if _, stored := states[c.lost]; !stored {
					t.Fatalf("%s: the check stored no state to lose", c.name)
				}
				delete(states, c.lost)
				m.mu.Unlock()
			}
			SeedEventsForTest(t, st, ctx, 1000, []core.Event{c.after})
			steps := auditTailStart(t, ctx, st, c.corrections)
			if steps.full() != lose || slices.Contains(steps, LifecycleAuditReadPrior) != lose {
				t.Fatalf("%s: state lost=%t: steps=%v", c.name, lose, steps)
			}
			got := map[LifecycleCorrectionKey]bool{}
			for _, key := range auditTailStoredKeys(t, m) {
				got[key] = true
			}
			if want := auditTailExpected(m); !maps.Equal(got, want) {
				t.Fatalf("%s: state lost=%t: corrected %v, the full audit finds %v", c.name, lose, got, want)
			}
			requireAuditTailIdle(t, ctx, st)
		}
	}
}

// auditTailLowWriter lets another writer in after each page.
type auditTailLowWriter struct {
	Backend
	after func()
}

func (w auditTailLowWriter) RecordLifecycleHistoryCorrections(ctx context.Context) (int, error) {
	written, err := w.Backend.RecordLifecycleHistoryCorrections(ctx)
	w.after()
	return written, err
}

// TestAuditTailShare: a part stops reading when it has used three quarters of
// the time that is left, commits what it judged, and the start ends there.
func TestAuditTailShare(t *testing.T) {
	st, m, ctx := auditTailStore(t, "task")
	var events []core.Event
	for i := range 3 * lifecycleAuditClockEvents {
		from, to, command := core.TaskRunning, core.TaskQueued, core.TaskCommand("stage.advance")
		if i%2 == 1 {
			from, to, command = core.TaskQueued, core.TaskRunning, "dispatch.start"
		}
		events = append(events, auditTailMove(int64(i+1), "task", i, from, to, command))
	}
	SeedEventsForTest(t, st, ctx, 0, events)
	now := time.Now()
	for _, c := range []struct {
		name  string
		start time.Time
		want  bool
	}{{"share used", now.Add(-time.Hour), true}, {"share left", now, false}} {
		bounded, cancel := context.WithDeadline(ctx, now.Add(10*time.Minute))
		if got := lifecycleAuditShare(bounded, c.start)(); got != c.want {
			t.Fatalf("%s: expired=%t, want %t", c.name, got, c.want)
		}
		cancel()
	}
	if lifecycleAuditShare(ctx, now.Add(-time.Hour))() {
		t.Fatal("a call without a deadline has a time share")
	}

	// The deadline context below reports a time that is nearly over, so the
	// first look at the clock ends the part.
	late := auditTailDeadline{ctx, time.Now().Add(time.Nanosecond)}
	rows := 0
	written, err := ResumeLifecycleHistoryCorrections(late, st, LifecycleAuditOptions{Observe: func(step LifecycleAuditStep, n int) {
		if step == LifecycleAuditReadHistory {
			rows += n
		}
	}})
	if !errors.Is(err, ErrLifecycleAuditUnfinished) || written != 0 || rows != lifecycleAuditClockEvents+1 {
		t.Fatalf("written=%d err=%v rows=%d, want one part of %d events", written, err, rows, lifecycleAuditClockEvents)
	}
	m.mu.RLock()
	head := decodeLifecycleAuditHead(m.lifecycleAudits[auditTailWorkspace].mark, auditTailWorkspace, lifecycleAuditRulesDigest)
	m.mu.RUnlock()
	if head == nil || head.Complete || head.Judged != lifecycleAuditClockEvents {
		t.Fatalf("mark=%+v, want an unfinished one behind %d events", head, lifecycleAuditClockEvents)
	}
	if steps := auditTailStart(t, ctx, st, 0); steps.full() {
		t.Fatalf("steps=%v, want the next start to go on", steps)
	}
	requireAuditTailIdle(t, ctx, st)
}

// auditTailDeadline reports a deadline and does not end at it.
type auditTailDeadline struct {
	context.Context
	at time.Time
}

func (d auditTailDeadline) Deadline() (time.Time, bool) { return d.at, true }

// TestAuditTailParts: a full check of thousands of events is one part with one
// ordered read. This is the twin of the statement counts on both databases.
func TestAuditTailParts(t *testing.T) {
	reads := map[int]auditTailSteps{}
	for _, count := range []int{8, 4000} {
		st, _, ctx := auditTailStore(t, "task")
		events := make([]core.Event, count)
		for i := range events {
			events[i] = auditTailMove(int64(i+1), "task", i, core.TaskRunning, core.TaskQueued, "stage.advance")
			if i%2 == 1 {
				events[i] = auditTailMove(int64(i+1), "task", i, core.TaskQueued, core.TaskRunning, "dispatch.start")
			}
		}
		SeedEventsForTest(t, st, ctx, 0, events)
		reads[count] = auditTailStart(t, ctx, st, 0)
	}
	if !slices.Equal(reads[8], reads[4000]) || !reads[8].full() {
		t.Fatalf("a full check of 8 events took %v and one of 4000 took %v", reads[8], reads[4000])
	}

	// New events above the limit take the full check, and as many as the limit
	// do not.
	st, _, ctx := auditTailStore(t, "task")
	auditTailStart(t, ctx, st, 0)
	for _, count := range []int{3, 4} {
		for range count {
			if err := st.AppendEvent(ctx, core.Event{TaskID: "task", Kind: "fixture.new"}); err != nil {
				t.Fatal(err)
			}
		}
		var steps auditTailSteps
		if _, err := ResumeLifecycleHistoryCorrections(ctx, st, LifecycleAuditOptions{PartEvents: 3, Observe: func(step LifecycleAuditStep, _ int) { steps = append(steps, step) }}); err != nil {
			t.Fatal(err)
		}
		if steps.full() != (count > 3) {
			t.Fatalf("%d new events with a limit of 3 took the steps %v", count, steps)
		}
	}
}

// TestAuditTailSeeded compares repeated starts with one audit of the whole
// history. The histories mix valid and invalid moves, damaged payloads, equal
// times, orders on two tasks, events that arrive late in ID or in time, and
// starts that stop between parts.
func TestAuditTailSeeded(t *testing.T) {
	for seed := range int64(60) {
		random := rand.New(rand.NewSource(seed))
		tasks := []string{"a", "b", "c"}
		st, m, ctx := auditTailStore(t, tasks...)
		at, rank := 0, int64(1000)
		// A finished start must have corrected every violation of the ledger it
		// saw. A start that stopped can have corrected any of its own, and an
		// event that arrives before the next start can remove one of those.
		required, allowed := map[LifecycleCorrectionKey]bool{}, map[LifecycleCorrectionKey]bool{}
		used := map[int64]bool{}
		for range 12 {
			var events []core.Event
			for range random.Intn(6) {
				at += random.Intn(3)
				second := at
				if random.Intn(8) == 0 {
					second = random.Intn(at + 1)
				}
				id := rank
				rank += 2
				if random.Intn(8) == 0 {
					id = int64(random.Intn(int(rank))) | 1
				}
				if id == 0 || used[id] {
					continue
				}
				used[id] = true
				states := core.TaskStates()
				event := auditTailMove(id, tasks[random.Intn(3)], second, states[random.Intn(len(states))], states[random.Intn(len(states))], "")
				switch random.Intn(5) {
				case 0:
					event.Payload = json.RawMessage(`{"from":7,"to":"queued"}`)
				case 1, 2:
					kinds := LifecycleAuditEventKinds()
					event.Kind, event.JobID = kinds[random.Intn(len(kinds))], []string{"one", "two"}[random.Intn(2)]
					event.Payload = core.JSONPayload(map[string]any{"state": core.WorkOrderStates()[random.Intn(len(core.WorkOrderStates()))]})
				case 3:
					event.Kind = "fixture.unrelated"
				}
				events = append(events, event)
			}
			SeedEventsForTest(t, st, ctx, 1<<41, events)
			maps.Copy(allowed, auditTailExpected(m))
			options := LifecycleAuditOptions{PartEvents: int64(1 + random.Intn(5))}
			if random.Intn(2) == 0 {
				options.PartEvents = 0
			}
			if random.Intn(3) == 0 {
				// This start stops in some part. The next one goes on.
				stopped, stop := context.WithCancel(ctx)
				left := 1 + random.Intn(4)
				partial := LifecycleAuditOptions{PartEvents: options.PartEvents, Observe: func(step LifecycleAuditStep, _ int) {
					if step == LifecycleAuditReadHistory {
						if left--; left == 0 {
							stop()
						}
					}
				}}
				if _, err := ResumeLifecycleHistoryCorrections(stopped, st, partial); err != nil && !errors.Is(err, context.Canceled) {
					t.Fatalf("seed %d: err=%v", seed, err)
				}
				stop()
				// What it committed is part of the ledger the next start sees, and
				// more events can arrive in between.
				if id := rank; len(events) > 0 {
					rank += 2
					used[id] = true
					SeedEventsForTest(t, st, ctx, 1<<41, []core.Event{auditTailMove(id, "a", random.Intn(at+1), core.TaskMerged, core.TaskRunning, "")})
				}
			}
			maps.Copy(required, auditTailExpected(m))
			maps.Copy(allowed, required)
			written, err := ResumeLifecycleHistoryCorrections(ctx, st, options)
			if err != nil {
				t.Fatalf("seed %d: written=%d err=%v", seed, written, err)
			}
			got := map[LifecycleCorrectionKey]bool{}
			for _, key := range auditTailStoredKeys(t, m) {
				if got[key] {
					t.Fatalf("seed %d: event %d has the reason %q twice", seed, key.EventID, key.Reason)
				}
				got[key] = true
			}
			for key := range required {
				if !got[key] {
					t.Fatalf("seed %d: event %d has no correction for %q", seed, key.EventID, key.Reason)
				}
			}
			for key := range got {
				if !allowed[key] {
					t.Fatalf("seed %d: event %d has a correction for %q that no full audit finds", seed, key.EventID, key.Reason)
				}
			}
			requireAuditTailIdle(t, ctx, st)
		}
	}
}

// auditTailExpected is what one audit of the whole ledger finds, computed
// without any part of the resumed check.
func auditTailExpected(m *memory) map[LifecycleCorrectionKey]bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var history []core.Event
	for _, events := range m.events {
		history = append(history, events...)
	}
	want := map[LifecycleCorrectionKey]bool{}
	for _, pending := range PendingLifecycleCorrections(AuditLifecycleHistory(history), nil) {
		want[pending.Correction.Key()] = true
	}
	return want
}

func auditTailStoredKeys(t *testing.T, m *memory) []LifecycleCorrectionKey {
	t.Helper()
	m.mu.RLock()
	defer m.mu.RUnlock()
	var keys []LifecycleCorrectionKey
	for _, events := range m.events {
		for _, event := range events {
			if event.Kind == TaskHistoryCorrected {
				key, err := DecodeLifecycleCorrectionKey(event.Payload)
				if err != nil {
					t.Fatal(err)
				}
				keys = append(keys, key)
			}
		}
	}
	return keys
}
