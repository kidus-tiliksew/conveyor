package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func TestCredentialedForgeRequestIgnoresAmbientToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer executor-forge-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`[{"html_url":"https://github.test/acme/app/pull/1"}]`))
	}))
	defer server.Close()
	previousClient, previousURL := defaultRESTHTTPClient, defaultRESTBaseURL
	defaultRESTHTTPClient, defaultRESTBaseURL = server.Client(), server.URL
	t.Cleanup(func() { defaultRESTHTTPClient, defaultRESTBaseURL = previousClient, previousURL })
	t.Setenv("GH_TOKEN", "ambient-host-secret")
	out, err := ghWithToken("executor-forge-secret")(t.Context(), "pr", "list", "--repo", "acme/app")
	if err != nil || strings.TrimSpace(string(out)) != "https://github.test/acme/app/pull/1" {
		t.Fatalf("output=%q err=%v", out, err)
	}
}

func TestOpenPRForBranchCredentialFailureIsPermissionCategorized(t *testing.T) {
	_, err := openPRForBranch(t.Context(), "acme/app", "conveyor/task-1", "main", "title", "body", func(context.Context, ...string) ([]byte, error) {
		return nil, errors.New("HTTP 403 resource not accessible")
	})
	if ErrorCategory(err) != ForgePermission {
		t.Fatalf("error=%v category=%q", err, ErrorCategory(err))
	}
}

func TestMarkIssueDispatchedMovesReadyLabel(t *testing.T) {
	var calls [][]string
	run := func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		return nil, nil
	}
	if err := markIssueDispatched(context.Background(), "acme/api", 42, "task-1", run); err != nil {
		t.Fatal(err)
	}

	wantEdit := []string{
		"issue", "edit", "42", "--repo", "acme/api",
		"--remove-label", ReadyLabel, "--add-label", DispatchedLabel,
	}
	if len(calls) != 3 {
		t.Fatalf("calls = %d, want 3: %v", len(calls), calls)
	}
	if !reflect.DeepEqual(calls[1], wantEdit) {
		t.Fatalf("edit args = %v, want %v", calls[1], wantEdit)
	}
}

func TestPullRequestDescriptionForBranchReadsBody(t *testing.T) {
	var got []string
	body, err := pullRequestDescriptionForBranch(t.Context(), "acme/api", "conveyor/task-1", func(_ context.Context, args ...string) ([]byte, error) {
		got = append([]string(nil), args...)
		return []byte("Measured query plan\n"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"pr", "view", "conveyor/task-1", "--repo", "acme/api", "--json", "body", "--jq", ".body"}
	if body != "Measured query plan\n" || !reflect.DeepEqual(got, want) {
		t.Fatalf("body=%q args=%v, want body and args=%v", body, got, want)
	}
}

func TestPullRequestDescriptionForBranchReturnsReadError(t *testing.T) {
	want := errors.New("pull request not found")
	body, err := pullRequestDescriptionForBranch(t.Context(), "acme/api", "missing", func(context.Context, ...string) ([]byte, error) {
		return nil, want
	})
	if body != "" || !errors.Is(err, want) {
		t.Fatalf("body=%q err=%v, want empty body and %v", body, err, want)
	}
}

func TestReconcilePullRequestBodyUpdatesOneEvidenceSection(t *testing.T) {
	first := "<!-- conveyor:task-link -->\nConveyor task `task-1`\n\nSource: mcp\n\n<!-- conveyor:verification-evidence -->\n### Verification evidence\n\n- `old.png`\n\n" + verificationEvidenceFooter
	second := "<!-- conveyor:task-link -->\nConveyor task `task-1`\n\nSource: mcp\n\n<!-- conveyor:verification-evidence -->\n### Verification evidence\n\n- `new.png`\n\n" + verificationEvidenceFooter
	existing := "Human context.\n\n" + first + "\n\n## Benchmark\n\nagent evidence"
	updated := reconcilePullRequestBody(existing, second)
	if !strings.Contains(updated, "Human context.") || !strings.Contains(updated, "new.png") ||
		!strings.Contains(updated, "## Benchmark") || !strings.Contains(updated, "agent evidence") ||
		strings.Contains(updated, "old.png") ||
		strings.Count(updated, pullRequestLifecycleMarker) != 1 ||
		strings.Count(updated, verificationEvidenceMarker) != 1 ||
		strings.Count(updated, pullRequestLifecycleEndMarker) != 1 {
		t.Fatalf("reconciled body=%q", updated)
	}
	if again := reconcilePullRequestBody(updated, second); again != updated {
		t.Fatalf("second reconcile changed body:\nfirst=%q\nsecond=%q", updated, again)
	}
}

// A pull request opened before the compact footer still carries the old
// source line, digests, and disclaimer. Its next reconciliation replaces that
// whole region with the compact one and keeps the author's text around it.
func TestReconcilePullRequestBodyReplacesLegacyFooterWithCompactOne(t *testing.T) {
	const digest = "9ed9d9aa5b104390d2221a19ac78811991324b58db44ab2b067e776d28995e1e"
	compact := "<!-- conveyor:task-link -->\nConveyor task [`task-1`](https://conveyor.example/w/demo/tasks/task-1)\n\nCloses #7\n\n" +
		verificationEvidenceMarker + "\n**Evidence attached in Conveyor:** `desktop.png` (PNG), `mobile.png` (PNG)\n"
	legacyEvidence := "\n\n" + verificationEvidenceMarker + "\n### Verification evidence\n\n- `old.png` — `image/png`, 42 bytes, SHA-256 `" + digest + "`\n\n" + verificationEvidenceFooter
	legacyLink := "<!-- conveyor:task-link -->\nConveyor task `task-1`\n\nSource: github:acme/app#7\n\nCloses #7"
	before, after := "## Summary\n\nagent-authored context", "## Validation\n\nCI run 1 attempt 1: success"
	for _, tc := range []struct{ name, existing string }{
		{"old link without the end marker", before + "\n\n" + legacyLink + "\n\n" + after},
		{"old evidence without the end marker", before + "\n\n" + legacyLink + legacyEvidence + "\n\n" + after},
		{"old evidence with the end marker", before + "\n\n" + legacyLink + legacyEvidence + "\n" + pullRequestLifecycleEndMarker + "\n\n" + after},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updated := reconcilePullRequestBody(tc.existing, compact)
			want := before + "\n\n" + strings.TrimSpace(compact) + "\n" + pullRequestLifecycleEndMarker + "\n\n" + after
			if updated != want {
				t.Fatalf("reconciled body:\n%q\nwant:\n%q", updated, want)
			}
			for _, stale := range []string{"Source:", digest, "bytes", verificationEvidenceFooter, "old.png"} {
				if strings.Contains(updated, stale) {
					t.Fatalf("reconciled body keeps %q: %q", stale, updated)
				}
			}
			if again := reconcilePullRequestBody(updated, compact); again != updated {
				t.Fatalf("second reconcile changed body:\nfirst=%q\nsecond=%q", updated, again)
			}
			if !HasManagedTaskLink(updated, compact) || !HasManagedTaskLink(tc.existing, strings.Replace(compact, "[`task-1`](https://conveyor.example/w/demo/tasks/task-1)", "`task-1`", 1)) {
				t.Fatalf("managed task line not read from %q", updated)
			}
		})
	}
}

func TestReconcilePullRequestBodyPreservesAgentContentAroundLifecycle(t *testing.T) {
	lifecycle := "<!-- conveyor:task-link -->\nConveyor task `task-1`\n\nSource: mcp\n\nCloses #42"
	existing := "## Before\n\nagent-authored context\n\n" + lifecycle + "\n" + pullRequestLifecycleEndMarker + "\n\n## After\n\nbenchmark results"
	updated := reconcilePullRequestBody(existing, strings.ReplaceAll(lifecycle, "#42", "#43"))
	if !strings.Contains(updated, "## Before") || !strings.Contains(updated, "agent-authored context") ||
		!strings.Contains(updated, "## After") || !strings.Contains(updated, "benchmark results") ||
		!strings.Contains(updated, "Closes #43") || strings.Contains(updated, "Closes #42") {
		t.Fatalf("reconciled body=%q", updated)
	}
}

