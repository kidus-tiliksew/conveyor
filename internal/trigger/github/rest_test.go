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

const (
	rebaseBaseSHA    = "ba5eba5eba5eba5eba5eba5eba5eba5eba5eba5e"
	rebaseOldHead    = "01d01d01d01d01d01d01d01d01d01d01d01d01d0"
	rebaseNewHead    = "4e34e34e34e34e34e34e34e34e34e34e34e34e34"
	rebaseOldTree    = "0aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	rebaseNewTree    = "0bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	rebaseBaseBranch = "feature/wave-3"
)

// rebaseForge answers the reads IsCleanBaseRebase makes for two heads that
// carry the same change: an edit, a rename, a deletion, and a binary file.
// The trees also hold a path the base branch changed. A case mutates the new
// head's side, or overrides one endpoint's answer.
type rebaseForge struct {
	files    map[string][]map[string]any
	trees    map[string][]map[string]any
	override map[string]func(http.ResponseWriter)
	requests []string
}

func newRebaseForge() *rebaseForge {
	files := func() []map[string]any {
		return []map[string]any{
			{"filename": "app/main.go", "status": "modified", "sha": "blob-main", "additions": 1, "deletions": 1, "changes": 2, "patch": "@@ -1 +1 @@\n-a\n+b"},
			{"filename": "app/new.go", "previous_filename": "app/old.go", "status": "renamed", "sha": "blob-moved", "additions": 0, "deletions": 0, "changes": 0},
			{"filename": "app/gone.go", "status": "removed", "sha": "blob-gone", "additions": 0, "deletions": 1, "changes": 1, "patch": "@@ -1 +0,0 @@\n-x"},
			{"filename": "logo.png", "status": "added", "sha": "blob-logo", "additions": 0, "deletions": 0, "changes": 0},
		}
	}
	tree := func(unrelated string) []map[string]any {
		return []map[string]any{
			{"path": "app", "mode": "040000", "type": "tree", "sha": "tree-app-" + unrelated},
			{"path": "app/main.go", "mode": "100644", "type": "blob", "sha": "blob-main"},
			{"path": "app/new.go", "mode": "100644", "type": "blob", "sha": "blob-moved"},
			{"path": "logo.png", "mode": "100644", "type": "blob", "sha": "blob-logo"},
			{"path": "base-only.go", "mode": "100644", "type": "blob", "sha": unrelated},
		}
	}
	return &rebaseForge{
		files:    map[string][]map[string]any{rebaseOldHead: files(), rebaseNewHead: files()},
		trees:    map[string][]map[string]any{rebaseOldTree: tree("before"), rebaseNewTree: tree("after")},
		override: map[string]func(http.ResponseWriter){},
	}
}

func rebaseComparePath(head string) string {
	return "/repos/acme/app/compare/" + rebaseBaseSHA + "..." + head
}

func (f *rebaseForge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	if answer, ok := f.override[r.URL.Path]; ok {
		answer(w)
		return
	}
	write := func(value any) { _ = json.NewEncoder(w).Encode(value) }
	switch r.URL.Path {
	case "/repos/acme/app/git/ref/heads/" + rebaseBaseBranch:
		write(map[string]any{"object": map[string]any{"sha": rebaseBaseSHA, "type": "commit"}})
	case rebaseComparePath(rebaseOldHead), rebaseComparePath(rebaseNewHead):
		head := r.URL.Path[strings.LastIndex(r.URL.Path, "...")+3:]
		write(map[string]any{"base_commit": map[string]any{"sha": rebaseBaseSHA}, "merge_base_commit": map[string]any{"sha": rebaseBaseSHA}, "files": f.files[head]})
	case "/repos/acme/app/git/commits/" + rebaseOldHead:
		write(map[string]any{"sha": rebaseOldHead, "tree": map[string]any{"sha": rebaseOldTree}})
	case "/repos/acme/app/git/commits/" + rebaseNewHead:
		write(map[string]any{"sha": rebaseNewHead, "tree": map[string]any{"sha": rebaseNewTree}})
	case "/repos/acme/app/git/trees/" + rebaseOldTree, "/repos/acme/app/git/trees/" + rebaseNewTree:
		sha := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		write(map[string]any{"sha": sha, "truncated": false, "tree": f.trees[sha]})
	default:
		http.Error(w, `{"message":"unexpected read"}`, http.StatusNotFound)
	}
}

