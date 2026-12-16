package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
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

func (v *kitVerifier) resumeSpool(ctx context.Context, root string, attempt store.VerificationAttempt) error {
	dir := filepath.Join(root, attempt.ID, "spool")
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	var fallbackTooLarge bool
	spool := verification.EvidenceSpool{Directory: dir, Limit: 8 << 20, Check: func(ctx context.Context) error { return v.liveFresh(ctx) }}
	err := spool.Flush(ctx, func(ctx context.Context, b []byte) error {
		var batch workorder.VerificationEvidenceRequest
		if err := json.Unmarshal(b, &batch); err != nil {
			return err
		}
		if batch.ContextID != attempt.ContextID || batch.RunID != attempt.ID {
			return fmt.Errorf("spool ownership differs from attempt")
		}
		err := v.uploadEvidence(ctx, b)
		var refusal *kitRPCRefusal
		if errors.As(err, &refusal) && refusal.code == store.VerificationCodeEvidenceTooLarge && isRetainedFallbackResultBatch(attempt, batch) {
			fallbackTooLarge = true
			return nil
		}
		return err
	})
	if err != nil {
		return err
	}
	if !fallbackTooLarge {
		return nil
	}
	if err := v.liveForced(ctx); err != nil {
		return err
	}
	snapshot, _ := v.freshContext()
	report := fallbackCompletedNormally(snapshot, attempt.ID)
	if report == nil {
		return nil
	}
	if err := v.outcomeLive(); err != nil {
		return fmt.Errorf("outcome not reported: %w", err)
	}
	if err := v.rpc.call(ctx, "report_verification_outcome", workorder.VerificationOutcomeRequest{ContextID: attempt.ContextID, RunID: attempt.ID, State: "blocked", Explanation: core.FallbackResultTooLarge, ExitCode: report.ExitCode}, nil); err != nil {
		return err
	}
	subjectName := core.VerificationOperationSubject(attempt.Subject)
	_, _ = fmt.Fprintf(v.output, "%s: blocked (attempt %s)\n", subjectName, attempt.ID)
	return fmt.Errorf("exercise %s: blocked %s", subjectName, core.FallbackResultTooLarge)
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
// or let a result refusal outrank a process failure.
func fallbackCompletedNormally(snapshot store.VerificationSnapshot, runID string) *core.ExecutionReportPayload {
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
			if json.Unmarshal(env.Payload, &report) == nil && report.ExitCode != nil && *report.ExitCode == 0 &&
				(report.Cancelled == nil || !*report.Cancelled) && (report.TimedOut == nil || !*report.TimedOut) {
				return &report
			}
		}
	}
	return nil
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
		if strings.Contains(upper, "TOKEN") || strings.Contains(upper, "SECRET") || strings.Contains(upper, "PASSWORD") || strings.Contains(upper, "API_KEY") || strings.Contains(upper, "PRIVATE_KEY") {
			secrets = append(secrets, value)
		}
	}
	return secrets
}
