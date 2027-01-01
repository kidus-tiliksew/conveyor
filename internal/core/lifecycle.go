package core

import (
	"fmt"
	"sort"
	"strings"
)

// LifecycleSpace identifies one closed state space governed by this module
// (component-task-lifecycle).
type LifecycleSpace string

const (
	TaskLifecycle              LifecycleSpace = "task"
	WorkOrderLifecycle         LifecycleSpace = "work_order"
	JobLifecycle               LifecycleSpace = "job"
	GitHubPublicationLifecycle LifecycleSpace = "github_publication"
	ReviewPublicationLifecycle LifecycleSpace = "review_publication"
)

// TransitionAlternative is one legal command and destination from a state.
type TransitionAlternative struct {
	Command string `json:"command"`
	To      string `json:"to"`
}

// ErrInvalidTransition is returned for every edge absent from a canonical
// lifecycle table (component-task-lifecycle). Allowed is stable-sorted for useful logs and
// deterministic tests.
type ErrInvalidTransition struct {
	Space   LifecycleSpace          `json:"space"`
	From    string                  `json:"from"`
	Command string                  `json:"command"`
	Allowed []TransitionAlternative `json:"allowed"`
}

func (e *ErrInvalidTransition) Error() string {
	allowed := make([]string, 0, len(e.Allowed))
	for _, alternative := range e.Allowed {
		allowed = append(allowed, alternative.Command+"->"+alternative.To)
	}
	if len(allowed) == 0 {
		return fmt.Sprintf("invalid %s transition from %q with command %q", e.Space, e.From, e.Command)
	}
	return fmt.Sprintf("invalid %s transition from %q with command %q (allowed: %s)", e.Space, e.From, e.Command, strings.Join(allowed, ", "))
}

type TaskCommand string

const (
	TaskIntakeFinalize            TaskCommand = "intake.finalize"
	TaskDispatchStart             TaskCommand = "dispatch.start"
	TaskOrderClaim                TaskCommand = "order.claim"
	TaskStageAdvance              TaskCommand = "stage.advance"
	TaskStageBounce               TaskCommand = "stage.bounce"
	TaskStageBounceLimit          TaskCommand = "stage.bounce_limit"
	TaskJobFail                   TaskCommand = "job.fail"
	TaskTriagePark                TaskCommand = "triage.park"
	TaskGateSpec                  TaskCommand = "gate.spec"
	TaskGatePlanRevision          TaskCommand = "gate.plan_revision"
	TaskGateMerge                 TaskCommand = "gate.merge"
	TaskGateFindingDispute        TaskCommand = "gate.finding_dispute"
	TaskDispatchFailRetry         TaskCommand = "dispatch.fail_retry"
	TaskDispatchFailFinal         TaskCommand = "dispatch.fail_final"
	TaskInterventionReject        TaskCommand = "intervention.reject"
	TaskInterventionApproveSpec   TaskCommand = "intervention.approve_spec"
	TaskInterventionApproveReview TaskCommand = "intervention.approve_review"
	// TaskReviewAccept is review acceptance without an operator gate
	// (DEC-64(8); component-task-lifecycle v13): running -> approved when the
	// merge gate is off, on any refresh round, or for a legacy policy-0 L0 task.
	TaskReviewAccept                   TaskCommand = "review.accept"
	TaskInterventionRedirect           TaskCommand = "intervention.redirect"
	TaskInterventionAdjudicateFindings TaskCommand = "intervention.adjudicate_findings"
	TaskMergeConfirm                   TaskCommand = "merge.confirm"
	TaskMergeRecover                   TaskCommand = "merge.recover"
	// TaskInterventionMerge is the one-act operator merge at the merge_approval
	// gate (DEC-64(1); component-task-lifecycle): awaiting_human -> merged.
	TaskInterventionMerge TaskCommand = "intervention.merge"
	// TaskInterventionRejectKitChange sends an approved task back to
	// implement because a person rejected its change to approved checks. It is
	// its own command, so the ordinary request for changes stays at its gate.
	TaskInterventionRejectKitChange TaskCommand = "intervention.reject_kit_change"
	TaskRecoverRefresh              TaskCommand = "refresh.recover"
	TaskRefreshReview               TaskCommand = "refresh.review"
	TaskConflictDispatch            TaskCommand = "conflict.dispatch"
	TaskRecover                     TaskCommand = "task.recover"
	TaskCancel                      TaskCommand = "task.cancel"
	TaskStartOver                   TaskCommand = "task.start_over"
	TaskBlueprintClose              TaskCommand = "blueprint.close"
	// TaskPlanReroute moves a task between the plan and implement stages when
	// an operator act changes its plan state (component-plan-state invariants
	// 4 and 5; component-task-lifecycle invariants 1 and 2). It leaves
	// awaiting_human only at the plan_approval gate, which
	// TransitionPlanReroute checks.
	TaskPlanReroute TaskCommand = "plan.reroute"
)

