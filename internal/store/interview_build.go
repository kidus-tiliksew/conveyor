package store

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/gitx"
)

// InterviewBuiltEvent records the one Build of an interview. It holds the IDs
// that the Build created and no other content of the draft.
const InterviewBuiltEvent = "interview.built"

var (
	// ErrInterviewBuildStale refuses a Build whose review is no longer what a
	// read shows. Nothing was written.
	ErrInterviewBuildStale = errors.New("the interview or the workspace changed after this review was read")
	// ErrInterviewBuilt refuses another Build, and every save, of an interview
	// that was built.
	ErrInterviewBuilt = errors.New("the interview was already built")
	// ErrInterviewBuildActor refuses a Build by anyone but a person who can
	// confirm documents and create tasks in the workspace now.
	ErrInterviewBuildActor = errors.New("only a person who can confirm documents and create tasks can build an interview")
)

// InterviewBuildCapabilities are what Build needs together: it confirms
// requirements and decisions, can set a decision mode, and files tasks.
var InterviewBuildCapabilities = []core.Capability{core.CapabilityConfirmDocuments, core.CapabilityCreateTasks}

// InterviewBuildProblem names one reason why a draft cannot be built as it is.
type InterviewBuildProblem struct {
	// LocalID is the draft item with the problem, or empty for the whole draft.
	LocalID string `json:"local_id"`
	Message string `json:"message"`
}

// InterviewBuildInvalidError refuses a Build request or its draft. Nothing was
// written.
type InterviewBuildInvalidError struct {
	Code     string
	Message  string
	Problems []InterviewBuildProblem
}

func (e *InterviewBuildInvalidError) Error() string { return e.Message }

// The codes of an InterviewBuildInvalidError.
const (
	InterviewBuildBadReferences  = "invalid_references"
	InterviewBuildBadMode        = "invalid_mode"
	InterviewBuildNotReady       = "interview_not_ready"
	InterviewBuildDecisionReview = "decision_needs_person"
)

// InterviewBuildRequirement is one requirement exactly as Build confirms it.
type InterviewBuildRequirement struct {
	Ref                 string                      `json:"ref"`
	LocalID             string                      `json:"local_id"`
	RequirementID       string                      `json:"requirement_id"`
	ParentRequirementID string                      `json:"parent_requirement_id"`
	Title               string                      `json:"title"`
	Content             string                      `json:"content"`
	Statements          []core.RequirementStatement `json:"statements"`
}

// InterviewBuildPermission says whether the factory can make a decision by
// itself under one mode. Question is what a person answers when it cannot.
type InterviewBuildPermission struct {
	FactoryCanDecide bool   `json:"factory_can_decide"`
	Reason           string `json:"reason"`
	Question         string `json:"question"`
}

// InterviewBuildDecision is one decision exactly as Build records it.
type InterviewBuildDecision struct {
	Ref                  string             `json:"ref"`
	LocalID              string             `json:"local_id"`
	AuthorKind           core.DecisionParty `json:"author_kind"`
	Kind                 core.DecisionKind  `json:"kind"`
	Statement            string             `json:"statement"`
	Summary              string             `json:"summary"`
	Context              string             `json:"context"`
	AlternativesRejected string             `json:"alternatives_rejected"`
	TargetState          string             `json:"target_state"`
	TransitionRules      string             `json:"transition_rules"`
	RollbackPlan         string             `json:"rollback_plan"`
	RequirementIDs       []string           `json:"requirement_ids"`
	// NotStated lists what the draft leaves out. The factory cannot make a
	// decision with a gap.
	NotStated []string `json:"not_stated"`
	// Inherited applies when Build sets no mode, and Proposed when it sets the
	// proposed one.
	Inherited InterviewBuildPermission  `json:"inherited"`
	Proposed  *InterviewBuildPermission `json:"proposed"`

	decision core.Decision
}

// InterviewBuildTask is one initial task. Its approvals follow from the mode.
type InterviewBuildTask struct {
	LocalID        string                `json:"local_id"`
	Title          string                `json:"title"`
	Body           string                `json:"body"`
	Repository     string                `json:"repository"`
	RequirementIDs []string              `json:"requirement_ids"`
	Inherited      TaskApprovalDefaults  `json:"inherited"`
	Proposed       *TaskApprovalDefaults `json:"proposed"`
}

