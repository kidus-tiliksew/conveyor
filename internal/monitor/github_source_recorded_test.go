package monitor

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// recordedMergesOf answers RecordedMerge from a table and notes which commits
// were asked for.
func recordedMergesOf(table map[string]RecordedMerge, asked *[]string) func(context.Context, string, time.Time) (RecordedMerge, error) {
	return func(_ context.Context, sha string, _ time.Time) (RecordedMerge, error) {
		*asked = append(*asked, sha)
		return table[sha], nil
	}
}

// pullLookups returns the commits whose pull requests the forge was asked for.
func (f *firstParentForge) pullLookups() []string {
	var commits []string
	for _, request := range f.requests {
		if _, rest, found := strings.Cut(request, "/acme/conveyor/commits/"); found {
			if sha, _, lookup := strings.Cut(rest, "/pulls"); lookup {
				commits = append(commits, sha)
			}
		}
	}
	return commits
}

const recordedFailedCheck = `[{"check_runs":[{"id":9,"name":"ci","html_url":"https://example/9","status":"completed","conclusion":"failure","run_attempt":1}]}]`

// Only the exact record of a finished merge replaces the pull request lookup.
// Its checks are then read and its failure observed. A merge that is still in
// flight keeps its lookup and is deferred, with no check read. A commit with no
// record stays a direct push.
func TestRecordedProof(t *testing.T) {
	for _, test := range []struct {
		name         string
		state        MergeState
		lookups      []string
		checkReads   int
		observations []string
		tip          string
	}{
		{name: "recorded", state: MergeRecorded, checkReads: 1, observations: []string{"post_merge_failure:commit:landed:attempt:1"}, tip: "before"},
		{name: "in flight", state: MergeInFlight, lookups: []string{"landed"}, tip: "before"},
		{name: "no record", state: MergeNone, lookups: []string{"landed"}, observations: []string{"direct_push:landed"}, tip: "landed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			forge := &firstParentForge{commits: []string{listedCommit("landed", "Merge", "before")}, checks: map[string]string{"landed": recordedFailedCheck},
				head: `{"sha":"landed","parents":[{"sha":"before"}]}`}
			var audits []suppressedAudit
			var asked []string
			source := firstParentSource(forge, &audits)
			source.RecordedMerge = recordedMergesOf(map[string]RecordedMerge{"landed": {State: test.state}}, &asked)
			source.MergeCommitState = func(context.Context, string, string, time.Time) (MergeState, string, error) {
				return test.state, "task", nil
			}
			read, err := source.Observations(t.Context(), ReadFrom{Since: time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(asked, []string{"landed"}) {
				t.Fatalf("records read for %v, want the landed commit once", asked)
			}
			if got := forge.requested("/check-runs"); got != test.checkReads {
				t.Fatalf("check reads=%d want %d", got, test.checkReads)
			}
			if got := forge.pullLookups(); !slices.Equal(got, test.lookups) {
				t.Fatalf("pull request lookups=%v want %v", got, test.lookups)
			}
			if got := observedOccurrences(read.Observations); !slices.Equal(got, append([]string{}, test.observations...)) {
				t.Fatalf("observations=%v want %v", got, test.observations)
			}
			if read.NextTip != test.tip {
				t.Fatalf("next tip=%q want %q", read.NextTip, test.tip)
			}
		})
	}
}

// sideHistory is a base branch with a recorded merge on top of an outside
// merge. The recorded merge brought in side-b, a merge of the base branch into
// its own branch, and side-a. The outside merge brought in other-a. Both merges
// reach shared.
func sideHistory() *firstParentForge {
	merged := `[{"number":7,"html_url":"https://example/pull/7","merged_at":"2026-11-05T12:00:00Z","head":{"ref":"outside","sha":"other-a"}}]`
	return &firstParentForge{
		commits: []string{
			listedCommit("landed", "Merge the task", "outside", "side-b"),
			listedCommit("side-b", "Merge main into the task", "side-a", "outside"),
			listedCommit("outside", "Merge from outside", "before", "other-a"),
			listedCommit("side-a", "work", "shared", "unlisted"),
			listedCommit("other-a", "outside work", "shared"),
			listedCommit("shared", "shared work", "before"),
		},
		head:   `{"sha":"landed","parents":[{"sha":"outside"},{"sha":"side-b"}]}`,
		pulls:  map[string]string{"outside": merged, "other-a": merged},
		checks: map[string]string{"landed": `[{"check_runs":[]}]`},
	}
}

