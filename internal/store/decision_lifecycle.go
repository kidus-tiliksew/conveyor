package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

var (
	// ErrDecisionInvalid refuses a decision whose fields or links are wrong.
	ErrDecisionInvalid = errors.New("invalid decision")
	// ErrDecisionAuthority refuses a decision that needs a person, because the
	// effective mode or a safety stop withholds it from the factory.
	ErrDecisionAuthority = errors.New("the decision needs a person")
	// ErrDecisionUnassessed joins ErrDecisionAuthority when only the evidence
	// about the decision's effects is missing, which its author can supply.
	ErrDecisionUnassessed = errors.New("the effects of the decision are not stated")
	// ErrDecisionHumanOwned refuses a factory replacement of a decision that a
	// person owns.
	ErrDecisionHumanOwned = errors.New("a person owns the decision")
	// ErrDecisionReview refuses a decision that no passed review judged. A
	// person's adoption does not stand in for the review.
	ErrDecisionReview = errors.New("the decision has no passed review")
	// ErrDecisionAdoption refuses an adoption that the decision's state rules
	// out.
	ErrDecisionAdoption = errors.New("the decision cannot be adopted")
	// ErrDecisionScopeInactive refuses a link change on a decision that is
	// pending, lapsed or replaced. Only a decision in effect reaches tasks.
	ErrDecisionScopeInactive = errors.New("the decision is not in effect")
)

// Decision events beside the proposal, confirmation and dismissal events.
const (
	DecisionAdoptedEvent   = "decision.adopted"
	DecisionActivatedEvent = "decision.activated"
	DecisionLapsedEvent    = "decision.lapsed"
	// DecisionConfirmationEvent records that a person narrowed the permission
	// under which the factory recorded a pending decision.
	DecisionConfirmationEvent = "decision.confirmation_required"
	// DecisionScopeUpdatedEvent records that a person replaced the
	// requirements and code paths of a decision in effect.
	DecisionScopeUpdatedEvent = "decision.scope_updated"
	// TaskDecisionsRecordedEvent is the task event that binds the decisions of
	// one submission to its work order, so a replay cannot add another.
	TaskDecisionsRecordedEvent = "work_order.decisions_recorded"
)

// MaxTaskDecisions and MaxTaskDecisionText bound the pending decisions of one
// task and the bytes of all their texts. A review order delivers the whole set
// and never cuts it, so the bound applies where they are recorded.
const (
	MaxTaskDecisions    = 20
	MaxTaskDecisionText = 32 << 10
)

// DecisionPolicyLockKey names the workspace lock that orders a mode change and
// a crate move against a whole merge act with pending decisions. The forge merge
// cannot be undone, so the permission it relied on must not narrow meanwhile. It
// comes after the task's lock and before every replacement lock and row.
const DecisionPolicyLockKey = "decision-policy"

// DecisionPolicySource tells the store what the factory can decide for one
// task and one decision. Trusted server code supplies it, never a request. The
// store calls it inside the transaction that relies on the answer, so it must
// not call the store.
type DecisionPolicySource func(ctx context.Context, taskID string, decision core.Decision) (core.DecisionPolicy, error)

type decisionPolicyKey struct{}

// WithDecisionPolicySource binds the source for the decision writes and task
// transitions made with the returned context.
func WithDecisionPolicySource(ctx context.Context, source DecisionPolicySource) context.Context {
	return context.WithValue(ctx, decisionPolicyKey{}, source)
}

// withStableDecisionPolicy answers each repeated question of one command as it
// was answered first. The in-memory store checks a merge before it writes and
// settles after, and it has no rollback for an answer that changed between.
func withStableDecisionPolicy(ctx context.Context) context.Context {
	source, _ := ctx.Value(decisionPolicyKey{}).(DecisionPolicySource)
	if source == nil {
		return ctx
	}
	type answer struct {
		policy core.DecisionPolicy
		err    error
	}
	answers := map[string]answer{}
	return WithDecisionPolicySource(ctx, func(ctx context.Context, taskID string, decision core.Decision) (core.DecisionPolicy, error) {
		known, ok := answers[decision.ID]
		if !ok {
			known.policy, known.err = source(ctx, taskID, decision)
			answers[decision.ID] = known
		}
		return known.policy, known.err
	})
}

// DecisionReplaceLockKey names the lock that orders the acts on one decision
// that a task's merge can replace. The merge holds it from its check until the
// decision is replaced, and an adoption or another replacement, an initial
// choice of a Build included, waits for it. Without it, one of them could take
// the decision away while the forge merges, and that merge cannot be undone.
// Those acts take it inside their one transaction, before every document lock:
// the merge holds it when it asks for the document locks, and a second
// connection for it could wait on a pool that waiting acts have used up.
func DecisionReplaceLockKey(decisionID string) string { return "decision-replace/" + decisionID }

// WithTaskDecisionReplacements runs fn, a task's whole merge act, while it holds
// the policy lock and the lock of each decision that the task replaces. A task
// without a pending decision takes neither. The caller holds the task's
// side-effect lock.
func WithTaskDecisionReplacements(ctx context.Context, st interface {
	ListTaskPendingDecisions(context.Context, string) ([]core.Decision, error)
	WithDecisionReplaceLocks(context.Context, string, []string, func(context.Context) error) error
}, taskID string, fn func(context.Context) error) error {
	pending, err := st.ListTaskPendingDecisions(ctx, taskID)
	if err != nil {
		return err
	}
	var replaced []string
	for _, decision := range pending {
		if decision.Supersedes != "" {
			replaced = append(replaced, decision.Supersedes)
		}
	}
	if len(pending) == 0 {
		return fn(ctx)
	}
	// One order for every caller keeps two merges from waiting for each other.
	core.SortDecisionIDs(replaced)
	return st.WithDecisionReplaceLocks(ctx, taskID, slices.Compact(replaced), fn)
}

// DecisionMergeLockKeys lists the locks of a merge act in the order that every
// backend takes them.
func DecisionMergeLockKeys(replacedIDs []string) []string {
	keys := []string{DecisionPolicyLockKey}
	for _, id := range replacedIDs {
		keys = append(keys, DecisionReplaceLockKey(id))
	}
	return keys
}

// NestDecisionLocks takes the lock of each key in order with lock, for a store
// whose nested locks share one session.
func NestDecisionLocks(ctx context.Context, lock func(context.Context, string, func(context.Context) error) error, keys []string, fn func(context.Context) error) error {
	if len(keys) == 0 {
		return fn(ctx)
	}
	return lock(ctx, keys[0], func(ctx context.Context) error {
		return NestDecisionLocks(ctx, lock, keys[1:], fn)
	})
}

