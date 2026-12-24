package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
)

// TaskApprovalStore records and reads the human approvals and author waivers
// of an enforcing task's head (req-risk-based-review AC-8.3 to AC-8.8;
// component-risk-review invariants 9, 10, and 21).
// Every backend writes under the task's operation lock and keeps one row per
// workspace, task, head, review round, kind, and person, so a replayed or
// concurrent request by the same person records one row and one event.
// Records are append-only: a new head reaches the merge gate through a new
// review round, so an approval of an earlier round never counts again, and its
// row stays as audit history.
type TaskApprovalStore interface {
	// RecordTaskApproval records one approval or waiver. The task's frozen
	// risk mode must be enforce, and the task must wait at the merge gate or
	// be approved with the record's head as its reviewed head; otherwise it
	// is refused with nothing recorded. A record whose key already exists
	// returns the recorded row and false and writes nothing.
	RecordTaskApproval(ctx context.Context, approval core.TaskApproval) (core.TaskApproval, bool, error)
	// ListTaskApprovals returns every recorded approval and waiver of a task
	// in recorded order.
	ListTaskApprovals(ctx context.Context, taskID string) ([]core.TaskApproval, error)
	ListTaskApprovalsForTasks(ctx context.Context, taskIDs []string) (map[string][]core.TaskApproval, error)
}

// PrepareTaskApproval validates a record against the task under the task
// lock and stamps its time. It refuses a task that does not enforce, one that
// is not at the merge gate or approved, and a head that is not the task's
// reviewed head (req-risk-based-review AC-8.6; req-review-gates-evidence
// REQ-4).
func PrepareTaskApproval(task core.Task, approval core.TaskApproval, now time.Time) (core.TaskApproval, error) {
	approval.TaskID = task.ID
	if err := approval.Validate(); err != nil {
		return core.TaskApproval{}, Refuse(err)
	}
	if !task.SetupContract.Risk.Enforcing() {
		return core.TaskApproval{}, Refusef("the task's frozen risk policy does not enforce approvals")
	}
	atGate := task.State == core.TaskAwaiting && task.GateKind == core.GateKindMergeApproval
	if !atGate && task.State != core.TaskApproved {
		return core.TaskApproval{}, Refusef("the task is not waiting at the merge gate")
	}
	head := strings.TrimSpace(task.ReviewedHeadSHA)
	if head == "" || head != approval.HeadSHA {
		return core.TaskApproval{}, Refuse(&ApprovalHeadError{Head: approval.HeadSHA, Current: head})
	}
	approval.CreatedAt = now.UTC()
	return approval, nil
}

// PrepareFinalTaskApproval validates the approval a merge-completing command
// records in its own transaction: the person's approval whose confirmed merge
// completes an enforcing task's count (req-risk-based-review AC-8.7;
// req-review-gates-evidence AC-1.3). task is read under the task lock before
// the transition, with the merged head already bound. A refusal fails the
// whole command, so no merge completes without the approval it carries.
func PrepareFinalTaskApproval(task core.Task, command core.TaskCommand, approval core.TaskApproval, now time.Time) (core.TaskApproval, error) {
	switch command {
	case core.TaskInterventionMerge, core.TaskMergeConfirm, core.TaskMergeRecover:
	default:
		return core.TaskApproval{}, Refusef("command %s does not complete a merge and records no final approval", command)
	}
	approval.TaskID = task.ID
	if approval.Kind != core.TaskApprovalPerson {
		return core.TaskApproval{}, Refusef("a final approval must be a person's approval")
	}
	if err := approval.Validate(); err != nil {
		return core.TaskApproval{}, Refuse(err)
	}
	if !task.SetupContract.Risk.Enforcing() {
		return core.TaskApproval{}, Refusef("the task's frozen risk policy does not enforce approvals")
	}
	approved := strings.TrimSpace(task.ApprovedHeadSHA)
	if approved == "" {
		approved = strings.TrimSpace(task.ReviewedHeadSHA)
	}
	if approved == "" || approval.HeadSHA != approved {
		return core.TaskApproval{}, Refuse(&ApprovalHeadError{Head: approval.HeadSHA, Current: approved})
	}
	approval.CreatedAt = now.UTC()
	return approval, nil
}

