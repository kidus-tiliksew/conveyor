package crateinsight

import (
	"encoding/json"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/insight"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
)

// now is the read instant every case uses: a Wednesday, so the ISO week
// holding it started on Monday 2026-11-16.
var now = time.Date(2026, 11, 18, 15, 0, 0, 0, time.UTC)

func ago(d time.Duration) time.Time { return now.Add(-d) }

const hour = time.Hour

var (
	working      = nextaction.Compact{Actor: nextaction.ActorAgent, Kind: nextaction.KindWorking, Label: "Agent is working"}
	queued       = nextaction.Compact{Actor: nextaction.ActorAgent, Kind: nextaction.KindQueued, Label: "Waiting for an agent"}
	factory      = nextaction.Compact{Actor: nextaction.ActorFactory, Kind: nextaction.KindMerging, Label: "Merging"}
	planApproval = nextaction.Compact{Actor: nextaction.ActorOperator, Kind: nextaction.KindPlanApproval, Judgment: true, Label: "Approve the plan"}
	mergeGate    = nextaction.Compact{Actor: nextaction.ActorOperator, Kind: nextaction.KindMergeApproval, Judgment: true, Label: "Approve the merge"}
	dependency   = nextaction.Compact{Actor: nextaction.ActorDependency, Kind: nextaction.KindBlocked, Label: "Waiting on a dependency"}
	terminal     = nextaction.Compact{Actor: nextaction.ActorNone, Kind: nextaction.KindTerminal, Label: "Done"}
)

func task(id string, state core.TaskState, stage core.Stage, created time.Time) core.Task {
	return core.Task{ID: id, Title: "Task " + id, State: state, NextStage: stage, CreatedAt: created, BaseBranch: "main"}
}

func event(id int64, kind string, at time.Time, payload any) Event {
	e := Event{ID: id, Kind: kind, At: at}
	if payload != nil {
		e.Payload = core.JSONPayload(payload)
	}
	return e
}

func claim(id int64, stage core.Stage, at time.Time) Event {
	return Event{ID: id, Kind: kindClaimed, At: at, Stage: stage}
}

func stateChanged(id int64, to core.TaskState, at time.Time) Event {
	return event(id, kindStateChanged, at, map[string]any{"from": "running", "to": to})
}

// transition is a task.state_changed event as every store records a
// lifecycle command: from, to, and the command.
func transition(id int64, command core.TaskCommand, to core.TaskState, at time.Time) Event {
	return event(id, kindStateChanged, at, map[string]any{"from": core.TaskRunning, "to": to, "command": command})
}

func review(id int64, verdict string, at time.Time) Event {
	return event(id, kindReviewRound, at, map[string]any{"verdict": verdict, "review_round": id})
}

func opened(id int64, at time.Time) Event {
	return event(id, kindPullRequestOpened, at, map[string]any{"number": id})
}

func planWaits(id int64, at time.Time) Event {
	return event(id, core.EventTaskPlanStateChanged, at, core.PlanStateChange{To: core.PlanAwaitingApproval, Cause: core.PlanCausePlanSubmitted})
}

// TestPhaseAndStationRules walks invariants 23 and 24 case by case,
// including a member with no next stage, a judgment, a dependency block,
// and the two approval kinds.
func TestPhaseAndStationRules(t *testing.T) {
	for _, tc := range []struct {
		name        string
		state       core.TaskState
		stage       core.Stage
		action      nextaction.Compact
		pullRequest bool
		phase       Phase
		station     Station
	}{
		{"merged member", core.TaskMerged, "", terminal, true, PhaseMerged, StationCrate},
		{"closed member", core.TaskClosed, core.StageImplement, terminal, false, PhaseClosed, StationAside},
		{"dependency blocks before judgment", core.TaskQueued, core.StageSpec, nextaction.Compact{Actor: nextaction.ActorDependency, Judgment: true}, false, PhaseBlocked, StationIntake},
		{"dependency blocks implement", core.TaskQueued, core.StageImplement, dependency, false, PhaseBlocked, StationBuild},
		{"plan approval waits on a person", core.TaskAwaiting, core.StageImplement, planApproval, false, PhaseNeedsYou, StationPlan},
		{"merge approval waits on a person", core.TaskAwaiting, core.StageGate, mergeGate, true, PhaseNeedsYou, StationGate},
		{"spec queued", core.TaskQueued, core.StageSpec, queued, false, PhaseQueued, StationIntake},
		{"spec working", core.TaskRunning, core.StageSpec, working, false, PhasePlanning, StationPlan},
		{"triage working", core.TaskRunning, core.StageTriage, working, false, PhasePlanning, StationPlan},
		{"implement queued", core.TaskQueued, core.StageImplement, queued, false, PhaseQueued, StationBuild},
		{"implement working", core.TaskRunning, core.StageImplement, working, false, PhaseBuilding, StationBuild},
		{"implement after a pull request", core.TaskQueued, core.StageImplement, queued, true, PhaseBuilding, StationBuild},
		{"review stage", core.TaskQueued, core.StageReview, queued, true, PhaseReview, StationReview},
		{"verify stage", core.TaskRunning, core.StageVerify, working, true, PhaseReview, StationReview},
		{"risk stage", core.TaskQueued, core.StageRisk, queued, true, PhaseReview, StationReview},
		{"merge stage", core.TaskApproved, core.StageMerge, factory, true, PhaseReview, StationGate},
		{"no next stage with a pull request", core.TaskRunning, "", factory, true, PhaseReview, StationReview},
		{"no next stage working", core.TaskRunning, "", working, false, PhaseBuilding, StationBuild},
		{"no next stage waiting", core.TaskQueued, "", queued, false, PhaseQueued, StationIntake},
		{"no next stage blocked", core.TaskQueued, "", dependency, false, PhaseBlocked, StationIntake},
	} {
		t.Run(tc.name, func(t *testing.T) {
			member := task("t", tc.state, tc.stage, ago(10*hour))
			phase := PhaseOf(member, tc.action, tc.pullRequest)
			station := StationOf(member, tc.action, phase, tc.pullRequest)
			if phase != tc.phase || station != tc.station {
				t.Fatalf("got %s at %s, want %s at %s", phase, station, tc.phase, tc.station)
			}
		})
	}
}

