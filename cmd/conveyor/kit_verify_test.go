package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
	"gopkg.in/yaml.v3"
)

type kitExecutionFixture struct {
	order           core.WorkOrder
	starts          int
	operations      []string
	mutations       int
	refuseDispatch  bool
	refusePrepareAt int
	prepareCount    int
	prepareRefusal  string
	prepareState    string
	loseOnPrepare   bool
	explanation     string
	v               *kitVerifier
	mu              sync.Mutex
	snapshot        store.VerificationSnapshot
	outcome         string
	refuseOutcome   bool
	uploads         int
	loseClaim       bool
	offline         bool
	renewDelayAfter int
	renewCalls      int
	output          bytes.Buffer
	started         []workorder.VerificationStartRequest
	// responseDelay delays every MCP response before the fixture lock;
	// responseJitter adds up to that much more (kit_verify_relay_test.go).
	responseDelay, responseJitter atomic.Int64
	// evidenceUnavailable answers submit_verification_evidence with 503;
	// onEvidence runs under the fixture lock before each evidence answer.
	evidenceUnavailable bool
	evidenceActor       string
	onEvidence          func()
	// evidenceDelay delays only submit_verification_evidence, before the
	// fixture lock; renewExtends makes each renewal extend the lease.
	evidenceDelay atomic.Int64
	renewExtends  time.Duration
	// onEvidenceArrival runs when an evidence request arrives, before any
	// delay and outside the fixture lock.
	onEvidenceArrival func()
	onProgressArrival func(context.Context)
	// startRefusal, when set, refuses start_verification_attempt with this
	// raw MCP error text.
	startRefusal string
	// contextCalls counts verification-context reads, and contextFails answers
	// them as a lost claim, so a test can prove the polling cadence and its
	// loss detection (kit_verify_polling_test.go).
	contextCalls int
	contextFails bool
	onContext    func(int)
	// rpcs lists every MCP call by tool name in arrival order, and
	// refuseRenewAfter, when positive, refuses every renewal after that many,
	// so a test can prove the fixed-point checks (kit_verify_fixed_point_test.go).
	rpcs             []string
	refuseRenewAfter int
	// keys lists each operation registration key in arrival order. Under
	// uniqueRuns each start gets its own run ID and each new registration key
	// its own operation ID; unset, run and operation IDs stay fixed
	// (kit_verify_containers_test.go).
	keys       []string
	uniqueRuns bool
	opIDs      map[string]string
	signals    []workorder.VerificationOperationRequest
	prepared   []store.VerificationOperation
	// unknown lists operations dispatched without completion when the
	// attempt ended, which the store marks outcome_unknown; reconciled
	// records each reconcile_verification_operation outcome by operation.
	unknown    []string
	reconciled map[string]string
	// events lists "start:<subject>" and "outcome:<subject>" in arrival
	// order, so a test can prove how attempts overlap
	// (kit_verify_parallel_test.go).
	events []string
}

func newKitExecutionFixture(t *testing.T, e verification.Exercise) *kitExecutionFixture {
	t.Helper()
	root, _ := kitCLIRepo(t)
	if _, err := localKitGit(t.Context(), root, "remote", "add", "origin", "https://example.test/repo"); err != nil {
		t.Fatal(err)
	}
	head, err := localKitGit(t.Context(), root, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	order := core.WorkOrder{ID: "order", TaskID: "task", SessionID: "session", AttemptID: "claim", Stage: core.StageVerify, State: core.WorkOrderClaimed, HeadSHA: strings.TrimSpace(string(head)), LeaseExpiresAt: time.Now().Add(time.Minute), ExecutionDeadline: time.Now().Add(time.Minute)}
	subject := core.VerificationSubject{Kind: "ordinary", ObligationID: e.ID, ContractDigest: strings.Repeat("a", 64)}
	vc := store.VerificationContext{ID: "context", WorkspaceID: "demo", TaskID: "task", WorkOrderID: "order", WorkOrderAttemptID: "claim", Revisions: []core.VerificationRevision{{Repository: "repo", RemoteIdentity: "https://example.test/repo", SHA: order.HeadSHA}}, GoverningPins: []core.VerificationPin{}}
	f := &kitExecutionFixture{order: order, snapshot: store.VerificationSnapshot{Contexts: []store.VerificationContext{vc}, Obligations: []store.VerificationObligation{{ID: e.ID, Digest: subject.ContractDigest, Contract: e}}, Attempts: []store.VerificationAttempt{{ID: "run", ContextID: "context", Subject: subject, State: "running"}}}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(400)
			return
		}
		if r.URL.Path != "/provider" {
			delay := time.Duration(f.responseDelay.Load())
			if jitter := f.responseJitter.Load(); jitter > 0 {
				delay += time.Duration(rand.Int64N(jitter))
			}
			if f.onProgressArrival != nil && bytes.Contains(body, []byte(`"name":"report_progress"`)) {
				f.onProgressArrival(r.Context())
			}
			if bytes.Contains(body, []byte(`"name":"submit_verification_evidence"`)) {
				if f.onEvidenceArrival != nil {
					f.onEvidenceArrival()
				}
				delay += time.Duration(f.evidenceDelay.Load())
			}
			if delay > 0 {
				select {
				case <-time.After(delay):
				case <-r.Context().Done():
					return
				}
			}
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.URL.Path == "/provider" {
			if len(f.operations) < 2 || f.operations[len(f.operations)-1] != "dispatching" {
				t.Error("provider mutation preceded durable dispatch acknowledgement")
			}
			f.mutations++
			w.WriteHeader(200)
			return
		}
		var request struct {
			Params struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"params"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		f.rpcs = append(f.rpcs, request.Params.Name)
		if f.offline {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var result any
		failed := false
		switch request.Params.Name {
		case "renew_work_order":
			f.renewCalls++
			if f.renewDelayAfter > 0 && f.renewCalls > f.renewDelayAfter {
				time.Sleep(1500 * time.Millisecond)
			}
			if f.renewExtends > 0 {
				f.order.LeaseExpiresAt = time.Now().Add(f.renewExtends)
			}
			result = f.order
			failed = f.loseClaim || (f.refuseRenewAfter > 0 && f.renewCalls > f.refuseRenewAfter)
		case "get_work_order":
			result = map[string]any{"work_order": f.order, "task": core.Task{ID: "task", Repo: "repo"}}
		case "prepare_verification":
			result = f.snapshot
		case "start_verification_attempt":
			if f.startRefusal != "" {
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": f.startRefusal}}}})
				return
			}
			var args workorder.VerificationStartRequest
			_ = json.Unmarshal(request.Params.Arguments, &args)
			f.starts++
			f.started = append(f.started, args)
			f.events = append(f.events, "start:"+args.Subject.ObligationID)
			runID := "run"
			if f.uniqueRuns {
				runID = fmt.Sprintf("run-%d", f.starts)
			}
			f.snapshot.Attempts = append(f.snapshot.Attempts, store.VerificationAttempt{ID: runID, ContextID: "context", StartKey: args.StartKey, Subject: args.Subject, State: "running"})
			result = store.VerificationReceipt{ID: runID, State: "running", LaunchAuthorized: true}
		case "report_progress":
			result = f.order
		case "get_verification_context":
			// The real server answers every claim-bound call, this one
			// included, only while the claim is held.
			f.contextCalls++
			if f.onContext != nil {
				f.onContext(f.contextCalls)
			}
			failed = f.contextFails || f.loseClaim
			result = f.snapshot
		case "submit_verification_evidence":
			if f.onEvidence != nil {
				f.onEvidence()
			}
			if f.evidenceUnavailable {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			var args struct {
				Evidence []core.VerificationEvidence `json:"evidence"`
			}
			_ = json.Unmarshal(request.Params.Arguments, &args)
			for _, item := range args.Evidence {
				item.SubmittedBy = "worker:test"
				if f.evidenceActor != "" {
					item.SubmittedBy = f.evidenceActor
					item.ReceivedAt = "2026-12-16T07:01:00.123456789Z"
				}
				if err := item.Validate(core.VerificationEvidenceAuthority{SubmittedBy: item.SubmittedBy}); err != nil {
					if errors.Is(err, core.ErrVerificationEvidenceTooLarge) {
						refusal := &store.VerificationRefusal{Code: store.VerificationCodeEvidenceTooLarge, Field: "evidence[0]"}
						_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": refusal.Error()}}}})
						return
					}
					t.Errorf("invalid runner evidence: %v", err)
					failed = true
				}
				f.snapshot.Evidence = append(f.snapshot.Evidence, store.VerificationEvidenceRecord{Envelope: item})
			}
			f.uploads++
			result = store.VerificationReceipt{ID: "evidence"}
		case "prepare_verification_operation":
			var args workorder.VerificationOperationRequest
			_ = json.Unmarshal(request.Params.Arguments, &args)
			if args.Action == "prepare" {
				f.prepareCount++
				if f.prepareCount == f.refusePrepareAt {
					f.loseClaim = f.loseOnPrepare
					_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": f.prepareRefusal}}}})
					return
				}
			}
			f.operations = append(f.operations, args.Action)
			failed = args.Action == "dispatching" && f.refuseDispatch
			operationID := "operation"
			if args.Action == "prepare" {
				f.keys = append(f.keys, args.Key)
				if f.uniqueRuns {
					if f.opIDs == nil {
						f.opIDs = map[string]string{}
					}
					if f.opIDs[args.Key] == "" {
						f.opIDs[args.Key] = fmt.Sprintf("operation-%d", len(f.opIDs)+1)
						f.prepared = append(f.prepared, store.VerificationOperation{ID: f.opIDs[args.Key], ContextID: "context", RunID: args.RunID, StepID: args.StepID, Target: args.Target})
					}
					operationID = f.opIDs[args.Key]
					// A replayed key answers with the existing operation and
					// its state, as the store does.
					for i := range f.snapshot.Operations {
						if op := &f.snapshot.Operations[i]; op.ID == operationID {
							op.Successors = append(op.Successors, core.VerificationBinding{RunID: args.RunID})
							result = store.VerificationReceipt{ID: operationID, State: "completed"}
						}
					}
				}
			} else if args.OperationID != "" {
				operationID = args.OperationID
			}
			if result == nil {
				state := args.Action
				if state == "prepare" {
					state = "registered"
					if f.prepareState != "" {
						state = f.prepareState
					}
				}
				result = store.VerificationReceipt{ID: operationID, State: state, DispatchAuthorized: args.Action == "dispatching" && !failed}
			}
			if args.Action != "prepare" {
				f.signals = append(f.signals, args)
			}
			if args.Action == "completed" && f.uniqueRuns {
				for _, op := range f.prepared {
					if op.ID == operationID {
						op.History = []store.VerificationOperationObservation{{State: "completed"}}
						f.snapshot.Operations = append(f.snapshot.Operations, op)
					}
				}
			} else if args.Action == "completed" {
				f.snapshot.Operations = append(f.snapshot.Operations, store.VerificationOperation{ID: "operation", ContextID: "context", RunID: "run", StepID: "create", Target: "fixture", History: []store.VerificationOperationObservation{{State: "completed"}}})
			}
		case "reconcile_verification_operation":
			var args workorder.VerificationReconcileRequest
			_ = json.Unmarshal(request.Params.Arguments, &args)
			if f.reconciled == nil {
				f.reconciled = map[string]string{}
			}
			f.reconciled[args.OperationID] = args.Outcome
			result = store.VerificationReceipt{ID: args.OperationID, State: args.Outcome}
		case "report_verification_outcome":
			var args workorder.VerificationOutcomeRequest
			_ = json.Unmarshal(request.Params.Arguments, &args)
			if f.refuseOutcome {
				failed = true
				result = "outcome refused"
				break
			}
			f.outcome = args.State
			f.explanation = args.Explanation
			for i := range f.snapshot.Attempts {
				if f.snapshot.Attempts[i].ID == args.RunID {
					f.snapshot.Attempts[i].State = args.State
					f.events = append(f.events, "outcome:"+f.snapshot.Attempts[i].Subject.ObligationID)
				}
			}
			completed := map[string]bool{}
			for _, s := range f.signals {
				completed[s.OperationID] = completed[s.OperationID] || s.Action == "completed"
			}
			for _, s := range f.signals {
				if s.Action == "dispatching" && !completed[s.OperationID] && !slices.Contains(f.unknown, s.OperationID) {
					f.unknown = append(f.unknown, s.OperationID)
				}
			}
			result = store.VerificationReceipt{ID: "run", State: args.State}
		default:
			t.Errorf("unexpected runner RPC %s", request.Params.Name)
			failed = true
		}
		text, _ := json.Marshal(result)
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"isError": failed, "content": []map[string]string{{"type": "text", "text": string(text)}}}})
	}))
	t.Cleanup(server.Close)
	f.v = &kitVerifier{rpc: kitRPC{client: &client{base: server.URL, token: "factory-secret-fixture", workspace: "demo"}, order: "order", session: "session", claimToken: "claim-secret-fixture"}, root: root, order: order, task: core.Task{ID: "task", Repo: "repo"}, snapshot: f.snapshot, config: &config.Config{}, output: &f.output, redactor: redact.New([]string{"factory-secret-fixture", "claim-secret-fixture", "credential-secret-fixture"})}
	return f
}

func TestKitRunnerExecutionOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name, script, kind, want string
		timeout                  int
	}{
		{"script", "exit 0", "script", "succeeded", 5},
		{"failure", "exit 7", "script", "failed", 5},
		{"timeout", "sleep 30 & wait", "script", "timed_out", 1},
		{"interactive waits", "exit 0", "interactive", "waiting", 5},
		{"changed source", "touch changed-source", "script", "blocked", 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := verification.Exercise{ID: "check", Kind: tc.kind, Argv: []string{"sh", "-c", tc.script}, TimeoutSeconds: tc.timeout, RequiredAssertions: []verification.Assertion{}, Operations: []verification.Operation{}}
			f := newKitExecutionFixture(t, e)
			subject := f.snapshot.Attempts[0].Subject
			environment := core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "fixture", Deployment: "unknown", Attributes: map[string]string{}}
			err := f.v.launch(t.Context(), e, f.v.root, t.TempDir(), "run", subject, environment, nil)
			if f.outcome != tc.want {
				t.Fatalf("outcome %q want %q: %v", f.outcome, tc.want, err)
			}
			if tc.want == "succeeded" && err != nil {
				t.Fatal(err)
			}
			if tc.want != "succeeded" && err == nil {
				t.Fatal("non-success returned success")
			}
			if f.uploads != 1 || len(f.snapshot.Evidence) != 1 {
				t.Fatalf("execution reports: %d", f.uploads)
			}
		})
	}
}