// TaskDecisionState is what the server knows about a task when it judges the
// task's decisions. Each backend reads it in one transaction.
type TaskDecisionState struct {
	Modes      core.DecisionModes
	Repository string
	// ConfirmationRequired names the decisions whose permission a person
	// narrowed. A later wider mode does not remove a name.
	ConfirmationRequired []string
	// Reviewed names the decisions that every effective approval judged, as
	// EffectiveDecisionReviews reads them.
	Reviewed []string
	// Pending is filled only by Store.GetTaskDecisionState.
	Pending []core.Decision
}

// policyFor judges one decision from the stored modes and from the server's own
// safety assessment. A bound source replaces both.
func (state TaskDecisionState) policyFor(ctx context.Context, taskID string, decision core.Decision) (core.DecisionPolicy, error) {
	if source, _ := ctx.Value(decisionPolicyKey{}).(DecisionPolicySource); source != nil {
		policy, err := source(ctx, taskID, decision.Clone())
		if err != nil {
			return policy, fmt.Errorf("read the decision policy: %w", err)
		}
		return policy, nil
	}
	policy := core.AssessDecisionSafety(decision, state.Repository)
	policy.Modes = state.Modes
	return policy, nil
}

func (state TaskDecisionState) refusal(ctx context.Context, taskID string, decision core.Decision) error {
	policy, err := state.policyFor(ctx, taskID, decision)
	if err != nil {
		return err
	}
	reason := policy.Refusal(decision.Kind)
	switch {
	case reason == "":
		return nil
	case policy.Modes.ModePermits(decision.Kind) && len(policy.Stops) == 0:
		return fmt.Errorf("%w: %w: %s", ErrDecisionAuthority, ErrDecisionUnassessed, reason)
	}
	return fmt.Errorf("%w: %s. %s", ErrDecisionAuthority, reason, policy.Question(decision))
}

// PreflightTaskDecisions judges the decisions of a submission before its first
// outside effect. The submission's own transaction judges them again under its
// locks.
func PreflightTaskDecisions(ctx context.Context, st interface {
	GetTaskDecisionState(context.Context, string) (TaskDecisionState, error)
	GetDecision(context.Context, string) (core.Decision, error)
}, taskID string, batch *taskops.DecisionBatch) error {
	source, _ := st.(decisionRepositorySource)
	prepared, err := PrepareTaskDecisions(ctx, source, taskID, batch)
	if err != nil || prepared == nil {
		return err
	}
	state, err := st.GetTaskDecisionState(ctx, taskID)
	if err != nil {
		return err
	}
	for _, decision := range prepared.decisions {
		if err = state.refusal(ctx, taskID, decision); err != nil {
			return err
		}
		if decision.Supersedes == "" {
			continue
		}
		prior, err := st.GetDecision(ctx, decision.Supersedes)
		if err != nil {
			return err
		}
		if err = factoryReplacementRefusal(prior); err != nil {
			return state.replacementQuestion(ctx, taskID, decision, err)
		}
	}
	return nil
}

// replacementQuestion adds the mode's question to the refusal of a decision
// that would replace one a person owns. Another error passes unchanged.
func (state TaskDecisionState) replacementQuestion(ctx context.Context, taskID string, decision core.Decision, refusal error) error {
	if !errors.Is(refusal, ErrDecisionHumanOwned) {
		return refusal
	}
	policy, err := state.policyFor(ctx, taskID, decision)
	if err != nil {
		return err
	}
	return fmt.Errorf("%w. %s", refusal, policy.Question(decision))
}

// TaskDecisionRequest records a decision that a session made for its task.
// Claim names the live plan or implementation claim that permits it.
type TaskDecisionRequest struct {
	TaskID   string
	Claim    ClaimBinding
	Decision core.Decision
}

// PrepareProposedDecision readies a person's proposal. Every field that states
// authorship, ownership or effect comes from here and never from the caller.
func PrepareProposedDecision(decision core.Decision) (core.Decision, error) {
	return prepareDecision(decision, core.DecisionHuman)
}

func prepareDecision(decision core.Decision, author core.DecisionParty) (core.Decision, error) {
	decision, err := core.NormalizeDecision(decision)
	if err != nil {
		return decision, fmt.Errorf("%w: %w", ErrDecisionInvalid, err)
	}
	decision.Status, decision.Lifecycle = core.DecisionProposed, core.DecisionPending
	decision.AuthorKind, decision.OwnerKind = author, author
	decision.AdoptedBy, decision.AdoptedAt = "", time.Time{}
	decision.ConfirmedBy, decision.ConfirmedAt, decision.DismissedBy, decision.DismissedAt, decision.SupersededBy = "", time.Time{}, "", time.Time{}, ""
	decision.Sweep = core.DecisionSupersessionSweep{}
	return decision, nil
}

// prepareFactoryDecision requires the scope fields that an older client may
// omit: a factory decision always tells a person what it means and covers.
func prepareFactoryDecision(decision core.Decision) (core.Decision, error) {
	if strings.TrimSpace(decision.Summary) == "" {
		return decision, fmt.Errorf("%w: a factory decision requires a summary", ErrDecisionInvalid)
	}
	if decision.ID != "" {
		return decision, fmt.Errorf("%w: the store numbers a factory decision", ErrDecisionInvalid)
	}
	return prepareDecision(decision, core.DecisionFactory)
}

// PrepareTaskDecision readies a decision that a session made for its task. The
// claim's session stays out of the record, because every reader of the decision
// would see it.
func PrepareTaskDecision(request TaskDecisionRequest) (core.Decision, error) {
	decision := request.Decision
	decision.Origin, decision.OriginTaskID, decision.OriginSessionID = core.DecisionOriginImplementation, request.TaskID, ""
	return prepareFactoryDecision(decision)
}

// PrepareInitialDecision readies a choice that takes effect when Build starts.
func PrepareInitialDecision(decision core.Decision) (core.Decision, error) {
	if decision.Origin != core.DecisionOriginPlanning && decision.Origin != core.DecisionOriginImplementation {
		return decision, fmt.Errorf("%w: an initial factory decision names its planning session or task", ErrDecisionInvalid)
	}
	return prepareFactoryDecision(decision)
}