// TestSpanRunsFromEarliestMemberToReadInstant holds invariant 25 for a
// crate with members: the span that Compute serves starts at the earliest
// member creation, wherever that member sits in the inputs, and ends at the
// read instant, both in UTC (component-crates, Insight view; DEC-161(2)).
func TestSpanRunsFromEarliestMemberToReadInstant(t *testing.T) {
	zone := time.FixedZone("UTC+3", 3*60*60)
	inputs := Inputs{Members: []Member{
		{Task: task("b", core.TaskQueued, core.StageReview, ago(70*hour)), Events: []Event{opened(3, ago(60*hour))}},
		// The earliest member is not first, and its creation is in another
		// zone: the span takes the earliest instant and serves it in UTC.
		{Task: task("a", core.TaskQueued, core.StageImplement, ago(80*hour).In(zone)), Events: []Event{claim(8, core.StageImplement, ago(50*hour))}},
		{Task: task("c", core.TaskMerged, "", ago(75*hour)), Events: []Event{stateChanged(9, core.TaskMerged, ago(10*hour))}},
	}}
	view := Compute(inputs, map[string]nextaction.Compact{"a": working, "b": queued, "c": terminal}, now.In(zone))
	want := Span{Start: ago(80 * hour), End: now}
	if view.Span != want || view.Span.Start.Location() != time.UTC || view.Span.End.Location() != time.UTC {
		t.Fatalf("span %+v, want %+v in UTC", view.Span, want)
	}
}

// TestTaskOrderSharedByBothReads holds invariant 28's groups and its
// creation time and ID ties (req-crates AC-5.7).
func TestTaskOrderSharedByBothReads(t *testing.T) {
	base := ago(100 * hour)
	tasks := []core.Task{
		task("closed", core.TaskClosed, "", base),
		task("merged-late", core.TaskMerged, "", base.Add(2*hour)),
		task("merged-early", core.TaskMerged, "", base.Add(hour)),
		task("blocked", core.TaskQueued, core.StageImplement, base),
		task("other-b", core.TaskApproved, core.StageMerge, base),
		task("other-a", core.TaskApproved, core.StageMerge, base),
		task("agent-next", core.TaskQueued, core.StageImplement, base),
		task("agent-working-late", core.TaskRunning, core.StageImplement, base.Add(time.Minute)),
		task("agent-working", core.TaskRunning, core.StageImplement, base),
		task("judgment", core.TaskAwaiting, core.StageGate, base.Add(5*hour)),
	}
	actions := map[string]nextaction.Compact{
		"closed": terminal, "merged-late": terminal, "merged-early": terminal, "blocked": dependency,
		"other-b": factory, "other-a": factory, "agent-next": queued, "agent-working-late": working,
		"agent-working": working, "judgment": mergeGate,
	}
	SortTasks(tasks, actions)
	got := make([]string, len(tasks))
	for i, task := range tasks {
		got[i] = task.ID
	}
	want := []string{"judgment", "agent-working", "agent-working-late", "agent-next", "other-a", "other-b", "blocked", "merged-early", "merged-late", "closed"}
	if !slices.Equal(got, want) {
		t.Fatalf("order %v, want %v", got, want)
	}
	members := make([]Member, len(tasks))
	for i := range tasks {
		members[len(tasks)-1-i] = Member{Task: tasks[i]}
	}
	view := Compute(Inputs{Members: members}, actions, now)
	if len(view.Tasks) != len(want) {
		t.Fatalf("insight view holds %d tasks, want %d", len(view.Tasks), len(want))
	}
	for i, entry := range view.Tasks {
		if entry.ID != want[i] {
			t.Fatalf("insight view order %d = %s, want %s", i, entry.ID, want[i])
		}
	}
}