// Reconciling an open pull request's body at its next submission adds the
// dashboard link and source-issue closure inside the managed region and leaves
// agent text and verification regions unchanged (req-delivery-and-forge
// AC-2.5, AC-8.6; component-git-delivery).
func TestReconcilePullRequestBodyAddsTaskLinkInsideManagedRegionOnly(t *testing.T) {
	plain := "<!-- conveyor:task-link -->\nConveyor task `task-1`\n\nSource: github:acme/app#7"
	linked := "<!-- conveyor:task-link -->\nConveyor task [`task-1`](https://conveyor.example/w/demo/tasks/task-1)\n\nSource: github:acme/app#7\n\nCloses #7"
	key := strings.Repeat("ab", 32)
	verification := "<!-- conveyor:verification:" + key + " -->\n### Durable verification\n<!-- /conveyor:verification:" + key + " -->"
	before, after := "## Summary\n\nagent-authored context", "## Validation\n\nCI run 1 attempt 1: success"
	existing := before + "\n\n" + plain + "\n" + pullRequestLifecycleEndMarker + "\n\n" + after
	want := before + "\n\n" + linked + "\n" + pullRequestLifecycleEndMarker + "\n\n" + after
	if updated := reconcilePullRequestBody(existing, linked); updated != want {
		t.Fatalf("reconciled body:\n%q\nwant:\n%q", updated, want)
	}
	if again := reconcilePullRequestBody(want, linked); again != want {
		t.Fatalf("second reconcile changed body: %q", again)
	}
	withVerification := existing + "\n\n" + verification
	updated := reconcilePullRequestBody(withVerification, linked)
	if !strings.HasPrefix(updated, want) || strings.Count(updated, verification) != 1 {
		t.Fatalf("verification region not preserved: %q", updated)
	}
}

// Only the managed line decides whether an existing body already links its
// task. The same link elsewhere, a missing end marker and an outdated field
// around the line change nothing in the answer.
func TestManagedTaskLink(t *testing.T) {
	const (
		line  = "Conveyor task [`task-1`](https://conveyor.example/w/demo/tasks/task-1)"
		plain = "Conveyor task `task-1`"
	)
	lifecycle := pullRequestLifecycleMarker + "\n" + line + "\n\nSource: mcp\n"
	region := func(first string) string {
		return pullRequestLifecycleMarker + "\n" + first + "\n\nSource: mcp\n" + pullRequestLifecycleEndMarker
	}
	start, end := VerificationRegionMarkers("demo", "task-1")
	for _, tc := range []struct {
		name, existing string
		want           bool
	}{
		{"linked", "Why.\n\n" + region(line) + "\n\nEvidence.", true},
		{"linked without the end marker", "Why.\n\n" + lifecycle + "\nEvidence.", true},
		{"linked with web line ends", strings.ReplaceAll("Why.\n\n"+region(line), "\n", "\r\n"), true},
		{"linked with other outdated fields", strings.ReplaceAll(region(line), "Source: mcp", "Source: cli\n\nCloses #1"), true},
		{"empty", "", false},
		{"no managed region", "Why.", false},
		{"plain", region(plain), false},
		{"plain without the end marker", pullRequestLifecycleMarker + "\n" + plain + "\n\nSource: mcp", false},
		{"wrong task page", region(strings.Replace(line, "tasks/task-1", "tasks/task-2", 1)), false},
		{"wrong server", region(strings.Replace(line, "conveyor.example", "old.example", 1)), false},
		{"empty region before the link", pullRequestLifecycleMarker + "\n" + pullRequestLifecycleEndMarker + "\n" + line, false},
		{"link only before the region", line + "\n\n" + region(plain), false},
		{"link only after the region", region(plain) + "\n\n" + line, false},
		{"link without a region", "Why.\n\n" + line, false},
		{"link only in a verification section", start + "\n" + region(line) + "\n" + end + "\n\n" + region(plain), false},
		{"link in the second region", region(plain) + "\n\n" + region(line), false},
	} {
		if got := HasManagedTaskLink(tc.existing, lifecycle); got != tc.want {
			t.Errorf("%s: linked=%t, want %t", tc.name, got, tc.want)
		}
	}
	if HasManagedTaskLink("Why.", "") {
		t.Error("two bodies without a managed region count as linked")
	}
}

func TestReconcilePullRequestBodyMigratesLegacyBodies(t *testing.T) {
	lifecycle := "<!-- conveyor:task-link -->\nConveyor task `task-1`\n\nSource: mcp\n\nCloses #42"
	tests := []struct {
		name     string
		existing string
		want     []string
	}{
		{
			name:     "marker first with appended agent section",
			existing: "<!-- conveyor:task-link -->\nConveyor task `old`\n\nSource: mcp\n\nCloses #1\n\n## Explain output\n\nkept",
			want:     []string{"## Explain output", "kept"},
		},
		{
			name:     "content above marker",
			existing: "Human context.\n\n<!-- conveyor:task-link -->\nConveyor task `old`\n\nSource: mcp\n\nCloses #1",
			want:     []string{"Human context."},
		},
		{
			name:     "bare legacy stub",
			existing: "Conveyor task `old`\n\nSource: mcp",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			updated := reconcilePullRequestBody(tt.existing, lifecycle)
			for _, want := range tt.want {
				if !strings.Contains(updated, want) {
					t.Fatalf("reconciled body=%q, want %q", updated, want)
				}
			}
			if strings.Contains(updated, "task `old`") || strings.Contains(updated, "Closes #1") ||
				strings.Count(updated, pullRequestLifecycleMarker) != 1 || strings.Count(updated, pullRequestLifecycleEndMarker) != 1 {
				t.Fatalf("reconciled body=%q", updated)
			}
			if again := reconcilePullRequestBody(updated, lifecycle); again != updated {
				t.Fatalf("second reconcile changed body:\nfirst=%q\nsecond=%q", updated, again)
			}
		})
	}
}

func TestPublishIssueCreatesOneMarkedIssue(t *testing.T) {
	var calls [][]string
	prepared := false
	run := func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		if args[0] == "api" {
			return []byte(`[[]]`), nil
		}
		return []byte("https://github.com/acme/api/issues/42\n"), nil
	}
	result, err := publishIssue(context.Background(), IssuePublication{
		Repo: "acme/api", TaskID: "task-1", Title: "Add lifecycle",
		ApprovedSpec: "## Intent\nShip it.\n\n## Acceptance criteria\n- It works.", SpecVersion: 3,
		AllowCreate: true,
		BeforeCreate: func(context.Context) error {
			prepared = true
			return nil
		},
	}, run)
	if err != nil {
		t.Fatal(err)
	}
	if result.Number != 42 || result.Reused || len(calls) != 2 || !prepared {
		t.Fatalf("result=%+v calls=%v", result, calls)
	}
	if got := strings.Join(calls[0], " "); got != "api --paginate --slurp repos/acme/api/issues?state=all&sort=created&direction=asc&per_page=100" {
		t.Fatalf("lookup args=%s", got)
	}
	if got := strings.Join(calls[1], " "); !strings.Contains(got, "<!-- conveyor:task=task-1 -->") || !strings.Contains(got, "Approved spec version: `3`") {
		t.Fatalf("create args=%v", calls[1])
	}
}

func TestPublishIssueRetryFindsMarkerAndUpdatesInsteadOfDuplicating(t *testing.T) {
	var calls [][]string
	run := func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		switch len(calls) {
		case 1:
			return []byte(`[[{"number":42,"url":"https://github.com/acme/api/issues/42","body":"<!-- conveyor:task=task-1 --> old"}]]`), nil
		case 2:
			return []byte(`{"number":42,"url":"https://github.com/acme/api/issues/42","body":"Original context.\n\n<!-- conveyor:task=task-1 --> old"}`), nil
		default:
			return nil, nil
		}
	}
	result, err := publishIssue(context.Background(), IssuePublication{Repo: "acme/api", TaskID: "task-1", Title: "Title", ApprovedSpec: "## Intent\nNew", SpecVersion: 2}, run)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Reused || result.Number != 42 || len(calls) != 3 || calls[2][1] != "edit" {
		t.Fatalf("result=%+v calls=%v", result, calls)
	}
	joined := strings.Join(calls[2], " ")
	if !strings.Contains(joined, "Original context.") || strings.Count(joined, "<!-- conveyor:task=task-1 -->") != 1 {
		t.Fatalf("updated body=%s", joined)
	}
}

