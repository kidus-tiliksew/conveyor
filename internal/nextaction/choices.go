package nextaction

import (
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
)

// reviewChoices are the review-route choices of plan_approval,
// review_bounce_limit, and job_failure. Only the approve label differs by
// kind; a label ends with an ellipsis exactly when its route requires typed
// input (feature-operator-next-action NA-4).
func reviewChoices(approveLabel string) []ChoiceSpec {
	return []ChoiceSpec{
		{ID: "approve", Label: approveLabel, Effect: "Accepts the gate.", Method: "POST", Path: "/v1/tasks/{id}/review", Capability: core.CapabilityOperateGates},
		{ID: "redirect", Label: "Ask for changes…", Effect: "Sends the task back with guidance.", Method: "POST", Path: "/v1/tasks/{id}/review", Capability: core.CapabilityOperateGates},
		{ID: "reject", Label: "Reject", Effect: "Closes the task.", Method: "POST", Path: "/v1/tasks/{id}/review", Capability: core.CapabilityOperateGates},
	}
}

func findingDisputeChoices() []ChoiceSpec {
	return []ChoiceSpec{
		{ID: "adjudicate_findings", Label: "Adjudicate findings…", Effect: "Records your decision on each disputed finding and either approves or returns the task to implementation.", Method: "POST", Path: "/v1/tasks/{id}/adjudicate-findings", Capability: core.CapabilityOperateGates},
		{ID: "reject", Label: "Reject", Effect: "Closes the task.", Method: "POST", Path: "/v1/tasks/{id}/review", Capability: core.CapabilityOperateGates},
	}
}

// triageRetryChoices are the review-route choices of a triage job_failure.
// The redirect choice is labelled Retry, because redirect returns the task to
// its recorded recovery stage and runs triage again. Its act and request body
// are unchanged, and its effect says the guidance the dashboard's redirect
// form requires travels with it (component-next-action invariants 8, 20;
// req-intake-and-triage AC-3.4). Approve stays listed so its refusal is
// recorded in details.refusals.
func triageRetryChoices() []ChoiceSpec {
	choices := reviewChoices("Approve")
	for i := range choices {
		if choices[i].ID == "redirect" {
			choices[i].Label = "Retry"
			choices[i].Effect = "Runs triage again with the guidance you give."
		}
	}
	return choices
}

func revisionChoices() []ChoiceSpec {
	return []ChoiceSpec{
		{ID: "approve_revision", Label: "Approve revision", Effect: "Accepts the revised plan.", Method: "POST", Path: "/v1/tasks/{id}/review", Capability: core.CapabilityOperateGates},
		{ID: "decline", Label: "Decline…", Effect: "Sends the revision back with direction.", Method: "POST", Path: "/v1/tasks/{id}/review", Capability: core.CapabilityOperateGates},
		{ID: "reject", Label: "Reject", Effect: "Closes the task.", Method: "POST", Path: "/v1/tasks/{id}/review", Capability: core.CapabilityOperateGates},
	}
}

func mergeApprovalChoices() []ChoiceSpec {
	return []ChoiceSpec{
		// The one-act merge is offered only at readiness MERGEABLE (DEC-64(1,3);
		// feature-operator-next-action v6).
		{ID: "merge", Label: "Merge", Effect: "Approves and merges the reviewed head.", Method: "POST", Path: "/v1/tasks/{id}/merge", Capability: core.CapabilityOperateGates},
		{ID: "approve", Label: "Approve only", Effect: "Approves the merge.", Method: "POST", Path: "/v1/tasks/{id}/review", Capability: core.CapabilityOperateGates},
		{ID: "request_changes", Label: "Request changes…", Effect: "Sends the branch back.", Method: "POST", Path: "/v1/tasks/{id}/request-changes", Capability: core.CapabilityRequestChanges},
	}
}

func mergeExecutionChoices() []ChoiceSpec {
	return []ChoiceSpec{
		{ID: "merge", Label: "Merge", Effect: "Merges the approved head.", Method: "POST", Path: "/v1/tasks/{id}/merge", Capability: core.CapabilityOperateGates},
		{ID: "request_changes", Label: "Request changes…", Effect: "Sends the branch back.", Method: "POST", Path: "/v1/tasks/{id}/request-changes", Capability: core.CapabilityRequestChanges},
		{ID: "close", Label: "Close…", Effect: "Closes the task.", Method: "POST", Path: "/v1/tasks/{id}/close", Capability: core.CapabilityOperateGates},
	}
}

// checkHoldChoices are the acts a check hold offers. The merge act reads no
// check status and records the override (req-review-gates-evidence AC-1.8).
func checkHoldChoices() []ChoiceSpec {
	choices := mergeExecutionChoices()
	choices[0].Effect = "Merges the approved head without reading its checks, and records you and the checks that held it."
	return choices
}