// TestBranchesAndWhereabouts holds invariant 26: lane order, the
// not_started and task_branch groups, and one merged entry per branch in
// reverse lane order, kept when empty.
func TestBranchesAndWhereabouts(t *testing.T) {
	member := func(id, base string, state core.TaskState, stage core.Stage) Member {
		m := task(id, state, stage, ago(10*hour))
		m.BaseBranch = base
		return Member{Task: m}
	}
	inputs := Inputs{Members: []Member{
		member("m1", "feature/x", core.TaskMerged, ""),
		member("m2", "develop", core.TaskMerged, ""),
		member("m3", "main", core.TaskMerged, ""),
		member("q1", "main", core.TaskQueued, core.StageSpec),
		member("b1", "release", core.TaskRunning, core.StageImplement),
		member("c1", "dev", core.TaskClosed, ""),
		member("p1", "production", core.TaskQueued, core.StageImplement),
		member("x1", "master", core.TaskQueued, core.StageSpec),
	}}
	actions := map[string]nextaction.Compact{"m1": terminal, "m2": terminal, "m3": terminal, "q1": queued, "b1": working, "c1": terminal, "p1": queued, "x1": queued}
	if got, want := Branches(inputs), []string{"master", "main", "production", "release", "develop", "dev", "feature/x"}; !slices.Equal(got, want) {
		t.Fatalf("branches %v, want %v", got, want)
	}
	view := Compute(inputs, actions, now)
	type group struct {
		key, branch string
		ids         []string
	}
	var got []group
	for _, entry := range view.Whereabouts {
		branch := "<null>"
		if entry.Branch != nil {
			branch = *entry.Branch
		}
		got = append(got, group{entry.Key, branch, entry.TaskIDs})
	}
	want := []group{
		{WhereaboutsNotStarted, "<null>", []string{"q1", "x1"}},
		{WhereaboutsTaskBranch, "<null>", []string{"b1", "p1"}},
		{WhereaboutsMerged, "feature/x", []string{"m1"}},
		{WhereaboutsMerged, "dev", []string{}},
		{WhereaboutsMerged, "develop", []string{"m2"}},
		{WhereaboutsMerged, "release", []string{}},
		{WhereaboutsMerged, "production", []string{}},
		{WhereaboutsMerged, "main", []string{"m3"}},
		{WhereaboutsMerged, "master", []string{}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("whereabouts:\n got %+v\nwant %+v", got, want)
	}
	// Only merged members: both open groups are left out.
	merged := Compute(Inputs{Members: inputs.Members[:1]}, actions, now)
	if len(merged.Whereabouts) != 1 || merged.Whereabouts[0].Key != WhereaboutsMerged {
		t.Fatalf("merged-only whereabouts %+v", merged.Whereabouts)
	}
}

// TestEmptyCrate holds an empty crate's view: empty lists, no forecast, and
// a span that starts and ends at the read instant (invariant 25).
func TestEmptyCrate(t *testing.T) {
	target := "2026-12-01"
	view := Compute(Inputs{Crate: Crate{ID: "crate-1", TargetDate: &target}}, nil, now)
	if len(view.Tasks) != 0 || len(view.Branches) != 0 || len(view.Whereabouts) != 0 {
		t.Fatalf("empty crate view %+v", view)
	}
	if view.Span != (Span{Start: now, End: now}) {
		t.Fatalf("empty span %s to %s", view.Span.Start, view.Span.End)
	}
	if view.Progress.Forecast != nil || view.ForecastDaysBeforeTarget != nil || view.FirstReview != (FirstReview{}) {
		t.Fatalf("empty crate numbers %+v", view)
	}
	if view.Progress.Total != 0 || view.Progress.MedianCycleSeconds != nil || len(view.Progress.Weekly) != 8 || len(view.Progress.Daily) != 0 {
		t.Fatalf("empty progress %+v", view.Progress)
	}
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"tasks":[]`, `"branches":[]`, `"whereabouts":[]`, `"span":{"start":"2026-11-18T15:00:00Z","end":"2026-11-18T15:00:00Z"}`, `"forecast_days_before_target":null`} {
		if !strings.Contains(string(raw), field) {
			t.Fatalf("empty view JSON %s lacks %s", raw, field)
		}
	}
}

// TestTaskEntriesFromRecordedHistory holds each member entry's times and
// round count, taken from its events rather than its current row.
func TestTaskEntriesFromRecordedHistory(t *testing.T) {
	member := Member{Task: task("a", core.TaskMerged, "", ago(100*hour)), Events: []Event{
		opened(1, ago(90*hour)), review(2, verdictChanges, ago(80*hour)), opened(3, ago(70*hour)),
		review(4, verdictChanges, ago(60*hour)), review(5, verdictApprove, ago(50*hour)),
		stateChanged(6, core.TaskMerged, ago(40*hour)), stateChanged(7, core.TaskMerged, ago(30*hour)),
	}}
	got := TaskOf(member, terminal)
	if got.ReviewRounds != 3 || !slices.Equal(got.PullRequestOpenedAt, []time.Time{ago(90 * hour), ago(70 * hour)}) ||
		!slices.Equal(got.ChangesRequestedAt, []time.Time{ago(80 * hour), ago(60 * hour)}) {
		t.Fatalf("entry %+v", got)
	}
	if got.MergedAt == nil || !got.MergedAt.Equal(ago(40*hour)) || got.ClosedAt != nil || got.BaseBranch != "main" || !got.CreatedAt.Equal(ago(100*hour)) {
		t.Fatalf("entry times %+v", got)
	}
	fresh := TaskOf(Member{Task: task("b", core.TaskQueued, core.StageSpec, ago(time.Hour))}, queued)
	raw, err := json.Marshal(fresh)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"pull_request_opened_at":[]`) || !strings.Contains(string(raw), `"changes_requested_at":[]`) || !strings.Contains(string(raw), `"merged_at":null`) {
		t.Fatalf("fresh entry JSON %s", raw)
	}
}

// TestDeliveryNumbers holds invariant 27: terminal times, counts, the
// trailing 14-day window, daily and weekly values, the median, first review,
// the forecast, and the signed target difference.
func TestDeliveryNumbers(t *testing.T) {
	day := 24 * hour
	member := func(id string, state core.TaskState, created time.Time, events ...Event) Member {
		return Member{Task: task(id, state, core.StageImplement, created), Events: events}
	}
	// Merged 14 days before now exactly: the window's inclusive lower bound.
	edge := member("edge", core.TaskMerged, ago(20*day), stateChanged(1, core.TaskMerged, ago(14*day)))
	// Merged 15 days ago: outside the 14-day window.
	old := member("old", core.TaskMerged, ago(20*day), review(1, verdictChanges, ago(17*day)), review(2, verdictApprove, ago(16*day)), stateChanged(3, core.TaskMerged, ago(15*day)))
	recent := member("recent", core.TaskMerged, ago(3*day), review(1, verdictApprove, ago(2*day)), stateChanged(2, core.TaskMerged, ago(day)), stateChanged(3, core.TaskMerged, ago(12*hour)))
	closed := member("closed", core.TaskClosed, ago(10*day), stateChanged(1, core.TaskClosed, ago(5*day)))
	open1 := member("open1", core.TaskRunning, ago(2*day), review(1, verdictChanges, ago(day)))
	open2 := member("open2", core.TaskQueued, ago(day))
	inputs := Inputs{Crate: Crate{ID: "crate-1"}, Members: []Member{edge, old, recent, closed, open1, open2}}
	actions := map[string]nextaction.Compact{"edge": terminal, "old": terminal, "recent": terminal, "closed": terminal, "open1": working, "open2": dependency}

	progress := Progress(inputs, actions, now)
	if progress.Delivered != 3 || progress.Open != 2 || progress.Total != 5 {
		t.Fatalf("counts delivered=%d open=%d total=%d", progress.Delivered, progress.Open, progress.Total)
	}
	if progress.StatusMix.Delivered != 3 || progress.StatusMix.Closed != 1 {
		t.Fatalf("status mix %+v", progress.StatusMix)
	}
	// Two merges in [now-14d, now]: 2 merged tasks over two weeks.
	if progress.ThroughputPerWeek != 1 {
		t.Fatalf("throughput %v, want 1 per week", progress.ThroughputPerWeek)
	}
	if progress.Forecast == nil || progress.Forecast.RatePerDay != 2.0/14 || !progress.Forecast.Day.Equal(time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("forecast %+v, want 2026-12-02 at 2/14 per day", progress.Forecast)
	}
	// Cycle times 6, 5, and 2 days: the median is 5 days.
	if progress.MedianCycleSeconds == nil || *progress.MedianCycleSeconds != (5*day).Seconds() {
		t.Fatalf("median %v", progress.MedianCycleSeconds)
	}
	if len(progress.Weekly) != 8 || !progress.Weekly[7].InProgress || progress.Weekly[7].Delivered != 1 || !progress.Weekly[7].WeekStart.Equal(time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("weekly %+v", progress.Weekly)
	}
	weekly := 0
	for _, week := range progress.Weekly {
		weekly += week.Delivered
	}
	if weekly != 3 {
		t.Fatalf("weekly merges %d, want 3", weekly)
	}
	first := progress.Daily[0]
	if !first.Day.Equal(time.Date(2026, 10, 29, 0, 0, 0, 0, time.UTC)) || first.Scope != 2 || first.Open != 2 || first.Delivered != 0 {
		t.Fatalf("first day %+v", first)
	}
	last := progress.Daily[len(progress.Daily)-1]
	if !last.Day.Equal(time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)) || last.Scope != 5 || last.Delivered != 3 || last.Open != 2 {
		t.Fatalf("last day %+v", last)
	}

	view := Compute(inputs, actions, now)
	if view.FirstReview != (FirstReview{Approved: 1, Reviewed: 3}) {
		t.Fatalf("first review %+v, want 1 of 3", view.FirstReview)
	}
	if view.ForecastDaysBeforeTarget != nil {
		t.Fatalf("difference without a target %v", *view.ForecastDaysBeforeTarget)
	}
	for _, tc := range []struct {
		target string
		want   int
	}{
		{"2026-12-10", 8}, {"2026-12-02", 0}, {"2026-11-25", -7},
		// Far dates exceed time.Duration's range of about 292 years.
		{"2400-01-01", 136265}, {"1000-01-01", -375074},
	} {
		target := tc.target
		inputs.Crate.TargetDate = &target
		got := Compute(inputs, actions, now).ForecastDaysBeforeTarget
		if got == nil || *got != tc.want {
			t.Fatalf("target %s difference %v, want %d", tc.target, got, tc.want)
		}
	}
}

