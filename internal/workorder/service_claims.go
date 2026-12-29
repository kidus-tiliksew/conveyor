package workorder

// Claim lifecycle for MCP sessions: renewal with the session's chosen lease,
// release with checkpoint normalization, and plan-revision requests. Every
// work order is claimed by an agent session over MCP (DEC-97(1));
// component-work-orders and component-mcp-protocol describe this contract.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// Release retry defaults apply when the daemon configures no retry delays.
const (
	DefaultReleaseRetryDelay   = time.Second
	DefaultReleaseRetryMaximum = 4 * time.Second
	DefaultReleaseRetryLimit   = 3
)

// RenewClaimWithLease renews the exact claim for the given lease duration. The
// store caps the renewed expiry at the fixed execution deadline, so renewal
// never extends it (req-delegated-execution AC-1.1; req-agent-skills AC-2.2).
func (s *Service) RenewClaimWithLease(ctx context.Context, claim core.WorkOrderClaimIdentity, id string, lease time.Duration) (core.WorkOrder, error) {
	sessionID := claim.SessionID
	if strings.TrimSpace(sessionID) == "" {
		return core.WorkOrder{}, store.SessionRequiredRefusal(store.OpRenew, id, store.ErrWorkOrderClaimLost)
	}
	// The task lookup reads no authority snapshot, so a refused renewal
	// decodes none. The renewal reads through the shared claim read, snapshot-free, and
	// renews with the bound context, so the store judges the caller on the
	// row it renews or acknowledges and on its lease event
	// (component-mcp-protocol v48 invariant 8).
	order, bound, err := s.claimBoundOrder(ctx, id, sessionID, claimRenewal(claim))
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			return core.WorkOrder{}, err
		}
		if strings.TrimSpace(id) == "" {
			return core.WorkOrder{}, store.OrderIDRequiredRefusal(store.OpRenew, err)
		}
		// A missing order answers as every other claim act does, without a
		// code or detail (component-work-orders rule 2;
		// req-refusal-next-step AC-1.6).
		held, heldErr := s.Store.OtherWorkOrderHoldsSession(ctx, id, sessionID)
		switch {
		case heldErr != nil:
			return core.WorkOrder{}, heldErr
		case held:
			return core.WorkOrder{}, store.ErrWorkOrderClaimUnauthorized
		}
		return core.WorkOrder{}, store.ErrWorkOrderClaimLost
	}
	renewed, err := taskops.ExecuteWorkOrder(bound, s.Store, order.TaskID, core.WorkOrderCmdRenew, func(taskLease taskops.TaskLease) (core.WorkOrder, error) {
		return s.Store.RenewWorkerClaimCommand(bound, taskLease, id, claim, lease)
	})
	if err != nil {
		// A backend's live Companion recheck names its cause; every other
		// refusal is coded where the store decided it.
		return core.WorkOrder{}, store.CompanionRefusal(store.OpRenew, order, err)
	}
	return renewed, nil
}

