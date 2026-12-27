package monitor

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// windowObservations reads as a repository with no stored tip does, answering
// the branch-head read that precedes every window listing.
func windowObservations(ctx context.Context, source GitHubSource, since time.Time) ([]Observation, error) {
	if run := source.Run; run != nil {
		source.Run = func(ctx context.Context, args ...string) ([]byte, error) {
			if len(args) > 3 && args[3] == "repos/"+source.GitHubSlug+"/commits/"+source.Base {
				return []byte(`{"sha":"window-head"}`), nil
			}
			return run(ctx, args...)
		}
	}
	read, err := source.Observations(ctx, ReadFrom{Since: since})
	return read.Observations, err
}

func resolvePrefixID(_ context.Context, headRef string, _ int) (string, bool, error) {
	id, ok := strings.CutPrefix(headRef, "conveyor/task-")
	return id, ok && id != "", nil
}

func TestGitHubSourceClassifiesLineageFailuresAndOutsideChanges(t *testing.T) {
	suppressed := 0
	source := GitHubSource{
		WorkspaceID: "demo", Repository: "conveyor", GitHubSlug: "acme/conveyor", Base: "main",
		ResolveTask: resolvePrefixID,
		ReconcileMerged: func(_ context.Context, id string, pr githubtrigger.PullRequest) (bool, error) {
			return id == "known" && pr.Number == 1 && pr.HeadSHA == "known-head", nil
		},
		Run: func(_ context.Context, args ...string) ([]byte, error) {
			path := strings.Join(args, " ")
			switch {
			case strings.Contains(path, "/commits -f"):
				return []byte(`[
{"sha":"known-sha","html_url":"https://example/known","commit":{"message":"merge","committer":{"date":"2026-07-28T10:00:00Z"}}},
{"sha":"push-sha","html_url":"https://example/push","commit":{"message":"manual","committer":{"date":"2026-07-28T10:01:00Z"}}},
{"sha":"pr-sha","html_url":"https://example/pr-sha","commit":{"message":"feature","committer":{"date":"2026-07-28T10:02:00Z"}}},
{"sha":"pr-sha-2","html_url":"https://example/pr-sha-2","commit":{"message":"feature part 2","committer":{"date":"2026-07-28T10:02:30Z"}}},
{"sha":"masquerade-sha","html_url":"https://example/masquerade","commit":{"message":"external","committer":{"date":"2026-07-28T10:03:00Z"}}},
{"sha":"revert-sha","html_url":"https://example/revert","commit":{"message":"Revert \"bad\"","committer":{"date":"2026-07-28T10:03:00Z"}}}
]`), nil
			case strings.Contains(path, "/pulls/1"):
				return []byte(`{"number":1,"html_url":"https://example/pr/1","merged_at":"2026-07-28T09:00:00Z","merged_by":{"login":"operator"},"merge_commit_sha":"known-sha","head":{"ref":"conveyor/task-known","sha":"known-head"}}`), nil
			case strings.Contains(path, "known-sha/pulls"):
				return []byte(`[{"number":1,"html_url":"https://example/pr/1","merged_at":"2026-07-28T09:00:00Z","head":{"ref":"conveyor/task-known","sha":"known-head"}}]`), nil
			case strings.Contains(path, "known-sha/check-runs"):
				return []byte(`[{"check_runs":[{"id":77,"name":"unit","html_url":"https://example/check/77","status":"completed","conclusion":"failure","run_attempt":2},{"id":78,"html_url":"https://example/check/78","status":"completed","conclusion":"success","run_attempt":1}]}]`), nil
			case strings.Contains(path, "pr-sha/pulls"), strings.Contains(path, "pr-sha-2/pulls"):
				return []byte(`[{"number":2,"html_url":"https://example/pr/2","merged_at":"2026-07-28T09:00:00Z","head":{"ref":"external","sha":"external-head"}}]`), nil
			case strings.Contains(path, "/pulls/3"):
				return []byte(`{"number":3,"html_url":"https://example/pr/3","merged_at":"2026-07-28T09:00:00Z","merged_by":{"login":"operator"},"merge_commit_sha":"masquerade-sha","head":{"ref":"conveyor/task-known","sha":"unrecorded-head"}}`), nil
			case strings.Contains(path, "masquerade-sha/pulls"):
				return []byte(`[{"number":3,"html_url":"https://example/pr/3","merged_at":"2026-07-28T09:00:00Z","head":{"ref":"conveyor/task-known","sha":"unrecorded-head"}}]`), nil
			case strings.Contains(path, "/pulls"):
				return []byte(`[]`), nil
			default:
				return nil, fmt.Errorf("unexpected args %v", args)
			}
		},
		OnSuppressed: func(context.Context, map[string]any) error { suppressed++; return nil },
	}
	observations, err := windowObservations(context.Background(), source, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(observations) != 5 {
		t.Fatalf("observations=%+v", observations)
	}
	if suppressed != 1 {
		t.Fatalf("suppressed=%d", suppressed)
	}
	got := map[string]SignalKind{}
	for _, observation := range observations {
		got[observation.OccurrenceID] = observation.Kind
	}
	want := map[string]SignalKind{
		"commit:known-sha:attempt:2": PostMergeFailure,
		"push-sha":                   DirectPush,
		"pr:2":                       ExternalPRMerge,
		"pr:3":                       ExternalPRMerge,
		"revert-sha":                 Revert,
	}
	for occurrence, kind := range want {
		if got[occurrence] != kind {
			t.Fatalf("occurrence %s kind=%s want=%s; all=%+v", occurrence, got[occurrence], kind, observations)
		}
	}
	for _, observation := range observations {
		if observation.Kind == PostMergeFailure {
			if observation.CommitSHA != "known-sha" || !strings.Contains(observation.Context["failed_check_runs"], "unit (check run 77)") {
				t.Fatalf("failed check observation=%+v", observation)
			}
		}
	}
}

func TestGitHubSourceSuppressesNonActionableCheckConclusions(t *testing.T) {
	for _, conclusion := range []string{"cancelled", "skipped", "neutral", "stale", "action_required", "success"} {
		t.Run(conclusion, func(t *testing.T) {
			source := lineagedCheckSource(fmt.Sprintf(`[{"check_runs":[{"id":77,"name":"ci","html_url":"https://example/check/77","status":"completed","conclusion":%q,"run_attempt":1}]}]`, conclusion))
			observations, err := windowObservations(context.Background(), source, time.Now().Add(-time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			if conclusion == "success" {
				if len(observations) != 1 || !observations[0].RecoveryObserved {
					t.Fatalf("success did not produce recovery observation: %+v", observations)
				}
				return
			}
			if len(observations) != 0 {
				t.Fatalf("conclusion %q produced observations %+v", conclusion, observations)
			}
		})
	}
}

func TestGitHubSourceAggregatesFailedChecksPerCommitAttempt(t *testing.T) {
	source := lineagedCheckSource(`[{"check_runs":[
{"id":22,"name":"integration","html_url":"https://example/check/22","status":"completed","conclusion":"timed_out","run_attempt":0},
{"id":11,"name":"unit","html_url":"https://example/check/11","status":"completed","conclusion":"failure","run_attempt":1},
{"id":33,"name":"retry","html_url":"https://example/check/33","status":"completed","conclusion":"failure","run_attempt":2}
]}]`)

	first, err := windowObservations(context.Background(), source, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	second, err := windowObservations(context.Background(), source, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 2 || len(second) != 2 {
		t.Fatalf("first=%+v second=%+v", first, second)
	}
	if first[0].OccurrenceID != "commit:known-sha:attempt:1" || second[0].OccurrenceID != first[0].OccurrenceID ||
		first[1].OccurrenceID != "commit:known-sha:attempt:2" {
		t.Fatalf("occurrences first=%+v second=%+v", first, second)
	}
	if first[0].CheckRunID != "11,22" || first[0].SourceURL != "https://example/check/11" {
		t.Fatalf("aggregate=%+v", first[0])
	}
	if first[0].IntakeKey() == first[1].IntakeKey() || first[0].Identity() == first[1].Identity() {
		t.Fatalf("attempt identity/grouping first=%+v", first)
	}
	detail := first[0].Context["failed_check_runs"]
	if !strings.Contains(detail, "unit (check run 11)") || !strings.Contains(detail, "integration (check run 22)") {
		t.Fatalf("failed check detail=%q", detail)
	}
}

func TestGitHubSourceEmitsRecoveryForGreenLineagedMerge(t *testing.T) {
	source := lineagedCheckSource(`[{"check_runs":[{"id":77,"name":"ci","html_url":"https://example/check/77","status":"completed","conclusion":"success","run_attempt":1}]}]`)
	observations, err := windowObservations(context.Background(), source, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(observations) != 1 || !observations[0].RecoveryObserved ||
		observations[0].Kind != PostMergeFailure || observations[0].CommitSHA != "known-sha" {
		t.Fatalf("recovery observations=%+v", observations)
	}
}

func TestGitHubSourceSuppressesFirstParentEmptyDirectPush(t *testing.T) {
	source := GitHubSource{
		WorkspaceID: "demo", Repository: "conveyor", GitHubSlug: "acme/conveyor", Base: "main",
		Run: func(_ context.Context, args ...string) ([]byte, error) {
			path := strings.Join(args, " ")
			switch {
			case strings.Contains(path, "/commits -f"):
				return []byte(`[
{"sha":"content-push","html_url":"https://example/content","parents":[{"sha":"empty-merge"}],"commit":{"message":"manual","committer":{"date":"2026-07-28T10:01:00Z"}}},
{"sha":"empty-merge","html_url":"https://example/empty","parents":[{"sha":"parent-a"},{"sha":"parent-b"}],"commit":{"message":"Merge main","committer":{"date":"2026-07-28T10:00:00Z"}}}
]`), nil
			case strings.Contains(path, "/pulls"):
				return []byte(`[]`), nil
			case strings.Contains(path, "compare/parent-a...empty-merge"):
				return []byte(`{"files":[]}`), nil
			case strings.Contains(path, "compare/empty-merge...content-push"):
				return []byte(`{"files":[{"filename":"internal/monitor/types.go"}]}`), nil
			default:
				return nil, fmt.Errorf("unexpected args %v", args)
			}
		},
	}
	observations, err := windowObservations(context.Background(), source, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(observations) != 1 || observations[0].Kind != DirectPush || observations[0].CommitSHA != "content-push" {
		t.Fatalf("observations=%+v", observations)
	}
	if strings.Join(observations[0].ChangedPaths, ",") != "internal/monitor/types.go" {
		t.Fatalf("comparison paths were discarded: %+v", observations[0])
	}
}

// External pull-request merges and reverts carry the observed base-branch
// commit's first-parent paths, so governed-scope evaluation can raise document
// drift for them (req-260811-228be6 AC-4.3; component-monitor-drift). An empty
// comparison keeps the repository observation without document paths; only an
// empty direct push is suppressed.
func TestGitHubSourceCarriesFirstParentPathsForExternalMergesAndReverts(t *testing.T) {
	compared := map[string]int{}
	suppressed := 0
	source := GitHubSource{
		WorkspaceID: "demo", Repository: "conveyor", GitHubSlug: "acme/conveyor", Base: "main",
		ResolveTask: resolvePrefixID,
		Run: func(_ context.Context, args ...string) ([]byte, error) {
			path := strings.Join(args, " ")
			switch {
			case strings.Contains(path, "/commits -f"):
				return []byte(`[
{"sha":"empty-revert","html_url":"https://example/empty-revert","parents":[{"sha":"empty-external"}],"commit":{"message":"revert nothing","committer":{"date":"2026-07-28T10:03:00Z"}}},
{"sha":"empty-external","html_url":"https://example/empty-external","parents":[{"sha":"revert-commit"},{"sha":"other-head"}],"commit":{"message":"Merge pull request #8","committer":{"date":"2026-07-28T10:02:00Z"}}},
{"sha":"revert-commit","html_url":"https://example/revert","parents":[{"sha":"external-merge"}],"commit":{"message":"Revert \"feature\"","committer":{"date":"2026-07-28T10:01:00Z"}}},
{"sha":"external-merge","html_url":"https://example/external","parents":[{"sha":"main-before"},{"sha":"external-head"}],"commit":{"message":"Merge pull request #7","committer":{"date":"2026-07-28T10:00:00Z"}}}
]`), nil
			case strings.Contains(path, "external-merge/pulls"):
				return []byte(`[{"number":7,"html_url":"https://example/pr/7","merged_at":"2026-07-28T09:59:00Z","head":{"ref":"feature","sha":"external-head"}}]`), nil
			case strings.Contains(path, "empty-external/pulls"):
				return []byte(`[{"number":8,"html_url":"https://example/pr/8","merged_at":"2026-07-28T10:01:30Z","head":{"ref":"other","sha":"other-head"}}]`), nil
			case strings.Contains(path, "/pulls"):
				return []byte(`[]`), nil
			case strings.Contains(path, "compare/main-before...external-merge"):
				compared["external-merge"]++
				return []byte(`{"files":[{"filename":"internal/monitor/types.go"},{"filename":"docs/new.md","previous_filename":"docs/old.md"}]}`), nil
			case strings.Contains(path, "compare/external-merge...revert-commit"):
				compared["revert-commit"]++
				return []byte(`{"files":[{"filename":"internal/monitor/types.go"}]}`), nil
			case strings.Contains(path, "compare/revert-commit...empty-external"):
				compared["empty-external"]++
				return []byte(`{"files":[]}`), nil
			case strings.Contains(path, "compare/empty-external...empty-revert"):
				compared["empty-revert"]++
				return []byte(`{"files":[]}`), nil
			default:
				return nil, fmt.Errorf("unexpected args %v", args)
			}
		},
		OnSuppressed: func(context.Context, map[string]any) error { suppressed++; return nil },
	}
	observations, err := windowObservations(context.Background(), source, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if suppressed != 0 || len(observations) != 4 {
		t.Fatalf("suppressed=%d observations=%+v", suppressed, observations)
	}
	want := map[string]struct {
		kind  SignalKind
		paths string
	}{
		"pr:7":          {ExternalPRMerge, "docs/new.md,docs/old.md,internal/monitor/types.go"},
		"revert-commit": {Revert, "internal/monitor/types.go"},
		"pr:8":          {ExternalPRMerge, ""},
		"empty-revert":  {Revert, ""},
	}
	for _, observation := range observations {
		expected, ok := want[observation.OccurrenceID]
		if !ok || observation.Kind != expected.kind || strings.Join(observation.ChangedPaths, ",") != expected.paths {
			t.Fatalf("observation %s = %+v; want %+v", observation.OccurrenceID, observation, expected)
		}
	}
	for _, sha := range []string{"external-merge", "revert-commit", "empty-external", "empty-revert"} {
		if compared[sha] != 1 {
			t.Fatalf("first-parent comparison for %s ran %d times", sha, compared[sha])
		}
	}
}

// A failed first-parent comparison for an external merge or revert aborts the
// poll with the categorized forge error instead of reporting a complete
// observation without document paths.
func TestGitHubSourceExternalMergeComparisonFailsClosed(t *testing.T) {
	for _, test := range []struct {
		name, message, pulls string
	}{
		{name: "external merge", message: "Merge pull request #9", pulls: `[{"number":9,"html_url":"https://example/pr/9","merged_at":"2026-07-28T09:59:00Z","head":{"ref":"feature","sha":"feature-head"}}]`},
		{name: "revert", message: "Revert \"feature\"", pulls: `[]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := GitHubSource{
				WorkspaceID: "demo", Repository: "conveyor", GitHubSlug: "acme/conveyor", Base: "main", ResolveTask: resolvePrefixID,
				Run: func(_ context.Context, args ...string) ([]byte, error) {
					path := strings.Join(args, " ")
					switch {
					case strings.Contains(path, "/commits -f"):
						return []byte(fmt.Sprintf(`[{"sha":"observed","html_url":"https://example/observed","parents":[{"sha":"parent"}],"commit":{"message":%q,"committer":{"date":"2026-07-28T10:00:00Z"}}}]`, test.message)), nil
					case strings.Contains(path, "/pulls"):
						return []byte(test.pulls), nil
					case strings.Contains(path, "compare/parent...observed"):
						return []byte(`{}`), nil
					default:
						return nil, fmt.Errorf("unexpected args %v", args)
					}
				},
			}
			observations, err := windowObservations(context.Background(), source, time.Now().Add(-time.Hour))
			if err == nil || githubtrigger.ErrorCategory(err) != githubtrigger.ForgeResponse || len(observations) != 0 {
				t.Fatalf("incomplete comparison accepted: observations=%+v err=%v", observations, err)
			}
		})
	}
}

func TestGitHubSourceFirstParentPathsFailClosed(t *testing.T) {
	limitFiles := make([]map[string]string, 300)
	limitPaths := make([]string, 300)
	for i := range limitFiles {
		limitPaths[i] = fmt.Sprintf("file-%d.md", i)
		limitFiles[i] = map[string]string{"filename": limitPaths[i]}
	}
	sort.Strings(limitPaths)
	limit, err := json.Marshal(map[string]any{"files": limitFiles})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, response, want string
		invalid              bool
		incomplete           string
		listed               int
	}{
		{name: "empty", response: `{"files":[]}`},
		{name: "rename and duplicates", response: `{"files":[{"filename":"docs/intro.md","previous_filename":"README.md"},{"filename":"docs/intro.md"}]}`, want: "README.md,docs/intro.md"},
		{name: "missing files", response: `{}`, invalid: true},
		{name: "null files", response: `{"files":null}`, invalid: true},
		{name: "non-array files", response: `{"files":{}}`, invalid: true},
		{name: "missing filename", response: `{"files":[{}]}`, incomplete: PathsInvalidFilename, listed: 1},
		{name: "invalid filename", response: `{"files":[{"filename":"../README.md"},{"filename":"docs/kept.md"}]}`, want: "docs/kept.md", incomplete: PathsInvalidFilename, listed: 2},
		{name: "invalid previous filename", response: `{"files":[{"filename":"README.md","previous_filename":"/etc/file"}]}`, want: "README.md", incomplete: PathsInvalidFilename, listed: 1},
		{name: "ambiguous limit", response: string(limit), want: strings.Join(limitPaths, ","), incomplete: PathsFileLimit, listed: 300},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := GitHubSource{GitHubSlug: "kidus-tiliksew/conveyor", Base: "main", Run: func(_ context.Context, args ...string) ([]byte, error) {
				if strings.Join(args, " ") != "api --method GET repos/kidus-tiliksew/conveyor/compare/parent...head -H Accept: application/vnd.github+json" {
					t.Fatalf("unexpected comparison request: %v", args)
				}
				return []byte(test.response), nil
			}}
			changed, err := source.pathsFromFirstParent(context.Background(), "parent", "head")
			if test.invalid {
				if err == nil || githubtrigger.ErrorCategory(err) != githubtrigger.ForgeResponse || len(changed.paths) != 0 {
					t.Fatalf("missing file list accepted: changed=%+v err=%v", changed, err)
				}
				return
			}
			if err != nil || strings.Join(changed.paths, ",") != test.want || changed.incomplete != test.incomplete {
				t.Fatalf("changed=%+v err=%v want=%s incomplete=%q", changed, err, test.want, test.incomplete)
			}
			if test.listed != 0 && changed.listed != test.listed {
				t.Fatalf("listed=%d want=%d", changed.listed, test.listed)
			}
		})
	}
}

func lineagedCheckSource(checks string) GitHubSource {
	return GitHubSource{
		WorkspaceID: "demo", Repository: "conveyor", GitHubSlug: "acme/conveyor", Base: "main",
		ResolveTask: resolvePrefixID,
		ReconcileMerged: func(_ context.Context, id string, pr githubtrigger.PullRequest) (bool, error) {
			return id == "known" && pr.Number == 1 && pr.HeadSHA == "known-head", nil
		},
		Run: func(_ context.Context, args ...string) ([]byte, error) {
			path := strings.Join(args, " ")
			switch {
			case strings.Contains(path, "/commits -f"):
				return []byte(`[{"sha":"known-sha","html_url":"https://example/known","commit":{"message":"merge","committer":{"date":"2026-07-28T10:00:00Z"}}}]`), nil
			case strings.Contains(path, "/pulls/1"):
				return []byte(`{"number":1,"html_url":"https://example/pr/1","merged_at":"2026-07-28T09:00:00Z","merged_by":{"login":"operator"},"merge_commit_sha":"known-sha","head":{"ref":"conveyor/task-known","sha":"known-head"}}`), nil
			case strings.Contains(path, "known-sha/pulls"):
				return []byte(`[{"number":1,"html_url":"https://example/pr/1","merged_at":"2026-07-28T09:00:00Z","head":{"ref":"conveyor/task-known","sha":"known-head"}}]`), nil
			case strings.Contains(path, "known-sha/check-runs"):
				return []byte(checks), nil
			default:
				return nil, fmt.Errorf("unexpected args %v", args)
			}
		},
	}
}

func TestFetchGitHubHintsPinsRevisionAndFailsClosed(t *testing.T) {
	document := []byte("version: 1\ntriage_areas: [control-plane]\n")
	var called string
	hints, err := FetchGitHubHints(context.Background(), "acme/conveyor", "deadbeef",
		func(_ context.Context, args ...string) ([]byte, error) {
			called = strings.Join(args, " ")
			return []byte(fmt.Sprintf(`{"encoding":"base64","content":%q}`,
				base64.StdEncoding.EncodeToString(document))), nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(called, "ref=deadbeef") || hints == nil ||
		hints.Revision != "deadbeef" || hints.Fingerprint == "" {
		t.Fatalf("called=%q hints=%+v", called, hints)
	}

	missing, err := FetchGitHubHints(context.Background(), "acme/conveyor", "deadbeef",
		func(context.Context, ...string) ([]byte, error) {
			return nil, fmt.Errorf("HTTP 404: not found")
		})
	if err != nil || missing != nil {
		t.Fatalf("missing=%+v err=%v", missing, err)
	}

	if _, err = FetchGitHubHints(context.Background(), "acme/conveyor", "deadbeef",
		func(context.Context, ...string) ([]byte, error) {
			unsafe := base64.StdEncoding.EncodeToString([]byte("version: 1\ntools: [shell]\n"))
			return []byte(fmt.Sprintf(`{"encoding":"base64","content":%q}`, unsafe)), nil
		}); err == nil {
		t.Fatal("unsafe capability grant was accepted")
	}
}

func TestRecordedLineageRejectsUnrelatedRepositoryAndUnrecordedHead(t *testing.T) {
	task := core.Task{
		ID: "known", Repo: "other", Branch: "conveyor/task-known",
		GitHub: &core.GitHubLifecycle{Repository: "acme/other"},
	}
	events := []core.Event{{
		Kind: "pull_request.opened",
		Payload: core.JSONPayload(map[string]any{
			"number": 3, "head_sha": "recorded-head",
		}),
	}}
	if RecordedLineage(task, events, "conveyor", "acme/conveyor", "known", task.Branch, 3, "recorded-head") {
		t.Fatal("unrelated repository task was accepted as Conveyor lineage")
	}
	task.Repo, task.GitHub.Repository = "conveyor", "acme/conveyor"
	if RecordedLineage(task, events, "conveyor", "acme/conveyor", "known", task.Branch, 3, "unrecorded-head") {
		t.Fatal("unrecorded pull-request head was accepted as Conveyor lineage")
	}
	if !RecordedLineage(task, events, "conveyor", "acme/conveyor", "known", task.Branch, 3, "recorded-head") {
		t.Fatal("recorded repository, pull request, and head were not accepted")
	}
	task.Branch = "feature/from-ide"
	if RecordedLineage(task, events, "conveyor", "acme/conveyor", "known", "conveyor/task-known", 3, "recorded-head") {
		t.Fatal("retired default name after attach-away was accepted as lineage")
	}
	if !RecordedLineage(task, events, "conveyor", "acme/conveyor", "known", "feature/from-ide", 3, "recorded-head") {
		t.Fatal("custom assigned branch with recorded PR was not accepted")
	}
}

// A head Conveyor recorded for the pull request after it moved is lineage;
// an approval never vouches for an older or foreign pull request
// (component-submission-merge "Observed merges"; AC-4.3).
func TestRecordedLineageAcceptsHeadsConveyorRecordedForThePullRequest(t *testing.T) {
	opened := func(number int, head string) core.Event {
		return core.Event{Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"repository": "acme/app", "number": number, "head_sha": head})}
	}
	merge := func(kind, repository string, number int, head string) core.Event {
		return core.Event{Kind: kind, Payload: core.JSONPayload(map[string]any{"repository": repository, "pull_request": number, "head_sha": head, "merge_commit_sha": "landed"})}
	}
	base := core.Task{ID: "t", Repo: "app", Branch: "conveyor/t", GitHub: &core.GitHubLifecycle{Repository: "acme/app"}}
	approved := base
	approved.ApprovedHeadSHA, approved.ReviewedHeadSHA = "approved", "reviewed"
	cases := []struct {
		name   string
		task   core.Task
		events []core.Event
		branch string
		number int
		head   string
		want   bool
	}{
		{"opened head", base, []core.Event{opened(12, "a")}, "conveyor/t", 12, "a", true},
		{"merge.confirmed head", base, []core.Event{opened(12, "a"), merge("merge.confirmed", "acme/app", 12, "b")}, "conveyor/t", 12, "b", true},
		{"merge.reconciled head", base, []core.Event{opened(12, "a"), merge("merge.reconciled", "acme/app", 12, "b")}, "conveyor/t", 12, "b", true},
		{"approved head on latest PR", approved, []core.Event{opened(11, "a"), opened(12, "c")}, "conveyor/t", 12, "approved", true},
		{"reviewed head on latest PR", approved, []core.Event{opened(12, "a")}, "conveyor/t", 12, "reviewed", true},
		{"approved head on older PR", approved, []core.Event{opened(11, "a"), opened(12, "c")}, "conveyor/t", 11, "approved", false},
		{"approved head on foreign latest PR", approved, []core.Event{opened(12, "a"), {Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"repository": "acme/other", "number": 13, "head_sha": "x"})}}, "conveyor/t", 12, "approved", true},
		{"approved head without opened PR", approved, []core.Event{merge("merge.confirmed", "acme/app", 12, "b")}, "conveyor/t", 12, "approved", false},
		{"merge event of another repository", base, []core.Event{opened(12, "a"), merge("merge.confirmed", "acme/other", 12, "b")}, "conveyor/t", 12, "b", false},
		{"merge event of another PR", base, []core.Event{opened(12, "a"), merge("merge.reconciled", "acme/app", 13, "b")}, "conveyor/t", 12, "b", false},
		{"merge event of another kind", base, []core.Event{opened(12, "a"), merge("merge.requested", "acme/app", 12, "b")}, "conveyor/t", 12, "b", false},
		{"unrecorded head", approved, []core.Event{opened(12, "a"), merge("merge.confirmed", "acme/app", 12, "b")}, "conveyor/t", 12, "c", false},
		{"empty head", base, []core.Event{opened(12, "")}, "conveyor/t", 12, "", false},
		{"empty head with empty approval", base, []core.Event{opened(12, "a")}, "conveyor/t", 12, " ", false},
		{"branch that is not Task.Branch", approved, []core.Event{opened(12, "a")}, "conveyor/other", 12, "a", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RecordedLineage(tc.task, tc.events, "app", "acme/app", "t", tc.branch, tc.number, tc.head); got != tc.want {
				t.Fatalf("RecordedLineage=%t, want %t", got, tc.want)
			}
		})
	}
}

// RecordedPullRequestHead is also called without RecordedLineage's guards
// (261013-9f494b): an empty head and an unrecorded pull request never match.
func TestRecordedPullRequestHeadRejectsEmptyHeadAndUnrecordedPullRequest(t *testing.T) {
	task := core.Task{ID: "t"}
	opened := []core.Event{{Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"repository": "acme/app", "number": 12, "head_sha": "a"})}}
	if RecordedPullRequestHead(task, opened, "acme/app", 12, "") {
		t.Fatal("empty head matched an empty approved head")
	}
	if RecordedPullRequestHead(task, nil, "acme/app", 0, "") || RecordedPullRequestHead(core.Task{ApprovedHeadSHA: "x"}, nil, "acme/app", 0, "x") {
		t.Fatal("approved head vouched for a pull request Conveyor never recorded")
	}
}

func TestGitHubSourceReconcilesApprovedMergeAndKeepsUnapprovedOccurrence(t *testing.T) {
	for _, approved := range []bool{true, false} {
		t.Run(fmt.Sprint(approved), func(t *testing.T) {
			calls, compares := 0, 0
			source := GitHubSource{WorkspaceID: "demo", Repository: "repo", GitHubSlug: "org/repo", Base: "main", ResolveTask: resolvePrefixID}
			source.ReconcileMerged = func(_ context.Context, taskID string, pr githubtrigger.PullRequest) (bool, error) {
				calls++
				if taskID != "task" || pr.Number != 12 || pr.HeadSHA != "reviewed-head" || pr.MergedBy != "operator" || pr.MergeCommitSHA != "landed" || !pr.Merged {
					t.Fatalf("task=%s pull=%+v", taskID, pr)
				}
				return approved, nil
			}
			source.Run = func(_ context.Context, args ...string) ([]byte, error) {
				request := strings.Join(args, " ")
				switch {
				case strings.Contains(request, "/commits -f"):
					return []byte(`[{"sha":"landed","html_url":"https://github.com/org/repo/commit/landed","parents":[{"sha":"main-before"},{"sha":"reviewed-head"}],"commit":{"message":"merged","committer":{"date":"2026-09-10T12:00:00Z"}}}]`), nil
				case strings.Contains(request, "/pulls/12"):
					return []byte(`{"number":12,"html_url":"https://github.com/org/repo/pull/12","merged_at":"2026-09-10T12:00:00Z","merged_by":{"login":" operator "},"merge_commit_sha":" landed ","head":{"ref":"conveyor/task-task","sha":"reviewed-head"}}`), nil
				case strings.Contains(request, "/pulls"):
					return []byte(`[{"number":12,"html_url":"https://github.com/org/repo/pull/12","merged_at":"2026-09-10T12:00:00Z","merge_commit_sha":" landed ","head":{"ref":"conveyor/task-task","sha":"reviewed-head"}}]`), nil
				case strings.Contains(request, "/check-runs"):
					return []byte(`[{"check_runs":[]}]`), nil
				case strings.Contains(request, "compare/main-before...landed"):
					compares++
					return []byte(`{"files":[{"filename":"internal/monitor/types.go"}]}`), nil
				default:
					return nil, fmt.Errorf("unexpected args %v", args)
				}
			}
			observations, err := windowObservations(t.Context(), source, time.Now().Add(-time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			if calls != 1 {
				t.Fatalf("reconcile calls=%d", calls)
			}
			// An approved-head GitHub merge stays a factory merge: no
			// out-of-pipeline observation and no first-parent read
			// (req-delivery-and-forge AC-3.5). The unapproved head is an
			// external merge carrying the landed commit's first-parent paths.
			if approved && (len(observations) != 0 || compares != 0) {
				t.Fatalf("approved merge filed occurrence=%+v compares=%d", observations, compares)
			}
			if !approved && (len(observations) != 1 || observations[0].Kind != ExternalPRMerge || compares != 1 ||
				strings.Join(observations[0].ChangedPaths, ",") != "internal/monitor/types.go") {
				t.Fatalf("unapproved merge observations=%+v compares=%d", observations, compares)
			}
		})
	}
}

func TestMatchObservedTaskPrefersRecordedOwnerThenOpenBranch(t *testing.T) {
	opened := func(number int) []core.Event {
		return []core.Event{{Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"number": number, "repository": "acme/conveyor"})}}
	}
	merged := core.Task{ID: "A", Repo: "conveyor", Branch: "feature/x", State: core.TaskMerged}
	openHolder := core.Task{ID: "B", Repo: "conveyor", Branch: "feature/x", State: core.TaskRunning}
	events := map[string][]core.Event{"A": opened(4), "B": nil}
	id, ok := MatchObservedTask([]core.Task{openHolder, merged}, events, "conveyor", "acme/conveyor", "feature/x", 4)
	if !ok || id != "A" {
		t.Fatalf("recorded owner lost to open holder: id=%s ok=%t", id, ok)
	}
	openHolder.State = core.TaskRunning
	events["B"] = opened(4)
	id, ok = MatchObservedTask([]core.Task{merged, openHolder}, events, "conveyor", "acme/conveyor", "feature/x", 4)
	if !ok || id != "B" {
		t.Fatalf("both-recorded did not prefer open B: id=%s ok=%t", id, ok)
	}
	closed := core.Task{ID: "A", Repo: "conveyor", Branch: "feature/x", State: core.TaskClosed}
	id, ok = MatchObservedTask([]core.Task{closed, openHolder}, events, "conveyor", "acme/conveyor", "feature/x", 4)
	if !ok || id != "B" {
		t.Fatalf("closed A and open B both recording 4 should resolve B: id=%s ok=%t", id, ok)
	}
	otherRepo := core.Task{ID: "C", Repo: "other", Branch: "feature/x", State: core.TaskRunning, GitHub: &core.GitHubLifecycle{Repository: "acme/other"}}
	id, ok = MatchObservedTask([]core.Task{otherRepo}, map[string][]core.Event{"C": opened(4)}, "conveyor", "acme/conveyor", "feature/x", 4)
	if ok {
		t.Fatalf("sibling repository matched: %s", id)
	}
}

func TestGitHubSourceResolveTaskErrorAbortsObservations(t *testing.T) {
	source := GitHubSource{
		WorkspaceID: "demo", Repository: "conveyor", GitHubSlug: "acme/conveyor", Base: "main",
		ResolveTask: func(context.Context, string, int) (string, bool, error) {
			return "", false, fmt.Errorf("list tasks failed")
		},
		Run: func(_ context.Context, args ...string) ([]byte, error) {
			path := strings.Join(args, " ")
			switch {
			case strings.Contains(path, "/commits -f"):
				return []byte(`[{"sha":"sha","html_url":"https://example/sha","commit":{"message":"merge","committer":{"date":"2026-07-28T10:00:00Z"}}}]`), nil
			case strings.Contains(path, "/pulls"):
				return []byte(`[{"number":4,"html_url":"https://example/pr/4","merged_at":"2026-07-28T09:00:00Z","head":{"ref":"feature/x","sha":"head"}}]`), nil
			default:
				return nil, fmt.Errorf("unexpected args %v", args)
			}
		},
	}
	observations, err := windowObservations(context.Background(), source, time.Now().Add(-time.Hour))
	if err == nil || !strings.Contains(err.Error(), "list tasks failed") {
		t.Fatalf("err=%v observations=%+v", err, observations)
	}
	if observations != nil {
		t.Fatalf("emitted observations after resolve error: %+v", observations)
	}
}

func TestGitHubSourceResolverFactoryIsPollLocal(t *testing.T) {
	factories, resolutions := 0, 0
	source := GitHubSource{Repository: "repo", GitHubSlug: "org/repo", Base: "main",
		ResolveTask: func(context.Context, string, int) (string, bool, error) {
			t.Fatal("factory must take precedence")
			return "", false, nil
		},
		NewTaskResolver: func(context.Context) (TaskResolver, error) {
			factories++
			poll := factories
			return func(context.Context, string, int) (string, bool, error) {
				if poll != factories {
					t.Fatal("stale resolver reused")
				}
				resolutions++
				return "", false, nil
			}, nil
		},
		Run: func(_ context.Context, args ...string) ([]byte, error) {
			if strings.HasSuffix(args[3], "/commits") {
				return []byte(`[{"sha":"first"},{"sha":"second"}]`), nil
			}
			return []byte(`[{"number":1,"merged_at":"2026-09-23T00:00:00Z","head":{"ref":"feature/a"}},{"number":2,"merged_at":"2026-09-23T00:00:00Z","head":{"ref":"feature/b"}}]`), nil
		},
	}
	for poll := 1; poll <= 2; poll++ {
		if _, err := windowObservations(t.Context(), source, time.Time{}); err != nil {
			t.Fatal(err)
		}
		if factories != poll || resolutions != poll*4 {
			t.Fatalf("factories=%d resolutions=%d", factories, resolutions)
		}
	}
}

func commitWithPullsRun(sha, parent, message, date, pulls string) CommandRunner {
	if pulls == "" {
		pulls = "[]"
	}
	return func(_ context.Context, args ...string) ([]byte, error) {
		path := strings.Join(args, " ")
		switch {
		case strings.Contains(path, "/commits -f"):
			return []byte(fmt.Sprintf(`[{"sha":%q,"html_url":"https://example/%s","parents":[{"sha":%q}],"commit":{"message":%q,"committer":{"date":%q}}}]`, sha, sha, parent, message, date)), nil
		case strings.Contains(path, "/pulls"):
			return []byte(pulls), nil
		case strings.Contains(path, "compare/"+parent+"..."+sha):
			return []byte(`{"files":[{"filename":"internal/monitor/types.go"}]}`), nil
		default:
			return nil, fmt.Errorf("unexpected args %v", args)
		}
	}
}

func TestGitHubSourceDefersAndSuppressesInFlightAndRecordedMerges(t *testing.T) {
	committed := time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)
	externalPulls := `[{"number":12,"html_url":"https://github.com/acme/conveyor/pull/12","merged_at":"2026-10-13T12:00:00Z","head":{"ref":"feature","sha":"head"}}]`
	for _, test := range []struct {
		name   string
		state  MergeState
		taskID string
		kind   SignalKind
		pulls  string
		reason string
		want   int
	}{
		{name: "direct push in flight", state: MergeInFlight, taskID: "t1", kind: DirectPush, reason: "merge_in_flight"},
		{name: "direct push recorded", state: MergeRecorded, taskID: "t1", kind: DirectPush, reason: "conveyor_merge_recorded"},
		{name: "direct push none", state: MergeNone, kind: DirectPush, want: 1},
		{name: "external merge in flight", state: MergeInFlight, taskID: "t1", kind: ExternalPRMerge, pulls: externalPulls, reason: "merge_in_flight"},
		{name: "external merge recorded", state: MergeRecorded, taskID: "t1", kind: ExternalPRMerge, pulls: externalPulls, reason: "conveyor_merge_recorded"},
		{name: "external merge none", state: MergeNone, kind: ExternalPRMerge, pulls: externalPulls, want: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			var suppressed []string
			source := GitHubSource{
				WorkspaceID: "demo", Repository: "conveyor", GitHubSlug: "acme/conveyor", Base: "main",
				Run: commitWithPullsRun("landed", "parent", "merge", committed.Format(time.RFC3339), test.pulls),
				MergeCommitState: func(_ context.Context, repository, sha string, at time.Time) (MergeState, string, error) {
					if repository != "acme/conveyor" || sha != "landed" || !at.Equal(committed) {
						t.Fatalf("repository=%s sha=%s at=%s", repository, sha, at)
					}
					return test.state, test.taskID, nil
				},
				OnSuppressed: func(_ context.Context, payload map[string]any) error {
					reason, _ := payload["reason"].(string)
					suppressed = append(suppressed, reason)
					return nil
				},
			}
			observations, err := windowObservations(t.Context(), source, committed.Add(-time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			if test.want == 0 {
				if len(observations) != 0 || len(suppressed) != 1 || suppressed[0] != test.reason {
					t.Fatalf("observations=%+v suppressed=%v", observations, suppressed)
				}
				return
			}
			if len(observations) != 1 || observations[0].Kind != test.kind || observations[0].CommitSHA != "landed" || len(suppressed) != 0 {
				t.Fatalf("observations=%+v suppressed=%v", observations, suppressed)
			}
		})
	}
}

func TestGitHubSourceDoesNotDeferRevertDuringInFlightMerge(t *testing.T) {
	source := GitHubSource{
		WorkspaceID: "demo", Repository: "conveyor", GitHubSlug: "acme/conveyor", Base: "main",
		Run: commitWithPullsRun("reverted", "parent", "Revert merge", "2026-10-13T12:00:00Z", ""),
		MergeCommitState: func(context.Context, string, string, time.Time) (MergeState, string, error) {
			t.Fatal("revert consulted merge state")
			return MergeInFlight, "t1", nil
		},
	}
	observations, err := windowObservations(t.Context(), source, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(observations) != 1 || observations[0].Kind != Revert {
		t.Fatalf("observations=%+v", observations)
	}
}

func TestGitHubSourceMergeCommitStateErrorFailsClosed(t *testing.T) {
	source := GitHubSource{
		WorkspaceID: "demo", Repository: "conveyor", GitHubSlug: "acme/conveyor", Base: "main",
		Run: commitWithPullsRun("landed", "parent", "merge", "2026-10-13T12:00:00Z", ""),
		MergeCommitState: func(context.Context, string, string, time.Time) (MergeState, string, error) {
			return MergeNone, "", fmt.Errorf("store unavailable")
		},
	}
	if _, err := windowObservations(t.Context(), source, time.Now().Add(-time.Hour)); err == nil || !strings.Contains(err.Error(), "store unavailable") {
		t.Fatalf("err=%v", err)
	}
}

func TestGitHubSourceStaleApprovalMergeStaysExternal(t *testing.T) {
	// A GitHub merge at a stale approved head is still external_pr_merge when
	// no merge.confirmed or merge.reconciled proves a Conveyor merge (AC-4.3).
	pulls := `[{"number":12,"html_url":"https://github.com/acme/conveyor/pull/12","merged_at":"2026-10-13T12:00:00Z","head":{"ref":"conveyor/task-old","sha":"stale-head"}}]`
	source := GitHubSource{
		WorkspaceID: "demo", Repository: "conveyor", GitHubSlug: "acme/conveyor", Base: "main",
		Run: commitWithPullsRun("stale-head", "parent", "merged", "2026-10-13T12:00:00Z", pulls),
		MergeCommitState: func(context.Context, string, string, time.Time) (MergeState, string, error) {
			return MergeNone, "", nil
		},
		OnSuppressed: func(context.Context, map[string]any) error {
			t.Fatal("stale approval suppressed")
			return nil
		},
	}
	observations, err := windowObservations(t.Context(), source, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(observations) != 1 || observations[0].Kind != ExternalPRMerge || observations[0].CommitSHA != "stale-head" {
		t.Fatalf("observations=%+v", observations)
	}
}

func TestRecordedMergeHeadMatchesOnlyConfirmedOrReconciled(t *testing.T) {
	events := []core.Event{
		{Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"repository": "acme/app", "number": 12, "head_sha": "stale-head"})},
		{Kind: "merge.confirmed", Payload: core.JSONPayload(map[string]any{"repository": "acme/app", "pull_request": 12, "head_sha": "head", "merge_commit_sha": "landed"})},
	}
	if !RecordedMergeHead(events, "acme/app", 12, "landed") || !RecordedMergeHead(events, "acme/app", 12, "head") {
		t.Fatal("recorded merge commit or head did not match")
	}
	if RecordedMergeHead(events, "acme/app", 12, "stale-head") {
		t.Fatal("opened head matched as a Conveyor merge")
	}
	if RecordedMergeHead([]core.Event{{Kind: "merge.confirmed", Payload: core.JSONPayload(map[string]any{"repository": "acme/app", "pull_request": 12, "head_sha": "head", "merge_commit_sha": "landed"})}}, "acme/app", 13, "landed") {
		t.Fatal("foreign pull request matched")
	}
	if RecordedMergeHead(nil, "acme/app", 12, "landed") || RecordedMergeCommit(core.Event{Kind: "merge.failed", Payload: core.JSONPayload(map[string]any{"repository": "acme/app", "merge_commit_sha": "landed"})}, "acme/app", "landed") {
		t.Fatal("missing or failed merge matched")
	}
	if RecordedMergeCommit(core.Event{Kind: "merge.confirmed", Payload: core.JSONPayload(map[string]any{"repository": "acme/app", "head_sha": "head", "merge_commit_sha": "landed"})}, "acme/app", "head") {
		t.Fatal("head_sha matched as a recorded merge commit")
	}
}

func TestDecideMergeStatePrefersRecordedAndExpiresInFlight(t *testing.T) {
	committed := time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)
	bound := 10 * time.Minute
	requestAt := committed
	state, task := DecideMergeState("rec", "fly", committed, requestAt, committed.Add(time.Minute), bound)
	if state != MergeRecorded || task != "rec" {
		t.Fatalf("state=%v task=%s", state, task)
	}
	state, task = DecideMergeState("", "fly", committed, requestAt, committed.Add(bound-time.Second), bound)
	if state != MergeInFlight || task != "fly" {
		t.Fatalf("state=%v task=%s", state, task)
	}
	state, task = DecideMergeState("", "fly", committed, requestAt, committed.Add(bound), bound)
	if state != MergeNone || task != "" {
		t.Fatalf("expired state=%v task=%s", state, task)
	}
	future := committed.Add(time.Hour)
	state, task = DecideMergeState("", "fly", future, committed.Add(-bound), committed, bound)
	if state != MergeNone || task != "" {
		t.Fatalf("stuck request hid future commit state=%v task=%s", state, task)
	}
	state, task = DecideMergeState("", "fly", future, committed.Add(-time.Second), committed, bound)
	if state != MergeInFlight || task != "fly" {
		t.Fatalf("fresh request with future commit state=%v task=%s", state, task)
	}
}

// checkAnswers makes source read its check runs from run and leaves every other
// answer as it is.
func checkAnswers(source GitHubSource, run CommandRunner) GitHubSource {
	other := source.Run
	source.Run = func(ctx context.Context, args ...string) ([]byte, error) {
		if strings.HasSuffix(args[3], "/check-runs") {
			return run(ctx, args...)
		}
		return other(ctx, args...)
	}
	return source
}

// The server keeps to its own page size of 30, so the 35 checks take two pages
// whatever size the read asks for. The failed check is the last one.
func TestGitHubSourceFindsTheFailedCheckOnTheSecondPage(t *testing.T) {
	const total, pageSize = 35, 30
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.RequestURI())
		page := 1
		if asked := r.URL.Query().Get("page"); asked != "" {
			page, _ = strconv.Atoi(asked)
		}
		runs := []map[string]any{}
		for id := (page-1)*pageSize + 1; id <= min(page*pageSize, total); id++ {
			conclusion := "success"
			if id == total {
				conclusion = "failure"
			}
			runs = append(runs, map[string]any{"id": id, "name": fmt.Sprintf("job-%d", id), "html_url": fmt.Sprintf("https://example/check/%d", id), "status": "completed", "conclusion": conclusion})
		}
		if page*pageSize < total {
			w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?per_page=100&page=%d>; rel="next"`, r.Host, r.URL.Path, page+1))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": total, "check_runs": runs})
	}))
	defer server.Close()
	source := checkAnswers(lineagedCheckSource(""), githubtrigger.NewAppClient(server.Client(), server.URL).Runner("token", "workspace demo"))

	observations, err := windowObservations(t.Context(), source, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(observations) != 1 || observations[0].OccurrenceID != "commit:known-sha:attempt:1" || observations[0].CheckRunID != "35" || observations[0].RecoveryObserved {
		t.Fatalf("observations=%+v, want the failed check 35 alone", observations)
	}
	want := []string{
		"/repos/acme/conveyor/commits/known-sha/check-runs?per_page=100",
		"/repos/acme/conveyor/commits/known-sha/check-runs?per_page=100&page=2",
	}
	if !slices.Equal(requests, want) {
		t.Fatalf("requests=%q want=%q", requests, want)
	}
}

func TestGitHubSourceRefusesACheckAnswerWithoutCheckRuns(t *testing.T) {
	passed := `{"check_runs":[{"id":1,"name":"ci","status":"completed","conclusion":"success"}]}`
	for answer, refused := range map[string]bool{
		`[` + passed + `]`:                           false,
		`[` + passed + `,{"message":"unavailable"}]`: true,
		`[{"total_count":0}]`:                        true,
		`[null]`:                                     true,
		`[]`:                                         true,
		passed:                                       true,
	} {
		observations, err := windowObservations(t.Context(), lineagedCheckSource(answer), time.Now().Add(-time.Hour))
		if !refused {
			if err != nil || len(observations) != 1 {
				t.Errorf("answer %s: observations=%+v err=%v", answer, observations, err)
			}
			continue
		}
		if githubtrigger.ErrorCategory(err) != githubtrigger.ForgeResponse || len(observations) != 0 {
			t.Errorf("answer %s: observations=%+v err=%v, want an unreadable response", answer, observations, err)
		}
	}
}

func TestGitHubSourceRecoveryWaitsForEveryCheck(t *testing.T) {
	const (
		passed  = `{"id":1,"name":"unit","html_url":"https://example/check/1","status":"completed","conclusion":"success"}`
		failed  = `{"id":3,"name":"lint","html_url":"https://example/check/3","status":"completed","conclusion":"failure"}`
		running = `{"id":2,"name":"integration","html_url":"https://example/check/2","status":%q,"conclusion":null}`
	)
	for _, status := range []string{"queued", "in_progress"} {
		answer, reads := "", 0
		source := checkAnswers(lineagedCheckSource(""), func(context.Context, ...string) ([]byte, error) {
			reads++
			return []byte(`[{"check_runs":[` + answer + `]}]`), nil
		})
		for i, step := range []struct {
			name, answer string
			want         []string
		}{
			{"one passed and one running", passed + "," + fmt.Sprintf(running, status), nil},
			{"both passed", passed + "," + strings.ReplaceAll(passed, `"id":1`, `"id":2`), []string{"post_merge_failure:recovery:commit:known-sha"}},
			{"one failed and one running", passed + "," + failed + "," + fmt.Sprintf(running, status), []string{"post_merge_failure:commit:known-sha:attempt:1"}},
		} {
			answer = step.answer
			observations, err := windowObservations(t.Context(), source, time.Now().Add(-time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			if got := observedOccurrences(observations); !slices.Equal(got, step.want) {
				t.Errorf("%s, %s: observations=%v want=%v", status, step.name, got, step.want)
			}
			if reads != i+1 {
				t.Fatalf("%s, %s: check reads=%d want=%d", status, step.name, reads, i+1)
			}
		}
	}
}
