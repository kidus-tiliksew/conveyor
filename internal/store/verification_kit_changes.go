package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

const (
	// VerificationKitChangeHeldEvent records once per change that a task's
	// pull request changes approved kit content.
	VerificationKitChangeHeldEvent = "verification_kit.change_held"
	// VerificationKitChangeApprovedEvent is a person's one decision that lets
	// exactly the named change merge.
	VerificationKitChangeApprovedEvent = "verification_kit.change_approved"
)

// ErrVerificationKitChangeActor refuses an approval by anyone but a person.
var ErrVerificationKitChangeActor = errors.New("only a person can approve a change to an approved verification kit")

// VerificationKitChange binds one difference in approved kit content to the
// exact pull request, commits and approvals that it was read from.
type VerificationKitChange struct {
	WorkspaceID  string `json:"workspace_id"`
	Repository   string `json:"repository"`
	TaskID       string `json:"task_id"`
	PullRequest  int    `json:"pull_request"`
	BaseSHA      string `json:"base_sha"`
	MergeBaseSHA string `json:"merge_base_sha"`
	HeadSHA      string `json:"head_sha"`
	// ApprovalIDs names the scenario approvals and the earlier kit change
	// approvals that protect the changed content.
	ApprovalIDs []string                 `json:"approval_ids"`
	Changes     []verification.KitChange `json:"changes"`
}

// Digest identifies the change. Any other commit, approval or difference has
// another digest, so an approval never covers it.
func (c VerificationKitChange) Digest() string {
	sum := sha256.Sum256(core.JSONPayload(c))
	return hex.EncodeToString(sum[:])
}

// VerificationKitChangeApproval is the recorded decision.
type VerificationKitChangeApproval struct {
	VerificationKitChange
	ChangeDigest string    `json:"change_digest"`
	Reason       string    `json:"reason,omitempty"`
	ApprovedBy   string    `json:"-"`
	ApprovedAt   time.Time `json:"-"`
}

// VerificationKitChangeApprovalEvent builds the audit event of a decision by
// the person in ctx. The store stamps the actor and the time.
func VerificationKitChangeApprovalEvent(ctx context.Context, change VerificationKitChange, reason string) (core.Event, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return core.Event{}, err
	}
	if actor.Role != core.ActorHuman {
		return core.Event{}, ErrVerificationKitChangeActor
	}
	if err := verificationKitText("reason", reason, VerificationKitReasonMax, false); err != nil {
		return core.Event{}, err
	}
	return core.Event{TaskID: change.TaskID, Kind: VerificationKitChangeApprovedEvent, Payload: core.JSONPayload(VerificationKitChangeApproval{VerificationKitChange: change, ChangeDigest: change.Digest(), Reason: reason})}, nil
}

// DecodeVerificationKitChangeApproval reads one decision. It answers nothing
// for an event that a person did not write or whose digest does not match its
// own content.
func DecodeVerificationKitChangeApproval(event core.Event) (VerificationKitChangeApproval, bool) {
	var approval VerificationKitChangeApproval
	if event.Kind != VerificationKitChangeApprovedEvent || event.ActorRole != core.ActorHuman || json.Unmarshal(event.Payload, &approval) != nil {
		return VerificationKitChangeApproval{}, false
	}
	if approval.TaskID != event.TaskID || approval.ChangeDigest != approval.Digest() {
		return VerificationKitChangeApproval{}, false
	}
	approval.ApprovedBy, approval.ApprovedAt = event.ActorID, event.At.UTC()
	return approval, true
}

// VerificationKitChangeApprovalFor finds the decision on exactly this change
// in the task's events.
func VerificationKitChangeApprovalFor(events []core.Event, change VerificationKitChange) (VerificationKitChangeApproval, bool) {
	digest := change.Digest()
	for _, event := range events {
		if approval, ok := DecodeVerificationKitChangeApproval(event); ok && approval.ChangeDigest == digest {
			return approval, true
		}
	}
	return VerificationKitChangeApproval{}, false
}

// VerificationKitChangeRecorded reports whether the hold on this change is
// already on the task's timeline.
func VerificationKitChangeRecorded(events []core.Event, digest string) bool {
	return slices.ContainsFunc(events, func(event core.Event) bool {
		var held struct {
			Digest string `json:"change_digest"`
		}
		return event.Kind == VerificationKitChangeHeldEvent && json.Unmarshal(event.Payload, &held) == nil && held.Digest == digest
	})
}

// MergedKitChange is one decision event with the state of its task.
type MergedKitChange struct {
	Event                      core.Event
	ApprovedHead, ReviewedHead string
}

// MergedKitChangeApprovals keeps the decisions whose task merged the approved
// head. The caller reads merged tasks of the workspace only.
func MergedKitChangeApprovals(repository string, rows []MergedKitChange) []VerificationKitChangeApproval {
	out := []VerificationKitChangeApproval{}
	for _, row := range rows {
		approval, ok := DecodeVerificationKitChangeApproval(row.Event)
		merged := row.ApprovedHead
		if merged == "" {
			merged = row.ReviewedHead
		}
		if ok && approval.Repository == repository && approval.HeadSHA == merged {
			out = append(out, approval)
		}
	}
	return out
}