// ReleaseClaim releases the exact authenticated claim that MCP
// release_work_order resolved through claim-bound authorization
// (component-work-orders, Release and automatic retry).
func (s *Service) ReleaseClaim(ctx context.Context, claim core.WorkOrderClaimIdentity, id string, release core.WorkOrderRelease) (core.WorkOrder, error) {
	if strings.TrimSpace(release.SessionID) == "" {
		return core.WorkOrder{}, store.SessionRequiredRefusal(store.OpRelease, id, fmt.Errorf("session_id is required"))
	}
	if claim.SessionID != release.SessionID {
		return core.WorkOrder{}, store.ClaimSessionMismatchRefusal(id, store.ErrWorkOrderClaimLost)
	}
	release.Reason = strings.TrimSpace(release.Reason)
	checkpoint, err := s.normalizeCheckpoint(ctx, id, release.Reason, release.Checkpoint)
	if err != nil {
		return core.WorkOrder{}, err
	}
	release.Checkpoint = checkpoint
	release.Cause = strings.TrimSpace(release.Cause)
	if release.Cause == "" {
		release.Cause = core.WorkOrderReleaseCauseSessionExit
	}
	if !core.ValidWorkOrderReleaseCause(release.Cause) {
		return core.WorkOrder{}, store.ReleaseInputRefusal(id, store.RefusalReleaseCauseInvalid,
			"The release cause is not a supported cause.", "Use a supported release cause.",
			fmt.Errorf("invalid work-order release cause %q", release.Cause))
	}
	release.FailureDetail = boundedFailureDetail(release.FailureDetail)
	if release.Outcome == "" {
		release.Outcome = core.WorkOrderOutcomeReleased
	}
	if release.Outcome != core.WorkOrderOutcomeChildFailure && release.Outcome != core.WorkOrderOutcomeStalled && release.Outcome != core.WorkOrderOutcomeReleased && release.Outcome != core.WorkOrderOutcomeCancelled {
		return core.WorkOrder{}, store.ReleaseInputRefusal(id, store.RefusalReleaseOutcomeInvalid,
			"The release outcome is not a supported outcome.", "Use a supported release outcome.",
			fmt.Errorf("invalid work-order release outcome %q", release.Outcome))
	}
	if release.Outcome == core.WorkOrderOutcomeChildFailure && release.FailureCategory == "" {
		switch {
		case providerUsageLimit(release.FailureDetail):
			release.FailureCategory = core.WorkOrderFailureProviderUsageLimit
		case transientConnectivityFailure(release.FailureDetail):
			release.FailureCategory = core.WorkOrderFailureTransientConnectivity
		}
	}
	release.InitialRetryDelay = s.RetryDelay
	if release.InitialRetryDelay <= 0 {
		release.InitialRetryDelay = DefaultReleaseRetryDelay
	}
	release.MaximumRetryDelay = s.RetryMaximum
	if release.MaximumRetryDelay <= 0 {
		release.MaximumRetryDelay = DefaultReleaseRetryMaximum
	}
	if release.MaximumRetryDelay < release.InitialRetryDelay {
		release.MaximumRetryDelay = release.InitialRetryDelay
	}
	release.AutomaticRetryLimit = s.RetryLimit
	if release.AutomaticRetryLimit <= 0 {
		release.AutomaticRetryLimit = DefaultReleaseRetryLimit
	}
	// The release names the order through the shared claim read; the store
	// judges the caller on the row it releases, and checkpoint and
	// cancellation answers stay errors (component-mcp-protocol v48
	// invariant 8).
	current, _, err := s.claimBoundOrder(ctx, id, release.SessionID, claimCommand(claim))
	if err != nil {
		return core.WorkOrder{}, err
	}
	// A checkpoint release opens agent_question and an ordinary release can
	// open stalled; the watch notifies only a new primary reason
	// (component-operator-notifications invariant 13).
	watched, done := s.watchTasks(ctx, current.TaskID)
	order, err := taskops.ExecuteWorkOrder(watched, s.Store, current.TaskID, core.WorkOrderCmdRelease, func(taskLease taskops.TaskLease) (core.WorkOrder, error) {
		return s.Store.ReleaseWorkerClaimCommand(watched, taskLease, id, claim, release)
	})
	done(err)
	if err != nil {
		return core.WorkOrder{}, err
	}
	// A release that requeues the order as claimable records
	// work_order.claimable once per released attempt; a held or checkpoint
	// release stays unclaimable and records nothing (component-companions
	// invariant 7).
	source := order.LastAttemptID
	if source == "" {
		source = current.AttemptID
	}
	s.companionOrdersCommitted(ctx, current.TaskID, []string{id}, source)
	return order, nil
}