func TestPublishIssueLostAcknowledgementNeverCreatesTwiceWhileMarkerConverges(t *testing.T) {
	lookupCalls := 0
	createCalls := 0
	prepared := false
	run := func(_ context.Context, args ...string) ([]byte, error) {
		switch {
		case args[0] == "api":
			lookupCalls++
			if lookupCalls <= 2 {
				return []byte(`[[]]`), nil
			}
			return []byte(`[[{"number":42,"body":"<!-- conveyor:task=task-1 -->"}]]`), nil
		case args[0] == "issue" && args[1] == "create":
			createCalls++
			return nil, errors.New("connection reset after GitHub accepted create")
		case args[0] == "issue" && args[1] == "view":
			return []byte(`{"number":42,"url":"https://github.com/acme/api/issues/42","body":"<!-- conveyor:task=task-1 -->"}`), nil
		case args[0] == "issue" && args[1] == "edit":
			return nil, nil
		default:
			t.Fatalf("unexpected call: %v", args)
			return nil, nil
		}
	}
	publication := IssuePublication{
		Repo: "acme/api", TaskID: "task-1", Title: "Title", ApprovedSpec: "approved", SpecVersion: 1,
		AllowCreate: true,
		BeforeCreate: func(context.Context) error {
			prepared = true
			return nil
		},
	}
	if _, err := publishIssue(context.Background(), publication, run); err == nil || !prepared {
		t.Fatalf("first publication err=%v prepared=%t", err, prepared)
	}

	publication.AllowCreate = false
	if _, err := publishIssue(context.Background(), publication, run); !errors.Is(err, ErrIssueReconciliationPending) {
		t.Fatalf("first recovery err=%v", err)
	}
	if createCalls != 1 {
		t.Fatalf("create calls after missed recovery lookup=%d, want 1", createCalls)
	}

	result, err := publishIssue(context.Background(), publication, run)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Reused || result.Number != 42 || createCalls != 1 {
		t.Fatalf("result=%+v createCalls=%d", result, createCalls)
	}
}

func TestPublishIssueReusesExplicitSourceIssue(t *testing.T) {
	var calls [][]string
	run := func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		if args[1] == "view" {
			return []byte(`{"number":7,"url":"https://github.com/acme/api/issues/7","body":"Customer report"}`), nil
		}
		return nil, nil
	}
	result, err := publishIssue(context.Background(), IssuePublication{Repo: "acme/api", TaskID: "task-2", ApprovedSpec: "approved", SpecVersion: 1, SourceIssueNumber: 7}, run)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Reused || result.Number != 7 || len(calls) != 2 || calls[0][1] != "view" || calls[1][1] != "edit" {
		t.Fatalf("result=%+v calls=%v", result, calls)
	}
}