func TestKitRunnerCancellationAndClaimLoss(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprint(lost), func(t *testing.T) {
			e := verification.Exercise{ID: "check", Kind: "script", Argv: []string{"sh", "-c", "sleep 30 & wait"}, TimeoutSeconds: 10, RequiredAssertions: []verification.Assertion{}}
			f := newKitExecutionFixture(t, e)
			if lost {
				time.AfterFunc(200*time.Millisecond, func() { f.mu.Lock(); f.loseClaim = true; f.mu.Unlock() })
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if !lost {
				time.AfterFunc(100*time.Millisecond, cancel)
			}
			env := core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "fixture", Deployment: "unknown", Attributes: map[string]string{}}
			started := time.Now()
			err := f.v.launch(ctx, e, f.v.root, t.TempDir(), "run", f.snapshot.Attempts[0].Subject, env, nil)
			if err == nil || time.Since(started) > 8*time.Second {
				t.Fatalf("teardown: %v duration %s", err, time.Since(started))
			}
			if lost {
				if f.uploads != 0 || f.outcome != "" || !strings.Contains(f.output.String(), "execution_report") {
					t.Fatalf("writes after loss or report absent: uploads=%d state=%s", f.uploads, f.outcome)
				}
			} else if f.outcome != "cancelled" {
				t.Fatalf("cancellation outcome %q: %v", f.outcome, err)
			}
		})
	}
}

func TestKitRunnerChildEnvironmentAndMissingCredentials(t *testing.T) {
	t.Setenv("CONVEYOR_API_TOKEN", "factory-secret-fixture")
	t.Setenv("CONVEYOR_CLIENT_TOKEN", "claim-secret-fixture")
	t.Setenv("GH_TOKEN", "forge-secret-fixture")
	t.Setenv("OPENAI_API_KEY", "parent-secret-fixture")
	e := verification.Exercise{ID: "check", Kind: "script", Argv: []string{"sh", "-c", `test -z "$CONVEYOR_API_TOKEN$CONVEYOR_CLIENT_TOKEN$GH_TOKEN$OPENAI_API_KEY" && test -n "$CONVEYOR_KIT_OPERATIONS"`}, TimeoutSeconds: 5, RequiredAssertions: []verification.Assertion{}}
	f := newKitExecutionFixture(t, e)
	env := core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "fixture", Deployment: "unknown", Attributes: map[string]string{}}
	if err := f.v.launch(t.Context(), e, f.v.root, t.TempDir(), "run", f.snapshot.Attempts[0].Subject, env, nil); err != nil {
		t.Fatal(err)
	}
	e.Prerequisites = []verification.Prerequisite{{ID: "api", Kind: "credential", EnvironmentBinding: "api"}}
	if _, _, _, err := kitExerciseActions(e, f.v.root, "repo", nil); err == nil || !strings.Contains(err.Error(), "credential") {
		t.Fatalf("missing credential: %v", err)
	}
	grants := []verification.VerificationPermission{{Kind: "credential", Binding: "api", Target: "CONVEYOR_API_TOKEN"}}
	if _, _, _, err := kitExerciseActions(e, f.v.root, "repo", grants); err == nil {
		t.Fatal("factory credential accepted")
	}
}

func TestKitRunnerRedactsBeforeSpool(t *testing.T) {
	e := verification.Exercise{ID: "check"}
	f := newKitExecutionFixture(t, e)
	payload := core.JSONPayload(map[string]any{"method": "GET", "request_at": time.Now().UTC().Format(time.RFC3339Nano), "response_at": time.Now().UTC().Format(time.RFC3339Nano), "request_summary": "fixture", "response_status": 200, "response_headers": map[string]string{}, "url": "https://user:password@example.test/path?token=credential-secret-fixture", "request_headers": map[string]string{"Authorization": "credential-secret-fixture"}, "response_summary": "credential-secret-fixture"})
	data, err := f.v.evidenceBatch("run", f.snapshot.Attempts[0].Subject, core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "fixture", Deployment: "unknown"}, "exchange", "api_exchange", payload)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"credential-secret-fixture", "user:password", "?token=", "Authorization"} {
		if bytes.Contains(data, []byte(secret)) {
			t.Fatalf("sensitive data retained: %s", secret)
		}
	}
}

func TestKitRunnerExactCheckout(t *testing.T) {
	f := newKitExecutionFixture(t, verification.Exercise{ID: "check"})
	if err := f.v.checkCheckout(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.v.order.HeadSHA = strings.Repeat("b", 40)
	if err := f.v.checkCheckout(t.Context()); err == nil {
		t.Fatal("new revision accepted")
	}
	head, _ := localKitGit(t.Context(), f.v.root, "rev-parse", "HEAD")
	f.v.order.HeadSHA = strings.TrimSpace(string(head))
	if err := os.WriteFile(filepath.Join(f.v.root, "dirty"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.v.checkCheckout(t.Context()); err == nil {
		t.Fatal("dirty checkout accepted")
	}
}

func TestKitRunnerDurableOperationRelay(t *testing.T) {
	fixture, err := filepath.Abs("testdata/verification-kit-runner/instrumented.py")
	if err != nil {
		t.Fatal(err)
	}
	for _, refused := range []bool{false, true} {
		t.Run(fmt.Sprint(refused), func(t *testing.T) {
			e := verification.Exercise{ID: "check", Kind: "script", Argv: []string{"python3", fixture}, TimeoutSeconds: 10, RequiredAssertions: []verification.Assertion{}, Operations: []verification.Operation{{ID: "create", TargetBinding: "fixture"}}}
			f := newKitExecutionFixture(t, e)
			f.refuseDispatch = refused
			env := core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "fixture", Deployment: "unknown", Attributes: map[string]string{}}
			err := f.v.launch(t.Context(), e, f.v.root, t.TempDir(), "run", f.snapshot.Attempts[0].Subject, env, []string{"FIXTURE_PROVIDER_URL=" + f.v.rpc.client.base + "/provider"})
			if refused {
				if err == nil || f.mutations != 0 || f.outcome != "blocked" {
					t.Fatalf("refused dispatch: mutations=%d state=%s err=%v", f.mutations, f.outcome, err)
				}
			} else if err != nil || f.mutations != 1 || f.outcome != "succeeded" {
				t.Fatalf("durable relay: mutations=%d state=%s err=%v", f.mutations, f.outcome, err)
			}
		})
	}
}

func TestKitRunnerUninstrumentedMutationIsBlocked(t *testing.T) {
	e := verification.Exercise{ID: "check", Kind: "script", Argv: []string{"sh", "-c", "exit 0"}, TimeoutSeconds: 5, RequiredAssertions: []verification.Assertion{}, Operations: []verification.Operation{{ID: "create", TargetBinding: "fixture"}}}
	f := newKitExecutionFixture(t, e)
	env := core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "fixture", Deployment: "unknown", Attributes: map[string]string{}}
	if err := f.v.launch(t.Context(), e, f.v.root, t.TempDir(), "run", f.snapshot.Attempts[0].Subject, env, nil); err == nil || f.outcome != "blocked" {
		t.Fatalf("uninstrumented mutation: %s %v", f.outcome, err)
	}
}

func TestKitVerifyOrdinaryObligationsAndReplay(t *testing.T) {
	for _, discovery := range []string{"no_manifest", "no_eligible_kits", "no_manifest_missing_executable"} {
		t.Run(discovery, func(t *testing.T) {
			e := verification.Exercise{ID: "ordinary", Kind: "script", Argv: []string{"true"}, Cwd: ".", TimeoutSeconds: 5, RequiredAssertions: []verification.Assertion{}, Operations: []verification.Operation{}}
			missing := discovery == "no_manifest_missing_executable"
			if missing {
				e.Argv = []string{"kit-unavailable-fixture"}
			}
			f := newKitExecutionFixture(t, e)
			options := ordinaryKitVerifyOptions(t, f, discovery)
			err := verifyKits(t.Context(), f.v.rpc, f.v.root, "task", options, &f.output)
			if (err != nil) != missing {
				t.Fatalf("missing=%t: %v", missing, err)
			}
			// component-verification-runner: a missing entrypoint fails toolchain preflight before any
			// attempt; the same claim can run again once the tool is configured.
			wantStarts, wantUploads, wantOutcome := 1, 1, "succeeded"
			if missing {
				wantStarts, wantUploads, wantOutcome = 0, 0, ""
				var refused *kitPreflightError
				if !errors.As(err, &refused) || !strings.Contains(err.Error(), "verification_toolchains") || !strings.Contains(err.Error(), options.configPath) {
					t.Fatalf("preflight diagnostic lacks its remedy: %v", err)
				}
			}
			if f.starts != wantStarts || f.uploads != wantUploads || f.outcome != wantOutcome {
				t.Fatalf("ordinary execution: starts %d uploads %d state %s", f.starts, f.uploads, f.outcome)
			}
			if err := verifyKits(t.Context(), f.v.rpc, f.v.root, "task", options, &f.output); err == nil {
				t.Fatal("replayed start launched again")
			}
			if f.starts != wantStarts || f.uploads != wantUploads {
				t.Fatal("replay mutated execution")
			}
		})
	}
}

// ordinaryKitVerifyOptions prepares one ordinary obligation for a full
// verifyKits run. Its configuration holds no kit_permissions record unless
// local adds client-local bindings.
func ordinaryKitVerifyOptions(t *testing.T, f *kitExecutionFixture, discovery string, local ...config.KitPermissionGrant) kitVerifyOptions {
	t.Helper()
	subject := f.snapshot.Attempts[0].Subject
	f.snapshot.Attempts = nil
	if strings.HasPrefix(discovery, "no_manifest") {
		if _, err := localKitGit(t.Context(), f.v.root, "rm", ".conveyor/kits/manifest.yaml"); err != nil {
			t.Fatal(err)
		}
		if _, err := localKitGit(t.Context(), f.v.root, "commit", "-qm", "no manifest"); err != nil {
			t.Fatal(err)
		}
		head, err := localKitGit(t.Context(), f.v.root, "rev-parse", "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		f.order.HeadSHA = strings.TrimSpace(string(head))
		f.snapshot.Contexts[0].Revisions[0].SHA = f.order.HeadSHA
	} else {
		f.snapshot.Selections = []store.VerificationSelection{{Receipt: verification.SelectionReceipt{Kits: []verification.KitReceipt{{KitID: "sample", Eligibility: "ineligible", Reasons: []verification.SelectionReason{{Code: "pin_mismatch"}}}}}}}
	}
	cfg := config.Config{}
	for _, g := range local {
		g.Server, g.Workspace, g.Repository = f.v.rpc.client.base, "demo", "repo"
		cfg.KitPermissions = append(cfg.KitPermissions, g)
	}
	cfgBytes, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, cfgBytes, 0600); err != nil {
		t.Fatal(err)
	}
	coverage := store.VerificationCoverage{ObligationIDs: []string{"ordinary"}, Justification: "ordinary checks remain required", Sources: []store.VerificationCoverageSource{{Source: store.VerificationCoverageReference{DocumentID: "fixture", Version: 1, SectionID: "REQ-1"}, Disposition: "covered", Explanation: "ordinary command", Subjects: []core.VerificationSubject{subject}}}}
	coveragePath := filepath.Join(dir, "coverage.json")
	if err := os.WriteFile(coveragePath, core.JSONPayload(coverage), 0600); err != nil {
		t.Fatal(err)
	}
	return kitVerifyOptions{configPath: cfgPath, configSource: "flag", coveragePath: coveragePath, attemptRoot: filepath.Join(dir, "attempts")}
}

// TestKitVerifyPreStartRefusalsPrintCheckpoint covers pre-start admission
// refusal (component-verification-runner): refusals an
// operator resolves on the verifier host start no attempt and print the
// canonical checkpoint call; invalid contracts stay ordinary refusals.
func TestKitVerifyPreStartRefusalsPrintCheckpoint(t *testing.T) {
	t.Setenv("CONVEYOR_KIT_SECRET_EMPTY", "")
	for _, tc := range []struct {
		name      string
		exercise  func(*verification.Exercise)
		local     []config.KitPermissionGrant
		want      string
		admission bool
	}{
		{"missing credential handle", func(e *verification.Exercise) {
			e.Prerequisites = []verification.Prerequisite{{ID: "api", Kind: "credential", EnvironmentBinding: "api"}}
		}, nil, "missing approved credential handle for api", true},
		{"missing credential value", func(e *verification.Exercise) {
			e.Prerequisites = []verification.Prerequisite{{ID: "api", Kind: "credential", EnvironmentBinding: "api"}}
		}, []config.KitPermissionGrant{{Binding: "api", Actions: []verification.VerificationPermission{{Kind: "credential", Binding: "api", Target: "CONVEYOR_KIT_SECRET_EMPTY"}}}}, "missing credential api", true},
		{"missing local network binding", func(e *verification.Exercise) {
			e.Permissions = []verification.Permission{{Kind: "network", TargetBinding: "provider"}}
		}, nil, "missing local kit_permissions binding for network binding provider", true},
		{"missing executable prerequisite", func(e *verification.Exercise) {
			e.Prerequisites = []verification.Prerequisite{{ID: "tool", Kind: "executable", EnvironmentBinding: "kit-unavailable-fixture"}}
		}, nil, "executable prerequisite tool kit-unavailable-fixture is unavailable", true},
		{"missing sensitive input binding", func(e *verification.Exercise) {
			e.Inputs = []verification.Input{{Name: "password", Type: "string", Required: true, Sensitive: true}}
		}, nil, "required sensitive input password", true},
		{"invalid contract", func(e *verification.Exercise) {
			e.Prerequisites = []verification.Prerequisite{{ID: "odd", Kind: "unknown-kind", EnvironmentBinding: "odd"}}
		}, nil, "unknown prerequisite", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := verification.Exercise{ID: "ordinary", Kind: "script", Argv: []string{"true"}, Cwd: ".", TimeoutSeconds: 5, RequiredAssertions: []verification.Assertion{}, Operations: []verification.Operation{}}
			tc.exercise(&e)
			f := newKitExecutionFixture(t, e)
			options := ordinaryKitVerifyOptions(t, f, "no_manifest", tc.local...)
			err := verifyKits(t.Context(), f.v.rpc, f.v.root, "task", options, &f.output)
			if err == nil || !strings.Contains(f.output.String()+err.Error(), tc.want) {
				t.Fatalf("refusal not named: %v\n%s", err, f.output.String())
			}
			guided := strings.Contains(f.output.String(), `outcome "operator_action_required"`) && strings.Contains(f.output.String(), "no attempt ran")
			if guided != tc.admission || strings.Contains(err.Error(), "not admitted before start") != tc.admission {
				t.Fatalf("admission=%t guidance=%t: %v\n%s", tc.admission, guided, err, f.output.String())
			}
			if f.starts != 0 || f.uploads != 0 || f.outcome != "" {
				t.Fatalf("pre-start refusal started an attempt: starts=%d uploads=%d state=%q", f.starts, f.uploads, f.outcome)
			}
		})
	}
}

