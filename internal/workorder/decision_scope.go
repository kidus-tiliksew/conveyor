package workorder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// decisionScopeForOrder lists the decisions that govern the order's task. A
// review or verification reads the requirements and decisions that its claim
// fixed, and any other order reads the current ones. The list never joins the
// claim's saved citations.
func (s *Service) decisionScopeForOrder(ctx context.Context, cfg *config.Config, order core.WorkOrder, task core.Task, events []core.Event,
	served []core.ServedRequirementContext, governance *core.GovernanceSnapshot, plan *core.SpecVersion, review reviewMaterial) (*core.DecisionScope, error) {
	subject := core.DecisionScopeSubject{Repository: task.Repo, RequirementIDs: servedRequirementIDs(served),
		Paths: core.DeclaredScopePaths(task.Title + "\n" + task.Body)}
	if plan != nil {
		subject.Paths = subject.Paths.Merge(core.DeclaredScopePaths(core.PlanFilesSection(plan.Content)))
	}
	changed, incomplete, err := s.wholeChangePaths(ctx, cfg, order, task, events, review)
	if err != nil {
		return nil, err
	}
	subject.Paths = subject.Paths.Merge(core.DecisionScopePaths{Files: changed})
	var decisions []core.Decision
	if governance != nil {
		decisions = governance.Decisions
	} else if decisions, err = s.Store.ListDecisions(ctx); err != nil {
		return nil, fmt.Errorf("read the decisions of task %s: %w", task.ID, err)
	}
	scope := &core.DecisionScope{Complete: incomplete == "", IncompleteReason: incomplete, DecisionListNote: core.ClaimDecisionReadNote}
	scope.Matches, scope.OmittedDecisionCount = core.SelectDecisionScope(decisions, subject)
	return scope, nil
}

// servedRequirementIDs are the requirements that the order delivers: the ones
// that the task serves directly and their parents up to each root. The caller
// already resolved them, so a fixed set never mixes with a later move.
func servedRequirementIDs(served []core.ServedRequirementContext) []string {
	ids := make([]string, 0, len(served))
	for _, requirement := range served {
		ids = append(ids, requirement.ID)
	}
	return ids
}

// wholeChangePaths returns every path that the task's recorded change touches,
// from its base commit to the order's head. A later review can read a smaller
// comparison, and this list still covers the earlier commits. A change that
// cannot be read gives a reason in place of a short list.
func (s *Service) wholeChangePaths(ctx context.Context, cfg *config.Config, order core.WorkOrder, task core.Task, events []core.Event, review reviewMaterial) (paths []string, incomplete string, err error) {
	base, head, recorded := wholeChangeComparison(order, task, events)
	if head == "" {
		return nil, "", nil
	}
	if !recorded {
		return nil, "Conveyor has no recorded base commit for the change at commit " + head + ", so decisions that govern only its changed files can be missing.", nil
	}
	diff := review.diff
	if review.comparison == nil || review.comparison.BaselineSHA != base || review.comparison.HeadSHA != head {
		repo, ok := config.Repo{}, false
		if cfg != nil {
			repo, ok = cfg.Repo(task.Repo)
		}
		if !ok || repo.GitHub == "" {
			return nil, "The repository has no GitHub connection, so decisions that govern only the changed files can be missing.", nil
		}
		diff, err = s.boundedReviewDiff(ctx, repo.GitHub, dispatch.ReviewComparison{Source: dispatch.ReviewComparisonSourceGitHub, BaselineSHA: base, HeadSHA: head, Scope: config.RefreshReviewFull})
		switch {
		case err == nil:
		case ctx.Err() != nil || errors.Is(err, store.ErrBackendOperation):
			return nil, "", fmt.Errorf("read the whole change of task %s: %w", task.ID, err)
		case errors.Is(err, errReviewDiffTooLarge):
			return nil, "The whole change is larger than the 25 MiB limit, so decisions that govern only its changed files can be missing.", nil
		default:
			s.logf("work_order_decision_scope work_order_id=%s base=%s head=%s error=%q", order.ID, base, head, err)
			return nil, "Conveyor could not read the whole change from GitHub, so decisions that govern only its changed files can be missing. Read the work order again to retry.", nil
		}
	}
	paths, ok := changedPathsOf(diff)
	if !ok {
		return nil, "Conveyor could not read the file names in the whole change, so decisions that govern only its changed files can be missing.", nil
	}
	return paths, "", nil
}

// changedPathsOf reads each file's current name, its earlier name after a
// rename, and the name of a deleted file. It answers false when the text holds
// a file without a readable name.
func changedPathsOf(diff string) ([]string, bool) {
	entries := parseDiffEntries(diff)
	if len(entries) == 0 {
		return nil, strings.TrimSpace(diff) == ""
	}
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.summary.Path == "" || (entry.summary.Kind == "renamed" && entry.summary.PreviousPath == "") {
			return nil, false
		}
		paths = append(paths, entry.summary.Path)
		if entry.summary.Kind == "renamed" {
			paths = append(paths, entry.summary.PreviousPath)
		}
	}
	return paths, true
}

// wholeChangeComparison returns the base commit that the submission of the
// order's head recorded, and that head. An order that fixed a head keeps it
// when a newer submission exists. An approved branch can move without a
// submission, and the events that record each move lead back to the submitted
// head and its base. The head is empty before the task's first submission.
func wholeChangeComparison(order core.WorkOrder, task core.Task, events []core.Event) (base, head string, recorded bool) {
	head = order.HeadSHA
	if head == "" {
		head = core.VerifyStageHead(task)
	}
	if head == "" {
		return store.RecordedSubmissionComparison(events)
	}
	for at, seen := head, map[string]bool{}; at != "" && !seen[at]; {
		seen[at] = true
		if base, ok := recordedBase(events, at); ok {
			return base, head, true
		}
		previous := headBeforeRefresh(events, at)
		if previous == "" && at == head && order.ReviewKind == "refresh" {
			previous = order.BaselineSHA
		}
		at = previous
	}
	return "", head, false
}

// recordedBase returns the base commit of the newest submission of head.
func recordedBase(events []core.Event, head string) (string, bool) {
	for i := len(events) - 1; i >= 0; i-- {
		if base, recorded, ok := store.RecordedSubmissionComparison(events[i : i+1]); ok && recorded == head {
			return base, true
		}
	}
	return "", false
}

// headBeforeRefresh returns the reviewed head that a branch update replaced
// with head.
func headBeforeRefresh(events []core.Event, head string) string {
	for i := len(events) - 1; i >= 0; i-- {
		switch events[i].Kind {
		case "approval.stale", "review.refresh_head_advanced", "review.refresh_skipped":
		default:
			continue
		}
		var move struct {
			From string `json:"approved_head"`
			To   string `json:"new_head"`
		}
		if json.Unmarshal(events[i].Payload, &move) == nil && move.To == head && move.From != "" && move.From != head {
			return move.From
		}
	}
	return ""
}