// TestForecastNeedsOpenWorkAndRecentMerges holds the crate's forecast
// conditions (req-crate-insights AC-4.2, AC-4.3): no forecast once every
// member is merged or closed, and none without a merge in 14 days.
func TestForecastNeedsOpenWorkAndRecentMerges(t *testing.T) {
	target := "2026-12-01"
	done := Inputs{Crate: Crate{TargetDate: &target}, Members: []Member{
		{Task: task("a", core.TaskMerged, "", ago(48*hour)), Events: []Event{stateChanged(1, core.TaskMerged, ago(24*hour))}},
	}}
	view := Compute(done, map[string]nextaction.Compact{"a": terminal}, now)
	if view.Progress.Forecast != nil || view.ForecastDaysBeforeTarget != nil || view.Progress.ThroughputPerWeek != 0.5 {
		t.Fatalf("all merged: forecast %+v difference %v throughput %v", view.Progress.Forecast, view.ForecastDaysBeforeTarget, view.Progress.ThroughputPerWeek)
	}
	stale := Inputs{Crate: Crate{TargetDate: &target}, Members: []Member{
		{Task: task("a", core.TaskMerged, "", ago(40*24*hour)), Events: []Event{stateChanged(1, core.TaskMerged, ago(30*24*hour))}},
		{Task: task("b", core.TaskQueued, core.StageImplement, ago(40*24*hour))},
	}}
	view = Compute(stale, map[string]nextaction.Compact{"a": terminal, "b": queued}, now)
	if view.Progress.Forecast != nil || view.ForecastDaysBeforeTarget != nil || view.Progress.ThroughputPerWeek != 0 {
		t.Fatalf("no recent merge: forecast %+v difference %v throughput %v", view.Progress.Forecast, view.ForecastDaysBeforeTarget, view.Progress.ThroughputPerWeek)
	}
	// A merge recorded after the read instant counts in no window.
	future := Inputs{Members: []Member{
		{Task: task("a", core.TaskMerged, "", ago(48*hour)), Events: []Event{stateChanged(1, core.TaskMerged, now.Add(hour))}},
		{Task: task("b", core.TaskQueued, core.StageImplement, ago(48*hour))},
	}}
	if got := Progress(future, nil, now); got.Forecast != nil || got.ThroughputPerWeek != 0 {
		t.Fatalf("future merge counted: %+v", got)
	}
}

// TestProgressKeepsRequirementShapeAndResults holds that the crate adapter
// calls the requirement computation as it stands: every value other than
// the two crate differences equals insight.Progress over the same tasks.
func TestProgressKeepsRequirementShapeAndResults(t *testing.T) {
	inputs := Inputs{Members: []Member{
		{Task: task("a", core.TaskMerged, "", ago(30*24*hour)), Events: []Event{stateChanged(1, core.TaskMerged, ago(20*24*hour))}},
		{Task: task("b", core.TaskMerged, "", ago(10*24*hour)), Events: []Event{stateChanged(1, core.TaskMerged, ago(2*24*hour))}},
		{Task: task("c", core.TaskRunning, core.StageImplement, ago(5*24*hour))},
	}}
	actions := map[string]nextaction.Compact{"a": terminal, "b": terminal, "c": working}
	crate := Progress(inputs, actions, now)
	requirement := insight.Progress(ServingTasks(inputs), actions, now)
	if requirement.ThroughputPerWeek != 0.5 || crate.ThroughputPerWeek != 0.5 {
		t.Fatalf("throughput requirement=%v crate=%v", requirement.ThroughputPerWeek, crate.ThroughputPerWeek)
	}
	crate.ThroughputPerWeek, requirement.ThroughputPerWeek = 0, 0
	if !reflect.DeepEqual(crate, requirement) {
		t.Fatalf("crate progress differs beyond throughput:\n crate %+v\n requirement %+v", crate, requirement)
	}
	var shape map[string]json.RawMessage
	raw, _ := json.Marshal(crate)
	if err := json.Unmarshal(raw, &shape); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(shape))
	for key := range shape {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if want := []string{"daily", "delivered", "forecast", "median_cycle_seconds", "open", "status_mix", "throughput_per_week", "total", "weekly"}; !slices.Equal(keys, want) {
		t.Fatalf("progress keys %v, want %v", keys, want)
	}
}

