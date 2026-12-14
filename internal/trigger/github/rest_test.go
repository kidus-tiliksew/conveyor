package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestRESTRunnerUsesOnlyExplicitToken(t *testing.T) {
	t.Setenv("GH_TOKEN", "ambient-secret")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer explicit-secret" {
			t.Fatalf("Authorization = %q", got)
		}
		if got := r.Header.Get("X-GitHub-Api-Version"); got != "2022-11-28" {
			t.Fatalf("X-GitHub-Api-Version = %q", got)
		}
		_, _ = w.Write([]byte(`{"login":"octocat"}`))
	}))
	defer server.Close()

	run := newRESTRunner(server.Client(), server.URL, "explicit-secret", "workspace demo forge token")
	raw, err := run(t.Context(), "api", "user")
	if err != nil || string(raw) != `{"login":"octocat"}` {
		t.Fatalf("run = %s, %v", raw, err)
	}
}

func TestRESTRunnerMapsPermissionWithoutLeakingToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"message":"Bad credentials"}`, http.StatusUnauthorized)
	}))
	defer server.Close()

	const token = "revoked-secret"
	run := newRESTRunner(server.Client(), server.URL, token, "workspace demo forge token")
	_, err := run(t.Context(), "api", "user")
	if ErrorCategory(err) != ForgePermission {
		t.Fatalf("category = %q, error = %v", ErrorCategory(err), err)
	}
	if !strings.Contains(err.Error(), "workspace demo forge token") || !strings.Contains(err.Error(), "replace it in settings") {
		t.Fatalf("permission remedy = %v", err)
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("permission error leaked token: %v", err)
	}
}

func TestRESTRunnerMapsRateLimitAndMalformedResponse(t *testing.T) {
	t.Run("rate limit", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-RateLimit-Remaining", "0")
			http.Error(w, `{"message":"rate limit exceeded"}`, http.StatusForbidden)
		}))
		defer server.Close()
		run := newRESTRunner(server.Client(), server.URL, "token", "user usr-1 forge token")
		_, err := run(t.Context(), "api", "user")
		if ErrorCategory(err) != ForgeRateLimited {
			t.Fatalf("category = %q, error = %v", ErrorCategory(err), err)
		}
	})

	t.Run("malformed issue listing", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"not":"an array"}`))
		}))
		defer server.Close()
		run := newRESTRunner(server.Client(), server.URL, "token", "workspace demo forge token")
		_, err := run(t.Context(), "issue", "list", "--repo", "acme/app", "--label", ReadyLabel, "--state", "open")
		if ErrorCategory(err) != ForgeResponse {
			t.Fatalf("category = %q, error = %v", ErrorCategory(err), err)
		}
	})
}

func TestRESTRunnerMapsTransportAndStatusFailuresWithoutTokenLeakage(t *testing.T) {
	const token = "explicit-secret"
	t.Run("transport", func(t *testing.T) {
		transportErr := errors.New("transport rejected " + token)
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, transportErr
		})}
		run := newRESTRunner(client, "https://github.test", token, "user usr-1 forge token")
		_, err := run(t.Context(), "api", "user")
		if ErrorCategory(err) != ForgeRequest || !errors.Is(err, transportErr) || strings.Contains(err.Error(), token) || !strings.Contains(err.Error(), "[REDACTED]") {
			t.Fatalf("transport error = %v, category = %q", err, ErrorCategory(err))
		}
	})

	t.Run("status", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, `{"message":"upstream echoed `+token+`"}`)
		}))
		defer server.Close()
		run := newRESTRunner(server.Client(), server.URL, token, "workspace demo forge token")
		_, err := run(t.Context(), "api", "user")
		if ErrorCategory(err) != ForgeStatus || strings.Contains(err.Error(), token) || !strings.Contains(err.Error(), "[REDACTED]") {
			t.Fatalf("status error = %v, category = %q", err, ErrorCategory(err))
		}
	})
}

