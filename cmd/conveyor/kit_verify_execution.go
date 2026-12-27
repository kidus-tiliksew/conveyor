package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
	"golang.org/x/sys/unix"
)

// kitExecutionEnvironmentChangeExplanation is the blocked outcome reported
// when the recorded execution environment changed, on launch and replay alike.
const kitExecutionEnvironmentChangeExplanation = "source checkout, resolved tool or configured toolchain location changed during execution"

// kitExerciseActions resolves the exercise's local actions. Refusals that an
// operator resolves on this host (local bindings, credential handles and
// values, service prerequisites) are pre-start admission refusals for the
// checkpoint; invalid contract declarations stay ordinary refusals. Executable
// prerequisites are resolved by toolchain preflight.
func kitExerciseActions(e verification.Exercise, root, repository string, local []verification.VerificationPermission) ([]verification.VerificationPermission, []string, []string, error) {
	actions := []verification.VerificationPermission{}
	// PATH, LANG, HOME and TMPDIR come from the subject's resolved toolchain
	// snapshot (component-verification-runner).
	env := []string{}
	secrets := []string{}
	for _, p := range e.Permissions {
		a := verification.VerificationPermission{Kind: p.Kind, Binding: p.TargetBinding}
		if a.Binding == "" {
			a.Binding = repository
		}
		switch p.Kind {
		case "filesystem_read", "filesystem_write":
			target, err := verification.ResolvePermissionPath(root, p.Path)
			if err != nil {
				return nil, nil, nil, err
			}
			a.Target = target
		case "network", "container_use", "database":
			// Each resolves exactly one local action of the same kind and
			// binding (component-verification-runner invariants 17 and 31).
			noun := "targets"
			if p.Kind == "network" {
				noun = "destinations"
			}
			for _, g := range local {
				if g.Kind == p.Kind && g.Binding == p.TargetBinding {
					if a.Target != "" && a.Target != g.Target {
						return nil, nil, nil, kitAdmission("%s binding %s has ambiguous local %s", p.Kind, p.TargetBinding, noun)
					}
					a.Target = g.Target
				}
			}
			if a.Target == "" {
				return nil, nil, nil, kitAdmission("missing local kit_permissions binding for %s binding %s", p.Kind, p.TargetBinding)
			}
			switch p.Kind {
			case "container_use":
				env = append(env, kitBindingKey("CONVEYOR_KIT_BOUND_CONTAINER_", p.TargetBinding)+"="+kitContainerID(a.Target))
			default:
				env = append(env, kitBindingKey("CONVEYOR_KIT_BINDING_", p.TargetBinding)+"="+a.Target)
			}
		case "operator_interaction":
		default:
			return nil, nil, nil, fmt.Errorf("unknown requested permission %s", p.Kind)
		}
		actions = append(actions, a)
	}
	for _, p := range e.Prerequisites {
		switch p.Kind {
		case "credential":
			var handle string
			for _, g := range local {
				if g.Kind == "credential" && g.Binding == p.EnvironmentBinding {
					if handle != "" && handle != g.Target {
						return nil, nil, nil, kitAdmission("ambiguous credential binding %s", p.EnvironmentBinding)
					}
					handle = g.Target
				}
			}
			if !strings.HasPrefix(handle, "CONVEYOR_KIT_SECRET_") {
				return nil, nil, nil, kitAdmission("missing approved credential handle for %s (use CONVEYOR_KIT_SECRET_*)", p.EnvironmentBinding)
			}
			value := os.Getenv(handle)
			if value == "" {
				return nil, nil, nil, kitAdmission("missing credential %s", p.EnvironmentBinding)
			}
			for _, parentSecret := range kitParentSecrets() {
				if strings.Contains(value, parentSecret) {
					return nil, nil, nil, kitAdmission("factory or forge credential refused for %s", p.EnvironmentBinding)
				}
			}
			for _, arg := range e.Argv {
				if strings.Contains(arg, value) {
					return nil, nil, nil, fmt.Errorf("credential value in argv refused")
				}
			}
			secrets = append(secrets, value)
			env = append(env, handle+"="+value)
			actions = append(actions, verification.VerificationPermission{Kind: "credential", Binding: p.EnvironmentBinding, Target: handle})
		case "executable":
			// Toolchain preflight resolves executable prerequisites through the
			// same snapshot used for launch.
		case "service":
			found := false
			for _, a := range actions {
				if (a.Kind == "network" || a.Kind == "database") && a.Binding == p.EnvironmentBinding {
					found = true
				}
			}
			if !found {
				return nil, nil, nil, kitAdmission("missing service binding %s", p.EnvironmentBinding)
			}
		case "operator_interaction":
			actions = append(actions, verification.VerificationPermission{Kind: "operator_interaction", Binding: repository})
		default:
			return nil, nil, nil, fmt.Errorf("unknown prerequisite %s", p.Kind)
		}
	}
	if e.Kind == "interactive" || e.Kind == "hybrid" {
		actions = append(actions, verification.VerificationPermission{Kind: "operator_interaction", Binding: repository})
	}
	return actions, env, secrets, nil
}