func TestPullRequestForBranchReturnsAuthoritativeMergeState(t *testing.T) {
	pr, err := pullRequestForBranch(context.Background(), "acme/api", "conveyor/task-1", func(_ context.Context, args ...string) ([]byte, error) {
		if got := strings.Join(args, " "); got != "pr view conveyor/task-1 --repo acme/api --json number,url,state,mergedAt,mergeable,mergeableState,headRefOid,headRefName,baseRefOid,baseRefName,mergedBy,mergeCommit" {
			t.Fatalf("args = %s", got)
		}
		return []byte(`{"number":12,"url":"https://github.com/acme/api/pull/12","state":"CLOSED","mergedAt":"2026-07-15T10:00:00Z","mergeable":"UNKNOWN","headRefOid":"abc123","headRefName":"conveyor/task-1","baseRefOid":"base123","mergedBy":"merger","mergeCommit":"landed"}`), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if pr.Number != 12 || !pr.Merged || pr.State != "closed" || pr.Mergeable != "UNKNOWN" || pr.HeadSHA != "abc123" || pr.HeadRef != "conveyor/task-1" || pr.BaseSHA != "base123" || pr.MergedBy != "merger" || pr.MergeCommitSHA != "landed" {
		t.Fatalf("pull request = %+v", pr)
	}
}

func TestPullRequestForBranchClassifiesMissingPR(t *testing.T) {
	_, err := pullRequestForBranch(context.Background(), "acme/api", "conveyor/missing", func(context.Context, ...string) ([]byte, error) {
		return nil, errors.New("no pull requests found for branch conveyor/missing")
	})
	if !errors.Is(err, ErrPullRequestNotFound) {
		t.Fatalf("error = %v", err)
	}
}

func TestPullRequestForNumberMapsMissingAndParsesHeadRef(t *testing.T) {
	pr, err := pullRequestForNumber(context.Background(), "acme/api", 12, func(_ context.Context, args ...string) ([]byte, error) {
		if got := strings.Join(args, " "); got != "api repos/acme/api/pulls/12" {
			t.Fatalf("args = %s", got)
		}
		return []byte(`{"number":12,"html_url":"https://github.com/acme/api/pull/12","state":"open","merged_at":null,"mergeable":true,"head":{"sha":"abc123","ref":"conveyor/task-1"},"base":{"sha":"base123"}}`), nil
	})
	if err != nil || pr.Number != 12 || pr.HeadRef != "conveyor/task-1" || pr.State != "open" {
		t.Fatalf("pr=%+v err=%v", pr, err)
	}
	_, err = pullRequestForNumber(context.Background(), "acme/api", 99, func(context.Context, ...string) ([]byte, error) {
		return nil, &Error{Category: ForgeStatus, Err: fmt.Errorf("GitHub REST status 404: Not Found")}
	})
	if !errors.Is(err, ErrPullRequestNotFound) {
		t.Fatalf("error = %v", err)
	}
}

func TestMutationUncertainErrorPreservesPermission(t *testing.T) {
	permission := &Error{Category: ForgePermission, Err: fmt.Errorf("workspace demo GitHub App is expired")}
	if got := closePatchError(permission); got != permission {
		t.Fatalf("permission wrapped: %v", got)
	}
	uncertain := mutationUncertainError(fmt.Errorf("GitHub REST transport: connection reset"))
	if ErrorCategory(uncertain) != ForgeRequest || !errors.Is(uncertain, ErrMutationUncertain) {
		t.Fatalf("uncertain=%v", uncertain)
	}
}

func TestMergePullRequestUsesNormalGitHubMerge(t *testing.T) {
	var got string
	err := mergePullRequest(context.Background(), "acme/api", 12, func(_ context.Context, args ...string) ([]byte, error) {
		got = strings.Join(args, " ")
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got != "pr merge 12 --repo acme/api --merge" {
		t.Fatalf("args = %s", got)
	}
}

func TestPullRequestFilesReturnsNormalizedAuthoritativePaths(t *testing.T) {
	paths, err := pullRequestFiles(t.Context(), "acme/api", 12, func(_ context.Context, args ...string) ([]byte, error) {
		if got := strings.Join(args, " "); got != "api --paginate --slurp repos/acme/api/pulls/12/files?per_page=100" {
			t.Fatalf("args = %s", got)
		}
		return []byte(`[[{"filename":"internal\\dispatch\\service.go"}],[{"filename":"cmd/main.go"},{"filename":"cmd/main.go"}]]`), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"cmd/main.go", "internal/dispatch/service.go"}
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("paths=%v want=%v", paths, want)
	}
}

func TestPullRequestFilesRejectsNonRelativePath(t *testing.T) {
	_, err := pullRequestFiles(t.Context(), "acme/api", 12, func(context.Context, ...string) ([]byte, error) {
		return []byte(`[[{"filename":"../secret"}]]`), nil
	})
	if err == nil || ErrorCategory(err) != ForgeResponse {
		t.Fatalf("error=%v category=%q", err, ErrorCategory(err))
	}
}

func TestForgeBoundariesClassifyStableFailureCategories(t *testing.T) {
	t.Run("issue publication transport", func(t *testing.T) {
		calls := 0
		_, err := publishIssue(t.Context(), IssuePublication{
			Repo: "acme/api", TaskID: "task-1", Title: "Title", ApprovedSpec: "approved",
			SpecVersion: 1, AllowCreate: true, BeforeCreate: func(context.Context) error { return nil },
		}, func(context.Context, ...string) ([]byte, error) {
			calls++
			if calls == 1 {
				return []byte(`[[]]`), nil
			}
			return nil, context.DeadlineExceeded
		})
		assertForgeCategory(t, err, ForgeRequest, "deadline exceeded")
	})

	t.Run("merge non-success status", func(t *testing.T) {
		err := mergePullRequest(t.Context(), "acme/api", 12, func(context.Context, ...string) ([]byte, error) {
			return nil, errors.New("HTTP 500 Internal Server Error")
		})
		assertForgeCategory(t, err, ForgeStatus, "HTTP 500")
	})

	t.Run("merge readiness malformed response", func(t *testing.T) {
		_, err := pullRequestForBranch(t.Context(), "acme/api", "conveyor/task-1", func(context.Context, ...string) ([]byte, error) {
			return []byte(`{"number":`), nil
		})
		assertForgeCategory(t, err, ForgeResponse, "parse pull request")
	})

	t.Run("review comment rate limit precedes status", func(t *testing.T) {
		calls := 0
		_, err := publishReview(t.Context(), ReviewPublication{
			Repo: "acme/api", Branch: "conveyor/task-1", TaskID: "task-1",
			ReviewedCommitSHA: "abc123", Verdict: "approve",
		}, func(context.Context, ...string) ([]byte, error) {
			calls++
			switch calls {
			case 1:
				return []byte(`{"number":12,"url":"https://github.com/acme/api/pull/12","headRefOid":"abc123"}`), nil
			case 2:
				return []byte(`{"statuses":[]}`), nil
			case 3:
				return nil, nil
			default:
				return nil, errors.New("HTTP 403 API rate limit exceeded")
			}
		})
		assertForgeCategory(t, err, ForgeRateLimited, "rate limit")
	})

	t.Run("review status permission precedes status", func(t *testing.T) {
		calls := 0
		_, err := publishReview(t.Context(), ReviewPublication{
			Repo: "acme/api", Branch: "conveyor/task-1", TaskID: "task-1",
			ReviewedCommitSHA: "abc123", Verdict: "approve",
		}, func(context.Context, ...string) ([]byte, error) {
			calls++
			if calls == 1 {
				return []byte(`{"number":12,"url":"https://github.com/acme/api/pull/12","headRefOid":"abc123"}`), nil
			}
			return nil, errors.New("HTTP 403 Resource not accessible by integration")
		})
		assertForgeCategory(t, err, ForgePermission, "Resource not accessible")
	})
}

func assertForgeCategory(t *testing.T, err error, want ForgeErrorCategory, detail string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected %s failure", want)
	}
	if got := ErrorCategory(err); got != want {
		t.Fatalf("category=%q want=%q err=%v", got, want, err)
	}
	if !strings.Contains(err.Error(), detail) {
		t.Fatalf("error %q does not retain detail %q", err, detail)
	}
}

func TestMarkIssueDispatchedDoesNotEditWhenLabelSetupFails(t *testing.T) {
	calls := 0
	run := func(_ context.Context, _ ...string) ([]byte, error) {
		calls++
		return nil, errors.New("denied")
	}
	if err := markIssueDispatched(context.Background(), "acme/api", 42, "task-1", run); err == nil {
		t.Fatal("expected error")
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
}

func TestMarkIssueDispatchedIgnoresProvenanceCommentFailure(t *testing.T) {
	calls := 0
	run := func(_ context.Context, _ ...string) ([]byte, error) {
		calls++
		if calls == 3 {
			return nil, errors.New("comments disabled")
		}
		return nil, nil
	}
	if err := markIssueDispatched(context.Background(), "acme/api", 42, "task-1", run); err != nil {
		t.Fatalf("comment failure suppressed dispatch: %v", err)
	}
}

func TestOpenPRReusesExistingPRAfterRedispatch(t *testing.T) {
	var gitCalls, ghCalls [][]string
	runGit := func(_ context.Context, _ string, name string, args ...string) error {
		gitCalls = append(gitCalls, append([]string{name}, args...))
		return nil
	}
	runGH := func(_ context.Context, args ...string) ([]byte, error) {
		ghCalls = append(ghCalls, append([]string(nil), args...))
		return []byte("https://github.com/acme/api/pull/7\n"), nil
	}
	url, err := openPR(context.Background(), "/work", "acme/api", "conveyor/task-1", "main", "title", "body", runGit, runGH)
	if err != nil {
		t.Fatal(err)
	}
	if url != "https://github.com/acme/api/pull/7" {
		t.Fatalf("url = %q", url)
	}
	if len(gitCalls) != 1 || len(ghCalls) != 3 || ghCalls[0][1] != "list" || ghCalls[1][1] != "view" || ghCalls[2][1] != "edit" {
		t.Fatalf("git calls=%v gh calls=%v", gitCalls, ghCalls)
	}
}

func TestReconcilePullRequestBodyPreservesHumanContextAndReplacesFactoryBlock(t *testing.T) {
	existing := "Human context.\n\n<!-- conveyor:task-link -->\nConveyor task `old`\n\nSource: github\n\nCloses #1"
	updated := reconcilePullRequestBody(existing, "<!-- conveyor:task-link -->\nConveyor task `new`\n\nSource: github\n\nCloses #42")
	if !strings.Contains(updated, "Human context.") || !strings.Contains(updated, "Closes #42") || strings.Contains(updated, "Closes #1") || strings.Count(updated, pullRequestLifecycleMarker) != 1 {
		t.Fatalf("updated=%q", updated)
	}
}

func TestOpenPRCreatesWhenTaskBranchHasNoOpenPR(t *testing.T) {
	var calls int
	runGit := func(context.Context, string, string, ...string) error { return nil }
	runGH := func(_ context.Context, args ...string) ([]byte, error) {
		calls++
		if args[1] == "list" {
			return nil, nil
		}
		return []byte("https://github.com/acme/api/pull/8\n"), nil
	}
	url, err := openPR(context.Background(), "/work", "acme/api", "conveyor/task-2", "main", "title", "body", runGit, runGH)
	if err != nil {
		t.Fatal(err)
	}
	if url != "https://github.com/acme/api/pull/8" || calls != 2 {
		t.Fatalf("url=%q calls=%d", url, calls)
	}
}

func TestListReviewFeedbackIncludesReviewBodiesAndInlineComments(t *testing.T) {
	calls := 0
	var apiArgs []string
	run := func(_ context.Context, args ...string) ([]byte, error) {
		calls++
		switch calls {
		case 1:
			return []byte(`{"number":8,"state":"OPEN","mergedAt":null}`), nil
		case 2:
			if !reflect.DeepEqual(args[len(args)-2:], []string{"-f", "after=review-cursor-1"}) {
				t.Fatalf("GraphQL args lack review cursor: %v", args)
			}
			return []byte(`{"data":{"repository":{"pullRequest":{"reviews":{"nodes":[{"id":"R1","body":"Please add a test.","state":"COMMENTED","submittedAt":"2026-07-12T07:00:01Z","author":{"login":"alice"}},{"id":"R2","body":"ignored","state":"COMMENTED","submittedAt":"2026-07-12T07:00:01Z","author":{"login":"ci[bot]"}}],"pageInfo":{"hasNextPage":false,"endCursor":"review-cursor-2"}}}}}}`), nil
		}
		apiArgs = append([]string(nil), args...)
		return []byte(`[[{"id":91,"body":"Handle nil here.","created_at":"2026-07-12T07:00:02Z","user":{"login":"bob"}},{"id":90,"body":"old inline","created_at":"2026-07-12T06:59:00Z","user":{"login":"eve"}}]]`), nil
	}
	since := time.Date(2026, 7, 12, 7, 0, 0, 0, time.UTC)
	page, err := listReviewFeedback(context.Background(), "acme/api", "conveyor/task-2", ReviewCursor{Since: since, ReviewAfter: "review-cursor-1"}, run)
	if err != nil {
		t.Fatal(err)
	}
	if page.State != "open" || page.Cursor.ReviewAfter != "review-cursor-2" || len(page.Feedback) != 2 || page.Feedback[0].ID != "review:R1" || page.Feedback[1].ID != "comment:91" || page.Feedback[1].PR != 8 {
		t.Fatalf("page=%+v", page)
	}
	if len(apiArgs) < 2 || !strings.Contains(apiArgs[1], "since=2026-07-12T07%3A00%3A00Z") {
		t.Fatalf("inline API args lack cursor: %v", apiArgs)
	}
}

func TestListReviewFeedbackStopsBeforeFetchingMergedPRComments(t *testing.T) {
	calls := 0
	run := func(_ context.Context, _ ...string) ([]byte, error) {
		calls++
		return []byte(`{"number":8,"state":"CLOSED","mergedAt":"2026-07-12T07:00:00Z","reviews":[]}`), nil
	}
	page, err := listReviewFeedback(context.Background(), "acme/api", "conveyor/task-2", ReviewCursor{}, run)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || page.State != "merged" || len(page.Feedback) != 0 {
		t.Fatalf("calls=%d page=%+v", calls, page)
	}
}

func TestPublishReviewCreatesSuccessfulStatusAndFactoryComment(t *testing.T) {
	var calls [][]string
	run := func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		switch len(calls) {
		case 1:
			return []byte(`{"number":7,"url":"https://github.com/acme/api/pull/7","headRefOid":"abc123"}`), nil
		case 2:
			return []byte(`{"statuses":[]}`), nil
		case 3:
			return []byte(`{"id":41}`), nil
		case 4:
			return []byte(`[[]]`), nil
		default:
			return []byte(`{"id":51}`), nil
		}
	}
	result, err := publishReview(context.Background(), ReviewPublication{
		Repo: "acme/api", Branch: "conveyor/task-1", TaskID: "task-1",
		ReviewWorkOrderID: "review-1", Verdict: "approve", ReasonCode: "approved",
		Summary: "All criteria pass.", ReviewerModel: "gpt", ReviewerSession: "distinct",
		SameModelAsImplementer: "false",
	}, run)
	if err != nil {
		t.Fatal(err)
	}
	if result.CheckRunID != 0 || result.CommentID != 51 || result.ReviewedCommitSHA != "abc123" {
		t.Fatalf("result = %+v", result)
	}
	joined := strings.Join(calls[2], " ")
	if !strings.Contains(joined, "POST repos/acme/api/statuses/abc123") || !strings.Contains(joined, "state=success") || !strings.Contains(joined, "context="+ReviewStatusContext) || !strings.Contains(joined, "target_url=https://github.com/acme/api/pull/7") {
		t.Fatalf("status args = %v", calls[2])
	}
	if !strings.Contains(strings.Join(calls[4], " "), "<!-- conveyor:review-publication task=task-1 -->") {
		t.Fatalf("comment args = %v", calls[4])
	}
}

func TestPublishReviewRetryUpdatesAggregateStatusAndStickyComment(t *testing.T) {
	var calls [][]string
	run := func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		switch len(calls) {
		case 1:
			return []byte(`{"number":7,"url":"https://github.com/acme/api/pull/7","headRefOid":"def456"}`), nil
		case 2:
			return []byte(`{"statuses":[{"state":"pending","context":"Conveyor / Code review","description":"Waiting for the remaining independent review verdicts"}]}`), nil
		case 3:
			return []byte(`{"id":42}`), nil
		case 4:
			return []byte(`[[{"id":52,"body":"<!-- conveyor:review-publication task=task-1 --> old"}]]`), nil
		default:
			return []byte(`{"id":52}`), nil
		}
	}
	_, err := publishReview(context.Background(), ReviewPublication{
		Repo: "acme/api", Branch: "conveyor/task-1", TaskID: "task-1",
		ReviewWorkOrderID: "review-2", Verdict: "changes_requested", ReasonCode: "tests",
		Summary: "Needs work.", Feedback: "Add the missing test.", ReviewedCommitSHA: "def456",
		ReviewerModel: "gpt", ReviewerSession: "distinct", SameModelAsImplementer: "true",
		ReviewRound: 2, ReviewSeat: 1, RequiredModel: "gpt", RequiredEffort: "high", ModelEnforcement: "worker-pinned",
		History: []ReviewHistoryItem{
			{WorkOrderID: "review-1", Round: 1, Seat: 1, Verdict: "changes_requested", ReasonCode: "tests", Feedback: "Add the missing test.", ResolutionState: "resolved"},
			{WorkOrderID: "review-2", Round: 2, Seat: 1, Verdict: "changes_requested", ReasonCode: "tests", Feedback: "Add another test.", ResolutionState: "unresolved"},
		},
		StatusState: "failure",
	}, run)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(calls[2], " "); !strings.Contains(got, "POST repos/acme/api/statuses/def456") || !strings.Contains(got, "state=failure") {
		t.Fatalf("status retry args = %v", calls[2])
	}
	if got := strings.Join(calls[4], " "); !strings.Contains(got, "PATCH repos/acme/api/issues/comments/52") || !strings.Contains(got, "Changes requested (round 2)") || !strings.Contains(got, "Previous review rounds (1)") || !strings.Contains(got, "(resolved)") || strings.Contains(got, "Add another test.") || strings.Contains(got, "Required effort") {
		t.Fatalf("comment retry args = %v", calls[4])
	}
}

func TestPublishReviewLaterApprovalResolvesHistoryInSameComment(t *testing.T) {
	var calls [][]string
	run := func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		switch len(calls) {
		case 1, 6:
			return []byte(`{"number":7,"url":"https://github.com/acme/api/pull/7","headRefOid":"abc123"}`), nil
		case 2:
			return []byte(`{"statuses":[]}`), nil
		case 3, 8:
			return []byte(`{"id":41}`), nil
		case 4:
			return []byte(`[[]]`), nil
		case 5:
			return []byte(`{"id":52}`), nil
		case 7:
			return []byte(`{"statuses":[{"state":"failure","context":"Conveyor / Code review","description":"Independent review requested changes","target_url":"https://github.com/acme/api/pull/7"}]}`), nil
		case 9:
			return []byte(`[[{"id":52,"body":"<!-- conveyor:review-publication task=task-1 --> unresolved"}]]`), nil
		case 10:
			return []byte(`{"id":52}`), nil
		default:
			return nil, fmt.Errorf("unexpected call: %v", args)
		}
	}
	firstHistory := []ReviewHistoryItem{{
		WorkOrderID: "review-1", Round: 1, Seat: 1, Verdict: "changes_requested",
		ReasonCode: "tests", Feedback: "Add coverage.", ResolutionState: "unresolved",
	}}
	first, err := publishReview(context.Background(), ReviewPublication{
		Repo: "acme/api", Branch: "conveyor/task-1", TaskID: "task-1",
		ReviewWorkOrderID: "review-1", Verdict: "changes_requested", ReasonCode: "tests",
		Feedback: "Add coverage.", ReviewRound: 1, ReviewSeat: 1, History: firstHistory,
		StatusState: "failure",
	}, run)
	if err != nil || first.CommentID != 52 {
		t.Fatalf("requested-changes result=%+v err=%v", first, err)
	}
	if got := strings.Join(calls[4], " "); !strings.Contains(got, "### Changes requested\n\nAdd coverage.") || strings.Contains(got, "<details>") {
		t.Fatalf("first comment did not show only its own requested changes: %v", calls[4])
	}

	second, err := publishReview(context.Background(), ReviewPublication{
		Repo: "acme/api", Branch: "conveyor/task-1", TaskID: "task-1",
		ReviewWorkOrderID: "review-2", Verdict: "approve", ReasonCode: "approved",
		Summary: "All criteria pass.", ReviewRound: 2, ReviewSeat: 1,
		History: []ReviewHistoryItem{
			{WorkOrderID: "review-1", Round: 1, Seat: 1, Verdict: "changes_requested", ReasonCode: "tests", Feedback: "Add coverage.", ResolutionState: "resolved"},
			{WorkOrderID: "review-2", Round: 2, Seat: 1, Verdict: "approve", ReasonCode: "approved", ResolutionState: "accepted"},
		},
		StatusState: "success",
	}, run)
	if err != nil || second.CommentID != 52 {
		t.Fatalf("approval result=%+v err=%v", second, err)
	}
	if got := strings.Join(calls[9], " "); !strings.Contains(got, "PATCH repos/acme/api/issues/comments/52") ||
		!strings.Contains(got, "Conveyor review: Approved (round 2)") || !strings.Contains(got, "(resolved)") || strings.Contains(got, "### Changes requested") {
		t.Fatalf("later approval did not update the existing resolved history: %v", calls[9])
	}
}

func TestPublishReviewDoesNotDuplicateMatchingCommitStatus(t *testing.T) {
	var calls [][]string
	run := func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		switch len(calls) {
		case 1:
			return []byte(`{"number":7,"url":"https://github.com/acme/api/pull/7","headRefOid":"abc123"}`), nil
		case 2:
			return []byte(`{"statuses":[{"state":"pending","context":"Conveyor / Code review","description":"Waiting for the remaining independent review verdicts","target_url":"https://github.com/acme/api/pull/7"}]}`), nil
		case 3:
			return []byte(`[[{"id":51,"body":"<!-- conveyor:review-publication task=task-1 --> old"}]]`), nil
		case 4:
			return []byte(`{"id":51}`), nil
		default:
			return nil, fmt.Errorf("unexpected call: %v", args)
		}
	}
	_, err := publishReview(context.Background(), ReviewPublication{
		Repo: "acme/api", Branch: "conveyor/task-1", TaskID: "task-1",
		ReviewWorkOrderID: "review-1", Verdict: "approve", StatusState: "pending",
	}, run)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 4 || !strings.Contains(strings.Join(calls[3], " "), "PATCH repos/acme/api/issues/comments/51") {
		t.Fatalf("matching status did not preserve aggregate comment upsert: %v", calls)
	}
}