func TestRESTRunnerPaginatesReadyIssues(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if got := r.Header.Get("Authorization"); got != "Bearer workspace-token" {
			t.Fatalf("Authorization = %q", got)
		}
		if requests == 1 {
			if got := r.URL.Query().Get("labels"); got != ReadyLabel {
				t.Fatalf("labels = %q", got)
			}
			w.Header().Set("Link", "<"+serverURL(r)+"?page=2>; rel=\"next\"")
			_, _ = io.WriteString(w, `[{"number":1,"title":"one","body":"first","html_url":"https://github.test/issues/1"}]`)
			return
		}
		_, _ = io.WriteString(w, `[{"number":2,"title":"two","body":"second","html_url":"https://github.test/issues/2"}]`)
	}))
	defer server.Close()

	run := newRESTRunner(server.Client(), server.URL, "workspace-token", "workspace demo forge token")
	raw, err := run(t.Context(), "issue", "list", "--repo", "acme/app", "--label", ReadyLabel, "--state", "open")
	if err != nil {
		t.Fatal(err)
	}
	var issues []Issue
	if err = json.Unmarshal(raw, &issues); err != nil {
		t.Fatal(err)
	}
	want := []Issue{{Number: 1, Title: "one", Body: "first", URL: "https://github.test/issues/1"}, {Number: 2, Title: "two", Body: "second", URL: "https://github.test/issues/2"}}
	if !reflect.DeepEqual(issues, want) || requests != 2 {
		t.Fatalf("issues = %+v, requests = %d", issues, requests)
	}
}

func serverURL(r *http.Request) string {
	return "http://" + r.Host + r.URL.Path
}

func TestRESTRunnerPreservesUnifiedDiffAcceptHeader(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.RawQuery, "head=acme%3Atask-branch"):
			_, _ = w.Write([]byte(`[{"number":7}]`))
		case r.URL.Path == "/repos/acme/app/pulls/7" && r.Header.Get("Accept") == "application/vnd.github.v3.diff":
			_, _ = w.Write([]byte("diff --git a/a b/a\n"))
		case r.URL.Path == "/repos/acme/app/pulls/7":
			_, _ = w.Write([]byte(`{"number":7,"html_url":"https://github.test/acme/app/pull/7","state":"open","mergeable":true,"head":{"sha":"head"},"base":{"sha":"base"}}`))
		default:
			http.Error(w, r.URL.String(), http.StatusNotFound)
		}
	}))
	defer server.Close()
	run := newRESTRunner(server.Client(), server.URL, "token", "workspace demo forge token")
	raw, err := run(t.Context(), "pr", "diff", "task-branch", "--repo", "acme/app")
	if err != nil || string(raw) != "diff --git a/a b/a\n" {
		t.Fatalf("diff = %q, %v", raw, err)
	}
}

func TestMissingContextCredentialFailsClosed(t *testing.T) {
	_, err := ListReadyIssues(context.Background(), "acme/app")
	if ErrorCategory(err) != ForgePermission {
		t.Fatalf("category = %q, error = %v", ErrorCategory(err), err)
	}
}

func TestAppMergePayloadAttributionAndResponse(t *testing.T) {
	const token = "installation-test-secret"
	const message = "Approved-by: Operator Name <operator@example.com>"
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("merge did not use installation credential")
		}
		if r.Method == http.MethodPut {
			calls++
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if body["commit_message"] != message || body["merge_method"] != "merge" {
				t.Errorf("merge payload=%v", body)
			}
			_, _ = w.Write([]byte(`{"merged":true}`))
			return
		}
		if strings.Contains(r.URL.RawQuery, "head=") {
			_, _ = w.Write([]byte(`[{"number":12}]`))
			return
		}
		_, _ = w.Write([]byte(`{"number":12,"html_url":"https://github.com/org/repo/pull/12","state":"closed","merged_at":"2026-09-10T12:00:00Z","merged_by":{"login":" github-operator "},"merge_commit_sha":" landed-sha ","head":{"sha":"head"},"base":{"sha":"base"}}`))
	}))
	defer server.Close()
	run := newRESTRunner(server.Client(), server.URL, token, "workspace demo GitHub App")
	if err := mergePullRequest(WithMergeMessage(t.Context(), message), "org/repo", 12, run); err != nil {
		t.Fatal(err)
	}
	pr, err := pullRequestForBranch(t.Context(), "org/repo", "conveyor/task-test", run)
	if err != nil || !pr.Merged || pr.MergedBy != "github-operator" || pr.MergeCommitSHA != "landed-sha" {
		t.Fatalf("pull=%+v err=%v", pr, err)
	}
	if calls != 1 {
		t.Fatalf("merge calls=%d", calls)
	}
}