// kitBindingKey maps a binding to its child environment key: the prefix and
// the binding in upper case with "-" as "_".
func kitBindingKey(prefix, binding string) string {
	return prefix + strings.ToUpper(strings.ReplaceAll(binding, "-", "_"))
}

// kitContainerID is the granted full container ID without its docker-id:
// prefix: the one place the prefix is removed.
func kitContainerID(target string) string {
	return strings.TrimPrefix(target, "docker-id:")
}

// kitExerciseHasBoundContainer reports whether the exercise declares any
// container_use permission.
func kitExerciseHasBoundContainer(e verification.Exercise) bool {
	for _, p := range e.Permissions {
		if p.Kind == "container_use" {
			return true
		}
	}
	return false
}

// kitBoundContainer is one existing container an exercise is bound to, with
// the loopback database target granted on the same binding, if any.
type kitBoundContainer struct {
	binding, id, database string
}

// kitBoundContainers returns each bound container from the resolved local
// actions, in declaration order.
func kitBoundContainers(actions []verification.VerificationPermission) []kitBoundContainer {
	var out []kitBoundContainer
	for _, a := range actions {
		if a.Kind != "container_use" {
			continue
		}
		c := kitBoundContainer{binding: a.Binding, id: kitContainerID(a.Target)}
		for _, d := range actions {
			if d.Kind == "database" && d.Binding == a.Binding {
				c.database = d.Target
			}
		}
		out = append(out, c)
	}
	return out
}

// kitBoundedOutput keeps at most limit bytes of a child's output. The buffer is
// a named field and not embedded: an embedded buffer also lends its ReadFrom,
// which the process code prefers over Write, so the output would pass the limit.
type kitBoundedOutput struct {
	mu        sync.Mutex
	buffer    bytes.Buffer
	limit     int
	truncated bool
}

func (b *kitBoundedOutput) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	remaining := b.limit - b.buffer.Len()
	if len(p) > remaining {
		p = p[:remaining]
		b.truncated = true
	}
	_, _ = b.buffer.Write(p)
	return n, nil
}

// String returns the kept output.
func (b *kitBoundedOutput) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

// Bytes returns a copy of the kept output, so a later write cannot change it.
func (b *kitBoundedOutput) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.buffer.Bytes())
}

