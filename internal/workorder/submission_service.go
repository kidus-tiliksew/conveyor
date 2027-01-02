package workorder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// submissionPRHeadBackoff is the bounded re-read schedule for a pull request
// whose observed head lags the pushed head: six reads and 3.1 seconds of delay
// at most (component-work-orders).
var submissionPRHeadBackoff = []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond, 1600 * time.Millisecond}

// SubmitForReview admits the exact claimed implement session, or a replay by
// the same session of an order it already submitted at the identical head.
// Every other lifecycle call keeps claimed-only admission. It declares no
// review seat count; SubmitForReviewWithReviewSeats takes one
// (feature-review-seat-minimum RS-4).
func (s *Service) SubmitForReview(ctx context.Context, id, session, headSHA string) (map[string]any, error) {
	return s.SubmitForReviewWithReviewSeats(ctx, id, session, headSHA, nil, nil)
}

// SubmissionOptions carries optional parameters for SubmitForReviewWithOptions.
type SubmissionOptions struct {
	ReviewSeats         *int
	Dispositions        []core.SubmissionGovernanceDisposition
	FindingDispositions []core.FindingDisposition
	DisputeEscalation   bool
	DisputeRationale    string
	// Decisions are the pending decisions that the session records with its
	// change.
	Decisions []core.Decision
	// SubmissionNotes is the implementer's optional review handoff text. It
	// is stored with the accepted submission and delivered to the review
	// and head-risk orders of the submitted head. A replay at the recorded
	// head keeps the notes the first submission recorded.
	SubmissionNotes string
}

// SubmitForReviewWithReviewSeats is SubmitForReview with an optional declared
// review seat count and optional governance dispositions; nil declares none
// (feature-review-seat-minimum RS-4; req-task-centric-delivery AC-6.2).
func (s *Service) SubmitForReviewWithReviewSeats(ctx context.Context, id, session, headSHA string, reviewSeats *int, dispositions []core.SubmissionGovernanceDisposition) (map[string]any, error) {
	return s.SubmitForReviewWithOptions(ctx, id, session, headSHA, SubmissionOptions{
		ReviewSeats:  reviewSeats,
		Dispositions: dispositions,
	})
}

// SubmitForReviewWithOptions is SubmitForReview with optional review seats,
// governance dispositions, and finding-dispute escalation.
func (s *Service) SubmitForReviewWithOptions(ctx context.Context, id, session, headSHA string, opts SubmissionOptions) (map[string]any, error) {
	if opts.ReviewSeats != nil {
		declared := *opts.ReviewSeats
		opts.ReviewSeats = &declared
	}
	// Malformed or oversized notes are refused before admission reads or
	// writes anything, so the order stays claimed and the same session can
	// submit again with shorter notes.
	notes, err := store.NormalizeSubmissionNotes(opts.SubmissionNotes)
	if err != nil {
		return nil, err
	}
	opts.SubmissionNotes = notes
	order, _, err := s.admitSubmission(ctx, id, session, headSHA)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	// The stage advance inside is a watched write. Its notification hook
	// reads and routes only after the lock is released, as in
	// submitStageDocument (component-operator-notifications invariant 14).
	lockCtx, release := ctx, func() {}
	if s.Dispatcher != nil {
		lockCtx, release = s.Dispatcher.Notifications.HoldUntilUnlocked(ctx, order.TaskID)
	}
	defer release()
	err = s.Store.WithTaskSideEffectLock(lockCtx, order.TaskID, func(ctx context.Context) error {
		var submitErr error
		result, submitErr = s.submitForReviewLocked(ctx, id, session, headSHA, opts)
		if submitErr == nil && result != nil && s.Dispatcher != nil {
			// The session learns now that the merge will wait for a person. The
			// submission stands either way.
			if held := s.Dispatcher.SubmittedKitChanges(ctx, order.TaskID); held != nil {
				result["verification_kit_changes"] = held
			}
		}
		return submitErr
	})
	if err == nil && s.Dispatcher != nil {
		// The submission rated its head, so an enforcing task publishes the
		// head's policy status (req-risk-based-review AC-10.1).
		s.Dispatcher.SyncReviewPolicyStatusAfterAct(ctx, order.TaskID)
	}
	return result, err
}

// admitSubmission is the submit-specific admission path. A submitted order is
// admitted only for its own session at its recorded head; changed heads and
// foreign sessions are refused, and every non-submitted order goes through the
// ordinary claimed-session check. Both calls, before and inside the task
// lock, read through claimBoundOrder, and the submitted branch judges the
// caller on that row before any head comparison, so a replay answers only
// the holder that submitted (component-mcp-protocol v48 invariant 8).
func (s *Service) admitSubmission(ctx context.Context, id, session, headSHA string) (core.WorkOrder, bool, error) {
	order, _, err := s.claimBoundOrder(ctx, id, session, claimSubmission(headSHA))
	if err != nil {
		return core.WorkOrder{}, false, err
	}
	return order, order.State == core.WorkOrderSubmitted && order.Stage == core.StageImplement, nil
}

// claimSubmission admits a submitted implement order for its own session and
// caller at its recorded head as a replay, and every other order as a
// claimed one.
func claimSubmission(headSHA string) claimMode {
	return claimMode{ownClaim: true, check: func(ctx context.Context, current core.WorkOrder, id, session string) error {
		if current.State != core.WorkOrderSubmitted || current.Stage != core.StageImplement {
			return authorizedSession(ctx, current, id, session, false)
		}
		if session == "" || current.SessionID != session {
			return store.Refusef("work order %s belongs to another session", id)
		}
		if err := store.ClaimCallerRefusal(ctx, current); err != nil {
			return err
		}
		head := strings.TrimSpace(headSHA)
		if head == "" || current.HeadSHA == "" || head != current.HeadSHA {
			return refuseChange(store.Refusef("work order %s is not claimed: it was already submitted at head %q; only that head replays the handoff", id, current.HeadSHA),
				"submission_replay_head", core.RefusalThisAgent, "Replay the submission with the recorded head "+current.HeadSHA+".", unchangedReplay)
		}
		return nil
	}}
}

