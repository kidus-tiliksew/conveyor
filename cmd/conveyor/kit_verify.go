package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/gitx"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
	"github.com/spf13/cobra"
)

type kitVerifyOptions struct {
	inputsPath, retryKey                             string
	configPath, contextID, coveragePath, attemptRoot string
	// configSource records how configPath was selected; only operator-selected
	// sources may supply verification_toolchains records.
	configSource string
	withUI       bool
	rpcTimeout   time.Duration
	// parallel is the most subjects run at once; 0 and 1 both run them in
	// order, one at a time (component-verification-runner "Parallel mode").
	parallel int
}

func kitVerifyCmd() *cobra.Command {
	o := kitVerifyOptions{}
	c := &cobra.Command{Use: "verify <task-id>", Short: "Run exact-revision verification under the current claim", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if err := validateKitParallel(o.parallel, o.withUI); err != nil {
			return err
		}
		if err := validateKitRPCTimeout(o.rpcTimeout); err != nil {
			return err
		}
		root, err := os.Getwd()
		if err != nil {
			return err
		}
		selected, err := resolveLocalConfigPath(cmd, o.configPath)
		if err != nil {
			return err
		}
		o.configPath, o.configSource = selected.Path, selected.Source
		// Each child runs in its own process group, so an interrupt must
		// reach the runner's context for teardown to stop the children.
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return verifyKits(ctx, kitRPC{client: newClient(), order: os.Getenv("CONVEYOR_WORK_ORDER_ID"), session: os.Getenv("CONVEYOR_SESSION_ID"), claimToken: os.Getenv("CONVEYOR_CLIENT_TOKEN"), timeout: o.rpcTimeout}, root, args[0], o, cmd.OutOrStdout())
	}}
	c.Flags().StringVar(&o.inputsPath, "inputs", "", "JSON safe input maps keyed by kit:<id>:<exercise> or ordinary:<id>")
	c.Flags().StringVar(&o.retryKey, "retry-key", "", "explicit new attempt key after replay admission")
	c.Flags().BoolVar(&o.withUI, "ui", false, "launch the optional loopback kit UI")
	c.Flags().StringVar(&o.configPath, "config", defaultLocalConfigPath(), "local configuration file")
	c.Flags().StringVar(&o.contextID, "context-id", "", "prepared verification context (otherwise prepare the current claim)")
	c.Flags().StringVar(&o.coveragePath, "coverage", "", "JSON coverage mapping for registered ordinary obligations and selected kits")
	c.Flags().StringVar(&o.attemptRoot, "attempt-root", "", "private output directory outside the checkout (defaults to the task cache)")
	c.Flags().DurationVar(&o.rpcTimeout, "rpc-timeout", kitDefaultRPCTimeout, "transport ceiling for each control-plane call (1s to 10m)")
	c.Flags().IntVar(&o.parallel, "parallel", 1, "run up to N subjects at once; run_isolated exercises still run alone (1 to 8)")
	return c
}

type kitVerifier struct {
	retryKey                 string
	inputs                   map[string]map[string]json.RawMessage
	safeInputs               map[string]json.RawMessage
	withUI                   bool
	uiRoot                   string
	ui                       *verification.UI
	rpc                      kitRPC
	root                     string
	order                    core.WorkOrder
	task                     core.Task
	snapshot                 store.VerificationSnapshot
	config                   *config.Config
	configPath, configSource string
	configRefusal            string
	toolchain                *kitToolchain
	tools                    *kitToolResolution
	coverage                 store.VerificationCoverage
	output                   io.Writer
	redactor                 *redact.Redactor
	// onDrain, when set by a test, runs as the post-exit drain starts.
	onDrain      func()
	retryBackoff time.Duration
	// relayCheckout and relayLive, when set by a test, stand in for the
	// operation relay's checkout and liveness checks (kit_verify_execution.go).
	relayCheckout func(context.Context) error
	relayLive     func(context.Context) error
	// beforeStart, when set by a test, runs just before the start gate, and
	// beforeOutcome just before the last claim check ahead of an outcome.
	beforeStart   func(store.VerificationSubjectContract)
	beforeOutcome func()
	// invalidSiblings holds the invalid kits that the checkout has beside a
	// subject that may still run.
	invalidSiblings []verification.KitReceipt
	// shared is the verifier that owns the claim state. A fork made for one
	// subject routes every claim-state method to it; the owner's is nil.
	shared *kitVerifier
	// admit is the scheduler's start gate on a fork; nil admits every start.
	admit func() bool
	// cancelRun, on the owner and guarded by mu, cancels every running
	// subject with errKitClaimLost the moment a claim loss is recorded.
	cancelRun context.CancelCauseFunc
	// mu guards order bounds and lost; liveMu serializes live checks so a
	// slow control-plane call never holds mu (component-verification-runner).
	mu     sync.Mutex
	liveMu sync.Mutex
	lost   bool
	// now is the verifier's clock; a test replaces it to advance the polling
	// schedule without waiting.
	now             func() time.Time
	observationWait func(context.Context) error
	// lastRenew and renewInterval schedule the claim renewal, and
	// nextContext, contextInterval, contextDigest and lastContext schedule the
	// verification-context read (component-verification-runner invariant 22).
	lastRenew       time.Time
	renewInterval   time.Duration
	nextContext     time.Time
	contextInterval time.Duration
	contextDigest   [sha256.Size]byte
	lastContext     store.VerificationSnapshot
	hasContext      bool
}