// TestViewFieldsAreExactlyTheInsightView holds the JSON field set of the
// insight view and of each nested entry (component-crates, Insight view).
func TestViewFieldsAreExactlyTheInsightView(t *testing.T) {
	target := "2026-12-10"
	inputs := Inputs{Crate: Crate{TargetDate: &target}, Members: []Member{
		{Task: task("a", core.TaskMerged, "", ago(48*hour)), Events: []Event{opened(1, ago(40*hour)), review(2, verdictApprove, ago(30*hour)), stateChanged(3, core.TaskMerged, ago(24*hour))}},
		{Task: task("b", core.TaskQueued, core.StageSpec, ago(24*hour)), Dependencies: []Dependency{{ID: "a", Title: "Task a", State: core.TaskMerged}}},
	}}
	raw, err := json.Marshal(Compute(inputs, map[string]nextaction.Compact{"a": terminal, "b": queued}, now))
	if err != nil {
		t.Fatal(err)
	}
	var view struct {
		Top         map[string]json.RawMessage
		Tasks       []map[string]json.RawMessage `json:"tasks"`
		Whereabouts []map[string]json.RawMessage `json:"whereabouts"`
		FirstReview map[string]json.RawMessage   `json:"first_review"`
		Span        map[string]json.RawMessage   `json:"span"`
	}
	requireKeys := func(name string, got map[string]json.RawMessage, want ...string) {
		t.Helper()
		keys := make([]string, 0, len(got))
		for key := range got {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		sort.Strings(want)
		if !slices.Equal(keys, want) {
			t.Fatalf("%s keys %v, want %v", name, keys, want)
		}
	}
	if err := json.Unmarshal(raw, &view.Top); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatal(err)
	}
	requireKeys("view", view.Top, "tasks", "line", "branches", "whereabouts", "progress", "first_review", "forecast_days_before_target", "span")
	requireKeys("task", view.Tasks[0], "id", "phase", "station", "base_branch", "created_at", "pull_request_opened_at", "changes_requested_at", "review_rounds", "merged_at", "closed_at", "depends_on", "wait_depth", "waited_on_by")
	var dependsOn []map[string]json.RawMessage
	if err := json.Unmarshal(view.Tasks[0]["depends_on"], &dependsOn); err != nil || len(dependsOn) != 1 {
		t.Fatalf("depends_on of %s = %s (%v), want one entry", view.Tasks[0]["id"], view.Tasks[0]["depends_on"], err)
	}
	requireKeys("depends_on", dependsOn[0], "id", "title", "state", "member", "waiting")
	var line struct {
		Stations []map[string]json.RawMessage `json:"stations"`
		Legend   []map[string]json.RawMessage `json:"legend"`
	}
	if err := json.Unmarshal(view.Top["line"], &line); err != nil || len(line.Stations) != 6 || len(line.Legend) != 8 {
		t.Fatalf("line = %s (%v), want six stations and eight legend entries", view.Top["line"], err)
	}
	var lineKeys map[string]json.RawMessage
	if err := json.Unmarshal(view.Top["line"], &lineKeys); err != nil {
		t.Fatal(err)
	}
	requireKeys("line", lineKeys, "stations", "legend")
	for _, station := range line.Stations {
		requireKeys("station", station, "id", "label", "short_label", "count", "files", "tone")
	}
	for _, entry := range line.Legend {
		requireKeys("legend", entry, "phase", "label", "visible")
	}
	requireKeys("whereabouts", view.Whereabouts[0], "key", "branch", "task_ids")
	requireKeys("first_review", view.FirstReview, "approved", "reviewed")
	requireKeys("span", view.Span, "start", "end")
}

// TestComputeDoesNotMutateInputs holds the purity rule of invariant 21 for
// the arguments: a call leaves its inputs and actions as they were.
func TestComputeDoesNotMutateInputs(t *testing.T) {
	inputs := Inputs{Members: []Member{
		{Task: task("b", core.TaskQueued, core.StageImplement, ago(10*hour)), Events: []Event{opened(2, ago(5*hour)), claim(1, core.StageImplement, ago(6*hour))},
			Dependencies: []Dependency{{ID: "z", Title: "Outside", State: core.TaskRunning}, {ID: "a", Title: "Task a", State: core.TaskMerged}}},
		{Task: task("a", core.TaskMerged, "", ago(20*hour)), Events: []Event{stateChanged(1, core.TaskMerged, ago(2*hour))}},
	}}
	actions := map[string]nextaction.Compact{"a": terminal, "b": queued}
	before, _ := json.Marshal(inputs)
	actionsBefore, _ := json.Marshal(actions)
	first := Compute(inputs, actions, now)
	after, _ := json.Marshal(inputs)
	actionsAfter, _ := json.Marshal(actions)
	if string(before) != string(after) || string(actionsBefore) != string(actionsAfter) {
		t.Fatalf("Compute mutated its inputs:\n%s\n%s", before, after)
	}
	if second := Compute(inputs, actions, now); !reflect.DeepEqual(first, second) {
		t.Fatal("Compute is not deterministic for one input and instant")
	}
}

// TestPackageImportsNoStoreHTTPOrClock holds invariant 21's boundary: the
// package imports no store, HTTP, database, or model client, and no source
// file reads the clock.
func TestPackageImportsNoStoreHTTPOrClock(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range parsed.Imports {
			path := strings.Trim(spec.Path.Value, `"`)
			for _, banned := range []string{"/internal/store", "/internal/httpapi", "net/http", "database/sql", "/internal/llm", "/internal/dispatch", "github.com/jackc"} {
				if strings.Contains(path, banned) {
					t.Fatalf("%s imports %s", name, path)
				}
			}
		}
		source, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(source), "time.Now(") || strings.Contains(string(source), "time.Since(") {
			t.Fatalf("%s reads the clock", name)
		}
	}
}

// dependencyCase is the crate of the dependency cases: a chain of three
// open members, a member that branches onto the chain and onto a task
// outside the crate, an open member that waits on a member that closed
// without merging, an open member whose member dependency merged, a merged
// and a closed member that depend on chain members, and an open member
// whose only dependency is a merged task outside the crate. The inputs list
// members and dependencies out of ID order.
func dependencyCase() Inputs {
	member := func(id string, state core.TaskState, dependencies ...Dependency) Member {
		stage := core.StageImplement
		if core.TaskTerminal(state) {
			stage = ""
		}
		return Member{Task: task(id, state, stage, ago(10*hour)), Dependencies: dependencies}
	}
	on := func(id string, state core.TaskState) Dependency {
		return Dependency{ID: id, Title: "Task " + id, State: state}
	}
	return Inputs{Members: []Member{
		member("v", core.TaskQueued, on("outside-3", core.TaskMerged)),
		member("j", core.TaskQueued, on("outside-1", core.TaskRunning), on("c3", core.TaskQueued), on("c1", core.TaskRunning)),
		member("c3", core.TaskQueued, on("c2", core.TaskQueued)),
		member("c2", core.TaskQueued, on("c1", core.TaskRunning)),
		member("c1", core.TaskRunning),
		member("k", core.TaskClosed),
		member("x", core.TaskQueued, on("k", core.TaskClosed)),
		member("m", core.TaskMerged),
		member("y", core.TaskRunning, on("m", core.TaskMerged)),
		member("ms", core.TaskMerged, on("c1", core.TaskRunning)),
		member("cs", core.TaskClosed, on("outside-2", core.TaskClosed), on("c2", core.TaskQueued)),
	}}
}

