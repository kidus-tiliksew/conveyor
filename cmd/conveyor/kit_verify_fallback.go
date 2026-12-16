package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
	"golang.org/x/sys/unix"
)

// kitFallbackResultDirectory creates the private result directory of one
// fallback attempt, <attempt root>/<run id>.fallback, beside the attempt
// directory and outside every spool, and holds it open. The read later opens
// the result relative to this descriptor, so a replaced directory cannot
// redirect it (component-verification-runner "Fallback result").
func kitFallbackResultDirectory(attemptRoot, runID string) (string, int, error) {
	dir := filepath.Join(attemptRoot, runID+".fallback")
	if err := os.Mkdir(dir, 0700); err != nil {
		return "", -1, err
	}
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", -1, err
	}
	return dir, fd, nil
}

// kitFallbackResult is what the runner read from the result file. failure is
// empty for a recordable result, core.FallbackResultTooLarge for one that
// cannot fit one evidence item, and fallback_result_invalid: <rule> otherwise.
type kitFallbackResult struct {
	batch   []byte
	result  core.FallbackResult
	failure string
}

func kitFallbackInvalid(rule string) kitFallbackResult {
	return kitFallbackResult{failure: "fallback_result_invalid: " + rule}
}

// readKitFallbackFile reads the result file relative to the held directory
// descriptor. A leaf symlink, a non-regular file and a file above
// core.MaxFallbackResultBytes are refused without reading their content.
func readKitFallbackFile(dirFD int) ([]byte, kitFallbackResult, bool) {
	fd, err := unix.Openat(dirFD, core.FallbackResultFile, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, kitFallbackInvalid("the result file is missing"), false
		}
		return nil, kitFallbackInvalid("the result file must be a regular file the runner can open"), false
	}
	file := os.NewFile(uintptr(fd), core.FallbackResultFile)
	defer file.Close()
	var stat unix.Stat_t
	if err = unix.Fstat(fd, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, kitFallbackInvalid("the result file must be a regular file"), false
	}
	if stat.Size > core.MaxFallbackResultBytes {
		return nil, kitFallbackResult{failure: core.FallbackResultTooLarge}, false
	}
	data, err := io.ReadAll(io.LimitReader(file, core.MaxFallbackResultBytes+1))
	if err != nil {
		return nil, kitFallbackInvalid("the result file could not be read"), false
	}
	if len(data) > core.MaxFallbackResultBytes {
		return nil, kitFallbackResult{failure: core.FallbackResultTooLarge}, false
	}
	return data, kitFallbackResult{}, true
}

// readFallbackResult reads, checks and sanitizes the fallback result, and
// builds the one state_observation envelope that records it. evidenceBatch
// passes every string through kitSanitizeText and the redactor; the
// sanitized value must still pass every result rule, and the envelope must
// fit one evidence item, with no truncation and no splitting
// (component-verification-runner invariant 46).
func (v *kitVerifier) readFallbackResult(dirFD int, runID string, subject core.VerificationSubject, environment core.VerificationEnvironment, captured time.Time) kitFallbackResult {
	data, out, ok := readKitFallbackFile(dirFD)
	if !ok {
		return out
	}
	if _, err := core.ParseFallbackResult(data); err != nil {
		return kitFallbackInvalid(err.Error())
	}
	payload := core.JSONPayload(core.StateObservationPayload{Target: core.FallbackResultTarget, Method: core.FallbackResultMethod, CapturedAt: captured.UTC().Format(time.RFC3339Nano), Value: json.RawMessage(data)})
	batch, err := v.evidenceBatch(runID, subject, environment, core.FallbackResultKey, "state_observation", payload, captured)
	if errors.Is(err, core.ErrVerificationEvidenceTooLarge) {
		return kitFallbackResult{failure: core.FallbackResultTooLarge}
	}
	if err != nil {
		return kitFallbackInvalid("the result could not be recorded as evidence: " + err.Error())
	}
	var request workorder.VerificationEvidenceRequest
	if err = json.Unmarshal(batch, &request); err != nil || len(request.Evidence) != 1 {
		return kitFallbackInvalid("the result could not be recorded as evidence")
	}
	var envelope core.VerificationEvidence
	var observation core.StateObservationPayload
	if err = json.Unmarshal(request.Evidence[0], &envelope); err != nil || json.Unmarshal(envelope.Payload, &observation) != nil {
		return kitFallbackInvalid("the result could not be recorded as evidence")
	}
	result, err := core.ParseFallbackResult(observation.Value)
	if err != nil {
		return kitFallbackInvalid("after sanitizing, " + err.Error())
	}
	return kitFallbackResult{batch: batch, result: result}
}

// kitFallbackRelayReserved reports whether a relayed evidence signal claims
// the runner's own fallback result: its key, or a state_observation with the
// fallback target and method. The relay refuses it on every attempt, so only
// the runner's capture records a result (component-verification-runner
// invariant 46).
func kitFallbackRelayReserved(key, evidenceType string, payload json.RawMessage) bool {
	if key == core.FallbackResultKey {
		return true
	}
	if evidenceType != "state_observation" {
		return false
	}
	var p struct {
		Target string `json:"target"`
		Method string `json:"method"`
	}
	d := json.NewDecoder(bytes.NewReader(payload))
	if d.Decode(&p) != nil {
		return false
	}
	return p.Target == core.FallbackResultTarget && p.Method == core.FallbackResultMethod
}

// kitFallbackOutcome applies the fallback rules after the existing rules left
// the state succeeded: an unrecordable result blocks, and a failing or
// erroring item fails (component-verification-runner invariant 47).
func kitFallbackOutcome(r kitFallbackResult) (string, string) {
	if r.failure != "" {
		return "blocked", r.failure
	}
	if item, failed := r.result.Failed(); failed {
		return "failed", fmt.Sprintf("fallback item %s:%s %s", item.Kind, item.ID, item.Status)
	}
	return "succeeded", ""
}
