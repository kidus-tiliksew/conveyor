package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

func kitInputValues(e verification.Exercise, provided map[string]json.RawMessage, local []verification.VerificationPermission) (map[string]json.RawMessage, []string, []verification.VerificationPermission, []string, error) {
	safe, actual := map[string]json.RawMessage{}, map[string]json.RawMessage{}
	actions := []verification.VerificationPermission{}
	secrets := []string{}
	declared := map[string]bool{}
	for _, input := range e.Inputs {
		declared[input.Name] = true
		value, present := provided[input.Name]
		if input.Sensitive {
			if present {
				return nil, nil, nil, nil, fmt.Errorf("sensitive input %s must use an approved credential handle, not an input file", input.Name)
			}
			// Resolve one unique handle from the local records alone, before
			// any environment lookup. Two distinct handles are ambiguous
			// whichever of them holds a value, and identical records are one
			// handle (component-verification-runner invariant 13;
			// req-verification-kits AC-3.2, AC-7.3).
			var handle verification.VerificationPermission
			for _, binding := range local {
				if binding.Kind != "credential" || binding.Binding != input.Name {
					continue
				}
				if !strings.HasPrefix(binding.Target, "CONVEYOR_KIT_SECRET_") {
					return nil, nil, nil, nil, kitAdmission("sensitive input %s requires a kit credential handle", input.Name)
				}
				if handle.Target != "" && handle.Target != binding.Target {
					return nil, nil, nil, nil, kitAdmission("ambiguous sensitive input binding %s", input.Name)
				}
				handle = binding
			}
			// An unset or empty handle leaves the input absent, as before.
			if secret := os.Getenv(handle.Target); handle.Target != "" && secret != "" {
				for _, parentSecret := range kitParentSecrets() {
					if strings.Contains(secret, parentSecret) {
						return nil, nil, nil, nil, kitAdmission("factory credential refused as input %s", input.Name)
					}
				}
				if input.Type == "string" {
					value, _ = json.Marshal(secret)
				} else {
					value = json.RawMessage(secret)
				}
				present = true
				actions = append(actions, handle)
				secrets = append(secrets, secret)
			}
		}
		if !present {
			if input.Required && input.Sensitive {
				return nil, nil, nil, nil, kitAdmission("missing credential binding for required sensitive input %s", input.Name)
			}
			if input.Required {
				return nil, nil, nil, nil, fmt.Errorf("missing required input %s", input.Name)
			}
			continue
		}
		var decoded any
		decoder := json.NewDecoder(bytes.NewReader(value))
		decoder.UseNumber()
		if err := decoder.Decode(&decoded); err != nil {
			return nil, nil, nil, nil, fmt.Errorf("input %s is invalid JSON", input.Name)
		}
		valid := false
		switch input.Type {
		case "string":
			_, valid = decoded.(string)
		case "boolean":
			_, valid = decoded.(bool)
		case "number", "integer":
			if n, ok := decoded.(json.Number); ok {
				f, err := n.Float64()
				valid = err == nil && !math.IsInf(f, 0) && !math.IsNaN(f) && (input.Type != "integer" || math.Trunc(f) == f)
			}
		}
		if !valid {
			return nil, nil, nil, nil, fmt.Errorf("input %s requires %s", input.Name, input.Type)
		}
		if text, ok := decoded.(string); ok {
			for _, parentSecret := range kitParentSecrets() {
				if strings.Contains(text, parentSecret) {
					return nil, nil, nil, nil, fmt.Errorf("factory or forge credential refused as input %s", input.Name)
				}
			}
			if !input.Sensitive {
				for _, entry := range os.Environ() {
					name, secret, _ := strings.Cut(entry, "=")
					if strings.HasPrefix(name, "CONVEYOR_KIT_SECRET_") && secret != "" && strings.Contains(text, secret) {
						return nil, nil, nil, nil, fmt.Errorf("credential value refused in safe input %s", input.Name)
					}
				}
			}
		}
		actual[input.Name] = value
		if input.Sensitive {
			safe[input.Name] = json.RawMessage(`"[redacted]"`)
		} else {
			safe[input.Name] = value
		}
	}
	for name := range provided {
		if !declared[name] {
			return nil, nil, nil, nil, fmt.Errorf("undeclared input %s", name)
		}
	}
	encoded, err := json.Marshal(actual)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return safe, []string{"CONVEYOR_KIT_INPUTS=" + string(encoded)}, actions, secrets, nil
}

