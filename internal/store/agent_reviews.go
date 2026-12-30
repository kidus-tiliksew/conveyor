package store

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
)

// The approving agent reviews of a head. The merge policy, the approve route,
// and the next action all count with ApprovingAgentReviewsAt, so none of them
// accepts an approval that another one refuses.

// AgentReviewEvidenceKinds are the event kinds that ApprovingAgentReviewsAt
// and LatestReviewedHead read.
var AgentReviewEvidenceKinds = []string{
	reviewRoundCompletedKind, reviewCompletedKind, refreshSkippedKind,
	polishFastClosedKind, bouncedKind,
}

const (
	reviewRoundCompletedKind = "review.round_completed"
	reviewCompletedKind      = "review.completed"
	refreshSkippedKind       = "review.refresh_skipped"
	polishFastClosedKind     = "review.advisory_polish_fast_closed"
	bouncedKind              = "pipeline.bounced"
)

// AgentReviewEvidenceStore reads the review evidence of several tasks at once.
type AgentReviewEvidenceStore interface {
	// ListAgentReviewEvidence returns, for each requested workspace task, the
	// events SelectAgentReviewEvidence selects from its full history, in
	// (at, id) order. Tasks without one are absent.
	ListAgentReviewEvidence(ctx context.Context, taskIDs []string) (map[string][]core.Event, error)
}

// RequiredAgentReviews is the number of approving agent reviews that an
// enforcing task needs. It is at least one, because no head merges unreviewed.
func RequiredAgentReviews(requirements riskpolicy.Requirements) int {
	return max(requirements.AgentReviews, 1)
}

// ApprovingAgentReviewsAt counts the approving seats of the latest settled
// review round when that round approved head, and 0 otherwise: a round that
// requested changes, or approved another head, leaves head without review.
//
// A proven clean rebase moves an approval to a head that no round reviewed.
// Its review.refresh_skipped event names both heads, and the count follows
// such events back, newest first, to the round that approved the first head of
// the chain. The chain must be unbroken: an event for another head, a
// malformed one, or any bounce or other skip after the round answers 0. One
// newer than the rebase counts too, because it ends what the rebase carried. A
// skip with any other reason is no evidence. Only the seats of a real round
// are counted, and no human approval is read here, so none carries.
func ApprovingAgentReviewsAt(events []core.Event, head string) int {
	if head == "" {
		return 0
	}
	followed, broken := false, false
	for i := len(events) - 1; i >= 0; i-- {
		switch events[i].Kind {
		case refreshSkippedKind:
			var skip struct {
				Reason       string `json:"reason_code"`
				ApprovedHead string `json:"approved_head"`
				NewHead      string `json:"new_head"`
			}
			if json.Unmarshal(events[i].Payload, &skip) != nil {
				return 0
			}
			if skip.Reason != RefreshReasonCleanRebase {
				if followed {
					return 0
				}
				broken = true
				continue
			}
			if broken || skip.NewHead != head || skip.ApprovedHead == "" || skip.ApprovedHead == head {
				return 0
			}
			head, followed = skip.ApprovedHead, true
		case polishFastClosedKind:
			var closed struct {
				BaselineSHA string `json:"baseline_sha"`
				HeadSHA     string `json:"head_sha"`
			}
			if json.Unmarshal(events[i].Payload, &closed) != nil {
				return 0
			}
			if broken || closed.HeadSHA != head || closed.BaselineSHA == "" {
				return 0
			}
			head, followed = closed.BaselineSHA, true
		case bouncedKind:
			if followed {
				return 0
			}
			broken = true
		case reviewRoundCompletedKind:
			var round struct {
				Verdict         string `json:"verdict"`
				ApprovedHeadSHA string `json:"approved_head_sha"`
				Reviews         []struct {
					ReviewSeat        int    `json:"review_seat"`
					Verdict           string `json:"verdict"`
					ReviewedCommitSHA string `json:"reviewed_commit_sha"`
				} `json:"reviews"`
				CarriedSeats []struct {
					SeatIndex       int    `json:"seat_index"`
					ApprovedHeadSHA string `json:"approved_head_sha"`
				} `json:"carried_seats"`
			}
			if json.Unmarshal(events[i].Payload, &round) != nil || round.Verdict != "approve" || round.ApprovedHeadSHA != head {
				return 0
			}
			count := 0
			countedSeats := make(map[int]bool, len(round.Reviews)+len(round.CarriedSeats))
			for _, review := range round.Reviews {
				if review.Verdict == "approve" && (review.ReviewedCommitSHA == "" || review.ReviewedCommitSHA == head) {
					count++
					if review.ReviewSeat > 0 {
						countedSeats[review.ReviewSeat] = true
					}
				}
			}
			for _, cs := range round.CarriedSeats {
				if cs.SeatIndex < 1 || strings.TrimSpace(cs.ApprovedHeadSHA) == "" || countedSeats[cs.SeatIndex] {
					continue
				}
				countedSeats[cs.SeatIndex] = true
				count++
			}
			return count
		}
	}
	return 0
}