// kitChangeChoices are the two decisions on a change to approved verification
// kits. Neither one merges past the hold or closes the task.
func kitChangeChoices() []ChoiceSpec {
	const route = "/v1/workspaces/{workspace_id}/tasks/{id}/verification-kit-changes"
	return []ChoiceSpec{
		{ID: "approve_kit_change", Label: "Approve check change", Effect: "Accepts exactly this change and clears only this hold. Every other merge check and approval still applies.", Method: "POST", Path: route + "/approval", Capability: core.CapabilityOperateGates},
		{ID: "reject_kit_change", Label: "Reject check change…", Effect: "Sends the task back to the agent with your reason, which you must give. At the limit of repeat corrections, the task waits for you instead.", Method: "POST", Path: route + "/rejection", Capability: core.CapabilityOperateGates},
	}
}

func conflictChoices() []ChoiceSpec {
	return []ChoiceSpec{
		{ID: "fix_merge_conflict", Label: "Fix merge conflict", Effect: "Dispatches a conflict-fix order.", Method: "POST", Path: "/v1/tasks/{id}/merge-conflict-fix", Capability: core.CapabilityRecoverWork},
	}
}

func answerChoices() []ChoiceSpec {
	return []ChoiceSpec{
		{ID: "answer", Label: "Answer…", Effect: "Recovers the order with direction.", Method: "POST", Path: "/v1/work-orders/{order_id}/recover", Capability: core.CapabilityRecoverWork},
	}
}

// dispositionChoices is the one choice of row 11. It requires operate_gates,
// the capability AuthorizeVerificationRecovery checks, and takes applied or
// not applied for each entry of the disposition set and one reason in one
// request (component-next-action invariants 8, 9, and 15; DEC-133(1)).
func dispositionChoices() []ChoiceSpec {
	return []ChoiceSpec{
		{ID: "record_dispositions", Label: "Record dispositions…", Effect: "Records whether each change applied, then recovers the order.", Method: "POST", Path: "/v1/work-orders/{order_id}/recover", Capability: core.CapabilityOperateGates},
	}
}

// Effect copy of the cited-proposal choices (feature-operator-next-action
// NA-4): deciding a cited version never recovers the order.
const (
	citedConfirmEffect = "Confirms this pending revision. The order stays released until you recover it."
	citedDismissEffect = "Dismisses this pending revision. The order stays released until you recover it."
)

// citedProposalChoices offers confirm and dismiss for each cited pending
// version and for each decision proposed to replace a cited decision. They
// precede the answer choice and never recover the order
// (req-260820-394cac AC-2.3, AC-2.5; DEC-199).
func citedProposalChoices(refs []ProposalRef) []ChoiceSpec {
	out := make([]ChoiceSpec, 0, 2*len(refs))
	for _, ref := range refs {
		if ref.Tier == decisionTier {
			out = append(out, decisionProposalChoices(ref)...)
			continue
		}
		out = append(out, versionProposalChoices([]ProposalRef{ref}, citedConfirmEffect, citedDismissEffect)...)
	}
	return out
}

// decisionContinueEffect says when deciding a decision proposal lets the work
// go on without a recovery act (component-work-orders rule 9; DEC-199).
const decisionContinueEffect = " A stopped implementation continues by itself once every conflict has an answer and no proposal is left."

// decisionProposalChoices builds the confirm and dismiss choices of one
// decision proposed to replace a cited decision, on the decision routes. The
// confirm route refuses a proposal whose cited decision is already replaced,
// so that confirm is withheld with the reason while dismiss stays offered
// (DEC-199; component-next-action rule 5).
func decisionProposalChoices(ref ProposalRef) []ChoiceSpec {
	route := "/v1/decisions/" + url.PathEscape(ref.ID)
	key := decisionTier + ":" + ref.ID
	return []ChoiceSpec{
		{ID: "confirm:" + key, Label: "Confirm " + ref.ID, Effect: "Confirms " + ref.ID + " in place of " + ref.Supersedes + "." + decisionContinueEffect, Method: "POST", Path: route + "/confirm", Capability: core.CapabilityConfirmDocuments, Refusal: ref.ConfirmWithheldReason},
		{ID: "dismiss:" + key, Label: "Dismiss " + ref.ID, Effect: "Dismisses " + ref.ID + ". A dismissal does not answer the conflict." + decisionContinueEffect, Method: "POST", Path: route + "/dismiss", Capability: core.CapabilityConfirmDocuments},
	}
}

// versionProposalChoices builds one confirm and one dismiss choice per
// version on its version-specific requirement or System Design route, the
// only document routes the server serves (req-operator-next-action AC-1.4).
func versionProposalChoices(refs []ProposalRef, confirmEffect, dismissEffect string) []ChoiceSpec {
	out := make([]ChoiceSpec, 0, 2*len(refs))
	for _, ref := range refs {
		collection := "/v1/system-designs/"
		if ref.Tier == "requirement" {
			collection = "/v1/requirements/"
		}
		route := fmt.Sprintf("%s%s/versions/%d", collection, url.PathEscape(ref.ID), ref.Version)
		key := fmt.Sprintf("%s:%s:%d", ref.Tier, ref.ID, ref.Version)
		name := fmt.Sprintf("%s v%d", ref.ID, ref.Version)
		out = append(out,
			ChoiceSpec{ID: "confirm:" + key, Label: "Confirm " + name, Effect: confirmEffect, Method: "POST", Path: route + "/confirm", Capability: core.CapabilityConfirmDocuments},
			ChoiceSpec{ID: "dismiss:" + key, Label: "Dismiss " + name, Effect: dismissEffect, Method: "POST", Path: route + "/dismiss", Capability: core.CapabilityConfirmDocuments},
		)
	}
	return out
}