// InterviewBuildMode is a mode that can apply to the Build. CrateName names the
// crate that a crate mode creates.
type InterviewBuildMode struct {
	Mode      core.DecisionMode       `json:"mode"`
	Scope     core.InterviewModeScope `json:"scope"`
	CrateName string                  `json:"crate_name"`
}

// InterviewBuildReview is everything that one Build would do. Equal inputs give
// an equal review, so its digest binds a Build to what a person saw.
type InterviewBuildReview struct {
	InterviewID  string `json:"interview_id"`
	WorkspaceID  string `json:"workspace_id"`
	Revision     int64  `json:"revision"`
	ReviewDigest string `json:"review_digest"`
	// ConfigVersion binds the workspace's repositories, approvals and risk
	// policy, which the filed tasks freeze.
	ConfigVersion int64                       `json:"config_version"`
	InheritedMode core.DecisionMode           `json:"inherited_mode"`
	ProposedMode  *InterviewBuildMode         `json:"proposed_mode"`
	Requirements  []InterviewBuildRequirement `json:"requirements"`
	Decisions     []InterviewBuildDecision    `json:"decisions"`
	Tasks         []InterviewBuildTask        `json:"tasks"`
	// Problems is empty when the draft can be built.
	Problems []InterviewBuildProblem `json:"problems"`
}

// InterviewBuildAuthority is the live workspace state that a review depends on.
// Settings is the runtime configuration of version ConfigVersion.
type InterviewBuildAuthority struct {
	ConfigVersion int64
	Settings      *config.Config
	WorkspaceMode core.DecisionMode
}

// ReviewInterviewBuild shows what a Build of the saved revision would do.
func ReviewInterviewBuild(interview core.Interview, authority InterviewBuildAuthority) (InterviewBuildReview, error) {
	review := InterviewBuildReview{
		InterviewID: interview.ID, WorkspaceID: interview.WorkspaceID, Revision: interview.Revision, ConfigVersion: authority.ConfigVersion,
		InheritedMode: core.DecisionModes{Workspace: authority.WorkspaceMode}.Effective(),
		Requirements:  []InterviewBuildRequirement{}, Decisions: []InterviewBuildDecision{}, Tasks: []InterviewBuildTask{}, Problems: []InterviewBuildProblem{},
	}
	problem := func(localID, format string, args ...any) {
		review.Problems = append(review.Problems, InterviewBuildProblem{LocalID: localID, Message: fmt.Sprintf(format, args...)})
	}
	mapped := interview.CorpusRequirements()
	if len(mapped) == 0 {
		problem("", "The draft has no requirement.")
	}
	for _, requirement := range mapped {
		version := core.RequirementVersion{Content: requirement.Prose, Statements: requirement.Statements, Origin: core.RequirementOriginOperator}
		if err := NormalizeRequirementVersionDocument(&version); err != nil {
			problem(requirement.LocalID, "The text cannot become a requirement document: %v.", err)
		}
		review.Requirements = append(review.Requirements, InterviewBuildRequirement{
			LocalID: requirement.LocalID, RequirementID: requirement.ID, ParentRequirementID: requirement.ParentID,
			Title: requirement.Title, Content: version.Content, Statements: version.Statements,
		})
	}
	repository := strings.TrimSpace(interview.State.Repository)
	switch {
	case repository == "":
		problem("", "The draft names no repository.")
	case authority.Settings == nil || !slices.Contains(authority.Settings.RepoNames(), repository):
		problem("", "The repository %q is not in this workspace.", repository)
	}
	if proposal := interview.State.ProposedMode; proposal != nil {
		review.ProposedMode = &InterviewBuildMode{Mode: proposal.Mode, Scope: proposal.Scope}
		if proposal.Scope == core.InterviewModeCrate && len(mapped) > 0 {
			review.ProposedMode.CrateName = mapped[0].Title
		}
	}
	corpus := interview.CorpusRequirementIDs()
	for _, draft := range interview.State.Decisions {
		decision, missing := draft.CorpusDecision(corpus)
		// The interview is the planning session of its decisions.
		decision.Origin, decision.OriginSessionID = core.DecisionOriginPlanning, interview.ID
		normalized, err := core.NormalizeDecision(decision)
		if err != nil {
			problem(draft.ID, "The decision is not complete: %v.", err)
		} else {
			decision = normalized
		}
		// The store keeps one record for equal content, and one record cannot have
		// two owners.
		if index := slices.IndexFunc(review.Decisions, func(other InterviewBuildDecision) bool { return sameDecisionContent(other.decision, decision) }); index >= 0 {
			problem(draft.ID, "The decision repeats the content of decision %q.", review.Decisions[index].LocalID)
		}
		// A draft without a recorded author came from an unknown client, and
		// nothing shows that a person wrote it.
		author := cmp.Or(interview.DecisionAuthors[draft.ID], core.DecisionFactory)
		item := InterviewBuildDecision{
			LocalID: draft.ID, AuthorKind: author, Kind: decision.Kind, Statement: decision.Statement, Summary: decision.Summary, Context: decision.Context,
			AlternativesRejected: decision.AlternativesRejected, TargetState: decision.TargetState, TransitionRules: decision.TransitionRules, RollbackPlan: decision.RollbackPlan,
			RequirementIDs: append([]string{}, decision.RequirementIDs...), NotStated: append([]string{}, missing...), decision: decision,
			Inherited: interviewDecisionPermission(decision, author, missing, repository, review.InheritedMode),
		}
		if review.ProposedMode != nil {
			proposed := interviewDecisionPermission(decision, author, missing, repository, review.ProposedMode.Mode)
			item.Proposed = &proposed
		}
		review.Decisions = append(review.Decisions, item)
	}
	tasks := interview.CorpusTasks(mapped)
	if len(tasks) > core.InterviewBuildMaxTasks {
		problem("", "The draft has %d top requirements, and one Build files at most %d tasks.", len(tasks), core.InterviewBuildMaxTasks)
	}
	for _, task := range tasks {
		if len(task.Body) > core.InterviewBuildTaskMaxBytes {
			problem(task.LocalID, "The task for this requirement needs a description of %d bytes, and the limit is %d.", len(task.Body), core.InterviewBuildTaskMaxBytes)
		}
		item := InterviewBuildTask{
			LocalID: task.LocalID, Title: task.Title, Body: task.Body, Repository: repository, RequirementIDs: task.RequirementIDs,
			Inherited: TaskApprovalDefaultsFor(authority.Settings, review.InheritedMode),
		}
		if review.ProposedMode != nil {
			proposed := TaskApprovalDefaultsFor(authority.Settings, review.ProposedMode.Mode)
			item.Proposed = &proposed
		}
		review.Tasks = append(review.Tasks, item)
	}
	return review, review.seal()
}