func (s *Service) normalizeCheckpoint(ctx context.Context, orderID, reason string, checkpoint *core.WorkOrderCheckpoint) (*core.WorkOrderCheckpoint, error) {
	requestRequired := func() error {
		return store.ReleaseInputRefusal(orderID, store.RefusalCheckpointRequestRequired,
			"The release reason is \""+core.WorkOrderReleaseReasonOperatorCheckpointReached+"\", and the checkpoint has no decision_request.",
			"Give the operator decision that you need in checkpoint.decision_request.",
			fmt.Errorf("checkpoint.decision_request is required when reason is %q", core.WorkOrderReleaseReasonOperatorCheckpointReached))
	}
	if checkpoint == nil {
		if reason == core.WorkOrderReleaseReasonOperatorCheckpointReached {
			return nil, requestRequired()
		}
		return nil, nil
	}
	normalized := &core.WorkOrderCheckpoint{
		DecisionRequest: strings.TrimSpace(checkpoint.DecisionRequest),
		Class:           strings.TrimSpace(checkpoint.Class),
	}
	if utf8.RuneCountInString(normalized.DecisionRequest) > core.WorkOrderDecisionRequestLimit {
		limit := fmt.Sprint(core.WorkOrderDecisionRequestLimit)
		return nil, store.ReleaseInputRefusal(orderID, store.RefusalCheckpointRequestTooLong,
			"The checkpoint decision_request is longer than "+limit+" Unicode characters.",
			"Shorten checkpoint.decision_request to at most "+limit+" Unicode characters.",
			fmt.Errorf("checkpoint.decision_request exceeds %d Unicode characters (runes)", core.WorkOrderDecisionRequestLimit))
	}
	if reason == core.WorkOrderReleaseReasonOperatorCheckpointReached && normalized.DecisionRequest == "" {
		return nil, requestRequired()
	}
	if normalized.Class != "" && normalized.Class != core.WorkOrderCheckpointClassAuthorityConflict {
		return nil, store.ReleaseInputRefusal(orderID, store.RefusalCheckpointClassInvalid,
			"The checkpoint class is not a known class.",
			"Set checkpoint.class to \""+core.WorkOrderCheckpointClassAuthorityConflict+"\" or leave it out.",
			fmt.Errorf("checkpoint.class %q is not recognized; allowed value is %q", normalized.Class, core.WorkOrderCheckpointClassAuthorityConflict))
	}
	if normalized.Class == "" && len(checkpoint.Citations) > 0 {
		return nil, store.ReleaseInputRefusal(orderID, store.RefusalCheckpointClassRequired,
			"The checkpoint has citations but no class.",
			"Set checkpoint.class to \""+core.WorkOrderCheckpointClassAuthorityConflict+"\" when you send citations.",
			fmt.Errorf("checkpoint.class must be %q when citations are supplied", core.WorkOrderCheckpointClassAuthorityConflict))
	}
	if normalized.Class == core.WorkOrderCheckpointClassAuthorityConflict && len(checkpoint.Citations) == 0 {
		return nil, store.ReleaseInputRefusal(orderID, store.RefusalCheckpointCitationsRequired,
			"The authority conflict checkpoint has no citations.",
			"Cite each confirmed clause in conflict in checkpoint.citations.",
			fmt.Errorf("checkpoint.citations is required when checkpoint.class is %q", core.WorkOrderCheckpointClassAuthorityConflict))
	}
	for i, citation := range checkpoint.Citations {
		citation.DocumentID = strings.TrimSpace(citation.DocumentID)
		citation.StatementOrSectionID = strings.TrimSpace(citation.StatementOrSectionID)
		field := fmt.Sprintf("checkpoint.citations[%d]", i)
		if citation.DocumentID == "" {
			return nil, store.ReleaseInputRefusal(orderID, store.RefusalCitationDocumentRequired,
				"Citation "+field+" has no document_id.",
				"Give the ID of the cited document in "+field+".document_id.",
				fmt.Errorf("checkpoint.citations[%d].document_id is required", i))
		}
		if core.IsDecisionID(citation.DocumentID) {
			if err := s.checkpointDecision(ctx, orderID, field, &citation); err != nil {
				return nil, err
			}
			normalized.Citations = append(normalized.Citations, citation)
			continue
		}
		if citation.CitedVersion <= 0 {
			return nil, store.ReleaseInputRefusal(orderID, store.RefusalCitationVersionInvalid,
				"Citation "+field+" has a cited_version that is not a positive number.",
				"Give the confirmed version that you cite as a positive number in "+field+".cited_version.",
				fmt.Errorf("checkpoint.citations[%d].cited_version must be positive", i))
		}
		exists, clauseKnown, err := s.checkpointCitation(ctx, citation)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, store.ReleaseInputRefusal(orderID, store.RefusalCitationDocumentUnknown,
				"Citation "+field+" names a document_id that this workspace does not have.",
				"Check the document ID in "+field+".document_id.",
				fmt.Errorf("checkpoint.citations[%d].document_id %q does not exist in this workspace", i, citation.DocumentID))
		}
		// An empty clause would make the card and the recovery check read the
		// whole document as the conflict. A clause that names nothing in the
		// cited version still falls back to the whole document below.
		if citation.StatementOrSectionID == "" {
			clause := field + ".statement_or_section_id"
			return nil, store.ReleaseInputRefusal(orderID, store.RefusalCitationClauseRequired,
				"Citation "+clause+" is empty.",
				"Give the statement, criterion or section ID in conflict in "+clause+".",
				fmt.Errorf("%s is required for a requirement or a System Design", clause))
		}
		if !clauseKnown {
			citation.StatementOrSectionID = ""
		}
		normalized.Citations = append(normalized.Citations, citation)
	}
	if normalized.DecisionRequest == "" && normalized.Class == "" && len(normalized.Citations) == 0 {
		return nil, nil
	}
	return normalized, nil
}

