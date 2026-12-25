package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// The start-up check of lifecycle history keeps a mark for each workspace, so
// a restart reads only the events that the last check did not cover.
//
// The mark holds the workspace's event counters as they were when the covered
// events were counted, and a floor: every counted event has an ID at or below
// it. Neither an event's ID nor its time follows commit order, so the mark
// never proves by itself that an ID below the floor was judged. A later start
// therefore compares the growth of the counter with the number of events it
// finds above the floor. When the two are equal, nothing arrived below the
// floor. In every other case the check reads the whole history again, which is
// always correct and only slower.
//
// Two rows of facts are kept: the mark, and the last state and last event of
// each task and work order. An event that sorts before the last judged event of
// its task or order also leads to the whole history.

// lifecycleAuditFormat names the layout of the stored mark and states.
const lifecycleAuditFormat = 1

// lifecycleAuditPartEvents bounds the audited events one transaction of a full
// check judges before it commits. Each further part repeats the ordered read of
// the history, and SingleStore sorts the workspace for each one, so parts must
// be few. The largest known server held just under a million events of all kinds
// when this limit was set, and its history is one part. The limit only bounds
// how much an interrupted check repeats and how many rows one transaction
// writes. The time share below usually ends a part first.
const lifecycleAuditPartEvents = 1_000_000

// lifecycleAuditDeltaEvents bounds the new events a start judges on their own.
// They commit as a whole, so they have to fit into the start's time limit with a
// wide margin. After more of them the full check is safer, because it can stop
// and go on.
const lifecycleAuditDeltaEvents = 250_000

// lifecycleAuditClockEvents is how many events a part judges between two looks
// at the clock.
const lifecycleAuditClockEvents = 256

// lifecycleAuditAttempts bounds the consecutive tries that committed nothing
// because a counter moved or an event was not visible yet.
const lifecycleAuditAttempts = 8

// lifecycleAuditPasses bounds the full checks one start begins. A second one is
// useful after a damaged mark or an event below the floor. More would repeat
// the whole read for as long as another server writes.
const lifecycleAuditPasses = 2

const (
	lifecycleAuditFirstDelay = 5 * time.Millisecond
	lifecycleAuditMaxDelay   = 250 * time.Millisecond
)

// ErrLifecycleAuditUnfinished reports a start-up check that kept its last
// committed part and leaves the rest to the next start.
var ErrLifecycleAuditUnfinished = errors.New("the check of old task history is not finished and continues at the next start")

var errLifecycleAuditJoined = fmt.Errorf("an event joined the checked part of old task history: %w", ErrRetryable)

var errLifecycleAuditMoved = fmt.Errorf("new events arrived while old task history was checked: %w", ErrRetryable)

// LifecycleAuditStep names one read or write of a page for its observer.
type LifecycleAuditStep string

const (
	LifecycleAuditReadHead     LifecycleAuditStep = "head"
	LifecycleAuditReadCounters LifecycleAuditStep = "counters"
	LifecycleAuditReadVisible  LifecycleAuditStep = "visible"
	LifecycleAuditReadMaxID    LifecycleAuditStep = "max-id"
	LifecycleAuditReadKeys     LifecycleAuditStep = "keys"
	LifecycleAuditReadPrefix   LifecycleAuditStep = "prefix"
	LifecycleAuditReadRecorded LifecycleAuditStep = "recorded"
	LifecycleAuditReadStates   LifecycleAuditStep = "states"
	LifecycleAuditReadPrior    LifecycleAuditStep = "prior"
	LifecycleAuditReadHistory  LifecycleAuditStep = "history"
	LifecycleAuditAppend       LifecycleAuditStep = "append"
	LifecycleAuditSaveStates   LifecycleAuditStep = "save-states"
	LifecycleAuditLockCounters LifecycleAuditStep = "lock"
	LifecycleAuditSaveHead     LifecycleAuditStep = "save-head"
)

// LifecycleAuditOptions are the limits of one start-up check. The zero value is
// what the daemon uses.
type LifecycleAuditOptions struct {
	// PartEvents replaces both limits on events when it is positive.
	PartEvents int64
	// Observe receives each step that finished, with the rows it read or wrote.
	Observe func(step LifecycleAuditStep, rows int)
}

// LifecycleAuditPage is one transaction of a start-up check. A store that finds
// one in its context resumes from the mark; a call without one judges the whole
// history in one transaction and leaves the mark alone.
type LifecycleAuditPage struct {
	options LifecycleAuditOptions
	// passes counts the full checks that this start began, committed or not.
	passes *int
	// more asks for another page of the same start, and outOfTime ends it.
	more, outOfTime bool
}

type lifecycleAuditPageKey struct{}

// LifecycleAuditPageFrom returns the page the context carries, or nil.
func LifecycleAuditPageFrom(ctx context.Context) *LifecycleAuditPage {
	page, _ := ctx.Value(lifecycleAuditPageKey{}).(*LifecycleAuditPage)
	return page
}

func (p *LifecycleAuditPage) observe(step LifecycleAuditStep, rows int) {
	if p.options.Observe != nil {
		p.options.Observe(step, rows)
	}
}

func (p *LifecycleAuditPage) limit(events int64) int64 {
	if p.options.PartEvents > 0 {
		return p.options.PartEvents
	}
	return events
}

// LifecycleHistoryCorrector is the store method the start-up check calls.
type LifecycleHistoryCorrector interface {
	RecordLifecycleHistoryCorrections(context.Context) (int, error)
}