// GateKind is the operator wait recorded on the task row when a transition
// enters awaiting_human. It is a projection of that transition, not a state,
// command, or event kind (req-operator-next-action AC-1.2).
type GateKind string

const (
	GateKindPlanApproval      GateKind = "plan_approval"
	GateKindPlanRevision      GateKind = "plan_revision"
	GateKindMergeApproval     GateKind = "merge_approval"
	GateKindReviewBounceLimit GateKind = "review_bounce_limit"
	GateKindFindingDispute    GateKind = "finding_dispute"
	GateKindJobFailure        GateKind = "job_failure"
)

// GateKindFor returns the gate kind a transition into to records. Every other
// target, including an unmapped command that cannot occur through
// TransitionTask, returns the empty kind so the row is cleared.
func GateKindFor(to TaskState, command TaskCommand) GateKind {
	if to != TaskAwaiting {
		return ""
	}
	switch command {
	case TaskGateSpec:
		return GateKindPlanApproval
	case TaskGatePlanRevision:
		return GateKindPlanRevision
	case TaskGateMerge:
		return GateKindMergeApproval
	case TaskStageBounceLimit:
		return GateKindReviewBounceLimit
	case TaskGateFindingDispute:
		return GateKindFindingDispute
	case TaskJobFail:
		return GateKindJobFailure
	default:
		return ""
	}
}

type WorkOrderCommand string

const (
	WorkOrderCmdCreate              WorkOrderCommand = "order.create"
	WorkOrderCmdClaim               WorkOrderCommand = "order.claim"
	WorkOrderCmdRenew               WorkOrderCommand = "claim.renew"
	WorkOrderCmdRelease             WorkOrderCommand = "claim.release"
	WorkOrderCmdRequestPlanRevision WorkOrderCommand = "request_plan_revision"
	WorkOrderCmdExpire              WorkOrderCommand = "claim.expire"
	WorkOrderCmdSubmitForReview     WorkOrderCommand = "submit_for_review"
	WorkOrderCmdSubmitVerification  WorkOrderCommand = "submit_verification"
	WorkOrderCmdSubmitSpec          WorkOrderCommand = "submit_spec"
	WorkOrderCmdSubmitReviewVerdict WorkOrderCommand = "submit_review_verdict"
	// WorkOrderCmdSubmitRiskRating completes a claimed risk order with its
	// rating (component-work-orders invariant 65; req-risk-based-review AC-12.2).
	WorkOrderCmdSubmitRiskRating WorkOrderCommand = "submit_risk_rating"
	WorkOrderCmdReviewTerminal   WorkOrderCommand = "review.terminal"
	WorkOrderCmdReviewRevise     WorkOrderCommand = "review.revise"
	WorkOrderCmdTimeout          WorkOrderCommand = "order.timeout"
	WorkOrderCmdMarkStale        WorkOrderCommand = "order.stale"
	WorkOrderCmdRecover          WorkOrderCommand = "order.recover"
	WorkOrderCmdRedispatch       WorkOrderCommand = "order.redispatch"
	WorkOrderCmdPreempt          WorkOrderCommand = "claim.preempt"
	WorkOrderCmdCancel           WorkOrderCommand = "order.cancel"
)

type lifecycleTable map[string]map[string]string