func interviewDecisionPolicy(decision core.Decision, missing []string, repository string, mode core.DecisionMode) core.DecisionPolicy {
	policy := core.AssessDecisionSafety(decision, repository)
	policy.Modes = core.DecisionModes{Workspace: mode}
	if len(missing) > 0 {
		policy.SafetyAssessed, policy.SafetyGap = false, "the draft does not state "+strings.Join(missing, ", ")
	}
	return policy
}

func interviewDecisionPermission(decision core.Decision, author core.DecisionParty, missing []string, repository string, mode core.DecisionMode) InterviewBuildPermission {
	policy := interviewDecisionPolicy(decision, missing, repository, mode)
	reason := policy.Refusal(decision.Kind)
	if author == core.DecisionHuman {
		// The factory owns only what it wrote. An activation without this review
		// would replace the person's name in the record with the factory's.
		reason = "a person wrote the decision, so a person must take it as their own"
	}
	if reason == "" {
		return InterviewBuildPermission{FactoryCanDecide: true}
	}
	return InterviewBuildPermission{Reason: reason, Question: policy.Question(decision)}
}

// seal sets the reference of each item and then the digest of the whole.
func (r *InterviewBuildReview) seal() error {
	var err error
	digest := func(kind string, value any) string {
		raw, encodeErr := json.Marshal(value)
		err = errors.Join(err, encodeErr)
		sum := sha256.Sum256(append([]byte(kind+"\x00"+r.WorkspaceID+"\x00"+r.InterviewID+"\x00"), raw...))
		return hex.EncodeToString(sum[:])
	}
	for i := range r.Requirements {
		r.Requirements[i].Ref = digest("requirement", r.Requirements[i])
	}
	for i := range r.Decisions {
		r.Decisions[i].Ref = digest("decision", r.Decisions[i])
	}
	r.ReviewDigest = digest("review", *r)
	return err
}