// ResumeLifecycleHistoryCorrections checks the bound workspace's history from
// its mark. It returns the corrections that it committed, also with an error:
// every page before the failed one stays. The context's deadline covers all
// pages together. A page that cannot commit because other servers write is
// tried a bounded number of times, so a busy workspace never holds the start.
func ResumeLifecycleHistoryCorrections(ctx context.Context, st LifecycleHistoryCorrector, options LifecycleAuditOptions) (int, error) {
	written, attempts, passes, delay := 0, 0, 0, lifecycleAuditFirstDelay
	for {
		page := &LifecycleAuditPage{options: options, passes: &passes}
		appended, err := st.RecordLifecycleHistoryCorrections(context.WithValue(ctx, lifecycleAuditPageKey{}, page))
		if err == nil {
			written += appended
			switch {
			case page.outOfTime:
				return written, ErrLifecycleAuditUnfinished
			case !page.more:
				return written, nil
			}
			attempts, delay = 0, lifecycleAuditFirstDelay
			continue
		}
		if attempts++; !errors.Is(err, ErrRetryable) || attempts >= lifecycleAuditAttempts {
			return written, err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return written, fmt.Errorf("%w: %w", ctx.Err(), err)
		case <-timer.C:
		}
		delay = min(2*delay, lifecycleAuditMaxDelay)
	}
}

// LifecycleAuditCounters are a workspace's committed event counters. The zero
// value is a workspace without them. A store only builds the value: the highest
// ID is no bound for any other read, because a lower one can commit later.
type LifecycleAuditCounters struct {
	found          bool
	count, highest int64
	// position counts the commits that wrote a task event on a store that keeps
	// one, and positioned says that this store does.
	position   int64
	positioned bool
}

// CountedLifecycleEvents returns the counters of a workspace with count events
// and the highest event ID among them.
func CountedLifecycleEvents(count, highest int64) LifecycleAuditCounters {
	return LifecycleAuditCounters{found: true, count: count, highest: highest}
}

// At returns the counters with the workspace's task-event position.
func (c LifecycleAuditCounters) At(position int64) LifecycleAuditCounters {
	c.position, c.positioned = position, true
	return c
}

type lifecycleAuditCounterText struct {
	Found      bool  `json:"found"`
	Count      int64 `json:"count"`
	Highest    int64 `json:"highest"`
	Position   int64 `json:"position"`
	Positioned bool  `json:"positioned"`
}

func (c LifecycleAuditCounters) MarshalJSON() ([]byte, error) {
	return json.Marshal(lifecycleAuditCounterText{c.found, c.count, c.highest, c.position, c.positioned})
}

func (c *LifecycleAuditCounters) UnmarshalJSON(raw []byte) error {
	var text lifecycleAuditCounterText
	err := json.Unmarshal(raw, &text)
	*c = LifecycleAuditCounters{text.Found, text.Count, text.Highest, text.Position, text.Positioned}
	return err
}

// LifecycleAuditCursor is the place of an event in the order of the audit.
type LifecycleAuditCursor struct {
	At time.Time `json:"at"`
	ID int64     `json:"id"`
}

func (c LifecycleAuditCursor) before(other LifecycleAuditCursor) bool {
	if c.At.Equal(other.At) {
		return c.ID < other.ID
	}
	return c.At.Before(other.At)
}

// LifecycleAuditEntity names one task or one work order. An order is its job
// ID, because a corrupt history can hold one order's events on two tasks.
type LifecycleAuditEntity struct {
	Space core.LifecycleSpace
	ID    string
}

// LifecycleAuditState is what the audit knows about an entity after its last
// judged event. State is empty while no event has set one.
type LifecycleAuditState struct {
	Entity   LifecycleAuditEntity
	State    string
	Last     LifecycleAuditCursor
	Checksum string
}

func (s LifecycleAuditState) sum(workspace, generation string) string {
	return lifecycleAuditSum([]any{workspace, generation, s.Entity.Space, s.Entity.ID, s.State, s.Last.At.UTC(), s.Last.ID})
}

// LifecycleAuditKey is an event without its payload.
type LifecycleAuditKey struct {
	ID                  int64
	TaskID, JobID, Kind string
}

// LifecycleAuditMark is the stored progress of one workspace.
type LifecycleAuditMark struct{ Progress, Checksum string }

// LifecycleAuditRange selects the events a page folds: IDs above After and at
// most Through, and, when Cursor is set, only events that sort behind it.
type LifecycleAuditRange struct {
	After, Through int64
	Cursor         LifecycleAuditCursor
	// Corrections adds the stored corrections of the range to the events.
	Corrections bool
}

// LifecycleAuditTx is one page's transaction. The store has locked the
// workspace's corrections before it runs the page, and it commits only when
// the page returns no error.
type LifecycleAuditTx interface {
	Mark(context.Context) (LifecycleAuditMark, error)
	Counters(context.Context) (LifecycleAuditCounters, error)
	// AwaitVisible returns once this transaction can read every task event
	// that the positions above after and up to through counted.
	AwaitVisible(ctx context.Context, after, through int64) error
	// AwaitCommits returns once every commit that has shown one of its events
	// to this transaction shows all of them. after is a position whose events
	// are known to be visible.
	AwaitCommits(ctx context.Context, after int64) error
	MaxEventID(context.Context) (int64, error)
	// Keys passes every event of the range, of any kind and with or without a
	// task.
	Keys(ctx context.Context, after, through int64, each func(LifecycleAuditKey)) error
	// CountHistory counts the audited events up to the cursor whose ID is at
	// most through.
	CountHistory(ctx context.Context, through int64, cursor LifecycleAuditCursor) (int64, error)
	Recorded(context.Context) (map[LifecycleCorrectionKey]bool, error)
	// States returns the stored rows of a generation: those of the entities, or
	// every one when all is true.
	States(ctx context.Context, generation string, entities []LifecycleAuditEntity, all bool) ([]LifecycleAuditState, error)
	// CountPrior counts the audited events of these entities of one space whose
	// ID is at most through. It reads no payload, and it may stop at the first
	// batch of entities that has one.
	CountPrior(ctx context.Context, through int64, space core.LifecycleSpace, ids []string) (int64, error)
	// History passes the range's audited events by ascending (at, id) from one
	// read, until each returns false.
	History(ctx context.Context, events LifecycleAuditRange, each func(core.Event) (bool, error)) error
	// Append stores one correction and returns its event ID, or zero when the
	// correction is already stored.
	Append(context.Context, PendingLifecycleCorrection) (int64, error)
	SaveStates(ctx context.Context, generation string, states []LifecycleAuditState) error
	// LockCounters reads the counters under the locks that an ordinary commit
	// takes last. The page calls it after every other write but the mark, so
	// it never waits for a task row while it holds one of them.
	LockCounters(context.Context) (LifecycleAuditCounters, error)
	SaveMark(context.Context, LifecycleAuditMark) error
}