// ApprovalHeadError refuses an approval of a head that is not the task's
// reviewed head.
type ApprovalHeadError struct{ Head, Current string }

func (e *ApprovalHeadError) Error() string {
	if e.Current == "" {
		return "the task has no reviewed head to approve"
	}
	return fmt.Sprintf("head %s is not the task's reviewed head %s; approve the current head", e.Head, e.Current)
}

// TaskApprovalKeyOf is the uniqueness key of one record.
func TaskApprovalKeyOf(a core.TaskApproval) string {
	return strings.Join([]string{a.TaskID, a.HeadSHA, fmt.Sprint(a.ReviewRound), string(a.Kind), a.UserID}, "\x00")
}

// TaskApprovalRecordedEvent is the audited activity event of one record. The
// event actor is the request's authenticated person.
func TaskApprovalRecordedEvent(a core.TaskApproval) core.Event {
	kind := core.TaskApprovalEvent
	if a.Kind == core.TaskApprovalAuthorWaiver {
		kind = core.TaskAuthorWaiverEvent
	}
	return core.Event{TaskID: a.TaskID, Kind: kind, Payload: core.JSONPayload(core.TaskApprovalPayload(a))}
}

func (m *memory) RecordTaskApproval(ctx context.Context, approval core.TaskApproval) (core.TaskApproval, bool, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.TaskApproval{}, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	task, key, err := m.riskTaskLocked(ctx, approval.TaskID)
	if err != nil {
		return core.TaskApproval{}, false, err
	}
	prepared, err := PrepareTaskApproval(task, approval, time.Now())
	if err != nil {
		return core.TaskApproval{}, false, err
	}
	recorded, created := m.insertTaskApprovalLocked(ctx, key, prepared)
	return recorded, created, nil
}

// insertTaskApprovalLocked inserts one approval and its event unless its key
// is recorded, and returns the recorded row and whether it was new.
func (m *memory) insertTaskApprovalLocked(ctx context.Context, key memoryScopedKey, prepared core.TaskApproval) (core.TaskApproval, bool) {
	for _, recorded := range m.taskApprovals[key] {
		if TaskApprovalKeyOf(recorded) == TaskApprovalKeyOf(prepared) {
			return recorded, false
		}
	}
	if m.taskApprovals == nil {
		m.taskApprovals = map[memoryScopedKey][]core.TaskApproval{}
	}
	m.taskApprovals[key] = append(m.taskApprovals[key], prepared)
	m.appendEventLocked(ctx, TaskApprovalRecordedEvent(prepared))
	return prepared, true
}

func (m *memory) ListTaskApprovals(ctx context.Context, taskID string) ([]core.TaskApproval, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, key, err := m.riskTaskLocked(ctx, taskID)
	if err != nil {
		return nil, err
	}
	return slices.Clone(m.taskApprovals[key]), nil
}

func (m *memory) ListTaskApprovalsForTasks(ctx context.Context, taskIDs []string) (map[string][]core.TaskApproval, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace, _ := WorkspaceFromContext(ctx)
	out := make(map[string][]core.TaskApproval, len(taskIDs))
	for _, taskID := range taskIDs {
		key := memoryScopedKey{workspace: workspace, id: taskID}
		out[taskID] = slices.Clone(m.taskApprovals[key])
	}
	return out, nil
}

// TaskAuthors reads a task's authors: the people whose sessions claimed its
// implementation orders, from every recorded claim and every current order,
// so earlier bounces and conflict fixes count (req-risk-based-review AC-8.4).
// A claim by an identity that resolves to no person sets unknown, and an
// unknown author is never trusted. Authors are deduplicated by user ID, never
// by session.
func TaskAuthors(events []core.Event, orders []core.WorkOrder) (authors []string, unknown bool) {
	seen := map[string]bool{}
	add := func(order core.WorkOrder) {
		if order.Stage != core.StageImplement || (order.ClaimantID == "" && order.WorkerID == "") {
			return
		}
		owner := strings.TrimPrefix(order.ClaimantID, core.TaskRunClaimantPrefix)
		if order.WorkerID != "" || !core.IsTaskRunClaimantID(order.ClaimantID) || strings.TrimSpace(owner) != owner {
			unknown = true
			return
		}
		if !seen[owner] {
			seen[owner] = true
			authors = append(authors, owner)
		}
	}
	for _, event := range events {
		if event.Kind != "work_order.claimed" {
			continue
		}
		var claimed core.WorkOrder
		if err := json.Unmarshal(event.Payload, &claimed); err != nil {
			unknown = true
			continue
		}
		add(claimed)
	}
	for _, order := range orders {
		add(order)
	}
	slices.Sort(authors)
	return authors, unknown
}