func (v *kitVerifier) launch(ctx context.Context, e verification.Exercise, cwd, attemptRoot, runID string, subject core.VerificationSubject, environment core.VerificationEnvironment, env []string) error {
	vc := v.snapshot.Contexts[0]
	toolchain, tools := kitDefaultToolchain(), v.tools
	if v.toolchain != nil {
		toolchain = *v.toolchain
	}
	dir := filepath.Join(attemptRoot, runID)
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	spoolDir := filepath.Join(dir, "spool")
	if err := os.Mkdir(spoolDir, 0700); err != nil {
		return err
	}
	fallback := subject.Kind == "fallback"
	resultDir, resultFD := "", -1
	if fallback {
		var err error
		if resultDir, resultFD, err = kitFallbackResultDirectory(attemptRoot, runID); err != nil {
			return v.prelaunchBlocked(ctx, dir, runID, "fallback result directory could not be prepared", err)
		}
		defer unix.Close(resultFD)
	}
	// The barrier is the cached claim state, so a spool write never waits on
	// a control-plane call (component-verification-runner).
	barrier := func(context.Context) error {
		if err := v.cachedLive(); err != nil {
			return fmt.Errorf("verification authority lost")
		}
		return nil
	}
	spool := &verification.EvidenceSpool{Directory: spoolDir, Limit: kitEvidenceSpoolLimit, Check: barrier}
	deadline := time.Now().Add(time.Duration(e.TimeoutSeconds) * time.Second)
	if !v.order.ExecutionDeadline.IsZero() && v.order.ExecutionDeadline.Before(deadline) {
		deadline = v.order.ExecutionDeadline
	}
	launchCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	// A failure before the child starts can be the end of launchCtx itself, so
	// the blocked outcome goes out on the finish context. After a claim loss
	// that context has ended and nothing is reported.
	blocked := func(diagnostic string, causes ...error) error {
		reportCtx, reportCancel := v.finishContext(ctx)
		defer reportCancel()
		return v.prelaunchBlocked(reportCtx, dir, runID, diagnostic, causes...)
	}
	// Relayed evidence keeps uploading after the exercise deadline so a timed
	// out attempt still retains its evidence; the execution deadline and the
	// runner's own context bound it.
	uploadDeadline := v.order.ExecutionDeadline
	if uploadDeadline.IsZero() {
		uploadDeadline = v.claimDeadline()
	}
	uploadCtx, uploadCancel := context.WithDeadline(ctx, uploadDeadline)
	defer uploadCancel()
	uploader := startKitEvidenceUploader(uploadCtx, spool, v.uploadEvidence)
	defer func() { uploadCancel(); _ = uploader.drain() }()
	var relayMu sync.Mutex
	accepting := true
	operations := map[string]string{}
	completed := map[string]bool{}
	unresolvedPrepared := 0
	origins := []string{}
	if v.ui != nil {
		origins = append(origins, fmt.Sprintf("http://127.0.0.1:%d", v.ui.Port))
	}
	relayCheckout, relayLive := v.checkCheckout, v.liveFresh
	if v.relayCheckout != nil {
		relayCheckout = v.relayCheckout
	}
	if v.relayLive != nil {
		relayLive = v.relayLive
	}
	channel, err := verification.NewOperationChannel(launchCtx, origins, func(requestCtx context.Context, data json.RawMessage) (any, error) {
		relayMu.Lock()
		defer relayMu.Unlock()
		if !accepting {
			return nil, fmt.Errorf("exercise has ended")
		}
		if err := relayCheckout(requestCtx); err != nil {
			// A child hangup ends requestCtx and kills the check's git, so a
			// failure seen after requestCtx ended may not be a source change.
			// The signal is refused either way. Only a failure seen while
			// requestCtx is still live cancels the run; the monitor and the
			// post-exit check still catch a real change
			// (component-verification-runner).
			if requestCtx.Err() == nil {
				cancel()
			}
			return nil, err
		}
		var signal struct {
			Type              string          `json:"type"`
			StepID            string          `json:"step_id"`
			CapturedAt        time.Time       `json:"captured_at"`
			ProviderReference string          `json:"provider_reference,omitempty"`
			EvidenceType      string          `json:"evidence_type,omitempty"`
			Payload           json.RawMessage `json:"payload,omitempty"`
			Key               string          `json:"key,omitempty"`
		}
		if err := core.DecodeVerificationRequest(data, &signal); err != nil {
			return nil, err
		}
		if signal.Type == "evidence" {
			// The durable spool write acknowledges evidence; the uploader sends
			// it in relay order and the attempt drains it before reporting
			// (component-verification-runner).
			if err := v.cachedLive(); err != nil {
				cancel()
				return nil, err
			}
			if signal.CapturedAt.IsZero() || signal.EvidenceType == "operator_observation" || signal.EvidenceType == "execution_report" || !verification.VerificationBindingName(signal.Key) {
				return nil, fmt.Errorf("evidence attribution refused")
			}
			if kitFallbackRelayReserved(signal.Key, signal.EvidenceType, signal.Payload) {
				return nil, fmt.Errorf("evidence attribution refused: the fallback result is recorded only by the runner")
			}
			batch, err := v.evidenceBatch(runID, subject, environment, signal.Key, signal.EvidenceType, signal.Payload, signal.CapturedAt)
			if err != nil {
				return nil, err
			}
			if err = spool.Put(requestCtx, signal.Key, batch); err != nil {
				return nil, err
			}
			uploader.enqueue(signal.Key)
			return map[string]string{"state": "recorded"}, nil
		}
		if signal.Type != "operation.dispatching" && signal.Type != "operation.completed" {
			return nil, fmt.Errorf("unknown operation signal")
		}
		if err := relayLive(requestCtx); err != nil {
			// A hangup or a transient call failure records no authority loss,
			// so the signal is refused while the known lease holds. Claim
			// loss, expiry or revocation cancels the run, as in the monitor
			// (component-verification-runner).
			if v.cachedLive() != nil {
				cancel()
			}
			return nil, err
		}
		var declared *verification.Operation
		for i := range e.Operations {
			if e.Operations[i].ID == signal.StepID {
				declared = &e.Operations[i]
			}
		}
		if declared == nil || signal.CapturedAt.IsZero() {
			return nil, fmt.Errorf("undeclared operation or missing capture time")
		}
		operationID := operations[signal.StepID]
		if operationID == "" {
			return nil, fmt.Errorf("operation was not registered before launch")
		}

		if completed[signal.StepID] && signal.Type == "operation.dispatching" {
			return map[string]any{"ID": operationID, "State": "applied", "DispatchAuthorized": false}, nil
		}
		signal.ProviderReference = kitSafeReference(signal.ProviderReference)
		signal.ProviderReference, _ = v.redactor.Redact(signal.ProviderReference)
		var receipt store.VerificationReceipt
		if err := v.rpc.call(requestCtx, "prepare_verification_operation", workorder.VerificationOperationRequest{ContextID: vc.ID, RunID: runID, Action: strings.TrimPrefix(signal.Type, "operation."), OperationID: operationID, Source: "kit-child", CapturedAt: signal.CapturedAt, ProviderReference: signal.ProviderReference}, &receipt); err != nil {
			// Resolve the durable record before replying to an uncertain request.
			// A recorded dispatch is evidence, never renewed provider-call authority.
			var current store.VerificationSnapshot
			_ = v.rpc.call(requestCtx, "get_verification_context", workorder.VerificationContextRequest{ContextID: vc.ID}, &current)
			return nil, err
		}
		if signal.Type == "operation.dispatching" && !receipt.DispatchAuthorized {
			return nil, fmt.Errorf("operation dispatch was already acknowledged; reconcile")
		}
		if signal.Type == "operation.completed" {
			completed[signal.StepID] = true
		}
		return receipt, nil
	})
	if err != nil {
		return blocked("operation relay channel could not start", err)
	}
	defer channel.Close()
	// A command line that holds a secret can never run, so the refusal comes
	// before any operation is registered for it. The reason is fixed text,
	// because the command line itself must not reach the report.
	for _, arg := range e.Argv {
		clean, _ := v.redactor.Redact(arg)
		if clean != arg {
			return blocked("exercise command line holds a secret")
		}
	}
	if v.ui != nil {
		for _, arg := range v.ui.Argv {
			clean, _ := v.redactor.Redact(arg)
			if clean != arg {
				return blocked("kit UI command line holds a secret")
			}
		}
	}
	// Register the entire closed operation set before any child starts (component-verification-runner).
	// A child that exits without signalling must still leave durable uncertainty.
	for _, op := range e.Operations {
		if err := v.liveFresh(launchCtx); err != nil {
			return blocked("verification authority could not be confirmed before operation preparation", err)
		}
		parts := []any{v.task.ID, core.VerificationOperationSubject(subject), op.ID, op.TargetBinding, vc.Revisions}
		// An operation on a bound container belongs to one attempt, so its
		// key covers the run ID; every other key stays byte-identical
		// (component-verification-runner invariant 19).
		if e.BoundContainer(op.TargetBinding) {
			parts = append(parts, runID)
		}
		key := fmt.Sprintf("%x", sha256.Sum256(core.JSONPayload(parts)))
		var receipt store.VerificationReceipt
		if err := v.rpc.call(launchCtx, "prepare_verification_operation", workorder.VerificationOperationRequest{ContextID: vc.ID, RunID: runID, Action: "prepare", Key: key, StepID: op.ID, Target: op.TargetBinding, InputDigest: store.VerificationSafeInputDigest(v.safeInputValues())}, &receipt); err != nil {
			diagnostic := "declared operation " + op.ID + " could not be prepared"
			var refusal *kitRPCRefusal
			if errors.As(err, &refusal) && refusal.code != "" {
				diagnostic += ": " + refusal.code
			}
			reportCtx, reportCancel := v.finishContext(ctx)
			reported, blockedErr := v.reportPrelaunchBlocked(reportCtx, dir, runID, diagnostic, err)
			reportCancel()
			if reported {
				_, _ = fmt.Fprintf(v.output, "Attempt %s started and is blocked. Submit submit_verification with outcome: \"operator_action_required\". The server will record attempt_blocked.\n", runID)
				if refusal != nil {
					_, _ = fmt.Fprintln(v.output, refusal)
				}
				if unresolvedPrepared > 0 {
					_, _ = fmt.Fprintln(v.output, "The server will record operation_unresolved; reconcile the prepared operations.")
				}
				_, _ = fmt.Fprintln(v.output, "Follow the refusal recovery steps, then recover this verify order.")
			}
			return blockedErr
		}
		operations[op.ID] = receipt.ID
		if receipt.State == "registered" || receipt.State == "dispatching" {
			unresolvedPrepared++
		}
		if receipt.State == "applied" || receipt.State == "completed" {
			completed[op.ID] = true
		}
	}
	connection, _ := json.Marshal(map[string]any{"url": channel.URL + "/operations", "nonce": channel.Nonce, "operations": operations})
	// Attempt-private HOME/TMPDIR materialization never re-reads configuration
	// or overwrites an explicit home or setting (component-verification-runner).
	runnerKeys := []string{"CONVEYOR_KIT_OPERATIONS=" + string(connection), "CONVEYOR_KIT_ATTEMPT_DIR=" + dir}
	if kitExerciseHasBoundContainer(e) {
		// Only a bound-container exercise gets a Docker endpoint, and only the
		// one the runner checked; a parent DOCKER_HOST or DOCKER_CONTEXT never
		// reaches the child (component-verification-runner invariant 42).
		runnerKeys = append(runnerKeys, "DOCKER_HOST="+toolchain.dockerEndpoint())
	}
	if fallback {
		// Only the fallback child receives these keys
		// (component-verification-runner "Fallback result").
		runnerKeys = append(runnerKeys, "CONVEYOR_FALLBACK_BASE="+vc.BaselineSHA, "CONVEYOR_FALLBACK_HEAD="+v.order.HeadSHA, "CONVEYOR_FALLBACK_RESULT="+filepath.Join(resultDir, core.FallbackResultFile))
	}
	env, err = kitMergeEnvironment(toolchain.environment(dir), env, runnerKeys)
	if err != nil {
		return blocked("child environment keys collide")
	}
	environment.Attributes["child_environment_keys"] = kitEnvironmentKeys(env)
	stdout, stderr := &kitBoundedOutput{limit: 1 << 20}, &kitBoundedOutput{limit: 1 << 20}
	tool, err := toolchain.lookPath(e.Argv[0], cwd)
	if err != nil {
		return blocked("exercise executable is unavailable")
	}
	before, err := kitToolDigest(tool)
	if err != nil {
		return blocked("exercise executable digest could not be prepared")
	}
	if tools != nil {
		if tools.entrypoint == nil || tools.entrypoint.path != tool || tools.entrypoint.digest != before {
			return blocked("exercise executable changed after preflight")
		}
		if tools.recheck(toolchain, cwd, v.uiRoot) != nil {
			return blocked("resolved tool or configured toolchain location changed after preflight")
		}
	}
	environment.Attributes["tool_sha256_before"] = before
	command := exec.Command(tool, e.Argv[1:]...)
	command.Args[0] = e.Argv[0]
	command.Dir = cwd
	command.Env = env
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Stdout = stdout
	command.Stderr = stderr
	if err := v.liveFresh(launchCtx); err != nil {
		return blocked("verification authority could not be confirmed before the start", err)
	}
	if err := launchCtx.Err(); err != nil {
		return blocked("exercise was cancelled or timed out before the start", err)
	}
	started := time.Now().UTC()
	if err = command.Start(); err != nil {
		// Nothing was spooled; the outcome still follows a fixed-point
		// renewal and reread, and a refused check reports nothing and says
		// so, as prelaunchBlocked does (component-verification-runner
		// invariant 26).
		if checkErr := v.liveForced(ctx); checkErr != nil {
			return fmt.Errorf("exercise executable could not start; outcome not reported: %w", checkErr)
		}
		if checkErr := v.outcomeLive(); checkErr != nil {
			return fmt.Errorf("exercise executable could not start; outcome not reported: %w", checkErr)
		}
		_ = v.rpc.call(ctx, "report_verification_outcome", workorder.VerificationOutcomeRequest{ContextID: vc.ID, RunID: runID, State: "blocked", Explanation: "exercise executable could not start"}, nil)
		return fmt.Errorf("exercise executable could not start")
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	group := harnessProcessGroup{pgid: command.Process.Pid, done: done}
	var ui *kitUIProcess
	var uiStartErr error
	if v.ui != nil {
		var expected *kitResolvedTool
		if tools != nil {
			expected = tools.ui
		}
		ui, uiStartErr = startKitUI(v.ui, v.uiRoot, append(append([]string(nil), env...), "CONVEYOR_KIT_UI_HOST=127.0.0.1", fmt.Sprintf("CONVEYOR_KIT_UI_PORT=%d", v.ui.Port)), toolchain, expected)
		if uiStartErr != nil {
			cancel()
		}
	}

	// The monitor outlives the child so the claim stays renewed while relayed
	// evidence drains; the execution deadline and the runner's own context
	// still bound it. Stopping it aborts its in-flight call without recording
	// authority loss (component-verification-runner).
	monitorCtx, stopMonitor := context.WithCancel(uploadCtx)
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		v.monitor(monitorCtx, cancel)
	}()
	var monitorOnce sync.Once
	stopMonitoring := func() {
		monitorOnce.Do(func() {
			stopMonitor()
			<-monitorDone
		})
	}
	defer stopMonitoring()
	var waitErr error
	select {
	case waitErr = <-done:
		waitErr = group.terminate(&waitErr)
	case <-launchCtx.Done():
		waitErr = group.terminate(nil)
	}
	// The outcome classification is fixed when the child ends; a monitor
	// cancellation during the drain cannot turn it into cancelled.
	ended := time.Now().UTC()
	timedOut := errors.Is(launchCtx.Err(), context.DeadlineExceeded)
	cancelled := launchCtx.Err() != nil && !timedOut
	var uiReport *core.ExecutionReportPayload
	if ui != nil {
		report := ui.stop(v.redactor)
		uiReport = &report
	}
	_ = channel.Close()
	relayMu.Lock()
	accepting = false
	relayMu.Unlock()
	ctx, finishCancel := v.finishContext(ctx)
	defer finishCancel()
	// Relayed evidence uploads before the execution report and before any
	// outcome; an entry the uploader could not send stays spooled for the
	// flush below.
	if v.onDrain != nil {
		v.onDrain()
	}
	_ = uploader.drain()
	after, hashErr := kitToolDigest(tool)
	environment.Attributes["tool_sha256_after"] = after
	if hashErr != nil {
		environment.Attributes["tool_sha256_after"] = "unknown"
	}
	sourceErr := v.checkCheckout(ctx)
	if sourceErr != nil {
		environment.Attributes["source_state"] = "changed"
	}
	var toolErr error
	if tools != nil {
		toolErr = tools.recheck(toolchain, cwd, v.uiRoot)
		environment.Attributes["toolchain_after"] = "unchanged"
		if toolErr != nil {
			environment.Attributes["toolchain_after"] = "changed"
		}
	}
	exit := command.ProcessState.ExitCode()
	cleanOut, _ := v.redactor.Redact(kitSanitizeText(stdout.String()))
	cleanErr, _ := v.redactor.Redact(kitSanitizeText(stderr.String()))
	// A truncated secret may no longer match its complete credential value.
	// Retain a marker instead of persisting a potentially revealing prefix.
	if stdout.truncated {
		cleanOut = "[output exceeded capture limit]"
	}
	if stderr.truncated {
		cleanErr = "[output exceeded capture limit]"
	}
	report := core.ExecutionReportPayload{Argv: e.Argv, Tool: tool, ToolVersion: "sha256:" + before, Runtime: environment.Runtime, StartedAt: started.Format(time.RFC3339Nano), EndedAt: ended.Format(time.RFC3339Nano), ExitCode: &exit, TimedOut: &timedOut, Cancelled: &cancelled, StdoutSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(cleanOut))), StderrSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(cleanErr))), StdoutTruncated: &stdout.truncated, StderrTruncated: &stderr.truncated}
	data, err := v.evidenceBatch(runID, subject, environment, "execution", "execution_report", core.JSONPayload(report))
	if err != nil {
		return err
	}
	if err = spool.Put(ctx, "execution", data); err != nil {
		_, _ = fmt.Fprintln(v.output, string(data))
		if uiReport != nil {
			uiData, _ := v.evidenceBatch(runID, subject, environment, "execution-ui", "execution_report", core.JSONPayload(uiReport))
			_, _ = fmt.Fprintln(v.output, string(uiData))
		}
		return fmt.Errorf("exercise stopped; report upload refused after authority loss: %w", err)
	}
	// Keep bounded sanitized output beside the spool for offline diagnosis.
	// The execution report hashes these exact bytes; output is never promoted
	// into another attempt or uploaded as a different evidence type.
	outputSpool := verification.EvidenceSpool{Directory: dir, Limit: 16 << 20, Check: barrier}
	if err := outputSpool.Put(ctx, "output", core.JSONPayload(map[string]string{"stdout": cleanOut, "stderr": cleanErr})); err != nil {
		return err
	}
	if uiReport != nil {
		uiData, e := v.evidenceBatch(runID, subject, environment, "execution-ui", "execution_report", core.JSONPayload(uiReport))
		if e != nil {
			return e
		}
		if e = spool.Put(ctx, "execution-ui", uiData); e != nil {
			_, _ = fmt.Fprintln(v.output, string(uiData))
			return e
		}
	}
	// The fallback result uploads before the outcome; a missing, invalid or
	// too-large file records nothing (component-verification-runner
	// invariant 46).
	var fallbackResult kitFallbackResult
	if fallback {
		fallbackResult = v.readFallbackResult(resultFD, runID, subject, environment, ended)
		if fallbackResult.batch != nil {
			if err = spool.Put(ctx, core.FallbackResultKey, fallbackResult.batch); err != nil {
				return fmt.Errorf("fallback result upload refused after authority loss: %w", err)
			}
		}
	}
	if err = spool.Flush(ctx, v.fallbackAwareUploadAt(dir, &fallbackResult)); err != nil {
		return fmt.Errorf("evidence retained in %s; upload unavailable: %w", spoolDir, err)
	}
	stopMonitoring()
	// The spool is empty: renew and reread unconditionally before the
	// outcome (component-verification-runner invariant 26).
	if err = v.liveForced(ctx); err != nil {
		return err
	}
	state, explanation := "succeeded", ""
	if waitErr != nil {
		state = "failed"
	}
	if timedOut {
		state = "timed_out"
	}
	if cancelled {
		state = "cancelled"
	}
	relayMu.Lock()
	for _, op := range e.Operations {
		if !completed[op.ID] {
			if state != "timed_out" && state != "cancelled" {
				state = "blocked"
			}
			explanation = "declared operation " + op.ID + " has no acknowledged completion; reconcile before retry"
		}
	}
	relayMu.Unlock()
	if uiStartErr != nil {
		state = "blocked"
		explanation = "optional UI could not start"
	}
	if sourceErr != nil || hashErr != nil || after != before || toolErr != nil {
		state = "blocked"
		explanation = kitExecutionEnvironmentChangeExplanation
	}
	// The existing rules and a nonzero exit keep precedence; only a run they
	// left succeeded reads the fallback result (component-verification-runner
	// invariant 47).
	if fallback && state == "succeeded" {
		state, explanation = kitFallbackOutcome(fallbackResult)
	}
	if state == "succeeded" {
		var snapshot store.VerificationSnapshot
		if err = v.rpc.call(ctx, "get_verification_context", workorder.VerificationContextRequest{ContextID: vc.ID}, &snapshot); err != nil {
			return err
		}
		if err = store.ValidateVerificationSuccess(snapshot, runID, &exit); err != nil {
			state = "waiting"
			explanation = waitingExplanation(store.VerificationSuccessGapsFor(snapshot, runID, &exit))
			for _, record := range snapshot.Evidence {
				if record.Envelope.RunID == runID && record.Envelope.Type == "assertion_result" {
					var assertion core.AssertionResultPayload
					if json.Unmarshal(record.Envelope.Payload, &assertion) == nil && assertion.Outcome == "fail" {
						for _, id := range e.AssertionIDs() {
							if assertion.AssertionID == id {
								state = "failed"
								explanation = "required assertion " + id + " failed"
							}
						}
					}
				}
			}
		}
	}
	if err = v.outcomeLive(); err != nil {
		return fmt.Errorf("exercise %s: outcome not reported: %w", e.ID, err)
	}
	if err = v.rpc.call(ctx, "report_verification_outcome", workorder.VerificationOutcomeRequest{ContextID: vc.ID, RunID: runID, State: state, Explanation: explanation, ExitCode: &exit}, nil); err != nil {
		return err
	}
	if fallback {
		_ = clearFallbackResultTooLarge(dir)
	}
	_, _ = fmt.Fprintf(v.output, "%s: %s (attempt %s)\n", e.ID, state, runID)
	if state != "succeeded" {
		return fmt.Errorf("exercise %s: %s %s", e.ID, state, explanation)
	}
	return nil
}