func (f *rebaseForge) start(t *testing.T) {
	t.Helper()
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	oldClient, oldURL := defaultRESTHTTPClient, defaultRESTBaseURL
	defaultRESTHTTPClient, defaultRESTBaseURL = server.Client(), server.URL
	t.Cleanup(func() { defaultRESTHTTPClient, defaultRESTBaseURL = oldClient, oldURL })
}

// TestIsCleanBaseRebase proves that two heads count as equal only when their
// paths, contents, and file modes all match against one pinned base commit,
// and that every difference, cut list, and failed or malformed read gives no
// proof (req-review-gates-evidence AC-4.4).
func TestIsCleanBaseRebase(t *testing.T) {
	newFile := func(f *rebaseForge, index int) map[string]any { return f.files[rebaseNewHead][index] }
	newEntry := func(f *rebaseForge, index int) map[string]any { return f.trees[rebaseNewTree][index] }
	status := func(code int) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { http.Error(w, `{"message":"refused"}`, code) }
	}
	body := func(text string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { _, _ = w.Write([]byte(text)) }
	}
	many := func(n int) []map[string]any {
		files := make([]map[string]any, n)
		for i := range files {
			files[i] = map[string]any{"filename": fmt.Sprintf("f%03d", i), "status": "modified", "sha": "b", "additions": 1, "deletions": 0, "changes": 1, "patch": "p"}
		}
		return files
	}
	for _, tc := range []struct {
		name    string
		mutate  func(*rebaseForge)
		clean   bool
		failure bool
	}{
		{name: "equal changes on a moved base", clean: true},
		{name: "files in another order", clean: true, mutate: func(f *rebaseForge) { slices.Reverse(f.files[rebaseNewHead]) }},
		{name: "both heads change nothing", clean: true, mutate: func(f *rebaseForge) {
			f.files[rebaseOldHead], f.files[rebaseNewHead] = []map[string]any{}, []map[string]any{}
		}},
		{name: "path added", mutate: func(f *rebaseForge) {
			f.files[rebaseNewHead] = append(f.files[rebaseNewHead], map[string]any{"filename": "extra.go", "status": "added", "sha": "blob-x", "additions": 1, "deletions": 0, "changes": 1, "patch": "p"})
		}},
		{name: "path dropped", mutate: func(f *rebaseForge) { f.files[rebaseNewHead] = f.files[rebaseNewHead][:3] }},
		{name: "path replaced", mutate: func(f *rebaseForge) { newFile(f, 0)["filename"] = "app/other.go" }},
		{name: "status differs", mutate: func(f *rebaseForge) { newFile(f, 0)["status"] = "added" }},
		{name: "unknown status on both heads", mutate: func(f *rebaseForge) {
			f.files[rebaseOldHead][0]["status"], newFile(f, 0)["status"] = "unchanged", "unchanged"
		}},
		{name: "rename source differs", mutate: func(f *rebaseForge) { newFile(f, 1)["previous_filename"] = "app/older.go" }},
		{name: "additions differ", mutate: func(f *rebaseForge) { newFile(f, 0)["additions"] = 2 }},
		{name: "deletions differ", mutate: func(f *rebaseForge) { newFile(f, 0)["deletions"] = 2 }},
		{name: "changes differ", mutate: func(f *rebaseForge) { newFile(f, 0)["changes"] = 3 }},
		{name: "patch differs only in trailing space", mutate: func(f *rebaseForge) { newFile(f, 0)["patch"] = "@@ -1 +1 @@\n-a\n+b " }},
		{name: "patch on one side only", mutate: func(f *rebaseForge) { delete(newFile(f, 0), "patch") }},
		{name: "binary blob differs", mutate: func(f *rebaseForge) {
			newFile(f, 3)["sha"], newEntry(f, 3)["sha"] = "blob-logo-2", "blob-logo-2"
		}},
		{name: "omitted patch without a blob", mutate: func(f *rebaseForge) {
			f.files[rebaseOldHead][3]["sha"], newFile(f, 3)["sha"] = nil, nil
		}},
		{name: "deleted blob differs", mutate: func(f *rebaseForge) { newFile(f, 2)["sha"] = "blob-gone-2" }},
		// GitHub reports the same blob, patch, and counts for both of these.
		{name: "mode only", mutate: func(f *rebaseForge) { newEntry(f, 1)["mode"] = "100755" }},
		{name: "symbolic link with the same blob", mutate: func(f *rebaseForge) { newEntry(f, 3)["mode"] = "120000" }},
		{name: "content and mode", mutate: func(f *rebaseForge) {
			newFile(f, 0)["patch"], newFile(f, 0)["sha"] = "@@ -1 +1 @@\n-a\n+c", "blob-main-2"
			newEntry(f, 1)["sha"], newEntry(f, 1)["mode"] = "blob-main-2", "100755"
		}},
		{name: "equal patch hides other content", mutate: func(f *rebaseForge) { newEntry(f, 1)["sha"] = "blob-main-2" }},
		{name: "tree disagrees with the comparison on both heads", mutate: func(f *rebaseForge) {
			f.trees[rebaseOldTree][1]["sha"], newEntry(f, 1)["sha"] = "blob-main-2", "blob-main-2"
		}},
		{name: "changed path missing from one tree", mutate: func(f *rebaseForge) { newEntry(f, 1)["path"] = "app/elsewhere.go" }},
		{name: "deleted path present in a tree", mutate: func(f *rebaseForge) { newEntry(f, 4)["path"] = "app/gone.go" }},
		{name: "rename source present on one head", mutate: func(f *rebaseForge) { newEntry(f, 4)["path"] = "app/old.go" }},
		{name: "file list at the limit", mutate: func(f *rebaseForge) {
			f.files[rebaseOldHead], f.files[rebaseNewHead] = many(compareFileLimit), many(compareFileLimit)
		}},
		{name: "truncated tree", mutate: func(f *rebaseForge) {
			f.override["/repos/acme/app/git/trees/"+rebaseNewTree] = body(`{"sha":"` + rebaseNewTree + `","truncated":true,"tree":[]}`)
		}},
		{name: "base branch missing", failure: true, mutate: func(f *rebaseForge) {
			f.override["/repos/acme/app/git/ref/heads/"+rebaseBaseBranch] = status(http.StatusNotFound)
		}},
		{name: "old comparison fails", failure: true, mutate: func(f *rebaseForge) {
			f.override[rebaseComparePath(rebaseOldHead)] = status(http.StatusNotFound)
		}},
		{name: "new comparison fails", failure: true, mutate: func(f *rebaseForge) {
			f.override[rebaseComparePath(rebaseNewHead)] = status(http.StatusBadGateway)
		}},
		{name: "comparison without a file list", failure: true, mutate: func(f *rebaseForge) {
			f.override[rebaseComparePath(rebaseNewHead)] = body(`{"base_commit":{"sha":"` + rebaseBaseSHA + `"},"merge_base_commit":{"sha":"x"}}`)
		}},
		{name: "comparison of another base", failure: true, mutate: func(f *rebaseForge) {
			f.override[rebaseComparePath(rebaseNewHead)] = body(`{"base_commit":{"sha":"other"},"merge_base_commit":{"sha":"x"},"files":[]}`)
		}},
		{name: "repeated path", failure: true, mutate: func(f *rebaseForge) {
			f.files[rebaseNewHead] = append(f.files[rebaseNewHead], newFile(f, 0))
		}},
		{name: "count left out", failure: true, mutate: func(f *rebaseForge) { delete(newFile(f, 0), "changes") }},
		{name: "rename without a source", failure: true, mutate: func(f *rebaseForge) { delete(newFile(f, 1), "previous_filename") }},
		{name: "commit read fails", failure: true, mutate: func(f *rebaseForge) {
			f.override["/repos/acme/app/git/commits/"+rebaseOldHead] = status(http.StatusBadGateway)
		}},
		{name: "tree read fails", failure: true, mutate: func(f *rebaseForge) {
			f.override["/repos/acme/app/git/trees/"+rebaseNewTree] = status(http.StatusForbidden)
		}},
		{name: "tree that does not state truncation", failure: true, mutate: func(f *rebaseForge) {
			f.override["/repos/acme/app/git/trees/"+rebaseNewTree] = body(`{"sha":"` + rebaseNewTree + `","tree":[]}`)
		}},
		{name: "tree entry without a mode", failure: true, mutate: func(f *rebaseForge) { delete(newEntry(f, 1), "mode") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forge := newRebaseForge()
			if tc.mutate != nil {
				tc.mutate(forge)
			}
			forge.start(t)
			clean, err := IsCleanBaseRebase(WithCredential(t.Context(), "app-token", "workspace demo GitHub App"), "acme/app", rebaseBaseBranch, rebaseOldHead, rebaseNewHead)
			if clean != tc.clean || (err != nil) != tc.failure {
				t.Fatalf("IsCleanBaseRebase = %v, %v; want %v, failure %v", clean, err, tc.clean, tc.failure)
			}
			refs := 0
			for _, request := range forge.requests {
				if strings.Contains(request, "/git/ref/heads/") {
					refs++
				}
			}
			if refs != 1 {
				t.Fatalf("base branch reads = %d in %v, want 1", refs, forge.requests)
			}
		})
	}
}

