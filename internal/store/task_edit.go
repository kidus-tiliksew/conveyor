package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/gitx"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
)

// TaskEditedEvent is the audit event of one task edit. It names the actor,
// the reason, and each changed field with its value before and after.
const TaskEditedEvent = "task.edited"

// PlanActEditTask keeps an edit's request ID from replaying as a policy
// change or a plan attach, which share the task_setup_changes record.
const PlanActEditTask = "edit_task"

// Task edit refusal codes. Each names one reason an edit changed nothing.
const (
	TaskEditInvalid             = "invalid_edit"
	TaskEditTerminal            = "task_terminal"
	TaskEditWorkStarted         = "work_started"
	TaskEditPullRequestRecorded = "pull_request_recorded"
	TaskEditCrateMember         = "crate_member"
	TaskEditInvalidBaseBranch   = "invalid_base_branch"
)

// maxTaskEditRequestIDBytes bounds a request ID as task intake bounds its
// retry key.
const maxTaskEditRequestIDBytes = 200

// TaskEditError refuses an edit and names its code. A refusal by the task's
// state is a conflict; every other refusal rejects the request's input.
type TaskEditError struct {
	Code    string
	Message string
}

func (e *TaskEditError) Error() string { return e.Message }

// Is lets callers classify a task edit refusal without knowing its code: a
// state refusal is a setup conflict and the rest are input refusals.
func (e *TaskEditError) Is(target error) bool {
	if e.Conflict() {
		return target == ErrSetupChangeConflict
	}
	return target == ErrRefusal
}

// Conflict reports a refusal by the task's state rather than by the input.
func (e *TaskEditError) Conflict() bool {
	switch e.Code {
	case TaskEditTerminal, TaskEditWorkStarted, TaskEditPullRequestRecorded, TaskEditCrateMember:
		return true
	}
	return false
}