var taskLifecycleTable = lifecycleTable{
	string(TaskClaiming): {string(TaskIntakeFinalize): string(TaskQueued), string(TaskCancel): string(TaskClosed), string(TaskStartOver): string(TaskClosed)},
	string(TaskQueued):   {string(TaskDispatchStart): string(TaskRunning), string(TaskOrderClaim): string(TaskRunning), string(TaskDispatchFailRetry): string(TaskQueued), string(TaskDispatchFailFinal): string(TaskParked), string(TaskRecoverRefresh): string(TaskQueued), string(TaskPlanReroute): string(TaskQueued), string(TaskGateSpec): string(TaskAwaiting), string(TaskMergeRecover): string(TaskMerged), string(TaskCancel): string(TaskClosed), string(TaskStartOver): string(TaskClosed), string(TaskBlueprintClose): string(TaskClosed)},
	string(TaskRunning):  {string(TaskStageAdvance): string(TaskQueued), string(TaskStageBounce): string(TaskQueued), string(TaskStageBounceLimit): string(TaskAwaiting), string(TaskJobFail): string(TaskAwaiting), string(TaskTriagePark): string(TaskParked), string(TaskDispatchFailFinal): string(TaskParked), string(TaskGateSpec): string(TaskAwaiting), string(TaskGatePlanRevision): string(TaskAwaiting), string(TaskGateMerge): string(TaskAwaiting), string(TaskGateFindingDispute): string(TaskAwaiting), string(TaskReviewAccept): string(TaskApproved), string(TaskRecoverRefresh): string(TaskQueued), string(TaskPlanReroute): string(TaskQueued), string(TaskMergeRecover): string(TaskMerged), string(TaskCancel): string(TaskClosed), string(TaskStartOver): string(TaskClosed)},
	string(TaskAwaiting): {string(TaskStageBounceLimit): string(TaskAwaiting), string(TaskInterventionReject): string(TaskClosed), string(TaskInterventionApproveSpec): string(TaskQueued), string(TaskInterventionApproveReview): string(TaskApproved), string(TaskInterventionRedirect): string(TaskQueued), string(TaskInterventionAdjudicateFindings): string(TaskQueued), string(TaskPlanReroute): string(TaskQueued), string(TaskRefreshReview): string(TaskQueued), string(TaskMergeRecover): string(TaskMerged), string(TaskInterventionMerge): string(TaskMerged), string(TaskCancel): string(TaskClosed), string(TaskStartOver): string(TaskClosed)},
	string(TaskApproved): {string(TaskMergeConfirm): string(TaskMerged), string(TaskRefreshReview): string(TaskQueued), string(TaskConflictDispatch): string(TaskQueued), string(TaskInterventionRejectKitChange): string(TaskQueued), string(TaskStageBounceLimit): string(TaskAwaiting), string(TaskCancel): string(TaskClosed), string(TaskStartOver): string(TaskClosed)},
	string(TaskParked):   {string(TaskRecover): string(TaskQueued), string(TaskCancel): string(TaskClosed), string(TaskStartOver): string(TaskClosed)},
}

