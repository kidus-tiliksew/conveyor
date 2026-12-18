package store

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// AssignFindingIDs assigns deterministic server-side finding IDs
// (F-<round>-<seat>-<n>) to each finding on decision. When round or seat is
// zero (e.g. a review without a work order), it advances past any existing
// F-<round>-<seat>-* IDs on the task to avoid collisions.
func AssignFindingIDs(decision *core.ReviewDecision, existing map[string]core.FindingLedgerEntry) {
	if decision == nil || len(decision.Findings) == 0 {
		return
	}
	round := decision.ReviewRound
	if round <= 0 {
		round = 1
	}
	seat := decision.ReviewSeat
	if seat <= 0 {
		seat = 1
	}
	if decision.ReviewRound <= 0 || decision.ReviewSeat <= 0 {
		for hasRoundSeatPrefix(existing, round, seat) {
			round++
		}
	}
	for i := range decision.Findings {
		decision.Findings[i].ID = fmt.Sprintf("F-%d-%d-%d", round, seat, i+1)
	}
}

func hasRoundSeatPrefix(existing map[string]core.FindingLedgerEntry, round, seat int) bool {
	if len(existing) == 0 {
		return false
	}
	prefix := fmt.Sprintf("F-%d-%d-", round, seat)
	for id := range existing {
		if strings.HasPrefix(id, prefix) {
			return true
		}
	}
	return false
}

// ValidateFindingReopens verifies that every reopens_finding_id references an
// existing finding on the task and carries non-empty reopen_evidence.
func ValidateFindingReopens(findings []core.ReviewFinding, existing map[string]core.FindingLedgerEntry) error {
	for _, f := range findings {
		if f.ReopensFindingID == "" {
			continue
		}
		if strings.TrimSpace(f.ReopenEvidence) == "" {
			return Refusef("finding %s: reopen_evidence is required when reopens_finding_id is set", f.ReopensFindingID)
		}
		if _, ok := existing[f.ReopensFindingID]; !ok {
			return Refusef("reopens_finding_id %q does not exist on this task", f.ReopensFindingID)
		}
	}
	return nil
}

// ValidateFindingDispositionsAgainstLedger checks that each disposition names
// an existing, dispositionable finding on the task and does not use
// accepted_advisory on p1/p2. Resolved findings and non-upheld operator
// decisions cannot be overwritten.
func ValidateFindingDispositionsAgainstLedger(dispositions []core.FindingDisposition, existing map[string]core.FindingLedgerEntry) error {
	for _, d := range dispositions {
		entry, ok := existing[d.FindingID]
		if !ok {
			return refuseDisposition("finding_unknown", "Use a finding ID from this task.", "finding_id %q does not exist on this task", d.FindingID)
		}
		if entry.Status == core.FindingLedgerResolved {
			return refuseDisposition("finding_resolved", "Omit the resolved finding.", "finding %s is already resolved", d.FindingID)
		}
		if entry.Status == core.FindingLedgerOperatorDecided && entry.OperatorResolution != string(core.AdjudicationUpheld) {
			return refuseDisposition("finding_decided", "Omit the finding that the operator settled.", "finding %s was already decided by operator (%s)", d.FindingID, entry.OperatorResolution)
		}
		if d.Status == core.FindingDispositionAcceptedAdvisory && entry.Severity.IsBlocking() {
			return refuseDisposition("finding_blocking", "Address the blocking finding instead of accepting it as advisory.", "finding %s has severity %s and cannot be dismissed as accepted_advisory", d.FindingID, entry.Severity)
		}
	}
	return nil
}

// LedgerStatusForDisposition maps an implementer disposition status to its
// Finding and Decision Ledger status.
func LedgerStatusForDisposition(status core.FindingDispositionStatus) core.FindingLedgerStatus {
	switch status {
	case core.FindingDispositionFixed, core.FindingDispositionAcceptedAdvisory:
		return core.FindingLedgerResolved
	case core.FindingDispositionWontFix:
		return core.FindingLedgerWontFix
	case core.FindingDispositionDisputed:
		return core.FindingLedgerDisputed
	default:
		return core.FindingLedgerOpen
	}
}

// ValidateAdjudicationTask verifies the task is parked at the finding_dispute gate.
func ValidateAdjudicationTask(task core.Task) error {
	if task.State != core.TaskAwaiting || task.GateKind != core.GateKindFindingDispute {
		return Refusef("task %s is not waiting at the finding_dispute gate (state=%s gate=%s)", task.ID, task.State, task.GateKind)
	}
	return nil
}

// HasDisputedFindings reports whether any finding in the ledger is still in
// the disputed state awaiting operator adjudication.
func HasDisputedFindings(entries []core.FindingLedgerEntry) bool {
	for _, e := range entries {
		if e.Status == core.FindingLedgerDisputed {
			return true
		}
	}
	return false
}

// HasUnresolvedBlockingFindings reports whether any p1/p2 finding remains open,
// disputed, or upheld by an operator.
func HasUnresolvedBlockingFindings(entries []core.FindingLedgerEntry) bool {
	for _, e := range entries {
		if !e.Severity.IsBlocking() {
			continue
		}
		switch e.Status {
		case core.FindingLedgerOpen, core.FindingLedgerDisputed:
			return true
		case core.FindingLedgerOperatorDecided:
			if e.OperatorResolution == string(core.AdjudicationUpheld) {
				return true
			}
		}
	}
	return false
}

// NormalizeFindingPath strips line/anchor suffixes and leading slashes/dots
// from a finding location or changed path for matching.
func NormalizeFindingPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if idx := strings.IndexAny(s, "#"); idx >= 0 {
		s = s[:idx]
	}
	if idx := strings.IndexByte(s, ':'); idx >= 0 {
		s = s[:idx]
	}
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "./")
	s = strings.TrimPrefix(s, "/")
	return s
}

// NormalizeChangedDiffPath normalizes a repository-relative path from a Git
// diff while preserving whitespace and '#' or ':' characters that are valid in
// filenames.
func NormalizeChangedDiffPath(raw string) string {
	if raw == "" {
		return ""
	}
	s := path.Clean(filepath.ToSlash(raw))
	s = strings.TrimPrefix(s, "./")
	s = strings.TrimPrefix(s, "/")
	if s == "." {
		return ""
	}
	return s
}

// MatchFindingLocationToPaths reports whether a finding's location matches any
// changed path in the current review comparison.
func MatchFindingLocationToPaths(location string, changedPaths []string) bool {
	loc := NormalizeFindingPath(location)
	if loc == "" || len(changedPaths) == 0 {
		return false
	}
	for _, p := range changedPaths {
		cp := NormalizeChangedDiffPath(p)
		if cp == "" {
			continue
		}
		if loc == cp || strings.HasSuffix(cp, "/"+loc) || strings.HasSuffix(loc, "/"+cp) {
			return true
		}
	}
	return false
}

// refuseDisposition is a refused finding disposition of a change submission
// that the calling agent corrects. It keeps the Refusef mark and text
// (req-refusal-next-step AC-1.1, AC-1.3).
func refuseDisposition(code, step, format string, args ...any) error {
	cause := Refusef(format, args...)
	return core.RefuseInput(cause, code, cause.Error(), core.RefusalUnchangedChange, step)
}