// TestIsCleanBaseRebaseRefusesInvalidInput proves that a malformed input
// reaches no forge read and is never proof.
func TestIsCleanBaseRebaseRefusesInvalidInput(t *testing.T) {
	forge := newRebaseForge()
	forge.start(t)
	ctx := WithCredential(t.Context(), "app-token", "workspace demo GitHub App")
	for name, in := range map[string][4]string{
		"repository":       {"acme", rebaseBaseBranch, rebaseOldHead, rebaseNewHead},
		"empty base":       {"acme/app", "", rebaseOldHead, rebaseNewHead},
		"unsafe base":      {"acme/app", "feature/../main", rebaseOldHead, rebaseNewHead},
		"empty old head":   {"acme/app", rebaseBaseBranch, "", rebaseNewHead},
		"branch as a head": {"acme/app", rebaseBaseBranch, rebaseOldHead, "main"},
		"short new head":   {"acme/app", rebaseBaseBranch, rebaseOldHead, rebaseNewHead[:12]},
		"one head twice":   {"acme/app", rebaseBaseBranch, rebaseOldHead, rebaseOldHead},
	} {
		if clean, err := IsCleanBaseRebase(ctx, in[0], in[1], in[2], in[3]); clean || err == nil {
			t.Errorf("%s: IsCleanBaseRebase = %v, %v", name, clean, err)
		}
	}
	if clean, err := IsCleanBaseRebase(t.Context(), "acme/app", rebaseBaseBranch, rebaseOldHead, rebaseNewHead); clean || ErrorCategory(err) != ForgePermission {
		t.Errorf("missing credential: IsCleanBaseRebase = %v, %v", clean, err)
	}
	if len(forge.requests) != 0 {
		t.Fatalf("invalid input reached the forge: %v", forge.requests)
	}
}