// TestAppMergePayloadCarriesExpectedHead pins DEC-64(5): the merge PUT names
// the reviewed head as `sha` only when the call binds one.
func TestAppMergePayloadCarriesExpectedHead(t *testing.T) {
	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		bodies = append(bodies, body)
		_, _ = w.Write([]byte(`{"merged":true}`))
	}))
	defer server.Close()
	run := newRESTRunner(server.Client(), server.URL, "token", "workspace demo GitHub App")
	if err := mergePullRequest(WithExpectedHead(t.Context(), " reviewed-head "), "org/repo", 12, run); err != nil {
		t.Fatal(err)
	}
	if err := mergePullRequest(t.Context(), "org/repo", 12, run); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 2 || bodies[0]["sha"] != "reviewed-head" {
		t.Fatalf("merge bodies=%v", bodies)
	}
	if _, exists := bodies[1]["sha"]; exists {
		t.Fatalf("expected head escaped its call context: %v", bodies[1])
	}
}

// TestMergeRefusedOnlyForDefinitiveForgeAnswers pins DEC-64(6) R2: only a
// 403/405/409/422 answer is a refusal; 5xx, rate limits, and transport
// failures may hide a landed merge.
func TestMergeRefusedOnlyForDefinitiveForgeAnswers(t *testing.T) {
	for _, tc := range []struct {
		status  int
		headers map[string]string
		want    bool
	}{
		{status: http.StatusForbidden, want: true},
		{status: http.StatusMethodNotAllowed, want: true},
		{status: http.StatusConflict, want: true},
		{status: http.StatusUnprocessableEntity, want: true},
		{status: http.StatusNotFound, want: false},
		{status: http.StatusBadGateway, want: false},
		{status: http.StatusInternalServerError, want: false},
		{status: http.StatusForbidden, headers: map[string]string{"X-RateLimit-Remaining": "0"}, want: false},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			for key, value := range tc.headers {
				w.Header().Set(key, value)
			}
			http.Error(w, `{"message":"refused"}`, tc.status)
		}))
		err := mergePullRequest(t.Context(), "org/repo", 12, newRESTRunner(server.Client(), server.URL, "token", "workspace demo GitHub App"))
		server.Close()
		if err == nil || MergeRefused(err) != tc.want {
			t.Fatalf("status %d headers %v: err=%v refused=%v want %v", tc.status, tc.headers, err, MergeRefused(err), tc.want)
		}
	}
	if MergeRefused(fmt.Errorf("transport: %w", &Error{Category: ForgeRequest, Err: errors.New("connection reset")})) {
		t.Fatal("transport failure classified as a refusal")
	}
}

func TestAppMergeMessageIsPerCallAndErrorsRedactCredential(t *testing.T) {
	const token = "installation-secret-in-error"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if _, exists := body["commit_message"]; exists {
			t.Error("message escaped its call context")
		}
		http.Error(w, token, http.StatusForbidden)
	}))
	defer server.Close()
	run := newRESTRunner(server.Client(), server.URL, token, "workspace demo GitHub App")
	err := mergePullRequest(t.Context(), "org/repo", 12, run)
	if err == nil || ErrorCategory(err) != ForgePermission || strings.Contains(err.Error(), token) {
		t.Fatalf("unsafe merge error: %v", err)
	}
}

func TestPullForNumberMapsMissingPullRequest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/api/pulls/99" {
			t.Errorf("path=%s", r.URL.Path)
		}
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
	}))
	defer server.Close()
	client := &restClient{http: server.Client(), baseURL: server.URL, token: "token", identity: "workspace demo GitHub App"}
	_, err := client.pullForNumber(t.Context(), "acme/api", 99)
	if !errors.Is(err, ErrPullRequestNotFound) {
		t.Fatalf("err=%v", err)
	}
}