// PrepareTaskDecisions readies every decision of one submission before the
// submission's transaction starts.
func PrepareTaskDecisions(ctx context.Context, source decisionRepositorySource, taskID string, batch *taskops.DecisionBatch) (*PreparedTaskDecisions, error) {
	if batch == nil || len(batch.Decisions) == 0 {
		return nil, nil
	}
	prepared := &PreparedTaskDecisions{claim: ClaimBinding{WorkOrderID: batch.WorkOrderID, SessionID: batch.SessionID, ClaimantID: batch.ClaimantID}}
	for _, decision := range batch.Decisions {
		decision, err := PrepareTaskDecision(TaskDecisionRequest{TaskID: taskID, Decision: decision})
		if err != nil {
			return nil, err
		}
		if source != nil {
			if err = CheckDecisionRepositories(ctx, source, decision); err != nil {
				return nil, err
			}
		}
		for _, other := range prepared.decisions {
			if sameDecisionContent(other, decision) {
				return nil, fmt.Errorf("%w: the submission holds the same decision twice", ErrDecisionInvalid)
			}
			if decision.Supersedes != "" && other.Supersedes == decision.Supersedes {
				return nil, fmt.Errorf("%w: two decisions of the submission replace %s", ErrDecisionSupersessionConflict, decision.Supersedes)
			}
		}
		prepared.decisions = append(prepared.decisions, decision)
	}
	return prepared, nil
}

// PreparedTaskDecisions holds the validated decisions of one submission and the
// claim that made it. Nil records nothing.
type PreparedTaskDecisions struct {
	claim     ClaimBinding
	decisions []core.Decision
}

// MatchTaskDecisions pairs each submitted decision with the stored one that has
// the same content. It returns false when a submitted one has no pair.
func MatchTaskDecisions(taskID string, submitted, stored []core.Decision) ([]core.Decision, bool) {
	matched := make([]core.Decision, 0, len(submitted))
	for _, decision := range submitted {
		decision, err := PrepareTaskDecision(TaskDecisionRequest{TaskID: taskID, Decision: decision})
		if err != nil {
			return nil, false
		}
		index := slices.IndexFunc(stored, func(other core.Decision) bool { return sameDecisionContent(other, decision) })
		if index < 0 {
			return nil, false
		}
		matched = append(matched, stored[index])
	}
	return matched, true
}

// TaskDecisionReceipt is the payload of TaskDecisionsRecordedEvent.
type TaskDecisionReceipt struct {
	WorkOrderID string   `json:"work_order_id"`
	HeadSHA     string   `json:"head_sha,omitempty"`
	DecisionIDs []string `json:"decision_ids"`
}

// TaskDecisionReceiptEvent names what one submission recorded.
func TaskDecisionReceiptEvent(order core.WorkOrder, headSHA string, recorded []core.Decision) core.Event {
	receipt := TaskDecisionReceipt{WorkOrderID: order.ID, HeadSHA: headSHA}
	for _, decision := range recorded {
		receipt.DecisionIDs = append(receipt.DecisionIDs, decision.ID)
	}
	return core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: TaskDecisionsRecordedEvent, Payload: core.JSONPayload(receipt)}
}

// SubmittedTaskDecisions reads the decision IDs that one order's submission
// recorded.
func SubmittedTaskDecisions(events []core.Event, workOrderID string) []string {
	for i := len(events) - 1; i >= 0; i-- {
		var receipt TaskDecisionReceipt
		if events[i].Kind == TaskDecisionsRecordedEvent && json.Unmarshal(events[i].Payload, &receipt) == nil && receipt.WorkOrderID == workOrderID {
			return receipt.DecisionIDs
		}
	}
	return nil
}

// decisionRepositorySource lists the repositories of the bound workspace.
type decisionRepositorySource interface {
	WorkspaceConfig(context.Context) (config.VersionedDocument, error)
}

// CheckDecisionRepositories refuses a code path in a repository that the bound
// workspace does not have.
func CheckDecisionRepositories(ctx context.Context, source decisionRepositorySource, decision core.Decision) error {
	if len(decision.Governs) == 0 {
		return nil
	}
	current, err := source.WorkspaceConfig(ctx)
	if err != nil {
		return err
	}
	for _, scope := range decision.Governs {
		name := strings.TrimSpace(scope.Repository)
		if !slices.ContainsFunc(current.Document.Repos, func(repo config.Repo) bool { return repo.Name == name }) {
			return fmt.Errorf("%w: repository %q is not in this workspace", ErrDecisionInvalid, name)
		}
	}
	return nil
}

// DecisionConfirmRefusal keeps a task's own decision out of the ordinary
// confirmation, which would put it into effect before its change merges.
func DecisionConfirmRefusal(decision core.Decision) error {
	if decision.BoundToTask() {
		return fmt.Errorf("%w: decision %s takes effect when task %s merges and cannot be confirmed before", ErrDecisionSupersessionConflict, decision.ID, decision.OriginTaskID)
	}
	return nil
}

// DecisionRows is one backend's decision storage inside the transaction, or
// under the mutex, of the act that uses it. Every read locks what it returns
// and serves live defaults. The rules above it are shared, so each backend
// judges the same input the same way.
type DecisionRows interface {
	LockDecision(id string) (core.Decision, error)
	// TaskPending returns the factory decisions that wait for the task, in
	// numeric order.
	TaskPending(taskID string) ([]core.Decision, error)
	// Recorded returns the factory decisions with the same origin and
	// statement as decision. It locks none, because the caller holds the
	// workspace's decision lock.
	Recorded(decision core.Decision) ([]core.Decision, error)
	// CheckRequirement refuses an ID that is not a live confirmed requirement
	// of the workspace.
	CheckRequirement(id string) error
	// NextDecisionID takes the workspace's next decision number.
	NextDecisionID() (string, error)
	InsertDecision(decision core.Decision) (core.Decision, error)
	// SaveDecision stores the status, ownership and replacement fields.
	SaveDecision(decision core.Decision) error
	// SaveDecisionLinks stores only the requirements and code paths, so it
	// cannot overwrite a status or an owner that another act wrote.
	SaveDecisionLinks(decision core.Decision) error
	AppendDecisionEvent(kind string, payload any) error
	RecomputeSweep(decision core.Decision) error
	// DecisionState reads the task's state without its pending decisions. The
	// caller holds the workspace's policy row, which every writer of a mode, a
	// requirement to confirm, or a review of a decision takes.
	DecisionState(taskID string) (TaskDecisionState, error)
	// PendingFactoryOwned returns the workspace's pending factory decisions
	// that no person adopted, of one task or of all tasks for an empty ID.
	PendingFactoryOwned(taskID string) ([]core.Decision, error)
	// RequireConfirmation records that a person must adopt or dismiss the
	// decision. A repeat keeps the first record.
	RequireConfirmation(decision core.Decision, requiredBy string, at time.Time) error
	// RecordDecisionReview stores which decisions one verdict judged.
	RecordDecisionReview(review DecisionReview) error
}