// InterviewBuildRequest names exactly what a person reviewed. It carries no
// document text, so a caller cannot put other content in its place.
type InterviewBuildRequest struct {
	InterviewID      string   `json:"interview_id"`
	ExpectedRevision int64    `json:"expected_revision"`
	ReviewDigest     string   `json:"review_digest"`
	RequirementRefs  []string `json:"requirement_refs"`
	DecisionRefs     []string `json:"decision_refs"`
	// HumanReviewedDecisionIDs are the draft IDs of the decisions that the
	// person takes as their own. Every other decision must be one that the
	// factory wrote and can make.
	HumanReviewedDecisionIDs []string `json:"human_reviewed_decision_ids"`
	// Mode is the reviewed proposal when the person agreed to it. Nil sets none.
	Mode *core.InterviewModeProposal `json:"mode"`

	// UserID is the signed-in person. Settings is the runtime configuration that
	// the caller read after it read ConfigVersion. Trusted code sets all three.
	UserID        string         `json:"-"`
	ConfigVersion int64          `json:"-"`
	Settings      *config.Config `json:"-"`
}

// fingerprint is equal for two requests that ask for the same Build.
func (r InterviewBuildRequest) fingerprint() (string, error) {
	r.RequirementRefs = slices.Sorted(slices.Values(r.RequirementRefs))
	r.DecisionRefs = slices.Sorted(slices.Values(r.DecisionRefs))
	r.HumanReviewedDecisionIDs = slices.Sorted(slices.Values(r.HumanReviewedDecisionIDs))
	raw, err := json.Marshal(r)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), err
}

// InterviewBuiltRequirement names one confirmed requirement version.
type InterviewBuiltRequirement struct {
	LocalID       string `json:"local_id"`
	RequirementID string `json:"requirement_id"`
	Version       int    `json:"version"`
}

// InterviewBuiltDecision names one active decision and who wrote and owns it.
type InterviewBuiltDecision struct {
	LocalID    string             `json:"local_id"`
	DecisionID string             `json:"decision_id"`
	AuthorKind core.DecisionParty `json:"author_kind"`
	OwnerKind  core.DecisionParty `json:"owner_kind"`
}

// InterviewBuiltTask names one queued task.
type InterviewBuiltTask struct {
	LocalID string `json:"local_id"`
	TaskID  string `json:"task_id"`
}

// InterviewBuildResult is what one Build created. A repeated request returns it
// unchanged.
type InterviewBuildResult struct {
	InterviewID   string                      `json:"interview_id"`
	Revision      int64                       `json:"revision"`
	Requirements  []InterviewBuiltRequirement `json:"requirements"`
	Decisions     []InterviewBuiltDecision    `json:"decisions"`
	EffectiveMode core.DecisionMode           `json:"effective_mode"`
	ModeSource    DecisionModeSource          `json:"mode_source"`
	CrateID       string                      `json:"crate_id"`
	Tasks         []InterviewBuiltTask        `json:"tasks"`
	BuiltBy       string                      `json:"built_by"`
	BuiltAt       time.Time                   `json:"built_at"`
}

// InterviewBuildReceipt is the stored proof of an interview's one Build.
type InterviewBuildReceipt struct {
	InterviewID string
	Revision    int64
	Fingerprint string
	ActorID     string
	Result      InterviewBuildResult
	CreatedAt   time.Time
}

// InterviewBuildStore builds an interview once.
type InterviewBuildStore interface {
	// BuildInterview does everything that the reviewed Build shows, or nothing.
	// The same request again returns the first result with replayed true.
	BuildInterview(context.Context, InterviewBuildRequest) (result InterviewBuildResult, replayed bool, err error)
	// GetInterviewBuild returns ErrNotFound for an interview that was not built.
	GetInterviewBuild(ctx context.Context, interviewID string) (InterviewBuildResult, error)
}

// InterviewBuildRows is one backend's storage inside the single transaction, or
// on the staged copy, of a Build. The backend holds the workspace's policy,
// document and settings locks and the interview's lock before the first call.
type InterviewBuildRows interface {
	DecisionRows
	// Interview returns the locked draft.
	Interview() (core.Interview, error)
	// Receipt returns nil when the interview was not built.
	Receipt() (*InterviewBuildReceipt, error)
	// Role returns the person's present role in the live workspace, or an empty
	// role.
	Role(userID string) (core.WorkspaceRole, error)
	// Authority returns the present settings version and workspace mode.
	Authority() (version int64, mode core.DecisionMode, err error)
	CreateRequirement(core.Requirement, core.RequirementVersion) (core.RequirementVersion, error)
	ConfirmRequirement(id string, version int) error
	CreateCrate(CrateInput) (Crate, error)
	SetMode(DecisionModeTarget, core.DecisionMode) error
	CreateTask(context.Context, core.Task, TaskContextInput) error
	SaveReceipt(InterviewBuildReceipt) error
}