var workOrderLifecycleTable = lifecycleTable{
	"":                         {string(WorkOrderCmdCreate): string(WorkOrderQueued)},
	string(WorkOrderQueued):    {string(WorkOrderCmdClaim): string(WorkOrderClaimed), string(WorkOrderCmdTimeout): string(WorkOrderTimedOut), string(WorkOrderCmdMarkStale): string(WorkOrderStale), string(WorkOrderCmdPreempt): string(WorkOrderCancelled), string(WorkOrderCmdCancel): string(WorkOrderCancelled)},
	string(WorkOrderClaimed):   {string(WorkOrderCmdRenew): string(WorkOrderClaimed), string(WorkOrderCmdRelease): string(WorkOrderQueued), string(WorkOrderCmdRequestPlanRevision): string(WorkOrderQueued), string(WorkOrderCmdPreempt): string(WorkOrderQueued), string(WorkOrderCmdExpire): string(WorkOrderQueued), string(WorkOrderCmdSubmitForReview): string(WorkOrderSubmitted), string(WorkOrderCmdSubmitSpec): string(WorkOrderCompleted), string(WorkOrderCmdSubmitVerification): string(WorkOrderCompleted), string(WorkOrderCmdSubmitReviewVerdict): string(WorkOrderCompleted), string(WorkOrderCmdSubmitRiskRating): string(WorkOrderCompleted), string(WorkOrderCmdTimeout): string(WorkOrderTimedOut), string(WorkOrderCmdMarkStale): string(WorkOrderStale), string(WorkOrderCmdCancel): string(WorkOrderCancelled)},
	string(WorkOrderSubmitted): {string(WorkOrderCmdReviewTerminal): string(WorkOrderCompleted), string(WorkOrderCmdReviewRevise): string(WorkOrderClaimed), string(WorkOrderCmdMarkStale): string(WorkOrderStale), string(WorkOrderCmdCancel): string(WorkOrderCancelled)},
	string(WorkOrderTimedOut):  {string(WorkOrderCmdRecover): string(WorkOrderQueued), string(WorkOrderCmdCancel): string(WorkOrderCancelled)},
	// W14 is intentionally narrower than W13: its handler additionally guards
	// this stale edge to never-claimed orders (component-task-lifecycle).
	string(WorkOrderStale): {string(WorkOrderCmdRecover): string(WorkOrderQueued), string(WorkOrderCmdRedispatch): string(WorkOrderQueued), string(WorkOrderCmdPreempt): string(WorkOrderCancelled), string(WorkOrderCmdCancel): string(WorkOrderCancelled)},
}

var jobLifecycleTable = lifecycleTable{
	"":                 {"job.create": string(JobPending)},
	string(JobPending): {"job.start": string(JobRunning)},
	string(JobRunning): {"job.complete": string(JobDone), "job.fail": string(JobFailed)},
	string(JobFailed):  {"job.retry": string(JobPending)},
}

// TransitionGateMerge applies intervention.merge only while the task waits at
// the merge_approval gate; any other state or gate kind is the typed
// transition error (DEC-64(1); component-task-lifecycle).
func TransitionGateMerge(from TaskState, kind GateKind) (TaskState, error) {
	to, err := TransitionTask(from, TaskInterventionMerge)
	if err != nil {
		return "", err
	}
	if kind != GateKindMergeApproval {
		return "", &ErrInvalidTransition{Space: TaskLifecycle, From: string(from) + "/" + string(kind), Command: string(TaskInterventionMerge)}
	}
	return to, nil
}

// TransitionPlanReroute applies plan.reroute. From awaiting_human it applies
// only at the plan_approval gate; every other gate is the typed transition
// error (component-task-lifecycle invariant 2; component-plan-state
// invariant 4).
func TransitionPlanReroute(from TaskState, kind GateKind) (TaskState, error) {
	to, err := TransitionTask(from, TaskPlanReroute)
	if err != nil {
		return "", err
	}
	if from == TaskAwaiting && kind != GateKindPlanApproval {
		return "", &ErrInvalidTransition{Space: TaskLifecycle, From: string(from) + "/" + string(kind), Command: string(TaskPlanReroute)}
	}
	return to, nil
}

// TransitionGateRefresh applies refresh.review. From awaiting_human it
// applies only at the merge_approval gate, where a pull request head that
// moved past the reviewed head starts the refresh review of the new commits
// (req-review-gates-evidence AC-4.7; DEC-185(3)). Every other gate is the
// typed transition error. No conflict edge leaves the gate (DEC-64(4)).
func TransitionGateRefresh(from TaskState, kind GateKind) (TaskState, error) {
	to, err := TransitionTask(from, TaskRefreshReview)
	if err != nil {
		return "", err
	}
	if from == TaskAwaiting && kind != GateKindMergeApproval {
		return "", &ErrInvalidTransition{Space: TaskLifecycle, From: string(from) + "/" + string(kind), Command: string(TaskRefreshReview)}
	}
	return to, nil
}