// A recorded merge covers the commits that it alone brought in, and no other.
// The outside merge, its own commits, and a commit that both merges reach keep
// their lookup, and a failure of that lookup still fails the read. Every side
// commit keeps its audit.
func TestRecordedSides(t *testing.T) {
	recorded := map[string]RecordedMerge{"landed": {State: MergeRecorded}}
	run := func(t *testing.T, forge *firstParentForge, table map[string]RecordedMerge) (Read, []suppressedAudit, []string, error) {
		t.Helper()
		var audits []suppressedAudit
		var asked []string
		source := firstParentSource(forge, &audits)
		source.RecordedMerge = recordedMergesOf(table, &asked)
		read, err := source.Observations(t.Context(), ReadFrom{})
		return read, audits, asked, err
	}

	forge := sideHistory()
	read, audits, asked, err := run(t, forge, recorded)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(asked, []string{"landed", "outside"}) {
		t.Fatalf("records read for %v, want only the base branch's own commits", asked)
	}
	if got, want := forge.pullLookups(), []string{"outside", "other-a", "shared"}; !slices.Equal(got, want) {
		t.Fatalf("pull request lookups=%v want %v", got, want)
	}
	if got, want := observedOccurrences(read.Observations), []string{"external_pr_merge:pr:7"}; !slices.Equal(got, want) {
		t.Fatalf("observations=%v want %v", got, want)
	}
	var sides []string
	for _, audit := range audits {
		if audit.reason == "outside_first_parent" {
			sides = append(sides, audit.sha)
		}
	}
	if want := []string{"side-b", "side-a", "other-a", "shared"}; !slices.Equal(sides, want) {
		t.Fatalf("audited side commits=%v want %v", sides, want)
	}

	// The merge can carry the merge of another task, so its commits stay
	// looked up while the merge itself is still proved.
	forge = sideHistory()
	if _, _, _, err = run(t, forge, map[string]RecordedMerge{"landed": {State: MergeRecorded, LookUpSides: true}}); err != nil {
		t.Fatal(err)
	}
	if got, want := forge.pullLookups(), []string{"side-b", "outside", "side-a", "other-a", "shared"}; !slices.Equal(got, want) {
		t.Fatalf("pull request lookups with kept sides=%v want %v", got, want)
	}

	// A failed lookup of a commit that the recorded merge doesn't cover fails
	// the read. The same failure on a covered commit is never met.
	for sha, fails := range map[string]bool{"other-a": true, "side-a": false} {
		forge = sideHistory()
		var audits []suppressedAudit
		var asked []string
		source := firstParentSource(forge, &audits)
		source.RecordedMerge = recordedMergesOf(recorded, &asked)
		sentinel := errors.New("lookup refused")
		source.Run = func(ctx context.Context, args ...string) ([]byte, error) {
			if strings.HasSuffix(args[3], "/commits/"+sha+"/pulls") {
				return nil, sentinel
			}
			return forge.run(ctx, args...)
		}
		if _, err = source.Observations(t.Context(), ReadFrom{}); errors.Is(err, sentinel) != fails || !fails && err != nil {
			t.Fatalf("failed lookup of %s: err=%v, want a failed read=%t", sha, err, fails)
		}
	}
}