// checkpointDecision admits a citation of a confirmed decision. A decision has
// no versions, so an absent or zero cited_version is its value. A clause that
// names none of the decision's numbered clauses is dropped, as an unknown
// document section is (component-work-orders rule 9; DEC-199, DEC-255).
func (s *Service) checkpointDecision(ctx context.Context, orderID, field string, citation *core.WorkOrderAuthorityConflictCitation) error {
	id := citation.DocumentID
	unknown := func(message, fix string) error {
		return store.ReleaseInputRefusal(orderID, store.RefusalCitationDocumentUnknown, message, fix, fmt.Errorf("%s.document_id %q is not a confirmed decision", field, id))
	}
	if citation.CitedVersion != 0 {
		return store.ReleaseInputRefusal(orderID, store.RefusalCitationVersionInvalid,
			"Decision "+id+" has no versions.", "Omit cited_version for "+id+".",
			fmt.Errorf("%s.cited_version must be absent or zero for a decision", field))
	}
	decision, err := s.Store.GetDecision(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return unknown("This workspace has no decision "+id+".", "Check the decision ID and cite a confirmed decision in this workspace.")
	}
	if err != nil {
		return err
	}
	switch decision.Status {
	case core.DecisionConfirmed:
	case core.DecisionProposed:
		return unknown("Decision "+id+" is still proposed.", "Cite a confirmed decision instead of the proposal.")
	case core.DecisionDismissed:
		return unknown("Decision "+id+" was dismissed.", "Cite a confirmed decision instead of the dismissed proposal.")
	case core.DecisionSuperseded:
		return unknown("Decision "+id+" was replaced by "+decision.SupersededBy+".", "Check the replacement and cite the current confirmed decision.")
	default:
		return fmt.Errorf("decision %s has the unknown status %q", id, decision.Status)
	}
	if !decisionClauseExists(decision, citation.StatementOrSectionID) {
		citation.StatementOrSectionID = ""
	}
	return nil
}

// decisionClausePattern reads a clause written as N, (N), or DEC-n(N).
var decisionClausePattern = regexp.MustCompile(`^(?:([1-9][0-9]*)|(DEC-[1-9][0-9]*)?\(([1-9][0-9]*)\))$`)

