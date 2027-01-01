package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"

	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"

	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
)

// NextActionOptions is the caller view the projection cannot read from the task.
type NextActionOptions struct {
	Now             time.Time
	Capabilities    map[core.Capability]bool
	CanChangePolicy bool
	LiveClaimants   *nextaction.ClaimantView
	// MarkersLoaded skips a second marker read when the caller already has them.
	MarkersLoaded bool
	Markers       []ActivityMarker
	// OrdersLoaded skips a second order read when the caller already has them.
	OrdersLoaded bool
	Orders       []core.WorkOrder
	// ProposalsLoaded distinguishes a loaded empty selection from an unread one.
	ProposalsLoaded bool
	Proposals       []core.PendingProposal
	// CitedDecisionsLoaded shares the caller's ListCitedDecisions read, which
	// must cover every decision the tasks' checkpoints cite.
	CitedDecisionsLoaded bool
	CitedDecisions       map[string]core.Decision
	// MergeReadiness returns the last-known readiness peek of a
	// merge_approval gate without a forge call, or nil when none is known
	// (DEC-64(3); DEC-61).
	MergeReadiness func(context.Context, core.Task) *nextaction.MergeReadiness
	// OpenTasksLoaded skips the dependency view's neighborhood read when the
	// caller already holds every open task in the workspace.
	OpenTasksLoaded bool
	OpenTasks       []core.Task
	// CompactOnly marks a caller that consumes only nextaction.CompactFrom.
	// Row 11's disposition set feeds only details and choices, so its
	// verification read is skipped, except for a sealed verify order whose
	// set decides between row 10 and row 11 (nextaction.DispositionDecidesRow);
	// every compact field is projected from the same input as a full read
	// (component-next-action invariant 15).
	CompactOnly bool
	// TrustedAuthors returns the live trusted_authors list of a task's
	// repository (req-risk-based-review AC-9.3). Nil reads the empty list.
	TrustedAuthors func(context.Context, core.Task) ([]string, error)
	// CallerUserID is the person the next action is stated for. An enforcing
	// task's merge choice is worded from that person's own approval: Merge
	// only when it lands the head, Approve when it is recorded short of the
	// requirements, and a refusal when it cannot count. Empty states no caller.
	CallerUserID string
}

// ReadNextAction projects one task. Missing tasks return the store's not-found error.
func ReadNextAction(ctx context.Context, st Store, taskID string, opts NextActionOptions) (nextaction.NextAction, error) {
	task, err := st.GetTask(ctx, taskID)
	if err != nil {
		return nextaction.NextAction{}, err
	}
	projected, err := ReadNextActions(ctx, st, []core.Task{task}, opts)
	if err != nil {
		return nextaction.NextAction{}, err
	}
	return projected[task.ID], nil
}

// ReadNextActionForTask projects one task the caller already read, with that
// task's orders as ListWorkOrdersForTasks returns them, so it adds no
// GetTask and no order read; an empty slice is a loaded empty selection.
// For the same stored state and options it returns what ReadNextAction
// returns for the task's ID (component-work-orders, Next action).
func ReadNextActionForTask(ctx context.Context, st Store, task core.Task, orders []core.WorkOrder, opts NextActionOptions) (nextaction.NextAction, error) {
	if orders == nil {
		orders = []core.WorkOrder{}
	}
	opts.OrdersLoaded = true
	opts.Orders = orders
	projected, err := ReadNextActions(ctx, st, []core.Task{task}, opts)
	if err != nil {
		return nextaction.NextAction{}, err
	}
	return projected[task.ID], nil
}

// ReadNextActions projects each task from one batch of orders, markers, and proposals.
func ReadNextActions(ctx context.Context, st Store, tasks []core.Task, opts NextActionOptions) (map[string]nextaction.NextAction, error) {
	if opts.Now.IsZero() {
		opts.Now = time.Now().UTC()
	}
	ids := make([]string, len(tasks))
	for i := range tasks {
		ids[i] = tasks[i].ID
	}
	var orders []core.WorkOrder
	var err error
	if opts.OrdersLoaded {
		orders = opts.Orders
	} else {
		orders, err = st.ListWorkOrdersForTasks(ctx, ids)
		if err != nil {
			return nil, err
		}
	}
	var markers []ActivityMarker
	if opts.MarkersLoaded {
		markers = opts.Markers
	} else {
		markers, err = st.ListActivityMarkersForTasks(ctx, ids)
		if err != nil {
			return nil, err
		}
	}
	// The proposals a task reads are the pending revisions its citations
	// name, whatever their origin, so an unloaded selection is read after
	// assembly for the cited documents only; the inbox passes its global
	// queue (req-operator-next-action AC-1.6; component-next-action
	// invariant 1).
	proposals := opts.Proposals
	dependencies, err := readDependencyView(ctx, st, tasks, orders, opts)
	if err != nil {
		return nil, err
	}
	histories, specs, err := readAssemblerHistory(ctx, st, tasks)
	if err != nil {
		return nil, err
	}
	checkStatuses, err := readAssemblerCheckStatus(ctx, st, tasks)
	if err != nil {
		return nil, err
	}
	kitChanges, err := ReadPendingVerificationKitChanges(ctx, st, tasks, histories)
	if err != nil {
		return nil, err
	}
	riskApprovals, err := readAssemblerRiskApprovals(ctx, st, tasks, orders, opts)
	if err != nil {
		return nil, err
	}
	// Only the question, choices, and refusals read the agent review count,
	// and a compact read states none of them.
	agentReviews := map[string]core.AgentReviewCount{}
	if !opts.CompactOnly {
		if agentReviews, err = readAgentReviewCounts(ctx, st, tasks, histories); err != nil {
			return nil, err
		}
	}
	planRiskOrders, err := readAssemblerPlanRiskOrders(ctx, st, tasks, specs)
	if err != nil {
		return nil, err
	}

	claimFailures, err := readClaimFailures(ctx, st, orders)
	if err != nil {
		return nil, err
	}
	ordersByTask := map[string][]core.WorkOrder{}
	for _, order := range orders {
		ordersByTask[order.TaskID] = append(ordersByTask[order.TaskID], withDependencyBlockers(order, dependencies.blockers[order.TaskID]))
	}
	markerByTask := map[string]ActivityMarker{}
	for _, marker := range markers {
		markerByTask[marker.TaskID] = marker
	}
	inputs := make([]nextaction.Input, len(tasks))
	var checkpointed []int
	for i, task := range tasks {
		input := assembleInput(ctx, task, ordersByTask[task.ID], markerByTask[task.ID], proposals, histories[task.ID], specs, opts)
		input.Blockers = dependencies.forward[task.ID]
		input.Blocks = dependencies.blocks[task.ID]

		input.CheckStatus = checkStatuses[task.ID]
		input.KitChange = kitChanges[task.ID]
		input.AgentReviews = agentReviews[task.ID]
		if approvals, ok := riskApprovals[task.ID]; ok {
			input.RiskHumanApprovals = approvals.Required
			input.RiskApprovals = &approvals
		}
		if ref, ok := planRiskOrders[task.ID]; ok {
			// The order's state comes from the task's order read when that
			// read holds it, so the row and every other selector see one
			// state of the order.
			for _, order := range ordersByTask[task.ID] {
				if order.ID == ref.Order.ID {
					ref.Order = order
				}
			}
			input.PlanRiskOrder = &ref
		}
		input.ClaimFailures = claimFailuresFor(ordersByTask[task.ID], claimFailures)

		if len(nextaction.CitedDocumentIDs(assemblerCitations(input))) > 0 {
			checkpointed = append(checkpointed, i)
		}
		inputs[i] = input
	}
	if !opts.ProposalsLoaded {
		if err := readCitedProposals(ctx, st, inputs); err != nil {
			return nil, err
		}
	}
	if err := readCitedDocuments(ctx, st, tasks, inputs, checkpointed); err != nil {
		return nil, err
	}
	if err := readCitedDecisions(ctx, st, inputs, opts); err != nil {
		return nil, err
	}
	out := make(map[string]nextaction.NextAction, len(tasks))
	var disposed []int
	for i, task := range tasks {
		action := nextaction.Project(inputs[i])
		// Row 11 reads its selected order's disposition set only when it
		// wins, so no other row ever carries the set. A compact read skips
		// the set unless the set decides between row 10 and row 11 for the
		// sealed verify order row 11 selects; then it reads the set for that
		// one order, so a compact read and a full read state the same
		// compact fields (component-next-action invariant 15).
		if action.Kind == nextaction.KindVerificationDisposition && action.CurrentOrder != nil && (!opts.CompactOnly || nextaction.DispositionDecidesRow(inputs[i])) {
			disposed = append(disposed, i)
		}
		out[task.ID] = action
	}
	if len(disposed) == 0 {
		return out, nil
	}
	dispositions, err := readDispositionInputs(ctx, st, tasks, inputs, out, disposed)
	if err != nil {
		return nil, err
	}
	for _, i := range disposed {
		orderID := out[tasks[i].ID].CurrentOrder.ID
		inputs[i].Dispositions = map[string]nextaction.DispositionInput{orderID: dispositions[i]}
		out[tasks[i].ID] = nextaction.Project(inputs[i])
	}
	return out, nil
}

