package store

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// FreshVerificationAttemptReader checks whether a task has a succeeded
// verification attempt on headSHA under the implement order's governing
// authority pins since the given time.
type FreshVerificationAttemptReader interface {
	HasFreshVerificationAttempt(ctx context.Context, task core.Task, order core.WorkOrder, headSHA string, since time.Time) (bool, error)
}

// FindingDisputeEscalatedEventKind is recorded when an implementation work
// order escalates a rejected head to an operator finding-dispute gate instead
// of opening another identical review round.
const FindingDisputeEscalatedEventKind = "work_order.finding_dispute_escalated"

// DisputeEscalation carries the optional finding-dispute escalation details
// submitted with an implementation work order.
type DisputeEscalation struct {
	HeadSHA     string `json:"head_sha"`
	Rationale   string `json:"rationale"`
	ReviewRound int    `json:"review_round,omitempty"`
}

// RejectedSubmission describes the latest unresolved changes-requested
// rejection following the previous implementation submission.
type RejectedSubmission struct {
	HeadSHA        string
	ReasonCode     string
	AuthorityDrift bool
	ReviewRound    int
	At             time.Time
}

// RejectedSubmissionHead inspects task events in chronological order and
// returns the just-rejected head commit when the latest cycle ended in a
// changes_requested bounce (or finding-dispute escalation) without a newer
// implementation submission or review approval.
func RejectedSubmissionHead(events []core.Event) (RejectedSubmission, bool) {
	var (
		lastPRHead      string
		current         RejectedSubmission
		active          bool
		submittedOrders = make(map[string]bool)
	)
	for _, event := range events {
		switch event.Kind {
		case SubmissionComparisonEventKind:
			var opened struct {
				HeadSHA string `json:"head_sha"`
			}
			if json.Unmarshal(event.Payload, &opened) == nil {
				if head := strings.TrimSpace(opened.HeadSHA); head != "" {
					lastPRHead = head
				}
			}
		case "work_order.updated":
			var order struct {
				ID    string              `json:"id"`
				Stage core.Stage          `json:"stage"`
				State core.WorkOrderState `json:"state"`
			}
			if json.Unmarshal(event.Payload, &order) == nil && order.Stage == core.StageImplement {
				id := strings.TrimSpace(order.ID)
				if order.State == core.WorkOrderSubmitted {
					// Late usage telemetry snapshots emit work_order.updated
					// for an already-submitted order and must not clear an
					// active rejection.
					if id != "" && submittedOrders[id] {
						continue
					}
					if id != "" {
						submittedOrders[id] = true
					}
					active = false
					current = RejectedSubmission{}
				} else if id != "" {
					delete(submittedOrders, id)
				}
			}
		case "review.round_completed":
			var round struct {
				Verdict        string `json:"verdict"`
				ReasonCode     string `json:"reason_code"`
				AuthorityDrift bool   `json:"authority_drift"`
				ReviewRound    int    `json:"review_round"`
				Reviews        []struct {
					Verdict           string `json:"verdict"`
					ReasonCode        string `json:"reason_code"`
					AuthorityDrift    bool   `json:"authority_drift"`
					ReviewedCommitSHA string `json:"reviewed_commit_sha"`
				} `json:"reviews"`
			}
			if json.Unmarshal(event.Payload, &round) != nil {
				continue
			}
			switch round.Verdict {
			case "changes_requested":
				reasonCode := strings.TrimSpace(round.ReasonCode)
				if reasonCode == "review_head_mismatch" {
					continue
				}
				authorityDrift := round.AuthorityDrift || reasonCode == VerificationCodeReviewAuthorityDrift
				for _, review := range round.Reviews {
					if strings.TrimSpace(review.Verdict) != "changes_requested" {
						continue
					}
					if review.AuthorityDrift || strings.TrimSpace(review.ReasonCode) == VerificationCodeReviewAuthorityDrift {
						authorityDrift = true
						break
					}
				}
				active = true
				current = RejectedSubmission{
					ReasonCode:     reasonCode,
					AuthorityDrift: authorityDrift,
					ReviewRound:    round.ReviewRound,
					At:             event.At,
				}
				head := ""
				consistent := true
				for _, review := range round.Reviews {
					c := strings.TrimSpace(review.ReviewedCommitSHA)
					if c == "" {
						continue
					}
					if head == "" {
						head = c
					} else if head != c {
						consistent = false
					}
				}
				if consistent && head != "" {
					current.HeadSHA = head
				} else {
					current.HeadSHA = lastPRHead
				}
			case "approve":
				active = false
				current = RejectedSubmission{}
			}
		case "pipeline.bounced":
			var bounced struct {
				From        string `json:"from"`
				ReasonCode  string `json:"reason_code"`
				Source      string `json:"source"`
				ReviewRound int    `json:"review_round"`
			}
			if json.Unmarshal(event.Payload, &bounced) != nil {
				continue
			}
			source := strings.TrimSpace(bounced.Source)
			reasonCode := strings.TrimSpace(bounced.ReasonCode)
			if source == "verification" || reasonCode == "review_head_mismatch" {
				continue
			}
			if bounced.From == "review" || source == "mcp-review" || source == UserRequestChangesSource {
				active = true
				if current.ReasonCode == "" {
					current.ReasonCode = reasonCode
				}
				if reasonCode == VerificationCodeReviewAuthorityDrift {
					current.AuthorityDrift = true
				}
				if current.ReviewRound == 0 && bounced.ReviewRound > 0 {
					current.ReviewRound = bounced.ReviewRound
				}
				if current.HeadSHA == "" {
					current.HeadSHA = lastPRHead
				}
				if current.At.IsZero() {
					current.At = event.At
				}
			}
		case FindingDisputeEscalatedEventKind:
			var escalated struct {
				HeadSHA     string `json:"head_sha"`
				ReviewRound int    `json:"review_round"`
			}
			if json.Unmarshal(event.Payload, &escalated) == nil {
				if head := strings.TrimSpace(escalated.HeadSHA); head != "" {
					active = true
					current.HeadSHA = head
					if escalated.ReviewRound > 0 {
						current.ReviewRound = escalated.ReviewRound
					}
					if current.At.IsZero() {
						current.At = event.At
					}
				}
			}
		}
	}
	if !active || strings.TrimSpace(current.HeadSHA) == "" {
		return RejectedSubmission{}, false
	}
	return current, true
}