func TestKitRunnerUIExecutionReport(t *testing.T) {
	e := verification.Exercise{ID: "check", Kind: "script", Argv: []string{"sh", "-c", "sleep 0.2"}, TimeoutSeconds: 5, RequiredAssertions: []verification.Assertion{}, Operations: []verification.Operation{}}
	f := newKitExecutionFixture(t, e)
	f.v.ui = &verification.UI{Argv: []string{"sh", "-c", "sleep 30 & wait"}, Port: 8765}
	f.v.uiRoot = f.v.root
	environment := core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "fixture", Deployment: "unknown", Attributes: map[string]string{}}
	if err := f.v.launch(t.Context(), e, f.v.root, t.TempDir(), "run", f.snapshot.Attempts[0].Subject, environment, nil); err != nil {
		t.Fatal(err)
	}
	if len(f.snapshot.Evidence) != 2 {
		t.Fatal("missing child or UI execution report")
	}
	for _, item := range f.snapshot.Evidence {
		if item.Envelope.Type != "execution_report" {
			t.Fatal("wrong report type")
		}
	}
}

// The server goes offline while the child runs, so at least one monitor tick
// meets a transient renewal failure before the execution report exhausts its
// upload retries. The 10 ms first retry delay keeps the five-attempt doubling
// schedule without 15 s of real backoff (component-verification-runner).
func TestKitRunnerOfflineEvidenceRetentionAndRetry(t *testing.T) {
	backoff := kitUploadBackoff
	kitUploadBackoff = 10 * time.Millisecond
	t.Cleanup(func() { kitUploadBackoff = backoff })
	e := verification.Exercise{ID: "offline", Kind: "script", Argv: []string{"sh", "-c", "sleep 2"}, TimeoutSeconds: 10, RequiredAssertions: []verification.Assertion{}, Operations: []verification.Operation{}}
	f := newKitExecutionFixture(t, e)
	root := t.TempDir()
	time.AfterFunc(200*time.Millisecond, func() { f.mu.Lock(); f.offline = true; f.mu.Unlock() })
	environment := core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "fixture", Deployment: "unknown", Attributes: map[string]string{}}
	err := f.v.launch(t.Context(), e, f.v.root, root, "run", f.snapshot.Attempts[0].Subject, environment, nil)
	if err == nil || !strings.Contains(err.Error(), "retained") {
		t.Fatalf("offline output not retained: %v", err)
	}
	path := filepath.Join(root, "run", "spool", "execution.json")
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.offline = false
	f.mu.Unlock()
	if err := f.v.resumeSpool(t.Context(), root, f.snapshot.Attempts[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("acknowledged spool not removed")
	}
	if f.uploads != 1 || f.starts != 0 {
		t.Fatal("spool retry relaunched execution")
	}
}

// TestKitRunnerRefusedContextAndExpiryDuringRequest stops a running child
// when a context reread is refused, as for a replaced claim, or when the lease
// expires during a slow renewal (component-verification-runner invariant 22).
func TestKitRunnerRefusedContextAndExpiryDuringRequest(t *testing.T) {
	for _, refused := range []bool{false, true} {
		t.Run(fmt.Sprint(refused), func(t *testing.T) {
			e := verification.Exercise{ID: "stop", Kind: "script", Argv: []string{"sh", "-c", "sleep 20 & wait"}, TimeoutSeconds: 30, RequiredAssertions: []verification.Assertion{}, Operations: []verification.Operation{}}
			f := newKitExecutionFixture(t, e)
			if refused {
				time.AfterFunc(200*time.Millisecond, func() {
					f.mu.Lock()
					f.contextFails = true
					f.mu.Unlock()
				})
			} else {
				f.order.LeaseExpiresAt = time.Now().Add(1200 * time.Millisecond)
				f.v.order = f.order
				f.renewDelayAfter = 1
			}
			environment := core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "fixture", Deployment: "unknown", Attributes: map[string]string{}}
			started := time.Now()
			err := f.v.launch(t.Context(), e, f.v.root, t.TempDir(), "run", f.snapshot.Attempts[0].Subject, environment, nil)
			if err == nil || time.Since(started) > kitContextPollMax+4*time.Second {
				t.Fatalf("teardown %v after %s", err, time.Since(started))
			}
			if f.uploads != 0 || f.outcome != "" {
				t.Fatal("worker wrote after refused or expired authority")
			}
		})
	}
}

func TestKitRunnerRejectsParentCredentialAlias(t *testing.T) {
	t.Setenv("GH_TOKEN", "forge-alias-fixture")
	t.Setenv("CONVEYOR_KIT_SECRET_API", "forge-alias-fixture")
	e := verification.Exercise{Argv: []string{"true"}, Prerequisites: []verification.Prerequisite{{ID: "api", Kind: "credential", EnvironmentBinding: "api"}}}
	local := []verification.VerificationPermission{{Kind: "credential", Binding: "api", Target: "CONVEYOR_KIT_SECRET_API"}}
	if _, _, _, err := kitExerciseActions(e, t.TempDir(), "repo", local); err == nil {
		t.Fatal("forge credential alias reached child")
	}
}

func TestKitRunnerRetainsSanitizedOutput(t *testing.T) {
	e := verification.Exercise{ID: "output", Kind: "script", Argv: []string{"sh", "-c", `printf '%s\n' "$KIT_VALUE" 'https://example.test/path?password=unknown-secret' 'Authorization: unknown-header'`}, TimeoutSeconds: 5, RequiredAssertions: []verification.Assertion{}, Operations: []verification.Operation{}}
	f := newKitExecutionFixture(t, e)
	root := t.TempDir()
	env := core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "fixture", Deployment: "unknown", Attributes: map[string]string{}}
	if err := f.v.launch(t.Context(), e, f.v.root, root, "run", f.snapshot.Attempts[0].Subject, env, []string{"KIT_VALUE=credential-secret-fixture"}); err != nil {
		t.Fatal(err)
	}
	output, err := os.ReadFile(filepath.Join(root, "run", "output.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"credential-secret-fixture", "unknown-secret", "unknown-header"} {
		if bytes.Contains(output, []byte(secret)) {
			t.Fatal("sensitive output retained")
		}
	}
}

func TestKitRunnerDigestAndMissingBindingAdmission(t *testing.T) {
	f := newKitExecutionFixture(t, verification.Exercise{ID: "observe"})
	f.v.snapshot.Contexts[0].GoverningPins = []core.VerificationPin{{Kind: "requirement", DocumentID: "req-sample", Version: 1}}
	subject := store.VerificationSubjectContract{Subject: core.VerificationSubject{Kind: "kit", KitID: "sample", KitVersion: "1", ExerciseID: "observe", ContentDigest: strings.Repeat("b", 64)}, Contract: verification.Exercise{ID: "observe"}}
	if err := f.v.run(t.Context(), subject, t.TempDir()); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("changed kit admitted: %v", err)
	}
	subject = store.VerificationSubjectContract{Subject: f.snapshot.Attempts[0].Subject, Contract: verification.Exercise{ID: "observe", Permissions: []verification.Permission{{Kind: "network", TargetBinding: "fixture"}}}}
	err := f.v.run(t.Context(), subject, t.TempDir())
	var admission *kitAdmissionError
	if err == nil || !strings.Contains(err.Error(), "network fixture") || !errors.As(err, &admission) {
		t.Fatalf("missing action not named: %v", err)
	}
	// component-verification-runner: the runner names the grounded checkpoint call.
	var guidance bytes.Buffer
	if err = kitCheckpointGuidance(&guidance, "order-1", "context-1", []string{"Verification blocked for observe: " + admission.Error()}, []error{admission}); err == nil || !errors.As(err, &admission) {
		t.Fatal("unadmitted subjects reported success")
	}
	for _, want := range []string{`context_id "context-1"`, `outcome "operator_action_required"`, "required_action", "recover verify order order-1", "no attempt ran", "report_verification_outcome"} {
		if !strings.Contains(guidance.String(), want) {
			t.Fatalf("guidance lacks %q: %s", want, guidance.String())
		}
	}
	if f.starts != 0 || f.uploads != 0 {
		t.Fatal("refused admission launched exercise")
	}
	if _, err := localKitGit(t.Context(), f.v.root, "checkout", "--detach"); err != nil {
		t.Fatal(err)
	}
	if err := f.v.checkCheckout(t.Context()); err == nil {
		t.Fatal("detached checkout admitted")
	}
}

func TestKitRunnerInteractiveCompletionUsesOperatorEvidence(t *testing.T) {
	e := verification.Exercise{ID: "interactive", Kind: "interactive", Argv: []string{"true"}, TimeoutSeconds: 5, RequiredAssertions: []verification.Assertion{}, Operations: []verification.Operation{}}
	f := newKitExecutionFixture(t, e)
	subject := f.snapshot.Attempts[0].Subject
	at := time.Now().UTC().Format(time.RFC3339Nano)
	observation := core.VerificationEvidence{SchemaVersion: 1, ID: "operator-observation", SubmissionKey: "operator", Type: "operator_observation", CapturedAt: at, ReceivedAt: at, SubmittedBy: "user:operator", CapturedBy: core.VerificationCaptureActor{Identity: "user:operator", Kind: "operator", Version: "1", Attribution: "authenticated_operator"}, WorkspaceID: "demo", TaskID: "task", WorkOrderID: "order", WorkOrderAttemptID: "claim", ContextID: "context", RunID: "run", Subject: subject, Revisions: f.snapshot.Contexts[0].Revisions, GoverningPins: []core.VerificationPin{}, SafeInputs: map[string]json.RawMessage{}, Environment: core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "fixture", Deployment: "unknown"}, Payload: core.JSONPayload(core.OperatorObservationPayload{OperatorID: "user:operator", Fact: "Completed the fixture interaction", CapturedAt: at, Supporting: []core.VerificationReference{{EvidenceID: "run-execution"}}})}
	if err := observation.Validate(core.VerificationEvidenceAuthority{SubmittedBy: observation.SubmittedBy, OperateGates: true}); err != nil {
		t.Fatal(err)
	}
	f.snapshot.Evidence = append(f.snapshot.Evidence, store.VerificationEvidenceRecord{Envelope: observation})
	env := observation.Environment
	env.Attributes = map[string]string{}
	if err := f.v.launch(t.Context(), e, f.v.root, t.TempDir(), "run", subject, env, nil); err != nil {
		t.Fatal(err)
	}
	if f.outcome != "succeeded" {
		t.Fatal("operator completion was not honored")
	}
}

func TestKitRunnerRejectsParentCredentialInOrdinaryInput(t *testing.T) {
	t.Setenv("GH_TOKEN", "forge-input-fixture")
	t.Setenv("CONVEYOR_KIT_SECRET_API", "kit-input-fixture")
	e := verification.Exercise{Inputs: []verification.Input{{Name: "message", Type: "string"}}}
	for _, value := range []string{"forge-input-fixture", "Bearer forge-input-fixture", "kit-input-fixture", "Bearer kit-input-fixture"} {
		raw, _ := json.Marshal(value)
		if _, _, _, _, err := kitInputValues(e, map[string]json.RawMessage{"message": raw}, nil); err == nil {
			t.Fatal("parent credential reached ordinary inputs")
		}
	}
	if _, _, _, _, err := kitInputValues(e, map[string]json.RawMessage{"message": json.RawMessage(`"ordinary message"`)}, nil); err != nil {
		t.Fatal(err)
	}
}

// component-verification-runner: no child, execution evidence, or provider action exists before launch.
func TestKitRunnerPrelaunchBlocked(t *testing.T) {
	for _, name := range []string{"missing", "digest", "report-failure", "authority-loss", "prepared-operation"} {
		t.Run(name, func(t *testing.T) {
			e := verification.Exercise{ID: "check", Kind: "script", Argv: []string{"missing-tool-fixture"}, TimeoutSeconds: 5}
			if name == "prepared-operation" {
				e.Operations = []verification.Operation{{ID: "create", TargetBinding: "fixture"}}
			}
			f := newKitExecutionFixture(t, e)
			if name == "digest" {
				e.Argv = []string{f.v.root}
			} // Directory resolves but cannot be hashed as a file.
			f.refuseOutcome = name == "report-failure"
			f.loseClaim = name == "authority-loss"
			root := t.TempDir()
			env := core.VerificationEnvironment{Attributes: map[string]string{}}
			err := f.v.launch(t.Context(), e, f.v.root, root, "run", f.snapshot.Attempts[0].Subject, env, nil)
			if err == nil {
				t.Fatal("pre-launch error returned success")
			}
			want := "blocked"
			if f.refuseOutcome || f.loseClaim {
				want = ""
			}
			if f.outcome != want {
				t.Fatalf("outcome %q want %q: %v", f.outcome, want, err)
			}
			if f.refuseOutcome && !strings.Contains(err.Error(), "outcome reporting failed") {
				t.Fatalf("lost reporting error: %v", err)
			}
			if strings.Contains(err.Error(), "missing-tool-fixture") {
				t.Fatal("diagnostic exposed argv")
			}
			if f.uploads != 0 || f.mutations != 0 {
				t.Fatal("pre-launch failure fabricated execution or mutated provider")
			}
			if name == "prepared-operation" && strings.Join(f.operations, ",") != "prepare" {
				t.Fatalf("operation state changed: %v", f.operations)
			}
			if !f.loseClaim {
				data, readErr := os.ReadFile(filepath.Join(root, "run", "prelaunch.json"))
				if readErr != nil || !strings.Contains(string(data), "diagnostic") || strings.Contains(string(data), "missing-tool-fixture") {
					t.Fatalf("unsafe or missing diagnostic: %s %v", data, readErr)
				}
			}
			// Reusing the same attempt directory cannot launch or report again.
			before := len(f.operations)
			if err := f.v.launch(t.Context(), e, f.v.root, root, "run", f.snapshot.Attempts[0].Subject, env, nil); err == nil {
				t.Fatal("attempt replay accepted")
			}
			if f.uploads != 0 || f.mutations != 0 || len(f.operations) != before {
				t.Fatal("replay performed work")
			}
		})
	}
}