// TriageProceedStep is component-triage invariant 29's table: the lifecycle
// command and stages a proceed verdict applies for each plan state. Each
// store applies it to the plan state it reads under the task-operation lock,
// so a plan act committed while triage ran decides the step
// (component-plan-state invariant 5; req-task-plan-state AC-1.1, AC-3.2).
func TriageProceedStep(state PlanState) (TaskCommand, Stage, Stage, error) {
	switch state {
	case PlanNotRequired, PlanCompleted:
		return TaskStageAdvance, StageImplement, "", nil
	case PlanNeeded:
		return TaskStageAdvance, StageSpec, "", nil
	case PlanAwaitingApproval:
		return TaskGateSpec, "", StageImplement, nil
	}
	return "", "", "", fmt.Errorf("task plan state %q selects no triage proceed step", state)
}

// ValidateGateMerge checks the one-act merge inputs every store enforces
// before it opens its transaction (DEC-64(1,7)).
func ValidateGateMerge(intervention Intervention, approvedHead string, confirmed Event) error {
	if intervention.Action != InterventionApprove {
		return fmt.Errorf("gate merge requires an approve intervention")
	}
	if strings.TrimSpace(approvedHead) == "" {
		return fmt.Errorf("gate merge requires the reviewed head")
	}
	if confirmed.Kind != "merge.confirmed" || confirmed.TaskID != intervention.TaskID {
		return fmt.Errorf("gate merge requires the task's merge.confirmed event")
	}
	return nil
}

func publicationLifecycleTable(queued, retrying, published, failed string) lifecycleTable {
	return lifecycleTable{
		"":       {"publication.create": queued},
		queued:   {"publication.retry": retrying, "publication.publish": published, "publication.fail": failed},
		retrying: {"publication.retry": retrying, "publication.publish": published, "publication.fail": failed},
		failed:   {"publication.retry": retrying},
	}
}

func transition(space LifecycleSpace, table lifecycleTable, from, command string) (string, error) {
	if to, ok := table[from][command]; ok {
		return to, nil
	}
	allowed := make([]TransitionAlternative, 0, len(table[from]))
	for legalCommand, to := range table[from] {
		allowed = append(allowed, TransitionAlternative{Command: legalCommand, To: to})
	}
	sort.Slice(allowed, func(i, j int) bool { return allowed[i].Command < allowed[j].Command })
	return "", &ErrInvalidTransition{Space: space, From: from, Command: command, Allowed: allowed}
}

func alternatives(table lifecycleTable, from string) []TransitionAlternative {
	result := make([]TransitionAlternative, 0, len(table[from]))
	for command, to := range table[from] {
		result = append(result, TransitionAlternative{Command: command, To: to})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Command < result[j].Command })
	return result
}

func TransitionTask(from TaskState, command TaskCommand) (TaskState, error) {
	to, err := transition(TaskLifecycle, taskLifecycleTable, string(from), string(command))
	return TaskState(to), err
}

// TransitionConflictDispatch selects the canonical first-dispatch or recovery
// edge for an unresolved conflict episode. A terminal conflict-fix attempt can
// leave the task queued or running; those projections recover on the existing
// refresh machinery instead of replaying the approved-only dispatch edge.
func TransitionConflictDispatch(from TaskState) (TaskState, TaskCommand, error) {
	command := TaskConflictDispatch
	if from != TaskApproved {
		command = TaskRecoverRefresh
	}
	to, err := TransitionTask(from, command)
	return to, command, err
}

func TransitionWorkOrder(from WorkOrderState, command WorkOrderCommand) (WorkOrderState, error) {
	to, err := transition(WorkOrderLifecycle, workOrderLifecycleTable, string(from), string(command))
	return WorkOrderState(to), err
}

func TaskTransitionAlternatives(from TaskState) []TransitionAlternative {
	return alternatives(taskLifecycleTable, string(from))
}

func WorkOrderTransitionAlternatives(from WorkOrderState) []TransitionAlternative {
	return alternatives(workOrderLifecycleTable, string(from))
}

func TransitionJob(from JobState, command string) (JobState, error) {
	to, err := transition(JobLifecycle, jobLifecycleTable, string(from), command)
	return JobState(to), err
}

// GitHubPublicationSkipCommand ends an open issue publication as skipped.
const GitHubPublicationSkipCommand = "publication.skip"