// decisionTier is the proposal tier and document kind of a decision.
const decisionTier = "decision"

// MaxDecisionReplacements is the most replacements followed from a cited
// decision to the confirmed decision that answers it. Every store read and
// the shared answer use this one limit, so a cycle ends everywhere alike. The
// decision at the limit answers the citation only when it is confirmed and
// nothing replaced it (DEC-199).
const MaxDecisionReplacements = 64

// CitedAuthorityFacts is what one read found for the cited items: each
// document's confirmed version, the workspace's pending versions, and the
// cited decisions with their replacements and proposed replacements, by ID.
type CitedAuthorityFacts struct {
	Documents map[string]CitedDocument
	Pending   []ProposalRef
	Decisions map[string]core.Decision
}

// CitedAnswer is the state of one citation. Successor is set only for a
// cited decision whose replacements end at a confirmed decision.
type CitedAnswer struct {
	DocumentID       string
	Decision         bool
	Title            string
	ConfirmedVersion int
	Successor        string
	// Newer reports a confirmed answer: a version newer than the cited one,
	// or a confirmed replacement of the cited decision.
	Newer   bool
	Pending []ProposalRef
}

// CitedAuthority is the one answer every surface reads for an
// authority-conflict stop: the order clock, the task read, and the next
// action (component-work-orders rule 9; DEC-199). Answered needs every
// citation answered and no pending proposal on a cited item, and only then is
// Direction set.
type CitedAuthority struct {
	Citations []CitedAnswer
	Pending   []ProposalRef
	Blocked   bool
	Answered  bool
	Direction string
}

// ResolveCitedAuthority answers citations in their order. A cited decision is
// answered by the confirmed decision its replacements lead to. Only a
// proposal that names the cited decision itself holds it, and a dismissal is
// never an answer. Missing, cyclic, or over-long replacement links leave that
// one citation unanswered (DEC-199).
func ResolveCitedAuthority(citations []core.WorkOrderAuthorityConflictCitation, facts CitedAuthorityFacts) CitedAuthority {
	out := CitedAuthority{Citations: make([]CitedAnswer, 0, len(citations)), Pending: CitedProposals(citations, facts), Answered: len(citations) > 0}
	out.Blocked = len(out.Pending) > 0
	for _, citation := range citations {
		answer := CitedAnswer{DocumentID: citation.DocumentID, Decision: core.IsDecisionID(citation.DocumentID)}
		if answer.Decision {
			answer.Title = core.DecisionSummary(facts.Decisions[citation.DocumentID].Statement)
			answer.Successor = decisionSuccessor(citation.DocumentID, facts.Decisions)
			answer.Newer = answer.Successor != ""
		} else {
			answer.ConfirmedVersion = facts.Documents[citation.DocumentID].CurrentVersion
			answer.Newer = answer.ConfirmedVersion > citation.CitedVersion
		}
		for _, ref := range out.Pending {
			if ref.citedID() == citation.DocumentID {
				answer.Pending = append(answer.Pending, ref)
			}
		}
		out.Answered = out.Answered && answer.Newer
		out.Citations = append(out.Citations, answer)
	}
	out.Answered = out.Answered && !out.Blocked
	if out.Answered {
		out.Direction = ConfirmedAuthorityDirection(CitedDocumentIDs(citations), facts)
	}
	return out
}

// decisionSuccessor follows the replacements of a cited decision to the
// confirmed decision at their end, or returns "" when there is none. Each
// link must be recorded on both decisions. A chain longer than
// MaxDecisionReplacements, and therefore a cycle, has no answer, and no
// decision from its middle is named.
func decisionSuccessor(id string, decisions map[string]core.Decision) string {
	current, ok := decisions[id]
	for replacements := 0; ok && replacements <= MaxDecisionReplacements; replacements++ {
		if current.Status == core.DecisionConfirmed && current.SupersededBy == "" {
			if replacements == 0 {
				return ""
			}
			return current.ID
		}
		if current.Status != core.DecisionSuperseded || current.SupersededBy == "" {
			return ""
		}
		next, found := decisions[current.SupersededBy]
		ok = found && next.Supersedes == current.ID
		current = next
	}
	return ""
}

// CitedProposals returns the pending proposals on the cited items, whatever
// their origin, deduplicated and ordered by tier, ID, and version: each
// pending version of a cited requirement or System Design, and each decision
// proposed to replace a cited decision. A decision proposal is matched by the
// decision it replaces, never by its own ID, and it states whether its
// confirm route can still accept it. Task-context proposals never match
// (component-work-orders rule 9; req-operator-next-action AC-1.6; DEC-199).
func CitedProposals(citations []core.WorkOrderAuthorityConflictCitation, facts CitedAuthorityFacts) []ProposalRef {
	cited := map[string]bool{}
	for _, citation := range citations {
		cited[citation.DocumentID] = true
	}
	seen := map[ProposalRef]bool{}
	var out []ProposalRef
	for _, ref := range facts.Pending {
		if ref.Tier != "requirement" && ref.Tier != "system_design" {
			continue
		}
		if !cited[ref.ID] || ref.Version <= 0 || seen[ref] {
			continue
		}
		seen[ref] = true
		out = append(out, ref)
	}
	for _, decision := range facts.Decisions {
		if decision.Status != core.DecisionProposed || !core.IsDecisionID(decision.Supersedes) || !cited[decision.Supersedes] {
			continue
		}
		out = append(out, decisionProposalRef(decision, facts.Decisions))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Tier != out[j].Tier {
			return out[i].Tier < out[j].Tier
		}
		if out[i].ID != out[j].ID {
			if out[i].Tier == decisionTier {
				return decisionNumber(out[i].ID) < decisionNumber(out[j].ID)
			}
			return out[i].ID < out[j].ID
		}
		return out[i].Version < out[j].Version
	})
	return out
}