// PrepareInterviewBuild checks the caller before a backend opens a transaction.
func PrepareInterviewBuild(ctx context.Context, workspace string, request InterviewBuildRequest) error {
	actor, err := RequireActor(ctx)
	if err != nil {
		return err
	}
	if workspace == "" {
		return ErrWorkspaceRequired
	}
	if request.UserID == "" || actor.Role != core.ActorHuman || actor.ID != UserActorID(request.UserID) {
		return ErrInterviewBuildActor
	}
	return nil
}

type interviewBuildFaultKey struct{}

// WithInterviewBuildFault makes a Build fail after the named step. Tests use it
// to prove that a late failure leaves nothing behind.
func WithInterviewBuildFault(ctx context.Context, fault func(step string) error) context.Context {
	return context.WithValue(ctx, interviewBuildFaultKey{}, fault)
}

func interviewBuildFault(ctx context.Context, step string) error {
	if fault, _ := ctx.Value(interviewBuildFaultKey{}).(func(string) error); fault != nil {
		return fault(step)
	}
	return nil
}

// BuildInterview runs one Build over rows. An error leaves rows to be rolled
// back.
func BuildInterview(ctx context.Context, rows InterviewBuildRows, request InterviewBuildRequest) (InterviewBuildResult, bool, error) {
	fail := func(err error) (InterviewBuildResult, bool, error) { return InterviewBuildResult{}, false, err }
	// The route checked the role before this transaction, and the role can have
	// changed since. A retry needs it too, because the answer names documents.
	role, err := rows.Role(request.UserID)
	if err != nil {
		return fail(err)
	}
	for _, capability := range InterviewBuildCapabilities {
		if !core.RoleAllows(role, capability) {
			return fail(ErrInterviewBuildActor)
		}
	}
	interview, err := rows.Interview()
	if err != nil {
		return fail(err)
	}
	fingerprint, err := request.fingerprint()
	if err != nil {
		return fail(err)
	}
	receipt, err := rows.Receipt()
	if err != nil {
		return fail(err)
	}
	if receipt != nil {
		if receipt.Fingerprint != fingerprint {
			return fail(ErrInterviewBuilt)
		}
		return receipt.Result, true, nil
	}
	version, mode, err := rows.Authority()
	if err != nil {
		return fail(err)
	}
	if interview.Revision != request.ExpectedRevision || version != request.ConfigVersion {
		return fail(ErrInterviewBuildStale)
	}
	review, err := ReviewInterviewBuild(interview, InterviewBuildAuthority{ConfigVersion: version, Settings: request.Settings, WorkspaceMode: mode})
	if err != nil {
		return fail(err)
	}
	if review.ReviewDigest != request.ReviewDigest {
		return fail(ErrInterviewBuildStale)
	}
	owned, err := request.check(review)
	if err != nil {
		return fail(err)
	}
	result, err := writeInterviewBuild(ctx, rows, request, review, owned)
	if err != nil {
		return fail(err)
	}
	err = rows.SaveReceipt(InterviewBuildReceipt{InterviewID: interview.ID, Revision: interview.Revision, Fingerprint: fingerprint, ActorID: result.BuiltBy, Result: result, CreatedAt: result.BuiltAt})
	if err == nil {
		err = rows.AppendDecisionEvent(InterviewBuiltEvent, interviewBuiltPayload(result))
	}
	if err == nil {
		err = interviewBuildFault(ctx, "receipt")
	}
	if err != nil {
		return fail(err)
	}
	return result, false, nil
}

