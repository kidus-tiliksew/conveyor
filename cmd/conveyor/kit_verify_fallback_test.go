package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
	"golang.org/x/sys/unix"
)

const (
	kitFallbackPassing = `{"schema_version":1,"skip_reason":null,"items":[{"kind":"package","id":"./internal/core","status":"pass","summary":"ok"}]}`
	kitFallbackSkip    = `{"schema_version":1,"skip_reason":"no Go file changed","items":[]}`
)

var kitFallbackBaseline = strings.Repeat("b", 40)

type kitFallbackFixture struct {
	*kitExecutionFixture
	e        verification.Exercise
	subject  core.VerificationSubject
	modePath string
}

// newKitFallbackFixture is newKitExecutionFixture whose attempt runs the
// fallback projection of the fixture child with a frozen baseline.
func newKitFallbackFixture(t *testing.T, timeout int) *kitFallbackFixture {
	t.Helper()
	child, err := filepath.Abs("testdata/verification-kit-runner/fallback_child.py")
	if err != nil {
		t.Fatal(err)
	}
	modePath := filepath.Join(t.TempDir(), "mode.json")
	declared := verification.Fallback{Description: "Runs the fixture fallback", Argv: []string{"python3", child, modePath}, Cwd: ".", TimeoutSeconds: timeout}
	e := declared.Exercise()
	f := newKitExecutionFixture(t, e)
	subject := core.VerificationSubject{Kind: "fallback", ContractDigest: verification.FallbackDigest(declared)}
	f.snapshot.Attempts[0].Subject = subject
	f.snapshot.Contexts[0].BaselineSHA = kitFallbackBaseline
	// As the server does, the selection freezes the declaration whose
	// projection the success rule reads.
	f.snapshot.Selections = []store.VerificationSelection{{Subjects: []store.VerificationSubjectContract{{Subject: subject, Contract: e, Fallback: &declared}}}}
	f.v.snapshot = f.snapshot
	return &kitFallbackFixture{kitExecutionFixture: f, e: e, subject: subject, modePath: modePath}
}

func (f *kitFallbackFixture) launch(t *testing.T, ctx context.Context, attemptRoot string, mode map[string]any) error {
	t.Helper()
	data, err := json.Marshal(mode)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(f.modePath, data, 0600); err != nil {
		t.Fatal(err)
	}
	return f.v.launch(ctx, f.e, f.v.root, attemptRoot, "run", f.subject, kitRelayEnvironment(), nil)
}

// observations returns the recorded fallback_result values and the count of
// execution reports.
func (f *kitFallbackFixture) observations(t *testing.T) ([]json.RawMessage, int) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var values []json.RawMessage
	reports := 0
	for _, record := range f.snapshot.Evidence {
		e := record.Envelope
		if e.Subject != f.subject {
			t.Fatalf("evidence subject %+v", e.Subject)
		}
		switch e.Type {
		case "execution_report":
			reports++
		case "state_observation":
			var p core.StateObservationPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				t.Fatal(err)
			}
			if p.Target == core.FallbackResultTarget && p.Method == core.FallbackResultMethod {
				values = append(values, p.Value)
			}
		}
	}
	return values, reports
}

// AC-11.2, AC-11.3: the child receives base, head and result path in the
// checkout, and a passing run records one execution report and one result.
func TestKitFallbackRunsWithBaseHeadAndResult(t *testing.T) {
	f := newKitFallbackFixture(t, 30)
	attemptRoot := t.TempDir()
	if err := f.launch(t, t.Context(), attemptRoot, map[string]any{"result": kitFallbackPassing}); err != nil {
		t.Fatalf("passing fallback: %v (%s)", err, kitRelayChildOutput(attemptRoot))
	}
	if f.outcome != "succeeded" {
		t.Fatalf("outcome %q: %s", f.outcome, f.explanation)
	}
	data, err := os.ReadFile(filepath.Join(attemptRoot, "run", "fallback-env.json"))
	if err != nil {
		t.Fatal(err)
	}
	var seen map[string]string
	if err = json.Unmarshal(data, &seen); err != nil {
		t.Fatal(err)
	}
	root, _ := filepath.EvalSymlinks(f.v.root)
	cwd, _ := filepath.EvalSymlinks(seen["cwd"])
	if seen["CONVEYOR_FALLBACK_BASE"] != kitFallbackBaseline || seen["CONVEYOR_FALLBACK_HEAD"] != f.order.HeadSHA || seen["CONVEYOR_FALLBACK_RESULT"] != filepath.Join(attemptRoot, "run.fallback", core.FallbackResultFile) || cwd != root {
		t.Fatalf("child saw %v", seen)
	}
	values, reports := f.observations(t)
	if reports != 1 || len(values) != 1 {
		t.Fatalf("reports=%d results=%d", reports, len(values))
	}
	result, err := core.ParseFallbackResult(values[0])
	if err != nil || result.SkipReason != nil || len(result.Items) != 1 || result.Items[0].ID != "./internal/core" || result.Items[0].Status != "pass" {
		t.Fatalf("recorded result %s: %v", values[0], err)
	}
}