// HasFreshVerificationAttempt reports whether rows contain a succeeded
// verification attempt on headSHA whose context matches the current implement
// order's governing authority pins and ran after since (or belongs to order).
func HasFreshVerificationAttempt(task core.Task, order core.WorkOrder, headSHA string, since time.Time, rows []VerificationRow) bool {
	headSHA = strings.TrimSpace(headSHA)
	if headSHA == "" {
		return false
	}
	wantPins := verificationOrderPins(order)
	matchingContexts := map[string]VerificationContext{}
	for _, row := range rows {
		if row.Table != "verification_contexts" || row.TaskID != task.ID {
			continue
		}
		vc := verificationDecode[VerificationContext](row)
		if !verificationEqual(wantPins, sortedVerificationPins(vc.GoverningPins)) {
			continue
		}
		hasHead := false
		for _, rev := range vc.Revisions {
			if rev.Repository == task.Repo && rev.SHA == headSHA {
				hasHead = true
				break
			}
		}
		if hasHead {
			matchingContexts[vc.ID] = vc
		}
	}
	if len(matchingContexts) == 0 {
		return false
	}
	for _, row := range rows {
		if row.Table != "verification_attempts" || row.TaskID != task.ID {
			continue
		}
		attempt := verificationDecode[VerificationAttempt](row)
		if attempt.State != "succeeded" {
			continue
		}
		vc, ok := matchingContexts[attempt.ContextID]
		if !ok {
			continue
		}
		if vc.WorkOrderID == order.ID || since.IsZero() {
			return true
		}
		if attempt.EndedAt != nil && !attempt.EndedAt.Before(since) {
			return true
		}
		if !attempt.StartedAt.Before(since) {
			return true
		}
	}
	return false
}
