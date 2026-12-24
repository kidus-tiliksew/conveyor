package store

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// ForgeFailure is the latest unresolved GitHub projection or merge failure
// that belongs in the needs-operator surface. AutomaticRetryExhausted is true
// when the failed publication already had its bounded automatic re-enqueue
// (feature-bounded-automatic-recovery AR-5), so only the operator can act.
type ForgeFailure struct {
	Category                string    `json:"category"`
	Detail                  string    `json:"detail"`
	Surface                 string    `json:"surface"`
	At                      time.Time `json:"at"`
	AutomaticRetryExhausted bool      `json:"automatic_retry_exhausted"`
	// VerificationDelivery is set when the failure is a verification summary
	// that Conveyor stopped retrying. Category is then its error class and
	// Detail the class's fixed text, or the text that names the workspace and
	// the repository when the GitHub App had no access.
	VerificationDelivery *StoppedVerificationDelivery `json:"verification_delivery,omitempty"`
}

// StoppedVerificationDelivery names the pull request and the summary generation
// that stopped, and the automatic rounds the delivery had before it stopped.
type StoppedVerificationDelivery struct {
	PRKey           string `json:"pr_key"`
	Generation      int    `json:"generation"`
	AutomaticRounds int    `json:"automatic_rounds"`
}

// ForgeFailureEventKinds lists every event kind LatestForgeFailure reads. A
// backend that filters a task's events before the reduction selects these
// kinds, and of work_order.updated only an implement order's update to
// submitted, so every backend reduces the same facts (component-next-action;
// component-submission-merge).
var ForgeFailureEventKinds = []string{
	"github_issue.publication_retry", "github_issue.publication_failed", "github_issue.publication_published",
	"review.publication_retry", "review.publication_failed", "review.publication_published",
	"merge.failed", "merge.confirmed", "merge.reconciled",
	"merge.blocked", "merge.conflict_cleared", "merge.conflict_fix_dispatched",
	"merge.conflict_recovery_blocked", "merge.conflict_dispatch_exhausted",
	VerificationDeliveryPlannedEvent, VerificationDeliveryFailedEvent,
	VerificationDeliveryRetryEvent, VerificationDeliveryPublishedEvent,
	"work_order.updated",
}

// forgeFailureSubmission is the part of a work_order.updated payload that
// records a completed implementation submission.
type forgeFailureSubmission struct {
	ID      string              `json:"id"`
	Stage   core.Stage          `json:"stage"`
	State   core.WorkOrderState `json:"state"`
	HeadSHA string              `json:"head_sha"`
}

// implementationSubmission reports the order ID and head of a
// work_order.updated event that records an implement order submitted with a
// head. Any other update, or a payload that does not decode, reports false.
func implementationSubmission(event core.Event) (string, string, bool) {
	if event.Kind != "work_order.updated" {
		return "", "", false
	}
	var order forgeFailureSubmission
	if json.Unmarshal(event.Payload, &order) != nil || order.Stage != core.StageImplement || order.State != core.WorkOrderSubmitted {
		return "", "", false
	}
	id, head := strings.TrimSpace(order.ID), strings.TrimSpace(order.HeadSHA)
	if id == "" || head == "" {
		return "", "", false
	}
	return id, head, true
}