// DecisionReview binds the decisions that one verdict judged to its round, seat
// and head.
type DecisionReview struct {
	TaskID      string
	Round, Seat int
	HeadSHA     string
	WorkOrderID string
	Approved    bool
	DecisionIDs []string
	At          time.Time
}

// CheckDecisionRequirements refuses a link to a requirement that is missing,
// unconfirmed or archived, which also refuses another workspace's.
func CheckDecisionRequirements(rows interface{ CheckRequirement(string) error }, decision core.Decision) error {
	for _, id := range decision.RequirementIDs {
		if err := rows.CheckRequirement(id); err != nil {
			if isContextReferenceRefusal(err) {
				return fmt.Errorf("%w: %w", ErrDecisionInvalid, err)
			}
			return err
		}
	}
	return nil
}

func isContextReferenceRefusal(err error) bool {
	var reference *TaskContextReferenceError
	var archived *RequirementArchivedError
	return errors.As(err, &reference) || errors.As(err, &archived)
}

// DecisionProposedPayload is the creation event of every decision.
func DecisionProposedPayload(workspace string, decision core.Decision) map[string]any {
	return map[string]any{
		"workspace_id": workspace, "decision_id": decision.ID, "origin": decision.Origin,
		"origin_session_id": decision.OriginSessionID, "origin_task_id": decision.OriginTaskID, "supersedes": decision.Supersedes,
		"author_kind": decision.AuthorKind, "kind": decision.Kind,
	}
}

func decisionEventPayload(decision core.Decision, extra map[string]any) map[string]any {
	payload := map[string]any{
		"workspace_id": decision.Workspace, "decision_id": decision.ID, "author_kind": decision.AuthorKind,
		"owner_kind": decision.OwnerKind, "origin_task_id": decision.OriginTaskID,
	}
	for key, value := range extra {
		payload[key] = value
	}
	return payload
}

// AdoptDecision makes a person the owner of a factory decision. The author,
// the creation event and the status stay, so an adopted task decision still
// waits for its merge. A repeat returns the first adoption unchanged.
func AdoptDecision(ctx context.Context, rows DecisionRows, id string) (core.Decision, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return core.Decision{}, err
	}
	if actor.Role != core.ActorUser && actor.Role != core.ActorHuman {
		return core.Decision{}, fmt.Errorf("%w: only a person can adopt a decision", ErrDecisionAdoption)
	}
	decision, err := rows.LockDecision(id)
	if err != nil {
		return core.Decision{}, err
	}
	switch {
	case decision.AuthorKind != core.DecisionFactory:
		return core.Decision{}, fmt.Errorf("%w: a person already owns decision %s", ErrDecisionAdoption, id)
	case decision.Lifecycle == core.DecisionLapsed:
		return core.Decision{}, fmt.Errorf("%w: decision %s has lapsed", ErrDecisionAdoption, id)
	case decision.OwnerKind == core.DecisionHuman:
		return decision, nil
	}
	decision.OwnerKind, decision.AdoptedBy, decision.AdoptedAt = core.DecisionHuman, actor.ID, decisionNow()
	if err = rows.SaveDecision(decision); err != nil {
		return core.Decision{}, err
	}
	return decision, rows.AppendDecisionEvent(DecisionAdoptedEvent, decisionEventPayload(decision, map[string]any{"adopted_by": actor.ID}))
}

// PrepareDecisionScope checks the shape of a replacement link set before a
// backend takes any lock, so a malformed request costs no lock wait.
func PrepareDecisionScope(links core.DecisionLinks) (core.DecisionLinks, error) {
	links, err := core.NormalizeDecisionLinks(links)
	if err != nil {
		return links, fmt.Errorf("%w: %w", ErrDecisionInvalid, err)
	}
	return links, nil
}

// SetDecisionScope replaces the links of a decision in effect. Any author and
// owner qualifies, because the links route the decision to tasks and say
// nothing about who chose it. The statement, status, ownership and replacement
// chain stay, and no supersession record opens, because the decision itself
// did not change. A repeat with the same links records nothing, so a retry
// after a lost answer is safe. The caller checked the repositories against the
// workspace settings.
func SetDecisionScope(ctx context.Context, rows DecisionRows, id string, links core.DecisionLinks) (core.Decision, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return core.Decision{}, err
	}
	if actor.Role != core.ActorUser && actor.Role != core.ActorHuman {
		return core.Decision{}, fmt.Errorf("%w: only a person can change what decision %s governs", ErrDecisionAuthority, id)
	}
	if links, err = PrepareDecisionScope(links); err != nil {
		return core.Decision{}, err
	}
	decision, err := rows.LockDecision(id)
	if err != nil {
		return core.Decision{}, err
	}
	if !decision.IsActive() {
		return core.Decision{}, fmt.Errorf("%w: decision %s is not in effect, so its links cannot change", ErrDecisionScopeInactive, id)
	}
	if err = CheckDecisionRequirements(rows, core.Decision{RequirementIDs: links.RequirementIDs}); err != nil {
		return core.Decision{}, err
	}
	previous := decision.Links()
	if previous.Equal(links) {
		return decision, nil
	}
	decision.RequirementIDs, decision.Governs = links.RequirementIDs, links.Governs
	if err = rows.SaveDecisionLinks(decision); err != nil {
		return core.Decision{}, err
	}
	return decision, rows.AppendDecisionEvent(DecisionScopeUpdatedEvent, decisionEventPayload(decision, map[string]any{
		"updated_by": actor.ID, "previous": decisionLinksPayload(previous), "current": decisionLinksPayload(links),
	}))
}

// decisionLinksPayload writes empty lists as [] so a reader of the history
// never has to tell a missing field from no link.
func decisionLinksPayload(links core.DecisionLinks) core.DecisionLinks {
	if links.RequirementIDs == nil {
		links.RequirementIDs = []string{}
	}
	if links.Governs == nil {
		links.Governs = []core.GovernedScope{}
	}
	return links
}

// decisionNow is the precision that both databases keep.
func decisionNow() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }

// taskDecisionClaimRefusal admits only the live plan or implementation claim
// of the named task.
func taskDecisionClaimRefusal(ctx context.Context, request TaskDecisionRequest, order core.WorkOrder, now time.Time) error {
	if err := ClaimBindingRefusal(ctx, request.Claim, order); err != nil {
		return err
	}
	if order.TaskID != request.TaskID || (order.Stage != core.StageSpec && order.Stage != core.StageImplement) {
		return ErrWorkOrderClaimUnauthorized
	}
	if order.State != core.WorkOrderClaimed || !order.LeaseExpiresAt.After(now) || !order.ExecutionDeadline.After(now) {
		return ErrWorkOrderClaimLost
	}
	return nil
}

