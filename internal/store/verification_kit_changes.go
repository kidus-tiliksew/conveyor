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
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

const (
	// VerificationKitChangeHeldEvent records that a task's pull request
	// changes approved kit content. The latest observation counts, so a change
	// that returns after another one is recorded again.
	VerificationKitChangeHeldEvent = "verification_kit.change_held"
	// VerificationKitChangeApprovedEvent is a person's one decision that lets
	// exactly the named change merge.
	VerificationKitChangeApprovedEvent = "verification_kit.change_approved"
	// VerificationKitChangeClearedEvent records that a comparison no longer
	// finds the change that the latest observation named.
	VerificationKitChangeClearedEvent = "verification_kit.change_cleared"
	// VerificationKitChangeUnreadEvent records that a later comparison lacked
	// evidence. It hides the change from the person until a comparison succeeds,
	// and it never says that the change is gone.
	VerificationKitChangeUnreadEvent = "verification_kit.change_unread"
	// VerificationKitChangeRejectedEvent is a person's decision that sent the
	// change back to the agent. It ends the observation, so the same content
	// needs a new one before a person is asked again.
	VerificationKitChangeRejectedEvent = "verification_kit.change_rejected"
)

// VerificationKitChangeEventKinds are the kinds that decide whether a change
// to approved kits waits for a person.
var VerificationKitChangeEventKinds = []string{VerificationKitChangeHeldEvent, VerificationKitChangeClearedEvent, VerificationKitChangeUnreadEvent, VerificationKitChangeApprovedEvent, VerificationKitChangeRejectedEvent}

// ErrVerificationKitChangeActor refuses an approval by anyone but a person.
var ErrVerificationKitChangeActor = errors.New("only a person can decide a change to an approved verification kit")

// ErrVerificationKitChangeNotPending refuses a rejection of a change that does
// not wait for a person any more.
var ErrVerificationKitChangeNotPending = errors.New("the kit change does not wait for a decision")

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

// VerificationKitChangeObservation is the recorded result of one comparison
// that found a change to approved kits.
type VerificationKitChangeObservation struct {
	Repository   string   `json:"repository"`
	PullRequest  int      `json:"pull_request"`
	BaseSHA      string   `json:"base_sha"`
	HeadSHA      string   `json:"head_sha"`
	ChangeDigest string   `json:"change_digest"`
	Kits         []string `json:"kits"`
	Message      string   `json:"message,omitempty"`
}

// StandingVerificationKitChange returns the change that the latest comparison
// found, and nil when that comparison found none or lacked evidence, or when a
// person rejected the change. events are in (at, id) order. A record that lacks a part of its
// identity counts for nothing, because nobody could decide it.
func StandingVerificationKitChange(events []core.Event) *VerificationKitChangeObservation {
	var standing *VerificationKitChangeObservation
	for _, event := range events {
		switch event.Kind {
		case VerificationKitChangeHeldEvent:
			var found VerificationKitChangeObservation
			if json.Unmarshal(event.Payload, &found) != nil || found.PullRequest <= 0 || found.BaseSHA == "" || found.HeadSHA == "" || found.ChangeDigest == "" || len(found.Kits) == 0 {
				continue
			}
			standing = &found
		case VerificationKitChangeClearedEvent, VerificationKitChangeUnreadEvent, VerificationKitChangeRejectedEvent:
			standing = nil
		}
	}
	return standing
}

// VerificationKitChangeRejected reports whether a person's rejection of this
// change still stands. It ends with the next submission, or when a person
// approves the task at the limit gate. A new record of the same change does
// not end it, because Conveyor can compare again before the agent did any
// work. events are in (at, id) order.
func VerificationKitChangeRejected(events []core.Event, digest string) bool {
	rejected := false
	for _, event := range events {
		switch event.Kind {
		case SubmissionComparisonEventKind:
			rejected = false
		case "task.state_changed":
			var change struct {
				To core.TaskState `json:"to"`
			}
			if json.Unmarshal(event.Payload, &change) == nil && change.To == core.TaskApproved {
				rejected = false
			}
		case VerificationKitChangeRejectedEvent:
			var change VerificationKitChangeObservation
			if json.Unmarshal(event.Payload, &change) == nil && change.ChangeDigest == digest {
				rejected = true
			}
		}
	}
	return rejected
}