func verifyKits(ctx context.Context, rpc kitRPC, root, taskID string, o kitVerifyOptions, output io.Writer) error {
	if rpc.order == "" || rpc.session == "" || rpc.claimToken == "" || rpc.client.workspace == "" {
		return fmt.Errorf("kit verify requires the exact launcher work order, session, claim token and workspace")
	}
	// Parallel attempts share the output; each runner line is one Write.
	output = &kitLockedWriter{w: output}
	v := &kitVerifier{retryKey: o.retryKey, inputs: map[string]map[string]json.RawMessage{}, withUI: o.withUI, rpc: rpc, root: root, output: output, redactor: kitBaseRedactor(rpc)}
	var contract struct {
		Order core.WorkOrder `json:"work_order"`
		Task  core.Task      `json:"task"`
	}
	if err := kitRetryPreStart(ctx, "get_work_order", nil, v.preStartBackoff(), func() error {
		return rpc.call(ctx, "get_work_order", nil, &contract)
	}); err != nil {
		kitLocalRecoveryGuidance(output, "", "", err)
		return err
	}
	v.order, v.task = contract.Order, contract.Task
	if o.retryKey != "" && !verification.VerificationBindingName(o.retryKey) {
		return fmt.Errorf("invalid retry key")
	}
	if o.inputsPath != "" {
		data, e := os.ReadFile(o.inputsPath)
		if e != nil {
			return e
		}
		if len(data) > 1<<20 {
			return fmt.Errorf("input file exceeds limit")
		}
		if e = core.DecodeVerificationRequest(data, &v.inputs); e != nil {
			return e
		}
	}

	if v.task.ID != taskID || v.order.ID != rpc.order || v.order.SessionID != rpc.session || v.order.Stage != core.StageVerify || v.order.State != core.WorkOrderClaimed {
		return fmt.Errorf("kit verify requires the live verify claim for this task")
	}
	if err := v.checkCheckout(ctx); err != nil {
		kitLocalRecoveryGuidance(output, v.order.ID, o.contextID, err)
		return err
	}
	cfg, err := loadLocalConfig(o.configPath)
	if err != nil {
		return err
	}
	v.config, v.configPath, v.configSource = cfg, o.configPath, o.configSource
	if o.contextID == "" {
		err = kitRetryPreStart(ctx, "prepare_verification", v.cachedLive, v.preStartBackoff(), func() error {
			return rpc.call(ctx, "prepare_verification", workorder.VerificationPrepareRequest{RequestKey: "kit-" + v.order.AttemptID}, &v.snapshot)
		})
	} else {
		err = kitRetryPreStart(ctx, "get_verification_context", v.cachedLive, v.preStartBackoff(), func() error {
			return rpc.call(ctx, "get_verification_context", workorder.VerificationContextRequest{ContextID: o.contextID}, &v.snapshot)
		})
	}
	if err != nil {
		kitLocalRecoveryGuidance(output, v.order.ID, o.contextID, err)
		return err
	}
	if len(v.snapshot.Contexts) != 1 {
		return fmt.Errorf("missing verification context")
	}
	vc := v.snapshot.Contexts[0]
	if vc.WorkOrderID != v.order.ID || vc.WorkOrderAttemptID != v.order.AttemptID || vc.SealedAt != nil {
		return fmt.Errorf("verification context is stale or sealed")
	}
	// The command supports only checkouts actually present on this machine.
	if len(vc.Revisions) != 1 || vc.Revisions[0].Repository != v.task.Repo || vc.Revisions[0].SHA != v.order.HeadSHA {
		return fmt.Errorf("verification scope requires its exact repository checkouts")
	}
	if o.coveragePath == "" {
		_ = json.NewEncoder(output).Encode(v.snapshot)
		return fmt.Errorf("context %s prepared; supply --coverage after registering ordinary obligations", vc.ID)
	}
	data, err := os.ReadFile(o.coveragePath)
	if err != nil {
		return err
	}
	if err = core.DecodeVerificationRequest(data, &v.coverage); err != nil {
		return err
	}
	if err = store.ValidateVerificationCoverage(v.coverage, v.snapshot); err != nil {
		return err
	}
	if o.attemptRoot == "" {
		base := os.Getenv("XDG_CACHE_HOME")
		if base == "" {
			home, e := os.UserHomeDir()
			if e != nil {
				return e
			}
			base = filepath.Join(home, ".cache")
		}
		o.attemptRoot = filepath.Join(base, "conveyor", taskID, "verification", vc.ID)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	v.root = root
	attemptRoot, err := filepath.Abs(o.attemptRoot)
	if err != nil {
		return err
	}
	attemptRoot, err = verification.ResolvePermissionPath(string(filepath.Separator), strings.TrimPrefix(attemptRoot, string(filepath.Separator)))
	if err != nil {
		return err
	}
	roots := []string{root}
	if common, e := localKitGit(ctx, root, "rev-parse", "--path-format=absolute", "--git-common-dir"); e == nil {
		roots = append(roots, filepath.Dir(strings.TrimSpace(string(common))))
	}
	for _, checkout := range roots {
		rel, e := filepath.Rel(checkout, attemptRoot)
		if e != nil || rel == "." || !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("attempt directory must be outside all checkout inputs")
		}
	}
	v.configRefusal = kitConfigSourceRefusal(v.configPath, o.configSource, roots)
	if err = os.MkdirAll(attemptRoot, 0700); err != nil {
		return err
	}
	if info, e := os.Stat(attemptRoot); e != nil || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("attempt directory must be private")
	}
	var subjects []store.VerificationSubjectContract
	invalidKits, listed := false, map[string]bool{}
	for _, s := range v.snapshot.Selections {
		mixed, err := kitSelectionAdmission(s, v.task.Repo)
		if err != nil {
			return err
		}
		invalidKits = invalidKits || mixed
		for _, k := range s.Receipt.Kits {
			listed[k.KitID] = listed[k.KitID] || k.Eligibility == "invalid"
		}
		subjects = append(subjects, s.Subjects...)
	}
	for _, ob := range v.snapshot.Obligations {
		for _, id := range v.coverage.ObligationIDs {
			if ob.ID == id {
				subjects = append(subjects, store.VerificationSubjectContract{Subject: core.VerificationSubject{Kind: "ordinary", ObligationID: ob.ID, ContractDigest: ob.Digest}, Contract: ob.Contract})
			}
		}
	}
	refused, causes, err := v.runSubjects(ctx, o.parallel, subjects, attemptRoot)
	if err != nil {
		kitLocalRecoveryGuidance(output, v.order.ID, vc.ID, err)
		return err
	}
	if len(refused) > 0 {
		return kitCheckpointGuidanceWithConfig(output, v.order.ID, vc.ID, v.configPath, refused, causes)
	}
	for _, k := range v.invalidSiblings {
		if listed[k.KitID] {
			continue
		}
		// The server receipt does not list this kit as invalid, so the error
		// below would not lead to it.
		for _, reason := range k.Reasons {
			text, _ := v.redactor.Redact(fmt.Sprintf("kit %s: %s: %s", k.KitID, reason.Path, reason.Message))
			_, _ = fmt.Fprintf(output, "Invalid kit in this checkout: %s\n", text)
		}
	}
	if invalidKits || len(v.invalidSiblings) > 0 {
		return errKitInvalidSiblings
	}
	_, err = fmt.Fprintf(output, "Verification exercises recorded for context %s. Submit coverage and the verification result through submit_verification.\n", vc.ID)
	return err
}

// errKitInvalidSiblings ends a run whose valid kits all recorded their outcomes
// while another kit of the manifest is invalid. The command fails, so no reader
// takes the recorded outcomes for a verification that can succeed. The text is
// printed to a person as it stands.
var errKitInvalidSiblings = errors.New("Valid kits ran, but verification cannot succeed. Fix the invalid kits listed in the receipt.")

// kitEntryDetailPath is the path that preparation gives a copied diagnostic of
// one manifest entry, after the repository prefix.
var kitEntryDetailPath = regexp.MustCompile(`^manifest\.kits\[(\d+)\](?:\.|$)`)

// kitSelectionAdmission refuses a frozen selection unless the runner can explain
// every problem in its receipt as a fault of one kit entry. Then mixed is true
// and the frozen valid kits may run. A receipt from an older server, or one
// with any other diagnostic, is refused before anything starts.
func kitSelectionAdmission(s store.VerificationSelection, repository string) (mixed bool, err error) {
	r := s.Receipt
	if !r.Invalid() {
		return false, nil
	}
	refused := errors.New("manifest discovery is invalid or unavailable")
	if r.Fallback != nil && r.Fallback.State == verification.FallbackInvalid || !r.OnlyInvalidEntries() || !kitEntryDiagnosticsOnly(r, repository) {
		return false, refused
	}
	frozen := false
	for _, subject := range s.Subjects {
		if subject.Subject.Kind != "kit" {
			continue
		}
		copies, eligible := 0, false
		for _, k := range r.Kits {
			if k.KitID == subject.Subject.KitID {
				copies++
				eligible = k.Eligibility == "eligible" && k.Digest != "" && k.Digest == subject.Subject.ContentDigest
			}
		}
		if copies != 1 || !eligible {
			return false, refused
		}
		frozen = true
	}
	if !frozen {
		return false, refused
	}
	return true, nil
}