// RecordTaskDecision stores a pending decision that a session made for its
// task. order is the claim's order, read under its lock. A retry of the same
// pending decision returns the stored one.
func RecordTaskDecision(ctx context.Context, rows DecisionRows, request TaskDecisionRequest, decision core.Decision, order core.WorkOrder) (core.Decision, error) {
	recorded, err := RecordTaskDecisions(ctx, rows, request.TaskID, &PreparedTaskDecisions{claim: request.Claim, decisions: []core.Decision{decision}}, order)
	if err != nil {
		return core.Decision{}, err
	}
	return recorded[0], nil
}

// RecordTaskDecisions stores every decision of one submission or none. order is
// the claim's order as it was before the submission changed it.
func RecordTaskDecisions(ctx context.Context, rows DecisionRows, taskID string, prepared *PreparedTaskDecisions, order core.WorkOrder) ([]core.Decision, error) {
	write, err := planTaskDecisions(ctx, rows, taskID, prepared, order)
	if err != nil {
		return nil, err
	}
	return write()
}

// planTaskDecisions makes every check and returns the writes. Memory has no
// rollback, so it calls this before the submission's first write.
func planTaskDecisions(ctx context.Context, rows DecisionRows, taskID string, prepared *PreparedTaskDecisions, order core.WorkOrder) (func() ([]core.Decision, error), error) {
	if prepared == nil {
		return func() ([]core.Decision, error) { return nil, nil }, nil
	}
	if _, err := RequireActor(ctx); err != nil {
		return nil, err
	}
	if err := taskDecisionClaimRefusal(ctx, TaskDecisionRequest{TaskID: taskID, Claim: prepared.claim}, order, time.Now()); err != nil {
		return nil, err
	}
	state, err := rows.DecisionState(taskID)
	if err != nil {
		return nil, err
	}
	for _, decision := range prepared.decisions {
		if err = state.refusal(ctx, taskID, decision); err != nil {
			return nil, err
		}
	}
	pending, err := rows.TaskPending(taskID)
	if err != nil {
		return nil, err
	}
	recorded, fresh := slices.Clone(prepared.decisions), []int{}
	for i, decision := range prepared.decisions {
		stored := slices.IndexFunc(pending, func(prior core.Decision) bool { return sameDecisionContent(prior, decision) })
		if stored >= 0 {
			recorded[i] = pending[stored]
			continue
		}
		for _, prior := range pending {
			if decision.Supersedes != "" && prior.Supersedes == decision.Supersedes {
				return nil, fmt.Errorf("%w: decision %s of this task already replaces %s", ErrDecisionSupersessionConflict, prior.ID, decision.Supersedes)
			}
		}
		fresh = append(fresh, i)
	}
	if len(fresh) == 0 {
		return func() ([]core.Decision, error) { return recorded, nil }, nil
	}
	size := 0
	for _, decision := range pending {
		size += decisionSize(decision)
	}
	for _, i := range fresh {
		size += decisionSize(recorded[i])
	}
	if len(pending)+len(fresh) > MaxTaskDecisions || size > MaxTaskDecisionText {
		return nil, fmt.Errorf("%w: the pending decisions of one task are at most %d and hold at most %d bytes", ErrDecisionInvalid, MaxTaskDecisions, MaxTaskDecisionText)
	}
	// The number comes first, in the lock order of a person's proposal.
	id, err := rows.NextDecisionID()
	if err != nil {
		return nil, err
	}
	for _, i := range fresh {
		if err = checkFactoryDecision(rows, recorded[i]); err != nil {
			return nil, state.replacementQuestion(ctx, taskID, recorded[i], err)
		}
	}
	return func() ([]core.Decision, error) {
		for n, i := range fresh {
			if n > 0 {
				if id, err = rows.NextDecisionID(); err != nil {
					return nil, err
				}
			}
			recorded[i].ID = id
			if recorded[i], err = writeNewDecision(rows, recorded[i]); err != nil {
				return nil, err
			}
		}
		return recorded, nil
	}, nil
}

// ActivateInitialDecision stores a permitted initial choice and puts it into
// effect. Only the server's Build start calls it. A repeated start returns the
// stored decision in its present state, so it never revives a replaced one.
func ActivateInitialDecision(ctx context.Context, rows DecisionRows, decision core.Decision) (core.Decision, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Decision{}, err
	}
	// Only a bound source permits an initial choice: Build states the mode that
	// it agreed with the person, and no stored state stands in for that.
	if source, _ := ctx.Value(decisionPolicyKey{}).(DecisionPolicySource); source == nil {
		return core.Decision{}, fmt.Errorf("%w: %s", ErrDecisionAuthority, core.DecisionPolicy{}.Refusal(decision.Kind))
	}
	if err := (TaskDecisionState{}).refusal(ctx, decision.OriginTaskID, decision); err != nil {
		return core.Decision{}, err
	}
	recorded, err := rows.Recorded(decision)
	if err != nil {
		return core.Decision{}, err
	}
	for _, prior := range recorded {
		if sameDecisionContent(prior, decision) {
			return prior, nil
		}
	}
	if decision, err = insertFactoryDecision(rows, decision); err != nil {
		return core.Decision{}, err
	}
	return activateDecision(ctx, rows, decision, "build_started")
}

// recordReviewedDecision stores a draft decision that the acting person reviewed
// and puts it into effect as theirs. A draft that an agent wrote keeps the
// factory as its author, as an adoption does.
func recordReviewedDecision(ctx context.Context, rows DecisionRows, decision core.Decision, author core.DecisionParty) (core.Decision, error) {
	decision, err := prepareDecision(decision, author)
	if err != nil {
		return core.Decision{}, err
	}
	if decision.ID, err = rows.NextDecisionID(); err != nil {
		return core.Decision{}, err
	}
	if err = CheckDecisionRequirements(rows, decision); err != nil {
		return core.Decision{}, err
	}
	if decision, err = writeNewDecision(rows, decision); err != nil {
		return core.Decision{}, err
	}
	actor, now := ActorFromContext(ctx).ID, decisionNow()
	if author == core.DecisionFactory {
		decision.OwnerKind, decision.AdoptedBy, decision.AdoptedAt = core.DecisionHuman, actor, now
		if err = rows.AppendDecisionEvent(DecisionAdoptedEvent, decisionEventPayload(decision, map[string]any{"adopted_by": actor})); err != nil {
			return core.Decision{}, err
		}
	}
	decision.Status, decision.Lifecycle, decision.ConfirmedBy, decision.ConfirmedAt = core.DecisionConfirmed, core.DecisionActive, actor, now
	if err = rows.SaveDecision(decision); err != nil {
		return core.Decision{}, err
	}
	if err = rows.AppendDecisionEvent("decision.confirmed", map[string]any{"workspace_id": decision.Workspace, "decision_id": decision.ID, "confirmed_by": actor, "supersedes": ""}); err != nil {
		return core.Decision{}, err
	}
	return decision, rows.RecomputeSweep(decision)
}

