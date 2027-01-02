package github

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The changed-file reader keeps both names of a rename and GitHub's per-file
// counts, and it refuses any answer that would make it guess a count.
func TestCompareChangedFiles(t *testing.T) {
	file := func(name, previous, status string, additions, deletions string) string {
		entry := fmt.Sprintf(`{"sha":"abc","filename":%q,"status":%q,"additions":%s,"deletions":%s,"changes":1`, name, status, additions, deletions)
		if previous != "" {
			entry += fmt.Sprintf(`,"previous_filename":%q`, previous)
		}
		return entry + "}"
	}
	for _, tc := range []struct {
		name, body, cause string
		want              int
	}{
		{name: "empty", body: `{"files":[]}`},
		{name: "edit and rename", body: `{"files":[` + file("a.go", "", "modified", "3", "1") + `,` + file("src/b.go", "gen/b.go", "renamed", "2", "9") + `,` + file("big.txt", "", "modified", "9000", "0") + `]}`, want: 3},
		{name: "missing count keeps every name", body: `{"files":[{"filename":"a.go","status":"modified","deletions":1,"changes":1},` + file("docs/rules.yaml", ".conveyor/verification.yaml", "renamed", "0", "0") + `]}`, want: 2},
		{name: "rename without old name", body: `{"files":[` + file("b.go", "", "renamed", "0", "0") + `]}`, cause: "old name"},
		{name: "repeated name", body: `{"files":[` + file("a.go", "", "modified", "1", "1") + `,` + file("a.go", "", "modified", "1", "1") + `]}`, cause: "repeated"},
		{name: "unsafe old name", body: `{"files":[` + file("b.go", "../x", "renamed", "0", "0") + `]}`, cause: "invalid"},
		{name: "backslash", body: `{"files":[` + file(`a\\b.go`, "", "modified", "1", "1") + `]}`, cause: "invalid"},
		{name: "missing files", body: `{}`, cause: "files"},
		{name: "at limit", cause: "300-file limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/repos/acme/app/compare/base-sha...head-sha" {
					t.Errorf("request %s", r.URL)
				}
				body := tc.body
				if body == "" {
					files := make([]string, compareFileLimit)
					for i := range files {
						files[i] = file(fmt.Sprintf("file-%d", i), "", "modified", "1", "0")
					}
					body = `{"files":[` + strings.Join(files, ",") + `]}`
				}
				fmt.Fprint(w, body)
			}))
			defer server.Close()
			files, err := compareChangedFiles(t.Context(), "acme/app", "base-sha", "head-sha", newRESTRunner(server.Client(), server.URL, "workspace-token", "workspace demo GitHub App"))
			if tc.cause != "" {
				if err == nil || !strings.Contains(err.Error(), tc.cause) {
					t.Fatalf("files=%+v err=%v, want %q", files, err, tc.cause)
				}
				return
			}
			if err != nil || len(files) != tc.want {
				t.Fatalf("files=%+v err=%v", files, err)
			}
			if tc.name == "missing count keeps every name" {
				if files[0].Additions != nil || *files[0].Deletions != 1 || files[1].PreviousPath != ".conveyor/verification.yaml" {
					t.Fatalf("files=%+v, want the unknown count left nil and the rename kept", files)
				}
			}
			if tc.want == 3 {
				if files[1].Path != "src/b.go" || files[1].PreviousPath != "gen/b.go" || *files[1].Additions != 2 || *files[1].Deletions != 9 || files[0].PreviousPath != "" || *files[2].Additions != 9000 {
					t.Fatalf("files=%+v", files)
				}
			}
		})
	}
}

// One operation reads a commit pair's paths and then its files with one
// GitHub request. Without the operation cache nothing is kept.
func TestCompareCacheSharesOneComparison(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		fmt.Fprint(w, `{"files":[{"sha":"abc","filename":"a.go","status":"modified","additions":4,"deletions":1,"changes":5}]}`)
	}))
	defer server.Close()
	run := newRESTRunner(server.Client(), server.URL, "workspace-token", "workspace demo GitHub App")
	ctx := WithCompareCache(t.Context())
	if WithCompareCache(ctx) != ctx {
		t.Fatal("a second cache replaced the operation's cache")
	}
	if _, found, _ := CachedChangedFiles(ctx, "acme/app", "base-sha", "head-sha"); found {
		t.Fatal("an empty cache answered")
	}
	if paths, err := compareChangedPaths(ctx, "acme/app", "base-sha", "head-sha", run); err != nil || len(paths) != 1 {
		t.Fatalf("paths=%v err=%v", paths, err)
	}
	files, found, err := CachedChangedFiles(ctx, "acme/app", "base-sha", "head-sha")
	if err != nil || !found || len(files) != 1 || *files[0].Additions != 4 {
		t.Fatalf("cached files=%+v found=%v err=%v", files, found, err)
	}
	if _, err := compareChangedFiles(ctx, "acme/app", "base-sha", "head-sha", run); err != nil || calls != 1 {
		t.Fatalf("calls=%d err=%v, want one request", calls, err)
	}
	if _, found, _ := CachedChangedFiles(ctx, "acme/app", "base-sha", "other-head"); found {
		t.Fatal("another commit pair answered from the cache")
	}
	if _, err := compareChangedFiles(t.Context(), "acme/app", "base-sha", "head-sha", run); err != nil || calls != 2 {
		t.Fatalf("calls=%d err=%v, want a new request without the cache", calls, err)
	}
}