func (v *kitVerifier) safeInputValues() map[string]json.RawMessage {
	if v.safeInputs == nil {
		return map[string]json.RawMessage{}
	}
	return v.safeInputs
}

const kitFallbackRefusalFile = "fallback-result-too-large"

// retainFallbackResultTooLarge durably records a terminal server refusal of
// the fallback result outside the evidence spool. The result batch can then be
// removed from the spool without losing the pending blocked outcome across an
// interrupted context read or outcome call.
func retainFallbackResultTooLarge(dir string) error {
	path := filepath.Join(dir, kitFallbackRefusalFile)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return fmt.Errorf("fallback refusal marker is not a regular file")
	}
	err = file.Sync()
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	dirFile, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer dirFile.Close()
	return dirFile.Sync()
}

func fallbackResultTooLargePending(dir string) (bool, error) {
	info, err := os.Lstat(filepath.Join(dir, kitFallbackRefusalFile))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("fallback refusal marker is not a regular file")
	}
	return true, nil
}

func clearFallbackResultTooLarge(dir string) error {
	err := os.Remove(filepath.Join(dir, kitFallbackRefusalFile))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	dirFile, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer dirFile.Close()
	return dirFile.Sync()
}

func (v *kitVerifier) resumeSpool(ctx context.Context, root string, attempt store.VerificationAttempt) error {
	attemptDir := filepath.Join(root, attempt.ID)
	spoolDir := filepath.Join(attemptDir, "spool")
	var fallbackTooLarge bool
	if attempt.Subject.Kind == "fallback" {
		var err error
		fallbackTooLarge, err = fallbackResultTooLargePending(attemptDir)
		if err != nil {
			return err
		}
	}
	if _, statErr := os.Stat(spoolDir); os.IsNotExist(statErr) {
		if !fallbackTooLarge {
			return nil
		}
	} else if statErr != nil {
		return statErr
	} else {
		spool := verification.EvidenceSpool{Directory: spoolDir, Limit: 8 << 20, Check: func(ctx context.Context) error { return v.liveFresh(ctx) }}
		err := spool.Flush(ctx, func(ctx context.Context, b []byte) error {
			var batch workorder.VerificationEvidenceRequest
			if err := json.Unmarshal(b, &batch); err != nil {
				return err
			}
			if batch.ContextID != attempt.ContextID || batch.RunID != attempt.ID {
				return fmt.Errorf("spool ownership differs from attempt")
			}
			if snapshot, ok := v.freshContext(); ok && spooledBatchRecorded(snapshot, attempt, batch) {
				return nil
			}
			err := v.uploadEvidence(ctx, b)
			var refusal *kitRPCRefusal
			if errors.As(err, &refusal) && refusal.code == store.VerificationCodeEvidenceTooLarge && isRetainedFallbackResultBatch(attempt, batch) {
				if err := retainFallbackResultTooLarge(attemptDir); err != nil {
					return fmt.Errorf("retain fallback result refusal: %w", err)
				}
				fallbackTooLarge = true
				return nil
			}
			return err
		})
		if err != nil {
			return err
		}
	}
	if !fallbackTooLarge {
		return nil
	}
	if err := v.liveForced(ctx); err != nil {
		return err
	}
	snapshot, _ := v.freshContext()
	report, explanation := fallbackRecoveryRefusalOutcome(snapshot, attempt.ID)
	if report == nil {
		return nil
	}
	if err := v.outcomeLive(); err != nil {
		return fmt.Errorf("outcome not reported: %w", err)
	}
	if err := v.rpc.call(ctx, "report_verification_outcome", workorder.VerificationOutcomeRequest{ContextID: attempt.ContextID, RunID: attempt.ID, State: "blocked", Explanation: explanation, ExitCode: report.ExitCode}, nil); err != nil {
		return err
	}
	_ = clearFallbackResultTooLarge(attemptDir)
	subjectName := core.VerificationOperationSubject(attempt.Subject)
	_, _ = fmt.Fprintf(v.output, "%s: blocked (attempt %s)\n", subjectName, attempt.ID)
	return fmt.Errorf("exercise %s: blocked %s", subjectName, explanation)
}