// insertFactoryDecision takes its locks in the order of a person's proposal: the
// number, the replaced decision, then the requirements. Another order could
// leave the two writers waiting for each other.
func insertFactoryDecision(rows DecisionRows, decision core.Decision) (core.Decision, error) {
	id, err := rows.NextDecisionID()
	if err != nil {
		return core.Decision{}, err
	}
	decision.ID = id
	if err = checkFactoryDecision(rows, decision); err != nil {
		return core.Decision{}, err
	}
	return writeNewDecision(rows, decision)
}

func checkFactoryDecision(rows DecisionRows, decision core.Decision) error {
	if decision.Supersedes != "" {
		prior, err := rows.LockDecision(decision.Supersedes)
		if err != nil {
			return err
		}
		if err = factoryReplacementRefusal(prior); err != nil {
			return err
		}
	}
	return CheckDecisionRequirements(rows, decision)
}

func writeNewDecision(rows DecisionRows, decision core.Decision) (core.Decision, error) {
	decision.CreatedAt = decisionNow()
	decision, err := rows.InsertDecision(decision)
	if err != nil {
		return core.Decision{}, err
	}
	return decision, rows.AppendDecisionEvent("decision.proposed", DecisionProposedPayload(decision.Workspace, decision))
}

// factoryReplacementRefusal lets the factory replace only a decision that is
// in effect and that the factory still owns.
func factoryReplacementRefusal(prior core.Decision) error {
	if !prior.IsActive() {
		return fmt.Errorf("%w: %s is no longer confirmed", ErrDecisionSupersessionConflict, prior.ID)
	}
	if prior.OwnerKind != core.DecisionFactory {
		return fmt.Errorf("%w: a person must decide whether to replace %s", ErrDecisionHumanOwned, prior.ID)
	}
	return nil
}

func decisionTexts(d core.Decision) []string {
	return []string{d.Statement, d.Context, d.AlternativesRejected, d.Summary, d.TargetState, d.TransitionRules, d.RollbackPlan}
}

func decisionSize(d core.Decision) int {
	size := 0
	for _, text := range slices.Concat(decisionTexts(d), d.RequirementIDs) {
		size += len(text)
	}
	for _, scope := range d.Governs {
		for _, glob := range scope.Paths {
			size += len(scope.Repository) + len(glob)
		}
	}
	return size
}

func sameDecisionContent(a, b core.Decision) bool {
	if a.OriginTaskID != b.OriginTaskID || a.Supersedes != b.Supersedes || a.Kind != b.Kind {
		return false
	}
	return slices.Equal(decisionTexts(a), decisionTexts(b)) && slices.Equal(a.RequirementIDs, b.RequirementIDs) &&
		slices.EqualFunc(a.Governs, b.Governs, func(x, y core.GovernedScope) bool {
			return x.Repository == y.Repository && slices.Equal(x.Paths, y.Paths)
		})
}

func activateDecision(ctx context.Context, rows DecisionRows, decision core.Decision, cause string) (core.Decision, error) {
	if decision.Supersedes != "" {
		prior, err := rows.LockDecision(decision.Supersedes)
		if err != nil {
			return core.Decision{}, err
		}
		if err = factoryReplacementRefusal(prior); err != nil {
			return core.Decision{}, err
		}
		prior.Status, prior.Lifecycle, prior.SupersededBy = core.DecisionSuperseded, core.DecisionLapsed, decision.ID
		if err = rows.SaveDecision(prior); err != nil {
			return core.Decision{}, err
		}
	}
	decision.Status, decision.Lifecycle = core.DecisionConfirmed, core.DecisionActive
	decision.ConfirmedBy, decision.ConfirmedAt = ActorFromContext(ctx).ID, decisionNow()
	if err := rows.SaveDecision(decision); err != nil {
		return core.Decision{}, err
	}
	if err := rows.AppendDecisionEvent(DecisionActivatedEvent, decisionEventPayload(decision, map[string]any{"supersedes": decision.Supersedes, "cause": cause})); err != nil {
		return core.Decision{}, err
	}
	return decision, rows.RecomputeSweep(decision)
}

// ReviewedMerge reports whether a completing command follows a passed review:
// the merge of an approved task, or a merge at the approval gate. An observed
// merge of a task still in work or in review has no passed review.
func ReviewedMerge(state core.TaskState, gate core.GateKind, command core.TaskCommand) bool {
	switch command {
	case core.TaskMergeConfirm, core.TaskInterventionMerge:
		return true
	}
	return state == core.TaskApproved || (state == core.TaskAwaiting && gate == core.GateKindMergeApproval)
}

// BlockedDecision is one decision that keeps its task from merging.
type BlockedDecision struct {
	ID string
	// Adoptable is true when a person's adoption clears the refusal. A
	// dismissal always clears it.
	Adoptable bool
	Err       error
}

// TaskDecisionsBlockedError names every decision that keeps a task from merging,
// so a person can answer all of them at once.
type TaskDecisionsBlockedError struct{ Blocked []BlockedDecision }

func (e *TaskDecisionsBlockedError) Error() string {
	texts := make([]string, len(e.Blocked))
	for i, blocked := range e.Blocked {
		texts[i] = blocked.Err.Error()
	}
	return strings.Join(texts, "; ")
}

func (e *TaskDecisionsBlockedError) Unwrap() []error {
	errs := make([]error, len(e.Blocked))
	for i, blocked := range e.Blocked {
		errs[i] = blocked.Err
	}
	return errs
}