func (s *Service) submitForReviewLocked(ctx context.Context, id, session, headSHA string, opts SubmissionOptions) (map[string]any, error) {
	// The design check and the path rating read the same comparison, so the
	// submission fetches it from GitHub once.
	ctx = github.WithCompareCache(ctx)
	reviewSeats := opts.ReviewSeats
	dispositions := opts.Dispositions
	order, replay, err := s.admitSubmission(ctx, id, session, headSHA)
	if err != nil {
		return nil, err
	}
	if replay {
		recorded, replayErr := s.replayedDecisions(ctx, order, opts.Decisions)
		if replayErr != nil {
			return nil, replayErr
		}
		result, replayErr := s.submissionReplayResult(ctx, order)
		if replayErr == nil && len(recorded) > 0 {
			result["factory_decisions"] = recorded
		}
		return result, replayErr
	}
	if order.Stage != core.StageImplement {
		return nil, refuseChange(store.Refusef("work order %s is not implement", id), "submission_stage", core.RefusalThisAgent, "Submit the change with the implementation order of the task.", core.RefusalUnchangedChange)
	}
	headSHA = strings.TrimSpace(headSHA)
	if headSHA == "" {
		return nil, refuseChange(store.Refusef("head_sha is required"), "head_required", core.RefusalThisAgent, "Supply the pushed commit ID in head_sha.", core.RefusalUnchangedChange)
	}
	if err = s.enforce(ctx, order); err != nil {
		return nil, err
	}
	task, err := s.Store.GetTask(ctx, order.TaskID)
	if err != nil {
		return nil, err
	}
	cfg, err := s.config(ctx)
	if err != nil {
		return nil, err
	}
	if task.SetupContract.HasFrozenPolicy() {
		cfg = cfg.WithPolicy(task.SetupContract)
	}
	// A declared review seat count below the task's floor is refused before
	// every submission effect, the refresh completion included
	// (feature-review-seat-minimum RS-4).
	if err = s.admitReviewSeats(ctx, cfg, task, reviewSeats); err != nil {
		return nil, err
	}
	if err = core.ValidateSubmissionGovernanceDispositions(dispositions); err != nil {
		return nil, store.Refuse(err)
	}
	findingDispositions, err := core.NormalizeFindingDispositions(opts.FindingDispositions)
	if err != nil {
		return nil, store.Refuse(err)
	}
	if err = s.refuseSelfJustifiedFindings(ctx, task.ID, findingDispositions); err != nil {
		return nil, err
	}
	// A refresh already dispatched for this exact conflict-fix head owns the
	// review; the order and its own job complete once without repeating any
	// PR, context, stale-approval, stage, or dispatch effect.
	if refresh, ok, refreshErr := s.dispatchedConflictRefresh(ctx, task, order, headSHA); refreshErr != nil {
		return nil, refreshErr
	} else if ok {
		if opts.DisputeEscalation {
			return nil, refuseChange(store.Refusef("dispute_escalation is refused on a completing conflict-fix refresh"), "refresh_dispute", core.RefusalThisAgent, "Omit dispute_escalation on a conflict-fix refresh.", core.RefusalUnchangedChange)
		}
		if err = refuseDecisionsHere(opts.Decisions, "refresh_decisions", "a completing conflict-fix refresh"); err != nil {
			return nil, err
		}
		if len(dispositions) > 0 {
			return nil, refuseChange(store.Refusef("governance dispositions are refused on a completing conflict-fix refresh"), "refresh_governance", core.RefusalThisAgent, "Omit governance_dispositions on a conflict-fix refresh.", core.RefusalUnchangedChange)
		}
		if len(findingDispositions) > 0 {
			taskFindings, findingsErr := s.Store.ListTaskFindings(ctx, task.ID)
			if findingsErr != nil {
				return nil, findingsErr
			}
			findingsByID := make(map[string]core.FindingLedgerEntry, len(taskFindings))
			for _, f := range taskFindings {
				findingsByID[f.FindingID] = f
			}
			if valErr := store.ValidateFindingDispositionsAgainstLedger(findingDispositions, findingsByID); valErr != nil {
				return nil, valErr
			}
		}
		if err = s.admitTaskLink(cfg, task); err != nil {
			return nil, err
		}
		documentation, target, checked, gateErr := s.dispatchedRefreshDocumentationAdmission(ctx, cfg, task, headSHA)
		if gateErr != nil {
			return nil, gateErr
		}
		return s.completeDispatchedRefresh(ctx, cfg, task, order, headSHA, refresh, target, checked, documentation, reviewSeats, findingDispositions, opts.SubmissionNotes)
	}
	// Read-only admission: the task must accept stage.advance (or gate.finding_dispute
	// for dispute escalation) and the order's own job must be completable before
	// any submission side effect.
	if opts.DisputeEscalation {
		if _, err = core.TransitionTask(task.State, core.TaskGateFindingDispute); err != nil {
			return nil, refuseChangeWithoutStep(store.Refuse(fmt.Errorf("submission refused before side effects: %w", err)), "dispute_state", task.ID)
		}
	} else if _, err = core.TransitionTask(task.State, core.TaskStageAdvance); err != nil {
		return nil, refuseChangeWithoutStep(store.Refuse(fmt.Errorf("submission refused before side effects: %w", err)), "submission_state", task.ID)
	}
	if err = s.submissionJobReady(ctx, order); err != nil {
		return nil, err
	}
	taskFindings, err := s.Store.ListTaskFindings(ctx, task.ID)
	if err != nil {
		return nil, err
	}
	findingsByID := make(map[string]core.FindingLedgerEntry, len(taskFindings))
	var openFindings []core.FindingLedgerEntry
	var openBlockingFindings []core.FindingLedgerEntry
	for _, f := range taskFindings {
		findingsByID[f.FindingID] = f
		isOpenForDisposition := f.Status == core.FindingLedgerOpen ||
			f.Status == core.FindingLedgerDisputed ||
			(f.Status == core.FindingLedgerOperatorDecided && f.OperatorResolution == string(core.AdjudicationUpheld))
		if isOpenForDisposition {
			openFindings = append(openFindings, f)
			if f.Severity.IsBlocking() {
				openBlockingFindings = append(openBlockingFindings, f)
			}
		}
	}
	if len(findingDispositions) > 0 {
		var normErr error
		findingDispositions, normErr = core.NormalizeFindingDispositions(findingDispositions)
		if normErr != nil {
			return nil, store.Refuse(normErr)
		}
		if err = store.ValidateFindingDispositionsAgainstLedger(findingDispositions, findingsByID); err != nil {
			return nil, err
		}
	}
	isPolishOrder := order.ReasonCode == core.WorkOrderReasonAdvisoryPolish
	polishRound := task.PolishRound
	if polishRound == 0 {
		polishRound = order.ReviewRound
	}
	var polishRoundAdvisory []core.FindingLedgerEntry
	polishCitedSet := make(map[string]struct{}, len(task.PolishCitedPaths))
	for _, p := range task.PolishCitedPaths {
		if cleaned := core.NormalizePolishPath(p); cleaned != "" {
			polishCitedSet[cleaned] = struct{}{}
		}
	}
	if isPolishOrder {
		dispByFinding := make(map[string]core.FindingDisposition, len(findingDispositions))
		for _, d := range findingDispositions {
			dispByFinding[d.FindingID] = d
		}
		for _, f := range openFindings {
			if f.ReviewRound != polishRound || f.Severity.IsBlocking() {
				continue
			}
			polishRoundAdvisory = append(polishRoundAdvisory, f)
			d, ok := dispByFinding[f.FindingID]
			if !ok {
				return nil, refuseChange(store.Refusef("advisory-polish submission requires a finding_dispositions entry for %s (%s)", f.FindingID, f.Severity), "polish_missing", core.RefusalThisAgent, "Add a finding_dispositions entry for advisory finding "+f.FindingID+".", core.RefusalUnchangedChange)
			}
			if d.Status != core.FindingDispositionFixed && d.Status != core.FindingDispositionAcceptedAdvisory {
				return nil, refuseChange(store.Refusef("advisory-polish submission requires disposition status fixed or accepted_advisory for %s (got %s)", f.FindingID, d.Status), "polish_status", core.RefusalThisAgent, "Mark finding "+f.FindingID+" fixed or accepted_advisory, as the evidence shows.", core.RefusalUnchangedChange)
			}
			if p := core.NormalizePolishPath(f.Location); p != "" {
				polishCitedSet[p] = struct{}{}
			}
		}
	}
	compactEvents, err := s.Store.ListCompactEvents(ctx, task.ID)
	if err != nil {
		return nil, err
	}
	rejected, hasRejected := store.RejectedSubmissionHead(compactEvents)
	sameRejectedHead := hasRejected && rejected.HeadSHA == headSHA
	// If the implementer repeats the rejected head and disputes every open p1/p2
	// finding with rationale, park in awaiting_human (finding_dispute) instead
	// of opening another review round.
	dispByID := make(map[string]core.FindingDisposition, len(findingDispositions))
	for _, d := range findingDispositions {
		dispByID[d.FindingID] = d
	}
	allBlockingDisputed := len(openBlockingFindings) > 0
	var disputedRationales []string
	for _, bf := range openBlockingFindings {
		d, ok := dispByID[bf.FindingID]
		if !ok || d.Status != core.FindingDispositionDisputed || strings.TrimSpace(d.Rationale) == "" {
			allBlockingDisputed = false
			break
		}
		disputedRationales = append(disputedRationales, fmt.Sprintf("%s: %s", bf.FindingID, d.Rationale))
	}
	if sameRejectedHead && (allBlockingDisputed || opts.DisputeEscalation) {
		if err = refuseDecisionsHere(opts.Decisions, "dispute_decisions", "a finding dispute"); err != nil {
			return nil, err
		}
	}
	if sameRejectedHead && allBlockingDisputed && !opts.DisputeEscalation {
		if _, err = core.TransitionTask(task.State, core.TaskGateFindingDispute); err != nil {
			return nil, refuseChangeWithoutStep(store.Refuse(fmt.Errorf("submission refused before side effects: %w", err)), "dispute_state", task.ID)
		}
		escalation := &store.DisputeEscalation{
			HeadSHA:     headSHA,
			Rationale:   store.SummarizeBounceFeedback(strings.Join(disputedRationales, "; ")),
			ReviewRound: rejected.ReviewRound,
		}
		if err = s.admitTaskLink(cfg, task); err != nil {
			return nil, err
		}
		if err = s.completeDisputeEscalation(ctx, order, headSHA, escalation, findingDispositions, opts.SubmissionNotes); err != nil {
			return nil, err
		}
		result := map[string]any{
			"dispute_escalated": true,
			"gate_kind":         string(core.GateKindFindingDispute),
			"head_sha":          headSHA,
			"await_review":      false,
		}
		if rejected.ReviewRound > 0 {
			result["review_round"] = rejected.ReviewRound
		}
		if prURL := s.recordedPRURL(ctx, task.ID); prURL != "" {
			result["pr_url"] = prURL
		}
		return result, nil
	}
	if !opts.DisputeEscalation && len(openFindings) > 0 {
		var missing []string
		for _, f := range openFindings {
			if _, ok := dispByID[f.FindingID]; !ok {
				missing = append(missing, f.FindingID)
			}
		}
		if len(missing) > 0 {
			return nil, refuseChange(store.Refusef("finding_dispositions must address all open findings (%s)", strings.Join(missing, ", ")), "findings_open", core.RefusalThisAgent, "Add a finding_dispositions entry for each listed open finding.", core.RefusalUnchangedChange)
		}
	}
	if opts.DisputeEscalation {
		rationale := strings.TrimSpace(opts.DisputeRationale)
		if rationale == "" {
			return nil, refuseChange(store.Refusef("dispute_rationale is required when dispute_escalation is true"), "dispute_reason", core.RefusalThisAgent, "Explain the dispute in dispute_rationale.", core.RefusalUnchangedChange)
		}
		if !sameRejectedHead {
			return nil, refuseChange(store.Refusef("dispute_escalation requires resubmitting the just-rejected head commit"), "dispute_head", core.RefusalThisAgent, "Submit the dispute with the head commit that review just rejected.", core.RefusalUnchangedChange)
		}
		if len(dispositions) > 0 {
			return nil, refuseChange(store.Refusef("governance_dispositions are refused when dispute_escalation is true"), "dispute_governance", core.RefusalThisAgent, "Remove governance_dispositions from the dispute.", core.RefusalUnchangedChange)
		}
		escalation := &store.DisputeEscalation{
			HeadSHA:     headSHA,
			Rationale:   store.SummarizeBounceFeedback(rationale),
			ReviewRound: rejected.ReviewRound,
		}
		if err = s.admitTaskLink(cfg, task); err != nil {
			return nil, err
		}
		if err = s.completeDisputeEscalation(ctx, order, headSHA, escalation, findingDispositions, opts.SubmissionNotes); err != nil {
			return nil, err
		}
		result := map[string]any{
			"dispute_escalated": true,
			"gate_kind":         string(core.GateKindFindingDispute),
			"head_sha":          headSHA,
			"await_review":      false,
		}
		if rejected.ReviewRound > 0 {
			result["review_round"] = rejected.ReviewRound
		}
		if prURL := s.recordedPRURL(ctx, task.ID); prURL != "" {
			result["pr_url"] = prURL
		}
		return result, nil
	}
	if sameRejectedHead {
		if rejected.AuthorityDrift || rejected.ReasonCode == store.VerificationCodeReviewAuthorityDrift {
			if !task.SetupContract.VerifyStage {
				reader, hasReader := s.Store.(store.FreshVerificationAttemptReader)
				if !hasReader {
					return nil, refuseChangeWithoutStep(store.Refusef("head_sha %s was rejected for %s; fresh verification reader is unavailable", headSHA, store.VerificationCodeReviewAuthorityDrift), "verification_reader_missing", task.ID)
				}
				fresh, freshErr := reader.HasFreshVerificationAttempt(ctx, task, order, headSHA, rejected.At)
				if freshErr != nil {
					return nil, freshErr
				}
				if !fresh {
					cause := store.Refusef("head_sha %s was rejected for %s; run fresh verification under current authority before resubmitting", headSHA, store.VerificationCodeReviewAuthorityDrift)
					return nil, core.NewRefusal(cause, "verification_stale", cause.Error(), core.RefusalUnchangedChange,
						core.RefusalStatusStep(core.RefusalThisAgent, "Read the task status for fresh verification under current authority.", task.ID))
				}
			}
		} else {
			if rejected.ReviewRound > 0 {
				return nil, refuseRejectedHead(store.Refusef("head_sha %s was already rejected in review round %d; push a new commit, or pass dispute_escalation=true with dispute_rationale to escalate to an operator", headSHA, rejected.ReviewRound), headSHA)
			}
			return nil, refuseRejectedHead(store.Refusef("head_sha %s was already rejected; push a new commit, or pass dispute_escalation=true with dispute_rationale to escalate to an operator", headSHA), headSHA)
		}
	}
	// Without a usable link the pull request would name the task in plain text.
	// This refusal comes before the first write, so nothing needs undoing.
	if err = s.admitTaskLink(cfg, task); err != nil {
		return nil, err
	}
	decisions, err := s.taskDecisionBatch(ctx, order, opts.Decisions, core.RefusalUnchangedChange)
	if err != nil {
		return nil, err
	}
	// Eligible task-owned evidence reaches the review seats and the pull
	// request; its absence never refuses the submission
	// (req-review-gates-evidence REQ-8/AC-8.2, AC-8.3; DEC-53).
	evidence, err := s.taskVerificationEvidence(ctx, task.ID)
	if err != nil {
		return nil, err
	}
	repo, ok := cfg.Repo(task.Repo)
	if !ok {
		return nil, refuseMissingRepository(task.Repo)
	}
	var target github.SubmissionPullRequest
	var documentationEvidence *core.DocumentationGateEvidence
	var reviewScope map[string]any
	authorID := ""
	forgeCtx := ctx
	if repo.GitHub != "" {
		if spec, exists, specErr := s.Store.GetLatestSpecVersion(ctx, task.ID); specErr != nil {
			return nil, specErr
		} else if exists && spec.Approved && cfg.IssuePublication.Enabled && task.GitHub != nil && task.GitHub.State != core.GitHubPublicationSkipped {
			// The association is awaited only while issue publication is on
			// and the task has an open or published lifecycle row; a task
			// without one, a skipped row, or a workspace with the setting off
			// is admitted without an association (req-delivery-and-forge
			// AC-8.2, AC-8.4; component-submission-merge).
			if task.GitHub.Repository != repo.GitHub {
				return nil, refuseChange(store.Refusef("task GitHub association repository %q does not match configured repository %q", task.GitHub.Repository, repo.GitHub), "submission_repo_mismatch", core.RefusalOperator, "Correct the GitHub repository association of the task.", core.RefusalUnchangedChange)
			}
			if task.GitHub.State != core.GitHubPublicationPublished || task.GitHub.IssueNumber <= 0 {
				return nil, refuseChange(store.Refusef("GitHub issue publication for task %s is %s; retry after publication reconciliation", task.ID, task.GitHub.State), "publication_pending", core.RefusalFactory, "Reconcile the GitHub issue publication of the task.", core.RefusalUnchangedChange)
			}
		}
		lookup := s.SubmissionPR
		if lookup == nil {
			forgeCtx, err = s.workspaceForgeContext(ctx, repo.GitHub)
			if err != nil {
				return nil, submissionLimit(refuseForgeContext(store.Refuse(err), core.RefusalUnchangedChange), submitStep)
			}
			lookup = github.SubmissionPRForBranch
		}
		target, err = s.observeSubmissionPR(ctx, forgeCtx, lookup, repo.GitHub, task.Branch, task.BaseBranch, headSHA, submitStep)
		if err != nil {
			return nil, err
		}
		// The head's review scope is fixed once, before the first submission
		// effect, and recorded with the comparison below
		// (feature-delta-review-rounds DR-3; req-review-gates-evidence AC-12.3).
		if reviewScope, err = s.submissionReviewScope(ctx, task, order, repo.GitHub, target.Base.SHA, headSHA, decisions != nil); err != nil {
			return nil, err
		}
		authorID, err = store.WorkOrderOwnerUserID(ctx, s.Store, order)
		if err != nil {
			return nil, err
		}
	}
	read, err := s.readSubmissionGovernancePaths(ctx, forgeCtx, cfg, task, repo, headSHA, target.Base.SHA, submitStep)
	if err != nil {
		return nil, err
	}
	comparisonTask := read.comparisonTask
	governance := read.designs
	changedPaths := read.changedPaths
	paths := read.paths
	pathsRead := read.read
	if pathsRead {
		if repo.GitHub != "" {
			diff, diffErr := s.reviewDiffBetween(ctx, repo.GitHub, comparisonTask.BaseBranch, headSHA)
			if diffErr != nil {
				return nil, submissionLimit(refuseChangeSafe(store.Refuse(fmt.Errorf("resolve submission diff for head %s: %w", headSHA, diffErr)), "submission_diff", "Conveyor cannot read the review diff for head "+headSHA+" from GitHub.", core.RefusalThisAgent, "Check that GitHub can read the base and head commits of the comparison."), submitStep)
			}
			if len(diff) > 25<<20 {
				return nil, refuseChange(store.Refusef("submission diff for head %s exceeds the 25 MiB review input limit", headSHA), "submission_diff_limit", core.RefusalThisAgent, "Reduce the review diff to 25 MiB or less.", core.RefusalUnchangedChange)
			}
		}
		if repo.GitHub != "" {
			declaration := s.discoverDocumentationPolicy(ctx, repo.GitHub, target.Base.SHA)
			documentationEvidence, err = documentationSubmissionEvidence(ctx, task.ID, headSHA, target, paths, declaration, submitStep)
			if err != nil {
				return nil, err
			}
		}
	}
	candidates := []core.SubmissionGovernanceCandidate{}
	if pathsRead {
		events, eventErr := s.Store.ListTaskDesignContextEvents(ctx, task.ID)
		if eventErr != nil {
			return nil, eventErr
		}
		_, active := store.ActiveTaskContextReferences(events)
		candidates = core.SubmissionGovernanceCandidates(core.ResolveGovernedDesigns(governance, task.Repo, paths), active)
	}
	if err = core.ValidateSubmissionGovernanceCandidateMembership(dispositions, candidates); err != nil {
		return nil, store.Refuse(err)
	}
	// Membership is checked before every submission side effect
	// (req-task-centric-delivery AC-6.2).
	// The head's path minimums are recorded before the first handoff write.
	// A risk read that fails gives high and never refuses the submission
	// (req-risk-based-review AC-5.1, AC-5.4; component-submission-merge
	// invariant 67).
	changedFiles := s.submissionChangedFileResolver()
	if err = s.recordSubmissionPathRisk(ctx, task, repo.GitHub, target.Base.SHA, headSHA, func(context.Context) ([]string, error) {
		if pathsRead {
			return paths, nil
		}
		return changedPaths(forgeCtx, cfg, comparisonTask)
	}, func(context.Context) ([]riskpolicy.FileLines, error) {
		return changedFiles(forgeCtx, cfg, comparisonTask)
	}); err != nil {
		return nil, err
	}
	// The head's path minimum can raise an enforcing task's seat floor, so
	// the declared count is admitted again against it before any handoff
	// write. A refusal leaves the order claimed; the path rating stays, since
	// it is the head's recorded rating, not a submission effect
	// (req-review-gates-evidence AC-2.3; req-risk-based-review REQ-7).
	if task.SetupContract.Risk.Enforcing() {
		if err = s.admitReviewSeats(ctx, cfg, task, reviewSeats); err != nil {
			return nil, err
		}
	}
	// After the path rating, the head's risk order request names the head,
	// its observed base commit, and its complete changed paths. The
	// submission command decides the need from the ratings and risk orders it
	// reads in its own transaction (component-submission-merge invariant 68;
	// component-risk-review invariant 12).
	var headRisk *store.HeadRiskOrderRequest
	if pathsRead {
		if headRisk, err = dispatch.HeadRiskOrderRequest(ctx, s.Store, cfg, task, headSHA, target.Base.SHA, paths); err != nil {
			return nil, err
		}
		// The order keeps what this submission brings, so a later read shows
		// this submission's facts and not the task's later state.
		if headRisk != nil {
			var submitted []core.Decision
			if decisions != nil {
				submitted = decisions.Decisions
			}
			headRisk.Evidence = dispatch.HeadRiskOrderEvidence(ctx, s.Store, cfg, task, submitted)
		}
	}
	governanceResult := core.SubmissionGovernanceResult{Attached: []core.SubmissionGovernanceCandidate{}, Skipped: []core.SubmissionGovernanceCandidate{}}
	if pathsRead {
		if governanceResult, err = s.Store.AttachSubmissionGovernance(ctx, task.ID, task.Repo, paths, store.SubmissionGovernanceAttribution{WorkOrderID: order.ID, SessionID: session, Skips: core.SubmissionGovernanceSkipReasons(dispositions)}); err != nil {
			return nil, fmt.Errorf("attach submission governance: %w", err)
		}
	}
	prURL := target.URL
	reviewedHead := headSHA
	if repo.GitHub != "" {
		reconcile := s.ReconcileSubmissionPR
		if reconcile == nil {
			reconcile = github.ReconcileSubmissionPR
			forgeCtx, err = s.workspaceForgeContext(ctx, repo.GitHub)
			if err != nil {
				return nil, submissionLimit(refuseForgeContext(store.Refuse(err), core.RefusalUnchangedChange), submitStep)
			}
		}
		cause, message, step := "reconcile pull request body", "Conveyor cannot update the task link in the pull request body.", "Check that Conveyor can update the pull request body."
		// A pull request observed without a title gives no wording to keep,
		// so the title stays as it is and only the body is updated.
		if strings.TrimSpace(target.Title) != "" {
			if title := s.pullRequestTitle(ctx, task, repo.Base, target.Title); title != target.Title {
				target.DesiredTitle = title
				cause, message, step = "reconcile pull request title and body", "Conveyor cannot update the title or the body of the pull request.", "Check that Conveyor has permission to update the pull request."
			}
		}
		if err = reconcile(forgeCtx, repo.GitHub, target, dispatch.PRBody(task, dispatch.PRBodyContext{PublicURL: s.PublicURL, Repository: repo.GitHub}, evidence...)); err != nil {
			return nil, submissionLimit(refuseChangeSafe(store.Refuse(fmt.Errorf("%s: %w", cause, err)), "pr_body_sync", message, core.RefusalThisAgent, step), submitStep)
		}
		evidenceIDs := make([]string, 0, len(evidence))
		for _, item := range evidence {
			evidenceIDs = append(evidenceIDs, item.ID)
		}
		recordPR := s.Store.AppendEvent
		if publications, ok := s.Store.(store.VerificationDeliveryStore); ok {
			recordPR = publications.RecordVerificationPullRequest
		}
		opened := map[string]any{
			"url": prURL, "number": target.Number, "base_sha": target.Base.SHA, "head_sha": headSHA,
			"repository": repo.GitHub, "work_order_id": order.ID, "evidence_ids": evidenceIDs,
			"forge_author_class": core.ForgeAuthorExecutingUser, "forge_author_user_id": authorID,
		}
		for key, value := range reviewScope {
			opened[key] = value
		}
		if err = recordPR(ctx, core.Event{TaskID: task.ID, JobID: order.JobID, Kind: "pull_request.opened", Payload: core.JSONPayload(opened)}); err != nil {
			return nil, fmt.Errorf("record reviewed PR head: %w", err)
		}
	}
	freshness := s.refreshContext(ctx, order, "", "context.verdict_refresh_observed")
	resetSeatCoverage := decisions != nil || task.ApprovalStale || submissionMarksApprovalStale(task, order)
	if plan, ok := reviewScope["carry_forward_plan"].(*store.SubmissionCarryForwardPlan); ok && plan != nil && plan.Reset {
		resetSeatCoverage = true
	}
	if err = s.completeImplementationSubmission(ctx, order, headSHA, repo.GitHub != "", documentationEvidence, store.SubmissionReviewSeats{Declared: reviewSeats}, headRisk, governanceResult, findingDispositions, resetSeatCoverage, decisions, opts.SubmissionNotes); err != nil {
		if decisions != nil {
			err = refuseTaskDecision(err, core.RefusalUnchangedChange)
		}
		return nil, err
	}
	recordedDecisions, err := s.submittedDecisions(ctx, task.ID, decisions)
	if err != nil {
		return nil, err
	}
	if isPolishOrder {
		polishInScope, polishFallbackReason := s.evaluateAdvisoryPolishScope(ctx, task, order, repo.GitHub, target.Base.SHA, headSHA, polishRoundAdvisory, polishCitedSet, findingDispositions)
		if decisions != nil {
			polishInScope, polishFallbackReason = false, "decisions_recorded"
		}
		if polishInScope {
			updatedTask, polishErr := taskops.New(s.Store).CompleteAdvisoryPolishSubmission(ctx, task.ID, order.JobID, headSHA, task.SetupContract.VerifyStage)
			if polishErr != nil {
				return nil, polishErr
			}
			if !task.SetupContract.VerifyStage {
				if s.Dispatcher != nil {
					s.Dispatcher.SyncReviewPolicyStatusAfterAct(ctx, task.ID)
					if updatedTask.State == core.TaskApproved && !updatedTask.MergeApproval {
						s.Dispatcher.MergeVerifiedRefresh(ctx, task.ID)
					}
				}
				return map[string]any{
					"pr_url":                      prURL,
					"advisory_polish_fast_closed": true,
					"await_review":                false,
					"head_sha":                    headSHA,
					"context_freshness":           freshness,
					"governance":                  governanceResult,
				}, nil
			}
			if s.Dispatcher != nil {
				s.Dispatcher.Enqueue(ctx, task.ID)
			}
			return map[string]any{
				"pr_url": prURL,
				"advisory_polish_fast_close_pending_verify": true,
				"next_stage":        core.StageVerify,
				"await_review":      false,
				"head_sha":          headSHA,
				"context_freshness": freshness,
				"governance":        governanceResult,
			}, nil
		}
		nextStage := core.StageReview
		if task.SetupContract.VerifyStage {
			nextStage = core.StageVerify
		}
		if _, polishErr := taskops.New(s.Store).ClearAdvisoryPolishExemption(ctx, task.ID, order.JobID, headSHA, polishFallbackReason, nextStage); polishErr != nil {
			return nil, polishErr
		}
		reviewExecution := cfg.Routing.Stages["review"].Execution
		if s.Dispatcher != nil {
			s.Dispatcher.Enqueue(ctx, task.ID)
		}
		result := map[string]any{
			"pr_url":                          prURL,
			"review_execution":                reviewExecution,
			"await_review":                    true,
			"advisory_polish_fallback_delta":  true,
			"advisory_polish_fallback_reason": polishFallbackReason,
			"context_freshness":               freshness,
			"governance":                      governanceResult,
		}
		if len(recordedDecisions) > 0 {
			result["factory_decisions"] = recordedDecisions
		}
		if nextStage == core.StageVerify {
			result["next_stage"] = nextStage
		}
		return withReviewSeatsResult(result, reviewSeats, true), nil
	}
	if task.PolishFastCloseActive || task.PolishPending {
		if _, polishErr := taskops.New(s.Store).ClearAdvisoryPolishExemption(ctx, task.ID, order.JobID, headSHA, "head_superseded", ""); polishErr != nil {
			return nil, polishErr
		}
	}
	riskWorkOrderID, err := s.submittedHeadRiskOrder(ctx, task.ID, headRisk)
	if err != nil {
		return nil, err
	}
	if submissionMarksApprovalStale(task, order) {
		marked, markErr := s.Store.MarkTaskApprovalStale(ctx, task.ID, task.ApprovedHeadSHA, reviewedHead, conflictRefreshScope(task), "merge-conflict")
		if markErr != nil {
			return nil, markErr
		}
		if !marked && task.RefreshReviewScope == config.RefreshReviewNone {
			// The same pair was already stale under a clean-rebase exemption,
			// which this submission ends like any other (AC-4.4).
			if err = s.Store.AdvanceTaskRefreshHead(ctx, task.ID, reviewedHead); err != nil {
				return nil, err
			}
		}
	} else if task.ApprovalStale && reviewedHead != "" && (reviewedHead != task.RefreshHeadSHA || task.RefreshReviewScope == config.RefreshReviewNone) {
		// A fix submitted while the approval is stale must retarget the
		// refresh review to the pushed head; each refresh seat order
		// contracts the baseline and the new head (component-work-orders), so leaving
		// the recorded head behind would review a snapshot that predates
		// the fix on every subsequent round. Any implementation submission
		// also ends a clean-rebase exemption, so the act runs for an unchanged
		// head too (req-review-gates-evidence AC-4.4).
		if err = s.Store.AdvanceTaskRefreshHead(ctx, task.ID, reviewedHead); err != nil {
			return nil, err
		}
	}
	nextStage := core.StageReview
	if task.SetupContract.VerifyStage {
		nextStage = core.StageVerify
	}
	if _, err = taskops.New(s.Store).Perform(ctx, task.ID, taskops.Command{Kind: core.TaskStageAdvance, NextStage: nextStage, ProjectStages: true}); err != nil {
		return nil, err
	}
	// Review is always an MCP work-order round: no route, stale or not,
	// makes Conveyor invoke a model for it, so the submission never waits
	// for a verdict here (DEC-132(2)).
	reviewExecution := cfg.Routing.Stages["review"].Execution
	s.Dispatcher.Enqueue(ctx, task.ID)
	result := map[string]any{"pr_url": prURL, "review_execution": reviewExecution, "await_review": true, "context_freshness": freshness, "governance": governanceResult}
	if len(recordedDecisions) > 0 {
		result["factory_decisions"] = recordedDecisions
	}
	if nextStage == core.StageVerify {
		result["next_stage"] = nextStage
	}
	// The result names the risk order the submission created
	// (req-risk-based-review AC-12.6).
	if riskWorkOrderID != "" {
		result["risk_work_order_id"] = riskWorkOrderID
	}
	return withReviewSeatsResult(result, reviewSeats, true), nil
}