// Match standalone envelopes before retry redaction can change their content.
// The refreshed snapshot cannot prove the links or order of a batch.
func spooledBatchRecorded(snapshot store.VerificationSnapshot, attempt store.VerificationAttempt, batch workorder.VerificationEvidenceRequest) bool {
	if len(batch.Evidence) != 1 || len(batch.Links) != 0 || batch.SubmissionKey == "" {
		return false
	}
	var item core.VerificationEvidence
	if err := core.DecodeVerificationRequest(batch.Evidence[0], &item); err != nil || item.SubmissionKey != batch.SubmissionKey || item.Subject != attempt.Subject {
		return false
	}
	matched := false
	for _, entry := range snapshot.Evidence {
		env := entry.Envelope
		if env.ContextID != attempt.ContextID || env.RunID != attempt.ID || env.SubmissionKey != batch.SubmissionKey {
			continue
		}
		if matched || env.ID != item.ID {
			return false
		}
		local, ok := canonicalEvidenceForMatch(item)
		stored, valid := canonicalEvidenceForMatch(env)
		if !ok || !valid || !bytes.Equal(local, stored) {
			return false
		}
		matched = true
	}
	return matched
}

func canonicalEvidenceForMatch(e core.VerificationEvidence) ([]byte, bool) {
	e.SubmittedBy = ""
	e.ReceivedAt = ""
	if len(e.Revisions) == 0 {
		e.Revisions = nil
	}
	if len(e.GoverningPins) == 0 {
		e.GoverningPins = nil
	}
	if len(e.Artifacts) == 0 {
		e.Artifacts = nil
	}
	if len(e.Environment.Attributes) == 0 {
		e.Environment.Attributes = nil
	}
	if len(e.SafeInputs) == 0 {
		e.SafeInputs = nil
	} else {
		normalized := make(map[string]json.RawMessage, len(e.SafeInputs))
		for k, raw := range e.SafeInputs {
			canon, ok := canonicalJSONBytes(raw)
			if !ok {
				return nil, false
			}
			normalized[k] = canon
		}
		e.SafeInputs = normalized
	}
	if len(e.Payload) > 0 {
		canon, ok := canonicalJSONBytes(e.Payload)
		if !ok {
			return nil, false
		}
		e.Payload = canon
	} else {
		e.Payload = nil
	}
	return core.JSONPayload(e), true
}

func canonicalJSONBytes(raw []byte) (json.RawMessage, bool) {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return nil, false
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, false
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, false
	}
	return encoded, true
}

func isRetainedFallbackResultBatch(attempt store.VerificationAttempt, batch workorder.VerificationEvidenceRequest) bool {
	if attempt.Subject.Kind != "fallback" || batch.SubmissionKey != core.FallbackResultKey || len(batch.Evidence) != 1 {
		return false
	}
	var env core.VerificationEvidence
	if err := json.Unmarshal(batch.Evidence[0], &env); err != nil {
		return false
	}
	if env.RunID != attempt.ID || env.ContextID != attempt.ContextID || env.SubmissionKey != core.FallbackResultKey || env.Type != "state_observation" || env.Subject != attempt.Subject {
		return false
	}
	var obs core.StateObservationPayload
	if err := json.Unmarshal(env.Payload, &obs); err != nil {
		return false
	}
	return obs.Target == core.FallbackResultTarget && obs.Method == core.FallbackResultMethod
}

// The forced read includes any execution report just replayed, as well as
// one accepted before the transport failure. Never override a terminal run
// or let a result refusal outrank a process failure or recorded environment
// change.

func fallbackRecoveryRefusalOutcome(snapshot store.VerificationSnapshot, runID string) (*core.ExecutionReportPayload, string) {
	var normal *core.ExecutionReportPayload
	for _, attempt := range snapshot.Attempts {
		if attempt.ID != runID || attempt.State != "running" {
			continue
		}
		for _, record := range snapshot.Evidence {
			env := record.Envelope
			if env.RunID != runID || env.Type != "execution_report" {
				continue
			}
			var report core.ExecutionReportPayload
			if json.Unmarshal(env.Payload, &report) != nil || report.ExitCode == nil {
				continue
			}
			if fallbackRecordedEnvironmentChanged(env.Environment, report) {
				return &report, kitExecutionEnvironmentChangeExplanation
			}
			if normal == nil && *report.ExitCode == 0 &&
				(report.Cancelled == nil || !*report.Cancelled) && (report.TimedOut == nil || !*report.TimedOut) {
				copy := report
				normal = &copy
			}
		}
	}
	if normal != nil {
		return normal, core.FallbackResultTooLarge
	}
	return nil, ""
}