// taskDecisionMergeRefusal names each decision that cannot take effect with its
// task's merge. A person's adoption answers the mode, a safety stop and
// a narrowed permission. It never answers a missing review. Dismissing the
// decision clears every refusal.
func taskDecisionMergeRefusal(ctx context.Context, taskID string, state TaskDecisionState, reviewed bool, read func(id string) (core.Decision, error)) error {
	var blocked []BlockedDecision
	replaced := map[string]string{}
	for _, decision := range state.Pending {
		adoptable, refusal, err := pendingDecisionRefusal(ctx, taskID, state, decision, reviewed, replaced, read)
		if err != nil {
			return err
		}
		if refusal != nil {
			blocked = append(blocked, BlockedDecision{ID: decision.ID, Adoptable: adoptable, Err: refusal})
		}
	}
	if len(blocked) == 0 {
		return nil
	}
	return &TaskDecisionsBlockedError{Blocked: blocked}
}

// pendingDecisionRefusal keeps a refusal apart from an error of a read, which
// says nothing about the decision. The refusals that only a dismissal clears
// come first, so nobody adopts a decision that still could not merge.
func pendingDecisionRefusal(ctx context.Context, taskID string, state TaskDecisionState, decision core.Decision, reviewed bool, replaced map[string]string, read func(id string) (core.Decision, error)) (adoptable bool, refusal, err error) {
	if !reviewed || !slices.Contains(state.Reviewed, decision.ID) {
		return false, fmt.Errorf("%w: dismiss decision %s, or let a review judge it, before the merge", ErrDecisionReview, decision.ID), nil
	}
	if decision.Supersedes != "" {
		if other := replaced[decision.Supersedes]; other != "" {
			return false, fmt.Errorf("%w: decisions %s and %s both replace %s", ErrDecisionSupersessionConflict, other, decision.ID, decision.Supersedes), nil
		}
		replaced[decision.Supersedes] = decision.ID
		prior, err := read(decision.Supersedes)
		if err != nil {
			return false, nil, err
		}
		if refusal = factoryReplacementRefusal(prior); refusal != nil {
			refusal = state.replacementQuestion(ctx, taskID, decision, refusal)
			if !IsTaskDecisionRefusal(refusal) {
				return false, nil, refusal
			}
			return false, fmt.Errorf("decision %s must be dismissed before the merge: %w", decision.ID, refusal), nil
		}
	}
	if decision.OwnerKind != core.DecisionFactory {
		return false, nil, nil
	}
	if slices.Contains(state.ConfirmationRequired, decision.ID) {
		return true, fmt.Errorf("%w: a person narrowed the decision mode after the factory recorded decision %s; adopt or dismiss it before the merge", ErrDecisionAuthority, decision.ID), nil
	}
	if refusal = state.refusal(ctx, taskID, decision); refusal != nil && !errors.Is(refusal, ErrDecisionAuthority) {
		return false, nil, refusal
	}
	if refusal != nil {
		refusal = fmt.Errorf("decision %s must be adopted or dismissed before the merge: %w", decision.ID, refusal)
	}
	return true, refusal, nil
}

// RequireNarrowedConfirmations marks each pending decision that the present mode
// of its task no longer permits. A mode change calls it for the workspace, and a
// crate move for its one task, in the transaction that changed the mode.
func RequireNarrowedConfirmations(ctx context.Context, rows DecisionRows, taskID string) error {
	pending, err := rows.PendingFactoryOwned(taskID)
	if err != nil {
		return err
	}
	states := map[string]TaskDecisionState{}
	for _, decision := range pending {
		state, known := states[decision.OriginTaskID]
		if !known {
			if state, err = rows.DecisionState(decision.OriginTaskID); err != nil {
				return err
			}
			states[decision.OriginTaskID] = state
		}
		if state.Modes.ModePermits(decision.Kind) || slices.Contains(state.ConfirmationRequired, decision.ID) {
			continue
		}
		actor := ActorFromContext(ctx).ID
		if err = rows.RequireConfirmation(decision, actor, decisionNow()); err != nil {
			return err
		}
		if err = rows.AppendDecisionEvent(DecisionConfirmationEvent, decisionEventPayload(decision, map[string]any{"kind": decision.Kind, "effective_mode": state.Modes.Effective(), "required_by": actor})); err != nil {
			return err
		}
	}
	return nil
}

// ValidateDecisionCoverage requires a verdict to judge exactly the pending
// decisions of its task. A stale or cut list is refused, so the reviewer reads
// the order again. An approval accepts every one of them.
func ValidateDecisionCoverage(coverage []core.DecisionCoverage, verdict string, pending []core.Decision) error {
	judged := map[string]bool{}
	for _, item := range coverage {
		if strings.TrimSpace(item.Summary) == "" {
			return refuseCoverage("decision_coverage_summary", "Give a summary for each decision in decision_coverage.", "review decision_coverage for %s has no summary", item.DecisionID)
		}
		if item.Judgment != core.DecisionAccepted && item.Judgment != core.DecisionRejected {
			return refuseCoverage("decision_coverage_judgment", "Set each judgment to accepted or rejected.", "review decision_coverage for %s has judgment %q", item.DecisionID, item.Judgment)
		}
		if judged[item.DecisionID] {
			return refuseCoverage("decision_coverage_repeated", "Judge each decision once in decision_coverage.", "review decision_coverage names %s twice", item.DecisionID)
		}
		judged[item.DecisionID] = true
		if verdict == "approve" && item.Judgment == core.DecisionRejected {
			return refuseCoverage("decision_coverage_blocks_approval", "Request changes with a finding that names the rejected decision.", "review decision_coverage blocks approve: %s is rejected", item.DecisionID)
		}
	}
	var missing []string
	for _, decision := range pending {
		if !judged[decision.ID] {
			missing = append(missing, decision.ID)
		}
		delete(judged, decision.ID)
	}
	if len(missing) > 0 {
		return refuseCoverage("decision_coverage_missing", "Read the order again, and judge each pending decision in decision_coverage.", "review decision_coverage does not judge pending decisions %s", strings.Join(missing, ", "))
	}
	for id := range judged {
		return refuseCoverage("decision_coverage_unknown", "Read the order again, and judge only its pending decisions.", "review decision_coverage names %s, which is not a pending decision of this task", id)
	}
	return nil
}