// A command line that holds a secret must stop the attempt with a reason
// before the exercise, its kit page or a declared operation starts. Each row
// first runs the same two programs without the secret, so a missing trace in
// the refused run means that the runner held it back.
func TestKitRunnerSecretCommandBlocked(t *testing.T) {
	instrumented, err := filepath.Abs("testdata/verification-kit-runner/instrumented.py")
	if err != nil {
		t.Fatal(err)
	}
	// The characters give every encoded form of the value its own spelling.
	const secret = `launch >>>??? "fixture"`
	const argument, sentinel = "ordinary-argument", "harmless-argument-sentinel"
	goQuoted, jsonQuoted := strconv.Quote(secret), string(core.JSONPayload(secret))
	forms := []struct{ name, value string }{
		{"argument sentinel", sentinel},
		{"raw", secret},
		{"standard base64", base64.StdEncoding.EncodeToString([]byte(secret))},
		{"raw standard base64", base64.RawStdEncoding.EncodeToString([]byte(secret))},
		{"URL base64", base64.URLEncoding.EncodeToString([]byte(secret))},
		{"raw URL base64", base64.RawURLEncoding.EncodeToString([]byte(secret))},
		{"query escaped", url.QueryEscape(secret)},
		{"path escaped", url.PathEscape(secret)},
		{"Go quoted", goQuoted[1 : len(goQuoted)-1]},
		// A JSON file or request spells the value with JSON's own escapes.
		{"JSON quoted", jsonQuoted[1 : len(jsonQuoted)-1]},
	}
	// Failures name the form that was found and never print the text.
	found := func(text string) []string {
		var names []string
		for _, form := range forms {
			if strings.Contains(text, form.value) {
				names = append(names, form.name)
			}
		}
		return names
	}
	// foundBelow scans the name and content of everything below root and lists
	// the regular files.
	foundBelow := func(t *testing.T, root string) (names, files []string) {
		t.Helper()
		if err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			relative, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			names = append(names, found(relative)...)
			if entry.IsDir() {
				return nil
			}
			files = append(files, relative)
			data, err := os.ReadFile(path)
			names = append(names, found(string(data))...)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return names, files
	}
	redactor := redact.New([]string{"factory-secret-fixture", "claim-secret-fixture", secret})
	spellings := map[string]bool{}
	for _, form := range forms {
		spellings[form.value] = true
		if !slices.Contains(found("before "+form.value+" after"), form.name) {
			t.Fatalf("the scan misses the %s form", form.name)
		}
		seeded := t.TempDir()
		if err := os.WriteFile(filepath.Join(seeded, "seeded"), []byte(form.value), 0600); err != nil {
			t.Fatal(err)
		}
		if names, _ := foundBelow(t, seeded); !slices.Contains(names, form.name) {
			t.Fatalf("the file scan misses the %s form", form.name)
		}
	}
	if len(spellings) != len(forms) {
		t.Fatalf("%d spellings for %d forms", len(spellings), len(forms))
	}
	for _, tc := range []struct {
		name, reason string
		ui, program  bool
	}{
		{name: "exercise", reason: "exercise command line holds a secret"},
		{name: "UI", reason: "kit UI command line holds a secret", ui: true},
		{name: "exercise name", reason: "exercise command line holds a secret", program: true},
		{name: "UI name", reason: "kit UI command line holds a secret", ui: true, program: true},
	} {
		// run launches both programs on its own fixture, with the secret in
		// the selected command line or with an ordinary value in its place.
		run := func(t *testing.T, refused bool) {
			outside := t.TempDir()
			exerciseMark, uiMark, handshake := filepath.Join(outside, "exercise-ran"), filepath.Join(outside, "ui-ran"), filepath.Join(outside, "handshake")
			if err := syscall.Mkfifo(handshake, 0600); err != nil {
				t.Fatal(err)
			}
			// The exercise waits on the pipe for the kit page, so a run that
			// starts both programs always leaves both marks.
			e := verification.Exercise{ID: "check", Kind: "script", TimeoutSeconds: 20, RequiredAssertions: []verification.Assertion{}, Operations: []verification.Operation{{ID: "create", TargetBinding: "fixture"}},
				Argv: []string{"sh", "-c", `: > "$1" && read -r ready < "$2" && exec python3 "$3"`, "exercise", exerciseMark, handshake, instrumented, argument, sentinel}}
			ui := &verification.UI{Port: 8765, Argv: []string{"sh", "-c", `: > "$1" && echo ready > "$2"`, "ui", uiMark, handshake, argument, sentinel}}
			selected := e.Argv
			if tc.ui {
				selected = ui.Argv
			}
			position, value := slices.Index(selected, argument), argument
			if refused {
				value = secret
			}
			if tc.program {
				// Both names lead to the same shell, so only the name differs.
				shell, err := kitDefaultToolchain().lookPath("sh", outside)
				if err != nil {
					t.Fatal(err)
				}
				position, value = 0, filepath.Join(outside, value)
				if err := os.Symlink(shell, value); err != nil {
					t.Fatal(err)
				}
			}
			selected[position] = value
			for _, argv := range [][]string{e.Argv, ui.Argv} {
				for i, arg := range argv {
					clean, _ := redactor.Redact(arg)
					holds := refused && &argv[0] == &selected[0] && i == position
					if (clean != arg) != holds {
						t.Fatalf("argument %d of a command line: redacted %t, want %t", i, clean != arg, holds)
					}
				}
			}

			f := newKitExecutionFixture(t, e)
			provider := f.v.rpc.client.base + "/provider"
			f.v.ui, f.v.uiRoot, f.v.redactor = ui, f.v.root, redactor
			toolchain := kitDefaultToolchain()
			tools, err := toolchain.preflight("ordinary:check", e, f.v.root, ui, f.v.uiRoot, redactor)
			if err != nil {
				t.Fatal("a tool did not resolve")
			}
			f.v.toolchain, f.v.tools = &toolchain, &tools
			attributes := toolchain.attributes(tools)
			for role, tool := range map[string]*kitResolvedTool{"entrypoint": tools.entrypoint, "ui": tools.ui} {
				shell, err := toolchain.lookPath("sh", f.v.root)
				if err != nil {
					t.Fatal(err)
				}
				digest, err := kitToolDigest(shell)
				if err != nil {
					t.Fatal(err)
				}
				if tool == nil || tool.path != shell || tool.digest != digest || attributes[role+"_path"] != shell || attributes[role+"_sha256"] != digest {
					t.Fatalf("the %s did not resolve to the shell and its digest", role)
				}
			}
			environment := core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "fixture", Deployment: "unknown", Attributes: attributes}

			// The recorder keeps each request as sent and passes it on.
			var recorded sync.Mutex
			requests := map[string][]string{}
			upstream := f.v.rpc.client.base
			recorder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				var call struct {
					Params struct {
						Name string `json:"name"`
					} `json:"params"`
				}
				_ = json.Unmarshal(body, &call)
				recorded.Lock()
				requests[call.Params.Name] = append(requests[call.Params.Name], string(body))
				recorded.Unlock()
				forward, err := http.NewRequestWithContext(r.Context(), r.Method, upstream+r.URL.Path, bytes.NewReader(body))
				if err != nil {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				response, err := http.DefaultClient.Do(forward)
				if err != nil {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				defer response.Body.Close()
				w.WriteHeader(response.StatusCode)
				_, _ = io.Copy(w, response.Body)
			}))
			t.Cleanup(recorder.Close)
			f.v.rpc.client.base = recorder.URL

			if state := f.snapshot.Attempts[0].State; state != "running" {
				t.Fatalf("the attempt starts %s", state)
			}
			attempts := t.TempDir()
			launchErr := f.v.launch(t.Context(), e, f.v.root, attempts, "run", f.snapshot.Attempts[0].Subject, environment, []string{"FIXTURE_PROVIDER_URL=" + provider})

			recorded.Lock()
			defer recorded.Unlock()
			f.mu.Lock()
			defer f.mu.Unlock()
			state, operations := f.snapshot.Attempts[0].State, strings.Join(f.operations, ",")
			_, exerciseErr := os.Stat(exerciseMark)
			_, uiErr := os.Stat(uiMark)
			names, files := foundBelow(t, attempts)
			if !refused {
				if launchErr != nil || f.outcome != "succeeded" || state != "succeeded" {
					t.Fatalf("the ordinary command lines ended %s with the attempt %s: %v", f.outcome, state, launchErr)
				}
				if exerciseErr != nil || uiErr != nil {
					t.Fatalf("a program left no mark: exercise %v, UI %v", exerciseErr, uiErr)
				}
				if operations != "prepare,dispatching,completed" || f.mutations != 1 {
					t.Fatalf("operation actions %s with %d mutations", operations, f.mutations)
				}
				var reports []string
				for _, record := range f.snapshot.Evidence {
					reports = append(reports, record.Envelope.SubmissionKey+":"+record.Envelope.Type)
				}
				slices.Sort(reports)
				if f.uploads != 2 || strings.Join(reports, ",") != "execution-ui:execution_report,execution:execution_report" {
					t.Fatalf("%d uploads of reports %v", f.uploads, reports)
				}
				// The sentinel in both reports proves that the recorder sees
				// what the runner sends.
				if sent := requests["submit_verification_evidence"]; len(sent) != 2 || !slices.Contains(found(sent[0]), "argument sentinel") || !slices.Contains(found(sent[1]), "argument sentinel") {
					t.Fatalf("the recorder missed a report: %d requests", len(sent))
				}
				if len(requests["report_verification_outcome"]) != 1 {
					t.Fatalf("%d outcome requests", len(requests["report_verification_outcome"]))
				}
				return
			}

			// Every check reports its own failure, so one fault cannot hide
			// another. No message prints text that can hold the secret.
			if f.outcome != "blocked" || state != "blocked" || len(requests["report_verification_outcome"]) != 1 {
				t.Errorf("outcome %q with the attempt still %s after %d outcome requests", f.outcome, state, len(requests["report_verification_outcome"]))
			}
			if f.explanation != tc.reason {
				t.Errorf("wrong explanation; it holds %v", found(f.explanation))
			}
			if launchErr == nil || launchErr.Error() != tc.reason {
				t.Error("the returned error is not the fixed reason")
			}
			if launchErr != nil && len(found(launchErr.Error())) != 0 {
				t.Errorf("the returned error holds %v", found(launchErr.Error()))
			}
			if f.output.String() != tc.reason+": blocked (attempt run)\n" {
				t.Error("the output is not the fixed reason and the attempt")
			}
			if held := found(f.output.String()); len(held) != 0 {
				t.Errorf("the output holds %v", held)
			}
			diagnostic, readErr := os.ReadFile(filepath.Join(attempts, "run", "prelaunch.json"))
			if readErr != nil || !bytes.Equal(diagnostic, core.JSONPayload(map[string]string{"diagnostic": tc.reason})) {
				t.Errorf("prelaunch.json does not hold only the fixed reason: read error %v", readErr)
			}
			if strings.Join(files, ",") != filepath.Join("run", "prelaunch.json") {
				t.Errorf("the attempt directory holds %d files", len(files))
			}
			if len(names) != 0 {
				t.Errorf("the attempt directory holds %v", names)
			}
			for _, key := range []string{"entrypoint_path", "entrypoint_sha256", "ui_path", "ui_sha256", "toolchain_scope", "toolchain_search_path"} {
				if environment.Attributes[key] == "" {
					t.Errorf("the environment lost %s", key)
				}
			}
			for key, value := range environment.Attributes {
				if held := append(found(key), found(value)...); len(held) != 0 {
					t.Errorf("an environment attribute holds %v", held)
				}
			}
			for name, sent := range requests {
				for _, body := range sent {
					if held := found(body); len(held) != 0 {
						t.Errorf("a %s request holds %v", name, held)
					}
				}
			}
			if !errors.Is(exerciseErr, syscall.ENOENT) || !errors.Is(uiErr, syscall.ENOENT) {
				t.Errorf("a program ran: exercise mark %v, UI mark %v", exerciseErr == nil, uiErr == nil)
			}
			if f.uploads != 0 || len(f.snapshot.Evidence) != 0 || len(requests["submit_verification_evidence"]) != 0 {
				t.Errorf("evidence request observed: %d uploads, %d records", f.uploads, len(f.snapshot.Evidence))
			}
			if operations != "" || len(requests["prepare_verification_operation"]) != 0 {
				t.Errorf("operation actions reached the server: %s", operations)
			}
			if f.mutations != 0 {
				t.Errorf("the provider changed %d times", f.mutations)
			}
		}
		t.Run(tc.name, func(t *testing.T) {
			run(t, false)
			run(t, true)
		})
	}
}