// LatestReviewRound is the highest review round among a task's orders, or 0.
func LatestReviewRound(orders []core.WorkOrder) int {
	round := 0
	for _, order := range orders {
		if order.Stage == core.StageReview && order.ReviewRound > round {
			round = order.ReviewRound
		}
	}
	return round
}

// ApprovalEvaluation is an enforcing task's approval state at its reviewed
// head: what its tier requires, the evaluation of the recorded approvals, and
// the head and round they bind to.
type ApprovalEvaluation struct {
	// Enforced is false for a task whose frozen mode is not enforce; every
	// other field is then zero and nothing was read.
	Enforced     bool
	Head         string
	ReviewRound  int
	Tier         riskpolicy.Tier
	Requirements riskpolicy.Requirements
	Status       riskpolicy.ApprovalStatus
	// Base is the evaluation without the prospective person's approval; it
	// equals Status when no prospective person is named.
	Base    riskpolicy.ApprovalStatus
	Authors []string
	// Approvals are the counted and uncounted approval records of the head
	// and round; Waivers are its author waivers.
	Approvals []core.TaskApproval
	Waivers   []core.TaskApproval
}

// IsAuthor reports whether userID is one of the task's authors.
func (e ApprovalEvaluation) IsAuthor(userID string) bool {
	return slices.Contains(e.Authors, userID)
}

// EvaluateTaskApprovals reads an enforcing task's ratings, authors, review
// round, approvals, and each named person's operate_gates capability, and
// evaluates them with riskpolicy.EvaluateApprovals. trusted is the
// repository's live trusted_authors list, and prospective is a person whose
// approval is being considered, or empty. Nothing is cached: every call reads
// the capability and trust state current at that call (req-risk-based-review
// AC-9.3). A store without a membership boundary counts no approval, so the
// evaluation fails closed.
func EvaluateTaskApprovals(ctx context.Context, st Store, task core.Task, trusted []string, prospective string) (ApprovalEvaluation, error) {
	if task.SetupContract.Risk.Enforcing() {
		scoped := ctx
		if task.Workspace != "" {
			scoped = WithWorkspace(ctx, task.Workspace)
		}
		if _, err := st.GetTask(scoped, task.ID); err != nil {
			return ApprovalEvaluation{}, err
		}
	}
	evaluations, err := EvaluateTaskApprovalsBatch(ctx, st, []core.Task{task}, map[string][]string{task.ID: trusted}, prospective)
	if err != nil {
		return ApprovalEvaluation{}, err
	}
	return evaluations[task.ID], nil
}

// CapabilityAuthorizer answers whether one person holds a capability in a
// workspace now. Every production backend implements it through its
// MembershipStore.
type CapabilityAuthorizer interface {
	AuthorizeWorkspace(ctx context.Context, userID, workspaceID string, capability core.Capability) (bool, error)
	AuthorizeWorkspaceUsers(ctx context.Context, userIDs []string, workspaceID string, capability core.Capability) (map[string]bool, error)
}

// ProjectTaskApprovals fills the task read field risk's approval fields from
// an evaluation, so REST, MCP, the CLI, and the task page show one count
// (req-risk-based-review AC-11.2).
func ProjectTaskApprovals(projection *core.TaskRisk, evaluation ApprovalEvaluation) {
	if projection == nil || !evaluation.Enforced {
		return
	}
	status := evaluation.Status
	projection.RequiredHumanApprovals = max(projection.RequiredHumanApprovals, status.Required)
	projection.RecordedApprovals = status.Recorded
	projection.RemainingApprovals = status.Remaining
	projection.AuthorApprovalNeeded = status.TrustedAuthorApprovalNeeded
	projection.NonAuthorApprovalNeeded = status.NonAuthorApprovalNeeded
	projection.AuthorWaiverNeeded = status.AuthorWaiverNeeded
	projection.UntrustedAuthor = status.UntrustedAuthor
	projection.ApprovalHead = evaluation.Head
	projection.ApprovalsSatisfied = status.Satisfied
}