// LatestForgeFailure reduces durable projection events to the current
// operator-actionable GitHub failure.
//
// A merge failure stays the operator's until a later event shows that the
// factory or an agent took it over: a dispatched conflict fix, a completed
// implementation submission whose head replaces the failed head, or a
// confirmed or reconciled merge. A merge request, an opened conflict episode,
// a cleared conflict, a failed or exhausted conflict dispatch, and an opened
// pull request do not answer it, and a later merge failure is the operator's
// again (req-operator-next-action AC-1.1; DEC-117(3); component-next-action;
// component-submission-merge).
//
// A stopped verification summary comes before every other failure, because only
// its own retry answers it and that retry is offered only while it is the
// failure stated. The others stay open behind it. Each pull request's stop ends
// with a retry, a publication or a newer summary of that pull request alone.
func LatestForgeFailure(events []core.Event) *ForgeFailure {
	var issue *ForgeFailure
	issueAutomatic := false
	reviews := make(map[string]*ForgeFailure)
	reviewAutomatic := make(map[string]bool)
	var merge *ForgeFailure
	// mergeHead is the head the open merge failure belongs to: the head its
	// payload names, or else the newest submitted head before it.
	mergeHead := ""
	submittedHead := ""
	submittedOrders := make(map[string]bool)
	var conflict *ForgeFailure
	stops := make(map[string]*ForgeFailure)
	generations := make(map[string]int)
	for _, event := range events {
		var payload struct {
			ReviewWorkOrderID  string `json:"review_work_order_id"`
			WorkOrderID        string `json:"work_order_id"`
			ForgeErrorCategory string `json:"forge_error_category"`
			LastError          string `json:"last_error"`
			Error              string `json:"error"`
			Automatic          bool   `json:"automatic"`
			HeadSHA            string `json:"head_sha"`
			ExpectedHeadSHA    string `json:"expected_head_sha"`
		}
		reviewKey := func() string {
			if payload.ReviewWorkOrderID != "" {
				return payload.ReviewWorkOrderID
			}
			return event.JobID
		}
		switch event.Kind {
		case "github_issue.publication_retry":
			if json.Unmarshal(event.Payload, &payload) == nil && payload.Automatic {
				issueAutomatic = true
			}
		case "github_issue.publication_failed":
			if json.Unmarshal(event.Payload, &payload) == nil {
				issue = &ForgeFailure{Category: payload.ForgeErrorCategory, Detail: payload.LastError, Surface: "GitHub issue publication", At: event.At, AutomaticRetryExhausted: issueAutomatic}
			}
		case "github_issue.publication_published":
			issue, issueAutomatic = nil, false
		case "review.publication_retry":
			if json.Unmarshal(event.Payload, &payload) == nil && payload.Automatic {
				reviewAutomatic[reviewKey()] = true
			}
		case "review.publication_failed":
			if json.Unmarshal(event.Payload, &payload) == nil {
				key := reviewKey()
				reviews[key] = &ForgeFailure{Category: payload.ForgeErrorCategory, Detail: payload.LastError, Surface: "GitHub review publication", At: event.At, AutomaticRetryExhausted: reviewAutomatic[key]}
			}
		case "review.publication_published":
			if json.Unmarshal(event.Payload, &payload) == nil {
				key := reviewKey()
				delete(reviews, key)
				delete(reviewAutomatic, key)
			}
		case "merge.failed":
			if json.Unmarshal(event.Payload, &payload) == nil {
				merge = &ForgeFailure{Category: payload.ForgeErrorCategory, Detail: payload.Error, Surface: "GitHub merge", At: event.At}
				mergeHead = strings.TrimSpace(payload.HeadSHA)
				if mergeHead == "" {
					mergeHead = strings.TrimSpace(payload.ExpectedHeadSHA)
				}
				if mergeHead == "" {
					mergeHead = submittedHead
				}
			}
		case VerificationDeliveryPlannedEvent, VerificationDeliveryFailedEvent, VerificationDeliveryRetryEvent, VerificationDeliveryPublishedEvent:
			// Its own fields, so a value of another kind can never fail the
			// decode of these.
			var delivery struct {
				PRKey           string `json:"pr_key"`
				Generation      int    `json:"generation"`
				ErrorClass      string `json:"error_class"`
				AppPermission   bool   `json:"app_permission"`
				WorkspaceID     string `json:"workspace_id"`
				Repository      string `json:"repository"`
				AutomaticRounds int    `json:"automatic_rounds"`
				NextAttemptAt   string `json:"next_attempt_at"`
			}
			if json.Unmarshal(event.Payload, &delivery) != nil || delivery.PRKey == "" || delivery.Generation < generations[delivery.PRKey] {
				continue
			}
			generations[delivery.PRKey] = delivery.Generation
			delete(stops, delivery.PRKey)
			if event.Kind == VerificationDeliveryFailedEvent && delivery.NextAttemptAt == "" {
				message := verificationDeliveryFailureMessage(delivery.ErrorClass, delivery.AppPermission, delivery.WorkspaceID, delivery.Repository)
				stops[delivery.PRKey] = &ForgeFailure{Category: delivery.ErrorClass, Detail: message, Surface: "Verification summary", At: event.At, AutomaticRetryExhausted: delivery.AutomaticRounds > 0,
					VerificationDelivery: &StoppedVerificationDelivery{PRKey: delivery.PRKey, Generation: delivery.Generation, AutomaticRounds: delivery.AutomaticRounds}}
			}
		case "merge.confirmed", "merge.reconciled":
			merge, mergeHead = nil, ""
		case "merge.conflict_fix_dispatched":
			// The dispatch records the conflict order it created in the same
			// transaction, so the order now owns the failed merge.
			conflict = nil
			if json.Unmarshal(event.Payload, &payload) == nil && strings.TrimSpace(payload.WorkOrderID) != "" {
				merge, mergeHead = nil, ""
			}
		case "merge.blocked", "merge.conflict_cleared":
			conflict = nil
		case "work_order.updated":
			// Each implement order counts once, at its first update to
			// submitted; a later update of the same order is no new head.
			id, head, ok := implementationSubmission(event)
			if !ok || submittedOrders[id] {
				continue
			}
			submittedOrders[id] = true
			submittedHead = head
			if merge != nil && head != mergeHead {
				merge, mergeHead = nil, ""
			}
		case "merge.conflict_recovery_blocked":
			if json.Unmarshal(event.Payload, &payload) == nil {
				conflict = &ForgeFailure{Category: "interrupted_review_recovery", Detail: payload.Error, Surface: "Merge conflict recovery", At: event.At}
			}
		case "merge.conflict_dispatch_exhausted":
			if json.Unmarshal(event.Payload, &payload) == nil {
				conflict = &ForgeFailure{Category: "conflict_dispatch_exhausted", Detail: payload.Error, Surface: "Merge conflict dispatch", At: event.At}
			}
		}
	}
	var latest *ForgeFailure
	consider := func(candidate *ForgeFailure) {
		if candidate != nil && (latest == nil || candidate.At.After(latest.At)) {
			copy := *candidate
			latest = &copy
		}
	}
	for _, key := range slices.Sorted(maps.Keys(stops)) {
		consider(stops[key])
	}
	if latest != nil {
		return latest
	}
	consider(issue)
	for _, review := range reviews {
		consider(review)
	}
	consider(merge)
	consider(conflict)
	return latest
}