// AC-11.4, AC-11.5 and the result precedence rules.
func TestKitFallbackOutcomes(t *testing.T) {
	failing := strings.Replace(kitFallbackPassing, `"status":"pass"`, `"status":"fail"`, 1)
	erroring := strings.Replace(kitFallbackPassing, `"status":"pass"`, `"status":"error"`, 1)
	cases := []struct {
		name         string
		mode         map[string]any
		timeout      int
		want, reason string
		recorded     int
	}{
		{"skip", map[string]any{"result": kitFallbackSkip}, 30, "succeeded", "", 1},
		{"fail item", map[string]any{"result": failing}, 30, "failed", "fallback item package:./internal/core fail", 1},
		{"error item", map[string]any{"result": erroring}, 30, "failed", "fallback item package:./internal/core error", 1},
		{"nonzero exit", map[string]any{"result": kitFallbackPassing, "exit": 3}, 30, "failed", "", 1},
		{"missing", map[string]any{}, 30, "blocked", "fallback_result_invalid: the result file is missing", 0},
		{"symlink", map[string]any{"result": kitFallbackPassing, "shape": "symlink"}, 30, "blocked", "fallback_result_invalid", 0},
		{"fifo", map[string]any{"shape": "fifo"}, 30, "blocked", "fallback_result_invalid", 0},
		{"directory", map[string]any{"shape": "dir"}, 30, "blocked", "fallback_result_invalid", 0},
		{"swapped directory", map[string]any{"result": kitFallbackPassing, "shape": "swap_dir"}, 30, "blocked", "fallback_result_invalid", 0},
		{"not JSON", map[string]any{"result": "{"}, 30, "blocked", "fallback_result_invalid", 0},
		{"missing skip_reason", map[string]any{"result": `{"schema_version":1,"items":[{"kind":"suite","id":"a","status":"pass","summary":""}]}`}, 30, "blocked", "fallback_result_invalid", 0},
		{"null summary", map[string]any{"result": strings.Replace(kitFallbackPassing, `"summary":"ok"`, `"summary":null`, 1)}, 30, "blocked", "fallback_result_invalid", 0},
		{"null items", map[string]any{"result": `{"schema_version":1,"skip_reason":"x","items":null}`}, 30, "blocked", "fallback_result_invalid", 0},
		{"case-variant key", map[string]any{"result": `{"schema_version":1,"skip_reason":"x","Items":[]}`}, 30, "blocked", "fallback_result_invalid", 0},
		{"oversized", map[string]any{"result": strings.Repeat(" ", core.MaxFallbackResultBytes+1)}, 30, "blocked", core.FallbackResultTooLarge, 0},
		{"timeout with a passing result", map[string]any{"result": kitFallbackPassing, "sleep": 30}, 1, "timed_out", "", 1},
		{"source change after a fail item", map[string]any{"result": failing, "touch": "changed-source"}, 30, "blocked", "source checkout", -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newKitFallbackFixture(t, tc.timeout)
			attemptRoot := t.TempDir()
			err := f.launch(t, t.Context(), attemptRoot, tc.mode)
			if f.outcome != tc.want || !strings.Contains(f.explanation, tc.reason) {
				t.Fatalf("outcome %q (%q), want %q (%q): %v child output: %s", f.outcome, f.explanation, tc.want, tc.reason, err, kitRelayChildOutput(attemptRoot))
			}
			if (tc.want == "succeeded") != (err == nil) {
				t.Fatalf("launch error %v for %s", err, tc.want)
			}
			values, reports := f.observations(t)
			if reports != 1 || (tc.recorded >= 0 && len(values) != tc.recorded) {
				t.Fatalf("reports=%d results=%d", reports, len(values))
			}
			if tc.name == "skip" {
				result, err := core.ParseFallbackResult(values[0])
				if err != nil || result.SkipReason == nil || *result.SkipReason != "no Go file changed" || len(result.Items) != 0 {
					t.Fatalf("skip recorded as %s: %v", values[0], err)
				}
			}
		})
	}
	t.Run("cancelled", func(t *testing.T) {
		f := newKitFallbackFixture(t, 30)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(500*time.Millisecond, cancel)
		if err := f.launch(t, ctx, t.TempDir(), map[string]any{"result": kitFallbackPassing, "sleep": 30}); err == nil || f.outcome != "cancelled" {
			t.Fatalf("outcome %q: %v", f.outcome, err)
		}
	})
}