// TestEnsureBranchCreatesOnlyAnAbsentBranch drives the crate-branch App act
// against scripted GitHub answers (req-crates AC-7.3; DEC-155(7)).
func TestEnsureBranchCreatesOnlyAnAbsentBranch(t *testing.T) {
	const baseSHA = "0123456789abcdef0123456789abcdef01234567"
	type answer struct {
		status int
		body   string
		header map[string]string
	}
	ref := func(sha string) answer {
		return answer{status: http.StatusOK, body: `{"ref":"x","object":{"type":"commit","sha":"` + sha + `"}}`}
	}
	missing := answer{status: http.StatusNotFound, body: `{"message":"Not Found"}`}
	const branchPath = "GET /repos/acme/app/git/ref/heads/crate/spring"
	const basePath = "GET /repos/acme/app/git/ref/heads/main"
	const create = "POST /repos/acme/app/git/refs"
	cases := []struct {
		name     string
		branch   string
		answers  map[string][]answer
		created  bool
		category ForgeErrorCategory
		requests []string
	}{
		{name: "present branch makes no write", branch: "crate/spring",
			answers:  map[string][]answer{branchPath: {ref(baseSHA)}},
			requests: []string{branchPath}},
		{name: "absent branch is created from the base", branch: "crate/spring",
			answers:  map[string][]answer{branchPath: {missing}, basePath: {ref(baseSHA)}, create: {{status: http.StatusCreated, body: `{}`}}},
			created:  true,
			requests: []string{branchPath, basePath, create}},
		{name: "422 then present is a concurrent creation", branch: "crate/spring",
			answers:  map[string][]answer{branchPath: {missing, ref(baseSHA)}, basePath: {ref(baseSHA)}, create: {{status: http.StatusUnprocessableEntity, body: `{"message":"Reference already exists"}`}}},
			requests: []string{branchPath, basePath, create, branchPath}},
		{name: "422 then absent fails", branch: "crate/spring",
			answers:  map[string][]answer{branchPath: {missing, missing}, basePath: {ref(baseSHA)}, create: {{status: http.StatusUnprocessableEntity, body: `{"message":"Object does not exist"}`}}},
			category: ForgeStatus,
			requests: []string{branchPath, basePath, create, branchPath}},
		{name: "absent base branch fails", branch: "crate/spring",
			answers:  map[string][]answer{branchPath: {missing}, basePath: {missing}},
			category: ForgeStatus,
			requests: []string{branchPath, basePath}},
		{name: "403 is a permission failure", branch: "crate/spring",
			answers:  map[string][]answer{branchPath: {{status: http.StatusForbidden, body: `{"message":"Resource not accessible by integration"}`}}},
			category: ForgePermission,
			requests: []string{branchPath}},
		{name: "rate-limited 422 is never success", branch: "crate/spring",
			answers:  map[string][]answer{branchPath: {missing}, basePath: {ref(baseSHA)}, create: {{status: http.StatusUnprocessableEntity, body: `{"message":"slow down"}`, header: map[string]string{"Retry-After": "30"}}}},
			category: ForgeRateLimited,
			requests: []string{branchPath, basePath, create}},
		{name: "branch segments are escaped one by one", branch: "crates/été",
			answers:  map[string][]answer{"GET /repos/acme/app/git/ref/heads/crates/%C3%A9t%C3%A9": {ref(baseSHA)}},
			requests: []string{"GET /repos/acme/app/git/ref/heads/crates/%C3%A9t%C3%A9"}},
		{name: "dot segment is refused unsent", branch: "crates/../main",
			category: ForgeRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var requests []string
			var posted map[string]string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get("Authorization"); got != "Bearer app-token" {
					t.Errorf("Authorization = %q", got)
				}
				key := r.Method + " " + r.URL.EscapedPath()
				requests = append(requests, key)
				if r.Method == http.MethodPost {
					if err := json.NewDecoder(r.Body).Decode(&posted); err != nil {
						t.Errorf("decode POST body: %v", err)
					}
				}
				queue := tc.answers[key]
				if len(queue) == 0 {
					t.Errorf("unexpected request %s", key)
					http.Error(w, "unexpected", http.StatusTeapot)
					return
				}
				next := queue[0]
				tc.answers[key] = queue[1:]
				for name, value := range next.header {
					w.Header().Set(name, value)
				}
				w.WriteHeader(next.status)
				_, _ = io.WriteString(w, next.body)
			}))
			defer server.Close()
			previousClient, previousURL := defaultRESTHTTPClient, defaultRESTBaseURL
			defaultRESTHTTPClient, defaultRESTBaseURL = server.Client(), server.URL
			t.Cleanup(func() { defaultRESTHTTPClient, defaultRESTBaseURL = previousClient, previousURL })

			created, err := EnsureBranch(WithCredential(t.Context(), "app-token", "workspace demo GitHub App"), "acme/app", tc.branch, "main")
			if created != tc.created || ErrorCategory(err) != tc.category || (tc.category == "") != (err == nil) {
				t.Fatalf("EnsureBranch = %v, %v (category %q); want created=%v category %q", created, err, ErrorCategory(err), tc.created, tc.category)
			}
			if !reflect.DeepEqual(requests, tc.requests) {
				t.Fatalf("requests = %q, want %q", requests, tc.requests)
			}
			if slices.Contains(tc.requests, create) {
				want := map[string]string{"ref": "refs/heads/" + tc.branch, "sha": baseSHA}
				if !reflect.DeepEqual(posted, want) {
					t.Fatalf("POST body = %v, want %v", posted, want)
				}
			}
		})
	}
}