func (m *memory) QueueReviewPublication(ctx context.Context, publication core.ReviewPublication) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := NormalizeForgeAuthorProjectionForWrite(&publication.ForgeAuthorClass, &publication.ForgeAuthorUserID, core.ForgeAuthorWorkspace); err != nil {
		return err
	}
	if _, ok := m.publications[publication.ReviewWorkOrderID]; ok {
		return nil
	}
	now := time.Now().UTC()
	publication.State, publication.CreatedAt, publication.UpdatedAt = core.ReviewPublicationQueued, now, now
	m.publications[publication.ReviewWorkOrderID] = publication
	m.appendEventLocked(ctx, core.Event{TaskID: publication.TaskID, JobID: publication.JobID, Kind: "review.publication_queued", Payload: core.JSONPayload(publication)})
	return nil
}

func (m *memory) GetReviewPublication(_ context.Context, id string) (core.ReviewPublication, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	publication, ok := m.publications[id]
	if !ok {
		return core.ReviewPublication{}, fmt.Errorf("review publication %s not found", id)
	}
	return publication, nil
}

func (m *memory) UpdateReviewPublication(ctx context.Context, publication core.ReviewPublication) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := NormalizeForgeAuthorProjectionForWrite(&publication.ForgeAuthorClass, &publication.ForgeAuthorUserID, core.ForgeAuthorWorkspace); err != nil {
		return err
	}
	current, ok := m.publications[publication.ReviewWorkOrderID]
	if !ok {
		return fmt.Errorf("review publication %s not found", publication.ReviewWorkOrderID)
	}
	if err := ValidateReviewPublicationUpdate(current, publication); err != nil {
		return err
	}
	if current.State == core.ReviewPublicationFailed && publication.State == core.ReviewPublicationFailed {
		return nil
	}
	publication.UpdatedAt = time.Now().UTC()
	m.publications[publication.ReviewWorkOrderID] = publication
	kind := "review.publication_retry"
	if publication.State == core.ReviewPublicationPublished {
		kind = "review.publication_published"
	} else if publication.State == core.ReviewPublicationFailed {
		kind = "review.publication_failed"
	}
	m.appendEventLocked(ctx, core.Event{TaskID: publication.TaskID, JobID: publication.JobID, Kind: kind, Payload: core.JSONPayload(publication)})
	return nil
}