// AC-11.6: a secret in a summary and in a skip reason is redacted before it
// is uploaded or printed, and the sanitized value still records.
func TestKitFallbackRedactsResult(t *testing.T) {
	for _, result := range []string{
		strings.Replace(kitFallbackPassing, `"summary":"ok"`, `"summary":"token credential-secret-fixture"`, 1),
		strings.Replace(kitFallbackSkip, "no Go file changed", "credential-secret-fixture", 1),
	} {
		f := newKitFallbackFixture(t, 30)
		if err := f.launch(t, t.Context(), t.TempDir(), map[string]any{"result": result}); err != nil || f.outcome != "succeeded" {
			t.Fatalf("outcome %q (%s): %v", f.outcome, f.explanation, err)
		}
		values, _ := f.observations(t)
		evidence, _ := json.Marshal(f.snapshot.Evidence)
		if len(values) != 1 || strings.Contains(string(evidence), "credential-secret-fixture") || strings.Contains(f.output.String(), "credential-secret-fixture") {
			t.Fatalf("secret reached evidence or output: %s", values)
		}
	}
}

// The relay refuses the reserved key and the reserved target and method, and
// still records an unrelated observation from the same child.
func TestKitFallbackRelayReserved(t *testing.T) {
	f := newKitFallbackFixture(t, 60)
	attemptRoot := t.TempDir()
	err := f.launch(t, t.Context(), attemptRoot, map[string]any{"result": kitFallbackPassing, "relay": []map[string]string{
		{"key": core.FallbackResultKey, "target": "fixture", "method": "read"},
		{"key": "forged", "target": core.FallbackResultTarget, "method": core.FallbackResultMethod},
		{"key": "item-1", "target": "fixture", "method": "read"},
	}})
	if err != nil || f.outcome != "succeeded" {
		t.Fatalf("outcome %q (%s): %v child output: %s", f.outcome, f.explanation, err, kitRelayChildOutput(attemptRoot))
	}
	data, err := os.ReadFile(filepath.Join(attemptRoot, "run", "fallback-relay.json"))
	if err != nil {
		t.Fatal(err)
	}
	var statuses []int
	if err = json.Unmarshal(data, &statuses); err != nil || len(statuses) != 3 || statuses[0] == 200 || statuses[1] == 200 || statuses[2] != 200 {
		t.Fatalf("relay statuses %v: %v", statuses, err)
	}
	values, _ := f.observations(t)
	keys := map[string]bool{}
	for _, record := range f.snapshot.Evidence {
		keys[record.Envelope.SubmissionKey] = true
	}
	if len(values) != 1 || !keys["item-1"] || keys["forged"] {
		t.Fatalf("results=%d keys=%v", len(values), keys)
	}
}

// The size boundary of one evidence item: a result whose validated envelope is exactly
// core.MaxVerificationEvidenceBytes records, one byte more gives
// result_too_large, and the limit is reached only through JSON escaping.
func TestKitFallbackResultSizeBoundary(t *testing.T) {
	for _, actor := range []string{"worker:test", "worker:longer-than-local-validation"} {
		t.Run(actor, func(t *testing.T) { testKitFallbackResultSize(t, actor) })
	}
}