// component-verification-runner: an authorized attempt that cannot launch stays missing
// execution evidence. Report only while the original authority remains valid;
// leave prepared operations untouched for the server's reconciliation rules.
func (v *kitVerifier) prelaunchBlocked(ctx context.Context, dir, runID, diagnostic string, causes ...error) error {
	var cause error
	if len(causes) > 0 {
		cause = causes[0]
	}
	_, err := v.reportPrelaunchBlocked(ctx, dir, runID, diagnostic, cause)
	return err
}

func (v *kitVerifier) reportPrelaunchBlocked(ctx context.Context, dir, runID, diagnostic string, cause error) (bool, error) {
	withResult := func(result string, err error) error {
		if cause != nil {
			return fmt.Errorf("%w; %s: %v", cause, result, err)
		}
		return fmt.Errorf("%s; %s: %w", diagnostic, result, err)
	}
	// Callers supply fixed diagnostics, never raw paths, argv, or credentials.
	if err := v.checkCheckout(ctx); err != nil {
		return false, withResult("outcome not reported", err)
	}
	// A blocked outcome is reported only after a fixed-point renewal and
	// reread (component-verification-runner invariant 26).
	if err := v.liveForced(ctx); err != nil {
		return false, withResult("outcome not reported", err)
	}
	if err := ctx.Err(); err != nil {
		return false, withResult("outcome not reported", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "prelaunch.json"), core.JSONPayload(map[string]string{"diagnostic": diagnostic}), 0600); err != nil {
		return false, withResult("retain diagnostic", err)
	}
	if err := v.outcomeLive(); err != nil {
		return false, withResult("outcome not reported", err)
	}
	if err := v.rpc.call(ctx, "report_verification_outcome", workorder.VerificationOutcomeRequest{ContextID: v.snapshot.Contexts[0].ID, RunID: runID, State: "blocked", Explanation: diagnostic}, nil); err != nil {
		return false, withResult("outcome reporting failed", err)
	}
	_, _ = fmt.Fprintf(v.output, "%s: blocked (attempt %s)\n", diagnostic, runID)
	if cause != nil {
		return true, fmt.Errorf("%w; blocked (attempt %s)", cause, runID)
	}
	return true, fmt.Errorf("%s", diagnostic)
}