func (m *memory) ReconcileReviewPublications(ctx context.Context) (int, error) {
	if _, err := RequireActor(ctx); err != nil {
		return 0, err
	}
	m.mu.Lock()
	var missing []core.ReviewPublication
	seen := map[string]bool{}
	var retried []string
	for taskID, events := range m.events {
		for _, event := range events {
			if event.Kind != "review.completed" {
				continue
			}
			publication, ok := reviewPublicationFromEvent(taskID, event.JobID, event.Payload)
			if ok && !seen[publication.ReviewWorkOrderID] {
				seen[publication.ReviewWorkOrderID] = true
				if existing, exists := m.publications[publication.ReviewWorkOrderID]; !exists {
					missing = append(missing, publication)
				} else if existing.State == core.ReviewPublicationPublished && existing.CommentID <= 0 {
					existing.State = core.ReviewPublicationRetrying
					if existing.ForgeAuthorClass == "" || existing.ForgeAuthorClass == core.ForgeAuthorClass("host") {
						existing.ForgeAuthorClass = core.ForgeAuthorWorkspace
						existing.ForgeAuthorUserID = ""
					}
					existing.ForgeErrorCategory = ""
					existing.LastError = "reconciling published review projection without required comment"
					existing.UpdatedAt = time.Now().UTC()
					m.publications[existing.ReviewWorkOrderID] = existing
					m.appendEventLocked(ctx, core.Event{
						TaskID: existing.TaskID, JobID: existing.JobID,
						Kind: "review.publication_retry", Payload: core.JSONPayload(existing),
					})
					retried = append(retried, existing.TaskID)
				}
			}
		}
	}
	m.mu.Unlock()
	created := len(retried)
	for _, taskID := range retried {
		ReportDriftRepair(ctx, DriftReviewPublicationWithoutComment.For(taskID))
	}
	for _, publication := range missing {
		if err := m.QueueReviewPublication(ctx, publication); err != nil {
			return created, err
		}
		created++
		ReportDriftRepair(ctx, DriftReviewPublicationMissing.For(publication.TaskID))
	}
	return created, nil
}

func reviewPublicationFromDecision(decision core.ReviewDecision) core.ReviewPublication {
	return core.ReviewPublication{
		ReviewWorkOrderID: decision.ReviewWorkOrderID, TaskID: decision.TaskID, JobID: decision.JobID,
		Verdict: decision.Verdict, ReasonCode: decision.ReasonCode, Summary: decision.Summary,
		Feedback: decision.Feedback, ReviewedCommitSHA: decision.ReviewedCommitSHA,
		ReviewerModel: decision.ReviewerModel, ReviewerSession: decision.ReviewerSession,
		SameModelAsImplementer: decision.SameModelAsImplementer,
		ReviewRound:            decision.ReviewRound, ReviewSeat: decision.ReviewSeat,
		RequiredModel: decision.RequiredModel, RequiredHarness: decision.RequiredHarness, RequiredEffort: decision.RequiredEffort,
		ModelEnforcement: decision.ModelEnforcement, ForgeAuthorClass: core.ForgeAuthorWorkspace,
	}
}