// readClaimFailures reads the claim-failure records of the batch's queued
// orders with one ListWorkOrderClaimFailures call, and issues none when the
// batch has no queued order (component-work-orders, Next action).
func readClaimFailures(ctx context.Context, st Store, orders []core.WorkOrder) (map[string]core.WorkOrderClaimFailure, error) {
	var ids []string
	for _, order := range orders {
		if order.State == core.WorkOrderQueued {
			ids = append(ids, order.ID)
		}
	}
	out := map[string]core.WorkOrderClaimFailure{}
	if len(ids) == 0 {
		return out, nil
	}
	records, err := st.ListWorkOrderClaimFailures(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, record := range records {
		out[record.WorkOrderID] = record
	}
	return out, nil
}

// claimFailuresFor selects one task's records, or nil when it has none.
func claimFailuresFor(orders []core.WorkOrder, records map[string]core.WorkOrderClaimFailure) map[string]core.WorkOrderClaimFailure {
	var out map[string]core.WorkOrderClaimFailure
	for _, order := range orders {
		if record, ok := records[order.ID]; ok {
			if out == nil {
				out = map[string]core.WorkOrderClaimFailure{}
			}
			out[order.ID] = record
		}
	}
	return out
}

// dependencyView is one reading of the workspace's dependency edges. Forward
// references fill blocked_by on a dependent; blocks lists, on a blocker, the
// open dependents whose latest queued order names it. Both come from the same
// ListDependencyBlockers result, the one that stamps blocking_task_ids on the
// dependents' orders, so the two sides always describe the same edges
// (feature-operator-next-action NA-3, Dependents; req-operator-next-action
// AC-2.1).
type dependencyView struct {
	blockers map[string]DependencyBlockers
	forward  map[string][]nextaction.BlockerRef
	blocks   map[string][]nextaction.BlockerRef
}

var openTaskStates = []core.TaskState{core.TaskClaiming, core.TaskQueued, core.TaskRunning, core.TaskAwaiting, core.TaskApproved, core.TaskParked}

// readDependencyView reads the requested tasks' dependency neighborhood: the
// open tasks that depend on them, from the caller's preloaded open tasks or
// one ListOpenDependents read, so a blocker projected alone, or inside a
// filtered page, still names dependents outside the request without loading
// unrelated workspace tasks. Orders are read only for dependents the request
// did not already load, and every blocker outside the request is read with
// one ListTaskHeads call.
func readDependencyView(ctx context.Context, st Store, tasks []core.Task, orders []core.WorkOrder, opts NextActionOptions) (dependencyView, error) {
	view := dependencyView{blockers: map[string]DependencyBlockers{}, forward: map[string][]nextaction.BlockerRef{}, blocks: map[string][]nextaction.BlockerRef{}}
	if len(tasks) == 0 {
		return view, nil
	}
	requested := map[string]bool{}
	requestedIDs := make([]string, 0, len(tasks))
	for _, task := range tasks {
		if !requested[task.ID] {
			requestedIDs = append(requestedIDs, task.ID)
		}
		requested[task.ID] = true
	}
	var open []TaskHead
	var err error
	if opts.OpenTasksLoaded {
		workspace, _ := WorkspaceFromContext(ctx)
		for _, task := range opts.OpenTasks {
			if (workspace != "" && task.Workspace != workspace) || core.TaskTerminal(task.State) {
				continue
			}
			open = append(open, TaskHead{ID: task.ID, Title: task.Title, State: task.State})
		}
	} else {
		sort.Strings(requestedIDs)
		if open, err = st.ListOpenDependents(ctx, requestedIDs); err != nil {
			return view, err
		}
	}
	known := map[string]TaskHead{}
	ids := make([]string, 0, len(tasks)+len(open))
	var candidates []TaskHead
	for _, head := range open {
		if _, seen := known[head.ID]; seen {
			continue
		}
		known[head.ID] = head
		candidates = append(candidates, head)
		ids = append(ids, head.ID)
	}
	for _, task := range tasks {
		if _, listed := known[task.ID]; !listed {
			ids = append(ids, task.ID)
		}
		known[task.ID] = TaskHead{ID: task.ID, Title: task.Title, State: task.State}
	}
	view.blockers, err = st.ListDependencyBlockers(ctx, ids)
	if err != nil {
		return view, err
	}
	ordersByTask := map[string][]core.WorkOrder{}
	for _, order := range orders {
		ordersByTask[order.TaskID] = append(ordersByTask[order.TaskID], order)
	}
	var dependents []TaskHead
	var unloaded []string
	for _, task := range candidates {
		for _, blocker := range view.blockers[task.ID].BlockingTaskIDs {
			if requested[blocker] {
				dependents = append(dependents, task)
				if !requested[task.ID] {
					unloaded = append(unloaded, task.ID)
				}
				break
			}
		}
	}
	if len(unloaded) > 0 {
		more, err := st.ListWorkOrdersForTasks(ctx, unloaded)
		if err != nil {
			return view, err
		}
		for _, order := range more {
			ordersByTask[order.TaskID] = append(ordersByTask[order.TaskID], order)
		}
	}
	for _, dependent := range dependents {
		taskOrders := make([]core.WorkOrder, 0, len(ordersByTask[dependent.ID]))
		for _, order := range ordersByTask[dependent.ID] {
			taskOrders = append(taskOrders, withDependencyBlockers(order, view.blockers[dependent.ID]))
		}
		latest := nextaction.LatestQueued(taskOrders)
		if latest == nil {
			continue
		}
		for _, blocker := range latest.BlockingTaskIDs {
			if requested[blocker] {
				view.blocks[blocker] = append(view.blocks[blocker], nextaction.BlockerRef{TaskID: dependent.ID, Title: dependent.Title, State: string(dependent.State)})
			}
		}
	}
	for id := range view.blocks {
		refs := view.blocks[id]
		sort.Slice(refs, func(i, j int) bool { return refs[i].TaskID < refs[j].TaskID })
	}
	// Blockers outside the request and its dependents, open, merged, or
	// closed, are read in one batch rather than one task read each.
	heads := map[string]TaskHead{}
	var missing []string
	for id := range requested {
		for _, blockerID := range view.blockers[id].BlockingTaskIDs {
			if _, ok := known[blockerID]; !ok && !slices.Contains(missing, blockerID) {
				missing = append(missing, blockerID)
			}
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		heads, err = st.ListTaskHeads(ctx, missing)
		if err != nil {
			return view, err
		}
	}
	for id := range requested {
		blockerIDs := view.blockers[id].BlockingTaskIDs
		refs := make([]nextaction.BlockerRef, 0, len(blockerIDs))
		for _, blockerID := range blockerIDs {
			if blocker, ok := known[blockerID]; ok {
				refs = append(refs, nextaction.BlockerRef{TaskID: blocker.ID, Title: blocker.Title, State: string(blocker.State)})
				continue
			}
			head, ok := heads[blockerID]
			if !ok {
				return view, fmt.Errorf("%w: task %s", ErrNotFound, blockerID)
			}
			refs = append(refs, nextaction.BlockerRef{TaskID: head.ID, Title: head.Title, State: string(head.State)})
		}
		view.forward[id] = refs
	}
	return view, nil
}

// readCitedDocuments fills CitedDocuments for the batch's tasks whose row-9
// checkpoint has class authority_conflict: every cited document's current
// confirmed version from one ListDocumentHeads call and, for a System Design
// attached to the task, its pinned version from one ListTaskContextDesignPins
// call. A missing, archived, or unconfirmed document is left out; any read
// error fails the projection (component-work-orders, Next action;
// feature-operator-next-action NA-3).
// assemblerCitations returns the authority-conflict citations whose
// documents a statement reads: those of the plan risk order's own checkpoint
// when row 3a states its decision request, and otherwise those of the
// checkpoint row 10 reads (component-next-action, The statement, row 3a and
// invariant 10).
func assemblerCitations(input nextaction.Input) []core.WorkOrderAuthorityConflictCitation {
	if citations := nextaction.PlanRiskCheckpointCitations(input); len(citations) > 0 {
		return citations
	}
	if input.Markers.CheckpointDecision && input.Markers.CheckpointClass == core.WorkOrderCheckpointClassAuthorityConflict {
		return input.Markers.Citations
	}
	return nil
}

func readCitedDocuments(ctx context.Context, st Store, tasks []core.Task, inputs []nextaction.Input, checkpointed []int) error {
	if len(checkpointed) == 0 {
		return nil
	}
	taskIDs := make([]string, 0, len(checkpointed))
	var documentIDs []string
	for _, i := range checkpointed {
		taskIDs = append(taskIDs, tasks[i].ID)
		cited, _ := nextaction.SplitCitedIDs(nextaction.CitedDocumentIDs(assemblerCitations(inputs[i])))
		for _, id := range cited {
			if !slices.Contains(documentIDs, id) {
				documentIDs = append(documentIDs, id)
			}
		}
	}
	if len(documentIDs) == 0 {
		return nil
	}
	sort.Strings(documentIDs)
	heads, err := st.ListDocumentHeads(ctx, documentIDs)
	if err != nil {
		return err
	}
	pins, err := st.ListTaskContextDesignPins(ctx, taskIDs, documentIDs)
	if err != nil {
		return err
	}
	for _, i := range checkpointed {
		ids, _ := nextaction.SplitCitedIDs(nextaction.CitedDocumentIDs(assemblerCitations(inputs[i])))
		out := make(map[string]nextaction.CitedDocument, len(ids))
		for _, id := range ids {
			head, ok := heads[id]
			if !ok || head.Archived || head.CurrentVersion <= 0 {
				continue
			}
			cited := nextaction.CitedDocument{CurrentVersion: head.CurrentVersion}
			if head.Tier == DocumentHeadSystemDesign {
				cited.PinnedVersion = pins[tasks[i].ID][id]
			}
			out[id] = cited
		}
		inputs[i].CitedDocuments = out
	}
	return nil
}

// readCitedProposals reads, in one ListPendingProposalsForDocuments call, the
// pending revisions of every document a batch task's citations name, and
// issues none when no task cites a document. Task-origin, decision, and
// task-context proposals are never read here: the projection selects only
// nextaction.CitedProposals, and readCitedDecisions reads the proposed
// replacements of cited decisions.
func readCitedProposals(ctx context.Context, st Store, inputs []nextaction.Input) error {
	perTask := make([][]string, len(inputs))
	seen := map[string]bool{}
	var documentIDs []string
	for i := range inputs {
		ids, _ := nextaction.SplitCitedIDs(inputCitedIDs(inputs[i]))
		perTask[i] = ids
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				documentIDs = append(documentIDs, id)
			}
		}
	}
	if len(documentIDs) == 0 {
		return nil
	}
	sort.Strings(documentIDs)
	proposals, err := st.ListPendingProposalsForDocuments(ctx, documentIDs)
	if err != nil {
		return err
	}
	for i, ids := range perTask {
		own := map[string]bool{}
		for _, id := range ids {
			own[id] = true
		}
		var mine []core.PendingProposal
		for _, proposal := range proposals {
			if own[proposal.ID] {
				mine = append(mine, proposal)
			}
		}
		inputs[i].PendingProposals = pendingProposalRefs(mine)
	}
	return nil
}