// kitEntryDiagnosticsOnly reports whether the receipt has no diagnostic, or the
// one summary for faults inside single kits with the details of those kits. A
// kit whose digest alone is refused leaves no diagnostic.
func kitEntryDiagnosticsOnly(r verification.SelectionReceipt, repository string) bool {
	if len(r.Diagnostics) == 0 {
		return true
	}
	summaries, details, notices := 0, 0, 0
	for _, d := range r.Diagnostics {
		if d.Path == "kit_entries."+repository && d.Message == "malformed" {
			summaries++
			continue
		}
		rest, ok := strings.CutPrefix(d.Path, "discovery."+repository+".")
		if !ok {
			return false
		}
		if rest == "truncated" {
			notices++
			continue
		}
		match := kitEntryDetailPath.FindStringSubmatch(rest)
		if match == nil {
			return false
		}
		if i, err := strconv.Atoi(match[1]); err != nil || i >= len(r.Kits) || r.Kits[i].Eligibility != "invalid" {
			return false
		}
		details++
	}
	return summaries == 1 && details > 0 && notices <= 1
}

// kitAdmissionError marks a subject the runner refused before any attempt
// started because an operator must act: a missing local binding, credential
// handle or value, or host prerequisite. Claim loss and invalid
// contract declarations are never admission refusals.
type kitAdmissionError struct{ err error }

func (e *kitAdmissionError) Error() string { return e.err.Error() }
func (e *kitAdmissionError) Unwrap() error { return e.err }

func kitAdmission(format string, args ...any) error {
	return &kitAdmissionError{fmt.Errorf(format, args...)}
}

// kitCheckpointGuidance prints the exact operator-checkpoint submission for
// subjects that never started (component-verification-service).
func kitCheckpointGuidance(output io.Writer, orderID, contextID string, refused []string, causes []error) error {
	return kitCheckpointGuidanceWithConfig(output, orderID, contextID, "", refused, causes)
}

func kitCheckpointGuidanceWithConfig(output io.Writer, orderID, contextID, configPath string, refused []string, causes []error) error {
	_, _ = fmt.Fprintf(output, "Subjects not admitted before start (no attempt ran; their evidence is missing):\n")
	for _, message := range refused {
		_, _ = fmt.Fprintf(output, "  - %s\n", message)
	}
	configNote := ""
	if configPath != "" {
		configNote = fmt.Sprintf(" (%s)", configPath)
	}
	_, _ = fmt.Fprintf(output, "Record the operator checkpoint: call submit_verification with context_id %q, the registered coverage, outcome \"operator_action_required\", feedback stating the reason above and required_action stating the operator act. The act is: correct the missing local binding, credential, prerequisite or untrusted kit_permissions source in operator-selected configuration outside the checkout%s on the verifier host, then recover verify order %s with conveyor order recover. Do not submit blocked or waiting as the stage outcome; those are report_verification_outcome states.\n", contextID, configNote, orderID)
	// The causes stay inspectable, so a toolchain preflight refusal keeps its
	// typed diagnostic and remedy.
	return errors.Join(append([]error{fmt.Errorf("verification blocked: %d subject(s) not admitted before start", len(refused))}, causes...)...)
}

type kitAttemptExistsError struct {
	attemptID string
	state     string
}

func (e *kitAttemptExistsError) Error() string {
	return fmt.Sprintf("attempt %s already exists (%s); retained evidence retried without relaunch; reconcile or supply an authorized --retry-key", e.attemptID, e.state)
}

// kitLocalRecoveryGuidance prints local recovery instructions for non-admission
// runner failures so workers do not manufacture synthetic checkpoints or questions.
func kitLocalRecoveryGuidance(output io.Writer, orderID, contextID string, err error) {
	if err == nil {
		return
	}
	recovery := "Resolve the named local or transport condition and rerun conveyor kit verify"
	var existing *kitAttemptExistsError
	if errors.Is(err, errKitClaimLost) {
		recovery = "Claim lost or expired; stop without rerunning on this claim and wait for order recovery"
	} else if errors.As(err, &existing) {
		recovery = "Reconcile the recorded attempt or supply an authorized --retry-key, then rerun conveyor kit verify"
	}
	_, _ = fmt.Fprintf(output, "Verification runner failed before completing (non-admission runner error: %v).\n", err)
	if contextID != "" || orderID != "" {
		_, _ = fmt.Fprintf(output, "Local recovery (order %s, context %s): %s. Do not manufacture an \"Agent question\" via release_work_order. Do not submit outcome \"operator_action_required\": it is reserved for grounded checkpoints (unstarted subjects, blocked/waiting/timed_out/cancelled attempts, unresolved operations, or unavailable discovery) and will otherwise fail with verification_checkpoint_ungrounded.\n", orderID, contextID, recovery)
		return
	}
	_, _ = fmt.Fprintf(output, "Local recovery: %s. Do not manufacture an \"Agent question\" via release_work_order. Do not submit outcome \"operator_action_required\": it is reserved for grounded checkpoints (unstarted subjects, blocked/waiting/timed_out/cancelled attempts, unresolved operations, or unavailable discovery) and will otherwise fail with verification_checkpoint_ungrounded.\n", recovery)
}

const (
	// kitPreStartRetryMax bounds in-process retries for transient pre-start
	// runner and transport failures (max 3 attempts total).
	kitPreStartRetryMax     = 2
	kitPreStartRetryBackoff = 50 * time.Millisecond
)

// kitRetryableError marks a pre-start runner or transport failure whose bounded
// in-process retries exhausted without creating an attempt. It is never an
// admission refusal and never triggers operator_action_required.
type kitRetryableError struct {
	op       string
	attempts int
	err      error
}

func (e *kitRetryableError) Error() string {
	return fmt.Sprintf("pre-start %s failed after %d attempts (local retryable runner error; rerun conveyor kit verify): %v", e.op, e.attempts, e.err)
}

func (e *kitRetryableError) Unwrap() error { return e.err }

func (v *kitVerifier) preStartBackoff() time.Duration {
	if v != nil && v.retryBackoff > 0 {
		return v.retryBackoff
	}
	return kitPreStartRetryBackoff
}

func (v *kitVerifier) preStartGate() error {
	if err := v.cachedLive(); err != nil {
		return err
	}
	if v.admit != nil && !v.admit() {
		return errKitNotStarted
	}
	return nil
}

func kitSleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func kitRetryPreStart(ctx context.Context, label string, canRetry func() error, backoff time.Duration, fn func() error) error {
	if backoff <= 0 {
		backoff = kitPreStartRetryBackoff
	}
	for attempt := 0; ; attempt++ {
		err := fn()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return err
		}
		if !transientWorkerError(err) {
			return err
		}
		if attempt >= kitPreStartRetryMax {
			return &kitRetryableError{op: label, attempts: attempt + 1, err: err}
		}
		if canRetry != nil {
			if gateErr := canRetry(); gateErr != nil {
				return gateErr
			}
		}
		if sleepErr := kitSleepContext(ctx, backoff*time.Duration(attempt+1)); sleepErr != nil {
			return sleepErr
		}
		if canRetry != nil {
			if gateErr := canRetry(); gateErr != nil {
				return gateErr
			}
		}
	}
}