// EffectiveDecisionReviews returns the decisions that every approval of the
// task's latest review round judged. A seat answers with its own verdict in that
// round, or with the earlier verdict whose approval the round carried. An
// approval of an older round that the latest one did not carry counts for
// nothing, and so does a round in which a seat asked for changes or gave no
// evidence.
func EffectiveDecisionReviews(rounds []ReviewRoundSeats, reviews []DecisionReview) []string {
	if len(rounds) == 0 {
		return nil
	}
	latest := rounds[0]
	for _, round := range rounds {
		if round.ReviewRound > latest.ReviewRound {
			latest = round
		}
	}
	bySeat := map[int]DecisionReview{}
	head := ""
	for _, review := range reviews {
		if review.Round != latest.ReviewRound {
			continue
		}
		if head == "" {
			head = review.HeadSHA
		}
		if !review.Approved || review.HeadSHA == "" || review.HeadSHA != head {
			return nil
		}
		bySeat[review.Seat] = review
	}
	for _, carried := range latest.CarriedSeats {
		index := slices.IndexFunc(reviews, func(review DecisionReview) bool {
			return review.Approved && review.Seat == carried.SeatIndex && review.WorkOrderID == carried.ReviewWorkOrderID && review.HeadSHA == carried.ApprovedHeadSHA
		})
		if index >= 0 {
			bySeat[carried.SeatIndex] = reviews[index]
		}
	}
	for seat := 1; seat <= latest.SeatCount; seat++ {
		if _, answered := bySeat[seat]; !answered {
			return nil
		}
	}
	judged, seats := map[string]int{}, len(bySeat)
	for _, review := range bySeat {
		for _, id := range review.DecisionIDs {
			judged[id]++
		}
	}
	var ids []string
	for id, count := range judged {
		if count == seats {
			ids = append(ids, id)
		}
	}
	core.SortDecisionIDs(ids)
	return ids
}

// decisionReviewOf is the stored form of a verdict's coverage. covering is the
// verdict that counts for later rounds.
func decisionReviewOf(decision core.ReviewDecision, covering string) DecisionReview {
	head := decision.ReviewedCommitSHA
	if head == "" {
		head = decision.HeadSHA
	}
	review := DecisionReview{TaskID: decision.TaskID, Round: decision.ReviewRound, Seat: decision.ReviewSeat, HeadSHA: head,
		WorkOrderID: decision.ReviewWorkOrderID, Approved: covering == "approve", At: decisionNow()}
	for _, item := range decision.DecisionCoverage {
		review.DecisionIDs = append(review.DecisionIDs, item.DecisionID)
	}
	return review
}

// RecordVerdictDecisions stores what an accepted verdict judged.
func RecordVerdictDecisions(rows DecisionRows, decision core.ReviewDecision, covering string) error {
	if len(decision.DecisionCoverage) == 0 {
		return nil
	}
	return rows.RecordDecisionReview(decisionReviewOf(decision, covering))
}

// CheckTaskDecisionsMerge refuses a merge whose pending decisions cannot take
// effect. The merge act calls it before it asks the forge, because the forge
// merge cannot be undone when the task's own transition is refused later.
//
// It judges the review as the settlement will. A task still in work can also
// reach a merge, on the evidence of an earlier review, and its completion does
// not count as a reviewed merge.
func CheckTaskDecisionsMerge(ctx context.Context, st interface {
	ListTaskPendingDecisions(context.Context, string) ([]core.Decision, error)
	GetTaskDecisionState(context.Context, string) (TaskDecisionState, error)
	GetDecision(context.Context, string) (core.Decision, error)
}, task core.Task) error {
	pending, err := st.ListTaskPendingDecisions(ctx, task.ID)
	if err != nil || len(pending) == 0 {
		return err
	}
	state, err := st.GetTaskDecisionState(ctx, task.ID)
	if err != nil {
		return err
	}
	reviewed := ReviewedMerge(task.State, task.GateKind, core.TaskMergeRecover)
	return taskDecisionMergeRefusal(ctx, task.ID, state, reviewed, func(id string) (core.Decision, error) { return st.GetDecision(ctx, id) })
}

// IsTaskDecisionRefusal reports a merge that waits for a person's act on one of
// the task's decisions.
func IsTaskDecisionRefusal(err error) bool {
	return errors.Is(err, ErrDecisionAuthority) || errors.Is(err, ErrDecisionReview) || errors.Is(err, ErrDecisionHumanOwned) || errors.Is(err, ErrDecisionSupersessionConflict)
}

// SettleTaskDecisions ends the wait of a task's pending decisions in the
// transaction that ends the task. A merge puts them into effect, and every
// other close lets them lapse. The task association decides, so an adopted
// decision settles too. A settled decision is no longer pending, so a replay
// finds nothing to do.
func SettleTaskDecisions(ctx context.Context, rows DecisionRows, taskID string, state core.TaskState, reviewed bool) error {
	pending, err := rows.TaskPending(taskID)
	if err != nil || len(pending) == 0 {
		return err
	}
	if state == core.TaskMerged {
		live, err := rows.DecisionState(taskID)
		if err != nil {
			return err
		}
		live.Pending = pending
		if err = taskDecisionMergeRefusal(ctx, taskID, live, reviewed, rows.LockDecision); err != nil {
			return err
		}
		for _, decision := range pending {
			if _, err = activateDecision(ctx, rows, decision, "task_merged"); err != nil {
				return err
			}
		}
		return nil
	}
	for _, decision := range pending {
		decision.Status, decision.Lifecycle = core.DecisionDismissed, core.DecisionLapsed
		decision.DismissedBy, decision.DismissedAt = ActorFromContext(ctx).ID, decisionNow()
		if err = rows.SaveDecision(decision); err != nil {
			return err
		}
		if err = rows.AppendDecisionEvent(DecisionLapsedEvent, decisionEventPayload(decision, map[string]any{"cause": "task_closed"})); err != nil {
			return err
		}
	}
	return nil
}

// EncodeDecisionLinks returns the JSON arrays that both databases store.
func EncodeDecisionLinks(decision core.Decision) (requirementIDs, governs []byte) {
	requirementIDs, governs = []byte("[]"), []byte("[]")
	if len(decision.RequirementIDs) > 0 {
		requirementIDs = core.JSONPayload(decision.RequirementIDs)
	}
	if len(decision.Governs) > 0 {
		governs = core.JSONPayload(decision.Governs)
	}
	return requirementIDs, governs
}

// DecodeDecisionLinks reads the stored arrays. An empty array reads as no link,
// as the in-memory store keeps it.
func DecodeDecisionLinks(decision *core.Decision, requirementIDs, governs []byte) error {
	if err := json.Unmarshal(requirementIDs, &decision.RequirementIDs); err != nil {
		return fmt.Errorf("decode the requirements of decision %s: %w", decision.ID, err)
	}
	if err := json.Unmarshal(governs, &decision.Governs); err != nil {
		return fmt.Errorf("decode the code paths of decision %s: %w", decision.ID, err)
	}
	if len(decision.RequirementIDs) == 0 {
		decision.RequirementIDs = nil
	}
	if len(decision.Governs) == 0 {
		decision.Governs = nil
	}
	return nil
}