// TestUpdatePullRequestBranch proves that the branch update is pinned to the
// expected head and that only HTTP 202 counts as accepted
// (req-review-gates-evidence AC-4.5).
func TestUpdatePullRequestBranch(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		category ForgeErrorCategory
		refused  bool
	}{
		{name: "accepted", status: http.StatusAccepted},
		{name: "unexpected success", status: http.StatusOK, category: ForgeResponse},
		{name: "head moved", status: http.StatusUnprocessableEntity, category: ForgeStatus, refused: true},
		{name: "forbidden", status: http.StatusForbidden, category: ForgePermission, refused: true},
		{name: "unavailable", status: http.StatusBadGateway, category: ForgeStatus},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				got = append(got, r.Method+" "+r.URL.Path+" "+string(raw))
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"message":"Updating pull request branch."}`))
			}))
			defer server.Close()
			oldClient, oldURL := defaultRESTHTTPClient, defaultRESTBaseURL
			defaultRESTHTTPClient, defaultRESTBaseURL = server.Client(), server.URL
			t.Cleanup(func() { defaultRESTHTTPClient, defaultRESTBaseURL = oldClient, oldURL })
			ctx := WithCredential(t.Context(), "app-token", "workspace demo GitHub App")
			err := UpdatePullRequestBranch(ctx, "acme/app", 12, rebaseOldHead)
			if ErrorCategory(err) != tc.category || (err == nil) != (tc.category == "") || MergeRefused(err) != tc.refused {
				t.Fatalf("UpdatePullRequestBranch = %v (category %q, refused %v)", err, ErrorCategory(err), MergeRefused(err))
			}
			want := `PUT /repos/acme/app/pulls/12/update-branch {"expected_head_sha":"` + rebaseOldHead + `"}`
			if len(got) != 1 || got[0] != want {
				t.Fatalf("requests = %q, want %q", got, want)
			}
			for _, head := range []string{"", "main"} {
				if err := UpdatePullRequestBranch(ctx, "acme/app", 12, head); ErrorCategory(err) != ForgeRequest {
					t.Fatalf("head %q: %v", head, err)
				}
			}
			if len(got) != 1 {
				t.Fatalf("an unpinned update reached the forge: %q", got)
			}
		})
	}
}

// TestPullRequestMergeableStateIsSeparate proves that mergeable_state reaches
// both pull request readers and never changes Mergeable.
func TestPullRequestMergeableStateIsSeparate(t *testing.T) {
	for _, tc := range []struct{ mergeable, state, want, wantState string }{
		{"true", `"behind"`, "MERGEABLE", "behind"},
		{"true", `"clean"`, "MERGEABLE", "clean"},
		{"false", `"dirty"`, "CONFLICTING", "dirty"},
		{"null", `"unknown"`, "UNKNOWN", "unknown"},
		{"true", "null", "MERGEABLE", ""},
	} {
		pull := `{"number":12,"html_url":"https://example.test/12","state":"open","mergeable":` + tc.mergeable + `,"mergeable_state":` + tc.state + `,"head":{"sha":"head","ref":"task"},"base":{"sha":"base","ref":"feature/wave-3"}}`
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/repos/acme/app/pulls" {
				_, _ = w.Write([]byte("[" + pull + "]"))
				return
			}
			_, _ = w.Write([]byte(pull))
		}))
		run := newRESTRunner(server.Client(), server.URL, "token", "workspace demo GitHub App")
		byBranch, branchErr := pullRequestForBranch(t.Context(), "acme/app", "task", run)
		byNumber, numberErr := pullRequestForNumber(t.Context(), "acme/app", 12, run)
		server.Close()
		if branchErr != nil || numberErr != nil {
			t.Fatalf("%s: %v, %v", tc.state, branchErr, numberErr)
		}
		for _, pr := range []PullRequest{byBranch, byNumber} {
			if pr.Mergeable != tc.want || pr.MergeableState != tc.wantState || pr.BaseRef != "feature/wave-3" {
				t.Errorf("mergeable=%s state=%s: got %q and %q", tc.mergeable, tc.state, pr.Mergeable, pr.MergeableState)
			}
		}
	}
}

// GitHub's issue list also holds pull requests. A labelled one is no issue.
func TestRESTRunnerReadyIssuesLeaveOutPullRequests(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		_, _ = io.WriteString(w, `[{"number":8,"title":"change","body":"diff","html_url":"https://github.test/pull/8","pull_request":{"url":"https://api.github.test/pulls/8"}},{"number":9,"title":"work","body":"text","html_url":"https://github.test/issues/9"}]`)
	}))
	defer server.Close()
	run := newRESTRunner(server.Client(), server.URL, "token", "workspace demo forge token")
	raw, err := run(t.Context(), "issue", "list", "--repo", "acme/app", "--label", ReadyLabel, "--state", "open")
	if err != nil {
		t.Fatal(err)
	}
	var issues []Issue
	if err = json.Unmarshal(raw, &issues); err != nil {
		t.Fatal(err)
	}
	if want := []Issue{{Number: 9, Title: "work", Body: "text", URL: "https://github.test/issues/9"}}; requests != 1 || !reflect.DeepEqual(issues, want) {
		t.Fatalf("issues = %+v, requests = %d, want the issue alone", issues, requests)
	}
}