// TestDependencyValues walks component-crates invariant 38 member by
// member: depends_on in ID order with member and waiting, wait_depth over
// waiting member entries only, and waited_on_by in ID order
// (req-crate-insights AC-6.1, AC-6.2; DEC-151(5)). A dependency that closed
// without merging still holds its open dependent back, a merged one does
// not, and a merged or closed member waits on nothing. No depth or reverse
// link passes through a task outside the crate.
func TestDependencyValues(t *testing.T) {
	type entry = DependsOn
	waits := func(id string, state core.TaskState, member bool) entry {
		return entry{ID: id, Title: "Task " + id, State: state, Member: member, Waiting: true}
	}
	still := func(id string, state core.TaskState, member bool) entry {
		return entry{ID: id, Title: "Task " + id, State: state, Member: member}
	}
	want := map[string]DependencyValues{
		"c1": {DependsOn: []entry{}, WaitDepth: 0, WaitedOnBy: []string{"c2", "j"}},
		"c2": {DependsOn: []entry{waits("c1", core.TaskRunning, true)}, WaitDepth: 1, WaitedOnBy: []string{"c3"}},
		"c3": {DependsOn: []entry{waits("c2", core.TaskQueued, true)}, WaitDepth: 2, WaitedOnBy: []string{"j"}},
		"j": {DependsOn: []entry{waits("c1", core.TaskRunning, true), waits("c3", core.TaskQueued, true), waits("outside-1", core.TaskRunning, false)},
			WaitDepth: 3, WaitedOnBy: []string{}},
		"k":  {DependsOn: []entry{}, WaitDepth: 0, WaitedOnBy: []string{"x"}},
		"x":  {DependsOn: []entry{waits("k", core.TaskClosed, true)}, WaitDepth: 1, WaitedOnBy: []string{}},
		"m":  {DependsOn: []entry{}, WaitDepth: 0, WaitedOnBy: []string{}},
		"y":  {DependsOn: []entry{still("m", core.TaskMerged, true)}, WaitDepth: 0, WaitedOnBy: []string{}},
		"ms": {DependsOn: []entry{still("c1", core.TaskRunning, true)}, WaitDepth: 0, WaitedOnBy: []string{}},
		"cs": {DependsOn: []entry{still("c2", core.TaskQueued, true), still("outside-2", core.TaskClosed, false)}, WaitDepth: 0, WaitedOnBy: []string{}},
		"v":  {DependsOn: []entry{still("outside-3", core.TaskMerged, false)}, WaitDepth: 0, WaitedOnBy: []string{}},
	}
	inputs := dependencyCase()
	got := DependenciesOf(inputs.Members)
	if len(got) != len(want) {
		t.Fatalf("values for %d members, want %d: %+v", len(got), len(want), got)
	}
	for id, values := range want {
		if !reflect.DeepEqual(got[id], values) {
			t.Fatalf("member %s values\n got %+v\nwant %+v", id, got[id], values)
		}
	}
	for _, outside := range []string{"outside-1", "outside-2", "outside-3"} {
		if _, ok := got[outside]; ok {
			t.Fatalf("a task outside the crate %s has member values", outside)
		}
	}

	// Compute serves the same values on each task, keeps the other fields
	// and the task order, and serves every empty list as [].
	view := Compute(inputs, nil, now)
	plain := dependencyCase()
	for i := range plain.Members {
		plain.Members[i].Dependencies = nil
	}
	without := Compute(plain, nil, now)
	if len(view.Tasks) != len(without.Tasks) {
		t.Fatalf("view holds %d tasks, want %d", len(view.Tasks), len(without.Tasks))
	}
	for i, task := range view.Tasks {
		values := want[task.ID]
		if !reflect.DeepEqual(task.DependsOn, values.DependsOn) || task.WaitDepth != values.WaitDepth || !reflect.DeepEqual(task.WaitedOnBy, values.WaitedOnBy) {
			t.Fatalf("view task %s = %+v, want %+v", task.ID, task, values)
		}
		other := without.Tasks[i]
		if other.ID != task.ID || other.Phase != task.Phase || other.Station != task.Station {
			t.Fatalf("task %d: dependencies changed the order or the station: %+v against %+v", i, task, other)
		}
		if len(other.DependsOn) != 0 || other.DependsOn == nil || other.WaitedOnBy == nil || other.WaitDepth != 0 {
			t.Fatalf("task %s without dependencies = %+v, want empty lists and depth 0", other.ID, other)
		}
	}
	if view.Span != without.Span || !reflect.DeepEqual(view.Whereabouts, without.Whereabouts) || !reflect.DeepEqual(view.Branches, without.Branches) {
		t.Fatal("dependencies changed the span, the whereabouts, or the branches")
	}
	raw, err := json.Marshal(without)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "null,\"wait_depth\"") || !strings.Contains(string(raw), `"depends_on":[],"wait_depth":0,"waited_on_by":[]`) {
		t.Fatalf("empty dependency lists are not served as []: %s", raw)
	}

	// The briefing document names the waiting member tasks and counts the
	// waiting tasks outside the crate, from the same entries.
	var document struct {
		Members []struct {
			ID                  string   `json:"id"`
			WaitsOn             []string `json:"waits_on"`
			WaitsOnOutsideCrate int      `json:"waits_on_outside_crate"`
		} `json:"members"`
	}
	bytes := BriefingDocument(inputs, nil, now)
	if err := json.Unmarshal(bytes, &document); err != nil {
		t.Fatal(err)
	}
	wantWaits := map[string][]string{"c2": {"c1"}, "c3": {"c2"}, "j": {"c1", "c3"}, "x": {"k"}}
	wantOutside := map[string]int{"j": 1}
	if len(document.Members) != len(want) {
		t.Fatalf("document holds %d members, want %d", len(document.Members), len(want))
	}
	for _, member := range document.Members {
		waits := wantWaits[member.ID]
		if waits == nil {
			waits = []string{}
		}
		if member.WaitsOn == nil || !slices.Equal(member.WaitsOn, waits) || member.WaitsOnOutsideCrate != wantOutside[member.ID] {
			t.Fatalf("briefing member %s waits on %v and %d outside, want %v and %d", member.ID, member.WaitsOn, member.WaitsOnOutsideCrate, waits, wantOutside[member.ID])
		}
	}
	if strings.Contains(string(bytes), "outside-") {
		t.Fatalf("the briefing document names a task outside the crate: %s", bytes)
	}
}