// decisionClauseExists reports whether clause names a numbered clause of the
// decision's own statement: a line that starts with N., N), or (N) and a
// space.
func decisionClauseExists(decision core.Decision, clause string) bool {
	match := decisionClausePattern.FindStringSubmatch(clause)
	if match == nil || (match[2] != "" && match[2] != decision.ID) {
		return false
	}
	number := match[1] + match[3]
	for _, line := range strings.Split(decision.Statement, "\n") {
		line = strings.TrimSpace(line)
		for _, marker := range []string{number + ".", number + ")", "(" + number + ")"} {
			if rest, ok := strings.CutPrefix(line, marker); ok && strings.TrimLeftFunc(rest, unicode.IsSpace) != rest {
				return true
			}
		}
	}
	return false
}

func (s *Service) checkpointCitation(ctx context.Context, citation core.WorkOrderAuthorityConflictCitation) (bool, bool, error) {
	clause := citation.StatementOrSectionID
	if requirement, err := s.Store.GetRequirement(ctx, citation.DocumentID); err == nil {
		version := requirement.CurrentVersion
		if citation.CitedVersion > 0 {
			version = citation.CitedVersion
		}
		revision, getErr := s.Store.GetRequirementVersion(ctx, citation.DocumentID, version)
		if getErr != nil {
			return true, clause == "", nil
		}
		if clause == "" {
			return true, true, nil
		}
		if version == requirement.CurrentVersion {
			// The old number of a converted requirement still names a clause. An
			// earlier cited version keeps its own text and never follows it.
			_, resolveErr := store.ResolveRequirementLocalID(ctx, s.Store, requirement.ID, clause, 0)
			if resolveErr == nil || errors.Is(resolveErr, store.ErrNotFound) || errors.Is(resolveErr, store.ErrRefusal) {
				return true, resolveErr == nil, nil
			}
			return false, false, resolveErr
		}
		for _, statement := range revision.Statements {
			if statement.ID == clause {
				return true, true, nil
			}
			for _, criterion := range statement.AcceptanceCriteria {
				if criterion.ID == clause {
					return true, true, nil
				}
			}
		}
		return true, false, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return false, false, err
	}
	if document, err := s.Store.GetSystemDesign(ctx, citation.DocumentID); err == nil {
		version := document.CurrentVersion
		if citation.CitedVersion > 0 {
			version = citation.CitedVersion
		}
		revision, getErr := s.Store.GetSystemDesignVersion(ctx, citation.DocumentID, version)
		return true, clause == "" || (getErr == nil && markdownClauseExists(revision.Content, clause)), nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return false, false, err
	}
	return false, false, nil
}

// markdownClauseExists reports whether a System Design clause names one of
// the content's headings, by text or by anchor. Inline code markup is removed
// from both sides first, so a clause naming a code-formatted heading such as
// `agentdesk context` is kept rather than dropped (component-mcp-protocol,
// Checkpoint decision requests on release; req-260820-394cac AC-2.1).
func markdownClauseExists(content, clause string) bool {
	if strings.TrimSpace(clause) == "" {
		return true
	}
	clause = strings.TrimSpace(stripInlineCode(clause))
	if clause == "" {
		return false
	}
	needle := headingAnchor(clause)
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			heading := strings.TrimSpace(stripInlineCode(strings.TrimLeft(line, "#")))
			if strings.EqualFold(heading, clause) || headingAnchor(heading) == needle {
				return true
			}
		}
	}
	return false
}

// stripInlineCode removes the backticks of Markdown inline code spans.
func stripInlineCode(text string) string {
	return strings.ReplaceAll(text, "`", "")
}

// headingAnchor is the heading's GitHub-style anchor: lower-case letters,
// digits, hyphens, and underscores, with spaces as hyphens.
func headingAnchor(heading string) string {
	return strings.Trim(strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		if r == ' ' {
			return '-'
		}
		return -1
	}, heading), "-")
}