func TestFactoryMarkedFeedbackIsNeverHuman(t *testing.T) {
	if humanFeedback("conveyor-service", "<!-- conveyor:review-publication task=task-1 -->\nresult") {
		t.Fatal("factory-marked feedback was accepted as human")
	}
	if !humanFeedback("alice", "Please address this.") {
		t.Fatal("human feedback was suppressed")
	}
}

// The review comment shows what a person needs on GitHub and nothing of the
// queue behind it.
func TestReviewPublicationBodyIsConcise(t *testing.T) {
	const marker = "<!-- conveyor:review-publication task=task-1 -->\n"
	base := ReviewPublication{
		TaskID: "task-1", TaskLink: "https://conveyor.example/w/demo/tasks/task-1",
		ReviewWorkOrderID: "task-1-review-3", ReasonCode: "tests_missing",
		ReviewedCommitSHA: "0123456789abcdef0123456789abcdef01234567", ReviewerModel: "gpt-5",
		ReviewerSession: "session-secret", SameModelAsImplementer: "false",
		RequiredModel: "gpt-5", RequiredEffort: "high", ModelEnforcement: "worker-pinned",
	}
	internal := []string{"task-1-review-3", "tests_missing", "session-secret", "worker-pinned",
		"Review work order", "Reason", "Independent reviewer session", "Same model as implementer",
		"Required model", "Required effort", "Bounce history", "0123456789abcdef0123"}
	prior := []ReviewHistoryItem{
		{WorkOrderID: "task-1-review-1", Round: 1, Seat: 1, Verdict: "changes_requested", ReasonCode: "tests_missing", Summary: "Tests are missing.", Feedback: "Add the\nmissing test.", ResolutionState: "resolved"},
		{WorkOrderID: "task-1-review-2", Round: 1, Seat: 2, Verdict: "approve", Summary: "Looks right.", Feedback: "Nothing to add.", ResolutionState: "accepted"},
	}
	for _, tc := range []struct {
		name     string
		edit     func(*ReviewPublication)
		want     []string
		unwanted []string
	}{
		{name: "approval", edit: func(p *ReviewPublication) {
			p.Verdict, p.Summary, p.Feedback = "approve", "All criteria pass.", "Optional polish."
		}, want: []string{marker + "### Conveyor review: Approved\n\nAll criteria pass.\n\n",
			"Commit `01234567` · Reviewer `gpt-5` · Task [`task-1`](https://conveyor.example/w/demo/tasks/task-1)"},
			unwanted: []string{"Changes requested", "Optional polish.", "<details>"}},
		{name: "changes requested in a later round", edit: func(p *ReviewPublication) {
			p.Verdict, p.Summary, p.Feedback, p.ReviewRound, p.ReviewSeat = "changes_requested", "One gap.", "Cover the empty case.", 2, 1
			p.History = append(append([]ReviewHistoryItem(nil), prior...), ReviewHistoryItem{WorkOrderID: "task-1-review-3", Round: 2, Seat: 1, Verdict: "changes_requested", Feedback: "Cover the empty case.", ResolutionState: "unresolved"})
		}, want: []string{marker + "### Conveyor review: Changes requested (round 2)\n\nOne gap.\n\n",
			"\n\n### Changes requested\n\nCover the empty case.\n\n<details><summary>Previous review rounds (2)</summary>\n\n",
			"- **Changes requested**, round 1 (resolved): Tests are missing.\n\n  Add the\n  missing test.\n",
			"- **Approved**, round 1, seat 2 (accepted): Looks right.\n", "\n</details>"},
			unwanted: []string{"Nothing to add.", "unresolved"}},
		{name: "second seat without a link, model, or summary", edit: func(p *ReviewPublication) {
			p.Verdict, p.ReviewRound, p.ReviewSeat, p.TaskLink, p.ReviewerModel, p.ReviewedCommitSHA = "changes_requested", 1, 2, "", "", "abc"
		}, want: []string{marker + "### Conveyor review: Changes requested (round 1, seat 2)\n\nCommit `abc` · Task `task-1`"},
			unwanted: []string{"### Changes requested\n", "Reviewer"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			publication := base
			tc.edit(&publication)
			body := reviewPublicationBody(publication)
			if !strings.HasPrefix(body, marker) {
				t.Fatalf("body does not open with the marker: %q", body)
			}
			for _, want := range tc.want {
				if strings.Count(body, want) != 1 {
					t.Errorf("body lacks one %q:\n%s", want, body)
				}
			}
			for _, unwanted := range append(internal, tc.unwanted...) {
				if strings.Contains(body, unwanted) {
					t.Errorf("body holds %q:\n%s", unwanted, body)
				}
			}
		})
	}
}

