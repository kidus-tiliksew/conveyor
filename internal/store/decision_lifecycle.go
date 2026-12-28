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
)

var (
	// ErrDecisionInvalid refuses a decision whose fields or links are wrong.
	ErrDecisionInvalid = errors.New("invalid decision")
	// ErrDecisionAuthority refuses a decision that needs a person, because the
	// effective mode or a safety stop withholds it from the factory.
	ErrDecisionAuthority = errors.New("the decision needs a person")
	// ErrDecisionHumanOwned refuses a factory replacement of a decision that a
	// person owns.
	ErrDecisionHumanOwned = errors.New("a person owns the decision")
	// ErrDecisionAdoption refuses an adoption that the decision's state rules
	// out.
	ErrDecisionAdoption = errors.New("the decision cannot be adopted")
)

// Decision events beside the proposal, confirmation and dismissal events.
const (
	DecisionAdoptedEvent   = "decision.adopted"
	DecisionActivatedEvent = "decision.activated"
	DecisionLapsedEvent    = "decision.lapsed"
)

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
func DecisionReplaceLockKey(decisionID string) string { return "decision-replace/" + decisionID }

// WithTaskDecisionReplacements runs fn, a task's whole merge act, while it holds
// the lock of each decision that the task replaces. The caller holds the task's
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
	if len(replaced) == 0 {
		return fn(ctx)
	}
	// One order for every caller keeps two merges from waiting for each other.
	core.SortDecisionIDs(replaced)
	return st.WithDecisionReplaceLocks(ctx, taskID, slices.Compact(replaced), fn)
}

// NestDecisionReplaceLocks takes the lock of each decision in order with lock,
// for a store whose nested locks share one session.
func NestDecisionReplaceLocks(ctx context.Context, lock func(context.Context, string, func(context.Context) error) error, decisionIDs []string, fn func(context.Context) error) error {
	if len(decisionIDs) == 0 {
		return fn(ctx)
	}
	return lock(ctx, DecisionReplaceLockKey(decisionIDs[0]), func(ctx context.Context) error {
		return NestDecisionReplaceLocks(ctx, lock, decisionIDs[1:], fn)
	})
}

