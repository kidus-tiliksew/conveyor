package store

import (
	"encoding/json"
	"sort"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func findingEntriesSlice(m map[string]core.FindingLedgerEntry) []core.FindingLedgerEntry {
	if len(m) == 0 {
		return nil
	}
	out := make([]core.FindingLedgerEntry, 0, len(m))
	for _, entry := range m {
		out = append(out, entry)
	}
	return out
}

// AdvisoryPolishOfferedForRound reports whether review.advisory_polish_offered
// was already recorded for the given review round on the task.
func AdvisoryPolishOfferedForRound(events []core.Event, round int) bool {
	if round <= 0 {
		return false
	}
	for _, event := range events {
		if event.Kind != "review.advisory_polish_offered" {
			continue
		}
		var payload struct {
			ReviewRound int `json:"review_round"`
		}
		if json.Unmarshal(event.Payload, &payload) == nil && payload.ReviewRound == round {
			return true
		}
	}
	return false
}

// ShouldOfferAdvisoryPolish reports whether a settled non-refresh approve
// round qualifies for a bounded advisory-polish pass (DEC-180, AC-15.1), and
// returns the sorted unique normalized file paths cited by the round's open
// p3/p4 findings plus the count of those findings.
func ShouldOfferAdvisoryPolish(task core.Task, decision core.ReviewDecision, verdict, approvedHeadSHA string, findings []core.FindingLedgerEntry, events []core.Event) (bool, []string, int) {
	if !task.SetupContract.AdvisoryPolishSkipReview {
		return false, nil, 0
	}
	if decision.ReviewKind == "refresh" || verdict != "approve" || approvedHeadSHA == "" {
		return false, nil, 0
	}
	if AdvisoryPolishOfferedForRound(events, decision.ReviewRound) {
		return false, nil, 0
	}
	advisoryCount := 0
	seenPaths := make(map[string]struct{})
	var citedPaths []string
	for _, f := range findings {
		isOpen := f.Status == core.FindingLedgerOpen ||
			f.Status == core.FindingLedgerDisputed ||
			(f.Status == core.FindingLedgerOperatorDecided && f.OperatorResolution == string(core.AdjudicationUpheld))
		if !isOpen {
			continue
		}
		if f.Severity.IsBlocking() {
			return false, nil, 0
		}
		if f.ReviewRound == decision.ReviewRound {
			advisoryCount++
			if p := core.NormalizePolishPath(f.Location); p != "" {
				if _, ok := seenPaths[p]; !ok {
					seenPaths[p] = struct{}{}
					citedPaths = append(citedPaths, p)
				}
			}
		}
	}
	if advisoryCount == 0 {
		return false, nil, 0
	}
	sort.Strings(citedPaths)
	return true, citedPaths, advisoryCount
}

// AdvisoryPolishFastCloseTransition selects the task transition when an
// advisory-polish submission or its verification fast-closes without re-review
// (AC-15.2, REQ-1, REQ-8).
func AdvisoryPolishFastCloseTransition(task core.Task, riskHold bool) (core.TaskCommand, core.Stage, core.Stage) {
	if !task.MergeApproval && !riskHold {
		return core.TaskReviewAccept, core.Stage(""), core.Stage("")
	}
	return core.TaskGateMerge, core.Stage(""), core.StageImplement
}

// AdvisoryPolishOfferedEvent builds the audit event for entering a bounded
// advisory-polish pass.
func AdvisoryPolishOfferedEvent(task core.Task, jobID string, round int, baselineSHA string, citedPaths []string, findingCount int) core.Event {
	if citedPaths == nil {
		citedPaths = []string{}
	}
	return core.Event{
		TaskID: task.ID,
		JobID:  jobID,
		Kind:   "review.advisory_polish_offered",
		Payload: core.JSONPayload(map[string]any{
			"review_round":  round,
			"baseline_sha":  baselineSHA,
			"cited_paths":   citedPaths,
			"finding_count": findingCount,
		}),
	}
}

// AdvisoryPolishFastClosedEvent builds the audit event when an advisory-polish
// submission fast-closes without a new review round.
func AdvisoryPolishFastClosedEvent(task core.Task, jobID string, round int, baselineSHA, headSHA string, verified bool) core.Event {
	return core.Event{
		TaskID: task.ID,
		JobID:  jobID,
		Kind:   "review.advisory_polish_fast_closed",
		Payload: core.JSONPayload(map[string]any{
			"review_round": round,
			"baseline_sha": baselineSHA,
			"head_sha":     headSHA,
			"verified":     verified,
		}),
	}
}

// AdvisoryPolishExemptionClearedEvent builds the audit event when a polish
// fast-close exemption is cleared and falls back to delta review.
func AdvisoryPolishExemptionClearedEvent(task core.Task, jobID string, round int, baselineSHA, headSHA, reason string) core.Event {
	return core.Event{
		TaskID: task.ID,
		JobID:  jobID,
		Kind:   "review.advisory_polish_exemption_cleared",
		Payload: core.JSONPayload(map[string]any{
			"review_round": round,
			"baseline_sha": baselineSHA,
			"head_sha":     headSHA,
			"reason":       reason,
		}),
	}
}