// inputCitedIDs lists every document and decision that the input's plan risk
// order or its checkpoint order cites.
func inputCitedIDs(input nextaction.Input) []string {
	return nextaction.CitedDocumentIDs(slices.Concat(nextaction.PlanRiskCheckpointCitations(input), input.Markers.Citations))
}

// readCitedDecisions fills CitedDecisions for the batch's tasks that cite a
// decision, from one ListCitedDecisions call or the caller's shared read, and
// issues none when no task cites one. Each input holds the whole batch's
// decisions: the projection reads only those its citations reach. Any read
// error fails the projection (component-next-action rule 1; DEC-199).
func readCitedDecisions(ctx context.Context, st Store, inputs []nextaction.Input, opts NextActionOptions) error {
	var citing []int
	var decisionIDs []string
	for i := range inputs {
		_, ids := nextaction.SplitCitedIDs(inputCitedIDs(inputs[i]))
		if len(ids) > 0 {
			citing = append(citing, i)
			decisionIDs = append(decisionIDs, ids...)
		}
	}
	if len(citing) == 0 {
		return nil
	}
	decisions := opts.CitedDecisions
	if !opts.CitedDecisionsLoaded {
		sort.Strings(decisionIDs)
		var err error
		if decisions, err = st.ListCitedDecisions(ctx, slices.Compact(decisionIDs)); err != nil {
			return err
		}
	}
	for _, i := range citing {
		inputs[i].CitedDecisions = decisions
	}
	return nil
}