// errKitClaimLost is the cause that cancels every running subject once the
// claim is lost or expired; errKitNotStarted marks a subject the start gate
// refused after another subject failed.
var (
	errKitClaimLost  = errors.New("verification claim lost or expired")
	errKitNotStarted = errors.New("not started after an earlier failure")
)

// kitLockedWriter serializes writes, so lines from concurrent attempts never
// interleave inside a line.
type kitLockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *kitLockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func kitBaseRedactor(rpc kitRPC) *redact.Redactor {
	return redact.New(append(kitParentSecrets(), rpc.client.token, rpc.claimToken))
}

// fork returns a verifier for one subject. It shares the setup fields and
// routes claim state to the owner, so subjects never share per-attempt state:
// inputs, redactor, UI, or toolchain. The order is copied under mu because
// renew writes its lease; a fork reads only the order's fixed fields.
func (v *kitVerifier) fork() *kitVerifier {
	v.mu.Lock()
	order := v.order
	v.mu.Unlock()
	return &kitVerifier{retryKey: v.retryKey, retryBackoff: v.retryBackoff, inputs: v.inputs, withUI: v.withUI, rpc: v.rpc, root: v.root, order: order, task: v.task, snapshot: v.snapshot,
		config: v.config, configPath: v.configPath, configSource: v.configSource, configRefusal: v.configRefusal, coverage: v.coverage, output: v.output,
		redactor: kitBaseRedactor(v.rpc), onDrain: v.onDrain, relayCheckout: v.relayCheckout, relayLive: v.relayLive, observationWait: v.observationWait,
		beforeStart: v.beforeStart, beforeOutcome: v.beforeOutcome, shared: v}
}

// isLost reports whether the owner recorded a claim loss.
func (v *kitVerifier) isLost() bool {
	if v.shared != nil {
		return v.shared.isLost()
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.lost
}

// kitScheduler hands out subjects and holds the stop that the first failure
// publishes. The start gate reads the stop under the same mutex, so a start
// either passed the gate before the stop or is refused after it.
type kitScheduler struct {
	mu      sync.Mutex
	queue   []int
	stopped bool
}

func (s *kitScheduler) next() (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || len(s.queue) == 0 {
		return 0, false
	}
	i := s.queue[0]
	s.queue = s.queue[1:]
	return i, true
}

func (s *kitScheduler) stop() {
	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()
}

func (s *kitScheduler) admitStart() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.stopped
}

// kitSubjectResult is one subject's result; failure marks an error that ends
// the command rather than an admission refusal kept for the checkpoint.
type kitSubjectResult struct {
	message string
	err     error
	failure bool
	// invalidSiblings carries the fork's list back to the owner.
	invalidSiblings []verification.KitReceipt
}

// runSubjects runs every subject on its own fork and returns, in subject
// order, the admission refusals with their causes, or the failure of the
// lowest-indexed failing subject joined with any later ones. With parallel at
// most 1 the subjects run in order, one at a time, and the first failure
// returns at once. Above 1, at most parallel subjects whose run_isolated is
// false run at once, then each isolated subject runs alone. A failure stops
// new starts and skips the isolated phase; attempts already past the start
// gate run to their own outcomes (component-verification-runner "Parallel
// mode", invariant 32).
func (v *kitVerifier) runSubjects(ctx context.Context, parallel int, subjects []store.VerificationSubjectContract, attemptRoot string) ([]string, []error, error) {
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	v.mu.Lock()
	v.cancelRun = cancel
	v.mu.Unlock()
	defer func() {
		v.mu.Lock()
		v.cancelRun = nil
		v.mu.Unlock()
	}()
	results := make([]kitSubjectResult, len(subjects))
	sched := &kitScheduler{}
	printNotStarted := func(i int) {
		_, _ = fmt.Fprintf(v.output, "%s: %v\n", subjects[i].Contract.ID, errKitNotStarted)
	}
	handle := func(i int, admit func() bool) kitSubjectResult {
		f := v.fork()
		f.admit = admit
		subject := subjects[i]
		err := f.run(runCtx, subject, attemptRoot)
		if err == nil {
			return kitSubjectResult{invalidSiblings: f.invalidSiblings}
		}
		if errors.Is(err, errKitNotStarted) {
			printNotStarted(i)
			return kitSubjectResult{err: err}
		}
		lost := v.isLost()
		var admission *kitAdmissionError
		failure := lost || !errors.As(err, &admission)
		if failure {
			// Publish the stop before the progress call, so no sibling
			// passes the start gate while the report is in flight.
			sched.stop()
		}
		message, _ := f.redactor.Redact("Verification blocked for " + subject.Contract.ID + ": " + err.Error())
		if !lost {
			_ = v.rpc.call(runCtx, "report_progress", map[string]string{"message": message}, nil)
		}
		return kitSubjectResult{message: message, err: err, failure: failure}
	}
	if parallel <= 1 {
		for i := range subjects {
			if results[i] = handle(i, nil); results[i].failure {
				return nil, nil, results[i].err
			}
		}
	} else {
		var isolated []int
		for i, s := range subjects {
			if s.Contract.RunIsolated {
				isolated = append(isolated, i)
			} else {
				sched.queue = append(sched.queue, i)
			}
		}
		var wg sync.WaitGroup
		for range min(parallel, len(sched.queue)) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for runCtx.Err() == nil {
					i, ok := sched.next()
					if !ok {
						return
					}
					results[i] = handle(i, sched.admitStart)
				}
			}()
		}
		wg.Wait()
		// After the workers join, only untouched subjects remain in the queue.
		for _, i := range sched.queue {
			if runCtx.Err() != nil {
				break
			}
			printNotStarted(i)
		}
		for _, i := range isolated {
			if runCtx.Err() != nil {
				break
			}
			if !sched.admitStart() {
				printNotStarted(i)
				continue
			}
			results[i] = handle(i, sched.admitStart)
		}
	}
	var refused []string
	var causes, failures []error
	for _, r := range results {
		if len(v.invalidSiblings) == 0 {
			// Every subject reads the same checkout, so one list is enough.
			v.invalidSiblings = r.invalidSiblings
		}
		switch {
		case r.failure:
			failures = append(failures, r.err)
		case r.err != nil && !errors.Is(r.err, errKitNotStarted):
			// component-verification-runner: admission refused before start
			// creates no attempt; keep the subject for the grounded
			// checkpoint and continue the others.
			refused = append(refused, r.message)
			causes = append(causes, r.err)
		}
	}
	if len(failures) == 0 && runCtx.Err() != nil {
		failures = append(failures, context.Cause(runCtx))
	}
	switch len(failures) {
	case 0:
		return refused, causes, nil
	case 1:
		return nil, nil, failures[0]
	default:
		return nil, nil, errors.Join(failures...)
	}
}

func (v *kitVerifier) checkCheckout(ctx context.Context) error {
	for _, args := range [][]string{{"symbolic-ref", "--quiet", "HEAD"}, {"rev-parse", "HEAD"}, {"status", "--porcelain=v1", "--untracked-files=all"}} {
		data, err := localKitGit(ctx, v.root, args...)
		if err != nil {
			return fmt.Errorf("verification checkout must remain attached and readable: %w", err)
		}
		if args[0] == "rev-parse" && strings.TrimSpace(string(data)) != v.order.HeadSHA {
			return fmt.Errorf("verification HEAD differs from submitted SHA")
		}
		if args[0] == "status" && len(data) > 0 {
			return fmt.Errorf("verification checkout is dirty")
		}
	}
	remote, err := localKitGit(ctx, v.root, "remote", "get-url", "origin")
	if err != nil {
		return err
	}
	if len(v.snapshot.Contexts) > 0 && len(v.snapshot.Contexts[0].Revisions) > 0 {
		return kitSameRepository(string(remote), v.snapshot.Contexts[0].Revisions[0].RemoteIdentity)
	}
	return nil
}

