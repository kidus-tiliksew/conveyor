package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

type submitTransport struct {
	target    *url.URL
	transport http.RoundTripper
}

func (s submitTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	u := *r.URL
	clone.URL = &u
	if u.Host == "api.github.com" {
		clone.URL.Scheme = s.target.Scheme
		clone.URL.Host = s.target.Host
	}
	return s.transport.RoundTrip(clone)
}

func TestSubmitTaskPushCreateReuseAndRedaction(t *testing.T) {
	directory := t.TempDir()
	origin := filepath.Join(directory, "origin.git")
	primary := filepath.Join(directory, "primary")
	taskdir := filepath.Join(directory, "task")
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(directory, "init", "--bare", origin)
	git(directory, "init", "-b", "main", primary)
	git(primary, "config", "user.name", "Test")
	git(primary, "config", "user.email", "test@example.com")
	git(primary, "commit", "--allow-empty", "-m", "base")
	git(primary, "remote", "add", "origin", "file://"+origin)
	git(primary, "push", "origin", "main")
	git(primary, "worktree", "add", "-b", "conveyor/task-one", taskdir, "main")
	git(taskdir, "commit", "--allow-empty", "-m", "task")
	head := git(taskdir, "rev-parse", "HEAD")
	// A host credential helper supplies the same credential to Git and the API.
	secret := "local-secret<&>"
	helper := filepath.Join(directory, "credential-helper")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\nprintf '%s\\n' 'username=test' 'password="+secret+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	git(primary, "config", "credential.helper", helper)
	t.Setenv(localGitTokenEnv, "")
	t.Setenv(gitAskPassModeEnv, "")
	t.Setenv(gitAskPassTokenEnv, "")
	t.Setenv("GIT_CONFIG_COUNT", "")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	// Xcode's system gitconfig sets credential.helper=osxkeychain, which would
	// answer before the fixture helper.
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	exists, failSubmit, failPR, refuseTemplate := false, true, false, true
	creates, submits, forgeCalls, templates := 0, 0, 0, 0
	const addressRefusal = `{"error":"submission_public_url","message":"Conveyor cannot link this pull request to its task because CONVEYOR_PUBLIC_URL is not set.","unchanged":"This request changed nothing.","next_step":{"actor":"operator","text":"The person who runs the server must set CONVEYOR_PUBLIC_URL on the daemon to a safe public HTTP or HTTPS dashboard address and restart it."}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/pull-request-template"):
			if r.URL.Query().Get("session_id") != "session" || r.URL.Query().Get("workspace_id") != "demo" {
				t.Errorf("template query %s", r.URL)
			}
			templates++
			if refuseTemplate {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, addressRefusal)
				return
			}
			json.NewEncoder(w).Encode(workorder.PullRequestTemplate{TaskID: "one", Repository: "acme/app", RepositoryURL: "file://" + origin, Branch: "conveyor/task-one", Base: "main", Title: "Task", Body: "Task body"})
		case strings.HasSuffix(r.URL.Path, "/submit-for-review"):
			submits++
			var request map[string]string
			json.NewDecoder(r.Body).Decode(&request)
			if request["head_sha"] != head || git(origin, "rev-parse", "refs/heads/conveyor/task-one") != head {
				t.Error("submission did not name pushed head")
			}
			if failSubmit {
				http.Error(w, "retry submission", 409)
				return
			}
			fmt.Fprint(w, `{"pr_url":"https://github.com/acme/app/pull/7","await_review":true}`)
		case r.URL.Path == "/repos/acme/app/pulls":
			forgeCalls++
			if r.Header.Get("Authorization") != "Bearer "+secret {
				t.Errorf("wrong local credential")
			}
			if failPR {
				encoded, _ := json.Marshal(secret)
				w.WriteHeader(http.StatusUnprocessableEntity)
				json.NewEncoder(w).Encode(map[string]string{"message": secret + " " + base64.StdEncoding.EncodeToString([]byte(secret)) + " " + string(encoded)})
				return
			}
			if r.Method == http.MethodPost {
				creates++
				exists = true
				fmt.Fprint(w, `{"html_url":"https://github.com/acme/app/pull/7"}`)
				return
			}
			if !exists {
				fmt.Fprint(w, `[]`)
				return
			}
			fmt.Fprintf(w, `[{"number":7,"html_url":"https://github.com/acme/app/pull/7","head":{"sha":%q,"ref":"conveyor/task-one"},"base":{"sha":"base-sha","ref":"main"}}]`, head)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	target, _ := url.Parse(server.URL)
	previous := http.DefaultClient.Transport
	http.DefaultClient.Transport = submitTransport{target: target, transport: http.DefaultTransport}
	t.Cleanup(func() { http.DefaultClient.Transport = previous })
	c, err := (&client{base: server.URL, token: "conveyor-bearer", workspace: "demo"}).withLocalGitCredential()
	if err != nil {
		t.Fatal(err)
	}
	// Git writes one line to the trace for each command, so an attempted push
	// shows even when it fails. The refs prove that nothing reached the origin.
	trace := filepath.Join(directory, "git-trace")
	t.Setenv("GIT_TRACE", trace)
	pushes := func() int {
		t.Helper()
		raw, readErr := os.ReadFile(trace)
		if readErr != nil && !os.IsNotExist(readErr) {
			t.Fatal(readErr)
		}
		return strings.Count(string(raw), "built-in: git push")
	}
	refs := git(origin, "for-each-ref")
	_, err = c.submitTask(t.Context(), "one", "order", "session", taskdir, nil)
	want := "Conveyor cannot link this pull request to its task because CONVEYOR_PUBLIC_URL is not set. This request changed nothing. Next: The operator: The person who runs the server must set CONVEYOR_PUBLIC_URL on the daemon to a safe public HTTP or HTTPS dashboard address and restart it."
	if err == nil || !strings.HasSuffix(err.Error(), want) || templates != 1 {
		t.Fatalf("refused template err=%v templates=%d", err, templates)
	}
	if pushes() != 0 || git(origin, "for-each-ref") != refs || forgeCalls != 0 || submits != 0 {
		t.Fatalf("a refused template led to %d pushes, %d GitHub calls and %d submissions; refs %q", pushes(), forgeCalls, submits, git(origin, "for-each-ref"))
	}
	refuseTemplate = false
	if _, err = c.submitTask(context.Background(), "one", "order", "session", taskdir, nil); err == nil || !strings.Contains(err.Error(), "retry submission") {
		t.Fatalf("first err=%v", err)
	}
	if pushes() == 0 || git(origin, "for-each-ref") == refs || forgeCalls == 0 || creates != 1 {
		t.Fatalf("the accepted template led to %d pushes, %d GitHub calls and %d new pull requests", pushes(), forgeCalls, creates)
	}
	failSubmit = false
	result, err := c.submitTask(t.Context(), "one", "order", "session", taskdir, nil)
	if err != nil || result["pr_url"] == nil || creates != 1 || submits != 2 {
		t.Fatalf("retry result=%v err=%v creates=%d submits=%d", result, err, creates, submits)
	}
	if git(taskdir, "config", "branch.conveyor/task-one.remote") != "origin" || git(taskdir, "config", "branch.conveyor/task-one.merge") != "refs/heads/conveyor/task-one" {
		t.Fatal("task branch has no upstream tracking")
	}
	// A repeated handoff after an accepted submission rereads the template,
	// pushes the unchanged head, reuses the open PR, and resubmits that exact
	// head so the server can replay its recorded result.
	replayed, err := c.submitTask(t.Context(), "one", "order", "session", taskdir, nil)
	if err != nil || replayed["pr_url"] == nil || creates != 1 || submits != 3 || git(origin, "rev-parse", "refs/heads/conveyor/task-one") != head {
		t.Fatalf("repeated handoff result=%v err=%v creates=%d submits=%d", replayed, err, creates, submits)
	}
	failPR = true
	_, err = c.submitTask(t.Context(), "one", "order", "session", taskdir, nil)
	jsonSecret, _ := json.Marshal(secret)
	if err == nil || strings.Contains(err.Error(), string(jsonSecret[1:len(jsonSecret)-1])) || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), base64.StdEncoding.EncodeToString([]byte(secret))) || !strings.Contains(err.Error(), submitCredentialRemedy) {
		t.Fatalf("unsafe/unhelpful error=%v", err)
	}
	if git(origin, "rev-parse", "refs/heads/conveyor/task-one") != head {
		t.Fatal("failure changed pushed work")
	}
	failPR = false
	hook := filepath.Join(origin, "hooks", "pre-receive")
	encoded := base64.StdEncoding.EncodeToString([]byte(secret))
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nprintf '%s\\n' '"+secret+" "+encoded+"' >&2\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	git(taskdir, "commit", "--allow-empty", "-m", "next")
	_, err = c.submitTask(t.Context(), "one", "order", "session", taskdir, nil)
	if err == nil || !strings.Contains(err.Error(), "push task branch") || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), encoded) || !strings.Contains(err.Error(), submitCredentialRemedy) {
		t.Fatalf("push failure error=%v", err)
	}
	if git(origin, "rev-parse", "refs/heads/conveyor/task-one") != head {
		t.Fatal("refused push changed remote head")
	}
	if _, err = c.submitTask(t.Context(), "one", "order", "session", primary, nil); err == nil || !strings.Contains(err.Error(), "dedicated task worktree") {
		t.Fatalf("primary err=%v", err)
	}
}

// The shipped configuration guide tells operators that GitHub submissions
// need the public address, and how to set it on a server that already runs.
func TestSubmissionAddressGuide(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "configuration.md"))
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if !strings.HasPrefix(line, "| `CONVEYOR_PUBLIC_URL` |") {
			continue
		}
		for _, sentence := range []string{
			"GitHub submissions need this public dashboard address.",
			"On an existing deployment, set `CONVEYOR_PUBLIC_URL` on the daemon and restart it before the next GitHub submission.",
		} {
			if !strings.Contains(line, sentence) {
				t.Errorf("the CONVEYOR_PUBLIC_URL row does not say %q: %s", sentence, line)
			}
		}
		return
	}
	t.Fatal("the guide has no CONVEYOR_PUBLIC_URL row")
}

// TestSubmitReviewSeatsFlag proves --review-seats is an optional integer flag
// whose invalid values are refused before any client, credential, template,
// push, or pull-request effect (feature-review-seat-minimum RS-4).
func TestSubmitReviewSeatsFlag(t *testing.T) {
	flag := submitCmd().Flags().Lookup("review-seats")
	if flag == nil || flag.Value.Type() != "int" || flag.DefValue != "0" || flag.Changed {
		t.Fatalf("review-seats flag=%+v", flag)
	}
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"one", "--review-seats", "0"}, "--review-seats must be at least 1"},
		{[]string{"one", "--review-seats=-2"}, "--review-seats must be at least 1"},
		{[]string{"one", "--review-seats", "two"}, "invalid argument"},
		{[]string{"one", "--review-seats", "2.5"}, "invalid argument"},
	} {
		// No server is reachable here: a refusal that reached a client,
		// credential, or network step would fail differently.
		t.Setenv("CONVEYOR_WORK_ORDER_ID", "order")
		t.Setenv("CONVEYOR_SESSION_ID", "session")
		cmd := submitCmd()
		cmd.SetArgs(test.args)
		cmd.SetOut(new(strings.Builder))
		cmd.SetErr(new(strings.Builder))
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("%v err=%v, want %q", test.args, err, test.want)
		}
	}
}

func TestSubmitGovernanceFlagsRefuseBeforeEffects(t *testing.T) {
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"one", "--governance-preview", "--skip-design", "DESIGN-1=no"}, "--governance-preview cannot be combined"},
		{[]string{"one", "--governance-preview", "--attach-design", "DESIGN-1"}, "--governance-preview cannot be combined"},
		{[]string{"one", "--skip-design", "DESIGN-1="}, "skip reason is required"},
		{[]string{"one", "--skip-design", "DESIGN-1=   "}, "skip reason is required"},
		{[]string{"one", "--skip-design", "DESIGN-1=because", "--skip-design", "DESIGN-1=again"}, "repeated design_id"},
		{[]string{"one", "--skip-design", "DESIGN-1=" + strings.Repeat("x", 1001)}, "reason exceeds"},
		{[]string{"one", "--attach-design", ""}, "--attach-design requires a design id"},
	} {
		t.Setenv("CONVEYOR_WORK_ORDER_ID", "order")
		t.Setenv("CONVEYOR_SESSION_ID", "session")
		cmd := submitCmd()
		cmd.SetArgs(test.args)
		cmd.SetOut(new(strings.Builder))
		cmd.SetErr(new(strings.Builder))
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("%v err=%v, want %q", test.args, err, test.want)
		}
	}
	got, err := parseSubmitGovernanceFlags(false, []string{"DESIGN-1=left=right"}, nil)
	if err != nil || len(got) != 1 || got[0].Reason != "left=right" {
		t.Fatalf("equals reason=%+v err=%v", got, err)
	}
}

// TestSubmitTaskReviewSeatsRequest proves conveyor submit sends review_seats
// as a JSON integer only when declared, beside the exact pushed head, keeps
// the retry path, and refuses an invalid count before any request
// (feature-review-seat-minimum RS-4).
func TestSubmitTaskReviewSeatsRequest(t *testing.T) {
	directory := t.TempDir()
	origin := filepath.Join(directory, "origin.git")
	primary := filepath.Join(directory, "primary")
	taskdir := filepath.Join(directory, "task")
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(directory, "init", "--bare", origin)
	git(directory, "init", "-b", "main", primary)
	git(primary, "config", "user.name", "Test")
	git(primary, "config", "user.email", "test@example.com")
	git(primary, "commit", "--allow-empty", "-m", "base")
	git(primary, "remote", "add", "origin", "file://"+origin)
	git(primary, "push", "origin", "main")
	git(primary, "worktree", "add", "-b", "conveyor/task-one", taskdir, "main")
	git(taskdir, "commit", "--allow-empty", "-m", "task")
	head := git(taskdir, "rev-parse", "HEAD")
	t.Setenv(localGitTokenEnv, "explicit-secret")
	t.Setenv(gitAskPassModeEnv, "")
	t.Setenv(gitAskPassTokenEnv, "")
	t.Setenv("GIT_CONFIG_COUNT", "")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	requests, failSubmit := 0, false
	var bodies []map[string]json.RawMessage
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		switch {
		case strings.HasSuffix(r.URL.Path, "/pull-request-template"):
			json.NewEncoder(w).Encode(workorder.PullRequestTemplate{TaskID: "one", Repository: "acme/app", RepositoryURL: "file://" + origin, Branch: "conveyor/task-one", Base: "main", Title: "Task", Body: "Task body"})
		case strings.HasSuffix(r.URL.Path, "/submit-for-review"):
			var body map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("submit body: %v", err)
			}
			bodies = append(bodies, body)
			if failSubmit {
				http.Error(w, "retry submission explicit-secret", http.StatusConflict)
				return
			}
			fmt.Fprint(w, `{"pr_url":"https://github.com/acme/app/pull/7","await_review":true,"review_seats":4,"review_seats_applied":true}`)
		case r.URL.Path == "/repos/acme/app/pulls" && r.Method == http.MethodGet:
			fmt.Fprintf(w, `[{"number":7,"html_url":"https://github.com/acme/app/pull/7","head":{"sha":%q,"ref":"conveyor/task-one"},"base":{"sha":"base-sha","ref":"main"}}]`, head)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	target, _ := url.Parse(server.URL)
	previous := http.DefaultClient.Transport
	http.DefaultClient.Transport = submitTransport{target: target, transport: http.DefaultTransport}
	t.Cleanup(func() { http.DefaultClient.Transport = previous })
	c, err := (&client{base: server.URL, token: "conveyor-bearer", workspace: "demo"}).withLocalGitCredential()
	if err != nil {
		t.Fatal(err)
	}

	zero := 0
	if _, err = c.submitTask(t.Context(), "one", "order", "session", taskdir, &zero); err == nil || !strings.Contains(err.Error(), "--review-seats must be at least 1") || requests != 0 {
		t.Fatalf("invalid count err=%v requests=%d", err, requests)
	}
	if _, err = c.submitTask(t.Context(), "one", "order", "session", taskdir, nil); err != nil {
		t.Fatal(err)
	}
	four := 4
	failSubmit = true
	if _, err = c.submitTask(t.Context(), "one", "order", "session", taskdir, &four); err == nil || !strings.Contains(err.Error(), "retry submission") || strings.Contains(err.Error(), "explicit-secret") {
		t.Fatalf("failed submit err=%v", err)
	}
	failSubmit = false
	result, err := c.submitTask(t.Context(), "one", "order", "session", taskdir, &four)
	if err != nil || result["review_seats"] != float64(4) || result["review_seats_applied"] != true {
		t.Fatalf("declared result=%v err=%v", result, err)
	}
	if len(bodies) != 3 || git(origin, "rev-parse", "refs/heads/conveyor/task-one") != head {
		t.Fatalf("submit bodies=%d", len(bodies))
	}
	for i, body := range bodies {
		if string(body["head_sha"]) != `"`+head+`"` || string(body["session_id"]) != `"session"` || string(body["workspace_id"]) != `"demo"` {
			t.Fatalf("body %d=%s", i, core.JSONPayload(body))
		}
		for _, field := range []string{"harness", "model", "effort"} {
			if _, present := body[field]; present {
				t.Fatalf("body %d carries %s", i, field)
			}
		}
	}
	if _, present := bodies[0]["review_seats"]; present {
		t.Fatalf("omitted flag sent review_seats: %s", core.JSONPayload(bodies[0]))
	}
	for _, body := range bodies[1:] {
		if string(body["review_seats"]) != "4" {
			t.Fatalf("declared body=%s", core.JSONPayload(body))
		}
	}
	// Without notes the body has no submission_notes field. With notes the
	// field carries them beside the same head.
	for i, body := range bodies {
		if _, present := body["submission_notes"]; present {
			t.Fatalf("body %d without notes sent submission_notes: %s", i, core.JSONPayload(body))
		}
	}
	notes := "Done criteria:\n1. The command sends notes."
	if _, err = c.submitTaskWithOptions(t.Context(), "one", "order", "session", taskdir, nil, false, nil, nil, notes); err != nil {
		t.Fatal(err)
	}
	var sent string
	if len(bodies) != 4 || json.Unmarshal(bodies[3]["submission_notes"], &sent) != nil || sent != notes || string(bodies[3]["head_sha"]) != `"`+head+`"` {
		t.Fatalf("notes body=%s", core.JSONPayload(bodies[len(bodies)-1]))
	}
	before := requests
	if _, err = c.submitTaskWithOptions(t.Context(), "one", "order", "session", taskdir, nil, true, nil, nil, notes); err == nil || !strings.Contains(err.Error(), "--governance-preview cannot be combined with --notes") || requests != before {
		t.Fatalf("preview with notes err=%v requests=%d→%d", err, before, requests)
	}
}

// TestSubmitNotesFlags proves --notes and --notes-file read, trim, and check
// submission notes by the server's rule, and that every refusal comes before
// any client, credential, template, push, or pull-request effect.
func TestSubmitNotesFlags(t *testing.T) {
	directory := t.TempDir()
	file := filepath.Join(directory, "notes.md")
	if err := os.WriteFile(file, []byte("\n# Handoff\n\n- Done criteria mapped.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	invalid := filepath.Join(directory, "invalid.md")
	if err := os.WriteFile(invalid, []byte("bad \xff byte"), 0o600); err != nil {
		t.Fatal(err)
	}
	long := filepath.Join(directory, "long.md")
	if err := os.WriteFile(long, []byte(strings.Repeat("n", store.MaxSubmissionNotesBytes+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name              string
		notesSet, fileSet bool
		notes, file, want string
		preview           bool
		wantErr           string
	}{
		{name: "none"},
		{name: "flag", notesSet: true, notes: "  Inline notes.  ", want: "Inline notes."},
		{name: "empty flag", notesSet: true, notes: "   "},
		{name: "file", fileSet: true, file: file, want: "# Handoff\n\n- Done criteria mapped."},
		{name: "both", notesSet: true, notes: "a", fileSet: true, file: file, wantErr: "--notes and --notes-file cannot be combined"},
		{name: "both with empty path", notesSet: true, notes: "a", fileSet: true, wantErr: "--notes and --notes-file cannot be combined"},
		{name: "empty path", fileSet: true, wantErr: "--notes-file requires a file path"},
		{name: "blank path", fileSet: true, file: "  ", wantErr: "--notes-file requires a file path"},
		{name: "preview", notesSet: true, notes: "a", preview: true, wantErr: "--governance-preview cannot be combined with --notes"},
		{name: "preview with empty path", fileSet: true, preview: true, wantErr: "--governance-preview cannot be combined with --notes"},
		{name: "missing file", fileSet: true, file: filepath.Join(directory, "absent.md"), wantErr: "read submission notes"},
		{name: "long file", fileSet: true, file: long, wantErr: "submission_notes is 32769 bytes; the limit is 32768 bytes"},
		{name: "invalid file bytes", fileSet: true, file: invalid, wantErr: "valid UTF-8"},
		{name: "control", notesSet: true, notes: "nul \x00", wantErr: "control characters"},
	} {
		got, err := submitNotesFromFlags(test.notesSet, test.notes, test.fileSet, test.file, test.preview)
		if test.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("%s: err=%v, want %q", test.name, err, test.wantErr)
			}
			continue
		}
		if err != nil || got != test.want {
			t.Fatalf("%s: notes=%q err=%v, want %q", test.name, got, err, test.want)
		}
	}
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"one", "--notes", "a", "--notes-file", file}, "--notes and --notes-file cannot be combined"},
		{[]string{"one", "--governance-preview", "--notes", "a"}, "--governance-preview cannot be combined with --notes"},
		{[]string{"one", "--notes-file", filepath.Join(directory, "absent.md")}, "read submission notes"},
		{[]string{"one", "--notes-file", long}, "the limit is 32768 bytes"},
		{[]string{"one", "--notes-file="}, "--notes-file requires a file path"},
		{[]string{"one", "--notes-file", ""}, "--notes-file requires a file path"},
		{[]string{"one", "--notes", "a", "--notes-file="}, "--notes and --notes-file cannot be combined"},
		{[]string{"one", "--governance-preview", "--notes-file="}, "--governance-preview cannot be combined with --notes"},
	} {
		// No server is reachable here: a refusal that reached a client,
		// credential, or network step would fail differently.
		t.Setenv("CONVEYOR_WORK_ORDER_ID", "order")
		t.Setenv("CONVEYOR_SESSION_ID", "session")
		cmd := submitCmd()
		cmd.SetArgs(test.args)
		cmd.SetOut(new(strings.Builder))
		cmd.SetErr(new(strings.Builder))
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("%v err=%v, want %q", test.args, err, test.want)
		}
	}
}