func testKitFallbackResultSize(t *testing.T, actor string) {
	f := newKitFallbackFixture(t, 30)
	f.evidenceActor = actor
	captured := time.Date(2026, 12, 16, 7, 0, 0, 123456789, time.UTC)
	// cost adds k bytes to the envelope: '<' encodes as six bytes and 'x'
	// as one, spread over 200 items of at most 512 characters.
	result := func(k int) string {
		items := make([]string, 200)
		for i := range items {
			summary := ""
			if budget := k - i*512*6; budget > 0 {
				lt := min(budget/6, 512)
				summary = strings.Repeat("<", lt)
				if lt < 512 && i == k/(512*6) {
					summary += strings.Repeat("x", min(budget%6, 512-lt))
				}
			}
			items[i] = fmt.Sprintf(`{"kind":"suite","id":"s%03d","status":"pass","summary":%q}`, i, summary)
		}
		return `{"schema_version":1,"skip_reason":null,"items":[` + strings.Join(items, ",") + `]}`
	}
	read := func(k int) (kitFallbackResult, int) {
		dir := t.TempDir()
		data := result(k)
		if err := os.WriteFile(filepath.Join(dir, core.FallbackResultFile), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer unix.Close(fd)
		return f.v.readFallbackResult(fd, "run", f.subject, kitRelayEnvironment(), captured), len(data)
	}
	envelope := func(r kitFallbackResult) int {
		var request struct {
			Evidence []json.RawMessage `json:"evidence"`
		}
		if err := json.Unmarshal(r.batch, &request); err != nil || len(request.Evidence) != 1 {
			t.Fatalf("batch: %v", err)
		}
		// Measure the authenticated envelope, not the runner's placeholder.
		var e core.VerificationEvidence
		if err := json.Unmarshal(request.Evidence[0], &e); err != nil {
			t.Fatal(err)
		}
		e.SubmittedBy = actor
		return len(core.JSONPayload(e))
	}
	base, _ := read(0)
	if base.failure != "" {
		t.Fatal(base.failure)
	}
	k := core.MaxVerificationEvidenceBytes - envelope(base)
	at, fileSize := read(k)
	if at.failure != "" || envelope(at) != core.MaxVerificationEvidenceBytes {
		t.Fatalf("at the limit: failure=%q", at.failure)
	}
	if fileSize > core.MaxFallbackResultBytes/2 {
		t.Fatalf("file of %d bytes reaches the limit without escaping", fileSize)
	}
	for i := range 2 {
		r, _ := read(k + i)
		if r.failure != "" || envelope(r) != core.MaxVerificationEvidenceBytes+i {
			t.Fatalf("before upload (+%d): %q", i, r.failure)
		}
		if err := f.v.fallbackAwareUploadAt(t.TempDir(), &r)(context.Background(), r.batch); err != nil {
			t.Fatal(err)
		}
		state, reason := kitFallbackOutcome(r)
		if i == 0 && state != "succeeded" || i == 1 && (state != "blocked" || reason != core.FallbackResultTooLarge) {
			t.Fatalf("after upload (+%d): %s %s", i, state, reason)
		}
		if values, _ := f.observations(t); len(values) != 1 {
			t.Fatalf("after upload (+%d): got %d observations, want only the exact-limit item", i, len(values))
		}
	}
}

// The base probe refuses a baseline missing from the checkout without a
// fetch, including in a promisor partial clone.
func TestKitBaselineProbe(t *testing.T) {
	git := func(dir string, args ...string) string {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", dir}, args...)...)
		command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		out, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	remote := t.TempDir()
	git(remote, "init", "-q")
	git(remote, "config", "uploadpack.allowFilter", "true")
	git(remote, "-c", "user.name=f", "-c", "user.email=f@example.invalid", "commit", "-q", "--allow-empty", "-m", "base")
	base := git(remote, "rev-parse", "HEAD")
	git(remote, "-c", "user.name=f", "-c", "user.email=f@example.invalid", "commit", "-q", "--allow-empty", "-m", "unfetched")
	unfetched := git(remote, "rev-parse", "HEAD")
	git(remote, "update-ref", "refs/heads/master", base)
	git(remote, "update-ref", "refs/heads/main", base)
	full := t.TempDir()
	git(full, "clone", "-q", "file://"+remote, ".")
	if err := kitBaselineProbe(t.Context(), full, base); err != nil {
		t.Fatalf("present baseline: %v", err)
	}
	var admission *kitAdmissionError
	if err := kitBaselineProbe(t.Context(), full, unfetched); !errors.As(err, &admission) || !strings.Contains(err.Error(), "git fetch origin "+unfetched) {
		t.Fatalf("missing baseline: %v", err)
	}
	partial := t.TempDir()
	git(partial, "clone", "-q", "--filter=blob:none", "file://"+remote, ".")
	var requests atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.NotFound(w, r)
	}))
	defer origin.Close()
	git(partial, "remote", "set-url", "origin", origin.URL)
	if err := kitBaselineProbe(t.Context(), partial, unfetched); !errors.As(err, &admission) {
		t.Fatalf("partial clone missing baseline: %v", err)
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("probe made %d remote requests", n)
	}
	t.Run("promisor remote without lazy-fetch switch", func(t *testing.T) {
		promisor := t.TempDir()
		git(promisor, "clone", "-q", "file://"+remote, ".")
		git(promisor, "config", "remote.origin.promisor", "true")
		git(promisor, "remote", "set-url", "origin", origin.URL)
		if partial := git(promisor, "config", "--default", "", "--get", "extensions.partialClone"); partial != "" {
			t.Fatalf("promisor fixture is a partial clone: %q", partial)
		}
		realGit, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		shimDir := t.TempDir()
		shim := "#!/bin/sh\nfor arg in \"$@\"; do\n  if [ \"$arg\" = \"--no-lazy-fetch\" ]; then\n    echo 'unknown option: --no-lazy-fetch' >&2\n    exit 129\n  fi\ndone\nexec '" + strings.ReplaceAll(realGit, "'", "'\\''") + "' \"$@\"\n"
		if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(shim), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		requests.Store(0)
		if err := kitBaselineProbe(t.Context(), promisor, unfetched); !errors.As(err, &admission) || !strings.Contains(err.Error(), "--no-lazy-fetch") || !strings.Contains(err.Error(), "git fetch origin "+unfetched) {
			t.Fatalf("promisor-only clone missing baseline: %v", err)
		}
		if n := requests.Load(); n != 0 {
			t.Fatalf("promisor probe made %d remote requests", n)
		}
	})

	f := newKitFallbackRecoveryFixture(t)
	root := f.v.root
	f.snapshot.Contexts[0].BaselineSHA = unfetched
	f.snapshot.Obligations = nil
	dir := t.TempDir()
	options := kitVerifyOptions{contextID: "context", configSource: "flag", configPath: filepath.Join(dir, "config.yaml"), coveragePath: filepath.Join(dir, "coverage.json"), attemptRoot: filepath.Join(dir, "attempts")}
	if err := os.WriteFile(options.configPath, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	coverage := store.VerificationCoverage{Sources: []store.VerificationCoverageSource{}, ObligationIDs: []string{}, Justification: "Only the fallback applies"}
	if err := os.WriteFile(options.coveragePath, core.JSONPayload(coverage), 0600); err != nil {
		t.Fatal(err)
	}
	var progress atomic.Int32
	f.onProgressArrival = func(context.Context) { progress.Add(1) }
	err := verifyKits(t.Context(), f.v.rpc, root, "task", options, &f.output)
	if progress.Load() != 1 || f.starts != 0 || f.uploads != 0 || f.outcome != "" {
		t.Fatalf("progress=%d starts=%d uploads=%d outcome=%q err=%v", progress.Load(), f.starts, f.uploads, f.outcome, err)
	}
	if !errors.As(err, &admission) || !strings.Contains(f.output.String(), "git fetch origin "+unfetched) || !strings.Contains(f.output.String(), `outcome "operator_action_required"`) {
		t.Fatalf("missing baseline checkpoint: %v\n%s", err, f.output.String())
	}
}

// A local fallback that differs from the frozen digest stops before start.
func TestKitFallbackDigestMismatchStopsBeforeStart(t *testing.T) {
	f := newKitFallbackFixture(t, 30)
	err := f.v.run(t.Context(), store.VerificationSubjectContract{Subject: f.subject, Contract: f.e}, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "fallback digest differs") {
		t.Fatalf("digest mismatch: %v", err)
	}
	if f.starts != 0 {
		t.Fatalf("started %d attempts", f.starts)
	}
}