// kitSameRepository compares the checkout's origin with the repository address
// of the verification context by identity, so another spelling of the same
// address is the same repository. An address can carry a user name, a password
// or a token, and the parse error repeats the whole address. The error here
// therefore names only which address could not be read.
func kitSameRepository(origin, expected string) error {
	observedIdentity, err := gitx.NormalizeRepositoryIdentity(origin)
	if err != nil {
		return errors.New("the checkout's origin address is not a repository address that Conveyor can read")
	}
	expectedIdentity, err := gitx.NormalizeRepositoryIdentity(expected)
	if err != nil {
		return errors.New("the verification context's repository address is not one that Conveyor can read")
	}
	if observedIdentity != expectedIdentity {
		return fmt.Errorf("verification repository identity differs from context: the checkout's origin is %s, the context names %s", kitShownRepository(observedIdentity), kitShownRepository(expectedIdentity))
	}
	return nil
}

// kitPlainRepository matches a normalized identity that has only a host with an
// optional port, or the file prefix, and plain path segments.
var kitPlainRepository = regexp.MustCompile(`^(?:file:|[a-z0-9.-]+(?::[0-9]+)?)(?:/[A-Za-z0-9._~ -]+)+$`)

// kitShownRepository returns the identity as a message may show it. A malformed
// address can normalize with its credential inside the path, so only a plain
// identity is shown.
func kitShownRepository(identity string) string {
	if !kitPlainRepository.MatchString(identity) {
		return "an address that is not shown because it may hold a credential"
	}
	return identity
}

// kitContextPollStart and kitContextPollMax bound how often the verifier reads
// the verification context while nothing changes: a start interval that doubles
// up to the maximum, and a change that resets it to the start
// (component-verification-runner invariant 22).
const (
	kitContextPollStart = 5 * time.Second
	kitContextPollMax   = 15 * time.Second
	// kitRenewShare is the share of the granted lease after which the claim is
	// renewed. A failed renewal keeps the schedule unchanged, so the next check
	// retries it instead of waiting another share.
	kitRenewShare = 3
	// kitRenewIntervalFloor and kitRenewIntervalCeiling bound the derived
	// renewal interval so a capped lease near the execution deadline cannot
	// collapse it.
	kitRenewIntervalFloor   = 100 * time.Millisecond
	kitRenewIntervalCeiling = 5 * time.Minute
)

// kitLiveMode selects what one serialized liveness check asks the server.
type kitLiveMode int

const (
	// kitLivePeriodic renews once the lease share elapsed and reads the
	// context on its own backoff (component-verification-runner invariant 22).
	kitLivePeriodic kitLiveMode = iota
	// kitLiveContext always reads the context and renews only when the lease
	// share elapsed. Relay and spool barriers use it after the run's own
	// writes.
	kitLiveContext
	// kitLiveForced always renews the claim and then always reads the context.
	// Only the two fixed points use it: before start_verification_attempt and
	// before report_verification_outcome (component-verification-runner
	// invariants 17 and 26).
	kitLiveForced
)

// live is the periodic liveness check. It renews the claim at most once per
// lease share and re-reads the verification context on its own backoff, so a
// long-running observation no longer asks the server once per second
// (component-verification-runner invariant 22).
func (v *kitVerifier) live(ctx context.Context) error {
	return v.checkLive(ctx, kitLivePeriodic)
}

// liveFresh is live at a point where the run needs the current server state
// after its own writes. It always reads the verification context and renews
// the claim only when the lease share elapsed. It is not a fixed point:
// before a run starts and before an outcome is reported, use liveForced.
func (v *kitVerifier) liveFresh(ctx context.Context) error {
	return v.checkLive(ctx, kitLiveContext)
}

// liveForced is the fixed-point check. It renews the claim unconditionally,
// however recent the last renewal is, and then rereads the context. A refusal stops the start or the outcome report. The renewal
// also restarts the periodic schedule of invariant 22 from its own time
// (component-verification-runner invariants 17, 22, and 26).
func (v *kitVerifier) liveForced(ctx context.Context) error {
	return v.checkLive(ctx, kitLiveForced)
}

func (v *kitVerifier) checkLive(ctx context.Context, mode kitLiveMode) error {
	if v.shared != nil {
		return v.shared.checkLive(ctx, mode)
	}
	v.liveMu.Lock()
	defer v.liveMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := v.cachedLive(); err != nil {
		return err
	}
	now := v.clock()
	if mode == kitLiveForced || v.renewDue(now) {
		renewCtx, cancel := context.WithDeadline(ctx, v.claimDeadline())
		err := v.renew(renewCtx, now)
		cancel()
		if err != nil {
			return err
		}
	}
	if mode == kitLivePeriodic && now.Before(v.contextDue()) {
		return nil
	}
	// The reread is bounded by the claim as it stands now, so a renewal that
	// just extended the lease gives the reread the renewed lease, not the
	// remainder of the one it replaced.
	readCtx, cancel := context.WithDeadline(ctx, v.claimDeadline())
	defer cancel()
	return v.readContext(readCtx, now)
}

// clock is the verifier's time source; a test replaces it to advance the
// polling schedule without waiting.
func (v *kitVerifier) clock() time.Time {
	if v.shared != nil {
		return v.shared.clock()
	}
	if v.now != nil {
		return v.now()
	}
	return time.Now()
}