func TestCompareChangedPathsFirstPageCompleteness(t *testing.T) {
	for _, tc := range []struct {
		name, body, cause string
		status            int
		count             int
	}{
		{name: "empty", body: `{"files":[],"total_commits":500}`, count: 0},
		{name: "first page only", body: `{"files":[{"filename":"internal/a.go"},{"filename":"web/a b.ts"}],"total_commits":500}`, count: 2},
		{name: "below limit", count: 299},
		{name: "at limit", count: 300, cause: "300-file limit"},
		{name: "over limit", count: 301, cause: "300-file limit"},
		{name: "406", status: 406, body: `{"message":"comparison too large"}`, cause: "406"},
		{name: "missing", body: `{"total_commits":1}`, cause: "files"},
		{name: "null", body: `{"files":null}`, cause: "files"},
		{name: "object", body: `{"files":{}}`, cause: "files"},
		{name: "wrong filename type", body: `{"files":[{"filename":3}]}`, cause: "malformed"},
		{name: "null entry", body: `{"files":[null]}`, cause: "filename"},
		{name: "traversal", body: `{"files":[{"filename":"../outside"}]}`, cause: "filename"},
		{name: "absolute", body: `{"files":[{"filename":"/outside"}]}`, cause: "filename"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Header.Get("Authorization") != "Bearer workspace-token" || r.URL.Path != "/repos/acme/app/compare/base-sha...head-sha" || r.URL.Query().Get("page") != "1" || r.URL.Query().Get("per_page") != "100" {
					t.Errorf("request %s", r.URL)
				}
				// More commit pages carry no files. Following this link would be wrong.
				w.Header().Set("Link", `<http://`+r.Host+`/second-page>; rel="next"`)
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				body := tc.body
				if body == "" {
					files := make([]string, tc.count)
					for i := range files {
						files[i] = fmt.Sprintf(`{"filename":"file-%d"}`, i)
					}
					body = `{"files":[` + strings.Join(files, ",") + `],"total_commits":500}`
				}
				fmt.Fprint(w, body)
			}))
			defer server.Close()
			paths, err := compareChangedPaths(t.Context(), "acme/app", "base-sha", "head-sha", newRESTRunner(server.Client(), server.URL, "workspace-token", "workspace demo GitHub App"))
			if calls != 1 {
				t.Fatalf("read %d pages; files exist only on page one", calls)
			}
			if tc.cause != "" {
				if err == nil || !strings.Contains(err.Error(), tc.cause) || !strings.Contains(err.Error(), "head-sha") {
					t.Fatalf("err=%v", err)
				}
				return
			}
			if err != nil || len(paths) != tc.count {
				t.Fatalf("paths=%v err=%v", paths, err)
			}
		})
	}
}