func fallbackRecordedEnvironmentChanged(environment core.VerificationEnvironment, report core.ExecutionReportPayload) bool {
	attributes := environment.Attributes
	if attributes["source_state"] == "changed" || attributes["toolchain_after"] == "changed" {
		return true
	}
	after, recorded := attributes["tool_sha256_after"]
	if !recorded {
		return false
	}
	if after == "" || after == "unknown" {
		return true
	}
	before := attributes["tool_sha256_before"]
	if before == "" {
		before = strings.TrimPrefix(report.ToolVersion, "sha256:")
		if before == report.ToolVersion {
			before = ""
		}
	}
	return before != "" && after != before
}

func (v *kitVerifier) observe(ctx context.Context, e verification.Exercise, runID string) error {
	if e.Kind != "observation" {
		return fmt.Errorf("missing runnable entrypoint")
	}
	deadline := time.Now().Add(time.Duration(e.TimeoutSeconds) * time.Second)
	if !v.order.ExecutionDeadline.IsZero() && v.order.ExecutionDeadline.Before(deadline) {
		deadline = v.order.ExecutionDeadline
	}
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	state, explanation := "waiting", "ordinary observation requires its declared completion evidence"
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if err := v.live(waitCtx); err != nil {
			if waitCtx.Err() != nil {
				break
			}
			return err
		}
		// The liveness check reads the context on its own schedule; the
		// observation reuses that value instead of asking a second time per
		// tick (component-verification-runner invariant 22).
		snapshot, ok := v.freshContext()
		if !ok {
			return fmt.Errorf("verification context unavailable")
		}
		if store.ValidateVerificationSuccess(snapshot, runID, nil) == nil {
			state, explanation = "succeeded", ""
			break
		}
		if v.observationWait != nil {
			if err := v.observationWait(waitCtx); err != nil {
				return err
			}
		} else {
			select {
			case <-waitCtx.Done():
			case <-ticker.C:
			}
		}
		if waitCtx.Err() != nil {
			break
		}
	}
	finishCtx, finishCancel := v.finishContext(ctx)
	defer finishCancel()
	// The observation's outcome is a fixed point: renew and reread
	// unconditionally before it (component-verification-runner invariant 26).
	if err := v.liveForced(finishCtx); err != nil {
		return err
	}
	if state != "succeeded" {
		if snapshot, ok := v.freshContext(); ok && store.ValidateVerificationSuccess(snapshot, runID, nil) == nil {
			state, explanation = "succeeded", ""
		}
	}
	if err := v.outcomeLive(); err != nil {
		return fmt.Errorf("outcome not reported: %w", err)
	}
	if err := v.rpc.call(finishCtx, "report_verification_outcome", workorder.VerificationOutcomeRequest{ContextID: v.snapshot.Contexts[0].ID, RunID: runID, State: state, Explanation: explanation}, nil); err != nil {
		return err
	}
	if state != "succeeded" {
		return fmt.Errorf("%s", explanation)
	}
	return nil
}

// An approved kit handle cannot alias an ambient factory, forge or harness
// credential. No ambient credential names or values enter the child environment.
func kitParentSecrets() []string {
	var secrets []string
	for _, entry := range os.Environ() {
		name, value, ok := strings.Cut(entry, "=")
		upper := strings.ToUpper(name)
		if !ok || value == "" || strings.HasPrefix(upper, "CONVEYOR_KIT_SECRET_") {
			continue
		}
		if kitParentSecret(upper, value) {
			secrets = append(secrets, value)
		}
	}
	return secrets
}

// kitTokenCountName matches the plural word TOKENS in an upper-case variable
// name, and kitTokenCount a whole number. Together they mark a setting such as
// MAX_THINKING_TOKENS=31999, which counts tokens and holds none.
var (
	kitTokenCountName = regexp.MustCompile(`TOKENS(?:_|$)`)
	kitTokenCount     = regexp.MustCompile(`^[0-9]+$`)
)

// kitParentSecret reports whether an environment variable, named in upper case,
// holds a secret. A token count is not one: hiding it would refuse valid input
// and blank out that number in all evidence. A name that also matches through
// another secret word, and any value that is not a whole number, stays a secret.
func kitParentSecret(upper, value string) bool {
	if strings.Contains(upper, "SECRET") || strings.Contains(upper, "PASSWORD") || strings.Contains(upper, "API_KEY") || strings.Contains(upper, "PRIVATE_KEY") {
		return true
	}
	if kitTokenCount.MatchString(value) {
		upper = kitTokenCountName.ReplaceAllString(upper, "_")
	}
	return strings.Contains(upper, "TOKEN")
}
