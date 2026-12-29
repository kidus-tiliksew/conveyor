package store

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// SubmissionCarryForwardDeltaTarget records a per-seat delta review baseline
// when a previously approved seat must review out-of-scope edits in H_seat..H_cur.
type SubmissionCarryForwardDeltaTarget struct {
	SeatIndex   int    `json:"seat_index"`
	BaselineSHA string `json:"baseline_sha"`
	HeadSHA     string `json:"head_sha"`
}

// SubmissionCarryForwardPlan records the submission-time carry-forward
// decision on pull_request.opened so replayed submissions and round dispatch
// read the same fixed decision.
type SubmissionCarryForwardPlan struct {
	HeadSHA      string                              `json:"head_sha"`
	Reset        bool                                `json:"reset,omitempty"`
	CarriedSeats []core.CarriedSeatApproval          `json:"carried_seats,omitempty"`
	DeltaTargets []SubmissionCarryForwardDeltaTarget `json:"delta_targets,omitempty"`
}

// FixedHeadCarryForwardPlan returns the first recorded carry-forward plan for
// head on pull_request.opened.
func FixedHeadCarryForwardPlan(events []core.Event, head string) (SubmissionCarryForwardPlan, bool) {
	head = strings.TrimSpace(head)
	if head == "" {
		return SubmissionCarryForwardPlan{}, false
	}
	var first *SubmissionCarryForwardPlan
	for _, event := range events {
		if event.Kind != SubmissionComparisonEventKind {
			continue
		}
		var payload struct {
			HeadSHA          string                      `json:"head_sha"`
			CarryForwardPlan *SubmissionCarryForwardPlan `json:"carry_forward_plan"`
		}
		if json.Unmarshal(event.Payload, &payload) == nil && payload.HeadSHA == head && payload.CarryForwardPlan != nil {
			plan := *payload.CarryForwardPlan
			if plan.HeadSHA == "" {
				plan.HeadSHA = head
			}
			// A retry of the head can add a decision that no seat judged. Its
			// reset ends the carried approvals of the first plan.
			if plan.Reset {
				return plan, true
			}
			if first == nil {
				first = &plan
			}
		}
	}
	if first != nil {
		return *first, true
	}
	return SubmissionCarryForwardPlan{}, false
}

// LatestReviewedRoundHead returns the reviewed commit head of the latest
// review.round_completed event (including fail-fast rounds), falling back to
// the latest review round's work order HeadSHA.
func LatestReviewedRoundHead(events []core.Event, orders []core.WorkOrder) string {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind != "review.round_completed" {
			continue
		}
		var payload struct {
			ReviewRound     int    `json:"review_round"`
			ApprovedHeadSHA string `json:"approved_head_sha"`
			Reviews         []struct {
				ReviewedCommitSHA string `json:"reviewed_commit_sha"`
			} `json:"reviews"`
		}
		if json.Unmarshal(events[i].Payload, &payload) != nil || payload.ReviewRound <= 0 {
			continue
		}
		if head := strings.TrimSpace(payload.ApprovedHeadSHA); head != "" {
			return head
		}
		for _, r := range payload.Reviews {
			if head := strings.TrimSpace(r.ReviewedCommitSHA); head != "" {
				return head
			}
		}
	}
	latestRound := 0
	latestHead := ""
	for _, order := range orders {
		if order.Stage == core.StageReview && order.ReviewRound >= latestRound && strings.TrimSpace(order.HeadSHA) != "" {
			latestRound = order.ReviewRound
			latestHead = strings.TrimSpace(order.HeadSHA)
		}
	}
	return latestHead
}

