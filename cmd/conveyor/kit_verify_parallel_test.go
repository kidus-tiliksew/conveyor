package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

const (
	kitParallelHelperEnv     = "CONVEYOR_KIT_PARALLEL_HELPER"
	kitParallelHelperArgsEnv = "CONVEYOR_KIT_PARALLEL_HELPER_ARGS"
)

func kitShellExercise(id, script string) verification.Exercise {
	return verification.Exercise{ID: id, Kind: "script", Argv: []string{"sh", "-c", script}, Cwd: ".", TimeoutSeconds: 60, RequiredAssertions: []verification.Assertion{}, Operations: []verification.Operation{}}
}

func kitParallelSubject(e verification.Exercise) store.VerificationSubjectContract {
	return store.VerificationSubjectContract{Subject: core.VerificationSubject{Kind: "ordinary", ObligationID: e.ID, ContractDigest: strings.Repeat("a", 64)}, Contract: e}
}

// newKitParallelFixture is an execution fixture whose owner verifier runs the
// given exercises through runSubjects: each start gets its own run ID, the
// lease outlasts the test, and the shared output takes concurrent writes.
func newKitParallelFixture(t *testing.T, exercises ...verification.Exercise) (*kitExecutionFixture, []store.VerificationSubjectContract) {
	t.Helper()
	f := newKitExecutionFixture(t, exercises[0])
	f.mu.Lock()
	f.uniqueRuns = true
	f.order.LeaseExpiresAt = time.Now().Add(10 * time.Minute)
	f.order.ExecutionDeadline = time.Now().Add(10 * time.Minute)
	f.v.order = f.order
	// The server judges success against the registered obligation, so
	// every exercise is one.
	f.snapshot.Obligations = nil
	var subjects []store.VerificationSubjectContract
	for _, e := range exercises {
		s := kitParallelSubject(e)
		subjects = append(subjects, s)
		f.snapshot.Obligations = append(f.snapshot.Obligations, store.VerificationObligation{ID: e.ID, Digest: s.Subject.ContractDigest, Contract: e})
	}
	f.mu.Unlock()
	f.v.output = &kitLockedWriter{w: &f.output}
	return f, subjects
}

func (f *kitExecutionFixture) eventLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.events)
}

func (f *kitExecutionFixture) startedSubjects() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	for _, s := range f.started {
		ids = append(ids, s.Subject.ObligationID)
	}
	return ids
}

// kitParallelVerifyOptions registers every exercise as an ordinary obligation
// with full coverage, for a verifyKits run with --parallel.
func kitParallelVerifyOptions(t *testing.T, f *kitExecutionFixture, parallel int, exercises ...verification.Exercise) kitVerifyOptions {
	t.Helper()
	options := ordinaryKitVerifyOptions(t, f, "no_manifest")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uniqueRuns = true
	f.snapshot.Obligations = nil
	coverage := store.VerificationCoverage{Justification: "ordinary checks remain required"}
	var subjects []core.VerificationSubject
	for _, e := range exercises {
		s := kitParallelSubject(e)
		f.snapshot.Obligations = append(f.snapshot.Obligations, store.VerificationObligation{ID: e.ID, Digest: s.Subject.ContractDigest, Contract: e})
		coverage.ObligationIDs = append(coverage.ObligationIDs, e.ID)
		subjects = append(subjects, s.Subject)
	}
	coverage.Sources = []store.VerificationCoverageSource{{Source: store.VerificationCoverageReference{DocumentID: "fixture", Version: 1, SectionID: "REQ-1"}, Disposition: "covered", Explanation: "ordinary commands", Subjects: subjects}}
	if err := os.WriteFile(options.coveragePath, core.JSONPayload(coverage), 0600); err != nil {
		t.Fatal(err)
	}
	options.parallel = parallel
	return options
}