// readAssemblerHistory batches the history the assembler folds: the bounded
// NextActionHistory of parked, approved, and awaiting tasks, and the latest
// plan version of awaiting tasks. Other tasks read neither, as before
// batching (component-work-orders, Next action).
func readAssemblerHistory(ctx context.Context, st Store, tasks []core.Task) (map[string]NextActionHistory, map[string]int, error) {
	var eventIDs, specIDs []string
	for _, task := range tasks {
		if task.State == core.TaskParked || task.State == core.TaskApproved || task.State == core.TaskAwaiting {
			eventIDs = append(eventIDs, task.ID)
		}
		if task.State == core.TaskAwaiting {
			specIDs = append(specIDs, task.ID)
		}
	}
	histories := map[string]NextActionHistory{}
	specs := map[string]int{}
	var err error
	if len(eventIDs) > 0 {
		if histories, err = st.ListNextActionHistory(ctx, eventIDs); err != nil {
			return nil, nil, err
		}
	}
	if len(specIDs) > 0 {
		if specs, err = st.ListLatestSpecVersionNumbers(ctx, specIDs); err != nil {
			return nil, nil, err
		}
	}
	return histories, specs, nil
}

// readAssemblerCheckStatus folds the check status of approved tasks with the
// merge gate off, the only tasks the check_hold row and the merging details
// read. A wait names what it waits on only while its deadline stands, so a read
// that found nothing pending stops naming it.
func readAssemblerCheckStatus(ctx context.Context, st Store, tasks []core.Task) (map[string]nextaction.CheckStatus, error) {
	var candidates []core.Task
	for _, task := range tasks {
		if task.State == core.TaskApproved && !task.MergeApproval {
			candidates = append(candidates, task)
		}
	}
	statuses, err := ReadCheckStatuses(ctx, st, candidates)
	if err != nil {
		return nil, err
	}
	for _, task := range candidates {
		status, ok := statuses[task.ID]
		if !ok || (task.CheckStatusDeadline != nil && task.CheckStatusDeadlineHead == CheckStatusHead(task)) {
			continue
		}
		status.Waiting, status.ReadFailure, status.RetriesExhausted = nil, "", false
		statuses[task.ID] = status
	}
	return statuses, nil
}

// readAssemblerRiskApprovals evaluates the human approvals of each enforcing
// task that is approved or at the merge gate: the required number, which
// includes the one approval an untrusted author calls for, and the approvals
// recorded at the reviewed head. Only a required number of one or more is
// kept. A task whose frozen mode is not enforce costs no read
// (req-risk-based-review AC-1.1, REQ-8, REQ-9, AC-11.1; DEC-124(2)). The
// trust list is opts.TrustedAuthors' live answer; without it the empty list
// applies, which trusts every person who holds operate_gates (AC-9.1).
func readAssemblerRiskApprovals(ctx context.Context, st Store, tasks []core.Task, orders []core.WorkOrder, opts NextActionOptions) (map[string]nextaction.RiskApprovals, error) {
	out := map[string]nextaction.RiskApprovals{}
	var candidates []core.Task
	trusted := map[string][]string{}
	for _, task := range tasks {
		atGate := task.State == core.TaskAwaiting && task.GateKind == core.GateKindMergeApproval
		if !task.SetupContract.Risk.Enforcing() || (task.State != core.TaskApproved && !atGate) {
			continue
		}
		candidates = append(candidates, task)
		if opts.TrustedAuthors != nil {
			scoped := ctx
			if task.Workspace != "" {
				scoped = WithWorkspace(ctx, task.Workspace)
			}
			var err error
			trusted[task.ID], err = opts.TrustedAuthors(scoped, task)
			if err != nil {
				return nil, err
			}
		}
	}
	evaluations, err := evaluateTaskApprovalsBatch(ctx, st, candidates, orders, true, trusted, opts.CallerUserID)
	if err != nil {
		return nil, err
	}
	for _, task := range candidates {
		evaluation := evaluations[task.ID]
		if evaluation.Base.Required < 1 {
			continue
		}
		var caller *riskpolicy.ApprovalStatus
		if opts.CallerUserID != "" {
			caller = &evaluation.Status
		}
		out[task.ID] = nextaction.RiskApprovalsFrom(evaluation.Base, caller)
	}
	return out, nil
}