func reviewPublicationFromEvent(taskID, jobID string, payload []byte) (core.ReviewPublication, bool) {
	var eligibility struct {
		PublicationEligible bool `json:"publication_eligible"`
	}
	if json.Unmarshal(payload, &eligibility) != nil || !eligibility.PublicationEligible {
		return core.ReviewPublication{}, false
	}
	var publication core.ReviewPublication
	if json.Unmarshal(payload, &publication) != nil || publication.ReviewWorkOrderID == "" {
		return core.ReviewPublication{}, false
	}
	publication.TaskID = taskID
	publication.JobID = jobID
	publication.State = core.ReviewPublicationQueued
	if publication.ForgeAuthorClass == "" || publication.ForgeAuthorClass == core.ForgeAuthorClass("host") {
		publication.ForgeAuthorClass = core.ForgeAuthorWorkspace
		publication.ForgeAuthorUserID = ""
	}
	return publication, true
}

func ValidateGitHubPublicationTransition(from, to core.GitHubPublicationState) error {
	if from == to {
		return nil
	}
	command := publicationCommand(string(to), string(core.GitHubPublicationRetrying), string(core.GitHubPublicationPublished), string(core.GitHubPublicationFailed))
	if to == core.GitHubPublicationSkipped {
		command = core.GitHubPublicationSkipCommand
	}
	expected, err := core.TransitionGitHubPublication(from, command)
	if err != nil {
		return err
	}
	if expected != to {
		return fmt.Errorf("GitHub publication command %q resolves to %q, not %q", command, expected, to)
	}
	return nil
}

func ValidateReviewPublicationTransition(from, to core.ReviewPublicationState) error {
	if from == to {
		return nil
	}
	command := publicationCommand(string(to), string(core.ReviewPublicationRetrying), string(core.ReviewPublicationPublished), string(core.ReviewPublicationFailed))
	expected, err := core.TransitionReviewPublication(from, command)
	if err != nil {
		return err
	}
	if expected != to {
		return fmt.Errorf("review publication command %q resolves to %q, not %q", command, expected, to)
	}
	return nil
}

// ValidateReviewPublicationUpdate permits one correcting transition for the
// impossible pre-v2.3 state that reported a required comment as published
// without a comment ID. All valid publications retain the canonical terminal
// transition rules.
func ValidateReviewPublicationUpdate(current, next core.ReviewPublication) error {
	repairingMissingComment := current.State == core.ReviewPublicationPublished &&
		current.CommentID <= 0 && next.State == core.ReviewPublicationRetrying
	if !repairingMissingComment {
		if err := ValidateReviewPublicationTransition(current.State, next.State); err != nil {
			return err
		}
	}
	return ValidateReviewPublicationProjection(next)
}

// ValidateReviewPublicationProjection prevents a required Phase 5.3 projection
// from being recorded as complete without its deterministic aggregate comment
func ValidateReviewPublicationProjection(publication core.ReviewPublication) error {
	if err := validateForgeAuthorProjection(publication.ForgeAuthorClass, publication.ForgeAuthorUserID); err != nil {
		return fmt.Errorf("review publication %s: %w", publication.ReviewWorkOrderID, err)
	}
	if publication.State == core.ReviewPublicationPublished && publication.CommentID <= 0 {
		return fmt.Errorf("published review publication %s requires a nonzero comment ID", publication.ReviewWorkOrderID)
	}
	return nil
}

// NormalizeForgeAuthorProjectionForWrite applies the caller's explicit default
// and rejects retired or internally inconsistent author attribution before a
// projection or event is written.
func NormalizeForgeAuthorProjectionForWrite(class *core.ForgeAuthorClass, userID *string, fallback core.ForgeAuthorClass) error {
	if *class == "" {
		*class = fallback
	}
	*userID = strings.TrimSpace(*userID)
	return validateForgeAuthorProjection(*class, *userID)
}