func TestKitRunnerPreparationRefusal(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		refuseAt                 int
		prepareState             string
		loseClaim, refuseOutcome bool
	}{
		{name: "first", refuseAt: 1},
		{name: "after preparation", refuseAt: 2},
		{name: "after resolved reuse", refuseAt: 2, prepareState: "not_applied"},
		{name: "authority lost", refuseAt: 1, loseClaim: true},
		{name: "outcome refused", refuseAt: 1, refuseOutcome: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := verification.Exercise{ID: "check", Kind: "script", Argv: []string{"missing-tool-fixture"}, TimeoutSeconds: 5, Operations: []verification.Operation{{ID: "first", TargetBinding: "fixture"}, {ID: "second", TargetBinding: "fixture"}}}
			f := newKitExecutionFixture(t, e)
			f.refusePrepareAt, f.prepareRefusal, f.loseOnPrepare, f.refuseOutcome = tc.refuseAt, "verification_operation_held_by_another_task at step_id: reconcile the holder", tc.loseClaim, tc.refuseOutcome
			f.prepareState = tc.prepareState
			err := f.v.launch(t.Context(), e, f.v.root, t.TempDir(), "run", f.snapshot.Attempts[0].Subject, core.VerificationEnvironment{Attributes: map[string]string{}}, nil)
			if err == nil || !strings.Contains(err.Error(), "prepare_verification_operation refused: verification_operation_held_by_another_task") {
				t.Fatalf("missing preparation refusal: %v", err)
			}
			for _, secret := range []string{"missing-tool-fixture", "claim-secret-fixture", "factory-secret-fixture"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("error exposed a secret or argv: %v", err)
				}
			}
			if f.uploads != 0 || f.mutations != 0 || len(f.signals) != 0 || len(f.operations) != tc.refuseAt-1 {
				t.Fatalf("prelaunch side effects: %+v", f.operations)
			}
			if tc.loseClaim {
				if f.outcome != "" || !strings.Contains(err.Error(), "outcome not reported") {
					t.Fatalf("lost authority: %q %v", f.outcome, err)
				}
				return
			}
			if tc.refuseOutcome {
				if f.outcome != "" || !strings.Contains(err.Error(), "outcome reporting failed") {
					t.Fatalf("report failure: %q %v", f.outcome, err)
				}
				return
			}
			if f.outcome != "blocked" || f.snapshot.Attempts[0].State != "blocked" || !strings.Contains(f.explanation, "verification_operation_held_by_another_task") {
				t.Fatalf("blocked outcome: %q %q", f.outcome, f.explanation)
			}
			guidance := f.output.String()
			for _, want := range []string{"run", "attempt_blocked", "operator_action_required", "reconcile the holder"} {
				if !strings.Contains(guidance, want) {
					t.Fatalf("guidance missing %s: %s", want, guidance)
				}
			}
			if strings.Contains(guidance, "no attempt ran") {
				t.Fatalf("guidance denies the started attempt: %s", guidance)
			}
			if (tc.refuseAt > 1 && tc.prepareState != "not_applied") != strings.Contains(guidance, "operation_unresolved") {
				t.Fatalf("wrong unresolved guidance: %s", guidance)
			}
		})
	}
}

func TestKitRunnerPrepareMismatchLaunchesNoChild(t *testing.T) {
	refusal := &store.VerificationRefusal{Code: store.VerificationCodeOperationAuthorityChanged, Field: "context_id", Rule: "The verification authority changed.", Remedy: "Compare the governing context."}
	e := verification.Exercise{ID: "check", Kind: "script", Argv: []string{"sh", "-c", `touch "$CONVEYOR_KIT_ATTEMPT_DIR/started"`}, TimeoutSeconds: 5, Operations: []verification.Operation{{ID: "create", TargetBinding: "fixture"}}}
	f := newKitExecutionFixture(t, e)
	f.refusePrepareAt, f.prepareRefusal = 1, refusal.Error()
	root := t.TempDir()
	err := f.v.launch(t.Context(), e, f.v.root, root, "run", f.snapshot.Attempts[0].Subject, core.VerificationEnvironment{Attributes: map[string]string{}}, nil)
	if err == nil || !strings.Contains(err.Error(), refusal.Code+" at "+refusal.Field) || !strings.Contains(err.Error(), refusal.Remedy) {
		t.Fatalf("prepare refusal not surfaced: %v", err)
	}
	if f.mutations != 0 || len(f.operations) != 0 {
		t.Fatalf("refused prepare launched work: operations=%v mutations=%d", f.operations, f.mutations)
	}
	if _, statErr := os.Stat(filepath.Join(root, "run", "started")); !os.IsNotExist(statErr) {
		t.Fatal("refused prepare started a child")
	}
}

// TestKitMissingLocalBindingGuidance requires that an exercise whose declared
// external target has no local kit_permissions binding is refused before any
// start, and that the printed checkpoint guidance names the local correction
// on the verifier host and the recovery, never a server grant
// (req-verification-kits AC-3.2, AC-7.3; DEC-175(2), (3);
// component-verification-runner invariant 1).
func TestKitMissingLocalBindingGuidance(t *testing.T) {
	e := verification.Exercise{ID: "ordinary", Kind: "script", Argv: []string{"true"}, Cwd: ".", TimeoutSeconds: 5, RequiredAssertions: []verification.Assertion{}, Operations: []verification.Operation{}, Permissions: []verification.Permission{{Kind: "network", TargetBinding: "provider"}}}
	f := newKitExecutionFixture(t, e)
	options := ordinaryKitVerifyOptions(t, f, "no_manifest")
	err := verifyKits(t.Context(), f.v.rpc, f.v.root, "task", options, &f.output)
	var admission *kitAdmissionError
	if err == nil || !errors.As(err, &admission) || !strings.Contains(err.Error(), "missing local kit_permissions binding for network binding provider") {
		t.Fatalf("missing local binding was not an admission refusal: %v", err)
	}
	output := f.output.String()
	for _, want := range []string{"no attempt ran", `outcome "operator_action_required"`, "operator-selected configuration outside the checkout", "recover verify order order"} {
		if !strings.Contains(output, want) {
			t.Fatalf("printed guidance lacks %q:\n%s", want, output)
		}
	}
	for _, retired := range []string{"grant", "verification permissions"} {
		if strings.Contains(strings.ToLower(output+err.Error()), retired) {
			t.Fatalf("guidance names the retired %q:\n%s\n%v", retired, output, err)
		}
	}
	if f.starts != 0 || f.uploads != 0 || f.outcome != "" {
		t.Fatalf("missing local binding started work: starts=%d uploads=%d outcome=%q", f.starts, f.uploads, f.outcome)
	}
}

// TestKitActionFreeRunNeedsNoLocalBinding runs an exercise that declares no
// external target or credential from operator configuration that holds no
// kit_permissions record, and requires that its start sends explicit empty
// effective actions and no local action (DEC-175(3);
// component-verification-runner invariant 1).
func TestKitActionFreeRunNeedsNoLocalBinding(t *testing.T) {
	e := verification.Exercise{ID: "ordinary", Kind: "script", Argv: []string{"true"}, Cwd: ".", TimeoutSeconds: 5, RequiredAssertions: []verification.Assertion{}, Operations: []verification.Operation{}}
	f := newKitExecutionFixture(t, e)
	options := ordinaryKitVerifyOptions(t, f, "no_manifest")
	raw, err := os.ReadFile(options.configPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "kit_permissions") && !strings.Contains(string(raw), "kit_permissions: []") {
		t.Fatalf("fixture configuration holds a kit_permissions record:\n%s", raw)
	}
	if err := verifyKits(t.Context(), f.v.rpc, f.v.root, "task", options, &f.output); err != nil {
		t.Fatal(err)
	}
	if f.starts != 1 || f.outcome != "succeeded" || len(f.started) != 1 {
		t.Fatalf("action-free run: starts=%d outcome=%q", f.starts, f.outcome)
	}
	if start := f.started[0]; start.EffectiveActions == nil || len(start.EffectiveActions) != 0 || len(start.LocalActions) != 0 {
		t.Fatalf("action-free start = %+v", start)
	}
}

// TestKitPermissionsUntrustedSourceRefused applies the configuration trust rule
// of verification_toolchains to kit_permissions: only an operator-selected file
// outside every checkout input may supply local actions, and a refusal starts
// no attempt, registers no operation and launches no child
// (req-verification-kits REQ-7/AC-7.3; component-verification-runner).
func TestKitPermissionsUntrustedSourceRefused(t *testing.T) {
	e := verification.Exercise{ID: "ordinary", Kind: "script", Argv: []string{"true"}, Cwd: ".", TimeoutSeconds: 5, RequiredAssertions: []verification.Assertion{}, Operations: []verification.Operation{}}
	// A real record the exercise does not use. An untrusted source is refused
	// even for an exercise that needs no local binding (DEC-175(3)).
	untrustedRecord := config.KitPermissionGrant{Binding: "api", Actions: []verification.VerificationPermission{{Kind: "network", Binding: "api", Target: "https://api.test:443"}}}
	refusedRun := func(t *testing.T, f *kitExecutionFixture, options kitVerifyOptions, want string) {
		t.Helper()
		err := verifyKits(t.Context(), f.v.rpc, f.v.root, "task", options, &f.output)
		var preflight *kitPreflightError
		var admission *kitAdmissionError
		if err == nil || !errors.As(err, &preflight) || !errors.As(err, &admission) {
			t.Fatalf("%s %s admitted kit_permissions: %v", options.configSource, options.configPath, err)
		}
		for _, text := range []string{"kit_permissions_untrusted_source", want, "no attempt was started", "--config, CONVEYOR_CONFIG or the user default"} {
			if !strings.Contains(err.Error(), text) {
				t.Fatalf("diagnostic lacks %q: %v", text, err)
			}
		}
		if !strings.Contains(f.output.String(), `outcome "operator_action_required"`) {
			t.Fatalf("refusal did not print the checkpoint guidance:\n%s", f.output.String())
		}
		if f.starts != 0 || len(f.operations) != 0 || f.uploads != 0 || f.outcome != "" {
			t.Fatalf("untrusted kit_permissions consumed work: starts=%d operations=%v uploads=%d outcome=%q", f.starts, f.operations, f.uploads, f.outcome)
		}
	}
	// commitConfig places the options' configuration inside the checkout as
	// committed repository content, so the checkout stays clean.
	commitConfig := func(t *testing.T, f *kitExecutionFixture, options kitVerifyOptions) string {
		t.Helper()
		data, err := os.ReadFile(options.configPath)
		if err != nil {
			t.Fatal(err)
		}
		inside := filepath.Join(f.v.root, localConfigName)
		if err = os.WriteFile(inside, data, 0o600); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"add", localConfigName}, {"commit", "-qm", "repository kit_permissions"}} {
			if _, err := localKitGit(t.Context(), f.v.root, args...); err != nil {
				t.Fatal(err)
			}
		}
		head, err := localKitGit(t.Context(), f.v.root, "rev-parse", "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		f.order.HeadSHA = strings.TrimSpace(string(head))
		f.snapshot.Contexts[0].Revisions[0].SHA = f.order.HeadSHA
		return inside
	}
	for _, tc := range []struct {
		name, want string
		setup      func(*testing.T, *kitExecutionFixture, kitVerifyOptions) kitVerifyOptions
	}{
		{"working-directory file", "not operator-selected configuration", func(t *testing.T, f *kitExecutionFixture, o kitVerifyOptions) kitVerifyOptions {
			o.configSource = "working-directory file"
			return o
		}},
		{"unidentified source", "an unidentified source", func(t *testing.T, f *kitExecutionFixture, o kitVerifyOptions) kitVerifyOptions {
			o.configSource = ""
			return o
		}},
		{"flag inside checkout", "repository content inside the verified checkout", func(t *testing.T, f *kitExecutionFixture, o kitVerifyOptions) kitVerifyOptions {
			o.configPath = commitConfig(t, f, o)
			return o
		}},
		{"CONVEYOR_CONFIG inside checkout", "repository content inside the verified checkout", func(t *testing.T, f *kitExecutionFixture, o kitVerifyOptions) kitVerifyOptions {
			o.configPath, o.configSource = commitConfig(t, f, o), "environment CONVEYOR_CONFIG"
			return o
		}},
		{"symlink into checkout", "repository content inside the verified checkout", func(t *testing.T, f *kitExecutionFixture, o kitVerifyOptions) kitVerifyOptions {
			inside := commitConfig(t, f, o)
			link := filepath.Join(t.TempDir(), "linked.yaml")
			if err := os.Symlink(inside, link); err != nil {
				t.Fatal(err)
			}
			o.configPath = link
			return o
		}},
		{"symlink into Git directory", "repository content inside the verified checkout", func(t *testing.T, f *kitExecutionFixture, o kitVerifyOptions) kitVerifyOptions {
			data, err := os.ReadFile(o.configPath)
			if err != nil {
				t.Fatal(err)
			}
			common, err := localKitGit(t.Context(), f.v.root, "rev-parse", "--path-format=absolute", "--git-common-dir")
			if err != nil {
				t.Fatal(err)
			}
			inside := filepath.Join(strings.TrimSpace(string(common)), localConfigName)
			if err = os.WriteFile(inside, data, 0o600); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(t.TempDir(), "common.yaml")
			if err = os.Symlink(inside, link); err != nil {
				t.Fatal(err)
			}
			o.configPath, o.configSource = link, "environment CONVEYOR_CONFIG"
			return o
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newKitExecutionFixture(t, e)
			options := tc.setup(t, f, ordinaryKitVerifyOptions(t, f, "no_manifest", untrustedRecord))
			refusedRun(t, f, options, tc.want)
		})
	}
	for _, source := range []string{"flag", "environment CONVEYOR_CONFIG", "user default"} {
		t.Run("external "+source, func(t *testing.T) {
			f := newKitExecutionFixture(t, e)
			options := ordinaryKitVerifyOptions(t, f, "no_manifest", untrustedRecord)
			options.configSource = source
			if err := verifyKits(t.Context(), f.v.rpc, f.v.root, "task", options, &f.output); err != nil {
				t.Fatal(err)
			}
			if f.starts != 1 || f.outcome != "succeeded" {
				t.Fatalf("operator kit_permissions: starts=%d outcome=%q", f.starts, f.outcome)
			}
		})
	}
	t.Run("kit subject", func(t *testing.T) {
		h := newToolchainHost(t)
		f, subject := newToolchainKitFixture(t, h)
		toolchainSubject(f, []config.VerificationToolchain{h.record(f.v.rpc.client.base)})
		f.v.config.KitPermissions = []config.KitPermissionGrant{{Server: f.v.rpc.client.base, Workspace: "demo", Repository: "repo", Binding: untrustedRecord.Binding, Actions: untrustedRecord.Actions}}
		f.v.configSource, f.v.configRefusal = "flag", "is repository content inside the verified checkout"
		err := f.v.run(t.Context(), subject, t.TempDir())
		var admission *kitAdmissionError
		if !errors.As(err, &admission) || !strings.Contains(err.Error(), "kit_permissions_untrusted_source") || !strings.Contains(err.Error(), "no attempt was started") {
			t.Fatalf("kit subject admitted untrusted kit_permissions: %v", err)
		}
		if f.starts != 0 || len(f.operations) != 0 || f.outcome != "" {
			t.Fatalf("kit refusal consumed work: starts=%d operations=%v outcome=%q", f.starts, f.operations, f.outcome)
		}
		if _, err := os.Stat(filepath.Join(h.observed, "main.env")); !os.IsNotExist(err) {
			t.Fatal("untrusted kit_permissions launched a child")
		}
		f.v.configRefusal = ""
		if err := f.v.run(t.Context(), subject, t.TempDir()); err != nil {
			t.Fatal(err)
		}
		if f.starts != 1 || f.outcome != "succeeded" {
			t.Fatalf("trusted kit subject: starts=%d outcome=%q", f.starts, f.outcome)
		}
	})
	t.Run("frozen fallback", func(t *testing.T) {
		f := newKitFallbackRecoveryFixture(t)
		f.snapshot.Obligations = nil
		record := untrustedRecord
		record.Server, record.Workspace, record.Repository = f.v.rpc.client.base, "demo", "repo"
		cfgData, err := yaml.Marshal(config.Config{KitPermissions: []config.KitPermissionGrant{record}})
		if err != nil {
			t.Fatal(err)
		}
		inside := filepath.Join(f.v.root, localConfigName)
		if err = os.WriteFile(inside, cfgData, 0o600); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"add", localConfigName}, {"commit", "-qm", "repository kit_permissions"}} {
			if _, err := localKitGit(t.Context(), f.v.root, args...); err != nil {
				t.Fatal(err)
			}
		}
		head, err := localKitGit(t.Context(), f.v.root, "rev-parse", "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		headSHA := strings.TrimSpace(string(head))
		f.order.HeadSHA = headSHA
		f.v.order.HeadSHA = headSHA
		f.snapshot.Contexts[0].Revisions[0].SHA = headSHA
		f.snapshot.Contexts[0].BaselineSHA = headSHA
		f.v.snapshot = f.snapshot
		dir := t.TempDir()
		options := kitVerifyOptions{contextID: "context", configSource: "flag", configPath: inside, coveragePath: filepath.Join(dir, "coverage.json"), attemptRoot: filepath.Join(dir, "attempts")}
		coverage := store.VerificationCoverage{Sources: []store.VerificationCoverageSource{}, ObligationIDs: []string{}, Justification: "Only the fallback applies"}
		if err = os.WriteFile(options.coveragePath, core.JSONPayload(coverage), 0o600); err != nil {
			t.Fatal(err)
		}
		refusedRun(t, f.kitExecutionFixture, options, "repository content inside the verified checkout")
		entries, err := os.ReadDir(options.attemptRoot)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("frozen fallback refusal created attempt work: %v", entries)
		}
	})
}