// readAssemblerPlanRiskOrders reads the risk order of the plan version that
// waits at each enforcing task's plan approval gate. It reads only such tasks,
// and it reads the task's stored risk orders fresh on every call, so a
// completion or a cancellation ends the wait at the next read. It filters no
// order state: the projection's row 3a states the order in every open state,
// queued, claimed, timed out, released at a checkpoint, or suppressed. The
// caller replaces the order with the task's order read, which carries the
// recovery refusal and recovery schedule the row reads. The match is exact:
// the order's subject is a plan version, and that version is the task's
// latest one, which the gate holds. An earlier version's order and a head's
// order never match. A read error fails the statement (req-risk-based-review
// AC-11.3; component-next-action, The statement, row 3a; component-next-action
// invariant 1).
func readAssemblerPlanRiskOrders(ctx context.Context, st Store, tasks []core.Task, specs map[string]int) (map[string]nextaction.PlanRiskOrderRef, error) {
	out := map[string]nextaction.PlanRiskOrderRef{}
	byWorkspace := map[string][]string{}
	for _, task := range tasks {
		if task.State != core.TaskAwaiting || task.GateKind != core.GateKindPlanApproval || !task.SetupContract.Risk.Enforcing() || specs[task.ID] <= 0 {
			continue
		}
		workspaceID := task.Workspace
		if workspaceID == "" {
			workspaceID, _ = WorkspaceFromContext(ctx)
		}
		byWorkspace[workspaceID] = append(byWorkspace[workspaceID], task.ID)
	}
	for workspaceID, ids := range byWorkspace {
		ordersByTask, err := st.ListRiskOrdersForTasks(WithWorkspace(ctx, workspaceID), workspaceID, ids)
		if err != nil {
			return nil, err
		}
		for _, taskID := range ids {
			for _, order := range ordersByTask[taskID] {
				if order.Order.TaskID == taskID && order.Subject.Kind() == riskpolicy.RiskSubjectPlan && order.Subject.PlanVersion == specs[taskID] {
					out[taskID] = nextaction.PlanRiskOrderRef{PlanVersion: specs[taskID], Order: order.Order}
				}
			}
		}
	}
	return out, nil
}

// withDependencyBlockers returns an implement or verify order carrying the
// task's unmerged dependencies, which also make it unclaimable. Other stages
// return unchanged.
func withDependencyBlockers(order core.WorkOrder, blockers DependencyBlockers) core.WorkOrder {
	if order.Stage != core.StageImplement && order.Stage != core.StageVerify {
		return order
	}
	order.BlockingTaskIDs = append([]string(nil), blockers.BlockingTaskIDs...)
	order.UnsatisfiableTaskIDs = append([]string(nil), blockers.UnsatisfiableTaskIDs...)
	if len(order.BlockingTaskIDs) > 0 {
		order.Claimable = false
	}
	return order
}

// assembleInput builds one task's projection input from batched reads.
// history is the task's bounded NextActionHistory, and specs the latest plan
// version of awaiting tasks.
func assembleInput(ctx context.Context, task core.Task, orders []core.WorkOrder, marker ActivityMarker, proposals []core.PendingProposal, history NextActionHistory, specs map[string]int, opts NextActionOptions) nextaction.Input {
	specVersion, found := 0, false
	if task.State == core.TaskAwaiting {
		specVersion, found = specs[task.ID]
	}
	for i := range orders {
		pendingRevision := task.State == core.TaskAwaiting && task.GateKind == core.GateKindPlanRevision
		ApplyRecoveryRefusal(&orders[i], task, orders, pendingRevision)
	}
	conflict := MergeConflictFromHistory(history.MergeConflict, orders)
	// The order-dependent markers read the same order view that every
	// next-action selector reads, so a record-mode risk order never hides
	// the checkpoint of the order the agent question selects. Input.Orders
	// keeps every order for the inputs that read orders by ID
	// (component-next-action, The statement).
	selectable := nextaction.SelectableOrders(task, orders)
	frozenPolicy := history.FrozenReviewPolicy
	if frozenPolicy == nil && task.State == core.TaskAwaiting && (task.GateKind == core.GateKindReviewBounceLimit || task.GateKind == core.GateKindFindingDispute) {
		frozenPolicy = FrozenReviewPolicySummaryFor(task.SetupContract)
	}
	input := nextaction.Input{
		Task: task, Orders: orders, Markers: markersFromHistory(marker, history.ParkCommand, selectable), Assignee: task.Assignee,
		PendingProposals: pendingProposalRefs(proposals),
		MergeConflict:    conflict, Recovery: AutomaticRecoveryFor(orders),
		Now: opts.Now, Capabilities: opts.Capabilities, LiveClaimants: opts.LiveClaimants,
		PullRequest: history.PullRequest, BounceCount: history.BounceCount,
		BounceFeedback: history.BounceFeedback, FrozenReviewPolicy: frozenPolicy,
		FindingDispute: history.FindingDispute, GateSource: history.GateSource,
	}
	if task.State == core.TaskAwaiting && task.GateKind == core.GateKindMergeApproval && opts.MergeReadiness != nil {
		input.MergeReadiness = opts.MergeReadiness(ctx, task)
	}
	if found {
		input.LatestSpec = &nextaction.SpecRef{Version: specVersion}
		input.GateSpecVersion = specVersion
	}
	return input
}

// AutomaticRecoveryFor projects the durable AR-3 ledger on each order: a
// scheduled next_automatic_recovery_at is the retry time of the order's next
// window-local attempt, and the exhaustion suppression reason marks the order
// the operator must recover. An order that stopped at an identical failure has
// an entry for its recovery count alone. Every other order is absent. Count is
// the ledger's own number, apart from the number of the scheduled attempt
// (req-bounded-automatic-recovery REQ-5).
//
// A stored stale order is read as the queued order the clock returns it to,
// so an age-only schedule or exhaustion it still holds projects nothing,
// whether or not the caller projected the order first (component-work-orders
// invariant 5).
func AutomaticRecoveryFor(orders []core.WorkOrder) map[string]nextaction.AutomaticRecovery {
	out := map[string]nextaction.AutomaticRecovery{}
	now := time.Now().UTC()
	for _, order := range orders {
		order = core.NormalizeLegacyStaleWorkOrder(order, now)
		exhausted := order.RetrySuppressed && order.RetrySuppressionReason == core.AutomaticRecoveryExhaustedReason
		identical := order.RetrySuppressed && order.RetrySuppressionReason == core.IdenticalFailureSuppressionReason
		if order.NextAutomaticRecoveryAt.IsZero() && !exhausted && !identical {
			continue
		}
		rec := nextaction.AutomaticRecovery{Exhausted: exhausted, Count: order.AutomaticRecoveryCount}
		if !order.NextAutomaticRecoveryAt.IsZero() {
			next := order.NextAutomaticRecoveryAt
			rec.NextAt = &next
			rec.Attempt = order.AutomaticRecoveryCount + 1
		}
		out[order.ID] = rec
	}
	return out
}