func validateForgeAuthorProjection(class core.ForgeAuthorClass, userID string) error {
	// Historical replay input predates forge attribution. Store write paths
	// normalize the blank pair to workspace before persisting a new event.
	if class == "" && userID == "" {
		return nil
	}
	switch class {
	case core.ForgeAuthorWorkspace:
		if userID != "" {
			return fmt.Errorf("workspace forge author cannot carry a user ID")
		}
	case core.ForgeAuthorExecutingUser, core.ForgeAuthorApprovingOperator:
		if userID == "" {
			return fmt.Errorf("forge author class %s requires a user ID", class)
		}
	default:
		return fmt.Errorf("unsupported forge author class %q", class)
	}
	return nil
}

func publicationCommand(to, retrying, published, failed string) string {
	switch to {
	case retrying:
		return "publication.retry"
	case published:
		return "publication.publish"
	case failed:
		return "publication.fail"
	default:
		return "publication.invalid"
	}
}

func (m *memory) QueueGitHubLifecycle(ctx context.Context, lifecycle core.GitHubLifecycle) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := NormalizeForgeAuthorProjectionForWrite(&lifecycle.ForgeAuthorClass, &lifecycle.ForgeAuthorUserID, core.ForgeAuthorWorkspace); err != nil {
		return err
	}
	if _, ok := m.tasks[lifecycle.TaskID]; !ok {
		return fmt.Errorf("task %s not found", lifecycle.TaskID)
	}
	if _, exists := m.github[lifecycle.TaskID]; exists {
		return nil
	}
	now := time.Now().UTC()
	if lifecycle.CreatedAt.IsZero() {
		lifecycle.CreatedAt = now
	}
	lifecycle.UpdatedAt = lifecycle.CreatedAt
	if lifecycle.State == "" {
		lifecycle.State = core.GitHubPublicationQueued
	}
	if lifecycle.CreateState == "" {
		lifecycle.CreateState = core.GitHubCreateNotStarted
	}
	m.github[lifecycle.TaskID] = lifecycle
	m.appendEventLocked(ctx, core.Event{TaskID: lifecycle.TaskID, Kind: "github_issue.publication_queued", Payload: core.JSONPayload(lifecycle)})
	return nil
}

func (m *memory) GetGitHubLifecycle(_ context.Context, taskID string) (core.GitHubLifecycle, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	lifecycle, ok := m.github[taskID]
	return lifecycle, ok, nil
}

func (m *memory) UpdateGitHubLifecycle(ctx context.Context, lifecycle core.GitHubLifecycle) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := NormalizeForgeAuthorProjectionForWrite(&lifecycle.ForgeAuthorClass, &lifecycle.ForgeAuthorUserID, core.ForgeAuthorWorkspace); err != nil {
		return err
	}
	current, ok := m.github[lifecycle.TaskID]
	if !ok {
		return fmt.Errorf("GitHub lifecycle for task %s not found", lifecycle.TaskID)
	}
	if err := ValidateGitHubPublicationTransition(current.State, lifecycle.State); err != nil {
		return err
	}
	if current.State == core.GitHubPublicationFailed && lifecycle.State == core.GitHubPublicationFailed {
		return nil
	}
	lifecycle.UpdatedAt = time.Now().UTC()
	m.github[lifecycle.TaskID] = lifecycle
	var kind string
	switch {
	case lifecycle.State == core.GitHubPublicationPublished:
		kind = "github_issue.publication_published"
	case lifecycle.State == core.GitHubPublicationFailed:
		kind = "github_issue.publication_failed"
	case lifecycle.State == core.GitHubPublicationSkipped:
		kind = "github_issue.publication_skipped"
	case lifecycle.State == core.GitHubPublicationRetrying && strings.TrimSpace(lifecycle.LastError) != "":
		kind = "github_issue.publication_retry"
	}
	if kind != "" {
		m.appendEventLocked(ctx, core.Event{TaskID: lifecycle.TaskID, Kind: kind, Payload: core.JSONPayload(lifecycle)})
	}
	return nil
}