// LatestReviewedHead is the commit that the latest recorded review names, or
// empty when no review names one.
func LatestReviewedHead(events []core.Event) string {
	for i := len(events) - 1; i >= 0; i-- {
		if head := reviewEventHead(events[i]); head != "" {
			return head
		}
	}
	return ""
}

func reviewEventHead(event core.Event) string {
	if event.Kind != reviewRoundCompletedKind && event.Kind != reviewCompletedKind {
		return ""
	}
	var payload struct {
		ApprovedHeadSHA   string `json:"approved_head_sha"`
		ReviewedCommitSHA string `json:"reviewed_commit_sha"`
	}
	if json.Unmarshal(event.Payload, &payload) != nil {
		return ""
	}
	if payload.ApprovedHeadSHA != "" {
		return payload.ApprovedHeadSHA
	}
	return payload.ReviewedCommitSHA
}

// SelectAgentReviewEvidence keeps, from a task's history in (at, id) order,
// the latest settled round, the later events that can move or end its
// approval, and the latest review event that names a head. Both folds above
// stop inside that selection, so they answer the same over it as over the full
// history. Each payload keeps only the fields the folds read, because a round
// also holds every seat's review text. The volatile backend reads this, and
// the durable backends select and project the same rows in SQL.
func SelectAgentReviewEvidence(events []core.Event) []core.Event {
	round, named := -1, -1
	for i := len(events) - 1; i >= 0 && (round < 0 || named < 0); i-- {
		if round < 0 && events[i].Kind == reviewRoundCompletedKind {
			round = i
		}
		if named < 0 && reviewEventHead(events[i]) != "" {
			named = i
		}
	}
	var out []core.Event
	for i, event := range events {
		inTail := round >= 0 && i >= round && event.Kind != reviewCompletedKind && slices.Contains(AgentReviewEvidenceKinds, event.Kind)
		if inTail || i == named {
			event.Payload = projectAgentReviewPayload(event.Kind, event.Payload)
			out = append(out, event)
		}
	}
	return out
}

// Fixed stand-ins for a value of the wrong JSON type. Each one fails the
// folds' decoders as the stored value does, without its text.
const (
	undecodablePayload = `[]`
	undecodableField   = `true`
)

func projectAgentReviewPayload(kind string, payload json.RawMessage) json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(payload, &fields) != nil {
		return json.RawMessage(undecodablePayload)
	}
	if fields == nil {
		return json.RawMessage(`null`)
	}
	switch kind {
	case refreshSkippedKind:
		return keepJSONFields(fields, "reason_code", "approved_head", "new_head")
	case polishFastClosedKind:
		return keepJSONFields(fields, "baseline_sha", "head_sha")
	case reviewCompletedKind:
		return keepJSONFields(fields, "approved_head_sha", "reviewed_commit_sha")
	case reviewRoundCompletedKind:
		fields["reviews"] = projectJSONArray(fields["reviews"], "review_seat", "verdict", "reviewed_commit_sha")
		fields["carried_seats"] = projectJSONArray(fields["carried_seats"], "seat_index", "approved_head_sha")
		return keepJSONFields(fields, "verdict", "approved_head_sha", "reviewed_commit_sha", "reviews", "carried_seats")
	default:
		return json.RawMessage(`{}`)
	}
}