func markersFrom(marker ActivityMarker, events []core.Event, orders []core.WorkOrder) nextaction.Markers {
	return markersFromHistory(marker, parkCommand(events), orders)
}

func markersFromHistory(marker ActivityMarker, parkCommand string, orders []core.WorkOrder) nextaction.Markers {
	out := nextaction.Markers{ParkCommand: parkCommand}
	if marker.ForgeFailure != nil {
		out.ForgeFailure = true
		if stopped := marker.ForgeFailure.VerificationDelivery; stopped != nil {
			out.StoppedVerificationDelivery = &nextaction.StoppedVerificationDelivery{ErrorClass: marker.ForgeFailure.Category, ErrorMessage: marker.ForgeFailure.Detail, AutomaticRounds: stopped.AutomaticRounds}
		}
	}
	if marker.ReviewRecovery != nil {
		out.ReviewRecovery = true
	}
	if marker.InterruptedReviewRecovery != nil {
		out.InterruptedReview = true
	}
	// The disposition marker reads only a verify order that is still queued
	// and released at its verification checkpoint. Recovery keeps the
	// checkpoint on the order for history, so a verify order that was
	// recovered, claimed again, submitted, or retired no longer asks for a
	// disposition, and a later review order is never shadowed by row 10
	// (feature-operator-next-action NA-3 row 10; task 261030-54fbd3).
	for _, order := range orders {
		if nextaction.AtVerificationCheckpoint(order) {
			out.VerificationDisposition = true
		}
	}
	// The agent question reads the checkpoint of the order it selects, the
	// latest queued order, never an older order's, and only while that order
	// is still released at the checkpoint with no answer. An operator recovery
	// keeps the checkpoint for history, marks it answered, and clears the
	// released outcome, and a later release for a plan revision keeps it too
	// (component-work-orders, Next action; feature-operator-next-action NA-3
	// row 9).
	for i := len(orders) - 1; i >= 0; i-- {
		if orders[i].State != core.WorkOrderQueued {
			continue
		}
		if checkpoint := orders[i].Checkpoint; checkpoint.Open() && checkpoint.DecisionRequest != "" && orders[i].LastAttemptOutcome == core.WorkOrderOutcomeReleased {
			out.CheckpointDecision = true
			out.Checkpoint = checkpoint.DecisionRequest
			out.CheckpointClass = checkpoint.Class
			out.Citations = append([]core.WorkOrderAuthorityConflictCitation(nil), checkpoint.Citations...)
		}
		break
	}
	return out
}

func parkCommand(events []core.Event) string {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind != "task.state_changed" {
			continue
		}
		var payload struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(events[i].Payload, &payload) == nil && payload.Command != "" {
			return payload.Command
		}
	}
	return ""
}

// pendingProposalRefs is the workspace's pending set for agent-question
// presentation; the projection keeps only cited requirement and System Design
// versions.
func pendingProposalRefs(proposals []core.PendingProposal) []nextaction.ProposalRef {
	out := make([]nextaction.ProposalRef, 0, len(proposals))
	for _, item := range proposals {
		if item.Tier == "task_context" {
			continue
		}
		out = append(out, nextaction.ProposalRef{Tier: item.Tier, ID: item.ID, Version: item.Version})
	}
	return out
}

func revisionRationale(events []core.Event) string {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind != "work_order.plan_revision_requested" {
			continue
		}
		var request struct {
			Rationale string `json:"rationale"`
		}
		if json.Unmarshal(events[i].Payload, &request) == nil {
			return request.Rationale
		}
	}
	return ""
}

// recordedPullRequest is the number of the latest recorded
// pull_request.opened event, or zero when none records one. The catalogue
// names the pull request only from this record, never from an issue number
// (feature-operator-next-action NA-4).
func recordedPullRequest(events []core.Event) int {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind != "pull_request.opened" {
			continue
		}
		var payload struct {
			Number int `json:"number"`
		}
		if json.Unmarshal(events[i].Payload, &payload) == nil && payload.Number > 0 {
			return payload.Number
		}
	}
	return 0
}

// recordedBounceCount is the bounce count recorded by the latest
// pipeline.bounce_limit event, the window that produced the bounce gate, or
// zero when none is recorded.
func recordedBounceCount(events []core.Event) int {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind != "pipeline.bounce_limit" {
			continue
		}
		var payload struct {
			Window int `json:"window"`
		}
		if json.Unmarshal(events[i].Payload, &payload) == nil && payload.Window > 0 {
			return payload.Window
		}
		return 0
	}
	return 0
}

func recordedBounceFeedback(events []core.Event) string {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind != "pipeline.bounce_limit" {
			continue
		}
		var payload map[string]any
		if json.Unmarshal(events[i].Payload, &payload) != nil {
			return ""
		}
		feedback, _ := payload["feedback"].(string)
		return feedback
	}
	return ""
}

func recordedBounceReviewPolicy(events []core.Event) *nextaction.FrozenReviewPolicySummary {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind != "pipeline.bounce_limit" {
			continue
		}
		var payload struct {
			ReviewPolicy *nextaction.FrozenReviewPolicySummary `json:"review_policy"`
		}
		if json.Unmarshal(events[i].Payload, &payload) != nil {
			return nil
		}
		return payload.ReviewPolicy
	}
	return nil
}

func recordedFindingDispute(events []core.Event) *nextaction.FindingDisputeDetails {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind != FindingDisputeEscalatedEventKind {
			continue
		}
		var payload struct {
			HeadSHA     string `json:"head_sha"`
			Rationale   string `json:"rationale"`
			ReviewRound int    `json:"review_round"`
		}
		if json.Unmarshal(events[i].Payload, &payload) != nil {
			return nil
		}
		if payload.ReviewRound < 0 {
			payload.ReviewRound = 0
		}
		payload.Rationale = SummarizeBounceFeedback(payload.Rationale)
		if payload.HeadSHA == "" && payload.Rationale == "" && payload.ReviewRound == 0 {
			return nil
		}
		return &nextaction.FindingDisputeDetails{
			HeadSHA:     payload.HeadSHA,
			Rationale:   payload.Rationale,
			ReviewRound: payload.ReviewRound,
		}
	}
	return nil
}

// ErrApproveWithoutReview refuses an approve at a gate no review reached. The
// review route answers 409 with core.ApproveWithoutReviewCode and records no
// intervention (component-next-action invariant 7).
var ErrApproveWithoutReview = errors.New(core.ApproveWithoutReviewRefusal)