func (m *memory) ReconcileGitHubLifecycles(context.Context) (int, error) { return 0, nil }

func (m *memory) ListAutomaticPublicationRetries(ctx context.Context, now time.Time) ([]AutomaticPublicationRetry, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace, _ := WorkspaceFromContext(ctx)
	due := func(taskID string, failed bool, stamp time.Time) bool {
		task, ok := m.tasks[taskID]
		if !ok || (workspace != "" && task.Workspace != workspace) {
			return false
		}
		policy, _ := m.recoveryPolicyLocked(task.Workspace)
		return AutomaticPublicationDue(policy, task.State, failed, stamp, now)
	}
	var retries []AutomaticPublicationRetry
	for taskID, lifecycle := range m.github {
		if due(taskID, lifecycle.State == core.GitHubPublicationFailed, lifecycle.AutomaticReenqueueAt) {
			retries = append(retries, AutomaticPublicationRetry{Kind: AutomaticPublicationIssue, TaskID: taskID, Key: taskID})
		}
	}
	for id, publication := range m.publications {
		if due(publication.TaskID, publication.State == core.ReviewPublicationFailed, publication.AutomaticReenqueueAt) {
			retries = append(retries, AutomaticPublicationRetry{Kind: AutomaticPublicationReview, TaskID: publication.TaskID, Key: id})
		}
	}
	sort.Slice(retries, func(i, j int) bool {
		if retries[i].Kind != retries[j].Kind {
			return retries[i].Kind < retries[j].Kind
		}
		return retries[i].Key < retries[j].Key
	})
	return retries, nil
}

func (m *memory) AutomaticPublicationRetryCommand(ctx context.Context, lease taskops.TaskLease, retry AutomaticPublicationRetry, now time.Time) (bool, error) {
	if _, err := RequireActor(ctx); err != nil {
		return false, err
	}
	if !lease.ValidForCommand(retry.TaskID, string(PublicationRetryCommand)) {
		return false, fmt.Errorf("automatic publication retry requires a valid taskops lease")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	workspace, _ := WorkspaceFromContext(ctx)
	task, ok := m.tasks[retry.TaskID]
	if !ok || (workspace != "" && task.Workspace != workspace) {
		return false, nil
	}
	policy, _ := m.recoveryPolicyLocked(task.Workspace)
	switch retry.Kind {
	case AutomaticPublicationIssue:
		lifecycle, exists := m.github[retry.Key]
		if !exists || lifecycle.TaskID != retry.TaskID || !AutomaticPublicationDue(policy, task.State, lifecycle.State == core.GitHubPublicationFailed, lifecycle.AutomaticReenqueueAt, now) {
			return false, nil
		}
		if err := ValidateGitHubPublicationTransition(lifecycle.State, core.GitHubPublicationRetrying); err != nil {
			return false, err
		}
		lifecycle.State, lifecycle.AutomaticReenqueueAt, lifecycle.UpdatedAt = core.GitHubPublicationRetrying, now, now
		m.github[retry.Key] = lifecycle
		m.appendEventLocked(ctx, AutomaticGitHubIssueRetryEvent(lifecycle, retry.RequestID(now), now))
	case AutomaticPublicationReview:
		publication, exists := m.publications[retry.Key]
		if !exists || publication.TaskID != retry.TaskID || !AutomaticPublicationDue(policy, task.State, publication.State == core.ReviewPublicationFailed, publication.AutomaticReenqueueAt, now) {
			return false, nil
		}
		if err := ValidateReviewPublicationTransition(publication.State, core.ReviewPublicationRetrying); err != nil {
			return false, err
		}
		publication.State, publication.AutomaticReenqueueAt, publication.UpdatedAt = core.ReviewPublicationRetrying, now, now
		m.publications[retry.Key] = publication
		m.appendEventLocked(ctx, AutomaticReviewRetryEvent(publication, retry.RequestID(now), now))
	default:
		return false, fmt.Errorf("unknown automatic publication kind %q", retry.Kind)
	}
	return true, nil
}