func taskEditRefusal(code, format string, args ...any) error {
	return &TaskEditError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// EditTaskRequest is one edit of a task before work starts. A nil field keeps
// its value. Requirement and design links are either replaced as a whole
// list or changed by additions and removals, never both in one request.
type EditTaskRequest struct {
	TaskID    string `json:"task_id"`
	RequestID string `json:"request_id"`
	Reason    string `json:"reason"`

	Title      *string `json:"title,omitempty"`
	Body       *string `json:"body,omitempty"`
	Repo       *string `json:"repo,omitempty"`
	BaseBranch *string `json:"base_branch,omitempty"`

	RequirementIDs       *[]string `json:"requirement_ids,omitempty"`
	AddRequirementIDs    []string  `json:"add_requirement_ids,omitempty"`
	RemoveRequirementIDs []string  `json:"remove_requirement_ids,omitempty"`

	SystemDesignIDs       *[]string `json:"system_design_ids,omitempty"`
	AddSystemDesignIDs    []string  `json:"add_system_design_ids,omitempty"`
	RemoveSystemDesignIDs []string  `json:"remove_system_design_ids,omitempty"`

	// RepoBaseBranch is the configured base branch of the requested
	// repository. The server sets it from workspace configuration, never from
	// the request, and the edit uses it only when the repository changes and
	// the request names no base branch. It is not part of the replay identity.
	RepoBaseBranch string `json:"-"`

	// AuditRedactor removes secrets from the audit copy of every text the
	// edit records: the request ID, the reason, and each value before and
	// after. The server builds it from the stored secrets. The retry identity
	// and the task row keep the real values. Nil uses the built-in patterns
	// and the registered secrets only.
	AuditRedactor *redact.Redactor `json:"-"`
}

// TaskFieldChange is one changed field's value before and after an edit.
type TaskFieldChange struct {
	Old any `json:"old"`
	New any `json:"new"`
}

// EditTaskResult is what an edit changed. A replay returns the first result.
type EditTaskResult struct {
	RequestID string                     `json:"request_id"`
	Task      core.Task                  `json:"task"`
	Changes   map[string]TaskFieldChange `json:"changes"`
}

// TaskEditStore is the one store command that edits a task before work
// starts. Every backend applies the field writes, the context link events,
// the audit event, and the replay record in one transaction, or nothing.
type TaskEditStore interface {
	EditTaskCommand(ctx context.Context, request EditTaskRequest) (EditTaskResult, error)
}

// PrepareEditTaskRequest trims and checks a request by its own content,
// before any read. It refuses a request that changes no field.
func PrepareEditTaskRequest(request EditTaskRequest) (EditTaskRequest, error) {
	request.TaskID = strings.TrimSpace(request.TaskID)
	request.RequestID = strings.TrimSpace(request.RequestID)
	request.Reason = strings.TrimSpace(request.Reason)
	request.RepoBaseBranch = strings.TrimSpace(request.RepoBaseBranch)
	if request.TaskID == "" {
		return request, taskEditRefusal(TaskEditInvalid, "task ID is required")
	}
	if request.RequestID == "" {
		return request, taskEditRefusal(TaskEditInvalid, "nonblank request_id is required")
	}
	if len(request.RequestID) > maxTaskEditRequestIDBytes {
		return request, taskEditRefusal(TaskEditInvalid, "request_id must be at most %d bytes", maxTaskEditRequestIDBytes)
	}
	if request.Reason == "" {
		return request, taskEditRefusal(TaskEditInvalid, "A nonblank reason is required. Nothing changed. Send the edit again with a reason.")
	}
	if request.Title != nil {
		title, err := core.NormalizeTaskTitle(*request.Title)
		if err != nil {
			return request, taskEditRefusal(TaskEditInvalid, "invalid title: %v", err)
		}
		request.Title = &title
	}
	// The body is stored exactly as written, as at intake, so only a blank
	// body is refused.
	if request.Body != nil && strings.TrimSpace(*request.Body) == "" {
		return request, taskEditRefusal(TaskEditInvalid, "body must not be empty")
	}
	if request.Repo != nil {
		repo := strings.TrimSpace(*request.Repo)
		if repo == "" {
			return request, taskEditRefusal(TaskEditInvalid, "repo must not be empty")
		}
		request.Repo = &repo
	}
	if request.BaseBranch != nil {
		base := strings.TrimSpace(*request.BaseBranch)
		if !gitx.LegalBranchName(base) {
			return request, taskEditRefusal(TaskEditInvalidBaseBranch, "base branch %q is not a legal git branch name", base)
		}
		request.BaseBranch = &base
	}
	var err error
	if request.RequirementIDs, request.AddRequirementIDs, request.RemoveRequirementIDs, err = normalizeTaskEditLinks("requirement", request.RequirementIDs, request.AddRequirementIDs, request.RemoveRequirementIDs); err != nil {
		return request, err
	}
	if request.SystemDesignIDs, request.AddSystemDesignIDs, request.RemoveSystemDesignIDs, err = normalizeTaskEditLinks("system design", request.SystemDesignIDs, request.AddSystemDesignIDs, request.RemoveSystemDesignIDs); err != nil {
		return request, err
	}
	if !request.editsAnyField() {
		return request, taskEditRefusal(TaskEditInvalid, "the edit names no field to change")
	}
	return request, nil
}

func (r EditTaskRequest) editsAnyField() bool {
	return r.Title != nil || r.Body != nil || r.Repo != nil || r.BaseBranch != nil ||
		r.RequirementIDs != nil || len(r.AddRequirementIDs) > 0 || len(r.RemoveRequirementIDs) > 0 ||
		r.SystemDesignIDs != nil || len(r.AddSystemDesignIDs) > 0 || len(r.RemoveSystemDesignIDs) > 0
}

// normalizeTaskEditLinks trims, deduplicates, and sorts one kind of link and
// refuses a replacement list together with additions or removals, and one ID
// both added and removed.
func normalizeTaskEditLinks(kind string, replace *[]string, add, remove []string) (*[]string, []string, []string, error) {
	if replace != nil && (len(add) > 0 || len(remove) > 0) {
		return nil, nil, nil, taskEditRefusal(TaskEditInvalid, "send either a %s list or %s additions and removals, not both", kind, kind)
	}
	normalize := func(values []string) ([]string, error) {
		field := TaskContextInput{RequirementIDs: values}
		normalized, err := NormalizeTaskContextInput(field)
		if err != nil {
			return nil, taskEditRefusal(TaskEditInvalid, "%s IDs must not be empty", kind)
		}
		return normalized.RequirementIDs, nil
	}
	if replace != nil {
		values, err := normalize(*replace)
		if err != nil {
			return nil, nil, nil, err
		}
		return &values, nil, nil, nil
	}
	added, err := normalize(add)
	if err != nil {
		return nil, nil, nil, err
	}
	removed, err := normalize(remove)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, id := range added {
		if slices.Contains(removed, id) {
			return nil, nil, nil, taskEditRefusal(TaskEditInvalid, "%s %s is both added and removed", kind, id)
		}
	}
	if len(added) == 0 {
		added = nil
	}
	if len(removed) == 0 {
		removed = nil
	}
	return nil, added, removed, nil
}

// EditTaskIdentity is the replay identity an edit persists in
// task_setup_changes. A retry with the same request ID and the same inputs
// returns the first result; other inputs under that ID are refused.
func EditTaskIdentity(request EditTaskRequest, actor Actor) any {
	return struct {
		Act     string          `json:"act"`
		Request EditTaskRequest `json:"request"`
		Actor   Actor           `json:"actor"`
	}{PlanActEditTask, request, actor}
}

// TaskWorkStarted reports whether an implement, verify, or review work order
// of the task has ever been claimed. A released or timed-out claim keeps its
// attempt on the order, so a claim that ended still counts.
func TaskWorkStarted(orders []core.WorkOrder) (core.WorkOrder, bool) {
	for _, order := range orders {
		switch order.Stage {
		case core.StageImplement, core.StageVerify, core.StageReview:
		default:
			continue
		}
		switch {
		case order.State == core.WorkOrderClaimed, order.State == core.WorkOrderSubmitted, order.State == core.WorkOrderCompleted,
			order.AttemptID != "", order.LastAttemptID != "", order.ClaimExpiryUnpersisted:
			return order, true
		}
	}
	return core.WorkOrder{}, false
}

// CheckTaskEditable refuses an edit of a finished task, of a task whose
// implement, verify, or review work has been claimed, and of a task with a
// recorded pull request.
func CheckTaskEditable(task core.Task, orders []core.WorkOrder, pullRequestOpened bool) error {
	if core.TaskTerminal(task.State) {
		return taskEditRefusal(TaskEditTerminal, "task %s is %s, so it cannot be edited. Nothing changed.", task.ID, task.State)
	}
	if order, started := TaskWorkStarted(orders); started {
		return taskEditRefusal(TaskEditWorkStarted, "task %s cannot be edited because its %s work order %s has been claimed. Nothing changed.", task.ID, order.Stage, order.ID)
	}
	if pullRequestOpened {
		return taskEditRefusal(TaskEditPullRequestRecorded, "task %s cannot be edited because it has a pull request. Nothing changed.", task.ID)
	}
	return nil
}

// TaskEditFacts are the reads an edit decides on, taken under the task lock.
type TaskEditFacts struct {
	Orders             []core.WorkOrder
	PullRequestOpened  bool
	ActiveRequirements map[string]bool
	ActiveDesigns      map[string]int
}

// TaskEditPlan is what one edit writes. Task holds the edited fields. Context
// is the link change that the backend validates and appends as ordinary
// context events. A plan with no change writes nothing.
type TaskEditPlan struct {
	Task          core.Task
	TitleChanged  bool
	BodyChanged   bool
	RepoChanged   bool
	BaseChanged   bool
	Context       TaskContextChange
	Changes       map[string]TaskFieldChange
	ChangedFields []string
}

// Changed reports whether the plan writes anything.
func (p TaskEditPlan) Changed() bool { return len(p.Changes) > 0 }

// PlanTaskEdit decides an edit against the task as the backend read it under
// the task lock. It checks the pre-claim rule first, then computes each
// changed field. Reads of linked documents and the branch check of a
// repository move stay with the backend.
func PlanTaskEdit(task core.Task, request EditTaskRequest, facts TaskEditFacts) (TaskEditPlan, error) {
	if err := CheckTaskEditable(task, facts.Orders, facts.PullRequestOpened); err != nil {
		return TaskEditPlan{}, err
	}
	plan := TaskEditPlan{Task: task, Changes: map[string]TaskFieldChange{}}
	if request.Title != nil && *request.Title != task.Title {
		plan.Changes["title"] = TaskFieldChange{Old: task.Title, New: *request.Title}
		plan.Task.Title, plan.TitleChanged = *request.Title, true
	}
	if request.Body != nil && *request.Body != task.Body {
		// The body may hold text that the redactor never sees, so the audit
		// names it by digest and size only.
		plan.Changes["body"] = TaskFieldChange{Old: TaskBodyDigest(task.Body), New: TaskBodyDigest(*request.Body)}
		plan.Task.Body, plan.BodyChanged = *request.Body, true
	}
	base := task.BaseBranch
	if request.Repo != nil && *request.Repo != task.Repo {
		if crateID := task.TaskCrateID(); crateID != "" {
			return TaskEditPlan{}, taskEditRefusal(TaskEditCrateMember, "task %s belongs to crate %s, so its repository cannot change. Nothing changed. Remove the task from the crate first.", task.ID, crateID)
		}
		plan.Changes["repo"] = TaskFieldChange{Old: task.Repo, New: *request.Repo}
		plan.Task.Repo, plan.RepoChanged = *request.Repo, true
		if request.BaseBranch == nil && request.RepoBaseBranch != "" {
			base = request.RepoBaseBranch
		}
	}
	if request.BaseBranch != nil {
		base = *request.BaseBranch
	}
	if base != task.BaseBranch {
		if base == task.Branch {
			return TaskEditPlan{}, taskEditRefusal(TaskEditInvalidBaseBranch, "base branch %s is the task's own branch. Nothing changed.", base)
		}
		plan.Changes["base_branch"] = TaskFieldChange{Old: task.BaseBranch, New: base}
		plan.Task.BaseBranch, plan.BaseChanged = base, true
	}
	activeRequirements := sortedTrueKeys(facts.ActiveRequirements)
	addRequirements, removeRequirements, err := planTaskEditLinks("requirement", activeRequirements, request.RequirementIDs, request.AddRequirementIDs, request.RemoveRequirementIDs)
	if err != nil {
		return TaskEditPlan{}, err
	}
	activeDesigns := sortedPositiveKeys(facts.ActiveDesigns)
	addDesigns, removeDesigns, err := planTaskEditLinks("system design", activeDesigns, request.SystemDesignIDs, request.AddSystemDesignIDs, request.RemoveSystemDesignIDs)
	if err != nil {
		return TaskEditPlan{}, err
	}
	if len(addRequirements) > 0 || len(removeRequirements) > 0 {
		plan.Changes["requirement_ids"] = TaskFieldChange{Old: activeRequirements, New: applyLinkChange(activeRequirements, addRequirements, removeRequirements)}
	}
	if len(addDesigns) > 0 || len(removeDesigns) > 0 {
		plan.Changes["system_design_ids"] = TaskFieldChange{Old: activeDesigns, New: applyLinkChange(activeDesigns, addDesigns, removeDesigns)}
	}
	plan.Context = TaskContextChange{
		Add:    TaskContextInput{RequirementIDs: addRequirements, DesignIDs: addDesigns},
		Remove: TaskContextInput{RequirementIDs: removeRequirements, DesignIDs: removeDesigns},
	}
	for field := range plan.Changes {
		plan.ChangedFields = append(plan.ChangedFields, field)
	}
	slices.Sort(plan.ChangedFields)
	return plan, nil
}

// planTaskEditLinks turns one kind of link request into the additions and
// removals against the active links. An addition already active changes
// nothing, and a removal of a link that is not active is refused.
func planTaskEditLinks(kind string, active []string, replace *[]string, add, remove []string) ([]string, []string, error) {
	var added, removed []string
	if replace != nil {
		for _, id := range *replace {
			if !slices.Contains(active, id) {
				added = append(added, id)
			}
		}
		for _, id := range active {
			if !slices.Contains(*replace, id) {
				removed = append(removed, id)
			}
		}
		return added, removed, nil
	}
	for _, id := range add {
		if !slices.Contains(active, id) {
			added = append(added, id)
		}
	}
	for _, id := range remove {
		if !slices.Contains(active, id) {
			return nil, nil, &TaskContextReferenceError{Kind: kind, ID: id, Reason: "is not attached to this task"}
		}
		removed = append(removed, id)
	}
	return added, removed, nil
}

func applyLinkChange(active, add, remove []string) []string {
	next := make([]string, 0, len(active)+len(add))
	for _, id := range active {
		if !slices.Contains(remove, id) {
			next = append(next, id)
		}
	}
	next = append(next, add...)
	slices.Sort(next)
	return next
}

func sortedTrueKeys(values map[string]bool) []string {
	keys := make([]string, 0, len(values))
	for key, on := range values {
		if on {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys
}

func sortedPositiveKeys(values map[string]int) []string {
	keys := make([]string, 0, len(values))
	for key, version := range values {
		if version > 0 {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys
}

// TaskBodyDigest names a body by its SHA-256 digest and byte length.
func TaskBodyDigest(body string) map[string]any {
	sum := sha256.Sum256([]byte(body))
	return map[string]any{"sha256": hex.EncodeToString(sum[:]), "bytes": len(body)}
}

// TaskEditContextEvents returns the ordinary context link events of an edit,
// in the order and with the payloads of a task context change, so the task's
// context read and lineage fold them as any other attachment or removal.
// events is the task's history as read under the task lock.
func TaskEditContextEvents(taskID string, events []core.Event, change TaskContextChange, versions TaskContextVersions, at time.Time, actor Actor) []core.Event {
	var out []core.Event
	add := func(kind string, payload map[string]any) {
		event := core.Event{TaskID: taskID, Kind: kind, At: at, ActorID: actor.ID, ActorRole: actor.Role, Payload: core.JSONPayload(payload)}
		out = append(out, event)
	}
	for _, id := range change.Add.RequirementIDs {
		add(TaskContextRequirementAdded, RequirementAttachmentPayload(id, versions.Requirements[id]))
	}
	recorded := ActiveTaskContextRequirementVersions(append(slices.Clone(events), out...))
	for _, id := range change.Remove.RequirementIDs {
		add(TaskContextRequirementRemoved, RequirementRemovalPayload(id, recorded[id]))
	}
	_, activeDesigns := ActiveTaskContextReferences(events)
	for _, id := range change.Add.DesignIDs {
		add(TaskContextDesignAdded, map[string]any{"id": id, "version": versions.Designs[id]})
	}
	for _, id := range change.Remove.DesignIDs {
		add(TaskContextDesignRemoved, map[string]any{"id": id, "version": activeDesigns[id]})
	}
	return out
}

// TaskEditedAuditEvent is the one audit event of an edit: the actor, the
// reason, the request ID, and each changed field before and after. Every text
// passes the audit redactor before it is stored, because a read-time filter
// cannot clean a record that already holds a secret.
func TaskEditedAuditEvent(taskID string, request EditTaskRequest, plan TaskEditPlan, at time.Time, actor Actor) core.Event {
	redactor := taskEditAuditRedactor(request)
	requestID, _ := redactor.Redact(request.RequestID)
	reason, _ := redactor.Redact(request.Reason)
	return core.Event{TaskID: taskID, Kind: TaskEditedEvent, At: at, ActorID: actor.ID, ActorRole: actor.Role,
		Payload: core.JSONPayload(map[string]any{
			"request_id": requestID,
			"reason":     reason,
			"fields":     plan.ChangedFields,
			"changes":    TaskEditAuditChanges(request, plan),
		})}
}

// EditTaskPlanResult is the result an edit returns and records for replay.
// Its changes are the audit copy, so the replay record holds no secret that
// the audit event hides.
func EditTaskPlanResult(request EditTaskRequest, task core.Task, plan TaskEditPlan) EditTaskResult {
	return EditTaskResult{RequestID: request.RequestID, Task: task, Changes: TaskEditAuditChanges(request, plan)}
}

// TaskEditAuditChanges is the changes of a plan with every text redacted.
// Digests and sizes pass unchanged.
func TaskEditAuditChanges(request EditTaskRequest, plan TaskEditPlan) map[string]TaskFieldChange {
	redactor := taskEditAuditRedactor(request)
	changes := make(map[string]TaskFieldChange, len(plan.Changes))
	for field, change := range plan.Changes {
		changes[field] = TaskFieldChange{Old: redactAuditValue(redactor, change.Old), New: redactAuditValue(redactor, change.New)}
	}
	return changes
}

func taskEditAuditRedactor(request EditTaskRequest) *redact.Redactor {
	if request.AuditRedactor != nil {
		return request.AuditRedactor
	}
	return redact.New(nil)
}

func redactAuditValue(redactor *redact.Redactor, value any) any {
	switch typed := value.(type) {
	case string:
		clean, _ := redactor.Redact(typed)
		return clean
	case []string:
		clean := make([]string, len(typed))
		for i, item := range typed {
			clean[i], _ = redactor.Redact(item)
		}
		return clean
	default:
		return value
	}
}