func TransitionGitHubPublication(from GitHubPublicationState, command string) (GitHubPublicationState, error) {
	table := publicationLifecycleTable(string(GitHubPublicationQueued), string(GitHubPublicationRetrying), string(GitHubPublicationPublished), string(GitHubPublicationFailed))
	// Only an issue publication can end skipped, from any unpublished state.
	for _, open := range []GitHubPublicationState{GitHubPublicationQueued, GitHubPublicationRetrying, GitHubPublicationFailed} {
		table[string(open)][GitHubPublicationSkipCommand] = string(GitHubPublicationSkipped)
	}
	to, err := transition(GitHubPublicationLifecycle, table, string(from), command)
	return GitHubPublicationState(to), err
}

func TransitionReviewPublication(from ReviewPublicationState, command string) (ReviewPublicationState, error) {
	table := publicationLifecycleTable(string(ReviewPublicationQueued), string(ReviewPublicationRetrying), string(ReviewPublicationPublished), string(ReviewPublicationFailed))
	to, err := transition(ReviewPublicationLifecycle, table, string(from), command)
	return ReviewPublicationState(to), err
}

func TaskStates() []TaskState {
	return []TaskState{TaskClaiming, TaskQueued, TaskRunning, TaskAwaiting, TaskApproved, TaskMerged, TaskClosed, TaskParked}
}

func WorkOrderStates() []WorkOrderState {
	return []WorkOrderState{WorkOrderQueued, WorkOrderClaimed, WorkOrderSubmitted, WorkOrderCompleted, WorkOrderCancelled, WorkOrderStale, WorkOrderTimedOut}
}

// LifecycleStateDiagram generates the requirements UI diagram directly from
// the canonical transition tables, so documentation cannot drift from the
// machine that admits lifecycle commands (component-task-lifecycle).
func LifecycleStateDiagram() string {
	var out strings.Builder
	out.WriteString("stateDiagram-v2\n")
	writeLifecycleDiagram(&out, "Task", "task", taskLifecycleTable)
	writeLifecycleDiagram(&out, "Work order", "order", workOrderLifecycleTable)
	return out.String()
}

func writeLifecycleDiagram(out *strings.Builder, label, prefix string, table lifecycleTable) {
	fmt.Fprintf(out, "  state %q as %s_lifecycle {\n", label, prefix)
	states := make([]string, 0, len(table))
	for from := range table {
		states = append(states, from)
	}
	sort.Strings(states)
	for _, from := range states {
		commands := make([]string, 0, len(table[from]))
		for command := range table[from] {
			commands = append(commands, command)
		}
		sort.Strings(commands)
		for _, command := range commands {
			to := table[from][command]
			source := prefix + "_" + strings.ReplaceAll(from, "-", "_")
			if from == "" {
				source = "[*]"
			}
			target := prefix + "_" + strings.ReplaceAll(to, "-", "_")
			fmt.Fprintf(out, "    %s --> %s: %s\n", source, target, command)
		}
	}
	out.WriteString("  }\n")
}

// req-task-lifecycle-and-queue AC-7.4: terminal publication outcomes never
// reopen, including when a discarded queue stream is encountered at startup.
var pullRequestCloseLifecycleTable = lifecycleTable{
	"queued":   {"retrying": "retrying", "failed": "failed"},
	"retrying": {"retrying": "retrying", "closed": "closed", "skipped": "skipped", "failed": "failed"},
}

func ValidatePullRequestCloseTransition(from, to string) error {
	if _, ok := pullRequestCloseLifecycleTable[from][to]; !ok {
		return fmt.Errorf("invalid pull request close transition %s -> %s", from, to)
	}
	return nil
}

// TransitionVerificationDelivery implements component-verification-publication.
func TransitionVerificationDelivery(from, command string) (string, error) {
	table := map[string]map[string]string{
		"pending":    {"attempt": "retrying", "supersede": "superseded"},
		"retrying":   {"retry_error": "retrying", "attempt": "retrying", "publish": "published", "fail": "failed", "supersede": "superseded"},
		"published":  {"retry": "pending", "supersede": "superseded"},
		"failed":     {"retry": "pending", "supersede": "superseded"},
		"superseded": {},
	}
	return transition(LifecycleSpace("verification_delivery"), table, from, command)
}