// AuthorHoldsOperateGates reports whether userID holds operate_gates in the
// workspace now. A store without a membership boundary answers false, so the
// caller fails closed; a read error is returned.
func AuthorHoldsOperateGates(ctx context.Context, st Store, workspace, userID string) (bool, error) {
	membership, ok := st.(CapabilityAuthorizer)
	if !ok || userID == "" {
		return false, nil
	}
	return membership.AuthorizeWorkspace(ctx, userID, workspace, core.CapabilityOperateGates)
}

// capabilityStore pairs a store with the membership boundary that answers
// capability questions for it.
type capabilityStore struct {
	Store
	authorizer CapabilityAuthorizer
}

func (s capabilityStore) AuthorizeWorkspace(ctx context.Context, userID, workspaceID string, capability core.Capability) (bool, error) {
	return s.authorizer.AuthorizeWorkspace(ctx, userID, workspaceID, capability)
}

func (s capabilityStore) AuthorizeWorkspaceUsers(ctx context.Context, userIDs []string, workspaceID string, capability core.Capability) (map[string]bool, error) {
	answers, err := s.authorizer.AuthorizeWorkspaceUsers(ctx, userIDs, workspaceID, capability)
	if err != nil {
		// A failed read can still carry some answers. They are not the whole
		// answer, so none of them passes on.
		return nil, err
	}
	return answers, nil
}

// WithCapabilityAuthorizer returns st answering capability questions through
// authorizer, the same membership boundary the HTTP routes authorize with.
func WithCapabilityAuthorizer(st Store, authorizer CapabilityAuthorizer) Store {
	if authorizer == nil {
		return st
	}
	return capabilityStore{Store: st, authorizer: authorizer}
}

// ApprovalBatchInputs are already-selected rows EvaluateTaskApprovalsBatch
// would otherwise read. Loaded flags distinguish not-loaded from loaded-empty
// so a risk projection can share ratings, orders, claims, and approvals with
// the evaluation instead of selecting them again.
type ApprovalBatchInputs struct {
	Orders          []core.WorkOrder
	OrdersLoaded    bool
	Ratings         map[string][]core.RiskRating
	RatingsLoaded   bool
	Claims          map[string][]core.Event
	ClaimsLoaded    bool
	Approvals       map[string][]core.TaskApproval
	ApprovalsLoaded bool
}

// EvaluateTaskApprovalsBatch evaluates tasks in one workspace using live membership.
func EvaluateTaskApprovalsBatch(ctx context.Context, st Store, tasks []core.Task, trusted map[string][]string, prospective string) (map[string]ApprovalEvaluation, error) {
	return evaluateTaskApprovalsBatch(ctx, st, tasks, nil, false, trusted, prospective)
}

// EvaluateTaskApprovalsBatchInputs is EvaluateTaskApprovalsBatch with shared
// preload rows from a request-scoped risk projection.
func EvaluateTaskApprovalsBatchInputs(ctx context.Context, st Store, tasks []core.Task, inputs ApprovalBatchInputs, trusted map[string][]string, prospective string) (map[string]ApprovalEvaluation, error) {
	return evaluateTaskApprovalsBatchInputs(ctx, st, tasks, inputs, trusted, prospective)
}

func evaluateTaskApprovalsBatch(ctx context.Context, st Store, tasks []core.Task, orders []core.WorkOrder, ordersLoaded bool, trusted map[string][]string, prospective string) (map[string]ApprovalEvaluation, error) {
	return evaluateTaskApprovalsBatchInputs(ctx, st, tasks, ApprovalBatchInputs{Orders: orders, OrdersLoaded: ordersLoaded}, trusted, prospective)
}

