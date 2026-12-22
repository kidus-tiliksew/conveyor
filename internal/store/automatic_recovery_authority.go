package store

import (
	"encoding/json"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
)

// AuthorityConfirmedRecoveryReason is the event reason of the answered
// authority-conflict recovery (feature-bounded-automatic-recovery AR-3a).
const AuthorityConfirmedRecoveryReason = "authority_confirmed"

// AuthorityDocument is one cited document's authority snapshot, read under the
// backend's document lock. Found is false for a missing or archived document.
// PendingVersions counts unconfirmed System Design versions that are not
// dismissed, or unconfirmed requirement versions above the current version
// that are not retired, from every origin (req-260820-394cac AC-4.2).
type AuthorityDocument struct {
	ID              string
	Kind            string
	Found           bool
	CurrentVersion  int
	PendingVersions int
}

// CitedAuthority is every cited item as the order clock read it under the
// backend's locks: documents by ID, and decisions by ID with the decisions
// that replaced them and those proposed to replace them (DEC-199).
type CitedAuthority struct {
	Documents map[string]AuthorityDocument
	Decisions map[string]core.Decision
}

// AnsweredAuthorityCitation records one citation and what answered it in the
// recovery event: the confirmed version of a document, or the confirmed
// decision that replaced a cited decision. Exactly one of the two forms is
// set.
type AnsweredAuthorityCitation struct {
	DocumentID           string `json:"document_id"`
	DocumentKind         string `json:"document_kind,omitempty"`
	CitedVersion         int    `json:"cited_version,omitempty"`
	ConfirmedVersion     int    `json:"confirmed_version,omitempty"`
	ConfirmedSuccessorID string `json:"confirmed_successor_id,omitempty"`
}

// AnsweredAuthorityRecovery is the pure AR-3a decision for one order.
type AnsweredAuthorityRecovery struct {
	Recover   bool
	RequestID string
	Direction string
	Citations []AnsweredAuthorityCitation
}

// AnsweredAuthorityCandidate holds every AR-3a condition that needs no
// document read. Callers fill order.RecoveryRefusal from
// WorkOrderRecoveryRefusal first (req-bounded-automatic-recovery AC-2.2).
func AnsweredAuthorityCandidate(task core.Task, order core.WorkOrder) bool {
	if task.State != core.TaskQueued && task.State != core.TaskRunning {
		return false
	}
	if order.Stage != core.StageImplement || order.State != core.WorkOrderQueued {
		return false
	}
	if order.LastAttemptOutcome != core.WorkOrderOutcomeReleased ||
		order.LastFailureMessage != core.WorkOrderReleaseReasonOperatorCheckpointReached ||
		!order.RetrySuppressed || order.RetrySuppressionReason != "" || order.LastAttemptID == "" {
		return false
	}
	checkpoint := order.Checkpoint
	if checkpoint == nil || checkpoint.Class != core.WorkOrderCheckpointClassAuthorityConflict ||
		strings.TrimSpace(checkpoint.DecisionRequest) == "" || len(checkpoint.Citations) == 0 || checkpoint.Verification != nil {
		return false
	}
	return order.RecoveryRefusal == ""
}

// AnsweredAuthorityDocumentIDs lists each cited document or decision once, in
// first-citation order.
func AnsweredAuthorityDocumentIDs(order core.WorkOrder) []string {
	if order.Checkpoint == nil {
		return nil
	}
	return nextaction.CitedDocumentIDs(order.Checkpoint.Citations)
}

// DecideAnsweredAuthorityRecovery recovers only when every citation has a
// confirmed answer and no cited item has a pending proposal. A document is
// answered by a confirmed version newer than the cited one, and a decision by
// the confirmed decision that replaced it. Anything else stays released for
// the operator (component-work-orders rule 9; req-260820-394cac REQ-5;
// DEC-199).
func DecideAnsweredAuthorityRecovery(task core.Task, order core.WorkOrder, authority CitedAuthority) AnsweredAuthorityRecovery {
	if !AnsweredAuthorityCandidate(task, order) {
		return AnsweredAuthorityRecovery{}
	}
	facts := nextaction.CitedAuthorityFacts{Documents: make(map[string]nextaction.CitedDocument, len(authority.Documents)), Decisions: authority.Decisions}
	for id, document := range authority.Documents {
		if document.PendingVersions > 0 {
			return AnsweredAuthorityRecovery{}
		}
		if document.Found {
			facts.Documents[id] = nextaction.CitedDocument{CurrentVersion: document.CurrentVersion}
		}
	}
	answer := nextaction.ResolveCitedAuthority(order.Checkpoint.Citations, facts)
	if !answer.Answered {
		return AnsweredAuthorityRecovery{}
	}
	citations := make([]AnsweredAuthorityCitation, len(answer.Citations))
	for i, cited := range answer.Citations {
		citations[i] = AnsweredAuthorityCitation{DocumentID: cited.DocumentID, CitedVersion: order.Checkpoint.Citations[i].CitedVersion, ConfirmedVersion: cited.ConfirmedVersion}
		if cited.Decision {
			citations[i] = AnsweredAuthorityCitation{DocumentID: cited.DocumentID, DocumentKind: "decision", ConfirmedSuccessorID: cited.Successor}
		}
	}
	return AnsweredAuthorityRecovery{
		Recover:   true,
		RequestID: AuthorityConfirmedRequestID(order.ID, order.LastAttemptID),
		Direction: answer.Direction,
		Citations: citations,
	}
}

// AuthorityConfirmedRequestID keys the recovery on the release it answers, so
// a later checkpoint release of the same order recovers independently.
func AuthorityConfirmedRequestID(orderID, attemptID string) string {
	return "authority-confirmed/" + orderID + "/" + attemptID
}

// AuthorityConfirmedEventPayload is the work_order.recovered payload of the
// act (feature-bounded-automatic-recovery AR-3a). The ledger is not named:
// the act does not count against the bound (AC-2.6).
func AuthorityConfirmedEventPayload(workspace string, order core.WorkOrder, decision AnsweredAuthorityRecovery, releaseEventID int64) map[string]any {
	return map[string]any{
		"workspace_id": workspace, "work_order_id": order.ID, "request_id": decision.RequestID,
		"prior_state": core.WorkOrderQueued, "new_state": core.WorkOrderQueued, "prior_outcome": order.LastAttemptOutcome,
		"command": "", "reason": AuthorityConfirmedRecoveryReason, "automatic": true, "direction": decision.Direction,
		"release_attempt_id": order.LastAttemptID, "release_event_id": releaseEventID, "citations": decision.Citations,
	}
}

// ReleaseEventAttemptID reads the attempt a work_order.released payload names.
func ReleaseEventAttemptID(event core.Event) string {
	var payload struct {
		AttemptID string `json:"attempt_id"`
	}
	if json.Unmarshal(event.Payload, &payload) != nil {
		return ""
	}
	return payload.AttemptID
}