// check compares the request with the review that it names and returns the draft
// IDs that the person takes as their own.
func (r InterviewBuildRequest) check(review InterviewBuildReview) (map[string]bool, error) {
	if len(review.Problems) > 0 {
		return nil, &InterviewBuildInvalidError{Code: InterviewBuildNotReady, Message: "The draft cannot be built until its problems are fixed.", Problems: review.Problems}
	}
	var requirementRefs, decisionRefs []string
	for _, item := range review.Requirements {
		requirementRefs = append(requirementRefs, item.Ref)
	}
	decisions := map[string]InterviewBuildDecision{}
	for _, item := range review.Decisions {
		decisionRefs = append(decisionRefs, item.Ref)
		decisions[item.LocalID] = item
	}
	if !sameReferences(requirementRefs, r.RequirementRefs) || !sameReferences(decisionRefs, r.DecisionRefs) {
		return nil, &InterviewBuildInvalidError{Code: InterviewBuildBadReferences, Message: "The request must name every reviewed requirement and decision once and nothing else."}
	}
	owned := map[string]bool{}
	for _, id := range r.HumanReviewedDecisionIDs {
		if _, reviewed := decisions[id]; !reviewed || owned[id] {
			return nil, &InterviewBuildInvalidError{Code: InterviewBuildBadReferences, Message: "human_reviewed_decision_ids must name decisions of the review, once each."}
		}
		owned[id] = true
	}
	if r.Mode != nil && (review.ProposedMode == nil || r.Mode.Mode != review.ProposedMode.Mode || r.Mode.Scope != review.ProposedMode.Scope) {
		return nil, &InterviewBuildInvalidError{Code: InterviewBuildBadMode, Message: "mode must be the reviewed proposal, or null to keep the workspace's mode."}
	}
	var open []InterviewBuildProblem
	for _, item := range review.Decisions {
		permission := item.Inherited
		if r.Mode != nil {
			permission = *item.Proposed
		}
		if !owned[item.LocalID] && !permission.FactoryCanDecide {
			open = append(open, InterviewBuildProblem{LocalID: item.LocalID, Message: permission.Reason + ". " + permission.Question})
		}
	}
	if len(open) > 0 {
		return nil, &InterviewBuildInvalidError{Code: InterviewBuildDecisionReview, Message: "A person must review these decisions before the Build.", Problems: open}
	}
	return owned, nil
}

func sameReferences(reviewed, named []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(reviewed)), slices.Sorted(slices.Values(named)))
}

func writeInterviewBuild(ctx context.Context, rows InterviewBuildRows, request InterviewBuildRequest, review InterviewBuildReview, owned map[string]bool) (InterviewBuildResult, error) {
	now := decisionNow()
	result := InterviewBuildResult{
		InterviewID: review.InterviewID, Revision: review.Revision, EffectiveMode: review.InheritedMode, ModeSource: DecisionModeSource(DecisionModeWorkspace),
		Requirements: []InterviewBuiltRequirement{}, Decisions: []InterviewBuiltDecision{}, Tasks: []InterviewBuiltTask{},
		BuiltBy: ActorFromContext(ctx).ID, BuiltAt: now,
	}
	var all []string
	// Parents come first, so each parent is confirmed before its child names it.
	for _, item := range review.Requirements {
		version, err := rows.CreateRequirement(
			core.Requirement{ID: item.RequirementID, Title: item.Title, Slug: core.RequirementSlug(item.RequirementID)},
			core.RequirementVersion{Content: item.Content, Statements: item.Statements, Origin: core.RequirementOriginOperator, ParentID: item.ParentRequirementID, ParentIDSet: true})
		if err != nil {
			return result, err
		}
		// A new document has one version. Another number would mean that this ID
		// already had a history that the review did not show.
		if version.Version != 1 {
			return result, ErrInterviewBuildStale
		}
		if err = rows.ConfirmRequirement(item.RequirementID, version.Version); err != nil {
			return result, err
		}
		all = append(all, item.RequirementID)
		result.Requirements = append(result.Requirements, InterviewBuiltRequirement{LocalID: item.LocalID, RequirementID: item.RequirementID, Version: version.Version})
	}
	if err := interviewBuildFault(ctx, "requirements"); err != nil {
		return result, err
	}
	base, err := interviewBuildMode(ctx, rows, request, review, all, &result)
	if err != nil {
		return result, err
	}
	policy := WithDecisionPolicySource(ctx, func(_ context.Context, _ string, decision core.Decision) (core.DecisionPolicy, error) {
		return interviewDecisionPolicy(decision, nil, review.Tasks[0].Repository, result.EffectiveMode), nil
	})
	for _, item := range review.Decisions {
		var decision core.Decision
		if owned[item.LocalID] {
			decision, err = recordReviewedDecision(ctx, rows, item.decision, item.AuthorKind)
		} else if decision, err = PrepareInitialDecision(item.decision); err == nil {
			decision, err = ActivateInitialDecision(policy, rows, decision)
		}
		if err != nil {
			return result, err
		}
		result.Decisions = append(result.Decisions, InterviewBuiltDecision{LocalID: item.LocalID, DecisionID: decision.ID, AuthorKind: decision.AuthorKind, OwnerKind: decision.OwnerKind})
	}
	if err = interviewBuildFault(ctx, "decisions"); err != nil {
		return result, err
	}
	approvals := TaskApprovalDefaultsFor(request.Settings, result.EffectiveMode)
	for _, item := range review.Tasks {
		id := core.NewTaskID()
		task := core.Task{
			ID: id, Workspace: review.WorkspaceID, Source: "interview:" + review.InterviewID, IntakeKey: "interview:" + review.InterviewID + ":" + item.LocalID,
			Title: item.Title, Body: item.Body, PlanState: approvals.PlanState, SpecApproval: SpecApprovalBridge(approvals.PlanState), MergeApproval: approvals.MergeApproval,
			PolicyVersion: 1, SetupContract: request.Settings.FreezePolicy(), Repo: item.Repository, BaseBranch: base, Branch: gitx.BranchName(id),
			State: core.TaskQueued, NextStage: core.StageTriage, CreatedAt: now,
		}
		if result.CrateID != "" {
			task.Crate = &core.TaskCrate{ID: result.CrateID}
		}
		for _, requirementID := range item.RequirementIDs {
			task.Context.Requirements = append(task.Context.Requirements, core.TaskRequirementContext{ID: requirementID})
		}
		attached, err := NormalizeTaskContextInput(TaskContextInput{RequirementIDs: item.RequirementIDs})
		if err != nil {
			return result, err
		}
		if err = rows.CreateTask(WithExplicitTaskTitle(ctx), task, attached); err != nil {
			return result, err
		}
		result.Tasks = append(result.Tasks, InterviewBuiltTask{LocalID: item.LocalID, TaskID: id})
	}
	return result, interviewBuildFault(ctx, "tasks")
}