func evaluateTaskApprovalsBatchInputs(ctx context.Context, st Store, tasks []core.Task, inputs ApprovalBatchInputs, trusted map[string][]string, prospective string) (map[string]ApprovalEvaluation, error) {
	out := make(map[string]ApprovalEvaluation, len(tasks))
	var ids []string
	var workspace string
	for _, task := range tasks {
		if !task.SetupContract.Risk.Enforcing() {
			out[task.ID] = ApprovalEvaluation{}
			continue
		}
		if len(ids) == 0 {
			workspace = task.Workspace
		} else if task.Workspace != workspace {
			return nil, fmt.Errorf("approval batch spans workspaces")
		}
		ids = append(ids, task.ID)
	}
	if len(ids) == 0 {
		return out, nil
	}
	if workspace != "" {
		ctx = WithWorkspace(ctx, workspace)
	}
	ratings := inputs.Ratings
	var err error
	if !inputs.RatingsLoaded {
		ratings, err = st.ListRiskRatingsForTasks(ctx, ids)
		if err != nil {
			return nil, err
		}
	}
	events := inputs.Claims
	if !inputs.ClaimsLoaded {
		events, err = st.ListClaimEventsForTasks(ctx, ids)
		if err != nil {
			return nil, err
		}
	}
	orders := inputs.Orders
	if !inputs.OrdersLoaded {
		orders, err = st.ListWorkOrdersForTasks(ctx, ids)
		if err != nil {
			return nil, err
		}
	}
	records := inputs.Approvals
	if !inputs.ApprovalsLoaded {
		records, err = st.ListTaskApprovalsForTasks(ctx, ids)
		if err != nil {
			return nil, err
		}
	}
	ordersByTask := make(map[string][]core.WorkOrder, len(ids))
	for _, order := range orders {
		ordersByTask[order.TaskID] = append(ordersByTask[order.TaskID], order)
	}
	people := map[string]bool{}
	for _, task := range tasks {
		if !task.SetupContract.Risk.Enforcing() {
			continue
		}
		taskOrders := ordersByTask[task.ID]
		requirements, tier, _ := EnforcedRiskRequirements(task, ratings[task.ID])
		authors, _ := TaskAuthors(events[task.ID], taskOrders)
		e := ApprovalEvaluation{Enforced: true, Head: strings.TrimSpace(task.ReviewedHeadSHA), ReviewRound: LatestReviewRound(taskOrders), Tier: tier, Requirements: requirements, Authors: authors}
		for _, record := range records[task.ID] {
			if e.Head == "" || record.HeadSHA != e.Head || record.ReviewRound != e.ReviewRound {
				continue
			}
			switch record.Kind {
			case core.TaskApprovalPerson:
				e.Approvals = append(e.Approvals, record)
			case core.TaskApprovalAuthorWaiver:
				e.Waivers = append(e.Waivers, record)
			}
		}
		for _, user := range authors {
			if user != "" {
				people[user] = true
			}
		}
		for _, record := range e.Approvals {
			if record.UserID != "" {
				people[record.UserID] = true
			}
		}
		for _, record := range e.Waivers {
			if record.UserID != "" {
				people[record.UserID] = true
			}
		}
		out[task.ID] = e
	}
	if prospective != "" {
		people[prospective] = true
	}
	var userIDs []string
	for userID := range people {
		userIDs = append(userIDs, userID)
	}
	slices.Sort(userIDs)
	gatekeepers := map[string]bool{}
	if membership, ok := st.(CapabilityAuthorizer); ok && len(userIDs) > 0 {
		gatekeepers, err = membership.AuthorizeWorkspaceUsers(ctx, userIDs, workspace, core.CapabilityOperateGates)
		if err != nil {
			return nil, err
		}
	}
	for _, task := range tasks {
		if !task.SetupContract.Risk.Enforcing() {
			continue
		}
		e := out[task.ID]
		_, unknown := TaskAuthors(events[task.ID], ordersByTask[task.ID])
		var approvers []string
		for _, record := range e.Approvals {
			approvers = append(approvers, record.UserID)
		}
		waived := false
		for _, waiver := range e.Waivers {
			if !slices.Contains(e.Authors, waiver.UserID) && gatekeepers[waiver.UserID] {
				waived = true
				break
			}
		}
		input := riskpolicy.ApprovalInput{Required: e.Requirements.HumanApprovals, Authors: e.Authors, UnknownAuthor: unknown, TrustedAuthors: trusted[task.ID], Gatekeepers: gatekeepers, Approvals: approvers, Waived: waived, Prospective: prospective}
		e.Status = riskpolicy.EvaluateApprovals(input)
		e.Base = e.Status
		if prospective != "" {
			input.Prospective = ""
			e.Base = riskpolicy.EvaluateApprovals(input)
		}
		out[task.ID] = e
	}
	return out, nil
}