// TestKitRPCSurfacesServerRefusal: a coded server refusal reaches the
// command's error output with its code and field, a JSON-RPC error message is
// surfaced, an empty envelope or refusal keeps the fallback sentence, and a
// transport failure keeps its transient error (component-verification-runner).
func TestKitRPCSurfacesServerRefusal(t *testing.T) {
	e := verification.Exercise{ID: "ordinary", Kind: "script", Argv: []string{"true"}, Cwd: ".", TimeoutSeconds: 5, RequiredAssertions: []verification.Assertion{}, Operations: []verification.Operation{}}
	f := newKitExecutionFixture(t, e)
	f.startRefusal = "verification_request_shape at environment.deployment: the value must be a non-blank text. Compare the call with the tool's input schema from tools/list."
	err := verifyKits(t.Context(), f.v.rpc, f.v.root, "task", ordinaryKitVerifyOptions(t, f, "no_manifest"), &f.output)
	var admission *kitAdmissionError
	if err == nil || errors.As(err, &admission) || !strings.Contains(err.Error(), "start_verification_attempt refused: verification_request_shape at environment.deployment: ") {
		t.Fatalf("command error = %v, want the surfaced coded refusal", err)
	}
	if f.outcome != "" || strings.Contains(f.output.String(), "Record the operator checkpoint") {
		t.Fatalf("a server refusal changed classification: outcome %q, output %q", f.outcome, f.output.String())
	}

	reply := func(envelope any) kitRPC {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _ = json.NewEncoder(w).Encode(envelope) }))
		t.Cleanup(server.Close)
		return kitRPC{client: &client{base: server.URL, token: "factory-secret-fixture", workspace: "demo"}, order: "order", session: "session", claimToken: "claim-secret-fixture"}
	}
	fallback := "start_verification_attempt refused or unavailable; inspect the claim and verification context"
	for _, tc := range []struct {
		name     string
		envelope any
		want     string
	}{
		{"json-rpc error", map[string]any{"jsonrpc": "2.0", "id": 1, "error": map[string]any{"code": -32602, "message": "invalid tool arguments"}}, "start_verification_attempt refused: invalid tool arguments"},
		{"control characters", map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": "verification_actions_uncovered at effective_actions:\nno binding\x1b[31m"}}}}, "start_verification_attempt refused: verification_actions_uncovered at effective_actions: no binding [31m"},
		{"empty envelope", map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{}}, fallback},
		{"empty refusal", map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": " "}}}}, fallback},
		{"two items", map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": "a"}, {"type": "text", "text": "b"}}}}, fallback},
	} {
		if err := reply(tc.envelope).call(t.Context(), "start_verification_attempt", map[string]any{}, nil); err == nil || err.Error() != tc.want {
			t.Fatalf("%s: got %v, want %q", tc.name, err, tc.want)
		}
	}
	long := reply(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": strings.Repeat("é", kitRefusalLimit)}}}})
	if err := long.call(t.Context(), "start_verification_attempt", map[string]any{}, nil); err == nil || len(err.Error()) > len("start_verification_attempt refused: ")+kitRefusalLimit || !utf8.ValidString(err.Error()) {
		t.Fatalf("long refusal not bounded: %d bytes", len(err.Error()))
	}
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closed.Close()
	transport := kitRPC{client: &client{base: closed.URL, token: "factory-secret-fixture", workspace: "demo"}, order: "order", session: "session", claimToken: "claim-secret-fixture"}
	if err := transport.call(t.Context(), "start_verification_attempt", map[string]any{}, nil); err == nil || strings.Contains(err.Error(), "start_verification_attempt refused") || !transientWorkerError(err) {
		t.Fatalf("transport failure classification changed: %v", err)
	}
}

// TestKitRPCRedactsEchoedTokens: when a fixture server echoes the launcher
// credential and the claim token in its refusal, neither reaches the error
// (component-verification-runner).
func TestKitRPCRedactsEchoedTokens(t *testing.T) {
	e := verification.Exercise{ID: "ordinary", Kind: "script", Argv: []string{"true"}, Cwd: ".", TimeoutSeconds: 5, RequiredAssertions: []verification.Assertion{}, Operations: []verification.Operation{}}
	f := newKitExecutionFixture(t, e)
	f.startRefusal = "verification_request_shape at bogus: launcher factory-secret-fixture claim claim-secret-fixture"
	err := verifyKits(t.Context(), f.v.rpc, f.v.root, "task", ordinaryKitVerifyOptions(t, f, "no_manifest"), &f.output)
	if err == nil || !strings.Contains(err.Error(), "verification_request_shape at bogus") {
		t.Fatalf("command error = %v", err)
	}
	for _, token := range []string{"factory-secret-fixture", "claim-secret-fixture"} {
		if strings.Contains(err.Error(), token) || strings.Contains(f.output.String(), token) {
			t.Fatalf("echoed %s reached the runner output: %v / %q", token, err, f.output.String())
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "error": map[string]any{"code": -32602, "message": "bad claim-secret-fixture"}})
	}))
	t.Cleanup(server.Close)
	rpc := kitRPC{client: &client{base: server.URL, token: "factory-secret-fixture", workspace: "demo"}, order: "order", session: "session", claimToken: "claim-secret-fixture"}
	if err := rpc.call(t.Context(), "start_verification_attempt", map[string]any{}, nil); err == nil || strings.Contains(err.Error(), "claim-secret-fixture") || !strings.Contains(err.Error(), "refused: bad ") {
		t.Fatalf("JSON-RPC echo: %v", err)
	}
}

// TestRootCommandHasNoVerificationPermissions pins DEC-175(2): the CLI has no
// verification command, so no inspect, grant, or revoke path exists, while
// kit verify and order recover stay.
func TestRootCommandHasNoVerificationPermissions(t *testing.T) {
	root := newRootCmd()
	if cmd, _, err := root.Find([]string{"verification", "permissions"}); err == nil && cmd != root {
		t.Fatalf("root command still has %q", cmd.CommandPath())
	}
	for _, c := range root.Commands() {
		if c.Name() == "verification" {
			t.Fatal("root command still registers verification")
		}
	}
	for _, path := range [][]string{{"kit", "verify"}, {"order", "recover"}} {
		if cmd, _, err := root.Find(path); err != nil || cmd.Name() != path[1] {
			t.Fatalf("root command lacks %v: %v", path, err)
		}
	}
}

// TestKitSensitiveInputAmbiguousHandlesRefused gives one required sensitive
// input two distinct local credential handles and sets only one of their
// variables. The runner must refuse the ambiguity before any environment
// lookup, as an admission refusal, and start, launch, register, and upload
// nothing (component-verification-runner invariant 13;
// req-verification-kits AC-3.2, AC-7.3).
func TestKitSensitiveInputAmbiguousHandlesRefused(t *testing.T) {
	for _, set := range []string{"CONVEYOR_KIT_SECRET_PW_A", "CONVEYOR_KIT_SECRET_PW_B"} {
		t.Run(set, func(t *testing.T) {
			t.Setenv("CONVEYOR_KIT_SECRET_PW_A", "")
			t.Setenv("CONVEYOR_KIT_SECRET_PW_B", "")
			t.Setenv(set, "sensitive-input-fixture")
			marker := filepath.Join(t.TempDir(), "launched")
			e := verification.Exercise{ID: "ordinary", Kind: "script", Argv: []string{"sh", "-c", "touch " + marker}, Cwd: ".", TimeoutSeconds: 5, RequiredAssertions: []verification.Assertion{}, Operations: []verification.Operation{{ID: "step", TargetBinding: "fixture"}}, Inputs: []verification.Input{{Name: "password", Type: "string", Required: true, Sensitive: true}}}
			f := newKitExecutionFixture(t, e)
			options := ordinaryKitVerifyOptions(t, f, "no_manifest", config.KitPermissionGrant{Binding: "password", Actions: []verification.VerificationPermission{{Kind: "credential", Binding: "password", Target: "CONVEYOR_KIT_SECRET_PW_A"}, {Kind: "credential", Binding: "password", Target: "CONVEYOR_KIT_SECRET_PW_B"}}})
			err := verifyKits(t.Context(), f.v.rpc, f.v.root, "task", options, &f.output)
			var admission *kitAdmissionError
			if err == nil || !errors.As(err, &admission) || !strings.Contains(err.Error(), "ambiguous sensitive input binding password") {
				t.Fatalf("ambiguous handles were not an admission refusal: %v", err)
			}
			if !strings.Contains(f.output.String(), `outcome "operator_action_required"`) || !strings.Contains(f.output.String(), "no attempt ran") {
				t.Fatalf("refusal did not print the checkpoint guidance:\n%s", f.output.String())
			}
			if strings.Contains(f.output.String()+err.Error(), "sensitive-input-fixture") {
				t.Fatal("refusal disclosed the credential value")
			}
			if f.starts != 0 || len(f.operations) != 0 || f.uploads != 0 || f.outcome != "" {
				t.Fatalf("ambiguous handles consumed work: starts=%d operations=%v uploads=%d outcome=%q", f.starts, f.operations, f.uploads, f.outcome)
			}
			if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
				t.Fatalf("ambiguous handles launched the child: %v", statErr)
			}
		})
	}
}