type submissionGovernanceRead struct {
	comparisonTask core.Task
	designs        []core.GovernanceDesignContext
	changedPaths   func(context.Context, *config.Config, core.Task) ([]string, error)
	paths          []string
	read           bool
}

func (s *Service) submissionChangedPathResolver() func(context.Context, *config.Config, core.Task) ([]string, error) {
	changedPaths := s.SubmissionChangedPaths
	if changedPaths == nil && s.Dispatcher != nil {
		changedPaths = s.Dispatcher.ReviewChangedPaths
	}
	if changedPaths == nil {
		changedPaths = dispatch.ReviewBranchChangedPaths
	}
	return changedPaths
}

// submissionChangedFileResolver returns the changed-file reader of the
// comparison that submissionChangedPathResolver reads.
//
// A comparison that the operation already fetched answers first, so the
// files cost no second request. A service given only a changed-path reader
// has no live file reader, because its paths may come from another source.
func (s *Service) submissionChangedFileResolver() func(context.Context, *config.Config, core.Task) ([]riskpolicy.FileLines, error) {
	if s.SubmissionChangedFiles != nil {
		return s.SubmissionChangedFiles
	}
	var live func(context.Context, *config.Config, core.Task) ([]riskpolicy.FileLines, error)
	switch {
	case s.SubmissionChangedPaths != nil:
	case s.Dispatcher != nil:
		live = s.Dispatcher.ChangedFilesReader()
	default:
		live = dispatch.ReviewBranchChangedFiles
	}
	return func(ctx context.Context, cfg *config.Config, task core.Task) ([]riskpolicy.FileLines, error) {
		if repo, ok := cfg.Repo(task.Repo); ok && repo.GitHub != "" {
			if files, found, err := github.CachedChangedFiles(ctx, repo.GitHub, task.BaseBranch, task.ReviewedHeadSHA); found {
				return files, err
			}
		}
		if live == nil {
			return nil, dispatch.ErrNoChangedFileReader
		}
		return live(ctx, cfg, task)
	}
}