// renewDue reports whether a share of the granted lease elapsed since the last
// successful renewal. The first check always renews, which also learns the
// lease length.
func (v *kitVerifier) renewDue(now time.Time) bool {
	if v.shared != nil {
		return v.shared.renewDue(now)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.lastRenew.IsZero() || v.renewInterval <= 0 {
		return true
	}
	return !now.Before(v.lastRenew.Add(v.renewInterval))
}

// contextDue is the earliest time the next verification-context read is due.
func (v *kitVerifier) contextDue() time.Time {
	if v.shared != nil {
		return v.shared.contextDue()
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.nextContext
}

func (v *kitVerifier) renew(ctx context.Context, now time.Time) error {
	if v.shared != nil {
		return v.shared.renew(ctx, now)
	}
	var order core.WorkOrder
	if err := v.rpc.call(ctx, "renew_work_order", nil, &order); err != nil {
		if ctx.Err() == nil && !transientWorkerError(err) {
			v.markLost()
		}
		return err
	}
	if order.State != core.WorkOrderClaimed || order.SessionID != v.rpc.session || order.AttemptID != v.order.AttemptID || !order.LeaseExpiresAt.After(now) {
		v.markLost()
		return fmt.Errorf("verification claim changed")
	}
	v.mu.Lock()
	v.order.LeaseExpiresAt = order.LeaseExpiresAt
	v.lastRenew = now
	if v.renewInterval <= 0 {
		v.renewInterval = leaseRenewInterval(order.LeaseExpiresAt.Sub(now))
	}
	v.mu.Unlock()
	return nil
}

// leaseRenewInterval is a share of the granted lease, bounded so a lease capped
// at the execution deadline still leaves room for one renewal before it ends.
func leaseRenewInterval(lease time.Duration) time.Duration {
	interval := lease / kitRenewShare
	if interval < kitRenewIntervalFloor {
		return kitRenewIntervalFloor
	}
	if interval > kitRenewIntervalCeiling {
		return kitRenewIntervalCeiling
	}
	return interval
}

func (v *kitVerifier) readContext(ctx context.Context, now time.Time) error {
	if v.shared != nil {
		return v.shared.readContext(ctx, now)
	}
	var snapshot store.VerificationSnapshot
	if err := v.rpc.call(ctx, "get_verification_context", workorder.VerificationContextRequest{ContextID: v.snapshot.Contexts[0].ID}, &snapshot); err != nil {
		if ctx.Err() == nil && !transientWorkerError(err) {
			v.markLost()
		}
		return err
	}
	v.recordContext(snapshot, now)
	return nil
}

// recordContext keeps the last read context for the observation loop and
// schedules the next read: unchanged content doubles the interval up to the
// maximum, a change resets it to the start.
func (v *kitVerifier) recordContext(snapshot store.VerificationSnapshot, now time.Time) {
	if v.shared != nil {
		v.shared.recordContext(snapshot, now)
		return
	}
	digest := sha256.Sum256(core.JSONPayload(snapshot))
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.hasContext || digest != v.contextDigest {
		v.contextInterval = kitContextPollStart
		v.contextDigest = digest
		v.hasContext = true
	} else if v.contextInterval < kitContextPollMax {
		v.contextInterval *= 2
		if v.contextInterval > kitContextPollMax {
			v.contextInterval = kitContextPollMax
		}
	}
	v.lastContext = snapshot
	v.nextContext = now.Add(v.contextInterval)
}

// freshContext is the last verification context this verifier read, so the
// observation loop never repeats the read its own liveness check just made.
func (v *kitVerifier) freshContext() (store.VerificationSnapshot, bool) {
	if v.shared != nil {
		return v.shared.freshContext()
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.lastContext, v.hasContext
}

// cachedLive is the claim state known without a server call: no recorded
// authority loss, an unexpired lease and an unpassed execution deadline. It
// is the spool barrier and the evidence relay's liveness check
// (component-verification-runner). Finding the claim lost records the loss.
func (v *kitVerifier) cachedLive() error {
	if v.shared != nil {
		return v.shared.cachedLive()
	}
	v.mu.Lock()
	now := time.Now()
	if !v.lost && v.order.LeaseExpiresAt.After(now) && (v.order.ExecutionDeadline.IsZero() || v.order.ExecutionDeadline.After(now)) {
		v.mu.Unlock()
		return nil
	}
	v.mu.Unlock()
	v.markLost()
	return errKitClaimLost
}

// markLost records the loss and cancels every running subject at once, so no
// sibling waits for its own monitor tick to stop its child.
func (v *kitVerifier) markLost() {
	if v.shared != nil {
		v.shared.markLost()
		return
	}
	v.mu.Lock()
	v.lost = true
	cancel := v.cancelRun
	v.mu.Unlock()
	if cancel != nil {
		cancel(errKitClaimLost)
	}
}

// outcomeLive is the last claim check before report_verification_outcome,
// after the fixed-point liveForced: a loss a sibling recorded since then
// sends no outcome.
func (v *kitVerifier) outcomeLive() error {
	if v.beforeOutcome != nil {
		v.beforeOutcome()
	}
	return v.cachedLive()
}

// claimDeadline is the earlier of the lease and the execution deadline.
func (v *kitVerifier) claimDeadline() time.Time {
	if v.shared != nil {
		return v.shared.claimDeadline()
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	deadline := v.order.LeaseExpiresAt
	if !v.order.ExecutionDeadline.IsZero() && v.order.ExecutionDeadline.Before(deadline) {
		deadline = v.order.ExecutionDeadline
	}
	return deadline
}

// finishContext bounds the calls that follow a child's exit. They run until
// the execution deadline, with each call under the transport ceiling. When
// the runner's own context is cancelled, before or after this call, every
// remaining call shares one teardown budget that starts at the cancellation
// (component-verification-runner). A claim loss gets no budget: the finish
// context ends at once, because nothing may be reported after the loss.
func (v *kitVerifier) finishContext(ctx context.Context) (context.Context, context.CancelFunc) {
	detached := context.WithoutCancel(ctx)
	lostClaim := func() bool { return errors.Is(context.Cause(ctx), errKitClaimLost) }
	if lostClaim() {
		finish, cancel := context.WithCancel(detached)
		cancel()
		return finish, cancel
	}
	if ctx.Err() != nil {
		return context.WithTimeout(detached, kitTeardownTimeout)
	}
	deadline := v.order.ExecutionDeadline
	if deadline.IsZero() {
		deadline = v.claimDeadline()
	}
	finish, cancel := context.WithDeadline(detached, deadline)
	var mu sync.Mutex
	var budget *time.Timer
	stopWatching := context.AfterFunc(ctx, func() {
		if lostClaim() {
			cancel()
			return
		}
		mu.Lock()
		defer mu.Unlock()
		budget = time.AfterFunc(kitTeardownTimeout, cancel)
	})
	return finish, func() {
		stopWatching()
		mu.Lock()
		if budget != nil {
			budget.Stop()
		}
		mu.Unlock()
		cancel()
	}
}

// kitInvalidSiblings returns the invalid kits of a local receipt. ok is false
// unless they are all kits other than id and each is invalid only through its
// own entry.
func kitInvalidSiblings(r verification.SelectionReceipt, id string) (siblings []verification.KitReceipt, ok bool) {
	if len(r.Diagnostics) > 0 || r.Fallback != nil && r.Fallback.State == verification.FallbackInvalid || !r.OnlyInvalidEntries() {
		return nil, false
	}
	for _, k := range r.Kits {
		if k.Eligibility != "invalid" {
			continue
		}
		if k.KitID == id {
			return nil, false
		}
		siblings = append(siblings, k)
	}
	return siblings, true
}

// kitManifestEntry returns the one entry that names the kit to run. A parse
// error is allowed only when other kit entries explain all of it.
func kitManifestEntry(m *verification.Manifest, parseErr error, id string) (*verification.Kit, error) {
	refused := parseErr
	if refused == nil {
		refused = fmt.Errorf("kit %s is not one valid entry of the checkout's manifest", id)
	}
	if m == nil || len(m.Diagnostics) > 0 || m.Fallback != nil && len(m.Fallback.Diagnostics) > 0 {
		return nil, refused
	}
	var own *verification.Kit
	for i := range m.Kits {
		if m.Kits[i].ID != id {
			continue
		}
		if own != nil || len(m.Kits[i].Diagnostics) > 0 {
			return nil, refused
		}
		own = &m.Kits[i]
	}
	if own == nil {
		return nil, refused
	}
	return own, nil
}

// run uses the same process-group teardown as the worker launcher. A replayed
// start receipt never authorizes a second launch.
func (v *kitVerifier) run(ctx context.Context, subject store.VerificationSubjectContract, attemptRoot string) error {
	e := subject.Contract
	if err := v.checkCheckout(ctx); err != nil {
		return err
	}
	vc := v.snapshot.Contexts[0]
	kitRoot := v.root
	v.ui, v.toolchain, v.tools = nil, nil, nil
	pins := []verification.Pin{}
	for _, p := range vc.GoverningPins {
		pins = append(pins, verification.Pin{Kind: p.Kind, DocumentID: p.DocumentID, Version: p.Version})
	}
	// The receipt froze the criteria that kits pin. Without them, a kit that
	// pins only a criterion looks ineligible in the checkout.
	for _, selection := range v.snapshot.Selections {
		pins = append(pins, selection.Receipt.ContextCriteria...)
	}
	fallback := subject.Subject.Kind == "fallback"
	if fallback {
		// The checkout must still declare the frozen fallback, selected at the
		// frozen pins; the checkout root stays the working root
		// (component-verification-runner invariant 44).
		receipt, err := validateLocalKits(ctx, v.root, "verify", pins)
		if err != nil {
			return err
		}
		if receipt.Fallback == nil || receipt.Fallback.State != verification.FallbackSelected || receipt.Fallback.Digest != subject.Subject.ContractDigest {
			return fmt.Errorf("fallback digest differs from server receipt")
		}
	}
	if subject.Subject.Kind == "kit" {
		receipt, validationErr := validateLocalKits(ctx, v.root, "verify", pins)
		if validationErr != nil {
			siblings, only := kitInvalidSiblings(receipt, subject.Subject.KitID)
			if !errors.Is(validationErr, errKitInvalidEntries) || !only {
				return validationErr
			}
			v.invalidSiblings = siblings
		}
		found := false
		for _, k := range receipt.Kits {
			if k.KitID == subject.Subject.KitID && k.Digest == subject.Subject.ContentDigest && k.Eligibility == "eligible" {
				found = true
			}
		}
		if !found {
			return fmt.Errorf("kit content digest differs from server receipt")
		}
		manifestBytes, err := os.ReadFile(filepath.Join(v.root, ".conveyor/kits/manifest.yaml"))
		if err != nil {
			return err
		}
		check, err := verification.FilesystemPathCheck(v.root)
		if err != nil {
			return err
		}
		manifest, parseErr := verification.Parse(strings.NewReader(string(manifestBytes)), check)
		own, err := kitManifestEntry(manifest, parseErr, subject.Subject.KitID)
		if err != nil {
			return err
		}
		if parseErr != nil && validationErr == nil {
			// The manifest changed after the check above.
			return parseErr
		}
		kitRoot = filepath.Join(v.root, own.Path)
		if v.withUI {
			v.ui = own.UI
			v.uiRoot = kitRoot
		}
	}
	// The run's start is a fixed point: renew the claim and reread the
	// context however recent the last renewal is. The live claim is the
	// server authority; no server grant exists (component-verification-runner
	// invariants 1 and 17; DEC-175(2)).
	if err := kitRetryPreStart(ctx, "live_check", v.preStartGate, v.preStartBackoff(), func() error {
		return v.liveForced(ctx)
	}); err != nil {
		return err
	}
	// Checkout content cannot supply local authority: kit_permissions from a
	// configuration source that is not operator-selected, or that resolves
	// inside a checkout input, are refused before any action is resolved.
	// The fallback resolves no local actions, but the source check still
	// applies to every subject.
	if err := kitPermissionsSourceRefusal(v.config, v.configPath, v.configSource, v.configRefusal); err != nil {
		return kitAdmissionActions(&kitAdmissionError{err}, e)
	}
	local := []verification.VerificationPermission{}
	if !fallback {
		var err error
		local, err = v.config.KitActions(v.rpc.client.base, v.rpc.client.workspace, v.task.Repo)
		if err != nil {
			return kitAdmissionActions(&kitAdmissionError{err}, e)
		}
	}
	actions, env, secrets, err := kitExerciseActions(e, kitRoot, v.task.Repo, local)
	if err != nil {
		return kitAdmissionActions(err, e)
	}
	safe, inputEnv, inputActions, inputSecrets, inputErr := kitInputValues(e, v.inputs[core.VerificationOperationSubject(subject.Subject)], local)
	if inputErr != nil {
		return kitAdmissionActions(inputErr, e)
	}
	v.safeInputs = safe
	env = append(env, inputEnv...)
	actions = append(actions, inputActions...)
	secrets = append(secrets, inputSecrets...)
	if v.ui != nil {
		actions = append(actions, verification.VerificationPermission{Kind: "operator_interaction", Binding: v.task.Repo})
	}
	// Every external target or credential action must be covered by the
	// actual local list, and every action must fit the frozen contract's
	// slots. The store repeats both checks (component-verification-runner
	// invariants 1, 4, and 11; req-verification-kits AC-7.3).
	effective, err := verification.RequireVerificationPermissions(actions, local)
	if err != nil {
		return kitAdmissionActions(&kitAdmissionError{err}, e)
	}
	if err = verification.ValidateRequestedActions(e, effective); err != nil {
		return err
	}
	localActions := kitMatchingLocalActions(effective, local)
	// Evidence can contain an approved value even when the child receives
	// no credentials. Protect retained evidence before the recovery branch.
	credentials := append(secrets, kitParentSecrets()...)
	credentials = append(credentials, kitApprovedSecrets()...)
	credentials = append(credentials, v.rpc.client.token, v.rpc.claimToken)
	v.redactor = redact.New(credentials)

	cwd, err := verification.ResolvePermissionPath(kitRoot, e.Cwd)
	if err != nil {
		return err
	}
	// The Docker keys are reserved for every exercise, so no input may take
	// one of their names (component-verification-runner invariant 42).
	for _, input := range e.Inputs {
		if slices.Contains(kitDockerKeys, input.Name) {
			return fmt.Errorf("input %s is reserved for the runner's Docker endpoint; no attempt was started", input.Name)
		}
	}
	environment := core.VerificationEnvironment{Target: v.task.Repo, OS: runtime.GOOS, Architecture: runtime.GOARCH, Runtime: runtime.Version(), Deployment: "unknown", Attributes: map[string]string{"external_state": "unknown"}}
	startKey := "runner-" + fmt.Sprintf("%x", sha256.Sum256(core.JSONPayload(subject.Subject)))
	if v.retryKey != "" {
		startKey += "-" + v.retryKey
	}
	for _, a := range v.snapshot.Attempts {
		if a.StartKey == startKey {
			if err := v.resumeSpool(ctx, attemptRoot, a); err != nil {
				return err
			}
			return &kitAttemptExistsError{attemptID: a.ID, state: a.State}
		}
	}
	// The baseline probe guards a new launch only: retained evidence recovery
	// runs before it, so a checkout at the same head that lacks the old delta
	// base still uploads its spooled evidence without launching a child.
	if fallback {
		if err := kitBaselineProbe(ctx, v.root, vc.BaselineSHA); err != nil {
			return kitAdmissionActions(err, e)
		}
	}
	// Toolchain preflight runs before start_verification_attempt and operation
	// registration. A predictable failure starts no attempt, registers no
	// operation, launches no child and reports no execution
	// (component-verification-runner).
	toolchain, err := resolveKitToolchain(v.config, v.configPath, v.configRefusal, v.rpc.client.base, v.rpc.client.workspace, v.task.Repo, credentials)
	if err != nil {
		return err
	}
	if err = toolchain.checkEnvironmentKeys(env); err != nil {
		return err
	}
	tools, err := toolchain.preflight(core.VerificationOperationSubject(subject.Subject), e, cwd, v.ui, v.uiRoot, v.redactor)
	if err != nil {
		// component-verification-runner: an unavailable entrypoint, executable prerequisite or
		// configured location starts no attempt and its remedy is an operator
		// act on this host, so the subject joins the grounded checkpoint.
		return kitAdmissionActions(&kitAdmissionError{err}, e)
	}
	for key, value := range toolchain.attributes(tools) {
		environment.Attributes[key] = value
	}
	if bound := kitBoundContainers(actions); len(bound) > 0 {
		// The read-only bound-container check runs after toolchain preflight
		// and before start_verification_attempt and operation registration
		// (component-verification-runner invariants 41 and 42).
		endpoint := toolchain.dockerEndpoint()
		name := core.VerificationOperationSubject(subject.Subject)
		if err = kitDockerEndpointCheck(name, endpoint); err != nil {
			return kitAdmissionActions(&kitAdmissionError{err}, e)
		}
		if err = kitInspectBoundContainers(ctx, name, toolchain, tools.docker, endpoint, attemptRoot, bound); err != nil {
			return kitAdmissionActions(&kitAdmissionError{err}, e)
		}
		environment.Attributes["docker_endpoint"] = endpoint
	}
	v.toolchain, v.tools = &toolchain, &tools
	if v.beforeStart != nil {
		v.beforeStart(subject)
	}
	// The scheduler's gate: after another subject failed, a subject still
	// in preflight starts no attempt (component-verification-runner
	// invariant 32).
	if v.admit != nil && !v.admit() {
		return errKitNotStarted
	}
	var receipt store.VerificationReceipt
	startReq := workorder.VerificationStartRequest{ContextID: vc.ID, StartKey: startKey, Subject: subject.Subject, LocalActions: localActions, EffectiveActions: effective, EffectivePermissions: e.Permissions, SafeInputs: v.safeInputs, Environment: environment, Coverage: v.coverage}
	if err = v.startAttemptWithReconcile(ctx, vc.ID, startKey, attemptRoot, startReq, &receipt); err != nil {
		return err
	}
	if !receipt.LaunchAuthorized {
		return fmt.Errorf("attempt %s already exists; start replay cannot launch a child", receipt.ID)
	}
	if len(e.Argv) == 0 {
		return v.observe(ctx, e, receipt.ID)
	}
	return v.launch(ctx, e, cwd, attemptRoot, receipt.ID, subject.Subject, environment, env)
}

// startAttemptWithReconcile calls start_verification_attempt and, on a
// transient transport error where the server outcome is uncertain, reconciles
// via get_verification_context before deciding whether to resume or retry with
// the exact same startKey.
func (v *kitVerifier) startAttemptWithReconcile(ctx context.Context, vcID, startKey, attemptRoot string, req workorder.VerificationStartRequest, receipt *store.VerificationReceipt) error {
	backoff := v.preStartBackoff()
	for attempt := 0; ; attempt++ {
		err := v.rpc.call(ctx, "start_verification_attempt", req, receipt)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return err
		}
		if !transientWorkerError(err) {
			return err
		}
		if liveErr := v.cachedLive(); liveErr != nil {
			return liveErr
		}
		readCtx, cancel := context.WithDeadline(ctx, v.claimDeadline())
		var reconciled store.VerificationSnapshot
		recErr := v.rpc.call(readCtx, "get_verification_context", workorder.VerificationContextRequest{ContextID: vcID}, &reconciled)
		cancel()
		if recErr != nil {
			return fmt.Errorf("start_verification_attempt outcome uncertain (%w); reconciliation get_verification_context failed (stopped without relaunch): %v", err, recErr)
		}
		for _, a := range reconciled.Attempts {
			if a.StartKey == startKey {
				if resumeErr := v.resumeSpool(ctx, attemptRoot, a); resumeErr != nil {
					return resumeErr
				}
				return &kitAttemptExistsError{attemptID: a.ID, state: a.State}
			}
		}
		if attempt >= kitPreStartRetryMax {
			return &kitRetryableError{op: "start_verification_attempt", attempts: attempt + 1, err: err}
		}
		if sleepErr := kitSleepContext(ctx, backoff*time.Duration(attempt+1)); sleepErr != nil {
			return sleepErr
		}
		if gateErr := v.preStartGate(); gateErr != nil {
			return gateErr
		}
	}
}

// kitBaselineProbe proves the context baseline commit is in the checkout
// before the fallback starts, without fetching: the runner never asks a
// promisor remote (component-verification-runner invariant 31). A missing
// commit is an admission refusal, so no attempt starts and the other subjects
// still run. A Git without the lazy-fetch switch refuses a partial clone or a
// promisor remote rather than probing.
func kitBaselineProbe(ctx context.Context, root, sha string) error {
	git := func(args ...string) ([]byte, error) {
		command := exec.CommandContext(ctx, "git", args...)
		command.Dir = root
		command.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1")
		return command.Output()
	}
	probe := []string{"cat-file", "-e", sha + "^{commit}"}
	if _, err := git("--no-lazy-fetch", "version"); err == nil {
		probe = append([]string{"--no-lazy-fetch"}, probe...)
	} else {
		partial, _ := git("config", "--get", "extensions.partialClone")
		promisor, err := git("config", "--bool", "--get-regexp", `^remote\..*\.promisor$`)
		// Git exits 1 when no key matches. Refuse if it cannot read the settings.
		var exit *exec.ExitError
		if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1) {
			return kitAdmission("cannot check promisor remotes; check Git configuration or use Git with --no-lazy-fetch support")
		}
		if strings.TrimSpace(string(partial)) != "" || strings.Contains(string(promisor), " true\n") {
			return kitAdmission("baseline commit %s cannot be checked without a lazy fetch in this partial or promisor repository; use Git with --no-lazy-fetch support, or run git fetch origin %s in a full clone, then rerun", sha, sha)
		}
	}
	if _, err := git(probe...); err != nil {
		return kitAdmission("baseline commit %s is not in this checkout; run git fetch origin %s, then rerun", sha, sha)
	}
	return nil
}

// kitMatchingLocalActions returns the local actions that cover an effective
// external target or credential action, so a start sends only the bindings it
// uses and none for a run that needs no local binding (DEC-175(3)).
func kitMatchingLocalActions(effective, local []verification.VerificationPermission) []verification.VerificationPermission {
	out := []verification.VerificationPermission{}
	for _, l := range local {
		for _, a := range effective {
			if verification.VerificationLocalBindingKind(a.Kind) && verification.VerificationPermissionContains(l, a) {
				out = append(out, l)
				break
			}
		}
	}
	return out
}

// kitAdmissionActions names the exercise's required actions on an admission
// refusal and returns any other refusal unchanged.
func kitAdmissionActions(err error, e verification.Exercise) error {
	var admission *kitAdmissionError
	if !errors.As(err, &admission) {
		return err
	}
	return &kitAdmissionError{fmt.Errorf("%w; required actions: %s", admission.err, kitRequiredActions(e))}
}

func kitRequiredActions(e verification.Exercise) string {
	var actions []string
	for _, p := range e.Permissions {
		actions = append(actions, p.Kind+" "+p.TargetBinding+" "+p.Path)
	}
	for _, p := range e.Prerequisites {
		actions = append(actions, p.Kind+" "+p.EnvironmentBinding)
	}
	if len(actions) == 0 {
		return "exercise launch"
	}
	return strings.Join(actions, ", ")
}