// TestKitInputValuesSensitiveHandles pins the sensitive input cases that the
// unique-handle rule leaves unchanged, and the ambiguity it refuses
// (component-verification-runner invariant 13): an absent optional input stays
// absent, one handle whose variable is unset refuses a required input and
// leaves an optional one absent, and two records with the identical target are
// one handle.
func TestKitInputValuesSensitiveHandles(t *testing.T) {
	t.Setenv("CONVEYOR_KIT_SECRET_SET", "sensitive-input-fixture")
	t.Setenv("CONVEYOR_KIT_SECRET_OTHER", "other-input-fixture")
	t.Setenv("CONVEYOR_KIT_SECRET_UNSET", "")
	handle := func(target string) verification.VerificationPermission {
		return verification.VerificationPermission{Kind: "credential", Binding: "password", Target: target}
	}
	for _, tc := range []struct {
		name      string
		required  bool
		local     []verification.VerificationPermission
		want      string
		admission bool
		present   bool
	}{
		{"absent optional input", false, nil, "", false, false},
		{"absent required input", true, nil, "missing credential binding for required sensitive input password", true, false},
		{"optional handle unset", false, []verification.VerificationPermission{handle("CONVEYOR_KIT_SECRET_UNSET")}, "", false, false},
		{"required handle unset", true, []verification.VerificationPermission{handle("CONVEYOR_KIT_SECRET_UNSET")}, "missing credential binding for required sensitive input password", true, false},
		{"one handle set", true, []verification.VerificationPermission{handle("CONVEYOR_KIT_SECRET_SET")}, "", false, true},
		{"identical records are one handle", true, []verification.VerificationPermission{handle("CONVEYOR_KIT_SECRET_SET"), handle("CONVEYOR_KIT_SECRET_SET")}, "", false, true},
		{"distinct handles, one set", true, []verification.VerificationPermission{handle("CONVEYOR_KIT_SECRET_UNSET"), handle("CONVEYOR_KIT_SECRET_SET")}, "ambiguous sensitive input binding password", true, false},
		{"distinct handles, both set", true, []verification.VerificationPermission{handle("CONVEYOR_KIT_SECRET_SET"), handle("CONVEYOR_KIT_SECRET_OTHER")}, "ambiguous sensitive input binding password", true, false},
		{"distinct handles, optional, none set", false, []verification.VerificationPermission{handle("CONVEYOR_KIT_SECRET_UNSET"), handle("CONVEYOR_KIT_SECRET_ABSENT")}, "ambiguous sensitive input binding password", true, false},
		{"handle without the kit prefix", true, []verification.VerificationPermission{handle("PASSWORD")}, "requires a kit credential handle", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := verification.Exercise{Inputs: []verification.Input{{Name: "password", Type: "string", Required: tc.required, Sensitive: true}}}
			safe, env, actions, secrets, err := kitInputValues(e, map[string]json.RawMessage{}, tc.local)
			if tc.want != "" {
				var admission *kitAdmissionError
				if err == nil || !strings.Contains(err.Error(), tc.want) || errors.As(err, &admission) != tc.admission {
					t.Fatalf("err = %v, want %q (admission %t)", err, tc.want, tc.admission)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			// A present sensitive input appears in the safe inputs only as
			// the redaction marker, and an absent one not at all.
			if got, ok := safe["password"]; ok != tc.present || (ok && string(got) != `"[redacted]"`) {
				t.Fatalf("present=%t: safe input %s", tc.present, got)
			}
			if tc.present != (len(actions) == 1 && len(secrets) == 1 && secrets[0] == "sensitive-input-fixture") || (!tc.present && (len(actions) != 0 || len(secrets) != 0)) {
				t.Fatalf("present=%t: actions %+v secrets %d", tc.present, actions, len(secrets))
			}
			if inputs := strings.Join(env, "\n"); tc.present != strings.Contains(inputs, "sensitive-input-fixture") {
				t.Fatalf("present=%t: child inputs %q", tc.present, inputs)
			}
		})
	}
}

// TestKitSensitiveInputIdenticalHandlesAreOne runs a required sensitive input
// whose two local records name the identical handle. They are one handle, so
// the exercise starts and succeeds, as it did before the unique-handle rule
// (component-verification-runner invariant 13).
func TestKitSensitiveInputIdenticalHandlesAreOne(t *testing.T) {
	t.Setenv("CONVEYOR_KIT_SECRET_PW_A", "sensitive-input-fixture")
	e := verification.Exercise{ID: "ordinary", Kind: "script", Argv: []string{"true"}, Cwd: ".", TimeoutSeconds: 5, RequiredAssertions: []verification.Assertion{}, Operations: []verification.Operation{}, Inputs: []verification.Input{{Name: "password", Type: "string", Required: true, Sensitive: true}}}
	f := newKitExecutionFixture(t, e)
	record := config.KitPermissionGrant{Binding: "password", Actions: []verification.VerificationPermission{{Kind: "credential", Binding: "password", Target: "CONVEYOR_KIT_SECRET_PW_A"}}}
	options := ordinaryKitVerifyOptions(t, f, "no_manifest", record, record)
	if err := verifyKits(t.Context(), f.v.rpc, f.v.root, "task", options, &f.output); err != nil {
		t.Fatal(err)
	}
	if f.starts != 1 || f.outcome != "succeeded" || len(f.started) != 1 {
		t.Fatalf("identical handles: starts=%d outcome=%q", f.starts, f.outcome)
	}
	if local := f.started[0].LocalActions; len(local) != 1 || local[0].Target != "CONVEYOR_KIT_SECRET_PW_A" {
		t.Fatalf("identical handles sent local actions %+v", local)
	}
}

// TestKitExerciseActionsRefuseDistinctTargets reads the other explicit local
// resolvers against component-verification-runner invariant 13: two distinct
// local targets for one declared network binding, or two distinct handles for
// one credential prerequisite, are admission refusals before any environment
// lookup, and identical records are one target. The container_use and database
// cases are in the bound-container table (kit_verify_containers_test.go).
func TestKitExerciseActionsRefuseDistinctTargets(t *testing.T) {
	t.Setenv("CONVEYOR_KIT_SECRET_KEY_A", "credential-a-fixture")
	t.Setenv("CONVEYOR_KIT_SECRET_KEY_B", "")
	network := verification.Exercise{Argv: []string{"true"}, Permissions: []verification.Permission{{Kind: "network", TargetBinding: "api"}}}
	credential := verification.Exercise{Argv: []string{"true"}, Prerequisites: []verification.Prerequisite{{ID: "key", Kind: "credential", EnvironmentBinding: "key"}}}
	api := func(target string) verification.VerificationPermission {
		return verification.VerificationPermission{Kind: "network", Binding: "api", Target: target}
	}
	key := func(target string) verification.VerificationPermission {
		return verification.VerificationPermission{Kind: "credential", Binding: "key", Target: target}
	}
	for _, tc := range []struct {
		name  string
		e     verification.Exercise
		local []verification.VerificationPermission
		want  string
	}{
		{"network distinct targets", network, []verification.VerificationPermission{api("https://a.test:443"), api("https://b.test:443")}, "network binding api has ambiguous local destinations"},
		{"network identical targets", network, []verification.VerificationPermission{api("https://a.test:443"), api("https://a.test:443")}, ""},
		{"credential distinct handles, one set", credential, []verification.VerificationPermission{key("CONVEYOR_KIT_SECRET_KEY_A"), key("CONVEYOR_KIT_SECRET_KEY_B")}, "ambiguous credential binding key"},
		{"credential identical handles", credential, []verification.VerificationPermission{key("CONVEYOR_KIT_SECRET_KEY_A"), key("CONVEYOR_KIT_SECRET_KEY_A")}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			actions, _, _, err := kitExerciseActions(tc.e, t.TempDir(), "repo", tc.local)
			if tc.want == "" {
				if err != nil || len(actions) != 1 {
					t.Fatalf("identical records: actions %+v err %v", actions, err)
				}
				return
			}
			var admission *kitAdmissionError
			if err == nil || !errors.As(err, &admission) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want admission refusal %q", err, tc.want)
			}
		})
	}
}

type kitStubMCPServer struct {
	server  *httptest.Server
	mu      sync.Mutex
	calls   []string
	handler func(tool string, args json.RawMessage, callIndex int) (int, any)
}

func newKitStubMCPServer(t *testing.T, handler func(tool string, args json.RawMessage, callIndex int) (int, any)) *kitStubMCPServer {
	t.Helper()
	s := &kitStubMCPServer{handler: handler}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Params struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.calls = append(s.calls, req.Params.Name)
		idx := len(s.calls)
		s.mu.Unlock()
		status, body := s.handler(req.Params.Name, req.Params.Arguments, idx)
		if status >= 400 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(fmt.Sprint(body)))
			return
		}
		payload, err := json.Marshal(body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"result": map[string]any{
				"content": []map[string]any{{"type": "text", "text": string(payload)}},
			},
		})
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *kitStubMCPServer) rpc(t *testing.T) kitRPC {
	t.Helper()
	return kitRPC{
		client:     &client{base: s.server.URL, workspace: "demo", token: "user-token"},
		order:      "order",
		session:    "session",
		claimToken: "claim-token",
		timeout:    5 * time.Second,
	}
}