func (s *Service) readSubmissionGovernancePaths(ctx, forgeCtx context.Context, cfg *config.Config, task core.Task, repo config.Repo, headSHA, baseSHA, step string) (submissionGovernanceRead, error) {
	comparisonTask := task
	comparisonTask.ReviewedHeadSHA = headSHA
	if baseSHA != "" {
		comparisonTask.BaseBranch = baseSHA
	}
	designs, err := s.Store.ListGovernanceDesigns(ctx, task.Repo)
	if err != nil {
		return submissionGovernanceRead{}, fmt.Errorf("resolve submission governance: %w", err)
	}
	changedPaths := s.submissionChangedPathResolver()
	out := submissionGovernanceRead{comparisonTask: comparisonTask, designs: designs, changedPaths: changedPaths}
	if len(designs) == 0 && repo.GitHub == "" {
		return out, nil
	}
	paths, pathErr := changedPaths(forgeCtx, cfg, comparisonTask)
	if pathErr != nil {
		return submissionGovernanceRead{}, submissionLimit(refuseChangeSafe(store.Refuse(fmt.Errorf("resolve submission diff changed paths: %w", pathErr)), "governance_paths", "Conveyor cannot list the changed paths for the design check.", core.RefusalThisAgent, "Check the base and head commits that list the changed paths."), step)
	}
	out.paths = paths
	out.read = true
	return out, nil
}

// PreviewSubmissionGovernance lists unattached governs-matched designs for the
// claimed implement head without writing (req-task-centric-delivery AC-6.1).
func (s *Service) PreviewSubmissionGovernance(ctx context.Context, id, session, headSHA string) (map[string]any, error) {
	order, err := s.authorized(ctx, id, session)
	if err != nil {
		return nil, err
	}
	if order.Stage != core.StageImplement {
		return nil, refuseChange(store.Refusef("work order %s is not implement", id), "submission_stage", core.RefusalThisAgent, "Preview the change with the implementation order of the task.", core.RefusalUnchangedPreview)
	}
	headSHA = strings.TrimSpace(headSHA)
	if headSHA == "" {
		return nil, refuseChange(store.Refusef("head_sha is required"), "head_required", core.RefusalThisAgent, "Supply the pushed commit ID in head_sha.", core.RefusalUnchangedPreview)
	}
	if err = s.enforce(ctx, order); err != nil {
		return nil, err
	}
	task, err := s.Store.GetTask(ctx, order.TaskID)
	if err != nil {
		return nil, err
	}
	cfg, err := s.config(ctx)
	if err != nil {
		return nil, err
	}
	if task.SetupContract.HasFrozenPolicy() {
		cfg = cfg.WithPolicy(task.SetupContract)
	}
	repo, ok := cfg.Repo(task.Repo)
	if !ok {
		return nil, refuseChange(store.Refusef("repo %s not found", task.Repo), "submission_repo_missing", core.RefusalOperator, "Restore the configuration of task repository "+task.Repo+".", core.RefusalUnchangedPreview)
	}
	var target github.SubmissionPullRequest
	forgeCtx := ctx
	if repo.GitHub != "" {
		lookup := s.SubmissionPR
		if lookup == nil {
			forgeCtx, err = s.workspaceForgeContext(ctx, repo.GitHub)
			if err != nil {
				return nil, submissionLimit(refuseForgeContext(store.Refuse(err), core.RefusalUnchangedPreview), previewStep)
			}
			lookup = github.SubmissionPRForBranch
		}
		target, err = s.observeSubmissionPR(ctx, forgeCtx, lookup, repo.GitHub, task.Branch, task.BaseBranch, headSHA, previewStep)
		if err != nil {
			return nil, err
		}
	}
	read, err := s.readSubmissionGovernancePaths(ctx, forgeCtx, cfg, task, repo, headSHA, target.Base.SHA, previewStep)
	if err != nil {
		return nil, err
	}
	candidates := []core.SubmissionGovernanceCandidate{}
	if read.read {
		events, eventErr := s.Store.ListTaskDesignContextEvents(ctx, task.ID)
		if eventErr != nil {
			return nil, eventErr
		}
		_, active := store.ActiveTaskContextReferences(events)
		candidates = core.SubmissionGovernanceCandidates(core.ResolveGovernedDesigns(read.designs, task.Repo, read.paths), active)
	}
	return map[string]any{"governance_candidates": candidates}, nil
}

// replaySubmissionGovernance returns the receipt recorded on the order's
// submitted work_order.updated event. recorded is false when that event is
// the pre-upgrade baseline payload, which has no governance field: a proven
// handoff still replays, and the response omits governance. A present receipt
// is returned unchanged, including empty lists. An event-read failure is
// returned, never turned into an empty receipt.
func (s *Service) replaySubmissionGovernance(ctx context.Context, order core.WorkOrder) (core.SubmissionGovernanceResult, bool, error) {
	events, err := s.Store.ListCompactEvents(ctx, order.TaskID)
	if err != nil {
		return core.SubmissionGovernanceResult{}, false, err
	}
	for _, event := range events {
		if event.Kind != "work_order.updated" || event.JobID != order.JobID {
			continue
		}
		var recorded struct {
			ID         string              `json:"id"`
			State      core.WorkOrderState `json:"state"`
			HeadSHA    string              `json:"head_sha"`
			Governance json.RawMessage     `json:"governance"`
		}
		if json.Unmarshal(event.Payload, &recorded) != nil || recorded.ID != order.ID || recorded.State != core.WorkOrderSubmitted || recorded.HeadSHA != order.HeadSHA {
			continue
		}
		if len(recorded.Governance) == 0 || string(recorded.Governance) == "null" {
			return core.SubmissionGovernanceResult{}, false, nil
		}
		var receipt core.SubmissionGovernanceResult
		if json.Unmarshal(recorded.Governance, &receipt) != nil {
			return core.SubmissionGovernanceResult{}, false, fmt.Errorf("submission governance receipt was not recorded")
		}
		if receipt.Attached == nil {
			receipt.Attached = []core.SubmissionGovernanceCandidate{}
		}
		if receipt.Skipped == nil {
			receipt.Skipped = []core.SubmissionGovernanceCandidate{}
		}
		return receipt, true, nil
	}
	return core.SubmissionGovernanceResult{}, false, fmt.Errorf("submission governance receipt was not recorded")
}

// submissionMarksApprovalStale reports a conflict fix dispatched from the
// approved head, whose submission refreshes that approval. Only such a fix
// refreshes it. A pre-review fix (baseline is the unreviewed conflicting head)
// is an ordinary submission (feature-bounded-automatic-recovery AR-4).
func submissionMarksApprovalStale(task core.Task, order core.WorkOrder) bool {
	return order.ReasonCode == "merge-conflict" && task.ApprovedHeadSHA != "" && (order.BaselineSHA == "" || order.BaselineSHA == task.ApprovedHeadSHA)
}