// lifecycleAuditHead is the content of a stored mark.
type lifecycleAuditHead struct {
	Workspace  string `json:"workspace"`
	Format     int    `json:"format"`
	Rules      string `json:"rules"`
	Generation string `json:"generation"`
	// Complete says that every event the counters below counted was judged.
	// Otherwise a full check stopped behind Cursor after Judged events, and
	// stored Entities states.
	Complete bool                 `json:"complete"`
	Cursor   LifecycleAuditCursor `json:"cursor"`
	Judged   int64                `json:"judged"`
	Entities int64                `json:"entities"`
	// Counters are the counters of the covered events. Floor is at least the ID
	// of each of them.
	Counters LifecycleAuditCounters `json:"counters"`
	Floor    int64                  `json:"floor"`
	// MaxCorrected is the greatest event ID that a known correction names.
	MaxCorrected int64 `json:"max_corrected"`
}

func lifecycleAuditSum(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		// Times outside the years JSON can hold are the only failure, and no
		// checksum matches an empty one.
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (h lifecycleAuditHead) mark() (LifecycleAuditMark, error) {
	raw, err := json.Marshal(h)
	if err != nil {
		return LifecycleAuditMark{}, fmt.Errorf("lifecycle history mark: %w", err)
	}
	sum := sha256.Sum256(raw)
	return LifecycleAuditMark{Progress: string(raw), Checksum: hex.EncodeToString(sum[:])}, nil
}

// decodeLifecycleAuditHead returns nil for a mark that cannot be trusted: a
// missing or damaged one, one of another workspace, or one that other rules
// wrote. The full check then starts from nothing.
func decodeLifecycleAuditHead(mark LifecycleAuditMark, workspace, rules string) *lifecycleAuditHead {
	sum := sha256.Sum256([]byte(mark.Progress))
	if mark.Checksum != hex.EncodeToString(sum[:]) {
		return nil
	}
	var head lifecycleAuditHead
	if json.Unmarshal([]byte(mark.Progress), &head) != nil {
		return nil
	}
	if head.Workspace != workspace || head.Format != lifecycleAuditFormat || head.Rules != rules || head.Generation == "" {
		return nil
	}
	if head.Floor < head.Counters.highest || head.Counters.count < 0 || head.Judged < 0 {
		return nil
	}
	return &head
}

//go:embed lifecycle_audit.go
var lifecycleAuditSource []byte

//go:embed lifecycle_corrections.go
var lifecycleCorrectionsSource []byte

// lifecycleAuditRules is everything that decides which violations a history
// has and how a correction words them.
type lifecycleAuditRules struct {
	Kinds    []string
	Commands map[string]core.WorkOrderCommand
	Tasks    map[core.TaskState][]core.TransitionAlternative
	Orders   map[core.WorkOrderState][]core.TransitionAlternative
	Sources  [][]byte
}

func currentLifecycleAuditRules() lifecycleAuditRules {
	rules := lifecycleAuditRules{
		Kinds: LifecycleAuditEventKinds(), Commands: workOrderEventCommands,
		Tasks: map[core.TaskState][]core.TransitionAlternative{}, Orders: map[core.WorkOrderState][]core.TransitionAlternative{},
		Sources: [][]byte{lifecycleAuditSource, lifecycleCorrectionsSource, core.LifecycleSource()},
	}
	for _, state := range core.TaskStates() {
		rules.Tasks[state] = core.TaskTransitionAlternatives(state)
	}
	for _, state := range core.WorkOrderStates() {
		rules.Orders[state] = core.WorkOrderTransitionAlternatives(state)
	}
	return rules
}

// digest is the same for equal rules: JSON writes map keys in order.
func (r lifecycleAuditRules) digest() string { return lifecycleAuditSum(r) }

var lifecycleAuditRulesDigest = currentLifecycleAuditRules().digest()

func newLifecycleAuditGeneration() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("lifecycle history generation: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

// lifecycleAuditEntityOf returns the entity whose state the audit reads and
// writes for an event, and false for an event it does not fold.
func lifecycleAuditEntityOf(taskID, jobID, kind string) (LifecycleAuditEntity, bool) {
	if kind == "task.created" || kind == "task.state_changed" {
		return LifecycleAuditEntity{Space: core.TaskLifecycle, ID: taskID}, true
	}
	_, audited := workOrderEventCommands[kind]
	return LifecycleAuditEntity{Space: core.WorkOrderLifecycle, ID: jobID}, audited && jobID != ""
}

// LifecycleAuditSpaceKinds returns, sorted, the audited kinds that belong to the
// entities of one space.
func LifecycleAuditSpaceKinds(space core.LifecycleSpace) []string {
	return slices.DeleteFunc(LifecycleAuditEventKinds(), func(kind string) bool {
		entity, _ := lifecycleAuditEntityOf("", "", kind)
		return entity.Space != space
	})
}

// lifecycleAuditFolder is the audit fold with the last event of each entity.
type lifecycleAuditFolder struct {
	fold *LifecycleAuditFold
	last map[LifecycleAuditEntity]LifecycleAuditCursor
	// touched holds the entities that this page judged an event of.
	touched map[LifecycleAuditEntity]bool
	cursor  LifecycleAuditCursor
}

func newLifecycleAuditFolder(states []LifecycleAuditState) *lifecycleAuditFolder {
	f := &lifecycleAuditFolder{fold: NewLifecycleAuditFold(), last: map[LifecycleAuditEntity]LifecycleAuditCursor{}, touched: map[LifecycleAuditEntity]bool{}}
	for _, state := range states {
		f.last[state.Entity] = state.Last
		if state.State == "" {
			continue
		}
		if state.Entity.Space == core.TaskLifecycle {
			f.fold.taskStates[state.Entity.ID] = core.TaskState(state.State)
		} else {
			f.fold.workOrderStates[state.Entity.ID] = core.WorkOrderState(state.State)
		}
	}
	return f
}

// observe folds one event. It returns false for an event that sorts before the
// last judged event of its entity: the state it should be judged against is
// gone, and a later event was judged without it.
func (f *lifecycleAuditFolder) observe(event core.Event) bool {
	at := LifecycleAuditCursor{At: event.At, ID: event.ID}
	f.cursor = at
	entity, folded := lifecycleAuditEntityOf(event.TaskID, event.JobID, event.Kind)
	if !folded {
		return true
	}
	if last, seen := f.last[entity]; seen && !last.before(at) {
		return false
	}
	f.last[entity], f.touched[entity] = at, true
	f.fold.Observe(event)
	return true
}

func (f *lifecycleAuditFolder) states(workspace, generation string) []LifecycleAuditState {
	states := make([]LifecycleAuditState, 0, len(f.touched))
	for entity := range f.touched {
		state := LifecycleAuditState{Entity: entity, Last: f.last[entity]}
		if entity.Space == core.TaskLifecycle {
			state.State = string(f.fold.taskStates[entity.ID])
		} else {
			state.State = string(f.fold.workOrderStates[entity.ID])
		}
		state.Checksum = state.sum(workspace, generation)
		states = append(states, state)
	}
	return states
}

// lifecycleAuditRun is one page.
type lifecycleAuditRun struct {
	tx        LifecycleAuditTx
	page      *LifecycleAuditPage
	workspace string
}

// RunLifecycleAuditPage runs one page in the store's transaction and returns
// how many corrections it appended.
func RunLifecycleAuditPage(ctx context.Context, workspace string, page *LifecycleAuditPage, tx LifecycleAuditTx) (int, error) {
	r := &lifecycleAuditRun{tx: tx, page: page, workspace: workspace}
	mark, err := tx.Mark(ctx)
	if err != nil {
		return 0, err
	}
	page.observe(LifecycleAuditReadHead, 1)
	head := decodeLifecycleAuditHead(mark, workspace, lifecycleAuditRulesDigest)
	if head == nil || !head.Complete {
		return r.full(ctx, head)
	}
	now, err := r.counters(ctx)
	if err != nil {
		return 0, err
	}
	// A missing counter never proves that nothing changed.
	if now.found && head.Counters == now {
		return 0, nil
	}
	written, judged, err := r.delta(ctx, *head, now)
	if err != nil || judged {
		return written, err
	}
	return r.full(ctx, nil)
}

func (r *lifecycleAuditRun) counters(ctx context.Context) (LifecycleAuditCounters, error) {
	counters, err := r.tx.Counters(ctx)
	if err == nil {
		r.page.observe(LifecycleAuditReadCounters, 1)
	}
	return counters, err
}

// unmoved requires the counters to be what they were, and asks for another try
// when they are not.
func (r *lifecycleAuditRun) unmoved(ctx context.Context, before LifecycleAuditCounters) error {
	now, err := r.counters(ctx)
	if err == nil && now != before {
		err = errLifecycleAuditMoved
	}
	return err
}

func (r *lifecycleAuditRun) visible(ctx context.Context, after, through int64) error {
	if through <= after {
		return nil
	}
	if err := r.tx.AwaitVisible(ctx, after, through); err != nil {
		return err
	}
	r.page.observe(LifecycleAuditReadVisible, int(through-after))
	return nil
}

// states reads stored states and returns false when one of them cannot be
// trusted.
func (r *lifecycleAuditRun) states(ctx context.Context, generation string, entities []LifecycleAuditEntity, all bool) ([]LifecycleAuditState, bool, error) {
	states, err := r.tx.States(ctx, generation, entities, all)
	if err != nil {
		return nil, false, err
	}
	r.page.observe(LifecycleAuditReadStates, len(states))
	for _, state := range states {
		if state.Checksum == "" || state.Checksum != state.sum(r.workspace, generation) {
			return nil, false, nil
		}
	}
	return states, true, nil
}

// newEntities reports whether every entity without a stored state is new to the
// audit. An entity with a judged event always has a state, so one with an
// audited event at or below the floor has lost it. Folding on would judge its
// next event against no state and hide that from every later start.
func (r *lifecycleAuditRun) newEntities(ctx context.Context, floor int64, wanted map[LifecycleAuditEntity]bool, states []LifecycleAuditState) (bool, error) {
	stored := map[LifecycleAuditEntity]bool{}
	for _, state := range states {
		stored[state.Entity] = true
	}
	missing := map[core.LifecycleSpace][]string{}
	for entity := range wanted {
		if !stored[entity] {
			missing[entity.Space] = append(missing[entity.Space], entity.ID)
		}
	}
	for _, space := range []core.LifecycleSpace{core.TaskLifecycle, core.WorkOrderLifecycle} {
		if len(missing[space]) == 0 {
			continue
		}
		prior, err := r.tx.CountPrior(ctx, floor, space, missing[space])
		if err != nil {
			return false, err
		}
		r.page.observe(LifecycleAuditReadPrior, int(prior))
		if prior > 0 {
			return false, nil
		}
	}
	return true, nil
}

// delta judges the events the mark does not cover. It returns false, with
// nothing written, when it cannot prove which events those are.
func (r *lifecycleAuditRun) delta(ctx context.Context, head lifecycleAuditHead, now LifecycleAuditCounters) (int, bool, error) {
	before := head.Counters
	growth := now.count - before.count
	if !before.found || !now.found || now.positioned != before.positioned || growth <= 0 || now.highest < before.highest || now.position < before.position {
		// The full check follows, unless the counters were read while they
		// changed.
		return 0, false, r.unmoved(ctx, now)
	}
	if growth > r.page.limit(lifecycleAuditDeltaEvents) {
		return 0, false, nil
	}
	if err := r.visible(ctx, before.position, now.position); err != nil {
		return 0, false, err
	}
	var found, audited int64
	entities := map[LifecycleAuditEntity]bool{}
	if now.highest > head.Floor {
		kinds := LifecycleAuditEventKinds()
		if err := r.tx.Keys(ctx, head.Floor, now.highest, func(key LifecycleAuditKey) {
			found++
			if key.TaskID != "" && slices.Contains(kinds, key.Kind) {
				audited++
			}
			if entity, folded := lifecycleAuditEntityOf(key.TaskID, key.JobID, key.Kind); folded {
				entities[entity] = true
			}
		}); err != nil {
			return 0, false, err
		}
		r.page.observe(LifecycleAuditReadKeys, int(found))
	}
	if found != growth {
		// An event below the floor, or one not counted yet. Only unmoved
		// counters tell the first from the second.
		return 0, false, r.unmoved(ctx, now)
	}
	wanted := make([]LifecycleAuditEntity, 0, len(entities))
	for entity := range entities {
		wanted = append(wanted, entity)
	}
	var states []LifecycleAuditState
	if len(wanted) > 0 {
		var trusted bool
		var err error
		if states, trusted, err = r.states(ctx, head.Generation, wanted, false); err != nil || !trusted {
			return 0, false, err
		}
		if trusted, err = r.newEntities(ctx, head.Floor, entities, states); err != nil || !trusted {
			return 0, false, err
		}
	}
	folder := newLifecycleAuditFolder(states)
	recorded := map[LifecycleCorrectionKey]bool{}
	named := head.MaxCorrected
	var judged int64
	ordered := true
	if err := r.history(ctx, LifecycleAuditRange{After: head.Floor, Through: now.highest, Corrections: true}, func(event core.Event) (bool, error) {
		if event.Kind == TaskHistoryCorrected {
			key, err := DecodeLifecycleCorrectionKey(event.Payload)
			recorded[key], named = true, max(named, key.EventID)
			return true, err
		}
		judged++
		ordered = folder.observe(event)
		return ordered, nil
	}); err != nil {
		return 0, false, err
	}
	if !ordered {
		return 0, false, nil
	}
	if judged != audited {
		return 0, false, errLifecycleAuditMoved
	}
	// A correction follows the event it names, so the corrections of new events
	// are new themselves. An older one can still name an ID above the floor
	// when a damaged ledger holds it, and then every stored key counts. The
	// bound here is the one of the earlier corrections, because this read already
	// holds the keys of the new ones.
	for _, violation := range folder.fold.Violations() {
		if violation.EventID <= head.MaxCorrected {
			stored, err := r.recorded(ctx)
			if err != nil {
				return 0, false, err
			}
			recorded = stored
			break
		}
	}
	head.Counters = now
	head.Floor = max(head.Floor, now.highest)
	head.MaxCorrected = named
	// An event that was visible before its counter could have taken the place of
	// one below the floor in the comparison above, so the counters must not have
	// moved.
	written, _, err := r.publish(ctx, head, folder, recorded, true)
	return written, true, err
}

func (r *lifecycleAuditRun) recorded(ctx context.Context) (map[LifecycleCorrectionKey]bool, error) {
	recorded, err := r.tx.Recorded(ctx)
	if err == nil {
		r.page.observe(LifecycleAuditReadRecorded, len(recorded))
	}
	return recorded, err
}

func (r *lifecycleAuditRun) history(ctx context.Context, events LifecycleAuditRange, each func(core.Event) (bool, error)) error {
	rows := 0
	err := r.tx.History(ctx, events, func(event core.Event) (bool, error) {
		rows++
		return each(event)
	})
	if err == nil {
		r.page.observe(LifecycleAuditReadHistory, rows)
	}
	return err
}

// full reads the history in one ordered read and judges it from the start, or
// from where head's check stopped. It fixes the counters and the floor before
// it reads. Every event those counters counted is visible by then and has an ID
// at or below the floor, so the check covers all of them. An event that commits
// later with an ID below the floor makes the counter grow by more than the next
// start finds above the floor, and an event above the floor is left to that
// next comparison. The check therefore needs no lock on the counters and
// commits its parts also while other servers write.
//
// A part that goes on behind an earlier one needs one more proof. Its states
// come from the earlier part, so an event that joins that part must not go
// unnoticed while a later event of the same task is read. The part counts the
// earlier events before its read, to save a useless one, and again after it.
func (r *lifecycleAuditRun) full(ctx context.Context, head *lifecycleAuditHead) (int, error) {
	started := time.Now()
	var states []LifecycleAuditState
	resumed := false
	if head != nil && !head.Complete {
		// The history is append-only. When the judged part still holds as many
		// events, no event joined it and its states are still right.
		count, err := r.tx.CountHistory(ctx, head.Floor, head.Cursor)
		if err != nil {
			return 0, err
		}
		r.page.observe(LifecycleAuditReadPrefix, int(count))
		if resumed = count == head.Judged; resumed {
			if states, resumed, err = r.states(ctx, head.Generation, nil, true); err != nil {
				return 0, err
			}
			resumed = resumed && int64(len(states)) == head.Entities
		}
	}
	if !resumed {
		if *r.page.passes >= lifecycleAuditPasses {
			return 0, ErrLifecycleAuditUnfinished
		}
		var err error
		if head, err = r.begin(ctx); err != nil {
			return 0, err
		}
		*r.page.passes++
		states = nil
	}
	recorded, err := r.recorded(ctx)
	if err != nil {
		return 0, err
	}
	for key := range recorded {
		head.MaxCorrected = max(head.MaxCorrected, key.EventID)
	}
	folder := newLifecycleAuditFolder(states)
	limit, expired := r.page.limit(lifecycleAuditPartEvents), lifecycleAuditShare(ctx, started)
	var judged int64
	stopped, late, ordered := false, false, true
	events := LifecycleAuditRange{Through: head.Floor}
	if resumed {
		events.Cursor = head.Cursor
	}
	if err = r.history(ctx, events, func(event core.Event) (bool, error) {
		if judged%lifecycleAuditClockEvents == 0 && judged > 0 {
			late = expired()
		}
		if stopped = late || judged >= limit; stopped {
			return false, nil
		}
		judged++
		ordered = folder.observe(event)
		return ordered, nil
	}); err != nil {
		return 0, err
	}
	if !ordered {
		return 0, errors.New("the ordered read of the lifecycle history returned its events out of order")
	}
	if resumed {
		if err = r.unjoined(ctx, *head); err != nil {
			return 0, err
		}
	}
	if judged > 0 {
		head.Cursor = folder.cursor
	}
	head.Judged += judged
	head.Entities = int64(len(folder.last))
	head.Complete = !stopped
	written, unmoved, err := r.publish(ctx, *head, folder, recorded, false)
	if err != nil {
		return 0, err
	}
	r.page.outOfTime = late
	r.page.more = stopped || !unmoved
	return written, nil
}

// unjoined requires that the ordered read which just ended saw no event that
// depends on one the earlier parts did not judge. The later event was visible to
// that read, so the one it follows is visible to this count. A joined event
// refuses the page before it writes anything, and the next try starts the check
// again. An event that joins after this count was not needed by the read, and
// the next start finds it.
func (r *lifecycleAuditRun) unjoined(ctx context.Context, head lifecycleAuditHead) error {
	if err := r.tx.AwaitCommits(ctx, head.Counters.position); err != nil {
		return err
	}
	count, err := r.tx.CountHistory(ctx, head.Floor, head.Cursor)
	if err != nil {
		return err
	}
	r.page.observe(LifecycleAuditReadPrefix, int(count))
	if count != head.Judged {
		return errLifecycleAuditJoined
	}
	return nil
}

// begin fixes the counters and the floor of a new full check.
func (r *lifecycleAuditRun) begin(ctx context.Context) (*lifecycleAuditHead, error) {
	counters, err := r.counters(ctx)
	if err != nil {
		return nil, err
	}
	if err = r.visible(ctx, 0, counters.position); err != nil {
		return nil, err
	}
	// The ledger can hold a higher ID than the counter, because an import that
	// did not go through the counter left it. Above the floor such an event
	// could later stand in for a missing one.
	highest, err := r.tx.MaxEventID(ctx)
	if err != nil {
		return nil, err
	}
	r.page.observe(LifecycleAuditReadMaxID, 1)
	if err = r.unmoved(ctx, counters); err != nil {
		return nil, err
	}
	generation, err := newLifecycleAuditGeneration()
	if err != nil {
		return nil, err
	}
	return &lifecycleAuditHead{Workspace: r.workspace, Format: lifecycleAuditFormat, Rules: lifecycleAuditRulesDigest, Generation: generation,
		Counters: counters, Floor: max(counters.highest, highest)}, nil
}

// lifecycleAuditShare returns whether a part has used its share of the time
// that was left when it started. Three quarters read the history: the longest
// check measured in production fits, and the last quarter is left for the
// writes and the commit.
func lifecycleAuditShare(ctx context.Context, started time.Time) func() bool {
	deadline, bounded := ctx.Deadline()
	if !bounded {
		return func() bool { return false }
	}
	cutoff := started.Add(deadline.Sub(started) * 3 / 4)
	return func() bool { return !time.Now().Before(cutoff) }
}

// publish appends the missing corrections, saves the judged states and writes
// the mark last. It reports whether the counters still are what head holds. If
// they are, the page's own events are the only addition and the mark covers
// them. If not, an own event above the floor stays for the next comparison, and
// one below the floor is counted here because no later range can hold it. With
// exact, moved counters refuse the page instead.
func (r *lifecycleAuditRun) publish(ctx context.Context, head lifecycleAuditHead, folder *lifecycleAuditFolder, recorded map[LifecycleCorrectionKey]bool, exact bool) (int, bool, error) {
	violations := folder.fold.Violations()
	for _, violation := range violations {
		head.MaxCorrected = max(head.MaxCorrected, violation.EventID)
	}
	var ids []int64
	for _, pending := range PendingLifecycleCorrections(violations, recorded) {
		id, err := r.tx.Append(ctx, pending)
		if err != nil {
			return 0, false, err
		}
		if id != 0 {
			ids = append(ids, id)
		}
	}
	if len(ids) > 0 {
		r.page.observe(LifecycleAuditAppend, len(ids))
	}
	if states := folder.states(r.workspace, head.Generation); len(states) > 0 {
		if err := r.tx.SaveStates(ctx, head.Generation, states); err != nil {
			return 0, false, err
		}
		r.page.observe(LifecycleAuditSaveStates, len(states))
	}
	now, err := r.tx.LockCounters(ctx)
	if err != nil {
		return 0, false, err
	}
	r.page.observe(LifecycleAuditLockCounters, 1)
	unmoved := now == head.Counters
	if exact && !unmoved {
		return 0, false, errLifecycleAuditMoved
	}
	for _, id := range ids {
		if unmoved {
			head.Floor = max(head.Floor, id)
			head.Counters.highest = max(head.Counters.highest, id)
		}
		if id <= head.Floor {
			head.Counters.count++
		}
	}
	if unmoved && len(ids) > 0 && head.Counters.positioned {
		head.Counters.position++
	}
	mark, err := head.mark()
	if err != nil {
		return 0, false, err
	}
	if err = r.tx.SaveMark(ctx, mark); err != nil {
		return 0, false, err
	}
	r.page.observe(LifecycleAuditSaveHead, 1)
	return len(ids), unmoved, nil
}

// memoryLifecycleAudit is one workspace's mark in the volatile store, with what
// it needs to count events without reading old ones.
type memoryLifecycleAudit struct {
	mark   LifecycleAuditMark
	states map[LifecycleAuditEntity]memoryLifecycleState
	// The counters below hold for the ledger at signal. lengths is how many
	// events of each task they counted.
	counters LifecycleAuditCounters
	signal   [2]int64
	lengths  map[string]int
	// covered is lengths as they were when a mark covered every event, and
	// empty after any other mark. A task's events only ever join the end of its
	// list, so every later event is behind that length.
	covered map[string]int
	// judged holds every task and order that a committed page judged an event
	// of. It is kept apart from states, so a state that is gone is still missed,
	// and no old event has to be read to find that out. The ledger only grows,
	// so an entry stays right under every later mark.
	judged map[LifecycleAuditEntity]bool
	// visit, when a test sets it, receives each event that a page looks at.
	visit func(*core.Event)
}

func newMemoryLifecycleAudit() *memoryLifecycleAudit {
	return &memoryLifecycleAudit{states: map[LifecycleAuditEntity]memoryLifecycleState{}, lengths: map[string]int{}, covered: map[string]int{}, judged: map[LifecycleAuditEntity]bool{}}
}

func (a *memoryLifecycleAudit) visited(event *core.Event) {
	if a.visit != nil {
		a.visit(event)
	}
}

type memoryLifecycleState struct {
	generation string
	state      LifecycleAuditState
}

// memoryLifecyclePage stages a page's writes, so a page that fails changes
// nothing.
type memoryLifecyclePage struct {
	m         *memory
	workspace string
	audit     *memoryLifecycleAudit
	stage     func(PendingLifecycleCorrection) (core.Event, error)
	events    []core.Event
	saved     []memoryLifecycleState
	mark      *LifecycleAuditMark
}

func (m *memory) runLifecycleAuditPageLocked(ctx context.Context, workspace string, page *LifecycleAuditPage, stage func(PendingLifecycleCorrection) (core.Event, error)) (int, error) {
	audit := m.lifecycleAudits[workspace]
	if audit == nil {
		audit = newMemoryLifecycleAudit()
	}
	p := &memoryLifecyclePage{m: m, workspace: workspace, audit: audit, stage: stage}
	written, err := RunLifecycleAuditPage(ctx, workspace, page, p)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return 0, err
	}
	p.commitLocked(ctx)
	return written, nil
}

func (p *memoryLifecyclePage) commitLocked(ctx context.Context) {
	if p.mark == nil {
		return
	}
	if p.m.lifecycleAudits == nil {
		p.m.lifecycleAudits = map[string]*memoryLifecycleAudit{}
	}
	p.m.lifecycleAudits[p.workspace] = p.audit
	for _, event := range p.events {
		p.m.appendEventLocked(ctx, event)
	}
	for _, saved := range p.saved {
		p.audit.states[saved.state.Entity] = saved
		p.audit.judged[saved.state.Entity] = true
	}
	p.audit.mark = *p.mark
	p.count()
	p.audit.covered = map[string]int{}
	if head := decodeLifecycleAuditHead(p.audit.mark, p.workspace, lifecycleAuditRulesDigest); head != nil && head.Complete && head.Counters == p.audit.counters {
		p.audit.covered = maps.Clone(p.audit.lengths)
	}
}

// count brings the counters up to date. The allocator is only a sign that some
// workspace changed. Then each task's list is asked for its length, and only
// what joined it is read.
func (p *memoryLifecyclePage) count() {
	signal := [2]int64{p.m.nextEventID, p.m.lifecycleAuditSeeds}
	if p.audit.counters.found && p.audit.signal == signal {
		return
	}
	counters := CountedLifecycleEvents(0, p.audit.counters.highest)
	for id, task := range p.m.tasks {
		if task.Workspace != p.workspace {
			continue
		}
		events := p.m.events[id]
		for i := min(p.audit.lengths[id], len(events)); i < len(events); i++ {
			p.audit.visited(&events[i])
			counters.highest = max(counters.highest, events[i].ID)
		}
		p.audit.lengths[id] = len(events)
		counters.count += int64(len(events))
	}
	p.audit.counters, p.audit.signal = counters, signal
}

func (p *memoryLifecyclePage) Mark(context.Context) (LifecycleAuditMark, error) {
	return p.audit.mark, nil
}

func (p *memoryLifecyclePage) Counters(context.Context) (LifecycleAuditCounters, error) {
	p.count()
	return p.audit.counters, nil
}

func (p *memoryLifecyclePage) LockCounters(ctx context.Context) (LifecycleAuditCounters, error) {
	return p.Counters(ctx)
}

func (p *memoryLifecyclePage) AwaitVisible(context.Context, int64, int64) error { return nil }

func (p *memoryLifecyclePage) AwaitCommits(context.Context, int64) error { return nil }

func (p *memoryLifecyclePage) MaxEventID(context.Context) (int64, error) {
	p.count()
	return p.audit.counters.highest, nil
}

// each passes a reference to every event of the workspace that lies behind the
// given length of its task's list.
func (p *memoryLifecyclePage) each(from map[string]int, pass func(*core.Event)) {
	for id, task := range p.m.tasks {
		if task.Workspace != p.workspace {
			continue
		}
		events := p.m.events[id]
		for i := min(from[id], len(events)); i < len(events); i++ {
			p.audit.visited(&events[i])
			pass(&events[i])
		}
	}
}

func (p *memoryLifecyclePage) Keys(_ context.Context, after, through int64, pass func(LifecycleAuditKey)) error {
	p.each(p.audit.covered, func(event *core.Event) {
		if event.ID > after && event.ID <= through {
			pass(LifecycleAuditKey{ID: event.ID, TaskID: event.TaskID, JobID: event.JobID, Kind: event.Kind})
		}
	})
	return nil
}

func (p *memoryLifecyclePage) CountHistory(_ context.Context, through int64, cursor LifecycleAuditCursor) (int64, error) {
	kinds, count := LifecycleAuditEventKinds(), int64(0)
	p.each(nil, func(event *core.Event) {
		if event.ID <= through && slices.Contains(kinds, event.Kind) && !cursor.before(LifecycleAuditCursor{At: event.At, ID: event.ID}) {
			count++
		}
	})
	return count, nil
}

// CountPrior answers from what earlier pages judged, and reads no event. A
// complete mark judged every audited event at or below its floor, so an entity
// has one there exactly when a page judged it. Each such entity counts once: the
// caller only asks whether there is any.
func (p *memoryLifecyclePage) CountPrior(_ context.Context, _ int64, space core.LifecycleSpace, ids []string) (int64, error) {
	count := int64(0)
	for _, id := range ids {
		if p.audit.judged[LifecycleAuditEntity{Space: space, ID: id}] {
			count++
		}
	}
	return count, nil
}

func (p *memoryLifecyclePage) Recorded(context.Context) (map[LifecycleCorrectionKey]bool, error) {
	recorded := map[LifecycleCorrectionKey]bool{}
	var failed error
	p.each(nil, func(event *core.Event) {
		if event.Kind != TaskHistoryCorrected || failed != nil {
			return
		}
		key, err := DecodeLifecycleCorrectionKey(event.Payload)
		recorded[key], failed = true, err
	})
	if failed != nil {
		return nil, failed
	}
	return recorded, nil
}

func (p *memoryLifecyclePage) States(_ context.Context, generation string, entities []LifecycleAuditEntity, all bool) ([]LifecycleAuditState, error) {
	var states []LifecycleAuditState
	if all {
		for _, saved := range p.audit.states {
			if saved.generation == generation {
				states = append(states, saved.state)
			}
		}
		return states, nil
	}
	for _, entity := range entities {
		if saved, ok := p.audit.states[entity]; ok && saved.generation == generation {
			states = append(states, saved.state)
		}
	}
	return states, nil
}

func (p *memoryLifecyclePage) History(_ context.Context, events LifecycleAuditRange, pass func(core.Event) (bool, error)) error {
	kinds := LifecycleAuditEventKinds()
	if events.Corrections {
		kinds = append(kinds, TaskHistoryCorrected)
	}
	// Only the events after a complete mark can have an ID above its floor.
	var from map[string]int
	if events.After > 0 {
		from = p.audit.covered
	}
	var history []*core.Event
	p.each(from, func(event *core.Event) {
		if event.ID <= events.After || event.ID > events.Through || !slices.Contains(kinds, event.Kind) {
			return
		}
		if events.Cursor.ID == 0 || events.Cursor.before(LifecycleAuditCursor{At: event.At, ID: event.ID}) {
			history = append(history, event)
		}
	})
	slices.SortFunc(history, func(a, b *core.Event) int {
		if TaskEventBefore(*a, *b) {
			return -1
		}
		return 1
	})
	for _, event := range history {
		if more, err := pass(*event); err != nil || !more {
			return err
		}
	}
	return nil
}

func (p *memoryLifecyclePage) Append(_ context.Context, pending PendingLifecycleCorrection) (int64, error) {
	event, err := p.stage(pending)
	if err != nil {
		return 0, err
	}
	p.events = append(p.events, event)
	return p.m.nextEventID + int64(len(p.events)), nil
}

func (p *memoryLifecyclePage) SaveStates(_ context.Context, generation string, states []LifecycleAuditState) error {
	for _, state := range states {
		p.saved = append(p.saved, memoryLifecycleState{generation: generation, state: state})
	}
	return nil
}

func (p *memoryLifecyclePage) SaveMark(_ context.Context, mark LifecycleAuditMark) error {
	p.mark = &mark
	return nil
}