// decisionProposalRef states one proposed replacement of a cited decision and
// whether the confirm route can still accept it: that route refuses a
// proposal whose predecessor is no longer confirmed.
func decisionProposalRef(proposal core.Decision, decisions map[string]core.Decision) ProposalRef {
	canConfirm := decisions[proposal.Supersedes].Status == core.DecisionConfirmed
	ref := ProposalRef{Tier: decisionTier, ID: proposal.ID, Supersedes: proposal.Supersedes, CanConfirm: &canConfirm}
	if canConfirm {
		return ref
	}
	reason := proposal.Supersedes + " is no longer a confirmed decision."
	if successor := decisionSuccessor(proposal.Supersedes, decisions); successor != "" {
		reason = proposal.Supersedes + " was replaced by " + successor + "."
	}
	ref.ConfirmWithheldReason = reason + " You can dismiss " + proposal.ID + "."
	return ref
}

// decisionNumber is the n of DEC-n, so DEC-9 sorts before DEC-10.
func decisionNumber(id string) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(id, "DEC-"))
	return n
}

// CitedDocumentIDs lists each cited document or decision once, in
// first-citation order.
func CitedDocumentIDs(citations []core.WorkOrderAuthorityConflictCitation) []string {
	seen := map[string]bool{}
	var ids []string
	for _, citation := range citations {
		if seen[citation.DocumentID] {
			continue
		}
		seen[citation.DocumentID] = true
		ids = append(ids, citation.DocumentID)
	}
	return ids
}

// SplitCitedIDs separates cited decision IDs from cited requirement and
// System Design IDs, keeping the order of each.
func SplitCitedIDs(ids []string) (documents, decisions []string) {
	for _, id := range ids {
		if core.IsDecisionID(id) {
			decisions = append(decisions, id)
		} else {
			documents = append(documents, id)
		}
	}
	return documents, decisions
}

// ConfirmedAuthorityDirection is the one sentence that names each cited
// document with its newly confirmed version, and each cited decision with the
// decision that replaced it: the direction an authority-confirmed recovery
// records and the direction the answer choice suggests
// (feature-bounded-automatic-recovery AR-3a; feature-operator-next-action
// NA-4; DEC-199).
func ConfirmedAuthorityDirection(ids []string, facts CitedAuthorityFacts) string {
	named := make([]string, 0, len(ids))
	for _, id := range ids {
		if core.IsDecisionID(id) {
			named = append(named, id+" by "+decisionSuccessor(id, facts.Decisions))
			continue
		}
		named = append(named, fmt.Sprintf("%s v%d", id, facts.Documents[id].CurrentVersion))
	}
	return "Continue under the newly confirmed authority: " + strings.Join(named, ", ") + "."
}

// citesDecision reports whether any citation names a decision.
func citesDecision(citations []core.WorkOrderAuthorityConflictCitation) bool {
	return slices.ContainsFunc(citations, func(citation core.WorkOrderAuthorityConflictCitation) bool {
		return core.IsDecisionID(citation.DocumentID)
	})
}

// CitedRevisionsConfirmed reports whether every cited item has a confirmed
// answer. A document can be cited at more than one version. Its confirmed
// version must be newer than the highest of them, because the agent already
// knew each version that it cited and still stopped. The card and the order
// clock wait for the same version, so the next action never suggests a
// direction before they do. A cited decision needs a confirmed replacement.
// The answer selects presentation only and never recovers the order.
func CitedRevisionsConfirmed(citations []core.WorkOrderAuthorityConflictCitation, facts CitedAuthorityFacts) bool {
	if len(citations) == 0 {
		return false
	}
	if citesDecision(citations) {
		for _, answer := range ResolveCitedAuthority(citations, facts).Citations {
			if !answer.Newer {
				return false
			}
		}
		return true
	}
	highest := map[string]int{}
	for _, citation := range citations {
		if cited, ok := highest[citation.DocumentID]; !ok || citation.CitedVersion > cited {
			highest[citation.DocumentID] = citation.CitedVersion
		}
	}
	for id, cited := range highest {
		document, ok := facts.Documents[id]
		if !ok || document.CurrentVersion <= cited {
			return false
		}
	}
	return true
}