// ErrAgentApprovalNeeded refuses an approve at the review bounce limit while an
// enforcing task's head lacks agent approvals. The review route answers 409
// with core.AgentApprovalNeededCode and records no intervention.
var ErrAgentApprovalNeeded = errors.New(core.AgentApprovalNeededRefusal)

// ApproveRefusal applies core.NextActionApproveRefusal to an awaiting task
// with the gate source and the agent review count that the next action reads,
// so the review route refuses exactly the approve the next action withholds.
// It returns ErrApproveWithoutReview or ErrAgentApprovalNeeded when the
// predicate refuses, and the read's error when an input cannot be read. It
// writes nothing.
func ApproveRefusal(ctx context.Context, st ApproveRefusalStore, task core.Task) error {
	if task.State != core.TaskAwaiting {
		return nil
	}
	source, reviews := "", core.AgentReviewCount{}
	if task.GateKind == core.GateKindReviewBounceLimit {
		histories, err := st.ListNextActionHistory(ctx, []string{task.ID})
		if err != nil {
			return err
		}
		counts, err := readAgentReviewCounts(ctx, st, []core.Task{task}, histories)
		if err != nil {
			return err
		}
		source, reviews = histories[task.ID].GateSource, counts[task.ID]
	}
	switch _, code := core.NextActionApproveRefusal(task, source, reviews); code {
	case "":
		return nil
	case core.AgentApprovalNeededCode:
		return ErrAgentApprovalNeeded
	default:
		return ErrApproveWithoutReview
	}
}

// recordedGateSource is the string source of the latest event among
// GateSourceEventKinds, or empty when that event records none. A job.fail or
// stage.bounce_limit gate is entered right after one of them, so the value
// names what produced the current review_bounce_limit or job_failure gate
// (component-triage invariant 26; component-next-action invariant 4).
func recordedGateSource(events []core.Event) string {
	for i := len(events) - 1; i >= 0; i-- {
		if !slices.Contains(GateSourceEventKinds, events[i].Kind) {
			continue
		}
		var payload map[string]any
		if json.Unmarshal(events[i].Payload, &payload) != nil {
			return ""
		}
		source, _ := payload["source"].(string)
		return source
	}
	return ""
}

// readDispositionInputs reads the verification records of the verify order
// row 10 selected for each disposed task and binds its sealed checkpoint,
// with one ReadVerificationReviews call on a store that batches it. A store
// that cannot read verification records yields a refusal, never a fabricated
// binding; a read failure stays an error.
func readDispositionInputs(ctx context.Context, st Store, tasks []core.Task, inputs []nextaction.Input, projected map[string]nextaction.NextAction, disposed []int) (map[int]nextaction.DispositionInput, error) {
	out := make(map[int]nextaction.DispositionInput, len(disposed))
	selected := map[int]core.WorkOrder{}
	var refs []VerificationReviewRef
	for _, i := range disposed {
		orderID := projected[tasks[i].ID].CurrentOrder.ID
		var order core.WorkOrder
		for _, candidate := range inputs[i].Orders {
			if candidate.ID == orderID {
				order = candidate
			}
		}
		if order.Checkpoint == nil || order.Checkpoint.Verification == nil {
			out[i] = nextaction.DispositionInput{Refusal: fmt.Sprintf("verify order %s has no sealed verification checkpoint to dispose", orderID)}
			continue
		}
		selected[i] = order
		refs = append(refs, VerificationReviewRef{TaskID: tasks[i].ID, OrderID: order.ID})
	}
	if len(refs) == 0 {
		return out, nil
	}
	states := map[string]VerificationReviewState{}
	if batch, ok := st.(VerificationReviewBatchReader); ok {
		var err error
		if states, err = batch.ReadVerificationReviews(ctx, refs); err != nil {
			return nil, err
		}
	} else if reader, ok := st.(VerificationReviewReader); ok {
		for _, ref := range refs {
			state, err := reader.ReadVerificationReview(ctx, ref.TaskID, ref.OrderID)
			if err != nil {
				return nil, err
			}
			states[ref.OrderID] = state
		}
	} else {
		for i := range selected {
			out[i] = nextaction.DispositionInput{Refusal: "verification records are not readable from this store"}
		}
		return out, nil
	}
	for _, i := range disposed {
		order, ok := selected[i]
		if !ok {
			continue
		}
		// The binding checks the order's served-requirement and governance
		// pins, which list projections may omit, so it reads the full stored
		// order returned with the verification records.
		state := states[order.ID]
		if state.Order.ID != order.ID {
			out[i] = nextaction.DispositionInput{Refusal: fmt.Sprintf("verify order %s is not readable with its verification records", order.ID)}
			continue
		}
		out[i] = verificationDispositionBinding(tasks[i], state.Order, state.Rows)
	}
	return out, nil
}

// ApplyRecoveryRefusal is the one refusal fold shared by claim projection and next action.
func ApplyRecoveryRefusal(order *core.WorkOrder, task core.Task, taskOrders []core.WorkOrder, pendingPlanRevision bool) {
	if order.State != core.WorkOrderQueued && order.State != core.WorkOrderStale && order.State != core.WorkOrderTimedOut {
		return
	}
	if pendingPlanRevision {
		order.RecoveryRefusal = core.PlanRevisionPendingMessage
	} else if err := WorkOrderRecoveryRefusal(task, *order, taskOrders); err != nil {
		order.RecoveryRefusal = err.Error()
	}
	if order.RecoveryRefusal != "" && order.State == core.WorkOrderQueued {
		order.Claimable = false
	}
}

// MergeConflictState is the episode fold shared by dispatch and next action.
type MergeConflictState struct {
	Open            bool
	Failures        int
	NextRetryAt     time.Time
	Exhausted       bool
	RecoveryBlocked bool
}