// TestDependencyValuesSurviveMalformedInput: dependency writes refuse
// cycles and duplicate edges, but the computation stays bounded and
// deterministic when an input holds them anyway.
func TestDependencyValuesSurviveMalformedInput(t *testing.T) {
	on := func(id string) Dependency { return Dependency{ID: id, Title: "Task " + id, State: core.TaskQueued} }
	inputs := Inputs{Members: []Member{
		{Task: task("a", core.TaskQueued, core.StageImplement, ago(hour)), Dependencies: []Dependency{on("b"), on("b")}},
		{Task: task("b", core.TaskQueued, core.StageImplement, ago(hour)), Dependencies: []Dependency{on("c")}},
		{Task: task("c", core.TaskQueued, core.StageImplement, ago(hour)), Dependencies: []Dependency{on("a")}},
		{Task: task("s", core.TaskQueued, core.StageImplement, ago(hour)), Dependencies: []Dependency{on("s")}},
	}}
	first := DependenciesOf(inputs.Members)
	for _, id := range []string{"a", "b", "c", "s"} {
		values := first[id]
		if values.WaitDepth < 1 || values.WaitDepth > len(inputs.Members) {
			t.Fatalf("member %s depth %d, want a bounded positive depth", id, values.WaitDepth)
		}
	}
	if got := first["a"].DependsOn; len(got) != 1 || got[0].ID != "b" {
		t.Fatalf("a duplicate edge served twice: %+v", got)
	}
	if got := first["b"].WaitedOnBy; !slices.Equal(got, []string{"a"}) {
		t.Fatalf("b waited on by %v, want [a] once", got)
	}
	if again := DependenciesOf(inputs.Members); !reflect.DeepEqual(first, again) {
		t.Fatal("dependency values are not deterministic for one input")
	}
}

// lineWords are the names of the line's six stations, as id, label, and
// short label, and lineLegendWords those of the legend's eight phases, each
// in the served order.
var (
	lineWords = [][3]string{
		{"intake", "Queued", "Queued"}, {"plan", "Plan", "Plan"}, {"build", "Build", "Build"},
		{"review", "Review", "Review"}, {"gate", "Merge gate", "Gate"}, {"crate", "Merged", "Merged"},
	}
	lineLegendWords = [][2]string{
		{"queued", "Queued"}, {"planning", "Planning"}, {"building", "Building"}, {"review", "In review"},
		{"needs_you", "Waits on a person"}, {"blocked", "Blocked by a task"}, {"merged", "Merged"}, {"closed", "Closed"},
	}
)

// servedLine is the crate's line as a client reads it. The line's tests read
// JSON, so a value that the view does not serve fails them too.
type servedLine struct {
	Stations []struct {
		ID         string          `json:"id"`
		Label      string          `json:"label"`
		ShortLabel string          `json:"short_label"`
		Count      *int            `json:"count"`
		Files      json.RawMessage `json:"files"`
		Tone       string          `json:"tone"`
	} `json:"stations"`
	Legend []struct {
		Phase   string `json:"phase"`
		Label   string `json:"label"`
		Visible bool   `json:"visible"`
	} `json:"legend"`
}

func readLine(t *testing.T, view View) servedLine {
	t.Helper()
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	var served struct {
		Line servedLine `json:"line"`
	}
	if err := json.Unmarshal(raw, &served); err != nil {
		t.Fatal(err)
	}
	return served.Line
}

// files returns the served files of one station as JSON, and none for a
// station that the line does not serve.
func (line servedLine) files(id string) string {
	for _, station := range line.Stations {
		if station.ID == id {
			return string(station.Files)
		}
	}
	return "none"
}