// RequestPlanRevisionClaim atomically releases one exact implement attempt and
// moves its task to the distinct operator gate for the exact authenticated
// claim owner (REQ-1, AC-1.1-AC-1.3; component-work-orders).
func (s *Service) RequestPlanRevisionClaim(ctx context.Context, claim core.WorkOrderClaimIdentity, id, rationale string) (store.PlanRevisionRequestResult, error) {
	sessionID := claim.SessionID
	sessionID, rationale = strings.TrimSpace(sessionID), strings.TrimSpace(rationale)
	if sessionID == "" {
		return store.PlanRevisionRequestResult{}, fmt.Errorf("session_id is required")
	}
	if rationale == "" {
		return store.PlanRevisionRequestResult{}, fmt.Errorf("rationale is required")
	}
	// The request names the order through the shared claim read; the store
	// admits only the claimed order and judges the caller on it
	// (component-mcp-protocol v48 invariant 8).
	current, _, err := s.claimBoundOrder(ctx, id, sessionID, claimCommand(claim))
	if err != nil {
		return store.PlanRevisionRequestResult{}, err
	}
	// The request opens plan_revision (component-operator-notifications
	// invariant 13).
	watched, done := s.watchTasks(ctx, current.TaskID)
	result, err := taskops.ExecuteWorkOrder(watched, s.Store, current.TaskID, core.WorkOrderCmdRequestPlanRevision, func(taskLease taskops.TaskLease) (store.PlanRevisionRequestResult, error) {
		claim.SessionID = sessionID
		return s.Store.RequestPlanRevisionCommand(watched, taskLease, id, claim, rationale)
	})
	done(err)
	return result, err
}

// watchTasks starts the notification hook for one write
// (component-operator-notifications invariants 13 and 14). With no
// dispatcher or no notification service it does nothing.
func (s *Service) watchTasks(ctx context.Context, taskIDs ...string) (context.Context, func(error)) {
	if s.Dispatcher == nil {
		return ctx, func(error) {}
	}
	return s.Dispatcher.Notifications.WatchTasks(ctx, taskIDs...)
}

func transientConnectivityFailure(detail string) bool {
	detail = strings.ToLower(detail)
	for _, marker := range []string{
		"failed to connect to websocket",
		"nodename nor servname provided",
		"temporary failure in name resolution",
		"network is unreachable",
		"no such host",
		"connection refused",
		"connection reset by peer",
		"tls handshake timeout",
		"i/o timeout",
	} {
		if strings.Contains(detail, marker) {
			return true
		}
	}
	return false
}

// failureDetailLimit bounds a release's stored failure detail.
const failureDetailLimit = core.WorkOrderFailureDetailLimit

func boundedFailureDetail(detail string) string {
	detail = strings.ToValidUTF8(detail, "�")
	if len(detail) > failureDetailLimit {
		detail = detail[len(detail)-failureDetailLimit:]
		detail = strings.ToValidUTF8(detail, "�")
	}
	return strings.TrimSpace(detail)
}

// providerUsageLimit maps provider-specific stderr onto a stable category at
// the release boundary. The raw detail remains durable for audit and future
// classifiers; presentation code consumes only this provider-neutral value.
func providerUsageLimit(detail string) bool {
	detail = strings.ToLower(strings.TrimSpace(detail))
	for _, marker := range []string{
		"usage limit", "usage cap", "quota exceeded", "quota has been exceeded",
		"rate limit", "too many requests", "capacity limit", "capacity exhausted",
	} {
		if strings.Contains(detail, marker) {
			return true
		}
	}
	return false
}

// claimRenewal is the renewal's shared read: snapshot-free, judged by the
// Companion renewal admission, and bound to the caller's own claimant. It
// imposes no live-only gate, so a submitted or completed order still gets
// its acknowledgement.
func claimRenewal(claim core.WorkOrderClaimIdentity) claimMode {
	return claimMode{snapshotFree: true, claimant: claim.ClaimantID, check: func(ctx context.Context, order core.WorkOrder, _, _ string) error {
		return companionRenewalAdmission(ctx, order)
	}}
}

// claimCommand is the shared read of release and plan revision: the store
// command judges the row it locks, so the read adds no gate of its own and
// binds the caller's own claimant.
func claimCommand(claim core.WorkOrderClaimIdentity) claimMode {
	return claimMode{claimant: claim.ClaimantID}
}