// Changes that bypassed Conveyor are observed exactly as without the records: a
// direct push, an outside merge, and a revert next to a recorded merge keep
// their whole observations, with their file lists.
func TestRecordedMixed(t *testing.T) {
	history := func() *firstParentForge {
		return &firstParentForge{
			commits: []string{
				listedCommit("reverted", `Revert "work"`, "pushed"),
				listedCommit("pushed", "typed on main", "landed"),
				listedCommit("landed", "Merge the task", "outside", "side"),
				listedCommit("side", "work", "outside"),
				listedCommit("outside", "Merge from outside", "before", "other"),
				listedCommit("other", "outside work", "before"),
			},
			head: `{"sha":"reverted","parents":[{"sha":"pushed"}]}`,
			pulls: map[string]string{
				"outside": `[{"number":7,"html_url":"https://example/pull/7","merged_at":"2026-11-05T12:00:00Z","head":{"ref":"outside","sha":"other"}}]`,
				"landed":  `[{"number":8,"html_url":"https://example/pull/8","merged_at":"2026-11-05T12:00:00Z","head":{"ref":"conveyor/task-a","sha":"side"}}]`,
			},
			checks: map[string]string{"landed": recordedFailedCheck},
		}
	}
	// Without the records, the same merge is matched through its pull request.
	matched := func(forge *firstParentForge) GitHubSource {
		var audits []suppressedAudit
		source := firstParentSource(forge, &audits)
		source.ResolveTask = func(_ context.Context, ref string, _ int) (string, bool, error) {
			return "task-a", ref == "conveyor/task-a", nil
		}
		source.MergeCommitState = func(_ context.Context, _, sha string, _ time.Time) (MergeState, string, error) {
			if sha == "landed" {
				return MergeRecorded, "task-a", nil
			}
			return MergeNone, "", nil
		}
		return source
	}
	before, after := history(), history()
	want, err := matched(before).Observations(t.Context(), ReadFrom{})
	if err != nil {
		t.Fatal(err)
	}
	source := matched(after)
	var asked []string
	source.RecordedMerge = recordedMergesOf(map[string]RecordedMerge{"landed": {State: MergeRecorded}}, &asked)
	got, err := source.Observations(t.Context(), ReadFrom{})
	if err != nil {
		t.Fatal(err)
	}
	bypassing := []string{"direct_push:pushed", "external_pr_merge:pr:7", "revert:reverted"}
	changes := func(read Read) []Observation {
		return slices.DeleteFunc(slices.Clone(read.Observations), func(o Observation) bool { return o.Kind == PostMergeFailure })
	}
	if occurrences := observedOccurrences(changes(want)); !slices.Equal(occurrences, bypassing) {
		t.Fatalf("the control observed %v want %v", occurrences, bypassing)
	}
	if !reflect.DeepEqual(changes(got), changes(want)) {
		t.Fatalf("observations with the records:\n%+v\nwant\n%+v", changes(got), changes(want))
	}
	for _, observation := range changes(got) {
		if !slices.Equal(observation.ChangedPaths, []string{"internal/monitor/types.go"}) {
			t.Fatalf("%s changed paths=%v", observation.OccurrenceID, observation.ChangedPaths)
		}
	}
	if occurrences := observedOccurrences(got.Observations); !slices.Contains(occurrences, "post_merge_failure:commit:landed:attempt:1") {
		t.Fatalf("the recorded merge's failed check is missing: %v", occurrences)
	}
	if lookups := after.pullLookups(); slices.Contains(lookups, "landed") || slices.Contains(lookups, "side") || !slices.Contains(before.pullLookups(), "side") {
		t.Fatalf("lookups with the records=%v, without=%v", lookups, before.pullLookups())
	}
}

// A record that cannot be read fails the read before any pull request lookup.
// The next read, with the record back, succeeds.
func TestRecordedReadError(t *testing.T) {
	sentinel := errors.New("store unavailable")
	failing := true
	forge := sideHistory()
	var audits []suppressedAudit
	source := firstParentSource(forge, &audits)
	source.RecordedMerge = func(_ context.Context, sha string, _ time.Time) (RecordedMerge, error) {
		if failing && sha == "outside" {
			return RecordedMerge{}, sentinel
		}
		return RecordedMerge{State: MergeRecorded}, nil
	}
	read, err := source.Observations(t.Context(), ReadFrom{})
	if !errors.Is(err, sentinel) || len(read.Observations) != 0 || read.NextTip != "" {
		t.Fatalf("read=%+v err=%v, want a failed read", read, err)
	}
	if lookups := forge.pullLookups(); len(lookups) != 0 || len(audits) != 0 {
		t.Fatalf("lookups=%v audits=%v after a failed record read", lookups, audits)
	}
	failing = false
	forge.checks["outside"] = `[{"check_runs":[]}]`
	if _, err = source.Observations(t.Context(), ReadFrom{}); err != nil {
		t.Fatal(fmt.Errorf("the readable record: %w", err))
	}
	if forge.requested("/check-runs") != 2 {
		t.Fatalf("check reads=%d, want one for each recorded merge", forge.requested("/check-runs"))
	}
}