// submissionReviewScope fixes the review scope and review baseline of the
// submitted head and returns the pull_request.opened fields that record them
// (feature-delta-review-rounds DR-3; req-review-gates-evidence AC-12.3).
//
//   - A submission that marks the approval stale, or that arrives while it is
//     stale, records no scope: the refresh rules alone decide its rounds
//     (AC-12.6), and the record reads as full from its base commit as it
//     always has.
//   - A head already recorded with a scope keeps it. A replayed or partly
//     retried submission therefore keeps the scope recorded first, and a later
//     policy change moves no fixed scope (AC-12.8). A full head keeps the
//     base commit it was first fixed at, even after the pull request base
//     moves; the record's base_sha is still the base observed now, which
//     the whole-change readers use (DR-3, DR-5).
//   - Otherwise store.DecideSubmissionReviewScope decides from the frozen
//     later_round_review policy, the judged head, and GitHub's comparison of
//     the judged head with the submitted head. A failed comparison read gives
//     full and never refuses the submission.
func (s *Service) submissionReviewScope(ctx context.Context, task core.Task, order core.WorkOrder, slug, baseSHA, headSHA string, decisions bool) (map[string]any, error) {
	if task.ApprovalStale || submissionMarksApprovalStale(task, order) {
		return nil, nil
	}
	fields := func(scope, baseline string, plan *store.SubmissionCarryForwardPlan) map[string]any {
		out := map[string]any{"review_scope": scope, "review_baseline_sha": baseline}
		if decisions {
			// No seat has judged a choice that this submission records, so no
			// seat keeps its approval.
			plan = &store.SubmissionCarryForwardPlan{HeadSHA: headSHA, Reset: true}
		}
		if plan != nil {
			out["carry_forward_plan"] = plan
		}
		return out
	}
	events, err := s.Store.ListCompactEvents(ctx, task.ID)
	if err != nil {
		return nil, err
	}
	if fixed, ok := store.FixedHeadComparison(events, headSHA); ok {
		var fixedPlan *store.SubmissionCarryForwardPlan
		if plan, hasPlan := store.FixedHeadCarryForwardPlan(events, headSHA); hasPlan {
			fixedPlan = &plan
		}
		return fields(fixed.ReviewScope, fixed.ReviewBaselineSHA, fixedPlan), nil
	}
	if task.PolishBaselineSHA != "" && (task.PolishFallbackDelta || order.ReasonCode == core.WorkOrderReasonAdvisoryPolish) {
		if headSHA == "" || headSHA == task.PolishBaselineSHA {
			return fields(store.ReviewScopeFull, baseSHA, nil), nil
		}
		result, ancestryErr := s.submissionAncestry(ctx, slug, task.PolishBaselineSHA, headSHA)
		if ancestryErr != nil || result.Status != "ahead" || result.BehindBy != 0 {
			if ancestryErr != nil {
				s.logf("submission_review_scope task_id=%s head=%s polish_baseline=%s outcome=full ancestry_error=%v", task.ID, headSHA, task.PolishBaselineSHA, ancestryErr)
			}
			return fields(store.ReviewScopeFull, baseSHA, nil), nil
		}
		return fields(store.ReviewScopeDelta, task.PolishBaselineSHA, nil), nil
	}
	policy := task.SetupContract.LaterRoundReviewScope()
	var orders []core.WorkOrder
	loadOrders := func() ([]core.WorkOrder, error) {
		if orders != nil {
			return orders, nil
		}
		loaded, listErr := s.Store.ListWorkOrdersForTasks(ctx, []string{task.ID})
		if listErr != nil {
			return nil, listErr
		}
		orders = loaded
		return orders, nil
	}
	judged := ""
	if policy == store.ReviewScopeDelta {
		loaded, listErr := loadOrders()
		if listErr != nil {
			return nil, listErr
		}
		judged, _ = store.JudgedHead(events, loaded)
	}
	scope, baseline := store.DecideSubmissionReviewScope(store.SubmissionReviewScopeInput{
		LaterRoundReview: policy, JudgedHead: judged, SubmittedHead: headSHA, BaseSHA: baseSHA,
		Ancestry: func() (store.SubmissionAncestry, error) {
			result, ancestryErr := s.submissionAncestry(ctx, slug, judged, headSHA)
			if ancestryErr != nil {
				s.logf("submission_review_scope task_id=%s head=%s judged_head=%s outcome=full ancestry_error=%v", task.ID, headSHA, judged, ancestryErr)
			}
			return store.SubmissionAncestry{Status: result.Status, BehindBy: result.BehindBy}, ancestryErr
		},
	})
	plan, err := s.resolveSubmissionCarryForwardPlan(ctx, task, slug, headSHA, events, loadOrders)
	if err != nil {
		return nil, err
	}
	return fields(scope, baseline, plan), nil
}

func (s *Service) resolveSubmissionCarryForwardPlan(ctx context.Context, task core.Task, slug, headSHA string, events []core.Event, loadOrders func() ([]core.WorkOrder, error)) (*store.SubmissionCarryForwardPlan, error) {
	coverage, err := s.Store.ListSeatApprovalCoverage(ctx, task.ID)
	if err != nil {
		return nil, err
	}
	if len(coverage) == 0 {
		return nil, nil
	}
	orders, err := loadOrders()
	if err != nil {
		return nil, err
	}
	hPrev := store.LatestReviewedRoundHead(events, orders)
	if hPrev == "" {
		return &store.SubmissionCarryForwardPlan{HeadSHA: headSHA, Reset: true}, nil
	}
	ancestry, ancErr := s.submissionAncestry(ctx, slug, hPrev, headSHA)
	if ancErr != nil || ancestry.BehindBy > 0 || ancestry.Status != "ahead" {
		return &store.SubmissionCarryForwardPlan{HeadSHA: headSHA, Reset: true}, nil
	}
	findings, err := s.Store.ListTaskFindings(ctx, task.ID)
	if err != nil {
		return nil, err
	}
	allFindingsHaveLocations := true
	openBlockingPaths := make(map[string]bool)
	for _, f := range findings {
		if f.Severity.IsBlocking() && f.Status == core.FindingLedgerOpen {
			loc := store.NormalizeFindingPath(f.Location)
			if loc == "" {
				allFindingsHaveLocations = false
			} else {
				openBlockingPaths[loc] = true
			}
		}
	}
	if len(openBlockingPaths) == 0 {
		allFindingsHaveLocations = false
	}
	plan := &store.SubmissionCarryForwardPlan{HeadSHA: headSHA}
	for _, cov := range coverage {
		if cov.ApprovedHeadSHA != hPrev {
			seatAnc, seatErr := s.submissionAncestry(ctx, slug, cov.ApprovedHeadSHA, headSHA)
			if seatErr != nil || seatAnc.BehindBy > 0 || seatAnc.Status != "ahead" {
				continue
			}
		}
		inScope := false
		if allFindingsHaveLocations {
			diff, diffErr := s.reviewDiffBetween(ctx, slug, cov.ApprovedHeadSHA, headSHA)
			if diffErr == nil {
				changed := core.DiffChangedPaths(diff)
				inScope = true
				for _, p := range changed {
					cp := store.NormalizeChangedDiffPath(p)
					if cp == "" || !openBlockingPaths[cp] {
						inScope = false
						break
					}
				}
			}
		}
		if inScope {
			plan.CarriedSeats = append(plan.CarriedSeats, core.CarriedSeatApproval{
				SeatIndex:         cov.SeatIndex,
				ApprovedHeadSHA:   cov.ApprovedHeadSHA,
				CarriedFromRound:  cov.ReviewRound,
				ReviewWorkOrderID: cov.ReviewWorkOrderID,
				CoveredPaths:      append([]string(nil), cov.CoveredPaths...),
			})
		} else {
			plan.DeltaTargets = append(plan.DeltaTargets, store.SubmissionCarryForwardDeltaTarget{
				SeatIndex:   cov.SeatIndex,
				BaselineSHA: cov.ApprovedHeadSHA,
				HeadSHA:     headSHA,
			})
		}
	}
	// Zero-order guard: a round must open at least one review work order.
	nextRound := 1
	for _, o := range orders {
		if o.Stage == core.StageReview && o.ReviewRound >= nextRound {
			nextRound = o.ReviewRound + 1
		}
	}
	cfg, cfgErr := s.config(ctx)
	if cfgErr == nil {
		if seats, seatErr := dispatch.ResolveTaskReviewRoundSeats(ctx, s.Store, cfg, task, nextRound); seatErr == nil {
			if len(plan.CarriedSeats) >= seats.SeatCount {
				if task.SetupContract.LaterRoundReviewScope() == store.ReviewScopeDelta {
					for _, cs := range plan.CarriedSeats {
						plan.DeltaTargets = append(plan.DeltaTargets, store.SubmissionCarryForwardDeltaTarget{
							SeatIndex:   cs.SeatIndex,
							BaselineSHA: cs.ApprovedHeadSHA,
							HeadSHA:     headSHA,
						})
					}
				} else {
					plan.DeltaTargets = nil
				}
				plan.CarriedSeats = nil
			}
		}
	}
	return plan, nil
}

// submissionAncestry reads GitHub's comparison of base with head.
func (s *Service) submissionAncestry(ctx context.Context, slug, base, head string) (github.CompareAncestryResult, error) {
	if s.SubmissionAncestry != nil {
		return s.SubmissionAncestry(ctx, slug, base, head)
	}
	forgeCtx, err := s.workspaceForgeContext(ctx, slug)
	if err != nil {
		return github.CompareAncestryResult{}, err
	}
	return github.CompareAncestry(forgeCtx, slug, base, head)
}

// submittedHeadRiskOrder names the open risk order of the submitted head and
// base, or nothing when the head needed none: the mode is off, the tier is
// high, or a completed head risk order already covered every changed path.
func (s *Service) submittedHeadRiskOrder(ctx context.Context, taskID string, request *store.HeadRiskOrderRequest) (string, error) {
	if request == nil {
		return "", nil
	}
	orders, err := s.Store.ListTaskRiskOrders(ctx, taskID)
	if err != nil {
		return "", err
	}
	if order, ok := store.HeadRiskOrderFor(orders, request.Subject.HeadSHA); ok && order.Subject.Key() == request.Subject.Key() && order.Open() {
		return order.Order.ID, nil
	}
	return "", nil
}

func (s *Service) discoverDocumentationPolicy(ctx context.Context, slug, revision string) github.DocumentationPolicyDiscovery {
	if s.DiscoverDocumentationPolicy != nil {
		return s.DiscoverDocumentationPolicy(ctx, slug, revision)
	}
	client := s.GitHubApps
	if client == nil {
		client = github.DefaultAppClient
	}
	workspace, _ := store.WorkspaceFromContext(ctx)
	return client.DiscoverDocumentationPolicy(ctx, s.WorkspaceGitHubApps, workspace, slug, revision)
}

func (s *Service) discoverRiskDeclaration(ctx context.Context, slug, revision string) riskpolicy.DeclarationInput {
	if s.DiscoverRiskDeclaration != nil {
		return s.DiscoverRiskDeclaration(ctx, slug, revision)
	}
	client := s.GitHubApps
	if client == nil {
		client = github.DefaultAppClient
	}
	workspace, _ := store.WorkspaceFromContext(ctx)
	return client.DiscoverRiskDeclaration(ctx, s.WorkspaceGitHubApps, workspace, slug, revision)
}

// recordSubmissionPathRisk records a submitted head's path minimums through
// the operation refresh also uses. A task whose frozen risk mode is off makes
// no risk read, and a head already rated reads nothing again
// (req-risk-based-review AC-1.1, AC-5.1, AC-5.4).
func (s *Service) recordSubmissionPathRisk(ctx context.Context, task core.Task, slug, baseSHA, headSHA string, changedPaths func(context.Context) ([]string, error), changedFiles func(context.Context) ([]riskpolicy.FileLines, error)) error {
	if !task.SetupContract.Risk.Enabled() {
		return nil
	}
	_, _, err := dispatch.RecordHeadPathRisk(ctx, s.Store, dispatch.HeadPathRiskInput{
		Task: task, Repository: slug, BaseSHA: baseSHA, HeadSHA: headSHA,
		Declaration: s.discoverRiskDeclaration, ChangedPaths: changedPaths, ChangedFiles: changedFiles,
	})
	return err
}

// refuseMissingRepository refuses a submission whose task repository is not in
// the workspace configuration. Without it Conveyor cannot tell whether
// documentation rules apply.
func refuseMissingRepository(repo string) error {
	return refuseChange(store.Refusef("repo %s not found", repo), "submission_repo_missing", core.RefusalOperator, "Restore the configuration of task repository "+repo+".", core.RefusalUnchangedChange)
}

// refuseDocumentationRead refuses a submission because the declaration at
// where is not proven absent and cannot be used. reason is fixed text, so the
// message is safe to show. An operator checks the failed read, except after a
// used-up GitHub request limit: nothing is broken then, so the calling agent
// submits again, as text says, once the limit resets.
func refuseDocumentationRead(where, state, reason string, limit *github.RequestLimit, check, text string) error {
	cause := store.Refusef("submission refused before side effects: documentation declaration %s at %s: %s", state, where, reason)
	if limit == nil {
		return refuseChange(cause, "docs_declaration", core.RefusalOperator, check, core.RefusalUnchangedChange)
	}
	cause = store.Refusef("%s; the workspace's GitHub App has used up its GitHub request limit", cause)
	return core.NewRefusal(cause, "docs_declaration", cause.Error(), core.RefusalUnchangedChange, limitResetStep(limit.RetryAt, text))
}

