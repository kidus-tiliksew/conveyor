package core

import (
	"fmt"
	"strings"
)

const (
	// SubmissionGovernanceAttach and SubmissionGovernanceSkip are the
	// dispositions a submitting session may declare for one candidate
	// (req-task-centric-delivery AC-6.2).
	SubmissionGovernanceAttach = "attach"
	SubmissionGovernanceSkip   = "skip"
	// SubmissionGovernanceSource marks a design a submission attached or
	// skipped because its diff reached the design (req-task-centric-delivery
	// AC-6.3).
	SubmissionGovernanceSource = "submission_diff"
	// SubmissionGovernanceReasonMaxBytes is the skip-reason bound.
	SubmissionGovernanceReasonMaxBytes = 1000
)

// SubmissionGovernanceCandidate is one unattached governs-matched design a
// submission may attach or skip (req-task-centric-delivery AC-6.1, AC-6.2).
type SubmissionGovernanceCandidate struct {
	ID            string   `json:"id"`
	Title         string   `json:"title"`
	Version       int      `json:"version"`
	MatchingPaths []string `json:"matching_paths"`
	Reason        string   `json:"reason,omitempty"`
}

// SubmissionGovernanceDisposition is one attach or skip choice for a
// candidate. Skip requires a reason (req-task-centric-delivery AC-6.2).
type SubmissionGovernanceDisposition struct {
	DesignID    string `json:"design_id"`
	Disposition string `json:"disposition"`
	Reason      string `json:"reason,omitempty"`
}

// SubmissionGovernanceResult is what a submission attached or skipped.
type SubmissionGovernanceResult struct {
	Attached []SubmissionGovernanceCandidate `json:"attached"`
	Skipped  []SubmissionGovernanceCandidate `json:"skipped"`
}

// SubmissionGovernanceCandidates is ResolveGovernedDesigns minus designs
// already active on the task, in stable ID order. matching_paths stay sorted.
func SubmissionGovernanceCandidates(matches []GovernedDesignMatch, active map[string]int) []SubmissionGovernanceCandidate {
	candidates := make([]SubmissionGovernanceCandidate, 0)
	for _, match := range matches {
		if active[match.Design.ID] > 0 {
			continue
		}
		paths := append([]string(nil), match.MatchingPaths...)
		candidates = append(candidates, SubmissionGovernanceCandidate{
			ID:            match.Design.ID,
			Title:         match.Design.Title,
			Version:       match.Design.Version,
			MatchingPaths: paths,
		})
	}
	return candidates
}

// ValidateSubmissionGovernanceDispositions refuses an unknown disposition,
// a repeated design_id, an empty design_id, a skip whose trimmed reason is
// empty, and a reason over 1000 bytes (req-task-centric-delivery AC-6.2).
func ValidateSubmissionGovernanceDispositions(dispositions []SubmissionGovernanceDisposition) error {
	seen := make(map[string]bool, len(dispositions))
	for _, item := range dispositions {
		id := strings.TrimSpace(item.DesignID)
		if id == "" {
			return refuseChangeInput("design_required", "Supply a design ID for each governance disposition.", "design_id is required")
		}
		disposition := strings.TrimSpace(item.Disposition)
		if disposition != SubmissionGovernanceAttach && disposition != SubmissionGovernanceSkip {
			return refuseChangeInput("design_action", "Choose attach or skip for the design.", "unknown governance disposition %q", item.Disposition)
		}
		if seen[id] {
			return refuseChangeInput("design_repeat", "List the design once.", "repeated design_id %q", id)
		}
		seen[id] = true
		if disposition == SubmissionGovernanceSkip && strings.TrimSpace(item.Reason) == "" {
			return refuseChangeInput("skip_reason", "Explain why you skipped the design.", "skip reason is required")
		}
		if len(item.Reason) > SubmissionGovernanceReasonMaxBytes {
			return refuseChangeInput("reason_size", fmt.Sprintf("Shorten the reason to at most %d bytes.", SubmissionGovernanceReasonMaxBytes), "reason exceeds %d bytes", SubmissionGovernanceReasonMaxBytes)
		}
	}
	return nil
}

// ValidateSubmissionGovernanceCandidateMembership refuses a disposition whose
// design_id is not a current candidate and names the current candidate IDs
// (req-task-centric-delivery AC-6.2).
func ValidateSubmissionGovernanceCandidateMembership(dispositions []SubmissionGovernanceDisposition, candidates []SubmissionGovernanceCandidate) error {
	allowed := make(map[string]bool, len(candidates))
	ids := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		allowed[candidate.ID] = true
		ids = append(ids, candidate.ID)
	}
	for _, item := range dispositions {
		id := strings.TrimSpace(item.DesignID)
		if !allowed[id] {
			return refuseChangeInput("design_not_candidate", "Use only the current preview candidates.", "governance disposition design_id %q is not a current candidate (candidates: %s)", id, strings.Join(ids, ", "))
		}
	}
	return nil
}

// SubmissionGovernanceSkipReasons maps skip dispositions to their reasons.
func SubmissionGovernanceSkipReasons(dispositions []SubmissionGovernanceDisposition) map[string]string {
	skips := make(map[string]string)
	for _, item := range dispositions {
		if strings.TrimSpace(item.Disposition) != SubmissionGovernanceSkip {
			continue
		}
		skips[strings.TrimSpace(item.DesignID)] = item.Reason
	}
	return skips
}