func TestSubmissionPRLookupAndImmutableDiff(t *testing.T) {
	mode := "valid"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer workspace-token" {
			t.Errorf("missing credential")
		}
		if strings.Contains(r.URL.Path, "/compare/") {
			if r.URL.Path != "/repos/acme/app/compare/base-sha...head-sha" || r.Header.Get("Accept") != "application/vnd.github.v3.diff" {
				t.Errorf("diff request %s %s", r.URL, r.Header.Get("Accept"))
			}
			fmt.Fprint(w, "diff --git a/a b/a\n-old\n+new\n")
			return
		}
		if r.Method != http.MethodGet || r.URL.Query().Get("head") != "acme:conveyor/task-1" || r.URL.Query().Get("state") != "open" {
			t.Errorf("lookup request %s", r.URL)
		}
		if mode == "missing" {
			fmt.Fprint(w, `[]`)
			return
		}
		head, base := "head-sha", "main"
		if mode == "head" {
			head = "moved-sha"
		}
		if mode == "base" {
			base = "other"
		}
		fmt.Fprintf(w, `[{"number":7,"html_url":"https://github.com/acme/app/pull/7","head":{"sha":%q,"ref":"conveyor/task-1"},"base":{"sha":"base-sha","ref":%q}}]`, head, base)
	}))
	defer server.Close()
	previousClient, previousURL := defaultRESTHTTPClient, defaultRESTBaseURL
	defaultRESTHTTPClient, defaultRESTBaseURL = server.Client(), server.URL
	t.Cleanup(func() { defaultRESTHTTPClient, defaultRESTBaseURL = previousClient, previousURL })
	ctx := WithCredential(t.Context(), "workspace-token", "workspace demo GitHub App")
	for _, tc := range []struct{ mode, code string }{{"valid", ""}, {"missing", "pull_request_missing"}, {"head", "pull_request_head_mismatch"}, {"base", "pull_request_base_mismatch"}} {
		mode = tc.mode
		pr, err := SubmissionPRForBranch(ctx, "acme/app", "conveyor/task-1")
		if err != nil {
			t.Fatal(err)
		}
		err = ValidateSubmissionPR(pr, "conveyor/task-1", "main", "head-sha")
		if tc.code == "" {
			if err != nil {
				t.Fatal(err)
			}
		} else if err == nil || !strings.Contains(err.Error(), tc.code) || !strings.Contains(err.Error(), "head-sha") {
			t.Fatalf("mode=%s err=%v", mode, err)
		}
	}
	diff, err := DiffBetween(ctx, "acme/app", "base-sha", "head-sha")
	if err != nil || !strings.Contains(diff, "+new") {
		t.Fatalf("diff=%q err=%v", diff, err)
	}
}

func TestVerificationBodyPreservesLegacyAndAgentText(t *testing.T) {
	start, end := VerificationRegionMarkers("demo", "task")
	legacy := "<!-- conveyor:task-link -->\nConveyor task `task`\n\nSource: fixture\n<!-- conveyor:verification-evidence -->\nlegacy evidence\n" + verificationEvidenceFooter
	for _, body := range []string{"agent before\n" + legacy + "\nagent after", "agent before\n" + start + "\nold\n" + end + "\nagent after", "agent before\n" + start + "\nunknown text\nagent after", "agent before\n" + end + "\nagent after", "agent before\n" + start + "\n" + start + "\nold\n" + end + "\nagent after"} {
		got := ComposeVerificationBody(body, "demo", "task", "safe summary")
		if !strings.Contains(got, "agent before") || !strings.Contains(got, "agent after") {
			t.Fatalf("agent content lost: %s", got)
		}
		if strings.Contains(body, legacy) && !strings.Contains(got, legacy) {
			t.Fatal("legacy evidence lost")
		}
		if strings.Contains(body, "unknown text") && !strings.Contains(got, "unknown text") {
			t.Fatal("unknown content lost")
		}
		if strings.Count(got, start) != 1 || strings.Count(got, end) != 1 {
			t.Fatalf("duplicate markers: %s", got)
		}
		if twice := ComposeVerificationBody(got, "demo", "task", "safe summary"); twice != got {
			t.Fatal("composition not idempotent")
		}
		if VerificationBodyDigest(got, "demo", "task") == "" || VerificationBodyDigest(got, "other", "task") != "" {
			t.Fatal("region identity not scoped")
		}
		reconciled := reconcilePullRequestBody(got, "<!-- conveyor:task-link -->\nConveyor task `task`\n\nSource: renewed")
		if VerificationBodyDigest(reconciled, "demo", "task") != VerificationBodyDigest(got, "demo", "task") {
			t.Fatal("task-link writer erased typed summary")
		}
	}
}

func TestVerificationForgeUsesAppCredentialAndReadback(t *testing.T) {
	body := "agent text"
	var writes int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/org/repo/pulls/42" || r.Header.Get("Authorization") != "Bearer fixture-app-token" {
			t.Errorf("wrong forge request: %s", r.URL.Path)
			w.WriteHeader(403)
			return
		}
		if r.Method == http.MethodPatch {
			var payload struct {
				Body string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			body = payload.Body
			writes++
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"number": 42, "body": body, "head": map[string]string{"sha": strings.Repeat("a", 40)}})
	}))
	defer server.Close()
	previousClient, previousURL := defaultRESTHTTPClient, defaultRESTBaseURL
	defaultRESTHTTPClient, defaultRESTBaseURL = server.Client(), server.URL
	t.Cleanup(func() { defaultRESTHTTPClient, defaultRESTBaseURL = previousClient, previousURL })
	ctx := WithCredential(t.Context(), "fixture-app-token", AppIdentity("demo"))
	pr, err := ReadVerificationPullRequest(ctx, "org/repo", 42)
	if err != nil {
		t.Fatal(err)
	}
	want := ComposeVerificationBody(pr.Body, "demo", "task", "metadata only")
	if err = WriteVerificationPullRequest(ctx, "org/repo", 42, want); err != nil {
		t.Fatal(err)
	}
	pr, err = ReadVerificationPullRequest(ctx, "org/repo", 42)
	if err != nil || pr.Body != want || writes != 1 {
		t.Fatalf("readback: %+v %v writes=%d", pr, err, writes)
	}
}

// TestCompareAncestry reads the status and counts of GitHub's comparison of a
// judged head with a submitted head through the compare endpoint, and refuses
// a response it cannot trust (feature-delta-review-rounds DR-3).
func TestCompareAncestry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   CompareAncestryResult
		cause  string
	}{
		{name: "ahead", body: `{"status":"ahead","ahead_by":2,"behind_by":0,"files":[]}`, want: CompareAncestryResult{Status: "ahead", AheadBy: 2}},
		{name: "behind", body: `{"status":"behind","ahead_by":0,"behind_by":3}`, want: CompareAncestryResult{Status: "behind", BehindBy: 3}},
		{name: "diverged", body: `{"status":"diverged","ahead_by":1,"behind_by":1}`, want: CompareAncestryResult{Status: "diverged", AheadBy: 1, BehindBy: 1}},
		{name: "identical", body: `{"status":"identical","ahead_by":0,"behind_by":0}`, want: CompareAncestryResult{Status: "identical"}},
		{name: "missing status", body: `{"ahead_by":1,"behind_by":0}`, cause: "status"},
		{name: "missing behind", body: `{"status":"ahead","ahead_by":1}`, cause: "behind_by"},
		{name: "negative count", body: `{"status":"ahead","ahead_by":1,"behind_by":-1}`, cause: "behind_by"},
		{name: "unknown status", body: `{"status":"sideways","ahead_by":1,"behind_by":0}`, cause: "unknown"},
		{name: "not found", status: 404, body: `{"message":"Not Found"}`, cause: "404"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer workspace-token" || r.URL.Path != "/repos/acme/app/compare/judged-sha...head-sha" || r.URL.Query().Get("per_page") != "1" {
					t.Errorf("request %s", r.URL)
				}
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			got, err := compareAncestry(t.Context(), "acme/app", "judged-sha", "head-sha", newRESTRunner(server.Client(), server.URL, "workspace-token", "workspace demo GitHub App"))
			if tc.cause != "" {
				if err == nil || !strings.Contains(err.Error(), tc.cause) || !strings.Contains(err.Error(), "head-sha") {
					t.Fatalf("err=%v", err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got=%+v err=%v", got, err)
			}
		})
	}
	if _, err := compareAncestry(t.Context(), "acme/app", "", "head-sha", nil); err == nil {
		t.Fatal("a blank base was read")
	}
}

// TestRefusalNextStepSubmissionPullRequest lists the three pull request
// refusals of a change submission. Each keeps its text, which starts with its
// code, and names the one act that corrects the pull request
// (req-refusal-next-step AC-1.1, AC-1.3; feature-refusal-next-step change 3).
func TestRefusalNextStepSubmissionPullRequest(t *testing.T) {
	pr := SubmissionPullRequest{Number: 7}
	pr.Head.SHA, pr.Head.Ref, pr.Base.Ref = "head-1", "task-branch", "main"
	wrongBase := pr
	wrongBase.Base.Ref = "develop"
	cases := []struct {
		name, code, step, message string
		err                       error
	}{
		{"missing", "pull_request_missing", "Open the pull request of the branch from the executing machine.", "pull_request_missing: branch task-branch expected head head-1 observed head <none>; open the pull request from the executing machine", ValidateSubmissionPR(SubmissionPullRequest{}, "task-branch", "main", "head-1")},
		{"head", "pull_request_head_mismatch", "Push head head-2 to branch task-branch of the pull request.", "pull_request_head_mismatch: branch task-branch expected head head-2 observed head head-1", ValidateSubmissionPR(pr, "task-branch", "main", "head-2")},
		{"base", "pull_request_base_mismatch", "Set the base branch of the pull request to main.", "pull_request_base_mismatch: branch task-branch expected head head-1 observed head head-1; expected base main observed base develop", ValidateSubmissionPR(wrongBase, "task-branch", "main", "head-1")},
	}
	for _, tc := range cases {
		var refusal *core.Refusal
		if !errors.As(tc.err, &refusal) || refusal.Code != tc.code || tc.err.Error() != tc.message || refusal.Unchanged != core.RefusalUnchangedChange ||
			refusal.NextStep == nil || refusal.NextStep.Actor != core.RefusalThisAgent || refusal.NextStep.Text != tc.step {
			t.Fatalf("%s: err=%v refusal=%+v", tc.name, tc.err, refusal)
		}
	}
	if err := ValidateSubmissionPR(pr, "task-branch", "main", "head-1"); err != nil {
		t.Fatalf("matching pull request err=%v", err)
	}
}