// documentationSubmissionEvidence returns the evidence of a usable
// declaration, or nil when the read proved that there is none. Every other
// state refuses: a failed read is no proof, and passing it would drop the
// repository's rules. again is the act that the caller repeats after a used-up
// request limit.
func documentationSubmissionEvidence(ctx context.Context, taskID, headSHA string, target github.SubmissionPullRequest, paths []string, declaration github.DocumentationPolicyDiscovery, again string) (*core.DocumentationGateEvidence, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch declaration.State {
	case "absent":
		return nil, nil
	case "present":
		if declaration.Revision != target.Base.SHA || declaration.Policy == nil {
			return nil, refuseChange(store.Refusef("submission refused before side effects: documentation declaration revision mismatch"), "docs_revision", core.RefusalThisAgent, "Check the documentation policy at the pull request base.", core.RefusalUnchangedChange)
		}
		policyJSON, err := json.Marshal(declaration.Policy)
		if err != nil {
			return nil, err
		}
		evidence, err := store.NormalizeDocumentationGateEvidence(ctx, core.DocumentationGateEvidence{
			TaskID: taskID, HeadSHA: headSHA, BaseSHA: target.Base.SHA,
			PolicyJSON: policyJSON, ChangedPaths: paths,
			AgentAuthoredBody: github.AgentAuthoredPullRequestBody(target.Body),
		})
		if err != nil {
			return nil, store.Refuse(fmt.Errorf("submission refused before side effects: %w", err))
		}
		return &evidence, nil
	default:
		state, reason := declaration.State, declaration.Reason
		if state != "malformed" && state != "unavailable" {
			state = "unknown"
		}
		if reason == "" {
			reason = "Conveyor could not determine whether the documentation declaration exists"
		}
		base := "base " + target.Base.SHA
		return nil, refuseDocumentationRead(base, state, reason, declaration.Limit, "Check the documentation declaration at "+base+".", again)
	}
}

// A dispatched refresh retains its existing handoff, but its conflict-fix head
// still needs documentation admission before the order/job completion. The
// rules that count are those at the pull request's own base commit: the base
// branch can move while the fix is written, and its new head can hold other
// rules. So the pull request is read and matched to the fix first, and the
// declaration is read once, at that base.
func (s *Service) dispatchedRefreshDocumentationAdmission(ctx context.Context, cfg *config.Config, task core.Task, head string) (*core.DocumentationGateEvidence, github.SubmissionPullRequest, bool, error) {
	repo, ok := cfg.Repo(task.Repo)
	if !ok {
		return nil, github.SubmissionPullRequest{}, false, refuseMissingRepository(task.Repo)
	}
	if repo.GitHub == "" {
		return nil, github.SubmissionPullRequest{}, false, nil
	}
	var target github.SubmissionPullRequest
	var err error
	forgeCtx := ctx
	lookup := s.SubmissionPR
	if lookup == nil {
		if forgeCtx, err = s.conflictFixForgeContext(ctx, repo.GitHub); err != nil {
			return nil, target, true, err
		}
		lookup = github.SubmissionPRForBranch
	}
	for attempt := range 3 {
		target, err = lookup(forgeCtx, repo.GitHub, task.Branch)
		// A read before the reset time can only fail again.
		if _, limited := github.RateLimitRetryAt(err); limited {
			break
		}
		if err == nil || !github.IsTransientReadError(err) || attempt == 2 {
			break
		}
		select {
		case <-ctx.Done():
			return nil, target, true, ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 100 * time.Millisecond):
		}
	}
	unreadable := func(cause error) error {
		return submissionLimit(refuseChangeSafe(store.Refuse(fmt.Errorf("read conflict-fix pull request: %w", cause)), "refresh_pr_read", "Conveyor cannot read the conflict-fix pull request.", core.RefusalThisAgent, "Check that the conflict-fix pull request exists and GitHub can read it."), conflictFixStep)
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, target, true, ctxErr
		}
		return nil, target, true, unreadable(err)
	}
	// The lookup answers a branch without an open pull request with a zero
	// value and no error.
	if target.Number <= 0 {
		return nil, target, true, unreadable(errors.New("the branch has no open pull request"))
	}
	if target.Head.SHA != head || target.Head.Ref != task.Branch || target.Base.Ref != task.BaseBranch {
		return nil, target, true, refuseChange(store.Refusef("submission refused before side effects: documentation declaration pull request does not match the conflict-fix head and branch"), "refresh_pr_binding", core.RefusalThisAgent, "Match the pull request head and branch to the conflict fix.", core.RefusalUnchangedChange)
	}
	// Without a base commit there is no revision to read the rules at.
	if target.Base.SHA == "" {
		return nil, target, true, unreadable(errors.New("the pull request names no base commit"))
	}
	declaration := s.discoverDocumentationPolicy(ctx, repo.GitHub, target.Base.SHA)
	if declaration.State != "present" {
		evidence, err := documentationSubmissionEvidence(ctx, task.ID, head, target, nil, declaration, conflictFixStep)
		return evidence, target, true, err
	}
	comparison := task
	comparison.ReviewedHeadSHA, comparison.BaseBranch = head, target.Base.SHA
	changedPaths := s.SubmissionChangedPaths
	if changedPaths == nil && s.Dispatcher != nil {
		changedPaths = s.Dispatcher.ReviewChangedPaths
	}
	if changedPaths == nil {
		changedPaths = dispatch.ReviewBranchChangedPaths
	}
	paths, err := changedPaths(forgeCtx, cfg, comparison)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, target, true, ctxErr
		}
		return nil, target, true, submissionLimit(refuseChangeSafe(store.Refuse(fmt.Errorf("resolve documentation admission changed paths: %w", err)), "docs_paths", "Conveyor cannot list the changed paths for the documentation check.", core.RefusalThisAgent, "Check that GitHub can read the commits of the documentation comparison."), conflictFixStep)
	}
	evidence, err := documentationSubmissionEvidence(ctx, task.ID, head, target, paths, declaration, conflictFixStep)
	return evidence, target, true, err
}

// conflictFixForgeContext is the workspace's GitHub access for a conflict fix
// whose refresh is already dispatched, or the refusal that names its remedy.
func (s *Service) conflictFixForgeContext(ctx context.Context, repository string) (context.Context, error) {
	forgeCtx, err := s.workspaceForgeContext(ctx, repository)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, submissionLimit(refuseChangeSafe(store.Refuse(fmt.Errorf("resolve conflict-fix forge context: %w", err)), "refresh_forge", "Conveyor cannot reach GitHub for the conflict fix.", core.RefusalOperator, "Check the GitHub access of the workspace for the conflict fix."), conflictFixStep)
	}
	return forgeCtx, nil
}

// repairRefreshTaskLink writes the task link into the pull request that the
// admission read when the managed region has none or a wrong one. The shortcut
// for a dispatched refresh skips the ordinary body update, so an old plain
// task ID would otherwise stay. A region that already names the task correctly
// gets no write, even when its other generated lines are out of date.
func (s *Service) repairRefreshTaskLink(ctx context.Context, task core.Task, repository string, target github.SubmissionPullRequest) error {
	bodyContext := dispatch.PRBodyContext{PublicURL: s.PublicURL, Repository: repository}
	if github.HasManagedTaskLink(target.Body, dispatch.PRBody(task, bodyContext)) {
		return nil
	}
	evidence, err := s.taskVerificationEvidence(ctx, task.ID)
	if err != nil {
		return err
	}
	forgeCtx := ctx
	reconcile := s.ReconcileSubmissionPR
	if reconcile == nil {
		if forgeCtx, err = s.conflictFixForgeContext(ctx, repository); err != nil {
			return err
		}
		reconcile = github.ReconcileSubmissionPR
	}
	if err = reconcile(forgeCtx, repository, target, dispatch.PRBody(task, bodyContext, evidence...)); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return submissionLimit(refuseChangeSafe(store.Refuse(fmt.Errorf("reconcile pull request body: %w", err)), "pr_body_sync", "Conveyor cannot update the task link in the pull request body.", core.RefusalThisAgent, "Check that Conveyor can update the pull request body."), conflictFixStep)
	}
	return nil
}

// observeSubmissionPR reads the branch PR immediately and re-reads a valid PR
// on the task branch and base whose head still differs from the pushed head,
// because GitHub updates a PR head asynchronously after a push. Only exact
// equality is accepted; exhaustion keeps the pull_request_head_mismatch
// refusal for the final observed head. Missing, mis-based, malformed, and
// forge-failed reads keep their existing refusal without mismatch retries.
func (s *Service) observeSubmissionPR(ctx, forgeCtx context.Context, lookup func(context.Context, string, string) (github.SubmissionPullRequest, error), repo, branch, base, head, step string) (github.SubmissionPullRequest, error) {
	for attempt := 0; ; attempt++ {
		target, err := lookup(forgeCtx, repo, branch)
		if err != nil {
			return github.SubmissionPullRequest{}, submissionLimit(refuseChangeSafe(store.Refuse(fmt.Errorf("read pull request for branch %s expected head %s: %w", branch, head, err)), "pr_read", "Conveyor cannot read the pull request of branch "+branch+".", core.RefusalThisAgent, "Check that GitHub can read the pull request of the branch."), step)
		}
		lagging := target.Number > 0 && target.Head.Ref == branch && target.Base.Ref == base && target.Head.SHA != head
		if !lagging || attempt >= len(submissionPRHeadBackoff) {
			if err = github.ValidateSubmissionPR(target, branch, base, head); err != nil {
				return github.SubmissionPullRequest{}, store.Refuse(err)
			}
			return target, nil
		}
		if err = s.waitSubmissionPR(ctx, submissionPRHeadBackoff[attempt]); err != nil {
			return github.SubmissionPullRequest{}, refuseChangeSafe(store.Refuse(fmt.Errorf("read pull request for branch %s expected head %s observed head %s: %w", branch, head, target.Head.SHA, err)), "pr_head_wait", "The pull request of branch "+branch+" still shows head "+target.Head.SHA+", not "+head+".", core.RefusalThisAgent, "Check the published head of the pull request, then submit again.")
		}
	}
}