func TestKitPreStartBootstrapAndPostBootstrapRetry(t *testing.T) {
	e := verification.Exercise{ID: "ordinary", Kind: "script", Argv: []string{"true"}, Cwd: ".", TimeoutSeconds: 5, RequiredAssertions: []verification.Assertion{}, Operations: []verification.Operation{}}
	root, _ := kitCLIRepo(t)
	if _, err := localKitGit(t.Context(), root, "remote", "add", "origin", "https://example.test/repo"); err != nil {
		t.Fatal(err)
	}
	head, err := localKitGit(t.Context(), root, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	order := core.WorkOrder{ID: "order", TaskID: "task", SessionID: "session", AttemptID: "claim", Stage: core.StageVerify, State: core.WorkOrderClaimed, HeadSHA: strings.TrimSpace(string(head)), LeaseExpiresAt: time.Now().Add(time.Minute), ExecutionDeadline: time.Now().Add(time.Minute)}
	task := core.Task{ID: "task", Repo: "repo"}
	subject := core.VerificationSubject{Kind: "ordinary", ObligationID: e.ID, ContractDigest: strings.Repeat("a", 64)}
	vc := store.VerificationContext{ID: "context", WorkspaceID: "demo", TaskID: "task", WorkOrderID: "order", WorkOrderAttemptID: "claim", Revisions: []core.VerificationRevision{{Repository: "repo", RemoteIdentity: "https://example.test/repo", SHA: order.HeadSHA}}, GoverningPins: []core.VerificationPin{}}
	snapshot := store.VerificationSnapshot{Contexts: []store.VerificationContext{vc}, Obligations: []store.VerificationObligation{{ID: e.ID, Digest: subject.ContractDigest, Contract: e}}}

	for _, failTool := range []string{"get_work_order", "prepare_verification", "renew_work_order"} {
		t.Run(failTool+"_recovers", func(t *testing.T) {
			var toolCalls atomic.Int32
			var snapMu sync.Mutex
			snap := snapshot
			stub := newKitStubMCPServer(t, func(tool string, args json.RawMessage, _ int) (int, any) {
				if tool == failTool && toolCalls.Add(1) <= 2 {
					return http.StatusServiceUnavailable, "transient 503"
				}
				switch tool {
				case "get_work_order":
					return http.StatusOK, map[string]any{"work_order": order, "task": task}
				case "prepare_verification", "get_verification_context":
					snapMu.Lock()
					defer snapMu.Unlock()
					return http.StatusOK, snap
				case "renew_work_order":
					return http.StatusOK, order
				case "start_verification_attempt":
					snapMu.Lock()
					snap.Attempts = []store.VerificationAttempt{{ID: "run-1", ContextID: "context", Subject: subject, State: "running"}}
					snapMu.Unlock()
					return http.StatusOK, store.VerificationReceipt{ID: "run-1", LaunchAuthorized: true}
				case "submit_verification_evidence":
					var req struct {
						Evidence []core.VerificationEvidence `json:"evidence"`
					}
					_ = json.Unmarshal(args, &req)
					snapMu.Lock()
					for _, item := range req.Evidence {
						snap.Evidence = append(snap.Evidence, store.VerificationEvidenceRecord{Envelope: item})
					}
					snapMu.Unlock()
					return http.StatusOK, map[string]any{"ok": true}
				case "report_verification_outcome":
					return http.StatusOK, map[string]any{"ok": true}
				default:
					return http.StatusOK, map[string]any{}
				}
			})
			cfgPath := filepath.Join(t.TempDir(), "conveyor.yaml")
			if err := os.WriteFile(cfgPath, []byte("{}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			covPath := filepath.Join(t.TempDir(), "coverage.json")
			cov := store.VerificationCoverage{ObligationIDs: []string{"ordinary"}, Justification: "ordinary checks remain required", Sources: []store.VerificationCoverageSource{{Source: store.VerificationCoverageReference{DocumentID: "fixture", Version: 1, SectionID: "REQ-1"}, Disposition: "covered", Explanation: "ordinary command", Subjects: []core.VerificationSubject{subject}}}}
			if err := os.WriteFile(covPath, core.JSONPayload(cov), 0600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			err := verifyKits(t.Context(), stub.rpc(t), root, "task", kitVerifyOptions{
				configPath:   cfgPath,
				configSource: "flag",
				coveragePath: covPath,
				attemptRoot:  filepath.Join(t.TempDir(), "attempts"),
			}, &out)
			if err != nil {
				t.Fatalf("expected recovery after 2 transient errors on %s, got %v\noutput:\n%s", failTool, err, out.String())
			}
			if strings.Contains(out.String(), "operator_action_required") {
				t.Fatalf("unexpected checkpoint guidance on transient recovery:\n%s", out.String())
			}
		})
	}
}

func TestKitPreStartExhaustedRetriesLocalRecoveryGuidance(t *testing.T) {
	root, _ := kitCLIRepo(t)
	if _, err := localKitGit(t.Context(), root, "remote", "add", "origin", "https://example.test/repo"); err != nil {
		t.Fatal(err)
	}
	head, err := localKitGit(t.Context(), root, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	order := core.WorkOrder{ID: "order", TaskID: "task", SessionID: "session", AttemptID: "claim", Stage: core.StageVerify, State: core.WorkOrderClaimed, HeadSHA: strings.TrimSpace(string(head)), LeaseExpiresAt: time.Now().Add(time.Minute), ExecutionDeadline: time.Now().Add(time.Minute)}
	task := core.Task{ID: "task", Repo: "repo"}

	for _, failTool := range []string{"get_work_order", "prepare_verification"} {
		t.Run(failTool+"_exhausted", func(t *testing.T) {
			var toolCalls atomic.Int32
			stub := newKitStubMCPServer(t, func(tool string, args json.RawMessage, _ int) (int, any) {
				if tool == failTool {
					toolCalls.Add(1)
					return http.StatusServiceUnavailable, "backend unavailable"
				}
				switch tool {
				case "get_work_order":
					return http.StatusOK, map[string]any{"work_order": order, "task": task}
				default:
					return http.StatusOK, map[string]any{}
				}
			})
			cfgPath := filepath.Join(t.TempDir(), "conveyor.yaml")
			if err := os.WriteFile(cfgPath, []byte("{}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			covPath := filepath.Join(t.TempDir(), "coverage.json")
			if err := os.WriteFile(covPath, []byte(`{"sources":[],"obligation_ids":["ordinary"],"justification":"test"}`), 0600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			err := verifyKits(t.Context(), stub.rpc(t), root, "task", kitVerifyOptions{
				configPath:   cfgPath,
				configSource: "flag",
				coveragePath: covPath,
				attemptRoot:  t.TempDir(),
			}, &out)
			var retryable *kitRetryableError
			if err == nil || !errors.As(err, &retryable) {
				t.Fatalf("expected *kitRetryableError, got %v", err)
			}
			if got := toolCalls.Load(); got != 1+kitPreStartRetryMax {
				t.Fatalf("calls = %d, want %d", got, 1+kitPreStartRetryMax)
			}
			text := out.String()
			for _, want := range []string{"Local recovery", "rerun conveyor kit verify", "Agent question", "verification_checkpoint_ungrounded"} {
				if !strings.Contains(text, want) {
					t.Fatalf("output missing %q:\n%s", want, text)
				}
			}
			if strings.Contains(text, "Record the operator checkpoint") {
				t.Fatalf("unexpected operator checkpoint guidance:\n%s", text)
			}
		})
	}
}

func TestKitStartAttemptUncertainReconciliation(t *testing.T) {
	e := verification.Exercise{ID: "ordinary", Kind: "script", Argv: []string{"false"}, Cwd: ".", TimeoutSeconds: 5, RequiredAssertions: []verification.Assertion{}, Operations: []verification.Operation{}}

	t.Run("reconciled_attempt_resumes_without_relaunch", func(t *testing.T) {
		var startCalls, launchChecks atomic.Int32
		var mu sync.Mutex
		var capturedStartKey string
		f := newKitExecutionFixture(t, e)
		stub := newKitStubMCPServer(t, func(tool string, args json.RawMessage, _ int) (int, any) {
			switch tool {
			case "renew_work_order":
				return http.StatusOK, f.order
			case "start_verification_attempt":
				startCalls.Add(1)
				var req workorder.VerificationStartRequest
				_ = json.Unmarshal(args, &req)
				mu.Lock()
				capturedStartKey = req.StartKey
				mu.Unlock()
				return http.StatusServiceUnavailable, "lost response"
			case "get_verification_context":
				snap := f.snapshot
				mu.Lock()
				key := capturedStartKey
				mu.Unlock()
				if key != "" {
					snap.Attempts = []store.VerificationAttempt{{
						ID:        "run-existing",
						ContextID: "context",
						Subject:   core.VerificationSubject{Kind: "ordinary", ObligationID: e.ID, ContractDigest: f.snapshot.Obligations[0].Digest},
						StartKey:  key,
						State:     "running",
					}}
				}
				return http.StatusOK, snap
			default:
				return http.StatusOK, map[string]any{}
			}
		})
		v := f.v.fork()
		v.rpc = stub.rpc(t)
		v.retryBackoff = time.Millisecond
		v.beforeStart = func(_ store.VerificationSubjectContract) { launchChecks.Add(1) }
		err := v.run(t.Context(), store.VerificationSubjectContract{
			Subject:  core.VerificationSubject{Kind: "ordinary", ObligationID: e.ID, ContractDigest: f.snapshot.Obligations[0].Digest},
			Contract: e,
		}, t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "already exists") || !strings.Contains(err.Error(), "--retry-key") {
			t.Fatalf("expected existing-attempt recovery error, got %v", err)
		}
		if startCalls.Load() != 1 || launchChecks.Load() != 1 {
			t.Fatalf("startCalls=%d launchChecks=%d, want 1, 1", startCalls.Load(), launchChecks.Load())
		}
	})

	t.Run("reconciliation_read_fails_stops_without_retry", func(t *testing.T) {
		var startCalls atomic.Int32
		f := newKitExecutionFixture(t, e)
		stub := newKitStubMCPServer(t, func(tool string, _ json.RawMessage, _ int) (int, any) {
			switch tool {
			case "renew_work_order":
				return http.StatusOK, f.order
			case "start_verification_attempt":
				startCalls.Add(1)
				return http.StatusServiceUnavailable, "lost response"
			case "get_verification_context":
				return http.StatusServiceUnavailable, "reconcile failed"
			default:
				return http.StatusOK, map[string]any{}
			}
		})
		v := f.v.fork()
		v.rpc = stub.rpc(t)
		v.retryBackoff = time.Millisecond
		err := v.run(t.Context(), store.VerificationSubjectContract{
			Subject:  core.VerificationSubject{Kind: "ordinary", ObligationID: e.ID, ContractDigest: f.snapshot.Obligations[0].Digest},
			Contract: e,
		}, t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "stopped without relaunch") {
			t.Fatalf("expected reconciliation-failed stop error, got %v", err)
		}
		if startCalls.Load() != 1 {
			t.Fatalf("startCalls=%d, want 1", startCalls.Load())
		}
	})

	t.Run("absent_on_reconcile_retries_same_startKey_and_honors_launch_authorized_false", func(t *testing.T) {
		var startCalls atomic.Int32
		var startKeys []string
		var mu sync.Mutex
		f := newKitExecutionFixture(t, e)
		stub := newKitStubMCPServer(t, func(tool string, args json.RawMessage, _ int) (int, any) {
			switch tool {
			case "renew_work_order":
				return http.StatusOK, f.order
			case "get_verification_context":
				return http.StatusOK, f.snapshot
			case "start_verification_attempt":
				var req workorder.VerificationStartRequest
				_ = json.Unmarshal(args, &req)
				mu.Lock()
				startKeys = append(startKeys, req.StartKey)
				mu.Unlock()
				if startCalls.Add(1) == 1 {
					return http.StatusServiceUnavailable, "lost response"
				}
				return http.StatusOK, store.VerificationReceipt{ID: "run-replay", LaunchAuthorized: false}
			default:
				return http.StatusOK, map[string]any{}
			}
		})
		v := f.v.fork()
		v.rpc = stub.rpc(t)
		v.retryBackoff = time.Millisecond
		err := v.run(t.Context(), store.VerificationSubjectContract{
			Subject:  core.VerificationSubject{Kind: "ordinary", ObligationID: e.ID, ContractDigest: f.snapshot.Obligations[0].Digest},
			Contract: e,
		}, t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "start replay cannot launch a child") {
			t.Fatalf("expected LaunchAuthorized=false refusal, got %v", err)
		}
		if startCalls.Load() != 2 || len(startKeys) != 2 || startKeys[0] != startKeys[1] {
			t.Fatalf("startCalls=%d startKeys=%v, want 2 identical keys", startCalls.Load(), startKeys)
		}
	})
}

func TestKitPostStartFailureNeverAutoRetried(t *testing.T) {
	e := verification.Exercise{ID: "ordinary", Kind: "script", Argv: []string{"true"}, Cwd: ".", TimeoutSeconds: 5, RequiredAssertions: []verification.Assertion{}, Operations: []verification.Operation{}}
	var startCalls, outcomeCalls atomic.Int32
	f := newKitExecutionFixture(t, e)
	stub := newKitStubMCPServer(t, func(tool string, _ json.RawMessage, _ int) (int, any) {
		switch tool {
		case "renew_work_order":
			return http.StatusOK, f.order
		case "get_verification_context":
			return http.StatusOK, f.snapshot
		case "start_verification_attempt":
			startCalls.Add(1)
			return http.StatusOK, store.VerificationReceipt{ID: "run-1", LaunchAuthorized: true}
		case "report_verification_outcome":
			outcomeCalls.Add(1)
			return http.StatusServiceUnavailable, "outcome 503"
		default:
			return http.StatusOK, map[string]any{}
		}
	})
	v := f.v.fork()
	v.rpc = stub.rpc(t)
	v.retryBackoff = time.Millisecond
	err := v.run(t.Context(), store.VerificationSubjectContract{
		Subject:  core.VerificationSubject{Kind: "ordinary", ObligationID: e.ID, ContractDigest: f.snapshot.Obligations[0].Digest},
		Contract: e,
	}, t.TempDir())
	if err == nil {
		t.Fatal("expected outcome error")
	}
	if startCalls.Load() != 1 {
		t.Fatalf("post-start failure must not relaunch attempt: startCalls=%d", startCalls.Load())
	}
}

func TestKitPreStartRetryFencingAndSchedulerEdges(t *testing.T) {
	t.Run("context_cancel_stops_retry", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var calls int
		err := kitRetryPreStart(ctx, "live_check", nil, 50*time.Millisecond, func() error {
			calls++
			cancel()
			return &workerHTTPError{StatusCode: 503, Status: "503 Service Unavailable"}
		})
		if err == nil || !transientWorkerError(err) || calls != 1 {
			t.Fatalf("expected immediate stop on cancel (calls=%d, err=%v)", calls, err)
		}
	})

	t.Run("expired_lease_stops_retry", func(t *testing.T) {
		v := &kitVerifier{
			order:        core.WorkOrder{LeaseExpiresAt: time.Now().Add(-time.Second), ExecutionDeadline: time.Now().Add(time.Minute)},
			retryBackoff: time.Millisecond,
		}
		var calls int
		err := kitRetryPreStart(t.Context(), "live_check", v.preStartGate, v.retryBackoff, func() error {
			calls++
			return &workerHTTPError{StatusCode: 503, Status: "503 Service Unavailable"}
		})
		if !errors.Is(err, errKitClaimLost) || calls != 1 {
			t.Fatalf("expected errKitClaimLost on first failure (calls=%d, err=%v)", calls, err)
		}
	})

	t.Run("sibling_markLost_stops_retry", func(t *testing.T) {
		v := &kitVerifier{
			order:        core.WorkOrder{LeaseExpiresAt: time.Now().Add(time.Minute), ExecutionDeadline: time.Now().Add(time.Minute)},
			retryBackoff: time.Millisecond,
		}
		var calls int
		err := kitRetryPreStart(t.Context(), "live_check", v.preStartGate, v.retryBackoff, func() error {
			calls++
			v.markLost()
			return &workerHTTPError{StatusCode: 503, Status: "503 Service Unavailable"}
		})
		if !errors.Is(err, errKitClaimLost) || calls != 1 {
			t.Fatalf("expected errKitClaimLost on markLost (calls=%d, err=%v)", calls, err)
		}
	})

	t.Run("sibling_sched_stop_prevents_start", func(t *testing.T) {
		sched := &kitScheduler{}
		v := &kitVerifier{
			order:        core.WorkOrder{LeaseExpiresAt: time.Now().Add(time.Minute), ExecutionDeadline: time.Now().Add(time.Minute)},
			retryBackoff: time.Millisecond,
			admit:        sched.admitStart,
		}
		var calls int
		err := kitRetryPreStart(t.Context(), "live_check", v.preStartGate, v.retryBackoff, func() error {
			calls++
			sched.stop()
			return &workerHTTPError{StatusCode: 503, Status: "503 Service Unavailable"}
		})
		if !errors.Is(err, errKitNotStarted) || calls != 1 {
			t.Fatalf("expected errKitNotStarted when sched stopped (calls=%d, err=%v)", calls, err)
		}
	})
}

func TestKitCheckpointAndLocalRecoveryGuidance(t *testing.T) {
	var checkpoint bytes.Buffer
	admission := kitAdmission("missing credential binding %q", "CONVEYOR_KIT_SECRET_API")
	err := kitCheckpointGuidanceWithConfig(&checkpoint, "order-1", "context-1", "/etc/conveyor/local.yaml", []string{"Verification blocked for kit: " + admission.Error()}, []error{admission})
	var gotAdmission *kitAdmissionError
	if err == nil || !errors.As(err, &gotAdmission) {
		t.Fatalf("expected admission error, got %v", err)
	}
	for _, want := range []string{"/etc/conveyor/local.yaml", "CONVEYOR_KIT_SECRET_API", "operator_action_required"} {
		if !strings.Contains(checkpoint.String(), want) {
			t.Fatalf("checkpoint guidance missing %q:\n%s", want, checkpoint.String())
		}
	}

	var local bytes.Buffer
	kitLocalRecoveryGuidance(&local, "order-1", "context-1", &kitAttemptExistsError{attemptID: "run-1", state: "running"})
	for _, want := range []string{"--retry-key", "Agent question", "release_work_order", "verification_checkpoint_ungrounded"} {
		if !strings.Contains(local.String(), want) {
			t.Fatalf("local recovery guidance missing %q:\n%s", want, local.String())
		}
	}
}

// TestKitRPCReadsStructuredRefusalCode: a typed verification refusal names
// its code in structured content, and the runner prefers it. A reply without
// structured content keeps the text fallback for the older "<code> at" text
// and the newer "<code>:" text. A structured code that is not a verification
// code, or a partial body, falls back to the text. Redaction is unchanged
// (feature-refusal-next-step change 1; component-verification-runner).
func TestKitRPCReadsStructuredRefusalCode(t *testing.T) {
	reply := func(result map[string]any) kitRPC {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": result})
		}))
		t.Cleanup(server.Close)
		return kitRPC{client: &client{base: server.URL, token: "factory-secret-fixture", workspace: "demo"}, order: "order", session: "session", claimToken: "claim-secret-fixture"}
	}
	newText := store.VerificationCodeEvidenceTooLarge + ": The batch is too large claim-secret-fixture Field: evidence. Conveyor did not accept this verification request. Next: You: Send a smaller batch."
	typed := map[string]any{"error": store.VerificationCodeEvidenceTooLarge, "message": "The batch is too large.", "unchanged": "Conveyor did not accept this verification request.",
		"next_step": map[string]any{"actor": "this_agent", "text": "Send a smaller batch."}, "code": store.VerificationCodeEvidenceTooLarge, "field": "evidence"}
	content := func(text string) []map[string]string { return []map[string]string{{"type": "text", "text": text}} }
	for _, tc := range []struct {
		name   string
		result map[string]any
		code   string
	}{
		{"structured", map[string]any{"isError": true, "content": content(newText), "structuredContent": typed}, store.VerificationCodeEvidenceTooLarge},
		{"new text only", map[string]any{"isError": true, "content": content(newText)}, store.VerificationCodeEvidenceTooLarge},
		{"old text", map[string]any{"isError": true, "content": content(store.VerificationCodeSubjectUnstarted + " at outcome: rule remedy")}, store.VerificationCodeSubjectUnstarted},
		{"foreign structured code", map[string]any{"isError": true, "content": content(store.VerificationCodeSubjectUnstarted + " at outcome: rule"), "structuredContent": map[string]any{"error": "work_order_already_claimed", "message": "M.", "unchanged": "U.", "next_step": nil}}, store.VerificationCodeSubjectUnstarted},
		{"partial structured", map[string]any{"isError": true, "content": content("not a code"), "structuredContent": map[string]any{"error": store.VerificationCodeEvidenceTooLarge}}, ""},
		{"plain text", map[string]any{"isError": true, "content": content("work order not found")}, ""},
	} {
		err := reply(tc.result).call(t.Context(), "submit_verification_evidence", map[string]any{}, nil)
		var refusal *kitRPCRefusal
		if !errors.As(err, &refusal) {
			t.Fatalf("%s: err=%v", tc.name, err)
		}
		if refusal.code != tc.code || strings.Contains(err.Error(), "claim-secret-fixture") || !strings.HasPrefix(err.Error(), "submit_verification_evidence refused: ") {
			t.Fatalf("%s: err=%v code=%q, want %q", tc.name, err, refusal.code, tc.code)
		}
	}
}