// citedQuestion completes an authority_conflict question from the cited
// items: the pending proposals to decide, the catalogue variant, and each
// citation as details state it. Rows 3a and 10 share it.
func citedQuestion(row built, in Input) built {
	facts := in.citedFacts()
	row.proposals = CitedProposals(row.citations, facts)
	row.details = citationDetails(row.citations, facts)
	pending, confirmed, needed := AgentQuestionCitedRevisions, AgentQuestionCitedConfirmed, AgentQuestionRevisionNeeded
	if citesDecision(row.citations) {
		pending, confirmed, needed = AgentQuestionProposalsPending, AgentQuestionConflictsAnswered, AgentQuestionAnswerNeeded
	}
	switch {
	case len(row.proposals) > 0:
		row.variant = pending
	case CitedRevisionsConfirmed(row.citations, facts):
		row.variant = confirmed
		row.direction = ConfirmedAuthorityDirection(CitedDocumentIDs(row.citations), facts)
	default:
		row.variant = needed
	}
	return row
}

// citationDetails states each citation in order. A document citation keeps
// its recorded fields; a decision citation adds its title and answer.
func citationDetails(citations []core.WorkOrderAuthorityConflictCitation, facts CitedAuthorityFacts) []CitationRef {
	if len(citations) == 0 {
		return nil
	}
	answers := ResolveCitedAuthority(citations, facts).Citations
	out := make([]CitationRef, len(citations))
	for i, citation := range citations {
		out[i] = CitationRef{DocumentID: citation.DocumentID, CitedVersion: citation.CitedVersion, StatementOrSectionID: citation.StatementOrSectionID}
		if answers[i].Decision {
			out[i].DocumentKind, out[i].DocumentTitle = decisionTier, answers[i].Title
			out[i].ConfirmedSuccessorID, out[i].NewerConfirmed = answers[i].Successor, answers[i].Newer
		}
	}
	return out
}

// authorityAnswerChoices adapts an authority_conflict checkpoint's answer
// choice. When every cited item has a confirmed answer and no pending
// proposal, the choice suggests the direction naming those answers; in every case
// its effect names each cited design pin that recovery advances, because
// recovering an implement order re-pins the task's designs in the same
// transaction (feature-operator-next-action NA-4; component-task-lifecycle).
func authorityAnswerChoices(base []ChoiceSpec, row built, documents map[string]CitedDocument) []ChoiceSpec {
	out := append([]ChoiceSpec(nil), base...)
	ids := CitedDocumentIDs(row.citations)
	for i := range out {
		if out[i].ID != "answer" {
			continue
		}
		if row.direction != "" {
			out[i].Direction = row.direction
			out[i].Label = "Recover with direction…"
			out[i].Effect = "Recovers the order. Suggested direction: " + out[i].Direction
		}
		out[i].Effect += repinSentences(ids, documents)
	}
	return out
}

// repinSentences names each cited System Design whose task pin lags its
// current confirmed version, ordered by document ID.
func repinSentences(ids []string, documents map[string]CitedDocument) string {
	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)
	out := ""
	for _, id := range sorted {
		document := documents[id]
		if document.PinnedVersion > 0 && document.CurrentVersion > document.PinnedVersion {
			out += fmt.Sprintf(" Recovery also re-pins %s from v%d to v%d.", id, document.PinnedVersion, document.CurrentVersion)
		}
	}
	return out
}

// The Recover and Start over effects state the real difference between the
// two acts before a click. Recover keeps the task, its branch, and its pull
// request. Start over cancels the task and files a successor with a new branch
// assignment, and a separate close job then tries to close the open pull
// request, so the text says "tries" (req-operator-next-action REQ-1, AC-1.8;
// component-next-action invariant 17; component-task-lifecycle; DEC-126).
const startOverEffect = "Cancels this task and creates a new task with a new branch. Conveyor also tries to close this task's open pull request."

func parkedChoices() []ChoiceSpec {
	return []ChoiceSpec{
		{ID: "recover", Label: "Recover", Effect: "Puts this task back in the queue. Keeps its branch and any existing pull request.", Method: "POST", Path: "/v1/tasks/{id}/redispatch", Capability: core.CapabilityRecoverWork},
		{ID: "close", Label: "Close", Effect: "Closes the task.", Method: "POST", Path: "/v1/tasks/{id}/close", Capability: core.CapabilityOperateGates},
		{ID: "start_over", Label: "Start over", Effect: startOverEffect, Method: "POST", Path: "/v1/tasks/{id}/restart", Capability: core.CapabilityOperateGates},
	}
}

func stalledChoices() []ChoiceSpec {
	return []ChoiceSpec{
		{ID: "recover", Label: "Recover", Effect: "Puts this work order back in the queue. Keeps this task, its branch, and any existing pull request.", Method: "POST", Path: "/v1/work-orders/{order_id}/recover", Capability: core.CapabilityRecoverWork},
		{ID: "redispatch", Label: "Redispatch", Effect: "Puts the task back in the queue.", Method: "POST", Path: "/v1/tasks/{id}/redispatch", Capability: core.CapabilityRecoverWork},
		{ID: "start_over", Label: "Start over", Effect: startOverEffect, Method: "POST", Path: "/v1/tasks/{id}/restart", Capability: core.CapabilityOperateGates},
		{ID: "change_policy", Label: "Change policy", Effect: "Changes the frozen policy that blocks recovery.", Method: "POST", Path: "/v1/tasks/{id}/policy", Capability: core.CapabilityOperateGates},
	}
}