func keepJSONFields(fields map[string]json.RawMessage, keys ...string) json.RawMessage {
	kept := make(map[string]json.RawMessage, len(keys))
	for _, key := range keys {
		kept[key] = json.RawMessage(`null`)
		if value, ok := fields[key]; ok && len(value) > 0 {
			kept[key] = value
		}
	}
	return core.JSONPayload(kept)
}

func projectJSONArray(raw json.RawMessage, keys ...string) json.RawMessage {
	if len(raw) == 0 || string(raw) == "null" {
		return json.RawMessage(`null`)
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return json.RawMessage(undecodableField)
	}
	out := make([]json.RawMessage, len(items))
	for i, item := range items {
		var fields map[string]json.RawMessage
		switch {
		case json.Unmarshal(item, &fields) != nil:
			out[i] = json.RawMessage(undecodableField)
		case fields == nil:
			out[i] = json.RawMessage(`null`)
		default:
			out[i] = keepJSONFields(fields, keys...)
		}
	}
	return core.JSONPayload(out)
}

func (m *memory) ListAgentReviewEvidence(ctx context.Context, taskIDs []string) (map[string][]core.Event, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace, scoped := WorkspaceFromContext(ctx)
	out := map[string][]core.Event{}
	for _, id := range taskIDs {
		task, ok := m.tasks[id]
		if !ok || (scoped && workspace != "" && task.Workspace != workspace) {
			continue
		}
		if events := SelectAgentReviewEvidence(m.sortedEventsLocked(id)); len(events) > 0 {
			out[id] = events
		}
	}
	return out, nil
}

// ApproveRefusalStore is what the approve refusal reads.
type ApproveRefusalStore interface {
	AgentReviewEvidenceStore
	ListNextActionHistory(ctx context.Context, taskIDs []string) (map[string]NextActionHistory, error)
	ListRiskRatingsForTasks(ctx context.Context, taskIDs []string) (map[string][]core.RiskRating, error)
}

// readAgentReviewCounts counts the required and recorded agent approvals of
// each enforcing task that waits at a bounce limit review reached. Every other
// task is absent and costs no read. The requirement comes from the ratings
// stored now, so a raised tier counts at once. Each workspace costs two reads,
// whatever the number of its tasks. A failed read is an error, because an
// absent count would admit an approve that the merge policy refuses.
func readAgentReviewCounts(ctx context.Context, st ApproveRefusalStore, tasks []core.Task, histories map[string]NextActionHistory) (map[string]core.AgentReviewCount, error) {
	out := map[string]core.AgentReviewCount{}
	byWorkspace := map[string][]core.Task{}
	for _, task := range tasks {
		if task.State != core.TaskAwaiting || task.GateKind != core.GateKindReviewBounceLimit ||
			!task.SetupContract.Risk.Enforcing() || !core.ReviewSourcedBounceLimit(histories[task.ID].GateSource) {
			continue
		}
		workspaceID := task.Workspace
		if workspaceID == "" {
			workspaceID, _ = WorkspaceFromContext(ctx)
		}
		byWorkspace[workspaceID] = append(byWorkspace[workspaceID], task)
	}
	workspaces := make([]string, 0, len(byWorkspace))
	for workspaceID := range byWorkspace {
		workspaces = append(workspaces, workspaceID)
	}
	sort.Strings(workspaces)
	for _, workspaceID := range workspaces {
		scoped := ctx
		if workspaceID != "" {
			scoped = WithWorkspace(ctx, workspaceID)
		}
		group := byWorkspace[workspaceID]
		ids := make([]string, len(group))
		for i, task := range group {
			ids[i] = task.ID
		}
		ratings, err := st.ListRiskRatingsForTasks(scoped, ids)
		if err != nil {
			return nil, err
		}
		evidence, err := st.ListAgentReviewEvidence(scoped, ids)
		if err != nil {
			return nil, err
		}
		for _, task := range group {
			requirements, _, _ := EnforcedRiskRequirements(task, ratings[task.ID])
			head := strings.TrimSpace(task.ReviewedHeadSHA)
			if head == "" {
				head = LatestReviewedHead(evidence[task.ID])
			}
			out[task.ID] = core.AgentReviewCount{
				Required: RequiredAgentReviews(requirements),
				Recorded: ApprovingAgentReviewsAt(evidence[task.ID], head),
			}
		}
	}
	return out, nil
}