// TestKitParallelFlagValidation: --parallel outside 1 through 8, and --ui with
// --parallel above 1, refuse in RunE before the command reads its launcher
// environment or calls the control plane; a valid value reaches that check.
func TestKitParallelFlagValidation(t *testing.T) {
	t.Setenv("CONVEYOR_WORK_ORDER_ID", "")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--parallel", "0"}, "--parallel must be between 1 and 8"},
		{[]string{"--parallel", "9"}, "--parallel must be between 1 and 8"},
		{[]string{"--ui", "--parallel", "2"}, "--ui runs one exercise at a time; omit --parallel or set it to 1"},
		{[]string{"--parallel", "8"}, "kit verify requires the exact launcher work order"},
		{[]string{"--ui", "--parallel", "1"}, "kit verify requires the exact launcher work order"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			c := kitVerifyCmd()
			c.SetArgs(append([]string{"task", "--config", filepath.Join(t.TempDir(), "absent.yaml")}, tc.args...))
			c.SetOut(&bytes.Buffer{})
			c.SetErr(&bytes.Buffer{})
			if err := c.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// TestKitParallelRunsAtMostN: with --parallel 2, four children each join a
// shared active set and wait, up to a bounded deadline, until it holds two of
// them, or until every child has entered. Each records the most it saw.
func TestKitParallelRunsAtMostN(t *testing.T) {
	active, entered, peaks := t.TempDir(), t.TempDir(), t.TempDir()
	script := fmt.Sprintf(`touch %[1]s/ID %[2]s/ID; peak=0; i=0
while :; do n=$(ls %[1]s | wc -l); [ "$n" -gt "$peak" ] && peak=$n
[ "$n" -ge 2 ] && break; [ "$(ls %[2]s | wc -l)" -ge 4 ] && break
[ "$i" -ge 200 ] && break; i=$((i+1)); sleep 0.05; done
sleep 0.2; n=$(ls %[1]s | wc -l); [ "$n" -gt "$peak" ] && peak=$n
echo "$peak" > %[3]s/ID; rm %[1]s/ID`, active, entered, peaks)
	var exercises []verification.Exercise
	for _, id := range []string{"a", "b", "c", "d"} {
		exercises = append(exercises, kitShellExercise(id, strings.ReplaceAll(script, "ID", id)))
	}
	f, subjects := newKitParallelFixture(t, exercises...)
	refused, _, err := f.v.runSubjects(t.Context(), 2, subjects, t.TempDir())
	if err != nil || len(refused) != 0 {
		t.Fatalf("runSubjects: refused %v err %v\n%s", refused, err, f.output.String())
	}
	most := 0
	for _, e := range exercises {
		data, err := os.ReadFile(filepath.Join(peaks, e.ID))
		if err != nil {
			t.Fatal(err)
		}
		peak, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil || peak > 2 {
			t.Fatalf("subject %s saw %q children at once", e.ID, data)
		}
		most = max(most, peak)
	}
	if most != 2 {
		t.Fatalf("no two children overlapped: peak %d", most)
	}
	if outcomes := kitEventCount(f.eventLog(), "outcome:"); outcomes != 4 {
		t.Fatalf("outcomes = %d, want 4: %v", outcomes, f.eventLog())
	}
}

func kitEventCount(events []string, prefix string) int {
	n := 0
	for _, e := range events {
		if strings.HasPrefix(e, prefix) {
			n++
		}
	}
	return n
}

// TestKitParallelIsolatedRunsAlone: with --parallel 3, isolated subjects start
// only after every non-isolated subject reported, one at a time, in order.
func TestKitParallelIsolatedRunsAlone(t *testing.T) {
	isolated := func(e verification.Exercise) verification.Exercise {
		e.RunIsolated = true
		return e
	}
	f, subjects := newKitParallelFixture(t,
		kitShellExercise("a", "sleep 0.2"), isolated(kitShellExercise("iso1", "sleep 0.1")),
		kitShellExercise("b", "sleep 0.2"), isolated(kitShellExercise("iso2", "sleep 0.1")),
		kitShellExercise("c", "sleep 0.2"))
	if _, _, err := f.v.runSubjects(t.Context(), 3, subjects, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	events := f.eventLog()
	if len(events) != 10 {
		t.Fatalf("events: %v", events)
	}
	if tail := events[6:]; !slices.Equal(tail, []string{"start:iso1", "outcome:iso1", "start:iso2", "outcome:iso2"}) {
		t.Fatalf("isolated subjects overlapped or ran early: %v", events)
	}
	for _, id := range []string{"a", "b", "c"} {
		if !slices.Contains(events[:6], "outcome:"+id) {
			t.Fatalf("non-isolated %s did not finish first: %v", id, events)
		}
	}
}

// TestKitParallelOneIsSerial: --parallel 1 starts subjects in order and
// never overlaps them.
func TestKitParallelOneIsSerial(t *testing.T) {
	f, subjects := newKitParallelFixture(t, kitShellExercise("a", "sleep 0.1"), kitShellExercise("b", "sleep 0.1"), kitShellExercise("c", "sleep 0.1"))
	if _, _, err := f.v.runSubjects(t.Context(), 1, subjects, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if events := f.eventLog(); !slices.Equal(events, []string{"start:a", "outcome:a", "start:b", "outcome:b", "start:c", "outcome:c"}) {
		t.Fatalf("serial order: %v", events)
	}
}

// TestKitParallelAdmissionRefusal: a subject refused before start creates no
// attempt, the others run, and the command prints the checkpoint guidance and
// fails.
func TestKitParallelAdmissionRefusal(t *testing.T) {
	refused := kitShellExercise("refused", "exit 0")
	refused.Prerequisites = []verification.Prerequisite{{ID: "api", Kind: "credential", EnvironmentBinding: "api"}}
	exercises := []verification.Exercise{kitShellExercise("a", "sleep 0.1"), refused, kitShellExercise("b", "sleep 0.1")}
	f := newKitExecutionFixture(t, exercises[0])
	options := kitParallelVerifyOptions(t, f, 2, exercises...)
	err := verifyKits(t.Context(), f.v.rpc, f.v.root, "task", options, &f.output)
	var admission *kitAdmissionError
	if err == nil || !errors.As(err, &admission) || !strings.Contains(err.Error(), "1 subject(s) not admitted before start") {
		t.Fatalf("admission refusal: %v\n%s", err, f.output.String())
	}
	if !strings.Contains(f.output.String(), `outcome "operator_action_required"`) || !strings.Contains(f.output.String(), "missing approved credential handle for api") {
		t.Fatalf("checkpoint guidance missing:\n%s", f.output.String())
	}
	started := f.startedSubjects()
	slices.Sort(started)
	if !slices.Equal(started, []string{"a", "b"}) || kitEventCount(f.eventLog(), "outcome:") != 2 {
		t.Fatalf("started %v events %v", started, f.eventLog())
	}
}

// TestKitParallelFailureStopsNewStarts: a failed exercise starts no further
// subject (queued or later isolated), each unstarted subject prints its
// not-started line once with no attempt, a sibling already running reports its
// own outcome, and the error names the failed exercise.
func TestKitParallelFailureStopsNewStarts(t *testing.T) {
	isolated := func(e verification.Exercise) verification.Exercise {
		e.RunIsolated = true
		return e
	}
	marker := filepath.Join(t.TempDir(), "slow-running")
	f, subjects := newKitParallelFixture(t,
		kitShellExercise("fail", fmt.Sprintf("i=0; while [ ! -e %s ] && [ $i -lt 200 ]; do i=$((i+1)); sleep 0.05; done; exit 1", marker)),
		kitShellExercise("slow", fmt.Sprintf("touch %s; sleep 1", marker)),
		kitShellExercise("queued1", "exit 0"), kitShellExercise("queued2", "exit 0"),
		isolated(kitShellExercise("iso1", "exit 0")), isolated(kitShellExercise("iso2", "exit 0")))
	_, _, err := f.v.runSubjects(t.Context(), 2, subjects, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "exercise fail: failed") || strings.Contains(err.Error(), "slow") || errors.Is(err, errKitNotStarted) {
		t.Fatalf("err = %v", err)
	}
	started := f.startedSubjects()
	slices.Sort(started)
	if !slices.Equal(started, []string{"fail", "slow"}) {
		t.Fatalf("started after the failure: %v", started)
	}
	if !slices.Contains(f.eventLog(), "outcome:slow") || !strings.Contains(f.output.String(), "slow: succeeded") {
		t.Fatalf("running sibling did not report its own outcome: %v\n%s", f.eventLog(), f.output.String())
	}
	for _, id := range []string{"queued1", "queued2", "iso1", "iso2"} {
		line := id + ": not started after an earlier failure"
		if got := strings.Count(f.output.String(), line); got != 1 {
			t.Fatalf("count(%q) = %d, want 1:\n%s", line, got, f.output.String())
		}
	}
}

// TestKitParallelPreflightSiblingNotStarted: a sibling held in preflight until
// the failure's progress report arrives never starts an attempt.
func TestKitParallelPreflightSiblingNotStarted(t *testing.T) {
	f, subjects := newKitParallelFixture(t, kitShellExercise("fail", "exit 1"), kitShellExercise("held", "exit 0"))
	f.v.beforeStart = func(s store.VerificationSubjectContract) {
		if s.Contract.ID != "held" {
			return
		}
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			f.mu.Lock()
			reported := slices.Contains(f.rpcs, "report_progress")
			f.mu.Unlock()
			if reported {
				return
			}
		}
		t.Error("the failure was never reported")
	}
	_, _, err := f.v.runSubjects(t.Context(), 2, subjects, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "exercise fail: failed") || errors.Is(err, errKitNotStarted) {
		t.Fatalf("err = %v", err)
	}
	if started := f.startedSubjects(); !slices.Equal(started, []string{"fail"}) {
		t.Fatalf("held sibling started: %v", started)
	}
	if !strings.Contains(f.output.String(), "held: not started after an earlier failure") {
		t.Fatalf("not-started line missing:\n%s", f.output.String())
	}
}

// TestKitParallelUncertainStartReconcilesAfterSiblingStop: when a subject
// already passed the start gate and sent start_verification_attempt, a sibling
// failure calling sched.stop() before the reconciliation read must not skip
// get_verification_context or misreport the subject as errKitNotStarted.
func TestKitParallelUncertainStartReconcilesAfterSiblingStop(t *testing.T) {
	f, subjects := newKitParallelFixture(t, kitShellExercise("fail", "exit 1"), kitShellExercise("uncertain", "exit 0"))
	var mu sync.Mutex
	var capturedStartKey string
	var uncertainStarts, reconcileReads atomic.Int32
	var afterStop atomic.Bool
	uncertainStartSeen := make(chan struct{})
	failReported := make(chan struct{})
	var closeUncertainOnce, closeFailOnce sync.Once

	stub := newKitStubMCPServer(t, func(tool string, args json.RawMessage, _ int) (int, any) {
		switch tool {
		case "renew_work_order":
			return http.StatusOK, f.order
		case "start_verification_attempt":
			var req workorder.VerificationStartRequest
			_ = json.Unmarshal(args, &req)
			if req.Subject.ObligationID == "uncertain" {
				uncertainStarts.Add(1)
				mu.Lock()
				capturedStartKey = req.StartKey
				mu.Unlock()
				closeUncertainOnce.Do(func() { close(uncertainStartSeen) })
				<-failReported
				return http.StatusServiceUnavailable, "lost response"
			}
			<-uncertainStartSeen
			return http.StatusOK, store.VerificationReceipt{ID: "run-fail", LaunchAuthorized: true}
		case "report_progress":
			closeFailOnce.Do(func() {
				afterStop.Store(true)
				close(failReported)
			})
			return http.StatusOK, map[string]any{}
		case "get_verification_context":
			snap := f.snapshot
			mu.Lock()
			key := capturedStartKey
			mu.Unlock()
			if afterStop.Load() && key != "" {
				reconcileReads.Add(1)
				snap.Attempts = []store.VerificationAttempt{{
					ID:        "run-uncertain",
					ContextID: "context",
					Subject:   subjects[1].Subject,
					StartKey:  key,
					State:     "running",
				}}
			}
			return http.StatusOK, snap
		default:
			return http.StatusOK, map[string]any{}
		}
	})

	f.v.rpc = stub.rpc(t)
	f.v.retryBackoff = time.Millisecond
	_, _, err := f.v.runSubjects(t.Context(), 2, subjects, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "exercise fail: failed") || errors.Is(err, errKitNotStarted) {
		t.Fatalf("unexpected error: %v", err)
	}
	var existing *kitAttemptExistsError
	if !errors.As(err, &existing) || existing.attemptID != "run-uncertain" {
		t.Fatalf("expected reconciled kitAttemptExistsError for run-uncertain, got %v", err)
	}
	if strings.Contains(f.output.String(), "uncertain: not started after an earlier failure") {
		t.Fatalf("uncertain subject falsely reported as not started:\n%s", f.output.String())
	}
	if uncertainStarts.Load() != 1 || reconcileReads.Load() != 1 {
		t.Fatalf("uncertainStarts=%d reconcileReads=%d, want 1, 1", uncertainStarts.Load(), reconcileReads.Load())
	}
}

// kitWaitForFiles waits until every path exists and returns their trimmed
// contents.
func kitWaitForFiles(t *testing.T, paths ...string) []string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		var contents []string
		for _, p := range paths {
			data, err := os.ReadFile(p)
			if err != nil || len(bytes.TrimSpace(data)) == 0 {
				break
			}
			contents = append(contents, strings.TrimSpace(string(data)))
		}
		if len(contents) == len(paths) {
			return contents
		}
		if time.Now().After(deadline) {
			t.Fatalf("files never appeared: %v", paths)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// kitGroupsGone fails unless every process group has ended.
func kitGroupsGone(t *testing.T, pgids []string) {
	t.Helper()
	for _, p := range pgids {
		pgid, err := strconv.Atoi(p)
		if err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for syscall.Kill(-pgid, 0) == nil {
			if time.Now().After(deadline) {
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
				t.Fatalf("process group %d survived", pgid)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

func kitLongExercises(t *testing.T) ([]verification.Exercise, []string, string) {
	pids, queued := t.TempDir(), filepath.Join(t.TempDir(), "queued")
	long := func(id string) verification.Exercise {
		return kitShellExercise(id, fmt.Sprintf("echo $$ > %s/%s; sleep 30 & wait", pids, id))
	}
	return []verification.Exercise{long("long-a"), long("long-b"), kitShellExercise("queued", "touch "+queued)},
		[]string{filepath.Join(pids, "long-a"), filepath.Join(pids, "long-b")}, queued
}

// TestKitParallelClaimLossStopsEverySibling: the first recorded loss tears
// down every running child at once, starts nothing more, and reports nothing
// after the loss.
func TestKitParallelClaimLossStopsEverySibling(t *testing.T) {
	exercises, pidFiles, queued := kitLongExercises(t)
	f, subjects := newKitParallelFixture(t, exercises...)
	var lostAt int
	var lostTime time.Time
	go func() {
		kitWaitForFiles(t, pidFiles...)
		f.mu.Lock()
		lostAt = len(f.rpcs)
		f.mu.Unlock()
		lostTime = time.Now()
		f.v.markLost()
	}()
	_, _, err := f.v.runSubjects(t.Context(), 2, subjects, t.TempDir())
	if err == nil || lostTime.IsZero() || time.Since(lostTime) > kitTeardownTimeout {
		t.Fatalf("claim loss: err %v after %s", err, time.Since(lostTime))
	}
	kitGroupsGone(t, kitWaitForFiles(t, pidFiles...))
	if _, statErr := os.Stat(queued); !os.IsNotExist(statErr) || slices.Contains(f.startedSubjects(), "queued") {
		t.Fatalf("queued subject started after loss: %v %v", statErr, f.startedSubjects())
	}
	f.mu.Lock()
	after := slices.Clone(f.rpcs[lostAt:])
	f.mu.Unlock()
	for _, name := range after {
		if name == "report_verification_outcome" || name == "submit_verification_evidence" || name == "start_verification_attempt" {
			t.Fatalf("%s sent after the loss: %v", name, after)
		}
	}
}

func TestKitParallelClaimLossCancelsProgress(t *testing.T) {
	refused := kitShellExercise("refused", "exit 0")
	refused.Prerequisites = []verification.Prerequisite{{ID: "api", Kind: "credential", EnvironmentBinding: "api"}}
	f, subjects := newKitParallelFixture(t, refused, kitShellExercise("sibling", "exit 0"))
	inFlight := make(chan struct{})
	var reports atomic.Int32
	f.onProgressArrival = func(ctx context.Context) {
		if reports.Add(1) != 1 {
			return
		}
		close(inFlight)
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Second):
			t.Error("progress request was not canceled")
		}
	}
	var lostAt time.Time
	f.v.beforeOutcome = func() {
		select {
		case <-inFlight:
		case <-time.After(10 * time.Second):
			t.Error("no progress report before claim loss")
		}
		lostAt = time.Now()
		f.v.markLost()
	}
	_, _, err := f.v.runSubjects(t.Context(), 2, subjects, t.TempDir())
	if err == nil || lostAt.IsZero() || time.Since(lostAt) > kitTeardownTimeout || reports.Load() != 1 {
		t.Fatalf("claim loss at %v, returned at %v, progress reports %d, error %v", lostAt, time.Now(), reports.Load(), err)
	}
}

// TestKitParallelLossBeforeOutcome: a loss recorded between the final
// fixed-point check and the outcome call sends no outcome.
func TestKitParallelLossBeforeOutcome(t *testing.T) {
	for _, parallel := range []int{1, 2} {
		t.Run(strconv.Itoa(parallel), func(t *testing.T) {
			f, subjects := newKitParallelFixture(t, kitShellExercise("a", "exit 0"), kitShellExercise("b", "sleep 0.1"))
			f.v.beforeOutcome = f.v.markLost
			_, _, err := f.v.runSubjects(t.Context(), parallel, subjects, t.TempDir())
			if err == nil || !strings.Contains(err.Error(), "outcome not reported") {
				t.Fatalf("err = %v", err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if slices.Contains(f.rpcs, "report_verification_outcome") {
				t.Fatalf("outcome reported after loss: %v", f.rpcs)
			}
		})
	}
}

// TestKitParallelRenewalDuringForks renews a short lease repeatedly while
// workers fork verifiers for new subjects; go test -race checks the order
// copy.
func TestKitParallelRenewalDuringForks(t *testing.T) {
	var exercises []verification.Exercise
	for i := range 8 {
		exercises = append(exercises, kitShellExercise(fmt.Sprintf("s%d", i), "sleep 0.05"))
	}
	f, subjects := newKitParallelFixture(t, exercises...)
	f.mu.Lock()
	f.renewExtends = 2 * time.Second
	f.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for ctx.Err() == nil {
			_ = f.v.liveForced(ctx)
			time.Sleep(5 * time.Millisecond)
		}
	}()
	_, _, err := f.v.runSubjects(t.Context(), 4, subjects, t.TempDir())
	cancel()
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if n := kitEventCount(f.eventLog(), "outcome:"); n != 8 {
		t.Fatalf("outcomes = %d", n)
	}
}

// TestKitParallelAttemptsKeepTheirInputsAndSecrets: two overlapping attempts
// each get their own safe marker and dummy sensitive input. Every relayed
// envelope matches its own start receipt, and neither secret reaches the
// evidence, the retained output, the runner output, or the error
// (req-verification-kits AC-7.1, AC-7.2).
func TestKitParallelAttemptsKeepTheirInputsAndSecrets(t *testing.T) {
	secrets := map[string]string{"alpha": "dummy-secret-alpha-41c7", "beta": "dummy-secret-beta-9e02"}
	t.Setenv("CONVEYOR_KIT_SECRET_ALPHA", secrets["alpha"])
	t.Setenv("CONVEYOR_KIT_SECRET_BETA", secrets["beta"])
	script, err := filepath.Abs("testdata/verification-kit-runner/relay_marker.py")
	if err != nil {
		t.Fatal(err)
	}
	rendezvous := t.TempDir()
	exercise := func(id string) verification.Exercise {
		input := "secret_" + id
		e := verification.Exercise{ID: id, Kind: "script", Argv: []string{"python3", script, input, rendezvous, "2"}, Cwd: ".", TimeoutSeconds: 60, RequiredAssertions: []verification.Assertion{}, Operations: []verification.Operation{},
			Inputs:          []verification.Input{{Name: "marker", Type: "string", Required: true}, {Name: input, Type: "string", Required: true, Sensitive: true}},
			EvidenceOutputs: []verification.EvidenceOutput{{Type: "state_observation", SchemaVersion: 1, MinimumItems: 1}}}
		return e
	}
	f, subjects := newKitParallelFixture(t, exercise("alpha"), exercise("beta"))
	f.v.inputs = map[string]map[string]json.RawMessage{}
	cfg := &config.Config{}
	for _, s := range subjects {
		id := s.Contract.ID
		f.v.inputs[core.VerificationOperationSubject(s.Subject)] = map[string]json.RawMessage{"marker": json.RawMessage(`"marker-` + id + `"`)}
		cfg.KitPermissions = append(cfg.KitPermissions, config.KitPermissionGrant{Server: f.v.rpc.client.base, Workspace: "demo", Repository: "repo", Binding: "secret_" + id,
			Actions: []verification.VerificationPermission{{Kind: "credential", Binding: "secret_" + id, Target: "CONVEYOR_KIT_SECRET_" + strings.ToUpper(id)}}})
	}
	f.v.config = cfg
	attemptRoot := t.TempDir()
	_, _, err = f.v.runSubjects(t.Context(), 2, subjects, attemptRoot)
	if err != nil {
		t.Fatalf("runSubjects: %v\n%s", err, f.output.String())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.events) < 2 || !strings.HasPrefix(f.events[0], "start:") || !strings.HasPrefix(f.events[1], "start:") {
		t.Fatalf("attempts did not overlap: %v", f.events)
	}
	receipts := map[string]workorder.VerificationStartRequest{}
	for i, start := range f.started {
		receipts[fmt.Sprintf("run-%d", i+1)] = start
		if string(start.SafeInputs["secret_"+start.Subject.ObligationID]) != `"[redacted]"` {
			t.Fatalf("sensitive input in the start receipt: %s", start.SafeInputs)
		}
	}
	relayed := map[string]bool{}
	for _, record := range f.snapshot.Evidence {
		envelope := record.Envelope
		if envelope.Type != "state_observation" {
			continue
		}
		start, ok := receipts[envelope.RunID]
		var payload struct {
			Value struct {
				Marker string `json:"marker"`
			} `json:"value"`
		}
		if !ok || json.Unmarshal(envelope.Payload, &payload) != nil || envelope.SubmissionKey != "observation" ||
			envelope.Subject.ObligationID != start.Subject.ObligationID || string(start.SafeInputs["marker"]) != `"`+payload.Value.Marker+`"` || payload.Value.Marker != "marker-"+start.Subject.ObligationID {
			t.Fatalf("envelope does not match its start receipt: %+v / %+v", envelope, start)
		}
		relayed[start.Subject.ObligationID] = true
	}
	if !relayed["alpha"] || !relayed["beta"] {
		t.Fatalf("relayed subjects: %v", relayed)
	}
	evidence, _ := json.Marshal(f.snapshot.Evidence)
	for id, secret := range secrets {
		for where, text := range map[string]string{"evidence": string(evidence), "runner output": f.output.String()} {
			if strings.Contains(text, secret) {
				t.Fatalf("%s secret reached the %s", id, where)
			}
		}
	}
	retained := map[string]bool{}
	err = filepath.WalkDir(attemptRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for id, secret := range secrets {
			if bytes.Contains(data, []byte(secret)) {
				t.Errorf("%s secret retained in %s", id, path)
			}
			if d.Name() == "output.json" && bytes.Contains(data, []byte("marker marker-"+id)) {
				retained[id] = true
			}
		}
		return nil
	})
	if err != nil || !retained["alpha"] || !retained["beta"] {
		t.Fatalf("retained output: %v %v", retained, err)
	}
}

// TestKitParallelProcessHelper runs the real CLI entry point in a child
// process.
func TestKitParallelProcessHelper(t *testing.T) {
	if os.Getenv(kitParallelHelperEnv) != "1" {
		t.Skip("child process helper")
	}
	os.Args = append([]string{"conveyor"}, strings.Split(os.Getenv(kitParallelHelperArgsEnv), "\x1f")...)
	main()
	os.Exit(0)
}

// TestKitParallelInterruptStopsChildren sends SIGINT to a real `kit verify
// --parallel 2` with two long-running children and a third subject queued. The
// command exits nonzero within the teardown budget, both process groups are
// gone, and the queued subject never starts.
func TestKitParallelInterruptStopsChildren(t *testing.T) {
	exercises, pidFiles, queued := kitLongExercises(t)
	f := newKitExecutionFixture(t, exercises[0])
	f.mu.Lock()
	f.renewExtends = 10 * time.Minute
	f.mu.Unlock()
	options := kitParallelVerifyOptions(t, f, 2, exercises...)
	args := []string{"--server", f.v.rpc.client.base, "--workspace", "demo", "kit", "verify", "task", "--parallel", "2", "--config", options.configPath, "--coverage", options.coveragePath, "--attempt-root", options.attemptRoot}
	command := exec.Command(os.Args[0], "-test.run=^TestKitParallelProcessHelper$")
	command.Dir = f.v.root
	home := t.TempDir()
	command.Env = append(taskWaitChildEnvironment(),
		kitParallelHelperEnv+"=1", kitParallelHelperArgsEnv+"="+strings.Join(args, "\x1f"),
		"HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"), "XDG_CACHE_HOME="+filepath.Join(home, ".cache"),
		"CONVEYOR_API_TOKEN=[REDACTED]", "CONVEYOR_WORK_ORDER_ID=order", "CONVEYOR_SESSION_ID=session", "CONVEYOR_CLIENT_TOKEN=[REDACTED]")
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- command.Wait() }()
	pgids := kitWaitForFiles(t, pidFiles...)
	interrupted := time.Now()
	if err := command.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() == 0 {
			t.Fatalf("interrupted command: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
		}
	case <-time.After(3 * kitTeardownTimeout):
		_ = command.Process.Kill()
		t.Fatalf("command still running %s after SIGINT\nstdout: %s\nstderr: %s", time.Since(interrupted), stdout.String(), stderr.String())
	}
	kitGroupsGone(t, pgids)
	if _, err := os.Stat(queued); !os.IsNotExist(err) || slices.Contains(f.startedSubjects(), "queued") {
		t.Fatalf("queued subject started: %v %v", err, f.startedSubjects())
	}
}