// identicalFailureChoices are the three acts at a repeated identical failure
// (req-bounded-automatic-recovery REQ-2). Retry once keeps the choice ID
// recover, which the task recover route and every client already read. Wait for
// a task uses the same route with wait_for_task_id and changes dependencies,
// so it needs operate_gates too (component-task-lifecycle rule 6).
func identicalFailureChoices() []ChoiceSpec {
	return []ChoiceSpec{
		{ID: "recover", Label: "Retry once", Effect: "Tries one more time. Stops again if the same failure repeats.", Method: "POST", Path: "/v1/work-orders/{order_id}/recover", Capability: core.CapabilityRecoverWork},
		{ID: "wait_for_task", Label: "Wait for a task", Effect: "Makes this task wait for the task you name. Work resumes when that task merges.", Method: "POST", Path: "/v1/work-orders/{order_id}/recover", Capability: core.CapabilityRecoverWork},
		{ID: "close", Label: "Close", Effect: "Closes the task.", Method: "POST", Path: "/v1/tasks/{id}/close", Capability: core.CapabilityOperateGates},
	}
}

// waitForTaskRefusal withholds the wait where its route would refuse it: on an
// order whose stage waits for no dependency, and from a caller without both
// capabilities. It asks the route's own stage predicate
// (component-next-action rule 5).
func waitForTaskRefusal(in Input, order core.WorkOrder) string {
	if text := core.WaitForTaskStageRefusal(order.Stage); text != "" {
		return text
	}
	recover, gates := in.Capabilities[core.CapabilityRecoverWork], in.Capabilities[core.CapabilityOperateGates]
	switch {
	case !recover && !gates:
		return "You need recover_work and operate_gates."
	case !recover:
		return "You need recover_work."
	case !gates:
		return "You need operate_gates."
	}
	return ""
}

// claimFailingRedispatchRefusal withholds redispatch from a claim_failing stall
// whose route would accept it: a queued order behind a return to an earlier
// stage holds no stage. Repairing the database is not a route, so that stall
// offers no redispatch (component-next-action, Invariants 6).
const claimFailingRedispatchRefusal = "redispatch cannot repair the server database error that fails this order's claims"

// claimFailingChoices are the stalled choices with redispatch never offered.
// The route's predicate alone does not cover this stall, because the route
// accepts a queued order that holds no stage (req-operator-next-action AC-1.4,
// AC-1.8; component-next-action, Invariants 6).
func claimFailingChoices() []ChoiceSpec {
	specs := stalledChoices()
	for i := range specs {
		if specs[i].ID == "redispatch" {
			specs[i].Refusal = claimFailingRedispatchRefusal
		}
	}
	return specs
}

func roundChoices() []ChoiceSpec {
	return []ChoiceSpec{
		{ID: "retry_round", Label: "Retry round", Effect: "Retries the review round.", Method: "POST", Path: "/v1/tasks/{id}/review-round/retry", Capability: core.CapabilityOperateGates},
		{ID: "recover_round", Label: "Recover round", Effect: "Recovers the interrupted review round.", Method: "POST", Path: "/v1/tasks/{id}/review-round/recover", Capability: core.CapabilityRecoverWork},
	}
}

// deliveryRetryChoices is the act that answers a stopped verification summary.
func deliveryRetryChoices() []ChoiceSpec {
	return []ChoiceSpec{
		{ID: "retry_delivery", Label: "Retry summary", Effect: "Retries every failed verification summary of this task.", Method: "POST", Path: "/v1/tasks/{id}/verification/deliveries/retry", Capability: core.CapabilityRecoverWork},
	}
}

func dependencyChoices() []ChoiceSpec {
	return []ChoiceSpec{
		{ID: "remove_dependency", Label: "Remove dependency", Effect: "Removes the blocking dependency.", Method: "DELETE", Path: "/v1/tasks/{id}/dependencies/{dependency_id}", Capability: core.CapabilityOperateGates},
		{ID: "close", Label: "Close", Effect: "Closes the task.", Method: "POST", Path: "/v1/tasks/{id}/close", Capability: core.CapabilityOperateGates},
	}
}

func selectChoices(in Input, specs []ChoiceSpec, order *core.WorkOrder) ([]Choice, []Refusal) {
	var choices []Choice
	var refusals []Refusal
	for _, spec := range specs {
		path := spec.Path
		if order != nil {
			path = replaceOrder(path, order.ID)
		}
		// A workspace ID is free text, so it is escaped. That also keeps a
		// placeholder inside it from expanding.
		path = replace(path, "{workspace_id}", url.PathEscape(in.Task.Workspace))
		path = replaceTask(path, in.Task.ID)
		refusal, code := refuseChoice(in, spec, order)
		if refusal != "" {
			refusals = append(refusals, Refusal{Choice: spec.ID, Text: refusal, Code: code})
			continue
		}
		label, effect := spec.Label, spec.Effect
		if spec.ID == "merge" || spec.ID == "approve" {
			if riskLabel, riskEffect, _, ok := riskApprovalChoice(in, spec.ID); ok {
				if riskLabel != "" {
					label = riskLabel
				}
				if riskEffect != "" {
					effect = riskEffect
				}
			}
		}
		choices = append(choices, Choice{
			ID: spec.ID, Label: label, Effect: effect, Method: spec.Method, Path: path,
			Capability: string(spec.Capability), Allowed: in.Capabilities[spec.Capability], Direction: spec.Direction,
		})
	}
	if choices == nil {
		choices = []Choice{}
	}
	return choices, refusals
}