// MergeCoveredPaths returns a sorted, deduplicated union of existing and added
// repository-relative paths.
func MergeCoveredPaths(existing, added []string) []string {
	if len(existing) == 0 && len(added) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(existing)+len(added))
	for _, p := range existing {
		norm := NormalizeChangedDiffPath(p)
		if norm != "" {
			seen[norm] = struct{}{}
		}
	}
	for _, p := range added {
		norm := NormalizeChangedDiffPath(p)
		if norm != "" {
			seen[norm] = struct{}{}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// CheckReviewRoundCarriedSeats revalidates carried-forward seat approvals
// inside the round-building transaction against the opened orders and stored
// per-seat coverage rows (AC-16.2).
func CheckReviewRoundCarriedSeats(want ReviewRoundSeatResolution, orders []core.WorkOrder, coverage []core.SeatApprovalCoverage) error {
	if len(want.CarriedSeats) == 0 {
		return nil
	}
	invalid := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrReviewRoundSeatsInvalid}, args...)...)
	}
	openedSeats := make(map[int]struct{}, len(orders))
	for _, order := range orders {
		if order.ReviewSeat > 0 {
			openedSeats[order.ReviewSeat] = struct{}{}
		}
	}
	covBySeat := make(map[int]core.SeatApprovalCoverage, len(coverage))
	for _, c := range coverage {
		covBySeat[c.SeatIndex] = c
	}
	seenCarried := make(map[int]struct{}, len(want.CarriedSeats))
	for _, cs := range want.CarriedSeats {
		if cs.SeatIndex < 1 || cs.SeatIndex > want.SeatCount {
			return invalid("carried seat %d is outside 1..%d", cs.SeatIndex, want.SeatCount)
		}
		if _, dup := seenCarried[cs.SeatIndex]; dup {
			return invalid("duplicate carried seat %d", cs.SeatIndex)
		}
		seenCarried[cs.SeatIndex] = struct{}{}
		if _, opened := openedSeats[cs.SeatIndex]; opened {
			return invalid("carried seat %d overlaps with an opened seat order", cs.SeatIndex)
		}
		if strings.TrimSpace(cs.ApprovedHeadSHA) == "" {
			return invalid("carried seat %d is missing approved_head_sha", cs.SeatIndex)
		}
		cov, ok := covBySeat[cs.SeatIndex]
		if !ok {
			return invalid("carried seat %d has no stored approval coverage", cs.SeatIndex)
		}
		if cov.ApprovedHeadSHA != cs.ApprovedHeadSHA {
			return invalid("carried seat %d approved head %s does not match stored coverage %s", cs.SeatIndex, cs.ApprovedHeadSHA, cov.ApprovedHeadSHA)
		}
		if cs.CarriedFromRound > 0 && cov.ReviewRound != cs.CarriedFromRound {
			return invalid("carried seat %d round %d does not match stored coverage round %d", cs.SeatIndex, cs.CarriedFromRound, cov.ReviewRound)
		}
	}
	return nil
}

// ValidateCarriedSeatsForCompletion verifies that every carried-without-order
// seat in a settling round still holds matching approval coverage.
func ValidateCarriedSeatsForCompletion(carried []core.CarriedSeatApproval, coverage []core.SeatApprovalCoverage) error {
	if len(carried) == 0 {
		return nil
	}
	covBySeat := make(map[int]core.SeatApprovalCoverage, len(coverage))
	for _, c := range coverage {
		covBySeat[c.SeatIndex] = c
	}
	for _, cs := range carried {
		cov, ok := covBySeat[cs.SeatIndex]
		if !ok || cov.ApprovedHeadSHA == "" || cov.ApprovedHeadSHA != cs.ApprovedHeadSHA {
			return fmt.Errorf("carried seat %d coverage %s is no longer valid", cs.SeatIndex, cs.ApprovedHeadSHA)
		}
	}
	return nil
}

func (m *memory) ListSeatApprovalCoverage(ctx context.Context, taskID string) ([]core.SeatApprovalCoverage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	task, ok := m.tasks[taskID]
	if !ok {
		return []core.SeatApprovalCoverage{}, nil
	}
	if selected, scoped := WorkspaceFromContext(ctx); scoped && selected != "" && task.Workspace != selected {
		return []core.SeatApprovalCoverage{}, nil
	}
	return m.listSeatApprovalCoverageLocked(task.Workspace, taskID), nil
}

func (m *memory) listSeatApprovalCoverageLocked(workspace, taskID string) []core.SeatApprovalCoverage {
	bySeat := m.seatCoverage[memoryScopedKey{workspace: workspace, id: taskID}]
	if len(bySeat) == 0 {
		return []core.SeatApprovalCoverage{}
	}
	out := make([]core.SeatApprovalCoverage, 0, len(bySeat))
	for _, cov := range bySeat {
		copied := cov
		copied.CoveredPaths = append([]string(nil), cov.CoveredPaths...)
		out = append(out, copied)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SeatIndex < out[j].SeatIndex })
	return out
}

func (m *memory) upsertSeatApprovalCoverageLocked(workspace string, cov core.SeatApprovalCoverage, isDelta bool) {
	if m.seatCoverage == nil {
		m.seatCoverage = map[memoryScopedKey]map[int]core.SeatApprovalCoverage{}
	}
	key := memoryScopedKey{workspace: workspace, id: cov.TaskID}
	if m.seatCoverage[key] == nil {
		m.seatCoverage[key] = map[int]core.SeatApprovalCoverage{}
	}
	if isDelta {
		if existing, ok := m.seatCoverage[key][cov.SeatIndex]; ok {
			cov.CoveredPaths = MergeCoveredPaths(existing.CoveredPaths, cov.CoveredPaths)
		} else {
			cov.CoveredPaths = MergeCoveredPaths(nil, cov.CoveredPaths)
		}
	} else {
		cov.CoveredPaths = MergeCoveredPaths(nil, cov.CoveredPaths)
	}
	cov.WorkspaceID = workspace
	m.seatCoverage[key][cov.SeatIndex] = cov
}

func (m *memory) deleteSeatApprovalCoverageLocked(workspace, taskID string, seatIndex int) {
	key := memoryScopedKey{workspace: workspace, id: taskID}
	if bySeat := m.seatCoverage[key]; bySeat != nil {
		delete(bySeat, seatIndex)
	}
}

func (m *memory) clearSeatApprovalCoverageLocked(workspace, taskID string) {
	delete(m.seatCoverage, memoryScopedKey{workspace: workspace, id: taskID})
}