// PendingVerificationKitChange returns the change that waits for a person at
// the approved head of the task, and nil when none waits. pullRequest is the
// recorded pull request, or 0 when none is recorded. It reads records only. A
// write compares the pull request again before it relies on the answer.
func PendingVerificationKitChange(events []core.Event, task core.Task, pullRequest int) *nextaction.KitChange {
	standing := StandingVerificationKitChange(events)
	if task.State != core.TaskApproved || standing == nil || standing.Repository != task.Repo || standing.HeadSHA != CheckStatusHead(task) || pullRequest > 0 && standing.PullRequest != pullRequest {
		return nil
	}
	for _, event := range events {
		approval, ok := DecodeVerificationKitChangeApproval(event)
		if ok && approval.ChangeDigest == standing.ChangeDigest && approval.HeadSHA == standing.HeadSHA && approval.BaseSHA == standing.BaseSHA && approval.Repository == standing.Repository && approval.PullRequest == standing.PullRequest {
			return nil
		}
	}
	kits := slices.Clone(standing.Kits)
	slices.Sort(kits)
	return &nextaction.KitChange{Kits: slices.Compact(kits), BaseSHA: standing.BaseSHA, HeadSHA: standing.HeadSHA, ChangeDigest: standing.ChangeDigest}
}

// ReadPendingVerificationKitChanges folds the waiting change of each approved
// task in one event read. Any other task is left out.
func ReadPendingVerificationKitChanges(ctx context.Context, st NextActionInputStore, tasks []core.Task, histories map[string]NextActionHistory) (map[string]*nextaction.KitChange, error) {
	out := map[string]*nextaction.KitChange{}
	var ids []string
	for _, task := range tasks {
		if task.State == core.TaskApproved {
			ids = append(ids, task.ID)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	events, err := st.ListVerificationKitChangeEvents(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, task := range tasks {
		if change := PendingVerificationKitChange(events[task.ID], task, histories[task.ID].PullRequest); change != nil {
			out[task.ID] = change
		}
	}
	return out, nil
}

func (m *memory) ListVerificationKitChangeEvents(ctx context.Context, taskIDs []string) (map[string][]core.Event, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace, scoped := WorkspaceFromContext(ctx)
	out := map[string][]core.Event{}
	for _, id := range taskIDs {
		task, ok := m.tasks[id]
		if !ok || (scoped && workspace != "" && task.Workspace != workspace) {
			continue
		}
		if events := m.kitChangeEventsLocked(id); len(events) > 0 {
			out[id] = events
		}
	}
	return out, nil
}

func (m *memory) kitChangeEventsLocked(taskID string) []core.Event {
	return slices.DeleteFunc(m.sortedEventsLocked(taskID), func(event core.Event) bool {
		return !slices.Contains(VerificationKitChangeEventKinds, event.Kind)
	})
}

// PrepareVerificationKitRejection checks a rejection before a backend opens its
// transaction, and returns the person who decides.
func PrepareVerificationKitRejection(ctx context.Context, request taskops.KitChangeRejection) (core.Actor, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return core.Actor{}, err
	}
	if actor.Role != core.ActorHuman {
		return core.Actor{}, ErrVerificationKitChangeActor
	}
	return actor, verificationKitText("reason", request.Reason, VerificationKitReasonMax, true)
}

// PlanVerificationKitRejection decides a rejection from the state that the
// backend read under the task's lock. count and window are the repeat
// corrections so far. The change must still wait at the approved head, so the
// second of two competing decisions writes nothing.
func PlanVerificationKitRejection(task core.Task, events []core.Event, actor core.Actor, request taskops.KitChangeRejection, count, window int) (ChangesRequestedPlan, error) {
	pending := PendingVerificationKitChange(events, task, request.PullRequest)
	if pending == nil || pending.BaseSHA != request.BaseSHA || pending.HeadSHA != request.HeadSHA || pending.ChangeDigest != request.ChangeDigest {
		return ChangesRequestedPlan{}, ErrVerificationKitChangeNotPending
	}
	plan := PlanChangesRequested(ChangesRequestedInput{
		TaskID: task.ID, JobID: request.JobID, ActorID: actor.ID, ActorRole: actor.Role,
		ReasonCode: UserRequestChangesReason, Feedback: request.Reason, Source: UserRequestChangesSource,
		Count: count + 1, Window: window + 1, MaxBounces: request.MaxBounces, ReviewPolicy: FrozenReviewPolicySummaryFor(task.SetupContract),
		Requeue: core.TaskInterventionRejectKitChange, EnforceLimit: true,
	})
	rejected := core.Event{TaskID: task.ID, JobID: request.JobID, Kind: VerificationKitChangeRejectedEvent, ActorID: actor.ID, ActorRole: actor.Role, At: plan.Intervention.At, Payload: core.JSONPayload(map[string]any{
		"repository": task.Repo, "pull_request": request.PullRequest, "base_sha": pending.BaseSHA, "head_sha": pending.HeadSHA, "change_digest": pending.ChangeDigest, "kits": pending.Kits, "reason": request.Reason,
	})}
	plan.Events = append([]core.Event{rejected}, plan.Events...)
	return plan, nil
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