// refuseChoice states why a choice's route would refuse it, and the route's
// refusal code when it answers one. Empty text admits the choice.
func refuseChoice(in Input, spec ChoiceSpec, order *core.WorkOrder) (string, string) {
	if spec.ID == "approve" {
		// The review route refuses the same approve with the same predicate.
		if text, code := core.NextActionApproveRefusal(in.Task, in.GateSource, in.AgentReviews); text != "" {
			return text, code
		}
	}
	if spec.ID == "merge" || spec.ID == "approve" {
		// An enforcing task withholds the act when the caller's approval
		// cannot count or cannot complete the merge (req-risk-based-review
		// AC-8.7, REQ-9).
		if _, _, refusal, ok := riskApprovalChoice(in, spec.ID); ok && refusal != "" {
			return refusal, ApprovalNotPossibleCode
		}
	}
	return refuseChoiceText(in, spec, order), ""
}

// ApprovalNotPossibleCode marks the refusal of an enforcing task's merge or
// approve choice whose approval cannot count or cannot complete the merge.
const ApprovalNotPossibleCode = "approval_not_possible"

func refuseChoiceText(in Input, spec ChoiceSpec, order *core.WorkOrder) string {
	switch id := spec.ID; id {
	case "recover", "answer":
		// The parked recover names the task-scoped redispatch route, which
		// admits a parked task with no current order and restores its
		// recovery stage, so it asks that route's predicate; only the
		// order-scoped recover route needs an order (component-next-action,
		// Invariants 7; req-operator-next-action AC-1.4).
		if strings.HasPrefix(spec.Path, "/v1/tasks/") {
			return core.NextActionRedispatchRefusal(in.Task, in.Orders)
		}
		if order == nil {
			return "no order to recover"
		}
		return core.NextActionRecoverRefusal(*order)
	case "wait_for_task":
		if order == nil {
			return "no order to recover"
		}
		if text := core.NextActionRecoverRefusal(*order); text != "" {
			return text
		}
		return waitForTaskRefusal(in, *order)
	case "record_dispositions":
		if order == nil {
			return "no order to recover"
		}
		if text := core.NextActionRecoverRefusal(*order); text != "" {
			return text
		}
		return dispositionRefusal(in, *order)
	case "approve":
		if in.Task.GateKind == core.GateKindPlanRevision {
			return core.NextActionPlainApproveRefusal(in.Task.GateKind)
		}
		return core.NextActionSupersessionRefusal(in.GateSpecVersion, latestVersion(in))
	case "merge":
		return mergeAtGateRefusal(in)
	case "approve_revision", "decline":
		return core.NextActionSupersessionRefusal(in.GateSpecVersion, latestVersion(in))
	case "redispatch":
		if text := core.NextActionRedispatchRefusal(in.Task, in.Orders); text != "" {
			return text
		}
		return spec.Refusal
	case "change_policy":
		if order == nil || order.RecoveryRefusal == "" {
			return core.NextActionChangePolicyRefusal("")
		}
		return ""
	case "remove_dependency":
		if len(in.Blockers) == 0 && (order == nil || len(order.UnsatisfiableTaskIDs) == 0) {
			return "no dependency to remove"
		}
		return ""
	case "fix_merge_conflict":
		if !in.MergeConflict.Open || !in.MergeConflict.Exhausted {
			return "conflict fix is refused before automatic fixes are exhausted"
		}
		return ""
	case "retry_round":
		// The route retries only a round that ended with a reviewer timeout,
		// so another failure, such as a failed merge, does not admit it.
		if !in.Markers.ReviewRecovery {
			return noReviewRoundText
		}
		return ""
	case "recover_round":
		// The route recovers only an interrupted round. A round that timed out
		// is over, and only a retry answers it.
		if !in.Markers.InterruptedReview {
			return "review-round recover is refused without an interrupted round"
		}
		return ""
	default:
		return spec.Refusal
	}
}

// dispositionRefusal withholds the record_dispositions choice unless the
// selected verify order has a disposition set the recovery validator accepts
// (component-next-action invariants 7 and 15).
func dispositionRefusal(in Input, order core.WorkOrder) string {
	input, ok := in.Dispositions[order.ID]
	switch {
	case ok && len(input.Set) > 0:
		return ""
	case ok && input.Refusal != "":
		return input.Refusal
	default:
		return fmt.Sprintf("verify order %s has no sealed verification checkpoint to dispose", order.ID)
	}
}

func latestVersion(in Input) int {
	if in.LatestSpec == nil {
		return 0
	}
	return in.LatestSpec.Version
}

func replaceTask(path, id string) string {
	return replace(path, "{id}", id)
}

func replaceOrder(path, id string) string {
	return replace(path, "{order_id}", id)
}