// TestLineValues holds the served counts, labels, tones, and files of the
// crate's line for a crate with a chain of waiting members at one station,
// for one whose members wait on nothing, and for an empty crate
// (component-crates rule 9; DEC-227(3); DEC-232(5); req-crate-insights
// REQ-1).
func TestLineValues(t *testing.T) {
	waits := func(member Member, on string, state core.TaskState) Member {
		member.Dependencies = append(member.Dependencies, Dependency{ID: on, Title: "Task " + on, State: state})
		return member
	}
	at := func(id string, state core.TaskState, stage core.Stage, age int) Member {
		return Member{Task: task(id, state, stage, ago(time.Duration(age)*hour))}
	}
	chain := Inputs{Members: []Member{
		at("a", core.TaskRunning, core.StageImplement, 10),
		// c is older than b, so the task order is a, c, b and the file is not.
		waits(at("c", core.TaskQueued, core.StageImplement, 9), "b", core.TaskQueued),
		waits(at("b", core.TaskQueued, core.StageImplement, 8), "a", core.TaskRunning),
		at("p", core.TaskAwaiting, core.StageImplement, 7),
		at("m", core.TaskMerged, "", 20),
		at("x", core.TaskClosed, core.StageImplement, 19),
	}}
	chainActions := map[string]nextaction.Compact{"a": working, "b": dependency, "c": dependency, "p": planApproval, "m": terminal, "x": terminal}
	plain := Inputs{Members: []Member{
		at("a", core.TaskRunning, core.StageImplement, 10),
		waits(at("b", core.TaskQueued, core.StageImplement, 8), "m", core.TaskMerged),
		at("g", core.TaskAwaiting, core.StageGate, 7),
		at("m", core.TaskMerged, "", 20),
	}}
	plainActions := map[string]nextaction.Compact{"a": working, "b": queued, "g": mergeGate, "m": terminal}
	for _, tc := range []struct {
		name    string
		inputs  Inputs
		actions map[string]nextaction.Compact
		counts  []int
		visible []string
		tones   []string
		build   string
	}{
		{"chain", chain, chainActions, []int{0, 1, 3, 0, 0, 1}, []string{"building", "needs_you", "blocked", "merged", "closed"},
			[]string{"queued", "needs_you", "building", "review", "needs_you", "merged"}, `[["a","b","c"]]`},
		{"no waiting member", plain, plainActions, []int{0, 0, 2, 0, 1, 1}, []string{"queued", "building", "needs_you", "merged"},
			[]string{"queued", "planning", "building", "review", "needs_you", "merged"}, `[]`},
		{"empty", Inputs{}, nil, []int{0, 0, 0, 0, 0, 0}, []string{},
			[]string{"queued", "planning", "building", "review", "needs_you", "merged"}, `[]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line := readLine(t, Compute(tc.inputs, tc.actions, now))
			counts, tones, words := []int{}, []string{}, [][3]string{}
			for _, station := range line.Stations {
				if station.Count == nil {
					t.Fatalf("station %s serves no count", station.ID)
				}
				counts = append(counts, *station.Count)
				tones = append(tones, station.Tone)
				words = append(words, [3]string{station.ID, station.Label, station.ShortLabel})
			}
			if !slices.Equal(counts, tc.counts) {
				t.Fatalf("station counts %v, want %v", counts, tc.counts)
			}
			if !slices.Equal(words, lineWords) {
				t.Fatalf("station names %v, want %v", words, lineWords)
			}
			visible, legend := []string{}, [][2]string{}
			for _, entry := range line.Legend {
				legend = append(legend, [2]string{entry.Phase, entry.Label})
				if entry.Visible {
					visible = append(visible, entry.Phase)
				}
			}
			if !slices.Equal(legend, lineLegendWords) {
				t.Fatalf("legend names %v, want %v", legend, lineLegendWords)
			}
			if !slices.Equal(visible, tc.visible) {
				t.Fatalf("visible phases %v, want %v", visible, tc.visible)
			}
			if !slices.Equal(tones, tc.tones) {
				t.Fatalf("station tones %v, want %v", tones, tc.tones)
			}
			for _, words := range lineWords {
				want := "[]"
				if words[0] == "build" {
					want = tc.build
				}
				if got := line.files(words[0]); got != want {
					t.Fatalf("%s files %s, want %s", words[0], got, want)
				}
			}
		})
	}
}

// TestLineFilesFrozen holds each station's files to the order the page drew
// before the server served it (DEC-232(5)). Every want is the output of the
// page's own fileSpots at commit e39438cf, taken just before it filled the
// belt's rows, and nil is its null. served names the members in task order,
// and edges holds "ab" when a stands before b, so b waits on a.
func TestLineFilesFrozen(t *testing.T) {
	const build, review = core.StageImplement, core.StageReview
	// compute serves members in the order of served: each is an hour younger
	// than the one before it. merged names the members that are merged, and an
	// edge from an ID outside served names a task outside the crate.
	compute := func(served string, edges []string, stage func(id string) core.Stage, merged string) View {
		state := func(id string) core.TaskState {
			if strings.Contains(merged, id) {
				return core.TaskMerged
			}
			return core.TaskQueued
		}
		inputs, actions := Inputs{}, map[string]nextaction.Compact{}
		for i, r := range served {
			id := string(r)
			member := Member{Task: task(id, state(id), stage(id), ago(time.Duration(100-i)*hour))}
			for _, edge := range edges {
				if edge[1:] == id {
					member.Dependencies = append(member.Dependencies, Dependency{ID: edge[:1], Title: "Task " + edge[:1], State: state(edge[:1])})
				}
			}
			inputs.Members = append(inputs.Members, member)
			actions[id] = queued
		}
		return Compute(inputs, actions, now)
	}
	check := func(name string, view View, id Station, want [][]string) {
		t.Helper()
		if want == nil {
			want = [][]string{}
		}
		raw, err := json.Marshal(want)
		if err != nil {
			t.Fatal(err)
		}
		if got := readLine(t, view).files(string(id)); got != string(raw) {
			t.Errorf("%s: files %s, want %s", name, got, raw)
		}
	}
	atBuild := func(string) core.Stage { return build }
	for _, tc := range []struct {
		served string
		edges  string
		want   [][]string
	}{
		{"cba", "ab bc", [][]string{{"a", "b", "c"}}},
		{"cba", "", nil},
		{"acb", "ab ac", [][]string{{"a", "c", "b"}}},
		{"cab", "ac bc", [][]string{{"a", "b", "c"}}},
		{"dcba", "ab ac bd cd", [][]string{{"a", "c", "b", "d"}}},
		{"cba", "ab", [][]string{{"c"}, {"a", "b"}}},
		{"dcba", "ab cd", [][]string{{"c", "d"}, {"a", "b"}}},
		{"cab", "ab ba", nil},
		{"a", "aa", nil},
		{"abcd", "ab cd dc", nil},
		// x is outside the crate here, and at another station below.
		{"ba", "xa", nil},
		{"dbca", "ab bd cd", [][]string{{"c", "a", "b", "d"}}},
	} {
		view := compute(tc.served, strings.Fields(tc.edges), atBuild, "")
		check(tc.served+" / "+tc.edges, view, StationBuild, tc.want)
	}

	xAtReview := func(id string) core.Stage {
		if id == "x" {
			return review
		}
		return build
	}
	view := compute("xba", []string{"xa"}, xAtReview, "")
	check("ba / xa at another station", view, StationBuild, nil)
	check("x at another station", view, StationReview, nil)

	// A valid edge keeps its file beside links the station must leave out: a
	// member at another station, a task outside the crate, and a merged
	// member. Each of them would join or move c.
	view = compute("xmcba", []string{"ab", "xa", "xc", "zb", "zc", "ma", "mc"}, xAtReview, "m")
	check("links left out beside a valid edge", view, StationBuild, [][]string{{"c"}, {"a", "b"}})

	// A loop drops the files of its own station only.
	view = compute("dcba", []string{"ab", "cd", "dc"}, func(id string) core.Stage {
		if id == "c" || id == "d" {
			return review
		}
		return build
	}, "")
	check("station with a loop", view, StationReview, nil)
	check("station beside a loop", view, StationBuild, [][]string{{"a", "b"}})
}