// MergeConflictDispatchState folds one conflict episode.
func MergeConflictDispatchState(events []core.Event, approvedHead, newHead string, orders []core.WorkOrder) MergeConflictState {
	var state MergeConflictState
	type episode struct {
		ApprovedHead string `json:"approved_head"`
		NewHead      string `json:"new_head"`
	}
	same := func(payload json.RawMessage) bool {
		var candidate episode
		return json.Unmarshal(payload, &candidate) == nil && candidate.ApprovedHead == approvedHead && candidate.NewHead == newHead
	}
	inside := false
	dispatched := map[string]bool{}
	for _, event := range events {
		switch event.Kind {
		case "merge.conflict_cleared":
			inside, state = false, MergeConflictState{}
		case "merge.blocked":
			inside = same(event.Payload)
			state = MergeConflictState{Open: inside}
		case "merge.conflict_fix_dispatched":
			if inside && same(event.Payload) {
				var payload struct {
					WorkOrderID string `json:"work_order_id"`
				}
				if json.Unmarshal(event.Payload, &payload) == nil && payload.WorkOrderID != "" {
					dispatched[payload.WorkOrderID] = true
				}
				state.NextRetryAt = time.Time{}
			}
		case "merge.conflict_dispatch_failed":
			if inside && same(event.Payload) {
				var payload struct {
					NextRetryAt time.Time `json:"next_retry_at"`
				}
				if json.Unmarshal(event.Payload, &payload) == nil {
					state.Failures++
					state.NextRetryAt = payload.NextRetryAt
				}
			}
		case "merge.conflict_dispatch_exhausted":
			if inside && same(event.Payload) {
				state.Exhausted = true
			}
		case "merge.conflict_recovery_blocked":
			if inside && same(event.Payload) {
				state.RecoveryBlocked = true
			}
		}
	}
	for _, order := range orders {
		if dispatched[order.ID] && terminalConflictFix(order) {
			state.Failures++
		}
	}
	return state
}

func terminalConflictFix(order core.WorkOrder) bool {
	switch order.State {
	// A stored stale order is a waiting order the clock returns to the queue,
	// so it ends no attempt (component-work-orders invariant 5).
	case core.WorkOrderCancelled, core.WorkOrderTimedOut:
		return true
	case core.WorkOrderQueued, core.WorkOrderCompleted:
		return order.RetrySuppressed || order.LastAttemptOutcome != "" || order.LastFailureMessage != ""
	default:
		return false
	}
}

// MergeConflictFromHistory applies the merge-conflict fold to the fixed-size
// summary: an unopened summary is no conflict; a cleared episode keeps no
// failures, retry time, or exhaustion of its own; otherwise the accepted
// failure count and the last effective retry time, decoded with the same
// decoder, carry over; and each terminal conflict-fix order the episode
// dispatched adds a failure. It equals MergeConflictDispatchState over the
// task's full history (component-work-orders, Next action).
func MergeConflictFromHistory(history MergeConflictHistory, orders []core.WorkOrder) nextaction.MergeConflict {
	if !history.Open {
		return nextaction.MergeConflict{}
	}
	var state MergeConflictState
	if !history.Cleared {
		state.Failures, state.Exhausted = history.Failures, history.Exhausted
		if history.NextRetryAt != nil {
			var failed struct {
				NextRetryAt time.Time `json:"next_retry_at"`
			}
			if json.Unmarshal(append(append(json.RawMessage(`{"next_retry_at":`), history.NextRetryAt...), '}'), &failed) == nil {
				state.NextRetryAt = failed.NextRetryAt
			}
		}
	}
	for _, order := range orders {
		if slices.Contains(history.DispatchedOrderIDs, order.ID) && terminalConflictFix(order) {
			state.Failures++
		}
	}
	return nextaction.MergeConflict{Open: true, Exhausted: state.Exhausted || state.Failures >= 3, NextRetryAt: state.NextRetryAt}
}

// FilterFactoryActs keeps system recovery events inside the window, newest first.
func FilterFactoryActs(events []core.Event, since time.Time, limit int) []nextaction.Act {
	if limit <= 0 {
		limit = 50
	}
	var acts []nextaction.Act
	for i := len(events) - 1; i >= 0; i-- {
		event := events[i]
		if _, recovery := recoveryActKinds[event.Kind]; !recovery || event.ActorRole != core.ActorSystem || event.At.Before(since) {
			continue
		}
		acts = append(acts, RecoveryActFromEvent(event.ID, event.TaskID, event.Kind, event.At))
		if len(acts) == limit {
			break
		}
	}
	return acts
}

// TaskNeedsAttention is the operator-actor predicate. Caller attention, the
// needs_attention field, and GET /v1/attention/tasks read it
// (component-next-action, One attention definition).
func TaskNeedsAttention(action nextaction.NextAction) bool {
	return action.Actor == nextaction.ActorOperator
}

// TaskIsInboxDecision selects a task for the inbox's decisions band: the
// operator acts and the act needs judgment. The band and the workspace
// attention count both read it, so an actor=operator, judgment=false task
// stays in the automatic band and out of the count
// (req-operator-next-action AC-2.5, AC-2.7; component-next-action, Band
// membership).
func TaskIsInboxDecision(action nextaction.NextAction) bool {
	return action.Actor == nextaction.ActorOperator && action.Judgment
}

// CountOperatorAttention is the task part of the workspace attention count:
// the open tasks, blueprint anchors excluded, that the inbox lists among its
// decisions. It reads the workspace's open tasks once, without their bodies
// because neither the count nor the projection reads Task.Body, and projects
// them with those tasks preloaded for the dependency view and CompactOnly set,
// because TaskIsInboxDecision reads only compact fields
// (req-operator-next-action AC-2.7; component-next-action).
func CountOperatorAttention(ctx context.Context, st Store) (int, error) {
	tasks, err := st.ListTasksFilteredWithoutBody(ctx, TaskFilter{States: openTaskStates})
	if err != nil {
		return 0, err
	}
	workspace, _ := WorkspaceFromContext(ctx)
	open := make([]core.Task, 0, len(tasks))
	candidates := make([]core.Task, 0, len(tasks))
	for _, task := range tasks {
		if (workspace != "" && task.Workspace != workspace) || core.TaskTerminal(task.State) {
			continue
		}
		open = append(open, task)
		if !core.BlueprintAnchor(task) {
			candidates = append(candidates, task)
		}
	}
	projected, err := ReadNextActions(ctx, st, candidates, NextActionOptions{OpenTasksLoaded: true, OpenTasks: open, CompactOnly: true})
	if err != nil {
		return 0, err
	}
	total := 0
	for _, task := range candidates {
		if TaskIsInboxDecision(projected[task.ID]) {
			total++
		}
	}
	return total, nil
}

// PageOperatorAttention keeps candidate order, then keeps only operator-actor tasks.
func PageOperatorAttention(ctx context.Context, st Store, candidates []core.Task, offset, limit int) (TaskPage, error) {
	projected, err := ReadNextActions(ctx, st, candidates, NextActionOptions{})
	if err != nil {
		return TaskPage{}, err
	}
	attention := make([]core.Task, 0, len(candidates))
	for _, task := range candidates {
		if TaskNeedsAttention(projected[task.ID]) {
			attention = append(attention, task)
		}
	}
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = len(attention)
	}
	start := min(offset, len(attention))
	end := min(start+limit, len(attention))
	return TaskPage{Tasks: append([]core.Task(nil), attention[start:end]...), Total: len(attention)}, nil
}