func replace(path, token, value string) string {
	out := ""
	for {
		i := index(path, token)
		if i < 0 {
			return out + path
		}
		out += path[:i] + value
		path = path[i+len(token):]
	}
}

func index(s, token string) int {
	if len(token) == 0 || len(s) < len(token) {
		return -1
	}
	for i := 0; i+len(token) <= len(s); i++ {
		if s[i:i+len(token)] == token {
			return i
		}
	}
	return -1
}

func choiceSummary(id string) string {
	return fmt.Sprintf("choice %s", id)
}

// mergeAtGateRefusal refuses the merge_approval gate's one-act merge unless
// the last-known readiness peek is MERGEABLE; an unread peek is UNKNOWN
// (DEC-64(3); DEC-61). The approved-task merge choice is never refused here.
func mergeAtGateRefusal(in Input) string {
	if in.Task.State != core.TaskAwaiting || in.Task.GateKind != core.GateKindMergeApproval {
		return ""
	}
	state := "UNKNOWN"
	if in.MergeReadiness != nil && in.MergeReadiness.State != "" {
		state = in.MergeReadiness.State
	}
	if state == "MERGEABLE" {
		return ""
	}
	return "merge readiness " + state
}

// riskApprovalChoice decides the merge and approve choices of an enforcing
// task from the caller's own approval (req-risk-based-review AC-8.3, AC-8.7,
// AC-11.1, REQ-9; component-next-action, The statement). The merge choice keeps its
// label, and opens the merge confirmation, only when the act lands the head:
// the requirements are already met, or the caller's approval meets every one
// of them. When the caller's approval counts but leaves the task short, the
// merge choice is labelled Approve and both choices state what is still
// needed. When the caller's approval cannot count, or only a waiver can meet
// what is missing, both choices are withheld with the reason, so no surface
// offers an act that the route refuses or that cannot merge. The routes and
// the dispatcher decide with the same evaluation; nothing here waives a
// condition. ok is false for every other task, which keeps its choices.
func riskApprovalChoice(in Input, id string) (label, effect, refusal string, ok bool) {
	a := in.RiskApprovals
	if a == nil || a.Satisfied {
		return "", "", "", false
	}
	verb := "merge"
	if id == "approve" {
		verb = "approve the merge"
	}
	if a.Remaining == 0 && a.WaiverNeeded {
		return "", "", "No approval can complete the merge now. A person who is not an author must first waive the trusted author's approval.", true
	}
	c := a.Caller
	if c == nil {
		// No person is named, so the act is stated as an approval that
		// merges only when the requirements are met.
		if id == "approve" {
			return "", "Records your approval. Conveyor approves the merge only when the required approvals are complete.", "", true
		}
		return "Approve", "Records your approval. Conveyor merges only when the required approvals are complete.", "", true
	}
	if !c.Eligible {
		return "", "", callerReasonText(c.Reason) + " The merge still needs " + shortfallText(RiskShortfall{
			Remaining: a.Remaining, TrustedAuthorNeeded: a.TrustedAuthorNeeded, NonAuthorNeeded: a.NonAuthorNeeded, WaiverNeeded: a.WaiverNeeded,
		}) + ".", true
	}
	if c.Completes {
		if id == "approve" {
			return "", "Records your approval and approves the merge. Your approval completes the required approvals.", "", true
		}
		return "", "Records your approval and merges the reviewed head. Your approval completes the required approvals.", "", true
	}
	text := "Records your approval. It does not " + verb + ", because the merge still needs " + shortfallText(c.After) + "."
	if id == "approve" {
		return "", text, "", true
	}
	return "Approve", text, "", true
}

// callerReasonText states in plain words why the caller's approval does not
// count.
func callerReasonText(reason string) string {
	switch reason {
	case riskpolicy.ApprovalReasonAlreadyCounted:
		return "Your approval of this head is already recorded."
	case riskpolicy.ApprovalReasonUntrustedAuthor:
		return "Your approval does not count, because you are an author who is not trusted."
	case riskpolicy.ApprovalReasonAuthorOfUntrusted:
		return "Your approval does not count, because you are an author and another author is not trusted."
	case riskpolicy.ApprovalReasonNoCapability:
		return "Your approval does not count, because you do not hold operate_gates."
	}
	return "Your approval does not count."
}

// shortfallText names what an approval count still needs, as the object of
// "the merge still needs".
func shortfallText(s RiskShortfall) string {
	var parts []string
	if s.Remaining > 0 {
		approvals := fmt.Sprintf("%d more approvals", s.Remaining)
		if s.Remaining == 1 {
			approvals = "1 more approval"
		}
		var including []string
		if s.TrustedAuthorNeeded {
			including = append(including, "a trusted author's approval")
		}
		if s.NonAuthorNeeded {
			including = append(including, "an approval from a person who is not an author")
		}
		if len(including) > 0 {
			approvals += ", including " + strings.Join(including, " and ")
		}
		parts = append(parts, approvals)
	}
	if s.WaiverNeeded {
		parts = append(parts, "a waiver of the trusted author's approval by a person who is not an author")
	}
	if len(parts) == 0 {
		return "no more approvals"
	}
	return strings.Join(parts, ", and ")
}