// titleForge is a GitHub double that holds at most one open pull request, records
// the fields of each write, and applies them, so a later read shows them.
type titleForge struct {
	// open is the pull request as GitHub lists it, or nil. A key that is left
	// out is absent from the answer.
	open map[string]any
	// loseCreate opens the pull request but answers its creation with an
	// error, as when another process creates it first.
	loseCreate bool
	token      string
	reads      int
	writes     []titleForgeWrite
}

type titleForgeWrite struct {
	Method, Path string
	Fields       map[string]any
}

func newTitleForge(t *testing.T, token string) *titleForge {
	t.Helper()
	f := &titleForge{token: token}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+f.token {
			t.Errorf("%s %s used the credential %q", r.Method, r.URL, got)
		}
		if r.Method == http.MethodGet {
			if r.URL.Path != "/repos/acme/app/pulls" || r.URL.Query().Get("head") != "acme:conveyor/task-1" || r.URL.Query().Get("state") != "open" {
				t.Errorf("lookup request %s", r.URL)
			}
			f.reads++
			list := []map[string]any{}
			if f.open != nil {
				list = append(list, f.open)
			}
			_ = json.NewEncoder(w).Encode(list)
			return
		}
		write := titleForgeWrite{Method: r.Method, Path: r.URL.Path}
		if err := json.NewDecoder(r.Body).Decode(&write.Fields); err != nil {
			t.Error(err)
		}
		f.writes = append(f.writes, write)
		if f.open == nil {
			f.open = titleForgePR(nil)
		}
		for _, key := range []string{"title", "body"} {
			if value, sent := write.Fields[key]; sent {
				f.open[key] = value
			}
		}
		if r.Method == http.MethodPost && f.loseCreate {
			http.Error(w, `{"message":"A pull request already exists"}`, http.StatusUnprocessableEntity)
			return
		}
		_ = json.NewEncoder(w).Encode(f.open)
	}))
	t.Cleanup(server.Close)
	previousClient, previousURL := defaultRESTHTTPClient, defaultRESTBaseURL
	defaultRESTHTTPClient, defaultRESTBaseURL = server.Client(), server.URL
	t.Cleanup(func() { defaultRESTHTTPClient, defaultRESTBaseURL = previousClient, previousURL })
	return f
}

// titleForgePR is an open pull request of the task branch with extra keys.
func titleForgePR(extra map[string]any) map[string]any {
	pr := map[string]any{
		"number": 7, "html_url": "https://github.com/acme/app/pull/7",
		"head": map[string]string{"sha": "head-sha", "ref": "conveyor/task-1"},
		"base": map[string]string{"sha": "base-sha", "ref": "main"},
	}
	for key, value := range extra {
		pr[key] = value
	}
	return pr
}

// TestSubmissionTitleCreateReuse sends the served title unchanged when the
// executing machine opens the pull request, and writes nothing when the pull
// request is already open.
func TestSubmissionTitleCreateReuse(t *testing.T) {
	const (
		token  = "machine-token"
		title  = "[FEAT] Add export = import"
		link   = "<!-- conveyor:task-link -->\nConveyor task `task-1`\n\nSource: mcp"
		opened = "https://github.com/acme/app/pull/7"
	)
	want := []titleForgeWrite{{http.MethodPost, "/repos/acme/app/pulls", map[string]any{
		"head": "conveyor/task-1", "base": "main", "title": title, "body": link + "\n" + pullRequestLifecycleEndMarker,
	}}}
	ensure := func(served string) (string, error) {
		return EnsureSubmissionPRWithCredential(t.Context(), "acme/app", "conveyor/task-1", "main", served, link, token)
	}

	forge := newTitleForge(t, token)
	if url, err := ensure(title); err != nil || url != opened {
		t.Fatalf("create: url=%q err=%v", url, err)
	}
	if !reflect.DeepEqual(forge.writes, want) || forge.reads != 1 {
		t.Fatalf("create: writes %+v after %d reads, want %+v after 1", forge.writes, forge.reads, want)
	}
	// The pull request now exists, so another title is not written over it.
	if url, err := ensure("[FIX] Other"); err != nil || url != opened {
		t.Fatalf("reuse: url=%q err=%v", url, err)
	}
	if !reflect.DeepEqual(forge.writes, want) || forge.reads != 2 || forge.open["title"] != title {
		t.Fatalf("reuse: writes %+v after %d reads, title %v", forge.writes, forge.reads, forge.open["title"])
	}

	lost := newTitleForge(t, token)
	lost.loseCreate = true
	if url, err := ensure(title); err != nil || url != opened {
		t.Fatalf("lost create: url=%q err=%v", url, err)
	}
	if !reflect.DeepEqual(lost.writes, want) || lost.reads != 2 {
		t.Fatalf("lost create: writes %+v after %d reads, want %+v after 2", lost.writes, lost.reads, want)
	}
}

// TestSubmissionTitlePatch reads the open pull request and updates it. One
// update carries exactly the fields that differ, and the same submission
// again carries none.
func TestSubmissionTitlePatch(t *testing.T) {
	const (
		token = "workspace-token"
		link  = "<!-- conveyor:task-link -->\nConveyor task `task-1`\n\nSource: mcp"
		stale = "Why.\n\n<!-- conveyor:task-link -->\nConveyor task `old`\n\nSource: mcp\n" + pullRequestLifecycleEndMarker + "\n\nEvidence."
		fresh = "Why.\n\n" + link + "\n" + pullRequestLifecycleEndMarker + "\n\nEvidence."
	)
	for _, tc := range []struct {
		name     string
		open     map[string]any
		observed string
		desired  string
		want     map[string]any
	}{
		{"title only", map[string]any{"title": "Add export", "body": fresh}, "Add export", "[FEAT] Add export", map[string]any{"title": "[FEAT] Add export"}},
		{"body only, tagged title", map[string]any{"title": "[fix] x", "body": stale}, "[fix] x", "", map[string]any{"body": fresh}},
		{"body only, same title", map[string]any{"title": "[fix] x", "body": stale}, "[fix] x", "[fix] x", map[string]any{"body": fresh}},
		{"both", map[string]any{"title": "Add export", "body": stale}, "Add export", "[FEAT] Add export", map[string]any{"title": "[FEAT] Add export", "body": fresh}},
		{"no title in the answer", map[string]any{"body": stale}, "", "", map[string]any{"body": fresh}},
		{"neither", map[string]any{"title": "[fix] x", "body": fresh}, "[fix] x", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forge := newTitleForge(t, token)
			forge.open = titleForgePR(tc.open)
			ctx := WithCredential(t.Context(), token, "workspace demo GitHub App")
			var want []titleForgeWrite
			if tc.want != nil {
				want = []titleForgeWrite{{http.MethodPatch, "/repos/acme/app/pulls/7", tc.want}}
			}
			submit := func(observed string) {
				t.Helper()
				pr, err := SubmissionPRForBranch(ctx, "acme/app", "conveyor/task-1")
				if err != nil {
					t.Fatal(err)
				}
				if pr.Title != observed || pr.DesiredTitle != "" {
					t.Fatalf("observed title %q and desired title %q, want %q and none", pr.Title, pr.DesiredTitle, observed)
				}
				pr.DesiredTitle = tc.desired
				if err = ReconcileSubmissionPR(ctx, "acme/app", pr, link); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(forge.writes, want) {
					t.Fatalf("writes %+v, want %+v", forge.writes, want)
				}
			}
			submit(tc.observed)
			after := tc.observed
			if title, sent := tc.want["title"].(string); sent {
				after = title
			}
			submit(after)
			if forge.reads != 2 {
				t.Fatalf("%d lookups, want 2", forge.reads)
			}
		})
	}
}