// Only an explicit size refusal for this exact result is terminal. Other
// upload failures must leave the spool pending for recovery.
func (v *kitVerifier) fallbackAwareUploadAt(dir string, result *kitFallbackResult) func(context.Context, []byte) error {
	if result.batch == nil {
		return v.uploadEvidence
	}
	return func(ctx context.Context, data []byte) error {
		err := v.uploadEvidence(ctx, data)
		var refusal *kitRPCRefusal
		if errors.As(err, &refusal) && refusal.code == store.VerificationCodeEvidenceTooLarge && bytes.Equal(data, result.batch) {
			if err := retainFallbackResultTooLarge(dir); err != nil {
				return fmt.Errorf("retain fallback result refusal: %w", err)
			}
			*result = kitFallbackResult{failure: core.FallbackResultTooLarge}
			return nil
		}
		return err
	}
}

func (v *kitVerifier) evidenceBatch(runID string, subject core.VerificationSubject, environment core.VerificationEnvironment, key, kind string, payload json.RawMessage, captured ...time.Time) ([]byte, error) {
	vc := v.snapshot.Contexts[0]
	at := time.Now().UTC().Format(time.RFC3339Nano)
	if len(captured) > 0 {
		at = captured[0].UTC().Format(time.RFC3339Nano)
	}
	e := core.VerificationEvidence{SchemaVersion: 1, ID: runID + "-" + key, SubmissionKey: key, Type: kind, CapturedAt: at, ReceivedAt: at, CapturedBy: core.VerificationCaptureActor{Identity: "conveyor-kit-runner", Kind: "tool", Version: "1", Attribution: "self_reported"}, WorkspaceID: vc.WorkspaceID, TaskID: vc.TaskID, WorkOrderID: vc.WorkOrderID, WorkOrderAttemptID: vc.WorkOrderAttemptID, ContextID: vc.ID, RunID: runID, Subject: subject, Revisions: vc.Revisions, GoverningPins: vc.GoverningPins, SafeInputs: v.safeInputValues(), Environment: environment, Payload: payload}
	// Strip headers and query values before the exact-secret redactor and before
	// either persistence boundary. Child output never supplies provenance.
	var value any
	if err := json.Unmarshal(payload, &value); err != nil {
		return nil, err
	}
	var sanitize func(any) any
	sanitize = func(value any) any {
		switch x := value.(type) {
		case map[string]any:
			for k, v := range x {
				lower := strings.ToLower(k)
				if strings.Contains(lower, "header") {
					x[k] = map[string]any{}
					continue
				}
				if strings.Contains(lower, "credential") || strings.Contains(lower, "password") || strings.Contains(lower, "token") || strings.Contains(lower, "secret") || lower == "api_key" || lower == "authorization" || lower == "cookie" || lower == "set-cookie" {
					delete(x, k)
					continue
				}
				x[k] = sanitize(v)
			}
		case []any:
			for i, v := range x {
				x[i] = sanitize(v)
			}
		case string:
			return kitSanitizeText(x)
		}
		return value
	}
	e.Payload = core.JSONPayload(sanitize(value))
	data := core.JSONPayload(workorder.VerificationEvidenceRequest{ContextID: vc.ID, RunID: runID, SubmissionKey: key, Evidence: []json.RawMessage{core.JSONPayload(e)}})
	clean, _, err := v.redactor.RedactJSON(data)
	if err != nil {
		return nil, err
	}
	var batch workorder.VerificationEvidenceRequest
	if err := json.Unmarshal(clean, &batch); err != nil {
		return nil, err
	}
	for _, raw := range batch.Evidence {
		var check core.VerificationEvidence
		if err := core.DecodeVerificationRequest(raw, &check); err != nil {
			return nil, err
		}
		// The server replaces submission attribution from its authenticated
		// context. This local identity is used only to validate the envelope.
		check.SubmittedBy = "runner-local-validation"
		if subject.Kind == "fallback" && key == core.FallbackResultKey {
			// Validate the smallest possible attribution. Only the server knows
			// the actual actor and fractional precision of the receipt time.
			check.SubmittedBy = "x"
			check.ReceivedAt = time.Now().UTC().Format(time.RFC3339)
		}
		if err := check.Validate(core.VerificationEvidenceAuthority{SubmittedBy: check.SubmittedBy}); err != nil {
			return nil, err
		}
	}
	return clean, nil
}