// interviewBuildMode sets the agreed mode, creates the crate of a crate mode,
// and returns the base branch of the tasks.
func interviewBuildMode(ctx context.Context, rows InterviewBuildRows, request InterviewBuildRequest, review InterviewBuildReview, requirementIDs []string, result *InterviewBuildResult) (string, error) {
	base := "main"
	if repo, ok := request.Settings.Repo(review.Tasks[0].Repository); ok {
		base = NewTaskBaseBranch(repo.Base)
	}
	if request.Mode == nil {
		_, mode, err := rows.Authority()
		if mode == "" {
			result.ModeSource = decisionModeDefault
		}
		return base, err
	}
	result.EffectiveMode = request.Mode.Mode
	target := DecisionModeTarget{Scope: DecisionModeWorkspace, ID: review.WorkspaceID}
	if request.Mode.Scope == core.InterviewModeCrate {
		input := CrateInput{Name: review.ProposedMode.CrateName, RequirementIDs: requirementIDs, AutoBranch: request.Settings.AutoCrateBranch}
		for _, repo := range request.Settings.Repos {
			input.BaseBranches = append(input.BaseBranches, repo.Base)
		}
		crate, err := rows.CreateCrate(input)
		if err != nil {
			return "", err
		}
		if crate.Branch != nil {
			base = *crate.Branch
		}
		result.CrateID, result.ModeSource = crate.ID, DecisionModeSource(DecisionModeCrate)
		target = DecisionModeTarget{Scope: DecisionModeCrate, ID: crate.ID}
	}
	if err := rows.SetMode(target, request.Mode.Mode); err != nil {
		return "", err
	}
	return base, interviewBuildFault(ctx, "mode")
}

func interviewBuiltPayload(result InterviewBuildResult) map[string]any {
	requirements, decisions, tasks := []string{}, []string{}, []string{}
	for _, item := range result.Requirements {
		requirements = append(requirements, item.RequirementID)
	}
	for _, item := range result.Decisions {
		decisions = append(decisions, item.DecisionID)
	}
	for _, item := range result.Tasks {
		tasks = append(tasks, item.TaskID)
	}
	return map[string]any{
		"interview_id": result.InterviewID, "revision": result.Revision, "requirement_ids": requirements, "decision_ids": decisions, "task_ids": tasks,
		"crate_id": result.CrateID, "effective_mode": result.EffectiveMode, "mode_source": result.ModeSource,
	}
}