func (s *Service) waitSubmissionPR(ctx context.Context, delay time.Duration) error {
	if s.SubmissionPRWait != nil {
		return s.SubmissionPRWait(ctx, delay)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// submissionJobReady validates the job selected by the order itself, never
// the task's latest job.
func (s *Service) submissionJobReady(ctx context.Context, order core.WorkOrder) error {
	jobs, err := s.Store.ListJobs(ctx, order.TaskID)
	if err != nil {
		return err
	}
	for _, job := range jobs {
		if job.ID == order.JobID {
			return store.ValidateSubmissionJob(order, job, true)
		}
	}
	return store.ValidateSubmissionJob(order, core.Job{}, false)
}

func (s *Service) completeDisputeEscalation(ctx context.Context, order core.WorkOrder, headSHA string, escalation *store.DisputeEscalation, findingDispositions []core.FindingDisposition, notes string) error {
	order.State = core.WorkOrderSubmitted
	order.HeadSHA = headSHA
	_, err := taskops.ExecuteWorkOrder(ctx, s.Store, order.TaskID, core.WorkOrderCmdSubmitForReview, func(lease taskops.TaskLease) (core.Job, error) {
		return s.Store.SubmitImplementationCommand(ctx, lease, store.ImplementationSubmission{Order: order, EndedAt: time.Now().UTC(), DisputeEscalation: escalation, FindingDispositions: findingDispositions, SubmissionNotes: notes})
	})
	return err
}

// completeImplementationSubmission records the submitted order and completes
// its own job atomically, with the head's risk order effects when headRisk is
// set; a completion failure leaves none of them written
// (component-submission-merge invariants 20 and 68).
func (s *Service) completeImplementationSubmission(ctx context.Context, order core.WorkOrder, headSHA string, documentationChecked bool, documentation *core.DocumentationGateEvidence, reviewSeats store.SubmissionReviewSeats, headRisk *store.HeadRiskOrderRequest, governance core.SubmissionGovernanceResult, findingDispositions []core.FindingDisposition, resetSeatCoverage bool, decisions *taskops.DecisionBatch, notes string) error {
	order.State = core.WorkOrderSubmitted
	order.HeadSHA = headSHA
	if governance.Attached == nil {
		governance.Attached = []core.SubmissionGovernanceCandidate{}
	}
	if governance.Skipped == nil {
		governance.Skipped = []core.SubmissionGovernanceCandidate{}
	}
	_, err := taskops.ExecuteWorkOrder(ctx, s.Store, order.TaskID, core.WorkOrderCmdSubmitForReview, func(lease taskops.TaskLease) (core.Job, error) {
		return s.Store.SubmitImplementationCommand(ctx, lease, store.ImplementationSubmission{Order: order, EndedAt: time.Now().UTC(), DocumentationChecked: documentationChecked, DocumentationEvidence: documentation, ReviewSeats: reviewSeats, HeadRisk: headRisk, Governance: &governance, FindingDispositions: findingDispositions, ResetSeatCoverage: resetSeatCoverage, Decisions: decisions, SubmissionNotes: notes})
	})
	return err
}

// conflictRefreshScope is the minimum refresh scope for an authored conflict
// resolution: the frozen policy, with none raised to delta.
func conflictRefreshScope(task core.Task) string {
	scope := task.SetupContract.RefreshReview
	if scope == "" || scope == config.RefreshReviewNone {
		scope = config.RefreshReviewDelta
	}
	return scope
}

// dispatchedRefresh is the proven refresh already engaged for a conflict-fix
// head: its current unsuperseded stage orders and the round they form.
type dispatchedRefresh struct {
	Stage  core.Stage
	Round  int
	Orders []string
}

// dispatchedConflictRefresh proves that a refresh for exactly this claimed
// conflict-fix order's head already exists. The task must be in the same
// workspace with a stale approval bound to the order's baseline and head at
// no less than the conflict refresh scope, and the newest unsuperseded refresh
// orders of the task's frozen next stage must contract that same baseline,
// head, and scope. A matching task field or stale approval alone proves
// nothing.
func (s *Service) dispatchedConflictRefresh(ctx context.Context, task core.Task, order core.WorkOrder, head string) (dispatchedRefresh, bool, error) {
	if order.ReasonCode != "merge-conflict" || (order.State != core.WorkOrderClaimed && order.State != core.WorkOrderSubmitted) || order.TaskID != task.ID {
		return dispatchedRefresh{}, false, nil
	}
	baseline := order.BaselineSHA
	if baseline == "" {
		baseline = task.ApprovedHeadSHA
	}
	minimum := conflictRefreshScope(task)
	if !task.ApprovalStale || baseline == "" || task.RefreshBaselineSHA != baseline || task.RefreshHeadSHA != head || !refreshScopeCovers(task.RefreshReviewScope, minimum) {
		return dispatchedRefresh{}, false, nil
	}
	stage := core.StageReview
	if task.SetupContract.VerifyStage {
		stage = core.StageVerify
	}
	orders, err := s.Store.ListTaskWorkOrders(ctx, task.ID)
	if err != nil {
		return dispatchedRefresh{}, false, err
	}
	events, err := s.Store.ListCompactEvents(ctx, task.ID)
	if err != nil {
		return dispatchedRefresh{}, false, err
	}
	// Only stage orders created after this conflict-fix order can belong to
	// a refresh for its head; older rounds are unrelated history.
	current := make([]core.WorkOrder, 0)
	for _, candidate := range store.CurrentReviewOrders(orders, events) {
		if candidate.Stage == stage && !candidate.CreatedAt.Before(order.CreatedAt) {
			current = append(current, candidate)
		}
	}
	refresh := dispatchedRefresh{Stage: stage}
	if stage == core.StageReview {
		for _, candidate := range current {
			if candidate.ReviewRound > refresh.Round {
				refresh.Round = candidate.ReviewRound
			}
		}
	}
	for _, candidate := range current {
		if stage == core.StageReview && candidate.ReviewRound != refresh.Round {
			continue
		}
		if candidate.State == core.WorkOrderCancelled || candidate.State == core.WorkOrderStale || candidate.State == core.WorkOrderTimedOut {
			return dispatchedRefresh{}, false, nil
		}
		if candidate.HeadSHA != head || candidate.BaselineSHA != baseline || !refreshScopeCovers(candidate.ReviewScope, minimum) {
			return dispatchedRefresh{}, false, nil
		}
		if stage == core.StageReview && candidate.ReviewKind != "refresh" {
			return dispatchedRefresh{}, false, nil
		}
		refresh.Orders = append(refresh.Orders, candidate.ID)
	}
	if len(refresh.Orders) == 0 {
		return dispatchedRefresh{}, false, nil
	}
	return refresh, true, nil
}

func refreshScopeCovers(scope, minimum string) bool {
	return scope == minimum || scope == config.RefreshReviewFull
}

// completeDispatchedRefresh completes the claimed conflict-fix order and its
// own job once. The existing refresh keeps its round, seats, and dispatch; an
// admitted review seat count is recorded unused and never becomes the order's
// declaration (feature-review-seat-minimum RS-4).
func (s *Service) completeDispatchedRefresh(ctx context.Context, cfg *config.Config, task core.Task, order core.WorkOrder, head string, refresh dispatchedRefresh, target github.SubmissionPullRequest, documentationChecked bool, documentation *core.DocumentationGateEvidence, reviewSeats *int, findingDispositions []core.FindingDisposition, notes string) (map[string]any, error) {
	if err := s.submissionJobReady(ctx, order); err != nil {
		return nil, err
	}
	repo, _ := cfg.Repo(task.Repo)
	// The link is repaired while the claim is still live, so a failed write
	// refuses and the same session can submit the same head again.
	if repo.GitHub != "" {
		if err := s.repairRefreshTaskLink(ctx, task, repo.GitHub, target); err != nil {
			return nil, err
		}
	}
	// The refresh that owns this head rated it when it began; a head without
	// that rating is rated here before the order completes. Without the pull
	// request's base commit the rating cannot be completed, so it is high
	// (req-risk-based-review AC-5.1, AC-5.4; component-risk-review invariant 7).
	if err := s.recordSubmissionPathRisk(ctx, task, repo.GitHub, "", head, func(context.Context) ([]string, error) {
		return nil, fmt.Errorf("the pull request base commit is unknown")
	}, nil); err != nil {
		return nil, err
	}
	governance := core.SubmissionGovernanceResult{Attached: []core.SubmissionGovernanceCandidate{}, Skipped: []core.SubmissionGovernanceCandidate{}}
	if err := s.completeImplementationSubmission(ctx, order, head, documentationChecked, documentation, store.SubmissionReviewSeats{Unused: reviewSeats}, nil, governance, findingDispositions, task.ApprovalStale, nil, notes); err != nil {
		return nil, err
	}
	result := map[string]any{"pr_url": s.recordedPRURL(ctx, task.ID), "review_execution": cfg.Routing.Stages["review"].Execution, "await_review": true, "refresh_already_dispatched": true, "governance": governance}
	if refresh.Stage == core.StageVerify {
		result["next_stage"] = refresh.Stage
	} else {
		result["review_round"] = refresh.Round
	}
	return withReviewSeatsResult(result, reviewSeats, false), nil
}

// submissionReplayResult answers a same-session, same-head replay of an
// already submitted order from durable state alone: no PR, context, order,
// job, approval, stage, or queue write. Success requires proof that the whole
// handoff was accepted, not only the atomic order/job completion: either the
// first task transition after this order's submission record is its own
// stage.advance from running, or, for a conflict fix completed against an
// existing refresh, that head-bound refresh is still the current one. A
// partial submission, such as one whose stale-approval mark or stage advance
// failed after completion, is refused explicitly and never reported as a
// handoff.
func (s *Service) submissionReplayResult(ctx context.Context, order core.WorkOrder) (map[string]any, error) {
	jobs, err := s.Store.ListJobs(ctx, order.TaskID)
	if err != nil {
		return nil, err
	}
	completed := false
	for _, job := range jobs {
		if job.ID == order.JobID {
			completed = job.State == core.JobDone
		}
	}
	if !completed {
		cause := store.Refusef("work order %s was submitted at head %s but its job %s is not complete; recovery is an operator action", order.ID, order.HeadSHA, order.JobID)
		return nil, core.NewRefusal(cause, "submission_job_incomplete",
			"Work order "+order.ID+" was submitted at head "+order.HeadSHA+", but its job "+order.JobID+" is not complete.",
			unchangedReplay+" The submission job is not complete.",
			core.RefusalStatusStep(core.RefusalOperator, "Read the task status to check the unfinished job.", order.TaskID))
	}
	task, err := s.Store.GetTask(ctx, order.TaskID)
	if err != nil {
		return nil, err
	}
	advanced, err := s.submissionStageAdvanced(ctx, order)
	if err != nil {
		return nil, err
	}
	refresh, refreshed := dispatchedRefresh{}, false
	if !advanced {
		if fastClosed, fcErr := s.submissionPolishFastClosed(ctx, order); fcErr != nil {
			return nil, fcErr
		} else if fastClosed {
			result := map[string]any{
				"advisory_polish_fast_closed": true,
				"head_sha":                    order.HeadSHA,
				"await_review":                false,
				"replayed":                    true,
			}
			if prURL := s.recordedPRURL(ctx, task.ID); prURL != "" {
				result["pr_url"] = prURL
			}
			return result, nil
		}
		if escalated, round, escErr := s.submissionDisputeEscalated(ctx, order); escErr != nil {
			return nil, escErr
		} else if escalated {
			result := map[string]any{
				"dispute_escalated": true,
				"gate_kind":         string(core.GateKindFindingDispute),
				"head_sha":          order.HeadSHA,
				"await_review":      false,
				"replayed":          true,
			}
			if round > 0 {
				result["review_round"] = round
			}
			if prURL := s.recordedPRURL(ctx, task.ID); prURL != "" {
				result["pr_url"] = prURL
			}
			return result, nil
		}
		if refresh, refreshed, err = s.dispatchedConflictRefresh(ctx, task, order, order.HeadSHA); err != nil {
			return nil, err
		}
	}
	if !advanced && !refreshed {
		cause := store.Refusef("work order %s was submitted at head %s but its review handoff was not recorded (no stage advance or head-bound refresh); the submission is partial and recovery is an operator action", order.ID, order.HeadSHA)
		return nil, core.NewRefusal(cause, "submission_handoff_missing",
			"Work order "+order.ID+" was submitted at head "+order.HeadSHA+", but Conveyor recorded no review handoff for it.",
			unchangedReplay+" No review handoff exists.",
			core.RefusalStatusStep(core.RefusalOperator, "Read the task status to check where review stopped.", order.TaskID))
	}
	cfg, err := s.config(ctx)
	if err != nil {
		return nil, err
	}
	if task.SetupContract.HasFrozenPolicy() {
		cfg = cfg.WithPolicy(task.SetupContract)
	}
	result := map[string]any{"pr_url": s.recordedPRURL(ctx, task.ID, order.ID), "review_execution": cfg.Routing.Stages["review"].Execution, "await_review": true, "replayed": true}
	if refreshed {
		result["pr_url"] = s.recordedPRURL(ctx, task.ID)
		result["refresh_already_dispatched"] = true
		if refresh.Stage == core.StageReview {
			result["review_round"] = refresh.Round
		}
	}
	if task.SetupContract.VerifyStage {
		result["next_stage"] = core.StageVerify
	}
	// A replay names the head's risk order from durable state and creates
	// none (req-risk-based-review AC-12.6).
	if task.SetupContract.Risk.Enabled() && !refreshed {
		orders, riskErr := s.Store.ListTaskRiskOrders(ctx, task.ID)
		if riskErr != nil {
			return nil, riskErr
		}
		if risk, ok := store.HeadRiskOrderFor(orders, order.HeadSHA); ok {
			result["risk_work_order_id"] = risk.Order.ID
		}
	}
	governance, recorded, governanceErr := s.replaySubmissionGovernance(ctx, order)
	if governanceErr != nil {
		return nil, governanceErr
	}
	if recorded {
		result["governance"] = governance
	}
	// The replay reports the recorded declaration and never rewrites it
	// (feature-review-seat-minimum RS-4).
	if order.DeclaredReviewSeats != nil {
		return withReviewSeatsResult(result, order.DeclaredReviewSeats, true), nil
	}
	if refreshed {
		unused, unusedErr := s.recordedUnusedReviewSeats(ctx, order)
		if unusedErr != nil {
			return nil, unusedErr
		}
		return withReviewSeatsResult(result, unused, false), nil
	}
	return result, nil
}

// submissionDisputeEscalated reports whether order completed by escalating
// a finding dispute to gate.finding_dispute.
func (s *Service) submissionDisputeEscalated(ctx context.Context, order core.WorkOrder) (bool, int, error) {
	events, err := s.Store.ListCompactEvents(ctx, order.TaskID)
	if err != nil {
		return false, 0, err
	}
	for _, event := range events {
		if event.Kind != store.FindingDisputeEscalatedEventKind {
			continue
		}
		var payload struct {
			WorkOrderID string `json:"work_order_id"`
			ReviewRound int    `json:"review_round"`
		}
		if json.Unmarshal(event.Payload, &payload) == nil && payload.WorkOrderID == order.ID {
			return true, payload.ReviewRound, nil
		}
	}
	return false, 0, nil
}

// submissionStageAdvanced reports whether the first task transition recorded
// after this order's submission is the submission's own stage.advance from
// running. Stale marking and refresh-head advancement precede that advance in
// the same locked handoff, so the advance proves them too.
func (s *Service) submissionStageAdvanced(ctx context.Context, order core.WorkOrder) (bool, error) {
	events, err := s.Store.ListCompactEvents(ctx, order.TaskID)
	if err != nil {
		return false, err
	}
	submitted := -1
	for i, event := range events {
		if event.Kind != "work_order.updated" || event.JobID != order.JobID {
			continue
		}
		var recorded struct {
			ID      string              `json:"id"`
			State   core.WorkOrderState `json:"state"`
			HeadSHA string              `json:"head_sha"`
		}
		if json.Unmarshal(event.Payload, &recorded) == nil && recorded.ID == order.ID && recorded.State == core.WorkOrderSubmitted && recorded.HeadSHA == order.HeadSHA {
			submitted = i
			break
		}
	}
	if submitted < 0 {
		return false, nil
	}
	for _, event := range events[submitted+1:] {
		if event.Kind != "task.state_changed" {
			continue
		}
		var transition struct {
			From    core.TaskState   `json:"from"`
			Command core.TaskCommand `json:"command"`
		}
		if json.Unmarshal(event.Payload, &transition) != nil {
			return false, nil
		}
		return transition.Command == core.TaskStageAdvance && transition.From == core.TaskRunning, nil
	}
	return false, nil
}

// recordedPRURL reads the newest recorded pull_request.opened URL, optionally
// for one work order.
func (s *Service) recordedPRURL(ctx context.Context, taskID string, workOrderID ...string) string {
	events, err := s.Store.ListCompactEvents(ctx, taskID)
	if err != nil {
		return ""
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind != "pull_request.opened" {
			continue
		}
		var payload struct {
			URL         string `json:"url"`
			WorkOrderID string `json:"work_order_id"`
		}
		if json.Unmarshal(events[i].Payload, &payload) != nil {
			continue
		}
		if len(workOrderID) > 0 && payload.WorkOrderID != workOrderID[0] {
			continue
		}
		return payload.URL
	}
	return ""
}

// PullRequestTemplate is the server-composed delivery contract; it contains no
// forge credential (req-delivery-and-forge AC-2.4; req-delivery-and-forge
// AC-7.1).
type PullRequestTemplate struct {
	TaskID        string `json:"task_id"`
	Repository    string `json:"repository"`
	RepositoryURL string `json:"repository_url"`
	Branch        string `json:"branch"`
	Base          string `json:"base"`
	Title         string `json:"title"`
	Body          string `json:"body"`
}

// PullRequestTemplate is a read. Its own submitted session may reread it so a
// conveyor submit retry can replay an already accepted handoff at the same
// head; submit_for_review still decides admission.
func (s *Service) PullRequestTemplate(ctx context.Context, id, session string) (PullRequestTemplate, error) {
	var result PullRequestTemplate
	order, err := s.authorizedForObservation(ctx, id, session)
	if err != nil {
		return result, err
	}
	if order.Stage != core.StageImplement {
		return result, store.Refusef("work order %s is not implement", id)
	}
	if err = s.enforce(ctx, order); err != nil {
		return result, err
	}
	task, err := s.Store.GetTask(ctx, order.TaskID)
	if err != nil {
		return result, err
	}
	cfg, err := s.config(ctx)
	if err != nil {
		return result, err
	}
	repo, ok := cfg.Repo(task.Repo)
	if !ok || repo.GitHub == "" {
		return result, store.Refusef("GitHub repository is required for submission")
	}
	// The command reads the template before it pushes, so this refusal stops
	// it before any push or pull request call.
	if err = s.admitTaskLink(cfg, task); err != nil {
		return result, err
	}
	evidence, err := s.taskVerificationEvidence(ctx, task.ID)
	if err != nil {
		return result, err
	}
	return PullRequestTemplate{TaskID: task.ID, Repository: repo.GitHub, RepositoryURL: repo.URL, Branch: task.Branch, Base: task.BaseBranch, Title: s.pullRequestTitle(ctx, task, repo.Base, task.Title), Body: dispatch.PRBody(task, dispatch.PRBodyContext{PublicURL: s.PublicURL, Repository: repo.GitHub}, evidence...)}, nil
}

// admitTaskLink refuses a GitHub submission whose pull request could not link
// to its task. It uses the function that renders the link, so it stops exactly
// the submissions that would write a plain task ID. A repository without
// GitHub has no pull request and needs no address. It only reads.
func (s *Service) admitTaskLink(cfg *config.Config, task core.Task) error {
	if repo, ok := cfg.Repo(task.Repo); !ok || repo.GitHub == "" {
		return nil
	}
	_, err := dispatch.CheckedTaskDashboardURL(s.PublicURL, task.Workspace, task.ID)
	if err == nil {
		return nil
	}
	code, step := "submission_public_url", "The person who runs the server must set "+config.PublicURLEnv+" on the daemon to a safe public HTTP or HTTPS dashboard address and restart it."
	if errors.Is(err, dispatch.ErrTaskLinkIdentity) {
		code, step = "submission_link_identity", "Check the task and workspace record."
	}
	return refuseChange(store.Refuse(fmt.Errorf("Conveyor cannot link this pull request to its task because %w.", err)), code, core.RefusalOperator, step, "This request changed nothing.")
}

// pullRequestTitle adds the kind of change to summary. Only a crate member
// needs a crate read. A failed read is logged and never blocks delivery: the
// title rules then leave out a tag that the crate could contradict.
func (s *Service) pullRequestTitle(ctx context.Context, task core.Task, repoBase, summary string) string {
	var facts dispatch.PullRequestCrateFacts
	if crateID := task.TaskCrateID(); crateID != "" {
		crate, err := s.readTitleCrate(ctx, crateID)
		if err != nil {
			s.logf("pull_request_title task_id=%s crate_id=%s crate_read=failed error=%q", task.ID, crateID, err)
		}
		facts = dispatch.PullRequestCrateFacts{
			Linked:             crate.ConsolidationTaskID != nil && *crate.ConsolidationTaskID == task.ID,
			TargetsCrateBranch: crate.Branch != nil && *crate.Branch == task.BaseBranch,
			LookupFailed:       err != nil,
		}
	}
	return dispatch.TaskPullRequestTitle(task, repoBase, facts, summary)
}

func (s *Service) readTitleCrate(ctx context.Context, crateID string) (store.CrateRecord, error) {
	crates, ok := s.Store.(store.CrateStore)
	if !ok {
		return store.CrateRecord{}, errors.New("the store keeps no crates")
	}
	return crates.GetCrate(ctx, crateID)
}

func (s *Service) taskVerificationEvidence(ctx context.Context, taskID string) ([]core.Artifact, error) {
	artifacts, err := s.Store.ListArtifactsForLineage(ctx, []core.LineageNode{{Type: core.LineageTask, ID: taskID}})
	if err != nil {
		return nil, fmt.Errorf("list verification evidence: %w", err)
	}
	evidence := make([]core.Artifact, 0)
	for _, artifact := range artifacts {
		if artifact.TaskID == taskID && artifact.EligibleVerificationEvidence() {
			artifact.DownloadURL = ""
			evidence = append(evidence, artifact)
		}
	}
	sort.Slice(evidence, func(i, j int) bool {
		if evidence[i].CreatedAt.Equal(evidence[j].CreatedAt) {
			return evidence[i].ID < evidence[j].ID
		}
		return evidence[i].CreatedAt.Before(evidence[j].CreatedAt)
	})
	return evidence, nil
}

// unchangedReplay is what a refused submission replay leaves.
const unchangedReplay = "The recorded head stays as it is."

// refuseChange is a refused submission whose message is the text cause had
// before, so direct error readers see no change. cause keeps its Refuse mark,
// and so its status (req-refusal-next-step AC-1.1, AC-1.3; DEC-184(1);
// feature-refusal-next-step change 3).
func refuseChange(cause error, code string, actor core.RefusalActor, step, unchanged string) error {
	return core.RefuseActor(cause, code, cause.Error(), unchanged, actor, step)
}

// refuseChangeSafe is a refused change submission whose message states the
// cause without the forge, driver, or token text that cause carries. The codes
// listed here first get the workspace's GitHub access. When the App gives none,
// no step about the pull request or the commits can help, so the refusal names
// the repository and the settings instead.
func refuseChangeSafe(cause error, code, message string, actor core.RefusalActor, step string) error {
	switch code {
	case "refresh_forge", "submission_diff", "governance_paths", "docs_paths":
		if access, ok := core.AppRepositoryAccessSentence(cause); ok {
			message, actor, step = access, core.RefusalOperator, core.AppRepositoryAccessStep
		}
	}
	return core.RefuseActor(cause, code, message, core.RefusalUnchangedChange, actor, step)
}

// refuseChangeWithoutStep is a refused change submission with no next step.
// It names the task status read (req-refusal-next-step AC-1.2).
func refuseChangeWithoutStep(cause error, code, taskID string) error {
	return core.RefuseWithoutStep(cause, code, cause.Error(), core.RefusalUnchangedChange, taskID)
}

// refuseRejectedHead refuses a submission of a head that review already
// rejected. Its one next step is a new commit; a dispute is its own request
// (req-refusal-next-step AC-1.1, AC-1.3).
func refuseRejectedHead(cause error, headSHA string) error {
	return core.RefuseInput(cause, "submitted_head_rejected", "Review already rejected head "+headSHA+".",
		core.RefusalUnchangedChange, "Push a new commit that addresses the findings.")
}

// refuseForgeContext refuses a submission or preview when Conveyor cannot
// resolve the workspace's GitHub access. The forge text stays in the cause.
// Missing App access has fixed text of its own, which names the repository.
func refuseForgeContext(cause error, unchanged string) error {
	message, step := "Conveyor cannot reach GitHub with the workspace's GitHub connection.", "Check the GitHub connection of the workspace."
	if access, ok := core.AppRepositoryAccessSentence(cause); ok {
		message, step = access, core.AppRepositoryAccessStep
	}
	return core.RefuseActor(cause, "forge_context", message, unchanged, core.RefusalOperator, step)
}

// The step that a used-up GitHub request limit leaves to the calling agent,
// by the act it repeats.
const (
	submitStep      = "Submit the same head again."
	previewStep     = "Run the preview again."
	conflictFixStep = "Submit the same conflict-fix head again."
)

// submissionLimit restates err, the refusal of a failed GitHub call, when the
// workspace's GitHub App has used up its request limit. The connection, the
// pull request and the commits are fine then, so the calling agent repeats its
// act once the limit resets, and no person acts. The step names the reset time
// only when GitHub gave one, rounded up to the second that a refusal shows, so
// it is never early. What did not change and the cause stay. Every other
// failure keeps err (req-refusal-next-step REQ-1, AC-1.3; DEC-255;
// component-submission-merge).
func submissionLimit(err error, text string) error {
	t, limited := github.RateLimitRetryAt(err)
	if !limited {
		return err
	}
	var old *core.Refusal
	if !errors.As(err, &old) {
		return err
	}
	return core.NewRefusal(old.Unwrap(), "submission_github_rate_limited", "The workspace's GitHub App has used up its GitHub request limit.", old.Unchanged, limitResetStep(t, text))
}

// limitResetStep leaves text to the calling agent, not before GitHub's reset
// time t. The time is rounded up to the second that a refusal shows, so it is
// never early. A zero t means that GitHub gave no time.
func limitResetStep(t time.Time, text string) *core.RefusalStep {
	step := &core.RefusalStep{Actor: core.RefusalThisAgent, Text: "Wait for the limit to reset. " + text}
	if !t.IsZero() {
		step.Text = text
		after := t.UTC().Truncate(time.Second)
		if after.Before(t) {
			after = after.Add(time.Second)
		}
		step.After = &after
	}
	return step
}