var _ io.Writer = (*kitBoundedOutput)(nil)

func kitToolDigest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func kitSafeReference(raw string) string {
	if u, err := url.Parse(raw); err == nil && (u.Scheme == "http" || u.Scheme == "https") {
		u.User, u.RawQuery, u.Fragment = nil, "", ""
		return u.String()
	}
	return raw
}

var kitURLPattern = regexp.MustCompile(`https?://[^\s"<>]+`)
var kitHeaderPattern = regexp.MustCompile(`(?im)(?:authorization|proxy-authorization|cookie|set-cookie|x-api-key)\s*:[^\r\n]*`)

func kitSanitizeText(raw string) string {
	clean := kitURLPattern.ReplaceAllStringFunc(raw, kitSafeReference)
	return kitHeaderPattern.ReplaceAllString(clean, "[redacted header]")
}

// harnessProcessGroup is the process group of one kit child or kit UI that
// conveyor kit verify started (component-verification-runner).
var harnessProcessGroupTerminationGrace = 2 * time.Second

type harnessProcessGroup struct {
	pgid int
	done <-chan error
}

// terminate owns every post-start shutdown path of a kit child or kit UI. The
// child is the leader of a dedicated process group, so TERM and the bounded
// KILL escalation cover dev servers, watchers, and other descendants as well
// as the child. A completed child may still have live descendants, so
// normal-exit cleanup also routes through this method
// (component-verification-runner).
func (g harnessProcessGroup) terminate(completed *error) error {
	if g.pgid <= 0 || g.pgid == syscall.Getpgrp() {
		if completed != nil {
			return *completed
		}
		return <-g.done
	}
	waitErr, waited := error(nil), false
	if completed != nil {
		waitErr, waited = *completed, true
	}
	_ = syscall.Kill(-g.pgid, syscall.SIGTERM)
	deadline := time.Now().Add(harnessProcessGroupTerminationGrace)
	for processGroupAlive(g.pgid) && time.Now().Before(deadline) {
		if !waited {
			select {
			case waitErr = <-g.done:
				waited = true
			default:
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if processGroupAlive(g.pgid) {
		_ = syscall.Kill(-g.pgid, syscall.SIGKILL)
	}
	if !waited {
		waitErr = <-g.done
	}
	killDeadline := time.Now().Add(harnessProcessGroupTerminationGrace)
	for processGroupAlive(g.pgid) && time.Now().Before(killDeadline) {
		time.Sleep(10 * time.Millisecond)
	}
	return waitErr
}

func processGroupAlive(pgid int) bool {
	err := syscall.Kill(-pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