func TestEnsureBranchNeedsABoundCredential(t *testing.T) {
	if _, err := EnsureBranch(t.Context(), "acme/app", "crate/spring", "main"); ErrorCategory(err) != ForgePermission {
		t.Fatalf("EnsureBranch without credential = %v", err)
	}
}

func TestIsCleanBaseRebase(t *testing.T) {
	const (
		oldSHA = "1111111111111111111111111111111111111111"
		newSHA = "2222222222222222222222222222222222222222"
	)
	oldPath := "/repos/acme/app/compare/crate/phase5..." + oldSHA
	newPath := "/repos/acme/app/compare/crate/phase5..." + newSHA

	t.Run("clean_rebase_identical_patches_different_order", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.EscapedPath() {
			case oldPath:
				_, _ = io.WriteString(w, `{"files":[{"sha":"aaa","filename":"b.go","status":"modified","additions":1,"deletions":0,"changes":1,"patch":"@@ -1 +1,2 @@\n+x"},{"sha":"bbb","filename":"a.go","status":"added","additions":2,"deletions":0,"changes":2,"patch":"@@ -0,0 +1,2 @@\n+a\n+b"}]}`)
			case newPath:
				_, _ = io.WriteString(w, `{"files":[{"sha":"bbb","filename":"a.go","status":"added","additions":2,"deletions":0,"changes":2,"patch":"@@ -0,0 +1,2 @@\n+a\n+b"},{"sha":"aaa","filename":"b.go","status":"modified","additions":1,"deletions":0,"changes":1,"patch":"@@ -1 +1,2 @@\n+x"}]}`)
			default:
				http.Error(w, "unexpected "+r.URL.EscapedPath(), http.StatusNotFound)
			}
		}))
		defer server.Close()
		prevClient, prevURL := defaultRESTHTTPClient, defaultRESTBaseURL
		defaultRESTHTTPClient, defaultRESTBaseURL = server.Client(), server.URL
		t.Cleanup(func() { defaultRESTHTTPClient, defaultRESTBaseURL = prevClient, prevURL })

		clean, err := IsCleanBaseRebase(WithCredential(t.Context(), "tok", "app"), "acme/app", "crate/phase5", oldSHA, newSHA)
		if err != nil || !clean {
			t.Fatalf("IsCleanBaseRebase = (%v, %v), want (true, nil)", clean, err)
		}
	})

	t.Run("dirty_rebase_code_edit_returns_false", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.EscapedPath() {
			case oldPath:
				_, _ = io.WriteString(w, `{"files":[{"sha":"aaa","filename":"a.go","status":"modified","additions":1,"deletions":0,"changes":1,"patch":"@@ -1 +1,2 @@\n+x"}]}`)
			case newPath:
				_, _ = io.WriteString(w, `{"files":[{"sha":"ccc","filename":"a.go","status":"modified","additions":1,"deletions":0,"changes":1,"patch":"@@ -1 +1,2 @@\n+y"}]}`)
			default:
				http.Error(w, "unexpected", http.StatusNotFound)
			}
		}))
		defer server.Close()
		prevClient, prevURL := defaultRESTHTTPClient, defaultRESTBaseURL
		defaultRESTHTTPClient, defaultRESTBaseURL = server.Client(), server.URL
		t.Cleanup(func() { defaultRESTHTTPClient, defaultRESTBaseURL = prevClient, prevURL })

		clean, err := IsCleanBaseRebase(WithCredential(t.Context(), "tok", "app"), "acme/app", "crate/phase5", oldSHA, newSHA)
		if err != nil || clean {
			t.Fatalf("IsCleanBaseRebase = (%v, %v), want (false, nil)", clean, err)
		}
	})

	t.Run("omitted_patch_requires_matching_blob_sha", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.EscapedPath() {
			case oldPath:
				_, _ = io.WriteString(w, `{"files":[{"sha":"aaa","filename":"bin.dat","status":"modified","additions":0,"deletions":0,"changes":0,"patch":""}]}`)
			case newPath:
				_, _ = io.WriteString(w, `{"files":[{"sha":"bbb","filename":"bin.dat","status":"modified","additions":0,"deletions":0,"changes":0,"patch":""}]}`)
			default:
				http.Error(w, "unexpected", http.StatusNotFound)
			}
		}))
		defer server.Close()
		prevClient, prevURL := defaultRESTHTTPClient, defaultRESTBaseURL
		defaultRESTHTTPClient, defaultRESTBaseURL = server.Client(), server.URL
		t.Cleanup(func() { defaultRESTHTTPClient, defaultRESTBaseURL = prevClient, prevURL })

		clean, err := IsCleanBaseRebase(WithCredential(t.Context(), "tok", "app"), "acme/app", "crate/phase5", oldSHA, newSHA)
		if err != nil || clean {
			t.Fatalf("IsCleanBaseRebase = (%v, %v), want (false, nil)", clean, err)
		}
	})

	t.Run("api_error_fails_closed", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"message":"boom"}`)
		}))
		defer server.Close()
		prevClient, prevURL := defaultRESTHTTPClient, defaultRESTBaseURL
		defaultRESTHTTPClient, defaultRESTBaseURL = server.Client(), server.URL
		t.Cleanup(func() { defaultRESTHTTPClient, defaultRESTBaseURL = prevClient, prevURL })

		clean, err := IsCleanBaseRebase(WithCredential(t.Context(), "tok", "app"), "acme/app", "crate/phase5", oldSHA, newSHA)
		if err == nil || clean {
			t.Fatalf("IsCleanBaseRebase = (%v, %v), want (false, error)", clean, err)
		}
	})
}

func TestUpdatePullRequestBranch(t *testing.T) {
	t.Run("accepted_202", func(t *testing.T) {
		var gotMethod, gotPath string
		var gotBody map[string]string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod, gotPath = r.Method, r.URL.EscapedPath()
			if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
				t.Errorf("decode body: %v", err)
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"message":"Updating pull request branch.","url":"https://api.github.com/repos/acme/app/pulls/42"}`)
		}))
		defer server.Close()
		prevClient, prevURL := defaultRESTHTTPClient, defaultRESTBaseURL
		defaultRESTHTTPClient, defaultRESTBaseURL = server.Client(), server.URL
		t.Cleanup(func() { defaultRESTHTTPClient, defaultRESTBaseURL = prevClient, prevURL })

		msg, err := UpdatePullRequestBranch(WithCredential(t.Context(), "tok", "app"), "acme/app", 42, "head-x1")
		if err != nil {
			t.Fatalf("UpdatePullRequestBranch error = %v", err)
		}
		if gotMethod != http.MethodPut || gotPath != "/repos/acme/app/pulls/42/update-branch" {
			t.Fatalf("request = %s %s", gotMethod, gotPath)
		}
		if gotBody["expected_head_sha"] != "head-x1" {
			t.Fatalf("body = %+v", gotBody)
		}
		if msg != "Updating pull request branch." {
			t.Fatalf("message = %q", msg)
		}
	})

	t.Run("unprocessable_422", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, `{"message":"expected head sha didn't match current head ref."}`)
		}))
		defer server.Close()
		prevClient, prevURL := defaultRESTHTTPClient, defaultRESTBaseURL
		defaultRESTHTTPClient, defaultRESTBaseURL = server.Client(), server.URL
		t.Cleanup(func() { defaultRESTHTTPClient, defaultRESTBaseURL = prevClient, prevURL })

		if _, err := UpdatePullRequestBranch(WithCredential(t.Context(), "tok", "app"), "acme/app", 42, "stale-sha"); err == nil || HTTPStatus(err) != http.StatusUnprocessableEntity {
			t.Fatalf("err = %v (status %d), want 422", err, HTTPStatus(err))
		}
	})
}