// factoryDecisionRefusal judges one factory decision. Without a source the
// zero policy applies, and that policy permits nothing.
func factoryDecisionRefusal(ctx context.Context, taskID string, decision core.Decision) error {
	var policy core.DecisionPolicy
	if source, _ := ctx.Value(decisionPolicyKey{}).(DecisionPolicySource); source != nil {
		var err error
		if policy, err = source(ctx, taskID, decision.Clone()); err != nil {
			return fmt.Errorf("read the decision policy: %w", err)
		}
	}
	if reason := policy.Refusal(decision.Kind); reason != "" {
		return fmt.Errorf("%w: %s", ErrDecisionAuthority, reason)
	}
	return nil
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

// CheckDecisionRepositories refuses a code path in a repository that the bound
// workspace does not have.
func CheckDecisionRepositories(ctx context.Context, source interface {
	WorkspaceConfig(context.Context) (config.VersionedDocument, error)
}, decision core.Decision) error {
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
	AppendDecisionEvent(kind string, payload any) error
	RecomputeSweep(decision core.Decision) error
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
	if _, err := RequireActor(ctx); err != nil {
		return core.Decision{}, err
	}
	if err := taskDecisionClaimRefusal(ctx, request, order, time.Now()); err != nil {
		return core.Decision{}, err
	}
	if err := factoryDecisionRefusal(ctx, request.TaskID, decision); err != nil {
		return core.Decision{}, err
	}
	pending, err := rows.TaskPending(request.TaskID)
	if err != nil {
		return core.Decision{}, err
	}
	for _, prior := range pending {
		if sameDecisionContent(prior, decision) {
			return prior, nil
		}
		if decision.Supersedes != "" && prior.Supersedes == decision.Supersedes {
			return core.Decision{}, fmt.Errorf("%w: decision %s of this task already replaces %s", ErrDecisionSupersessionConflict, prior.ID, decision.Supersedes)
		}
	}
	return insertFactoryDecision(rows, decision)
}

// ActivateUnderReplaceLock runs activate, the whole transaction of an initial
// choice, while it holds the lock of the decision that the choice replaces. It
// takes the lock before the transaction, as an adoption does.
func ActivateUnderReplaceLock(ctx context.Context, lock func(context.Context, string, func(context.Context) error) error, decision core.Decision, activate func(context.Context) (core.Decision, error)) (core.Decision, error) {
	if decision.Supersedes == "" {
		return activate(ctx)
	}
	var active core.Decision
	err := lock(ctx, DecisionReplaceLockKey(decision.Supersedes), func(ctx context.Context) (err error) {
		active, err = activate(ctx)
		return err
	})
	return active, err
}

// ActivateInitialDecision stores a permitted initial choice and puts it into
// effect. Only the server's Build start calls it. A repeated start returns the
// stored decision in its present state, so it never revives a replaced one.
func ActivateInitialDecision(ctx context.Context, rows DecisionRows, decision core.Decision) (core.Decision, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Decision{}, err
	}
	if err := factoryDecisionRefusal(ctx, decision.OriginTaskID, decision); err != nil {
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

// insertFactoryDecision takes its locks in the order of a person's proposal: the
// number, the replaced decision, then the requirements. Another order could
// leave the two writers waiting for each other.
func insertFactoryDecision(rows DecisionRows, decision core.Decision) (core.Decision, error) {
	id, err := rows.NextDecisionID()
	if err != nil {
		return core.Decision{}, err
	}
	decision.ID = id
	if decision.Supersedes != "" {
		prior, err := rows.LockDecision(decision.Supersedes)
		if err != nil {
			return core.Decision{}, err
		}
		if err = factoryReplacementRefusal(prior); err != nil {
			return core.Decision{}, err
		}
	}
	if err = CheckDecisionRequirements(rows, decision); err != nil {
		return core.Decision{}, err
	}
	decision.CreatedAt = decisionNow()
	decision, err = rows.InsertDecision(decision)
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

func sameDecisionContent(a, b core.Decision) bool {
	if a.OriginTaskID != b.OriginTaskID || a.Supersedes != b.Supersedes || a.Kind != b.Kind {
		return false
	}
	texts := func(d core.Decision) []string {
		return []string{d.Statement, d.Context, d.AlternativesRejected, d.Summary, d.TargetState, d.TransitionRules, d.RollbackPlan}
	}
	return slices.Equal(texts(a), texts(b)) && slices.Equal(a.RequirementIDs, b.RequirementIDs) &&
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

// taskDecisionMergeRefusal names the first decision that cannot take effect
// with its task's merge. A person who adopted the decision has confirmed it, so
// neither the mode nor the review state is asked again. Dismissing it is the
// person's other way to clear the refusal.
func taskDecisionMergeRefusal(ctx context.Context, taskID string, pending []core.Decision, reviewed bool, read func(id string) (core.Decision, error)) error {
	replaced := map[string]string{}
	for _, decision := range pending {
		if decision.OwnerKind == core.DecisionFactory {
			if !reviewed {
				return fmt.Errorf("%w: decision %s merged without a passed review; adopt or dismiss it", ErrDecisionAuthority, decision.ID)
			}
			if err := factoryDecisionRefusal(ctx, taskID, decision); err != nil {
				return fmt.Errorf("decision %s must be adopted or dismissed before the merge: %w", decision.ID, err)
			}
		}
		if decision.Supersedes == "" {
			continue
		}
		if other := replaced[decision.Supersedes]; other != "" {
			return fmt.Errorf("%w: decisions %s and %s both replace %s", ErrDecisionSupersessionConflict, other, decision.ID, decision.Supersedes)
		}
		replaced[decision.Supersedes] = decision.ID
		prior, err := read(decision.Supersedes)
		if err != nil {
			return err
		}
		if err = factoryReplacementRefusal(prior); err != nil {
			return fmt.Errorf("decision %s must be dismissed before the merge: %w", decision.ID, err)
		}
	}
	return nil
}

// CheckTaskDecisionsMerge refuses a merge whose pending decisions cannot take
// effect. The merge act calls it before it asks the forge, because the forge
// merge cannot be undone when the task's own transition is refused later.
func CheckTaskDecisionsMerge(ctx context.Context, st interface {
	ListTaskPendingDecisions(context.Context, string) ([]core.Decision, error)
	GetDecision(context.Context, string) (core.Decision, error)
}, taskID string) error {
	pending, err := st.ListTaskPendingDecisions(ctx, taskID)
	if err != nil {
		return err
	}
	return taskDecisionMergeRefusal(ctx, taskID, pending, true, func(id string) (core.Decision, error) { return st.GetDecision(ctx, id) })
}

// IsTaskDecisionRefusal reports a merge that waits for a person's act on one of
// the task's decisions.
func IsTaskDecisionRefusal(err error) bool {
	return errors.Is(err, ErrDecisionAuthority) || errors.Is(err, ErrDecisionHumanOwned) || errors.Is(err, ErrDecisionSupersessionConflict)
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
		if err = taskDecisionMergeRefusal(ctx, taskID, pending, reviewed, rows.LockDecision); err != nil {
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
