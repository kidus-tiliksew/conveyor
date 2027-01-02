package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/insight"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// taskDetailCountingStore counts every store.Store method a request calls,
// so a call vector covers the whole store surface rather than a chosen
// subset (component-http-api, Request-scoped detail reads). The method set
// below is mechanical: one counted pass-through per store.Store method.
type taskDetailCountingStore struct {
	store.Store
	mu    sync.Mutex
	calls map[string]int
}

func newTaskDetailCountingStore(inner store.Store) *taskDetailCountingStore {
	return &taskDetailCountingStore{Store: inner, calls: map[string]int{}}
}

func (c *taskDetailCountingStore) count(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls[name]++
}

func (c *taskDetailCountingStore) reset() map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.calls
	c.calls = map[string]int{}
	return out
}

func (c *taskDetailCountingStore) ReadVerificationReviews(ctx context.Context, refs []store.VerificationReviewRef) (map[string]store.VerificationReviewState, error) {
	c.count("ReadVerificationReviews")
	return c.Store.(store.VerificationReviewBatchReader).ReadVerificationReviews(ctx, refs)
}

func (c *taskDetailCountingStore) ReadVerificationReview(ctx context.Context, taskID, orderID string) (store.VerificationReviewState, error) {
	c.count("ReadVerificationReview")
	return c.Store.(store.VerificationReviewReader).ReadVerificationReview(ctx, taskID, orderID)
}

func (c *taskDetailCountingStore) WriteImplementerEvidence(a0 context.Context, a1 store.ImplementerEvidenceRequest) (store.ImplementerEvidenceResult, error) {
	c.count("WriteImplementerEvidence")
	return c.Store.WriteImplementerEvidence(a0, a1)
}

func (c *taskDetailCountingStore) ExpireImplementerUploads(a0 context.Context, a1 int) (int, error) {
	c.count("ExpireImplementerUploads")
	return c.Store.ExpireImplementerUploads(a0, a1)
}

// The paged artifact and blueprint reads, and the reads a blueprint page joins.
func (c *taskDetailCountingStore) ListArtifactPage(a0 context.Context, a1 store.PageQuery) ([]core.Artifact, int, error) {
	c.count("ListArtifactPage")
	return c.Store.ListArtifactPage(a0, a1)
}

func (c *taskDetailCountingStore) ListBlueprintPage(a0 context.Context, a1 store.PageQuery) ([]core.Task, int, error) {
	c.count("ListBlueprintPage")
	return c.Store.ListBlueprintPage(a0, a1)
}

func (c *taskDetailCountingStore) ListBlueprintLinks(a0 context.Context, a1 []string) ([]core.RequirementServesLink, error) {
	c.count("ListBlueprintLinks")
	return c.Store.ListBlueprintLinks(a0, a1)
}

func (c *taskDetailCountingStore) ListBlueprintRequirements(a0 context.Context, a1 []string) ([]core.Requirement, error) {
	c.count("ListBlueprintRequirements")
	return c.Store.ListBlueprintRequirements(a0, a1)
}

func (c *taskDetailCountingStore) ListBlueprintSessions(a0 context.Context, a1 []string) ([]core.PlanningSession, error) {
	c.count("ListBlueprintSessions")
	return c.Store.ListBlueprintSessions(a0, a1)
}

func (c *taskDetailCountingStore) AbandonPlanningSession(a0 context.Context, a1 string, a2 ...string) (core.PlanningSession, error) {
	c.count("AbandonPlanningSession")
	return c.Store.AbandonPlanningSession(a0, a1, a2...)
}

func (c *taskDetailCountingStore) AcceptReviewDecisionCommand(a0 context.Context, a1 taskops.TaskLease, a2 core.ReviewDecision) error {
	c.count("AcceptReviewDecisionCommand")
	return c.Store.AcceptReviewDecisionCommand(a0, a1, a2)
}

func (c *taskDetailCountingStore) AcknowledgeRequirementStaleness(a0 context.Context, a1 core.RequirementStalenessAcknowledgment) (core.RequirementStalenessAcknowledgment, error) {
	c.count("AcknowledgeRequirementStaleness")
	return c.Store.AcknowledgeRequirementStaleness(a0, a1)
}

func (c *taskDetailCountingStore) AddReviewSeatsCommand(a0 context.Context, a1 taskops.TaskLease, a2 store.ReviewSeatAdditionRequest) (store.ReviewSeatAdditionResult, error) {
	c.count("AddReviewSeatsCommand")
	return c.Store.AddReviewSeatsCommand(a0, a1, a2)
}

func (c *taskDetailCountingStore) AddTaskDependency(a0 context.Context, a1 store.DependencyAdditionRequest) (store.DependencyAdditionResult, error) {
	c.count("AddTaskDependency")
	return c.Store.AddTaskDependency(a0, a1)
}

func (c *taskDetailCountingStore) AdvanceTaskRefreshHead(a0 context.Context, a1 string, a2 string) error {
	c.count("AdvanceTaskRefreshHead")
	return c.Store.AdvanceTaskRefreshHead(a0, a1, a2)
}

func (c *taskDetailCountingStore) AppendEvent(a0 context.Context, a1 core.Event) error {
	c.count("AppendEvent")
	return c.Store.AppendEvent(a0, a1)
}

func (c *taskDetailCountingStore) AppendPlanningMessage(a0 context.Context, a1 core.PlanningMessage) (core.PlanningMessage, error) {
	c.count("AppendPlanningMessage")
	return c.Store.AppendPlanningMessage(a0, a1)
}

func (c *taskDetailCountingStore) ApplyTaskCommand(a0 context.Context, a1 taskops.TaskLease, a2 string, a3 taskops.Command) (core.Task, error) {
	c.count("ApplyTaskCommand")
	return c.Store.ApplyTaskCommand(a0, a1, a2, a3)
}

func (c *taskDetailCountingStore) ApplyWorkOrderClock(a0 context.Context, a1 taskops.TaskLease, a2 string, a3 time.Time) (int, error) {
	c.count("ApplyWorkOrderClock")
	return c.Store.ApplyWorkOrderClock(a0, a1, a2, a3)
}

func (c *taskDetailCountingStore) ApprovePlanningBundle(a0 context.Context, a1 string) (core.PlanningBundle, error) {
	c.count("ApprovePlanningBundle")
	return c.Store.ApprovePlanningBundle(a0, a1)
}

func (c *taskDetailCountingStore) ApproveSpecVersion(a0 context.Context, a1 string, a2 int) error {
	c.count("ApproveSpecVersion")
	return c.Store.ApproveSpecVersion(a0, a1, a2)
}

func (c *taskDetailCountingStore) ApproveSpecVersionAndMaterialize(a0 context.Context, a1 string, a2 int) ([]core.Task, error) {
	c.count("ApproveSpecVersionAndMaterialize")
	return c.Store.ApproveSpecVersionAndMaterialize(a0, a1, a2)
}

func (c *taskDetailCountingStore) ArchiveRequirement(a0 context.Context, a1 string, a2 string, a3 []string) error {
	c.count("ArchiveRequirement")
	return c.Store.ArchiveRequirement(a0, a1, a2, a3)
}

func (c *taskDetailCountingStore) ArchiveSystemDesign(a0 context.Context, a1 string, a2 string, a3 []string) error {
	c.count("ArchiveSystemDesign")
	return c.Store.ArchiveSystemDesign(a0, a1, a2, a3)
}

func (c *taskDetailCountingStore) AttachSubmissionGovernance(a0 context.Context, a1 string, a2 string, a3 []string, a4 store.SubmissionGovernanceAttribution) (core.SubmissionGovernanceResult, error) {
	c.count("AttachSubmissionGovernance")
	return c.Store.AttachSubmissionGovernance(a0, a1, a2, a3, a4)
}

func (c *taskDetailCountingStore) AttachTaskBranch(a0 context.Context, a1 string, a2 string) (core.Task, error) {
	c.count("AttachTaskBranch")
	return c.Store.AttachTaskBranch(a0, a1, a2)
}

func (c *taskDetailCountingStore) AutomaticPublicationRetryCommand(a0 context.Context, a1 taskops.TaskLease, a2 store.AutomaticPublicationRetry, a3 time.Time) (bool, error) {
	c.count("AutomaticPublicationRetryCommand")
	return c.Store.AutomaticPublicationRetryCommand(a0, a1, a2, a3)
}

func (c *taskDetailCountingStore) BindTaskApproval(a0 context.Context, a1 string, a2 string) error {
	c.count("BindTaskApproval")
	return c.Store.BindTaskApproval(a0, a1, a2)
}

func (c *taskDetailCountingStore) CancelPlanRevisionWorkOrderCommand(a0 context.Context, a1 taskops.TaskLease, a2 string, a3 string) (core.WorkOrder, error) {
	c.count("CancelPlanRevisionWorkOrderCommand")
	return c.Store.CancelPlanRevisionWorkOrderCommand(a0, a1, a2, a3)
}

func (c *taskDetailCountingStore) CancelTaskCommand(a0 context.Context, a1 taskops.TaskLease, a2 core.Intervention) (core.Task, error) {
	c.count("CancelTaskCommand")
	return c.Store.CancelTaskCommand(a0, a1, a2)
}

func (c *taskDetailCountingStore) ChangeTaskPolicyCommand(a0 context.Context, a1 taskops.TaskLease, a2 store.SetupChangeRequest) (store.SetupChangeResult, error) {
	c.count("ChangeTaskPolicyCommand")
	return c.Store.ChangeTaskPolicyCommand(a0, a1, a2)
}

func (c *taskDetailCountingStore) ClaimBaseConflictCheck(a0 context.Context, a1 string, a2 time.Time) (bool, error) {
	c.count("ClaimBaseConflictCheck")
	return c.Store.ClaimBaseConflictCheck(a0, a1, a2)
}

func (c *taskDetailCountingStore) ClaimWorkOrderCommand(a0 context.Context, a1 taskops.TaskLease, a2 string, a3 core.WorkOrderClaim) (core.WorkOrder, error) {
	c.count("ClaimWorkOrderCommand")
	return c.Store.ClaimWorkOrderCommand(a0, a1, a2, a3)
}

func (c *taskDetailCountingStore) ConfirmDecision(a0 context.Context, a1 string) (core.Decision, error) {
	c.count("ConfirmDecision")
	return c.Store.ConfirmDecision(a0, a1)
}

func (c *taskDetailCountingStore) ConfirmRequirementServes(a0 context.Context, a1 string, a2 string) (core.RequirementServesLink, error) {
	c.count("ConfirmRequirementServes")
	return c.Store.ConfirmRequirementServes(a0, a1, a2)
}

func (c *taskDetailCountingStore) ConfirmRequirementVersion(a0 context.Context, a1 string, a2 int, a3 ...int) (core.Requirement, core.RequirementVersion, error) {
	c.count("ConfirmRequirementVersion")
	return c.Store.ConfirmRequirementVersion(a0, a1, a2, a3...)
}

func (c *taskDetailCountingStore) ConfirmSystemDesignVersion(a0 context.Context, a1 string, a2 int, a3 ...int) (core.SystemDesign, core.SystemDesignVersion, error) {
	c.count("ConfirmSystemDesignVersion")
	return c.Store.ConfirmSystemDesignVersion(a0, a1, a2, a3...)
}

func (c *taskDetailCountingStore) ConfirmTaskContextProposal(a0 context.Context, a1 string, a2 core.TaskContextProposalTargetKind, a3 string) (core.TaskContextProposal, error) {
	c.count("ConfirmTaskContextProposal")
	return c.Store.ConfirmTaskContextProposal(a0, a1, a2, a3)
}

func (c *taskDetailCountingStore) CountEvents(a0 context.Context, a1 string, a2 string) (int, error) {
	c.count("CountEvents")
	return c.Store.CountEvents(a0, a1, a2)
}

func (c *taskDetailCountingStore) CountEventsSinceHumanIntervention(a0 context.Context, a1 string, a2 string) (int, error) {
	c.count("CountEventsSinceHumanIntervention")
	return c.Store.CountEventsSinceHumanIntervention(a0, a1, a2)
}

func (c *taskDetailCountingStore) CountOperatorAttention(a0 context.Context) (int, error) {
	c.count("CountOperatorAttention")
	return c.Store.CountOperatorAttention(a0)
}

func (c *taskDetailCountingStore) CreateArtifact(a0 context.Context, a1 core.Artifact, a2 []uint8) (core.Artifact, error) {
	c.count("CreateArtifact")
	return c.Store.CreateArtifact(a0, a1, a2)
}

func (c *taskDetailCountingStore) CreateConflictFixCommand(a0 context.Context, a1 taskops.TaskLease, a2 store.ConflictFixRequest) (store.ConflictFixResult, error) {
	c.count("CreateConflictFixCommand")
	return c.Store.CreateConflictFixCommand(a0, a1, a2)
}

func (c *taskDetailCountingStore) CreateIntervention(a0 context.Context, a1 core.Intervention) error {
	c.count("CreateIntervention")
	return c.Store.CreateIntervention(a0, a1)
}

func (c *taskDetailCountingStore) CreateJob(a0 context.Context, a1 core.Job) error {
	c.count("CreateJob")
	return c.Store.CreateJob(a0, a1)
}

func (c *taskDetailCountingStore) CreatePlanningBundle(a0 context.Context, a1 core.PlanningBundle) (core.PlanningBundle, error) {
	c.count("CreatePlanningBundle")
	return c.Store.CreatePlanningBundle(a0, a1)
}

func (c *taskDetailCountingStore) CreatePlanningSession(a0 context.Context, a1 core.PlanningSession) (core.PlanningSession, error) {
	c.count("CreatePlanningSession")
	return c.Store.CreatePlanningSession(a0, a1)
}

func (c *taskDetailCountingStore) CreateReferenceDocument(a0 context.Context, a1 core.ReferenceDocument, a2 core.ReferenceDocumentVersion) (core.ReferenceDocument, core.ReferenceDocumentVersion, error) {
	c.count("CreateReferenceDocument")
	return c.Store.CreateReferenceDocument(a0, a1, a2)
}

func (c *taskDetailCountingStore) CreateRequirement(a0 context.Context, a1 core.Requirement, a2 core.RequirementVersion) (core.Requirement, core.RequirementVersion, error) {
	c.count("CreateRequirement")
	return c.Store.CreateRequirement(a0, a1, a2)
}

func (c *taskDetailCountingStore) CreateReviewRoundCommand(a0 context.Context, a1 taskops.TaskLease, a2 string, a3 store.ReviewRoundSeatResolution, a4 []core.Job, a5 []core.WorkOrder) error {
	c.count("CreateReviewRoundCommand")
	return c.Store.CreateReviewRoundCommand(a0, a1, a2, a3, a4, a5)
}

func (c *taskDetailCountingStore) CreateSpecVersion(a0 context.Context, a1 core.SpecVersion) (core.SpecVersion, error) {
	c.count("CreateSpecVersion")
	return c.Store.CreateSpecVersion(a0, a1)
}

func (c *taskDetailCountingStore) CreateStageWorkOrderCommand(a0 context.Context, a1 taskops.TaskLease, a2 core.Job, a3 core.WorkOrder) (bool, error) {
	c.count("CreateStageWorkOrderCommand")
	return c.Store.CreateStageWorkOrderCommand(a0, a1, a2, a3)
}

func (c *taskDetailCountingStore) CreateSystemDesign(a0 context.Context, a1 core.SystemDesign, a2 core.SystemDesignVersion) (core.SystemDesign, core.SystemDesignVersion, error) {
	c.count("CreateSystemDesign")
	return c.Store.CreateSystemDesign(a0, a1, a2)
}

func (c *taskDetailCountingStore) CreateTask(a0 context.Context, a1 core.Task) error {
	c.count("CreateTask")
	return c.Store.CreateTask(a0, a1)
}

func (c *taskDetailCountingStore) CreateTaskWithAttachments(a0 context.Context, a1 core.Task, a2 []string, a3 store.TaskContextInput, a4 []store.ArtifactUpload) error {
	c.count("CreateTaskWithAttachments")
	return c.Store.CreateTaskWithAttachments(a0, a1, a2, a3, a4)
}

func (c *taskDetailCountingStore) CreateTaskWithDependencies(a0 context.Context, a1 core.Task, a2 []string) error {
	c.count("CreateTaskWithDependencies")
	return c.Store.CreateTaskWithDependencies(a0, a1, a2)
}

func (c *taskDetailCountingStore) CreateTaskWithDependenciesAndContext(a0 context.Context, a1 core.Task, a2 []string, a3 store.TaskContextInput) error {
	c.count("CreateTaskWithDependenciesAndContext")
	return c.Store.CreateTaskWithDependenciesAndContext(a0, a1, a2, a3)
}

func (c *taskDetailCountingStore) CreateWorkOrderCommand(a0 context.Context, a1 taskops.TaskLease, a2 core.WorkOrder) error {
	c.count("CreateWorkOrderCommand")
	return c.Store.CreateWorkOrderCommand(a0, a1, a2)
}

func (c *taskDetailCountingStore) DeleteReferenceDocument(a0 context.Context, a1 string) error {
	c.count("DeleteReferenceDocument")
	return c.Store.DeleteReferenceDocument(a0, a1)
}

func (c *taskDetailCountingStore) DismissDecision(a0 context.Context, a1 string) (core.Decision, error) {
	c.count("DismissDecision")
	return c.Store.DismissDecision(a0, a1)
}

func (c *taskDetailCountingStore) DismissDecisionSupersessionSweep(a0 context.Context, a1 string, a2 string, a3 string) (core.DecisionSupersessionSweepEntry, error) {
	c.count("DismissDecisionSupersessionSweep")
	return c.Store.DismissDecisionSupersessionSweep(a0, a1, a2, a3)
}

func (c *taskDetailCountingStore) DismissRequirementServes(a0 context.Context, a1 string, a2 string) (core.RequirementServesLink, error) {
	c.count("DismissRequirementServes")
	return c.Store.DismissRequirementServes(a0, a1, a2)
}

func (c *taskDetailCountingStore) DismissRequirementVersion(a0 context.Context, a1 string, a2 int) (core.Requirement, core.RequirementVersion, error) {
	c.count("DismissRequirementVersion")
	return c.Store.DismissRequirementVersion(a0, a1, a2)
}

func (c *taskDetailCountingStore) DismissSystemDesignVersion(a0 context.Context, a1 string, a2 int) (core.SystemDesign, core.SystemDesignVersion, error) {
	c.count("DismissSystemDesignVersion")
	return c.Store.DismissSystemDesignVersion(a0, a1, a2)
}

func (c *taskDetailCountingStore) DismissTaskContextProposal(a0 context.Context, a1 string, a2 core.TaskContextProposalTargetKind, a3 string) (core.TaskContextProposal, error) {
	c.count("DismissTaskContextProposal")
	return c.Store.DismissTaskContextProposal(a0, a1, a2, a3)
}

func (c *taskDetailCountingStore) EnsureTaskEnqueued(a0 context.Context, a1 string) error {
	c.count("EnsureTaskEnqueued")
	return c.Store.EnsureTaskEnqueued(a0, a1)
}

func (c *taskDetailCountingStore) FinalizePlanningSession(a0 context.Context, a1 store.PlanningFinalizeRequest) (core.PlanningSession, error) {
	c.count("FinalizePlanningSession")
	return c.Store.FinalizePlanningSession(a0, a1)
}

func (c *taskDetailCountingStore) GetApprovedSpecVersion(a0 context.Context, a1 string) (core.SpecVersion, bool, error) {
	c.count("GetApprovedSpecVersion")
	return c.Store.GetApprovedSpecVersion(a0, a1)
}

func (c *taskDetailCountingStore) GetArtifact(a0 context.Context, a1 string) (core.Artifact, []uint8, error) {
	c.count("GetArtifact")
	return c.Store.GetArtifact(a0, a1)
}

func (c *taskDetailCountingStore) GetArtifactForPlanningSession(a0 context.Context, a1 string, a2 string) (core.Artifact, []uint8, error) {
	c.count("GetArtifactForPlanningSession")
	return c.Store.GetArtifactForPlanningSession(a0, a1, a2)
}

func (c *taskDetailCountingStore) GetDecision(a0 context.Context, a1 string) (core.Decision, error) {
	c.count("GetDecision")
	return c.Store.GetDecision(a0, a1)
}

func (c *taskDetailCountingStore) GetDocumentationGateEvidence(a0 context.Context, a1 string, a2 string) (core.DocumentationGateEvidence, error) {
	c.count("GetDocumentationGateEvidence")
	return c.Store.GetDocumentationGateEvidence(a0, a1, a2)
}

func (c *taskDetailCountingStore) GetGitHubLifecycle(a0 context.Context, a1 string) (core.GitHubLifecycle, bool, error) {
	c.count("GetGitHubLifecycle")
	return c.Store.GetGitHubLifecycle(a0, a1)
}

func (c *taskDetailCountingStore) GetLatestJob(a0 context.Context, a1 string) (core.Job, bool, error) {
	c.count("GetLatestJob")
	return c.Store.GetLatestJob(a0, a1)
}

func (c *taskDetailCountingStore) GetLatestSpecVersion(a0 context.Context, a1 string) (core.SpecVersion, bool, error) {
	c.count("GetLatestSpecVersion")
	return c.Store.GetLatestSpecVersion(a0, a1)
}

func (c *taskDetailCountingStore) GetPlanningBundle(a0 context.Context, a1 string) (core.PlanningBundle, error) {
	c.count("GetPlanningBundle")
	return c.Store.GetPlanningBundle(a0, a1)
}

func (c *taskDetailCountingStore) GetPlanningSession(a0 context.Context, a1 string) (core.PlanningSession, error) {
	c.count("GetPlanningSession")
	return c.Store.GetPlanningSession(a0, a1)
}

func (c *taskDetailCountingStore) GetPullRequestClose(a0 context.Context, a1 string) (core.PullRequestClose, bool, error) {
	c.count("GetPullRequestClose")
	return c.Store.GetPullRequestClose(a0, a1)
}

func (c *taskDetailCountingStore) GetReferenceDocument(a0 context.Context, a1 string) (core.ReferenceDocument, error) {
	c.count("GetReferenceDocument")
	return c.Store.GetReferenceDocument(a0, a1)
}

func (c *taskDetailCountingStore) GetReferenceDocumentVersion(a0 context.Context, a1 string, a2 int) (core.ReferenceDocumentVersion, error) {
	c.count("GetReferenceDocumentVersion")
	return c.Store.GetReferenceDocumentVersion(a0, a1, a2)
}

func (c *taskDetailCountingStore) GetRequirement(a0 context.Context, a1 string) (core.Requirement, error) {
	c.count("GetRequirement")
	return c.Store.GetRequirement(a0, a1)
}

func (c *taskDetailCountingStore) GetRequirementInsightHeadline(a0 context.Context, a1 string) (store.RequirementInsightHeadline, error) {
	c.count("GetRequirementInsightHeadline")
	return c.Store.GetRequirementInsightHeadline(a0, a1)
}

func (c *taskDetailCountingStore) GetRequirementVersion(a0 context.Context, a1 string, a2 int) (core.RequirementVersion, error) {
	c.count("GetRequirementVersion")
	return c.Store.GetRequirementVersion(a0, a1, a2)
}

func (c *taskDetailCountingStore) GetReviewPublication(a0 context.Context, a1 string) (core.ReviewPublication, error) {
	c.count("GetReviewPublication")
	return c.Store.GetReviewPublication(a0, a1)
}

func (c *taskDetailCountingStore) GetSpecVersion(a0 context.Context, a1 string, a2 int) (core.SpecVersion, bool, error) {
	c.count("GetSpecVersion")
	return c.Store.GetSpecVersion(a0, a1, a2)
}

func (c *taskDetailCountingStore) GetSystemDesign(a0 context.Context, a1 string) (core.SystemDesign, error) {
	c.count("GetSystemDesign")
	return c.Store.GetSystemDesign(a0, a1)
}

func (c *taskDetailCountingStore) GetSystemDesignVersion(a0 context.Context, a1 string, a2 int) (core.SystemDesignVersion, error) {
	c.count("GetSystemDesignVersion")
	return c.Store.GetSystemDesignVersion(a0, a1, a2)
}

func (c *taskDetailCountingStore) GetTask(a0 context.Context, a1 string) (core.Task, error) {
	c.count("GetTask")
	return c.Store.GetTask(a0, a1)
}

func (c *taskDetailCountingStore) FirstCrateRetargetBase(ctx context.Context, taskID string) (string, error) {
	c.count("FirstCrateRetargetBase")
	return c.Store.FirstCrateRetargetBase(ctx, taskID)
}

func (c *taskDetailCountingStore) GetTaskByIntakeKey(a0 context.Context, a1 string) (core.Task, bool, error) {
	c.count("GetTaskByIntakeKey")
	return c.Store.GetTaskByIntakeKey(a0, a1)
}

func (c *taskDetailCountingStore) GetTranscript(a0 context.Context, a1 string) (core.Transcript, error) {
	c.count("GetTranscript")
	return c.Store.GetTranscript(a0, a1)
}

func (c *taskDetailCountingStore) GetWorkOrder(a0 context.Context, a1 string) (core.WorkOrder, error) {
	c.count("GetWorkOrder")
	return c.Store.GetWorkOrder(a0, a1)
}

func (c *taskDetailCountingStore) IsDurable() bool {
	c.count("IsDurable")
	return c.Store.IsDurable()
}

func (c *taskDetailCountingStore) LineageNodeExists(a0 context.Context, a1 core.LineageNode) (bool, error) {
	c.count("LineageNodeExists")
	return c.Store.LineageNodeExists(a0, a1)
}

func (c *taskDetailCountingStore) ListActiveSystemDesignDriftCounts(a0 context.Context) (map[string]int, error) {
	c.count("ListActiveSystemDesignDriftCounts")
	return c.Store.ListActiveSystemDesignDriftCounts(a0)
}

func (c *taskDetailCountingStore) ListActivityMarkers(a0 context.Context) ([]store.ActivityMarker, error) {
	c.count("ListActivityMarkers")
	return c.Store.ListActivityMarkers(a0)
}

func (c *taskDetailCountingStore) ListActivityMarkersForTasks(a0 context.Context, a1 []string) ([]store.ActivityMarker, error) {
	c.count("ListActivityMarkersForTasks")
	return c.Store.ListActivityMarkersForTasks(a0, a1)
}

func (c *taskDetailCountingStore) ListArtifacts(a0 context.Context) ([]core.Artifact, error) {
	c.count("ListArtifacts")
	return c.Store.ListArtifacts(a0)
}

func (c *taskDetailCountingStore) ListArtifactsForLineage(a0 context.Context, a1 []core.LineageNode) ([]core.Artifact, error) {
	c.count("ListArtifactsForLineage")
	return c.Store.ListArtifactsForLineage(a0, a1)
}

func (c *taskDetailCountingStore) ListAutomaticPublicationRetries(a0 context.Context, a1 time.Time) ([]store.AutomaticPublicationRetry, error) {
	c.count("ListAutomaticPublicationRetries")
	return c.Store.ListAutomaticPublicationRetries(a0, a1)
}

func (c *taskDetailCountingStore) ListAutomaticReviewEvents(a0 context.Context, a1 []string) (map[string][]core.Event, error) {
	c.count("ListAutomaticReviewEvents")
	return c.Store.ListAutomaticReviewEvents(a0, a1)
}

func (c *taskDetailCountingStore) ListBlockingTaskIDs(a0 context.Context, a1 string) ([]string, error) {
	c.count("ListBlockingTaskIDs")
	return c.Store.ListBlockingTaskIDs(a0, a1)
}

func (c *taskDetailCountingStore) ListCallerAttentionTaskPage(a0 context.Context, a1 store.CallerAttentionQuery) (store.TaskPage, error) {
	c.count("ListCallerAttentionTaskPage")
	return c.Store.ListCallerAttentionTaskPage(a0, a1)
}

func (c *taskDetailCountingStore) ListCheckpointContextCandidates(a0 context.Context, a1 string) ([]store.CheckpointContextCandidate, error) {
	c.count("ListCheckpointContextCandidates")
	return c.Store.ListCheckpointContextCandidates(a0, a1)
}

func (c *taskDetailCountingStore) ListDecisionPage(a0 context.Context, a1 store.PageQuery, a2 store.DecisionPageFilter) ([]core.Decision, int, error) {
	c.count("ListDecisionPage")
	return c.Store.ListDecisionPage(a0, a1, a2)
}

func (c *taskDetailCountingStore) ListDecisions(a0 context.Context) ([]core.Decision, error) {
	c.count("ListDecisions")
	return c.Store.ListDecisions(a0)
}

func (c *taskDetailCountingStore) ListDependencyBlockers(a0 context.Context, a1 []string) (map[string]store.DependencyBlockers, error) {
	c.count("ListDependencyBlockers")
	return c.Store.ListDependencyBlockers(a0, a1)
}

func (c *taskDetailCountingStore) ListDependentTaskIDs(a0 context.Context, a1 string) ([]string, error) {
	c.count("ListDependentTaskIDs")
	return c.Store.ListDependentTaskIDs(a0, a1)
}

func (c *taskDetailCountingStore) ListDocumentEventPage(a0 context.Context, a1 core.LineageNodeType, a2 string, a3 store.DocumentEventQuery) (store.DocumentEventPage, error) {
	c.count("ListDocumentEventPage")
	return c.Store.ListDocumentEventPage(a0, a1, a2, a3)
}

func (c *taskDetailCountingStore) ListDocumentHeads(a0 context.Context, a1 []string) (map[string]store.DocumentHead, error) {
	c.count("ListDocumentHeads")
	return c.Store.ListDocumentHeads(a0, a1)
}

func (c *taskDetailCountingStore) ListDocumentMetadata(a0 context.Context, a1 []string) (store.DocumentMetadataSet, error) {
	c.count("ListDocumentMetadata")
	return c.Store.ListDocumentMetadata(a0, a1)
}

func (c *taskDetailCountingStore) ListElapsedWorkOrderTaskIDs(a0 context.Context, a1 time.Time) ([]string, error) {
	c.count("ListElapsedWorkOrderTaskIDs")
	return c.Store.ListElapsedWorkOrderTaskIDs(a0, a1)
}

func (c *taskDetailCountingStore) ListEvents(a0 context.Context, a1 string) ([]core.Event, error) {
	c.count("ListEvents")
	return c.Store.ListEvents(a0, a1)
}

func (c *taskDetailCountingStore) ListCitedDecisions(a0 context.Context, a1 []string) (map[string]core.Decision, error) {
	c.count("ListCitedDecisions")
	return c.Store.ListCitedDecisions(a0, a1)
}

func (c *taskDetailCountingStore) ListCompactEvents(a0 context.Context, a1 string) ([]core.Event, error) {
	c.count("ListCompactEvents")
	return c.Store.ListCompactEvents(a0, a1)
}

func (c *taskDetailCountingStore) ListEventsAfter(a0 context.Context, a1 string, a2 int64) ([]core.Event, error) {
	c.count("ListEventsAfter")
	return c.Store.ListEventsAfter(a0, a1, a2)
}

func (c *taskDetailCountingStore) ListFactoryActs(a0 context.Context, a1 time.Time, a2 int) ([]nextaction.Act, error) {
	c.count("ListFactoryActs")
	return c.Store.ListFactoryActs(a0, a1, a2)
}

func (c *taskDetailCountingStore) ListGitHubLifecycleReconcileTaskIDs(a0 context.Context, a1 *time.Time) ([]string, error) {
	c.count("ListGitHubLifecycleReconcileTaskIDs")
	return c.Store.ListGitHubLifecycleReconcileTaskIDs(a0, a1)
}

func (c *taskDetailCountingStore) ListGovernanceDesigns(a0 context.Context, a1 string) ([]core.GovernanceDesignContext, error) {
	c.count("ListGovernanceDesigns")
	return c.Store.ListGovernanceDesigns(a0, a1)
}

func (c *taskDetailCountingStore) ListInterventions(a0 context.Context, a1 string) ([]core.Intervention, error) {
	c.count("ListInterventions")
	return c.Store.ListInterventions(a0, a1)
}

func (c *taskDetailCountingStore) ListJobs(a0 context.Context, a1 string) ([]core.Job, error) {
	c.count("ListJobs")
	return c.Store.ListJobs(a0, a1)
}

func (c *taskDetailCountingStore) ListLatestSpecVersionNumbers(a0 context.Context, a1 []string) (map[string]int, error) {
	c.count("ListLatestSpecVersionNumbers")
	return c.Store.ListLatestSpecVersionNumbers(a0, a1)
}

func (c *taskDetailCountingStore) ListLatestPlanSummaries(a0 context.Context, a1 []string) (map[string]store.PlanSummary, error) {
	c.count("ListLatestPlanSummaries")
	return c.Store.ListLatestPlanSummaries(a0, a1)
}

func (c *taskDetailCountingStore) ListLineageContextRecords(a0 context.Context, a1 []core.LineageNode) (store.LineageContextRecords, error) {
	c.count("ListLineageContextRecords")
	return c.Store.ListLineageContextRecords(a0, a1)
}

func (c *taskDetailCountingStore) ListLineageKindLinks(a0 context.Context, a1 core.LineageKindLinkQuery) ([]core.LineageLink, error) {
	c.count("ListLineageKindLinks")
	return c.Store.ListLineageKindLinks(a0, a1)
}

func (c *taskDetailCountingStore) ListLineageLinks(a0 context.Context) ([]core.LineageLink, error) {
	c.count("ListLineageLinks")
	return c.Store.ListLineageLinks(a0)
}

func (c *taskDetailCountingStore) ListLineageNeighborhood(a0 context.Context, a1 []core.LineageNode, a2 core.LineageTraversalBudget) ([]core.LineageLink, error) {
	c.count("ListLineageNeighborhood")
	return c.Store.ListLineageNeighborhood(a0, a1, a2)
}

func (c *taskDetailCountingStore) ListLineageNodeRecords(a0 context.Context, a1 []core.LineageNode) (map[core.LineageNode]store.LineageNodeRecord, error) {
	c.count("ListLineageNodeRecords")
	return c.Store.ListLineageNodeRecords(a0, a1)
}

func (c *taskDetailCountingStore) ListLineageNodeStatuses(a0 context.Context, a1 []core.LineageNode) (map[core.LineageNode]core.LineageNodeStatus, error) {
	c.count("ListLineageNodeStatuses")
	return c.Store.ListLineageNodeStatuses(a0, a1)
}

func (c *taskDetailCountingStore) ListLiveWorkOrders(a0 context.Context) ([]core.WorkOrder, error) {
	c.count("ListLiveWorkOrders")
	return c.Store.ListLiveWorkOrders(a0)
}

func (c *taskDetailCountingStore) ListMonitorPullRequestEventsForTasks(a0 context.Context, a1 []string) (map[string][]core.Event, error) {
	c.count("ListMonitorPullRequestEventsForTasks")
	return c.Store.ListMonitorPullRequestEventsForTasks(a0, a1)
}

func (c *taskDetailCountingStore) ListNextActionEvents(a0 context.Context, a1 []string) (map[string][]core.Event, error) {
	c.count("ListNextActionEvents")
	return c.Store.ListNextActionEvents(a0, a1)
}

func (c *taskDetailCountingStore) ListNextActionHistory(a0 context.Context, a1 []string) (map[string]store.NextActionHistory, error) {
	c.count("ListNextActionHistory")
	return c.Store.ListNextActionHistory(a0, a1)
}

func (c *taskDetailCountingStore) ListOpenDependents(a0 context.Context, a1 []string) ([]store.TaskHead, error) {
	c.count("ListOpenDependents")
	return c.Store.ListOpenDependents(a0, a1)
}

func (c *taskDetailCountingStore) ListPendingProposals(a0 context.Context) ([]core.PendingProposal, error) {
	c.count("ListPendingProposals")
	return c.Store.ListPendingProposals(a0)
}

func (c *taskDetailCountingStore) ListPendingProposalsForDocuments(ctx context.Context, ids []string) ([]core.PendingProposal, error) {
	c.count("ListPendingProposalsForDocuments")
	return c.Store.ListPendingProposalsForDocuments(ctx, ids)
}

func (c *taskDetailCountingStore) ListPlanningBundlePage(a0 context.Context, a1 store.PageQuery) ([]core.PlanningBundle, int, error) {
	c.count("ListPlanningBundlePage")
	return c.Store.ListPlanningBundlePage(a0, a1)
}

func (c *taskDetailCountingStore) ListPlanningBundles(a0 context.Context) ([]core.PlanningBundle, error) {
	c.count("ListPlanningBundles")
	return c.Store.ListPlanningBundles(a0)
}

func (c *taskDetailCountingStore) ListPlanningMessagePage(a0 context.Context, a1 string, a2 store.PageQuery) ([]core.PlanningMessage, int, error) {
	c.count("ListPlanningMessagePage")
	return c.Store.ListPlanningMessagePage(a0, a1, a2)
}

func (c *taskDetailCountingStore) ListPlanningMessages(a0 context.Context, a1 string) ([]core.PlanningMessage, error) {
	c.count("ListPlanningMessages")
	return c.Store.ListPlanningMessages(a0, a1)
}

func (c *taskDetailCountingStore) ListPlanningSessionPage(a0 context.Context, a1 store.PageQuery) ([]core.PlanningSession, int, error) {
	c.count("ListPlanningSessionPage")
	return c.Store.ListPlanningSessionPage(a0, a1)
}

func (c *taskDetailCountingStore) ListPlanningSessions(a0 context.Context) ([]core.PlanningSession, error) {
	c.count("ListPlanningSessions")
	return c.Store.ListPlanningSessions(a0)
}

func (c *taskDetailCountingStore) ListReferenceDocumentPage(a0 context.Context, a1 bool, a2 store.PageQuery) ([]core.ReferenceDocument, int, error) {
	c.count("ListReferenceDocumentPage")
	return c.Store.ListReferenceDocumentPage(a0, a1, a2)
}

func (c *taskDetailCountingStore) ListPageDesignDriftCounts(a0 context.Context, a1 []string) (map[string]int, error) {
	c.count("ListPageDesignDriftCounts")
	return c.Store.ListPageDesignDriftCounts(a0, a1)
}

func (c *taskDetailCountingStore) ListReferenceDocumentEvents(a0 context.Context, a1 string) ([]core.Event, error) {
	c.count("ListReferenceDocumentEvents")
	return c.Store.ListReferenceDocumentEvents(a0, a1)
}

func (c *taskDetailCountingStore) ListReferenceDocumentVersionPage(a0 context.Context, a1 string, a2 store.PageQuery) ([]core.ReferenceDocumentVersion, int, error) {
	c.count("ListReferenceDocumentVersionPage")
	return c.Store.ListReferenceDocumentVersionPage(a0, a1, a2)
}

func (c *taskDetailCountingStore) ListReferenceDocumentVersions(a0 context.Context, a1 string) ([]core.ReferenceDocumentVersion, error) {
	c.count("ListReferenceDocumentVersions")
	return c.Store.ListReferenceDocumentVersions(a0, a1)
}

func (c *taskDetailCountingStore) ListReferenceDocuments(a0 context.Context, a1 bool) ([]core.ReferenceDocument, error) {
	c.count("ListReferenceDocuments")
	return c.Store.ListReferenceDocuments(a0, a1)
}

func (c *taskDetailCountingStore) ListRepositoryInstallTasks(a0 context.Context, a1 string) ([]core.RepositoryInstallTask, error) {
	c.count("ListRepositoryInstallTasks")
	return c.Store.ListRepositoryInstallTasks(a0, a1)
}

func (c *taskDetailCountingStore) ListRequirementDeliveryEventsForTasks(a0 context.Context, a1 []string) (map[string][]core.Event, error) {
	c.count("ListRequirementDeliveryEventsForTasks")
	return c.Store.ListRequirementDeliveryEventsForTasks(a0, a1)
}

func (c *taskDetailCountingStore) ListRequirementDeliveryLineage(a0 context.Context, a1 string, a2 core.LineageTraversalBudget) ([]core.LineageLink, error) {
	c.count("ListRequirementDeliveryLineage")
	return c.Store.ListRequirementDeliveryLineage(a0, a1, a2)
}

func (c *taskDetailCountingStore) ListRequirementDeliveryLineageByRequirement(a0 context.Context, a1 []string, a2 core.LineageTraversalBudget) (map[string][]core.LineageLink, error) {
	c.count("ListRequirementDeliveryLineageByRequirement")
	return c.Store.ListRequirementDeliveryLineageByRequirement(a0, a1, a2)
}

func (c *taskDetailCountingStore) ListRequirementDetailTasks(a0 context.Context, a1 []string) (map[string]store.RequirementDetailTask, error) {
	c.count("ListRequirementDetailTasks")
	return c.Store.ListRequirementDetailTasks(a0, a1)
}

func (c *taskDetailCountingStore) ListRequirementEvents(a0 context.Context, a1 string) ([]core.Event, error) {
	c.count("ListRequirementEvents")
	return c.Store.ListRequirementEvents(a0, a1)
}

func (c *taskDetailCountingStore) ListRequirementServes(a0 context.Context) ([]core.RequirementServesLink, error) {
	c.count("ListRequirementServes")
	return c.Store.ListRequirementServes(a0)
}

func (c *taskDetailCountingStore) ListRequirementPage(a0 context.Context, a1 bool, a2 store.PageQuery) ([]core.Requirement, int, error) {
	c.count("ListRequirementPage")
	return c.Store.ListRequirementPage(a0, a1, a2)
}

func (c *taskDetailCountingStore) ListRequirementVersionPage(a0 context.Context, a1 string, a2 store.PageQuery) ([]core.RequirementVersion, int, error) {
	c.count("ListRequirementVersionPage")
	return c.Store.ListRequirementVersionPage(a0, a1, a2)
}

func (c *taskDetailCountingStore) ListRequirementVersions(a0 context.Context, a1 string) ([]core.RequirementVersion, error) {
	c.count("ListRequirementVersions")
	return c.Store.ListRequirementVersions(a0, a1)
}

func (c *taskDetailCountingStore) ListRequirements(a0 context.Context, a1 bool) ([]core.Requirement, error) {
	c.count("ListRequirements")
	return c.Store.ListRequirements(a0, a1)
}

func (c *taskDetailCountingStore) ListReviewRoundSeats(a0 context.Context, a1 string) ([]store.ReviewRoundSeats, error) {
	c.count("ListReviewRoundSeats")
	return c.Store.ListReviewRoundSeats(a0, a1)
}

func (c *taskDetailCountingStore) ListSystemDesignEvents(a0 context.Context, a1 string) ([]core.Event, error) {
	c.count("ListSystemDesignEvents")
	return c.Store.ListSystemDesignEvents(a0, a1)
}

func (c *taskDetailCountingStore) ListSystemDesignPage(a0 context.Context, a1 bool, a2 store.PageQuery) ([]core.SystemDesign, int, error) {
	c.count("ListSystemDesignPage")
	return c.Store.ListSystemDesignPage(a0, a1, a2)
}

func (c *taskDetailCountingStore) ListSystemDesignVersionPage(a0 context.Context, a1 string, a2 store.PageQuery) ([]core.SystemDesignVersion, int, error) {
	c.count("ListSystemDesignVersionPage")
	return c.Store.ListSystemDesignVersionPage(a0, a1, a2)
}

func (c *taskDetailCountingStore) ListSystemDesignVersions(a0 context.Context, a1 string) ([]core.SystemDesignVersion, error) {
	c.count("ListSystemDesignVersions")
	return c.Store.ListSystemDesignVersions(a0, a1)
}

func (c *taskDetailCountingStore) ListSystemDesigns(a0 context.Context, a1 bool) ([]core.SystemDesign, error) {
	c.count("ListSystemDesigns")
	return c.Store.ListSystemDesigns(a0, a1)
}

func (c *taskDetailCountingStore) ListTaskContextDesignPins(a0 context.Context, a1 []string, a2 []string) (map[string]map[string]int, error) {
	c.count("ListTaskContextDesignPins")
	return c.Store.ListTaskContextDesignPins(a0, a1, a2)
}

func (c *taskDetailCountingStore) ListTaskContextProposals(a0 context.Context, a1 string, a2 core.TaskContextProposalState) ([]core.TaskContextProposal, error) {
	c.count("ListTaskContextProposals")
	return c.Store.ListTaskContextProposals(a0, a1, a2)
}

func (c *taskDetailCountingStore) ListTaskHeads(a0 context.Context, a1 []string) (map[string]store.TaskHead, error) {
	c.count("ListTaskHeads")
	return c.Store.ListTaskHeads(a0, a1)
}

func (c *taskDetailCountingStore) ListTaskMap(a0 context.Context, a1 store.TaskMapQuery) (store.TaskMap, error) {
	c.count("ListTaskMap")
	return c.Store.ListTaskMap(a0, a1)
}

func (c *taskDetailCountingStore) ListTaskOperations(a0 context.Context, a1 store.TaskOperationsQuery) (store.TaskOperationsPage, error) {
	c.count("ListTaskOperations")
	return c.Store.ListTaskOperations(a0, a1)
}

func (c *taskDetailCountingStore) ListTaskPage(a0 context.Context, a1 store.TaskOperationsQuery) (store.TaskPage, error) {
	c.count("ListTaskPage")
	return c.Store.ListTaskPage(a0, a1)
}

func (c *taskDetailCountingStore) ListTaskWorkOrders(a0 context.Context, a1 string) ([]core.WorkOrder, error) {
	c.count("ListTaskWorkOrders")
	return c.Store.ListTaskWorkOrders(a0, a1)
}

func (c *taskDetailCountingStore) ListTaskWorkOrderAuditPins(a0 context.Context, a1 string) (map[string]store.WorkOrderAuditPins, error) {
	c.count("ListTaskWorkOrderAuditPins")
	return c.Store.ListTaskWorkOrderAuditPins(a0, a1)
}

func (c *taskDetailCountingStore) ListTaskWorkOrdersSnapshot(a0 context.Context, a1 string) ([]core.WorkOrder, error) {
	c.count("ListTaskWorkOrdersSnapshot")
	return c.Store.ListTaskWorkOrdersSnapshot(a0, a1)
}

func (c *taskDetailCountingStore) ListTaskWorkOrdersStored(a0 context.Context, a1 string) ([]core.WorkOrder, error) {
	c.count("ListTaskWorkOrdersStored")
	return c.Store.ListTaskWorkOrdersStored(a0, a1)
}

func (c *taskDetailCountingStore) ListTasks(a0 context.Context) ([]core.Task, error) {
	c.count("ListTasks")
	return c.Store.ListTasks(a0)
}

func (c *taskDetailCountingStore) ListTasksFiltered(a0 context.Context, a1 store.TaskFilter) ([]core.Task, error) {
	c.count("ListTasksFiltered")
	return c.Store.ListTasksFiltered(a0, a1)
}

func (c *taskDetailCountingStore) ListTasksFilteredWithoutBody(a0 context.Context, a1 store.TaskFilter) ([]core.Task, error) {
	c.count("ListTasksFilteredWithoutBody")
	return c.Store.ListTasksFilteredWithoutBody(a0, a1)
}

func (c *taskDetailCountingStore) ListWorkOrders(a0 context.Context) ([]core.WorkOrder, error) {
	c.count("ListWorkOrders")
	return c.Store.ListWorkOrders(a0)
}

func (c *taskDetailCountingStore) ListWorkOrdersForTasks(a0 context.Context, a1 []string) ([]core.WorkOrder, error) {
	c.count("ListWorkOrdersForTasks")
	return c.Store.ListWorkOrdersForTasks(a0, a1)
}

func (c *taskDetailCountingStore) MarkTaskApprovalStale(a0 context.Context, a1 string, a2 string, a3 string, a4 string, a5 string) (bool, error) {
	c.count("MarkTaskApprovalStale")
	return c.Store.MarkTaskApprovalStale(a0, a1, a2, a3, a4, a5)
}

func (c *taskDetailCountingStore) MergeTaskAtGateCommand(a0 context.Context, a1 taskops.TaskLease, a2 core.Intervention, a3 string, a4 core.Event, a5 *core.TaskApproval) (core.Task, error) {
	c.count("MergeTaskAtGateCommand")
	return c.Store.MergeTaskAtGateCommand(a0, a1, a2, a3, a4, a5)
}

func (c *taskDetailCountingStore) MonitorOriginsForTasks(a0 context.Context, a1 []string) (map[string]monitor.ObservationRecord, error) {
	c.count("MonitorOriginsForTasks")
	return c.Store.MonitorOriginsForTasks(a0, a1)
}

func (c *taskDetailCountingStore) PendingProposalsProjection(a0 context.Context) (store.PendingProposalsProjection, error) {
	c.count("PendingProposalsProjection")
	return c.Store.PendingProposalsProjection(a0)
}

func (c *taskDetailCountingStore) PendingProposalsProjectionPage(a0 context.Context, a1 store.PageQuery) ([]core.PendingProposal, int, error) {
	c.count("PendingProposalsProjectionPage")
	return c.Store.PendingProposalsProjectionPage(a0, a1)
}

func (c *taskDetailCountingStore) PinPlanningSessionRepo(a0 context.Context, a1 string, a2 string, a3 string) (core.PlanningSession, error) {
	c.count("PinPlanningSessionRepo")
	return c.Store.PinPlanningSessionRepo(a0, a1, a2, a3)
}

func (c *taskDetailCountingStore) PreemptWorkOrderCommand(a0 context.Context, a1 taskops.TaskLease, a2 store.WorkOrderPreemptRequest) (store.WorkOrderPreemptResult, error) {
	c.count("PreemptWorkOrderCommand")
	return c.Store.PreemptWorkOrderCommand(a0, a1, a2)
}

func (c *taskDetailCountingStore) ProposeDecision(a0 context.Context, a1 core.Decision) (core.Decision, error) {
	c.count("ProposeDecision")
	return c.Store.ProposeDecision(a0, a1)
}

func (c *taskDetailCountingStore) ProposeRequirementServes(a0 context.Context, a1 string, a2 string, a3 core.RequirementServesSource, a4 bool) (core.RequirementServesLink, error) {
	c.count("ProposeRequirementServes")
	return c.Store.ProposeRequirementServes(a0, a1, a2, a3, a4)
}

func (c *taskDetailCountingStore) ProposeRequirementVersion(a0 context.Context, a1 core.RequirementVersion) (core.RequirementVersion, error) {
	c.count("ProposeRequirementVersion")
	return c.Store.ProposeRequirementVersion(a0, a1)
}

func (c *taskDetailCountingStore) ProposeSystemDesignVersion(a0 context.Context, a1 core.SystemDesignVersion) (core.SystemDesignVersion, error) {
	c.count("ProposeSystemDesignVersion")
	return c.Store.ProposeSystemDesignVersion(a0, a1)
}

func (c *taskDetailCountingStore) ProposeTaskContext(a0 context.Context, a1 core.TaskContextProposalInput) (core.TaskContextProposal, bool, error) {
	c.count("ProposeTaskContext")
	return c.Store.ProposeTaskContext(a0, a1)
}

func (c *taskDetailCountingStore) QueueGitHubLifecycle(a0 context.Context, a1 core.GitHubLifecycle) error {
	c.count("QueueGitHubLifecycle")
	return c.Store.QueueGitHubLifecycle(a0, a1)
}

func (c *taskDetailCountingStore) QueuePullRequestClose(a0 context.Context, a1 core.PullRequestClose) error {
	c.count("QueuePullRequestClose")
	return c.Store.QueuePullRequestClose(a0, a1)
}

func (c *taskDetailCountingStore) QueueReviewPublication(a0 context.Context, a1 core.ReviewPublication) error {
	c.count("QueueReviewPublication")
	return c.Store.QueueReviewPublication(a0, a1)
}

func (c *taskDetailCountingStore) ReadRequirementInsightInputs(a0 context.Context, a1 string) (insight.Inputs, error) {
	c.count("ReadRequirementInsightInputs")
	return c.Store.ReadRequirementInsightInputs(a0, a1)
}

func (c *taskDetailCountingStore) ReadTaskEventStream(a0 context.Context, a1 store.TaskEventStreamQuery) (store.TaskEventStreamPage, error) {
	c.count("ReadTaskEventStream")
	return c.Store.ReadTaskEventStream(a0, a1)
}

func (c *taskDetailCountingStore) ReadTaskEventWindow(a0 context.Context, a1 store.TaskEventWindowQuery) (store.TaskEventWindow, error) {
	c.count("ReadTaskEventWindow")
	return c.Store.ReadTaskEventWindow(a0, a1)
}

func (c *taskDetailCountingStore) RebuildLineage(a0 context.Context, a1 core.LineageRebuildRequest) (core.LineageRebuildResult, error) {
	c.count("RebuildLineage")
	return c.Store.RebuildLineage(a0, a1)
}

func (c *taskDetailCountingStore) ReconcileGitHubLifecycles(a0 context.Context) (int, error) {
	c.count("ReconcileGitHubLifecycles")
	return c.Store.ReconcileGitHubLifecycles(a0)
}

func (c *taskDetailCountingStore) ReconcileReviewPublications(a0 context.Context) (int, error) {
	c.count("ReconcileReviewPublications")
	return c.Store.ReconcileReviewPublications(a0)
}

func (c *taskDetailCountingStore) RecordDocumentationGateEvidence(a0 context.Context, a1 core.DocumentationGateEvidence) error {
	c.count("RecordDocumentationGateEvidence")
	return c.Store.RecordDocumentationGateEvidence(a0, a1)
}

func (c *taskDetailCountingStore) RecordPlanningExplorationTokens(a0 context.Context, a1 string, a2 int) (core.PlanningSession, error) {
	c.count("RecordPlanningExplorationTokens")
	return c.Store.RecordPlanningExplorationTokens(a0, a1, a2)
}

func (c *taskDetailCountingStore) RecordReferenceDocumentConsulted(a0 context.Context, a1 string, a2 int, a3 string) error {
	c.count("RecordReferenceDocumentConsulted")
	return c.Store.RecordReferenceDocumentConsulted(a0, a1, a2, a3)
}

func (c *taskDetailCountingStore) RecordRequirementInsightHeadline(a0 context.Context, a1 store.RequirementInsightHeadline) (store.RequirementInsightHeadline, error) {
	c.count("RecordRequirementInsightHeadline")
	return c.Store.RecordRequirementInsightHeadline(a0, a1)
}

func (c *taskDetailCountingStore) RecordReviewSummaryCommand(a0 context.Context, a1 store.ReviewSummaryRequest) (store.ReviewSummaryResult, error) {
	c.count("RecordReviewSummaryCommand")
	return c.Store.RecordReviewSummaryCommand(a0, a1)
}

func (c *taskDetailCountingStore) RecordSystemDesignConsulted(a0 context.Context, a1 string, a2 int, a3 string, a4 string) error {
	c.count("RecordSystemDesignConsulted")
	return c.Store.RecordSystemDesignConsulted(a0, a1, a2, a3, a4)
}

func (c *taskDetailCountingStore) RecoverInterruptedReviewRoundCommand(a0 context.Context, a1 taskops.TaskLease, a2 store.InterruptedReviewRecoveryRequest, a3 time.Duration) (store.InterruptedReviewRecoveryResult, error) {
	c.count("RecoverInterruptedReviewRoundCommand")
	return c.Store.RecoverInterruptedReviewRoundCommand(a0, a1, a2, a3)
}

func (c *taskDetailCountingStore) RecoverWorkOrderCommand(a0 context.Context, a1 taskops.TaskLease, a2 string, a3 string, a4 string, a5 time.Duration, a6 ...*store.RecoveryRefreeze) (core.WorkOrder, error) {
	c.count("RecoverWorkOrderCommand")
	return c.Store.RecoverWorkOrderCommand(a0, a1, a2, a3, a4, a5, a6...)
}

func (c *taskDetailCountingStore) RedispatchWorkOrderCommand(a0 context.Context, a1 taskops.TaskLease, a2 string, a3 time.Duration) (core.WorkOrder, error) {
	c.count("RedispatchWorkOrderCommand")
	return c.Store.RedispatchWorkOrderCommand(a0, a1, a2, a3)
}

func (c *taskDetailCountingStore) RejectPlanningBundle(a0 context.Context, a1 string) (core.PlanningBundle, error) {
	c.count("RejectPlanningBundle")
	return c.Store.RejectPlanningBundle(a0, a1)
}

func (c *taskDetailCountingStore) ReleaseWorkerClaimCommand(a0 context.Context, a1 taskops.TaskLease, a2 string, a3 core.WorkOrderClaimIdentity, a4 core.WorkOrderRelease) (core.WorkOrder, error) {
	c.count("ReleaseWorkerClaimCommand")
	return c.Store.ReleaseWorkerClaimCommand(a0, a1, a2, a3, a4)
}

func (c *taskDetailCountingStore) RemoveTaskDependency(a0 context.Context, a1 store.DependencyRemovalRequest) (store.DependencyRemovalResult, error) {
	c.count("RemoveTaskDependency")
	return c.Store.RemoveTaskDependency(a0, a1)
}

func (c *taskDetailCountingStore) RenewWorkerClaimCommand(a0 context.Context, a1 taskops.TaskLease, a2 string, a3 core.WorkOrderClaimIdentity, a4 time.Duration) (core.WorkOrder, error) {
	c.count("RenewWorkerClaimCommand")
	return c.Store.RenewWorkerClaimCommand(a0, a1, a2, a3, a4)
}

func (c *taskDetailCountingStore) RepairArtifactMetadata(a0 context.Context, a1 store.ArtifactRepairRequest) (store.ArtifactRepairResult, error) {
	c.count("RepairArtifactMetadata")
	return c.Store.RepairArtifactMetadata(a0, a1)
}

func (c *taskDetailCountingStore) RequestChangesCommand(a0 context.Context, a1 taskops.TaskLease, a2 taskops.RequestChanges) (core.Task, error) {
	c.count("RequestChangesCommand")
	return c.Store.RequestChangesCommand(a0, a1, a2)
}

func (c *taskDetailCountingStore) RequestPlanRevisionCommand(a0 context.Context, a1 taskops.TaskLease, a2 string, a3 core.WorkOrderClaimIdentity, a4 string) (store.PlanRevisionRequestResult, error) {
	c.count("RequestPlanRevisionCommand")
	return c.Store.RequestPlanRevisionCommand(a0, a1, a2, a3, a4)
}

func (c *taskDetailCountingStore) RestoreRequirement(a0 context.Context, a1 string, a2 string) error {
	c.count("RestoreRequirement")
	return c.Store.RestoreRequirement(a0, a1, a2)
}

func (c *taskDetailCountingStore) RestoreSystemDesign(a0 context.Context, a1 string, a2 string) error {
	c.count("RestoreSystemDesign")
	return c.Store.RestoreSystemDesign(a0, a1, a2)
}

func (c *taskDetailCountingStore) RetryReviewRoundCommand(a0 context.Context, a1 taskops.TaskLease, a2 store.ReviewRoundRetryRequest, a3 store.ReviewRoundSeatResolution, a4 []core.Job, a5 []core.WorkOrder) (store.ReviewRoundRetryResult, error) {
	c.count("RetryReviewRoundCommand")
	return c.Store.RetryReviewRoundCommand(a0, a1, a2, a3, a4, a5)
}

func (c *taskDetailCountingStore) SetTaskAssigneeCommand(a0 context.Context, a1 taskops.TaskLease, a2 string, a3 string, a4 string) (core.Task, error) {
	c.count("SetTaskAssigneeCommand")
	return c.Store.SetTaskAssigneeCommand(a0, a1, a2, a3, a4)
}

func (c *taskDetailCountingStore) SkipTaskRefresh(a0 context.Context, a1 string, a2 string, a3 string) error {
	c.count("SkipTaskRefresh")
	return c.Store.SkipTaskRefresh(a0, a1, a2, a3)
}

func (c *taskDetailCountingStore) StartOverTaskCommand(a0 context.Context, a1 taskops.TaskLease, a2 core.TaskStartOverRequest) (core.TaskStartOverResult, error) {
	c.count("StartOverTaskCommand")
	return c.Store.StartOverTaskCommand(a0, a1, a2)
}

func (c *taskDetailCountingStore) SubmitImplementationCommand(a0 context.Context, a1 taskops.TaskLease, a2 store.ImplementationSubmission) (core.Job, error) {
	c.count("SubmitImplementationCommand")
	return c.Store.SubmitImplementationCommand(a0, a1, a2)
}

func (c *taskDetailCountingStore) SupersedeReferenceDocument(a0 context.Context, a1 string, a2 core.ReferenceDocumentVersion) (core.ReferenceDocumentVersion, error) {
	c.count("SupersedeReferenceDocument")
	return c.Store.SupersedeReferenceDocument(a0, a1, a2)
}

func (c *taskDetailCountingStore) UpdateGitHubLifecycle(a0 context.Context, a1 core.GitHubLifecycle) error {
	c.count("UpdateGitHubLifecycle")
	return c.Store.UpdateGitHubLifecycle(a0, a1)
}

func (c *taskDetailCountingStore) UpdateJob(a0 context.Context, a1 core.Job) error {
	c.count("UpdateJob")
	return c.Store.UpdateJob(a0, a1)
}

func (c *taskDetailCountingStore) UpdatePullRequestClose(a0 context.Context, a1 core.PullRequestClose) error {
	c.count("UpdatePullRequestClose")
	return c.Store.UpdatePullRequestClose(a0, a1)
}

func (c *taskDetailCountingStore) UpdateReviewPublication(a0 context.Context, a1 core.ReviewPublication) error {
	c.count("UpdateReviewPublication")
	return c.Store.UpdateReviewPublication(a0, a1)
}

func (c *taskDetailCountingStore) UpdateTaskClassification(a0 context.Context, a1 string, a2 string) error {
	c.count("UpdateTaskClassification")
	return c.Store.UpdateTaskClassification(a0, a1, a2)
}

func (c *taskDetailCountingStore) UpdateTaskContext(a0 context.Context, a1 string, a2 store.TaskContextChange) (core.TaskContext, error) {
	c.count("UpdateTaskContext")
	return c.Store.UpdateTaskContext(a0, a1, a2)
}

func (c *taskDetailCountingStore) ReportWorkOrderCommand(a0 context.Context, a1 taskops.TaskLease, a2 store.WorkOrderReport) (core.WorkOrder, error) {
	c.count("ReportWorkOrderCommand")
	return c.Store.ReportWorkOrderCommand(a0, a1, a2)
}

func (c *taskDetailCountingStore) UpdateWorkOrderCommand(a0 context.Context, a1 taskops.TaskLease, a2 core.WorkOrder, a3 ...core.WorkOrderCommand) error {
	c.count("UpdateWorkOrderCommand")
	return c.Store.UpdateWorkOrderCommand(a0, a1, a2, a3...)
}

func (c *taskDetailCountingStore) UpsertTranscript(a0 context.Context, a1 core.Transcript) error {
	c.count("UpsertTranscript")
	return c.Store.UpsertTranscript(a0, a1)
}

func (c *taskDetailCountingStore) ValidateTaskDependencies(a0 context.Context, a1 []string) error {
	c.count("ValidateTaskDependencies")
	return c.Store.ValidateTaskDependencies(a0, a1)
}

func (c *taskDetailCountingStore) WithPlanningSessionFinalization(a0 context.Context, a1 string, a2 func(context.Context) error) error {
	c.count("WithPlanningSessionFinalization")
	return c.Store.WithPlanningSessionFinalization(a0, a1, a2)
}

func (c *taskDetailCountingStore) WithPlanningSessionRun(a0 context.Context, a1 string, a2 func(context.Context) error) error {
	c.count("WithPlanningSessionRun")
	return c.Store.WithPlanningSessionRun(a0, a1, a2)
}

func (c *taskDetailCountingStore) WithTaskSideEffectLock(a0 context.Context, a1 string, a2 func(context.Context) error) error {
	c.count("WithTaskSideEffectLock")
	return c.Store.WithTaskSideEffectLock(a0, a1, a2)
}

// countingMemberships counts the membership decisions a request makes.
type countingMemberships struct {
	store.MembershipStore
	mu     sync.Mutex
	single int
	batch  int
}

func (c *countingMemberships) AuthorizeWorkspace(ctx context.Context, userID, workspaceID string, capability core.Capability) (bool, error) {
	c.mu.Lock()
	c.single++
	c.mu.Unlock()
	return c.MembershipStore.AuthorizeWorkspace(ctx, userID, workspaceID, capability)
}

func (c *countingMemberships) AuthorizeWorkspaceCapabilities(ctx context.Context, userID, workspaceID string, capabilities []core.Capability) (map[core.Capability]bool, error) {
	c.mu.Lock()
	c.batch++
	c.mu.Unlock()
	return c.MembershipStore.AuthorizeWorkspaceCapabilities(ctx, userID, workspaceID, capabilities)
}

// legacyTaskActivity is the task-detail assembly as it stood before
// request-scoped reads, kept verbatim as the byte-equality oracle: every
// helper re-reads what it needs, one store call per order and citation.
func legacyTaskActivity(s *Server, w http.ResponseWriter, r *http.Request) {
	bounded := false
	if values, present := r.URL.Query()["view"]; present {
		if len(values) != 1 || values[0] != "bounded" {
			http.Error(w, "view must be bounded or omitted", http.StatusBadRequest)
			return
		}
		bounded = true
	}
	id := chi.URLParam(r, "id")
	task, err := s.Store.GetTask(r.Context(), id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	fail := func(err error) { http.Error(w, "internal server error: "+err.Error(), http.StatusInternalServerError) }
	jobs, err := s.Store.ListJobs(r.Context(), id)
	if err != nil {
		fail(err)
		return
	}
	events, err := s.Store.ListEvents(r.Context(), id)
	if err != nil {
		fail(err)
		return
	}
	if task.Context, err = store.TaskContextFromEvents(r.Context(), s.Store, events); err != nil {
		fail(err)
		return
	}
	if task.Context.Proposals, err = s.Store.ListTaskContextProposals(r.Context(), id, core.TaskContextProposalProposed); err != nil {
		fail(err)
		return
	}
	interventions, err := s.Store.ListInterventions(r.Context(), id)
	if err != nil {
		fail(err)
		return
	}
	spec, hasSpec, err := s.Store.GetLatestSpecVersion(r.Context(), id)
	if err != nil {
		fail(err)
		return
	}
	var specPointer *core.SpecVersion
	if hasSpec {
		spec.MaterializedChildren = materializedChildrenForSpec(task.Children, spec.Version)
		specPointer = &spec
	}
	workOrders, err := s.Store.ListTaskWorkOrders(store.WithWorkspace(r.Context(), task.Workspace), id)
	if err != nil {
		fail(err)
		return
	}
	if workOrders == nil {
		workOrders = []core.WorkOrder{}
	}
	_, pendingPlanRevision, planErr := dispatch.PendingPlanRevisionGate(r.Context(), s.Store, id)
	if errors.Is(planErr, store.ErrPlanRevisionGateUnreadable) {
		pendingPlanRevision, planErr = true, nil
	}
	if planErr != nil {
		fail(planErr)
		return
	}
	for index := range workOrders {
		store.ApplyRecoveryRefusal(&workOrders[index], task, workOrders, pendingPlanRevision)
		if workOrders[index].Stage != core.StageImplement {
			continue
		}
		workOrders[index].BlockingTaskIDs = append([]string(nil), task.BlockingTaskIDs...)
		for _, dependency := range task.Dependencies {
			if dependency.State != core.TaskMerged && core.TaskTerminal(dependency.State) {
				workOrders[index].UnsatisfiableTaskIDs = append(workOrders[index].UnsatisfiableTaskIDs, dependency.ID)
			}
		}
		if len(workOrders[index].BlockingTaskIDs) > 0 {
			workOrders[index].Claimable = false
		}
	}
	decorateWorkOrderAgentActivity(workOrders, events)
	checkoutCommand, checkoutAvailable, checkoutGuidance := checkoutStateFromHistory(id, events)
	all, err := s.Store.ListArtifacts(r.Context())
	if err != nil {
		fail(err)
		return
	}
	attachments, verificationEvidence := make([]core.Artifact, 0), make([]core.Artifact, 0)
	for _, artifact := range all {
		if artifact.TaskID != id || artifact.Role != core.ArtifactRoleTaskContext {
			continue
		}
		artifact.DownloadURL = "/v1/artifacts/" + artifact.ID
		attachments = append(attachments, artifact)
	}
	if all, err = s.Store.ListArtifacts(r.Context()); err != nil {
		fail(err)
		return
	}
	for _, artifact := range all {
		if artifact.TaskID != id || !artifact.EligibleVerificationEvidence() {
			continue
		}
		artifact.DownloadURL = "/v1/artifacts/" + artifact.ID
		verificationEvidence = append(verificationEvidence, artifact)
	}
	var mergeReadiness *dispatch.MergeReadiness
	gateMerge := task.State == core.TaskAwaiting && task.GateKind == core.GateKindMergeApproval
	if (task.State == core.TaskApproved || gateMerge) && s.OnMergeReadiness != nil {
		var readiness dispatch.MergeReadiness
		var readinessErr error
		if gateMerge {
			readiness, readinessErr = s.mergeReadiness.read(r.Context(), task, s.OnMergeReadiness)
		} else {
			readiness, readinessErr = s.OnMergeReadiness(r.Context(), task)
		}
		if readinessErr != nil {
			http.Error(w, fmt.Sprintf("resolve merge readiness: %v", readinessErr), http.StatusServiceUnavailable)
			return
		}
		mergeReadiness = &readiness
		if refreshed, refreshErr := s.Store.GetTask(r.Context(), id); refreshErr == nil {
			task = refreshed
		}
	}
	stalled := store.StalledTask(workOrders)
	if core.TaskTerminal(task.State) {
		stalled = nil
	}
	proposals, err := s.Store.ListPendingProposals(r.Context())
	if err != nil {
		fail(err)
		return
	}
	workOrderViews, err := legacyCheckpointWorkOrderViews(s, r.Context(), workOrders, proposals)
	if err != nil {
		fail(err)
		return
	}
	opts, err := s.nextActionOptions(r)
	if err != nil {
		fail(err)
		return
	}
	action, err := store.ReadNextAction(r.Context(), s.Store, id, opts)
	if err != nil {
		fail(err)
		return
	}
	compact := nextaction.CompactFrom(action)
	// The detail read now also names the task's stale context.
	stale, staleAtClaim, err := s.taskStaleContext(r.Context(), task.ID)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	item := reviewItem{
		StaleContext: stale, StaleContextAtClaim: staleAtClaim,
		Task: task, Jobs: jobs, Events: events, Interventions: interventions,
		CheckoutCommand: checkoutCommand, CheckoutAvailable: checkoutAvailable, CheckoutGuidance: checkoutGuidance,
		NeedsAttention:            action.Actor == nextaction.ActorOperator,
		NextAction:                &compact,
		AtMergeGate:               store.AtMergeGate(task, events),
		ForgeFailure:              store.LatestForgeFailure(events),
		Spec:                      specPointer,
		WorkOrders:                workOrderViews,
		ReviewDiagnostics:         store.ReviewVerdictDiagnostics(workOrders, events, time.Now().UTC()),
		ReviewRecovery:            store.ReviewRecoveryNeeded(workOrders, events),
		InterruptedReviewRecovery: store.InterruptedReviewRecoveryNeeded(task, store.CurrentReviewOrders(workOrders, events), events),
		Stalled:                   stalled,
		MergeReadiness:            mergeReadiness,
		Attachments:               attachments,
		VerificationEvidence:      verificationEvidence,
		PlanActs:                  planActsPointer(store.PlanActsForStale(task, workOrders, stale != nil)),
	}
	if !bounded {
		writeJSON(w, http.StatusOK, taskDetailProjection{item})
		return
	}
	pageEvents, eventPage, err := legacyBoundedTaskEventSection(s, r, id, events)
	if err != nil {
		fail(err)
		return
	}
	summaries := deriveTaskDetailSummaries(events, jobs, workOrders)
	// The plan-cycle summary is a pure fold over the records this assembly
	// already read (component-web-task-surfaces invariant 67).
	summaries.PlanCycles = derivePlanCycles(events, interventions)
	if err := s.enrichReviewSeatSummaries(r.Context(), task, workOrders, events, &summaries); err != nil {
		fail(err)
		return
	}
	item.Events = nil
	w.Header().Set("X-Conveyor-Detail-View", "bounded")
	writeJSON(w, http.StatusOK, boundedTaskDetailProjection{reviewItem: item, events: pageEvents, eventPage: eventPage, summaries: summaries})
}

// legacyBoundedTaskEventSection is the bounded page as it stood before the
// detail read built it from its own ledger copy: a second backend window read
// over the stored events, with the complete ledger supplying only the omitted
// payloads. The oracle keeps that read so the byte comparison proves the
// in-memory page, its boundary, and its cursor match the backend's.
func legacyBoundedTaskEventSection(s *Server, r *http.Request, taskID string, complete []core.Event) ([]json.RawMessage, taskEventPageView, error) {
	ctx := r.Context()
	read := store.TaskEventWindowQuery{
		TaskID: taskID, Kinds: humanTimelineEventKinds, Descending: true, Limit: boundedDetailEventLimit,
		MaxBytes: store.TaskEventWindowMaxBytes, PayloadLimit: taskEventPayloadLimit,
	}
	window, err := s.Store.ReadTaskEventWindow(ctx, read)
	if err != nil {
		return nil, taskEventPageView{}, err
	}
	known := map[int64]json.RawMessage{}
	for _, event := range complete {
		if _, omitted := window.OmittedPayloadBytes[event.ID]; omitted {
			known[event.ID] = event.Payload
		}
	}
	rendered, err := s.renderTaskEventWindow(ctx, read, window, known)
	if err != nil {
		return nil, taskEventPageView{}, err
	}
	codec, err := s.historyCursorCodec()
	if err != nil {
		return nil, taskEventPageView{}, err
	}
	workspace, _ := store.WorkspaceFromContext(ctx)
	credential, _ := store.CredentialFromContext(ctx)
	binding := taskHistoryBinding{workspace: workspace, taskID: taskID, credential: credential.ID}
	expires := codec.now().Add(taskHistoryCursorTTL)
	var events []json.RawMessage
	var page taskEventPageView
	build := func(n int) ([]byte, error) {
		events = append([]json.RawMessage{}, rendered[len(rendered)-n:]...)
		page = taskEventPageView{Limit: boundedDetailEventLimit, Returned: n, Kinds: taskHistoryHuman, HasOlder: window.More || n < len(rendered)}
		if page.HasOlder && n > 0 {
			oldest := window.Events[len(rendered)-n]
			cursor, err := codec.issue(binding, taskHistoryHuman, window.Boundary, store.TaskEventPosition{At: oldest.At, ID: oldest.ID}, taskHistoryOlder, taskHistoryMaxLimit, expires)
			if err != nil {
				return nil, err
			}
			page.OlderCursor = cursor
		}
		eventsJSON, err := json.Marshal(events)
		if err != nil {
			return nil, err
		}
		pageJSON, err := json.Marshal(page)
		if err != nil {
			return nil, err
		}
		return append(eventsJSON, pageJSON...), nil
	}
	if _, err := fitTaskEventSection(rendered, true, build); err != nil {
		return nil, taskEventPageView{}, err
	}
	return events, page, nil
}

// legacyCheckpointWorkOrderViews is the per-citation enrichment the batched
// read replaced: GetRequirement, then GetSystemDesign, for every citation.
func legacyCheckpointWorkOrderViews(s *Server, ctx context.Context, orders []core.WorkOrder, proposals []core.PendingProposal) ([]workOrderActivityView, error) {
	views := make([]workOrderActivityView, 0, len(orders))
	for _, order := range orders {
		view := workOrderActivityView{WorkOrder: order}
		if order.Checkpoint == nil {
			views = append(views, view)
			continue
		}
		checkpoint := &checkpointActivityView{DecisionRequest: order.Checkpoint.DecisionRequest, Class: order.Checkpoint.Class, Verification: order.Checkpoint.Verification}
		if len(order.Checkpoint.Citations) > 0 {
			checkpoint.Citations = make([]checkpointCitationActivityView, 0, len(order.Checkpoint.Citations))
		}
		for _, citation := range order.Checkpoint.Citations {
			enriched := checkpointCitationActivityView{DocumentID: citation.DocumentID, CitedVersion: citation.CitedVersion, StatementOrSectionID: citation.StatementOrSectionID, PendingProposals: []checkpointProposalView{}}
			if requirement, err := s.Store.GetRequirement(ctx, citation.DocumentID); err == nil {
				enriched.DocumentKind, enriched.DocumentTitle, enriched.CurrentConfirmedVersion = "requirement", requirement.Title, requirement.CurrentVersion
			} else if document, designErr := s.Store.GetSystemDesign(ctx, citation.DocumentID); designErr == nil {
				enriched.DocumentKind, enriched.DocumentTitle, enriched.CurrentConfirmedVersion = "system_design", document.Title, document.CurrentVersion
			} else {
				return nil, fmt.Errorf("enrich checkpoint citation %s: requirement lookup: %v; system design lookup: %v", citation.DocumentID, err, designErr)
			}
			enriched.NewerConfirmed = enriched.CurrentConfirmedVersion > enriched.CitedVersion
			for _, proposal := range proposals {
				if proposal.ID == citation.DocumentID && proposal.Tier == enriched.DocumentKind {
					enriched.PendingProposals = append(enriched.PendingProposals, checkpointProposalView{PendingProposal: proposal})
				}
			}
			checkpoint.Citations = append(checkpoint.Citations, enriched)
		}
		view.Checkpoint = checkpoint
		views = append(views, view)
	}
	return views, nil
}

// detailShapes sets how many of each shape every branch task holds, so a
// fixture can grow one shape alone or all of them together.
type detailShapes struct {
	orders    int // plain queued implement orders
	attempts  int // orders with an ended, captured attempt; the last stays live on the running task
	citations int // checkpoint citation triples (requirement, design, repeated requirement)
	context   int // attached requirements and designs; one requirement removed, one design re-pinned, one archived
	artifacts int // task attachments and evidence artifacts each
	history   int // progress events
	reviews   int // review rounds of one seat
	cycles    int // plan cycles: a request, its approval, a new version, and its approval
}

func uniformShapes(size int) detailShapes {
	return detailShapes{orders: size, attempts: size, citations: size, context: size, artifacts: size, history: size, reviews: size, cycles: size}
}

// detailFixture is one workspace whose task-detail branches each hold the
// shapes above: work orders, attempts with captures and snapshots, distinct,
// repeated, and colliding citations, active, removed, archived, and re-pinned
// context, attachments, evidence, event history, and review rounds.
type detailFixture struct {
	*batchHTTPFixture
	shapes    detailShapes
	branches  map[string]string
	artifacts int
}

var detailBranches = []string{"running", "checkpoint", "plan", "gate", "approved", "merged"}

func newDetailFixture(t *testing.T, size int) *detailFixture {
	t.Helper()
	return newShapedDetailFixture(t, uniformShapes(size))
}

func newShapedDetailFixture(t *testing.T, shapes detailShapes) *detailFixture {
	t.Helper()
	f := &detailFixture{batchHTTPFixture: newBatchHTTPFixture(t), shapes: shapes, branches: map[string]string{}}
	other := f.task(t, "unrelated", core.TaskRunning, "")
	for i := 0; i < shapes.artifacts; i++ {
		f.artifact(t, other.ID, core.ArtifactRoleTaskContext, fmt.Sprintf("other-%d.txt", i), "text/plain", []byte(fmt.Sprintf("other %d %s", i, other.ID)))
	}
	f.branches["running"] = f.grow(t, f.task(t, "running", core.TaskRunning, ""), true, false).ID
	f.branches["checkpoint"] = f.grow(t, f.task(t, "checkpoint", core.TaskRunning, ""), false, true).ID
	plan := f.task(t, "plan", core.TaskAwaiting, core.GateKindPlanApproval)
	if _, err := f.st.CreateSpecVersion(f.ctx, core.SpecVersion{TaskID: plan.ID, Content: "## Approach\n\nPlan.", CreatedAt: f.now}); err != nil {
		t.Fatal(err)
	}
	f.branches["plan"] = f.grow(t, plan, false, false).ID
	gate := f.task(t, "gate", core.TaskAwaiting, core.GateKindMergeApproval)
	f.branches["gate"] = f.grow(t, gate, false, false).ID
	approved := f.task(t, "approved", core.TaskApproved, "")
	f.branches["approved"] = f.grow(t, approved, false, false).ID
	merged := f.task(t, "merged", core.TaskMerged, "")
	f.branches["merged"] = f.grow(t, merged, false, false).ID
	return f
}

func (f *detailFixture) artifact(t *testing.T, taskID string, role core.ArtifactRole, name, contentType string, content []byte) {
	t.Helper()
	// Distinct times keep the legacy oracle's order deterministic: its
	// volatile sort compared creation times alone.
	f.artifacts++
	if _, err := f.st.CreateArtifact(f.ctx, core.Artifact{Workspace: "demo", Name: name, ContentType: contentType, Role: role, TaskID: taskID, CreatedAt: f.now.Add(time.Duration(f.artifacts) * time.Millisecond)}, content); err != nil {
		t.Fatalf("create artifact %s: %v", name, err)
	}
}

func (f *detailFixture) design(t *testing.T, id string) string {
	t.Helper()
	design, version, err := f.st.CreateSystemDesign(f.ctx, core.SystemDesign{ID: id, Title: "Design " + id, Category: "Component design"}, core.SystemDesignVersion{Content: "# Design " + id + "\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/" + id + "/**\n```", Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = f.st.ConfirmSystemDesignVersion(f.ctx, design.ID, version.Version); err != nil {
		t.Fatal(err)
	}
	return design.ID
}

// grow adds the fixture's shapes to one task. claimed ends attempts with
// captures and leaves the last one live, which only a running task can hold;
// checkpointLast makes the released checkpoint order the newest order, so it
// is the task's current agent question.
func (f *detailFixture) grow(t *testing.T, task core.Task, claimed, checkpointLast bool) core.Task {
	t.Helper()
	sh := f.shapes
	var requirements, designs []string
	for i := 0; i < max(sh.context, sh.citations, 1); i++ {
		requirements = append(requirements, f.requirement(t, fmt.Sprintf("context %d", i), true))
		designs = append(designs, f.design(t, fmt.Sprintf("dsn-%d-%s", i, strings.ToLower(core.NewTaskID()))))
	}
	var citations []core.WorkOrderAuthorityConflictCitation
	for i := 0; i < sh.citations; i++ {
		citations = append(citations,
			core.WorkOrderAuthorityConflictCitation{DocumentID: requirements[i], CitedVersion: 1, StatementOrSectionID: "REQ-1"},
			core.WorkOrderAuthorityConflictCitation{DocumentID: designs[i], CitedVersion: 1},
			core.WorkOrderAuthorityConflictCitation{DocumentID: requirements[i], CitedVersion: 1, StatementOrSectionID: "REQ-1"})
	}
	for i := 0; i < sh.artifacts; i++ {
		f.artifact(t, task.ID, core.ArtifactRoleTaskContext, fmt.Sprintf("context-%d.txt", i), "text/plain", []byte(fmt.Sprintf("attachment %d %s", i, task.ID)))
		f.artifact(t, task.ID, core.ArtifactRoleVerificationEvidence, fmt.Sprintf("evidence-%d.png", i), "image/png", detailPNG(t, task.ID, i))
	}
	// A terminal task refuses context changes; its history keeps none.
	if !core.TaskTerminal(task.State) && sh.context > 0 {
		attached := sh.context
		if _, err := f.st.UpdateTaskContext(f.ctx, task.ID, store.TaskContextChange{Add: store.TaskContextInput{RequirementIDs: requirements[:attached], DesignIDs: designs[:attached]}}); err != nil {
			t.Fatalf("attach context: %v", err)
		}
		if _, err := f.st.UpdateTaskContext(f.ctx, task.ID, store.TaskContextChange{Remove: store.TaskContextInput{RequirementIDs: requirements[:1]}}); err != nil {
			t.Fatalf("remove context: %v", err)
		}
		// Re-pin the first design: confirm a second version, then detach
		// and attach it again, so its pin moves to the new version.
		version, err := f.st.ProposeSystemDesignVersion(f.ctx, core.SystemDesignVersion{DocumentID: designs[0], Content: "# Design " + designs[0] + " v2\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/" + designs[0] + "/**\n```", Origin: core.SystemDesignOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = f.st.ConfirmSystemDesignVersion(f.ctx, designs[0], version.Version); err != nil {
			t.Fatal(err)
		}
		if _, err = f.st.UpdateTaskContext(f.ctx, task.ID, store.TaskContextChange{Remove: store.TaskContextInput{DesignIDs: designs[:1]}}); err != nil {
			t.Fatalf("detach design: %v", err)
		}
		if _, err = f.st.UpdateTaskContext(f.ctx, task.ID, store.TaskContextChange{Add: store.TaskContextInput{DesignIDs: designs[:1]}}); err != nil {
			t.Fatalf("re-pin design: %v", err)
		}
		if err = f.st.ArchiveRequirement(f.ctx, requirements[attached-1], "operator", nil); err != nil {
			t.Fatalf("archive requirement: %v", err)
		}
	}
	// Review rounds come first, so the implement orders below stay newest.
	for round := 1; round <= sh.reviews; round++ {
		id := fmt.Sprintf("%s-review-%d", task.ID, round)
		jobs := []core.Job{{ID: id, TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}}
		orders := []core.WorkOrder{{ID: id, JobID: id, TaskID: task.ID, Stage: core.StageReview, ReviewRound: round, ReviewSeat: 1, QueueEnteredAt: f.now, QueueDeadline: f.now.Add(time.Hour)}}
		if err := storetest.CreateReviewRound(f.ctx, f.st, task.ID, jobs, orders); err != nil {
			t.Fatalf("review round %d: %v", round, err)
		}
	}
	created := 0
	order := func(mutate func(*core.WorkOrder)) string {
		t.Helper()
		created++
		id := fmt.Sprintf("%s-implement-%d", task.ID, created)
		if err := f.st.CreateJob(f.ctx, core.Job{ID: id, TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}); err != nil {
			t.Fatal(err)
		}
		at := f.now.Add(time.Hour + time.Duration(created)*time.Second)
		created := core.WorkOrder{ID: id, TaskID: task.ID, JobID: id, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: at, QueueDeadline: at.Add(time.Hour), CreatedAt: at}
		if mutate != nil {
			mutate(&created)
		}
		if err := storetest.CreateWorkOrder(f.ctx, f.st, created); err != nil {
			t.Fatal(err)
		}
		return id
	}
	checkpoint := func(order *core.WorkOrder) {
		order.LastAttemptOutcome = core.WorkOrderOutcomeReleased
		order.Checkpoint = &core.WorkOrderCheckpoint{DecisionRequest: "Confirm the cited documents.", Class: core.WorkOrderCheckpointClassAuthorityConflict, Citations: citations}
	}
	var ids []string
	if !checkpointLast {
		ids = append(ids, order(checkpoint))
	}
	for i := 0; i < sh.orders; i++ {
		ids = append(ids, order(nil))
	}
	for i := 0; i < sh.attempts; i++ {
		id := order(nil)
		ids = append(ids, id)
		if claimed {
			f.attempts(t, id, i == sh.attempts-1)
		}
	}
	if checkpointLast {
		ids = append(ids, order(checkpoint))
	}
	for e := 0; e < sh.history; e++ {
		if err := f.st.AppendEvent(f.ctx, core.Event{TaskID: task.ID, JobID: ids[e%len(ids)], Kind: "work_order.progress_reported", ActorRole: core.ActorAgent, At: f.now.Add(time.Duration(e) * time.Second), Payload: core.JSONPayload(map[string]any{"message": fmt.Sprintf("progress %d", e)})}); err != nil {
			t.Fatal(err)
		}
	}
	// Plan cycles fold from the ledger and the interventions the read
	// already holds, so they add no store call (component-web-task-surfaces
	// invariants 26 and 67).
	for c := 0; c < sh.cycles; c++ {
		at := f.now.Add(time.Duration(sh.history+c*4) * time.Second)
		events := []core.Event{
			{TaskID: task.ID, Kind: "work_order.plan_revision_requested", At: at, Payload: core.JSONPayload(map[string]any{"rationale": fmt.Sprintf("revise %d", c), "plan_version": c + 1})},
			{TaskID: task.ID, Kind: "spec.version_created", At: at.Add(2 * time.Second), Payload: core.JSONPayload(map[string]any{"version": c + 2, "origin": "plan_order"})},
		}
		if err := f.st.AppendEvent(f.ctx, events[0]); err != nil {
			t.Fatal(err)
		}
		if err := f.st.CreateIntervention(f.ctx, core.Intervention{TaskID: task.ID, Action: core.InterventionRedirect, ReasonCode: "plan-revision-approved", Comment: "go", At: at.Add(time.Second)}); err != nil {
			t.Fatal(err)
		}
		if err := f.st.AppendEvent(f.ctx, events[1]); err != nil {
			t.Fatal(err)
		}
		if err := f.st.CreateIntervention(f.ctx, core.Intervention{TaskID: task.ID, Action: core.InterventionApprove, At: at.Add(3 * time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	return task
}

// attempts ends one attempt with a release; live opens a second attempt, as
// only one order of a task can be claimed.
func (f *detailFixture) attempts(t *testing.T, orderID string, live bool) {
	t.Helper()
	const worker = "detail-worker"
	first, err := storetest.ClaimWorkOrder(f.ctx, f.st, orderID, core.WorkOrderClaim{ClaimantID: worker, SessionID: "first-" + orderID, ClientToken: "first-" + orderID, Lease: time.Hour, ExecutionTimeout: time.Hour})
	if err != nil {
		t.Fatalf("claim %s: %v", orderID, err)
	}
	if _, err = storetest.ReleaseWorkerClaim(f.ctx, f.st, orderID, worker, core.WorkOrderRelease{SessionID: first.SessionID, Outcome: core.WorkOrderOutcomeChildFailure, Reason: "harness exited", InitialRetryDelay: time.Nanosecond, MaximumRetryDelay: time.Nanosecond}); err != nil {
		t.Fatalf("release %s: %v", orderID, err)
	}
	if !live {
		return
	}
	if _, err := storetest.ClaimWorkOrder(f.ctx, f.st, orderID, core.WorkOrderClaim{ClaimantID: worker, SessionID: "second-" + orderID, ClientToken: "second-" + orderID, Lease: time.Hour, ExecutionTimeout: time.Hour}); err != nil {
		t.Fatalf("reclaim %s: %v", orderID, err)
	}
}

// detailServer serves the fixture through a counting store, a fake readiness
// clock, and a counted, non-mutating readiness hook.
type detailServer struct {
	server  *Server
	counter *taskDetailCountingStore
	clock   time.Time
	hooks   int
}

func newDetailServer(f *detailFixture) *detailServer {
	d := &detailServer{counter: newTaskDetailCountingStore(f.st), clock: f.now}
	d.server = NewServer(d.counter)
	d.server.BearerToken, d.server.Workspace = "operator-token", "demo"
	d.server.mergeReadiness.clock = func() time.Time { return d.clock }
	d.server.OnMergeReadiness = func(_ context.Context, task core.Task) (dispatch.MergeReadiness, error) {
		d.hooks++
		return dispatch.MergeReadiness{State: "MERGEABLE", HeadSHA: "head-" + task.ID, URL: "https://github.com/acme/conveyor/pull/7", Number: 7}, nil
	}
	return d
}

func (d *detailServer) get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.Header.Set("Authorization", "Bearer operator-token")
	response := httptest.NewRecorder()
	d.server.Handler().ServeHTTP(response, request)
	return response
}

func detailPath(id string, bounded bool) string {
	if bounded {
		return "/v1/tasks/" + id + "/activity?workspace_id=demo&view=bounded"
	}
	return "/v1/tasks/" + id + "/activity?workspace_id=demo"
}

// detailForbidden are the per-item and workspace-wide reads the detail no
// longer issues.
var detailForbidden = []string{"GetRequirement", "GetSystemDesign", "ListArtifacts", "ListPendingProposals", "ListTaskWorkOrdersSnapshot", "ReadTaskEventWindow", "ReadVerificationReview"}

// detailCallVectors are the exact per-method store-call vectors of each
// branch through the real route, cold (no cached readiness) and warm. They
// hold for every fixture size; route middleware calls are included.
var detailCallVectors = map[string]map[string]int{
	"running bounded=false cold":    {"GetLatestSpecVersion": 1, "GetTask": 1, "ListActivityMarkersForTasks": 1, "ListArtifactsForLineage": 1, "ListDependencyBlockers": 1, "ListDocumentMetadata": 1, "ListEvents": 1, "ListInterventions": 1, "ListJobs": 1, "ListOpenDependents": 1, "ListPendingProposalsForDocuments": 1, "ListTaskContextProposals": 1, "ListTaskWorkOrderAuditPins": 1, "ListTaskWorkOrders": 1},
	"running bounded=false warm":    {"GetLatestSpecVersion": 1, "GetTask": 1, "ListActivityMarkersForTasks": 1, "ListArtifactsForLineage": 1, "ListDependencyBlockers": 1, "ListDocumentMetadata": 1, "ListEvents": 1, "ListInterventions": 1, "ListJobs": 1, "ListOpenDependents": 1, "ListPendingProposalsForDocuments": 1, "ListTaskContextProposals": 1, "ListTaskWorkOrderAuditPins": 1, "ListTaskWorkOrders": 1},
	"running bounded=true cold":     {"GetApprovedSpecVersion": 1, "GetLatestSpecVersion": 1, "GetTask": 1, "ListActivityMarkersForTasks": 1, "ListArtifactsForLineage": 1, "ListDependencyBlockers": 1, "ListDocumentMetadata": 1, "ListEvents": 1, "ListInterventions": 1, "ListJobs": 1, "ListOpenDependents": 1, "ListPendingProposalsForDocuments": 1, "ListReviewRoundSeats": 1, "ListTaskContextProposals": 1, "ListTaskWorkOrderAuditPins": 1, "ListTaskWorkOrders": 1},
	"running bounded=true warm":     {"GetApprovedSpecVersion": 1, "GetLatestSpecVersion": 1, "GetTask": 1, "ListActivityMarkersForTasks": 1, "ListArtifactsForLineage": 1, "ListDependencyBlockers": 1, "ListDocumentMetadata": 1, "ListEvents": 1, "ListInterventions": 1, "ListJobs": 1, "ListOpenDependents": 1, "ListPendingProposalsForDocuments": 1, "ListReviewRoundSeats": 1, "ListTaskContextProposals": 1, "ListTaskWorkOrderAuditPins": 1, "ListTaskWorkOrders": 1},
	"checkpoint bounded=false cold": {"GetLatestSpecVersion": 1, "GetTask": 1, "ListActivityMarkersForTasks": 1, "ListArtifactsForLineage": 1, "ListDependencyBlockers": 1, "ListDocumentHeads": 1, "ListDocumentMetadata": 1, "ListEvents": 1, "ListInterventions": 1, "ListJobs": 1, "ListOpenDependents": 1, "ListPendingProposalsForDocuments": 2, "ListTaskContextDesignPins": 1, "ListTaskContextProposals": 1, "ListTaskWorkOrderAuditPins": 1, "ListTaskWorkOrders": 1},
	"checkpoint bounded=false warm": {"GetLatestSpecVersion": 1, "GetTask": 1, "ListActivityMarkersForTasks": 1, "ListArtifactsForLineage": 1, "ListDependencyBlockers": 1, "ListDocumentHeads": 1, "ListDocumentMetadata": 1, "ListEvents": 1, "ListInterventions": 1, "ListJobs": 1, "ListOpenDependents": 1, "ListPendingProposalsForDocuments": 2, "ListTaskContextDesignPins": 1, "ListTaskContextProposals": 1, "ListTaskWorkOrderAuditPins": 1, "ListTaskWorkOrders": 1},
	"checkpoint bounded=true cold":  {"GetApprovedSpecVersion": 1, "GetLatestSpecVersion": 1, "GetTask": 1, "ListActivityMarkersForTasks": 1, "ListArtifactsForLineage": 1, "ListDependencyBlockers": 1, "ListDocumentHeads": 1, "ListDocumentMetadata": 1, "ListEvents": 1, "ListInterventions": 1, "ListJobs": 1, "ListOpenDependents": 1, "ListPendingProposalsForDocuments": 2, "ListReviewRoundSeats": 1, "ListTaskContextDesignPins": 1, "ListTaskContextProposals": 1, "ListTaskWorkOrderAuditPins": 1, "ListTaskWorkOrders": 1},
	"checkpoint bounded=true warm":  {"GetApprovedSpecVersion": 1, "GetLatestSpecVersion": 1, "GetTask": 1, "ListActivityMarkersForTasks": 1, "ListArtifactsForLineage": 1, "ListDependencyBlockers": 1, "ListDocumentHeads": 1, "ListDocumentMetadata": 1, "ListEvents": 1, "ListInterventions": 1, "ListJobs": 1, "ListOpenDependents": 1, "ListPendingProposalsForDocuments": 2, "ListReviewRoundSeats": 1, "ListTaskContextDesignPins": 1, "ListTaskContextProposals": 1, "ListTaskWorkOrderAuditPins": 1, "ListTaskWorkOrders": 1},
	"plan bounded=false cold":       {"GetLatestSpecVersion": 1, "GetTask": 1, "ListActivityMarkersForTasks": 1, "ListArtifactsForLineage": 1, "ListDependencyBlockers": 1, "ListDocumentMetadata": 1, "ListEvents": 1, "ListInterventions": 1, "ListJobs": 1, "ListLatestSpecVersionNumbers": 1, "ListNextActionHistory": 1, "ListOpenDependents": 1, "ListPendingProposalsForDocuments": 1, "ListTaskContextProposals": 1, "ListTaskWorkOrderAuditPins": 1, "ListTaskWorkOrders": 1},
	"plan bounded=false warm":       {"GetLatestSpecVersion": 1, "GetTask": 1, "ListActivityMarkersForTasks": 1, "ListArtifactsForLineage": 1, "ListDependencyBlockers": 1, "ListDocumentMetadata": 1, "ListEvents": 1, "ListInterventions": 1, "ListJobs": 1, "ListLatestSpecVersionNumbers": 1, "ListNextActionHistory": 1, "ListOpenDependents": 1, "ListPendingProposalsForDocuments": 1, "ListTaskContextProposals": 1, "ListTaskWorkOrderAuditPins": 1, "ListTaskWorkOrders": 1},
	"plan bounded=true cold":        {"GetApprovedSpecVersion": 1, "GetLatestSpecVersion": 1, "GetTask": 1, "ListActivityMarkersForTasks": 1, "ListArtifactsForLineage": 1, "ListDependencyBlockers": 1, "ListDocumentMetadata": 1, "ListEvents": 1, "ListInterventions": 1, "ListJobs": 1, "ListLatestSpecVersionNumbers": 1, "ListNextActionHistory": 1, "ListOpenDependents": 1, "ListPendingProposalsForDocuments": 1, "ListReviewRoundSeats": 1, "ListTaskContextProposals": 1, "ListTaskWorkOrderAuditPins": 1, "ListTaskWorkOrders": 1},
	"plan bounded=true warm":        {"GetApprovedSpecVersion": 1, "GetLatestSpecVersion": 1, "GetTask": 1, "ListActivityMarkersForTasks": 1, "ListArtifactsForLineage": 1, "ListDependencyBlockers": 1, "ListDocumentMetadata": 1, "ListEvents": 1, "ListInterventions": 1, "ListJobs": 1, "ListLatestSpecVersionNumbers": 1, "ListNextActionHistory": 1, "ListOpenDependents": 1, "ListPendingProposalsForDocuments": 1, "ListReviewRoundSeats": 1, "ListTaskContextProposals": 1, "ListTaskWorkOrderAuditPins": 1, "ListTaskWorkOrders": 1},
	"gate bounded=false cold":       {"GetLatestSpecVersion": 1, "GetTask": 2, "ListActivityMarkersForTasks": 1, "ListArtifactsForLineage": 1, "ListDependencyBlockers": 1, "ListDocumentMetadata": 1, "ListEvents": 1, "ListInterventions": 1, "ListJobs": 1, "ListLatestSpecVersionNumbers": 1, "ListNextActionHistory": 1, "ListOpenDependents": 1, "ListPendingProposalsForDocuments": 1, "ListTaskContextProposals": 1, "ListTaskWorkOrderAuditPins": 1, "ListTaskWorkOrders": 1},
	"gate bounded=false warm":       {"GetLatestSpecVersion": 1, "GetTask": 1, "ListActivityMarkersForTasks": 1, "ListArtifactsForLineage": 1, "ListDependencyBlockers": 1, "ListDocumentMetadata": 1, "ListEvents": 1, "ListInterventions": 1, "ListJobs": 1, "ListLatestSpecVersionNumbers": 1, "ListNextActionHistory": 1, "ListOpenDependents": 1, "ListPendingProposalsForDocuments": 1, "ListTaskContextProposals": 1, "ListTaskWorkOrderAuditPins": 1, "ListTaskWorkOrders": 1},
	"gate bounded=true cold":        {"GetApprovedSpecVersion": 1, "GetLatestSpecVersion": 1, "GetTask": 2, "ListActivityMarkersForTasks": 1, "ListArtifactsForLineage": 1, "ListDependencyBlockers": 1, "ListDocumentMetadata": 1, "ListEvents": 1, "ListInterventions": 1, "ListJobs": 1, "ListLatestSpecVersionNumbers": 1, "ListNextActionHistory": 1, "ListOpenDependents": 1, "ListPendingProposalsForDocuments": 1, "ListReviewRoundSeats": 1, "ListTaskContextProposals": 1, "ListTaskWorkOrderAuditPins": 1, "ListTaskWorkOrders": 1},
	"gate bounded=true warm":        {"GetApprovedSpecVersion": 1, "GetLatestSpecVersion": 1, "GetTask": 1, "ListActivityMarkersForTasks": 1, "ListArtifactsForLineage": 1, "ListDependencyBlockers": 1, "ListDocumentMetadata": 1, "ListEvents": 1, "ListInterventions": 1, "ListJobs": 1, "ListLatestSpecVersionNumbers": 1, "ListNextActionHistory": 1, "ListOpenDependents": 1, "ListPendingProposalsForDocuments": 1, "ListReviewRoundSeats": 1, "ListTaskContextProposals": 1, "ListTaskWorkOrderAuditPins": 1, "ListTaskWorkOrders": 1},
	"approved bounded=false cold":   {"GetLatestSpecVersion": 1, "GetTask": 2, "ListActivityMarkersForTasks": 1, "ListArtifactsForLineage": 1, "ListDependencyBlockers": 1, "ListDocumentMetadata": 1, "ListEvents": 1, "ListInterventions": 1, "ListJobs": 1, "ListNextActionHistory": 1, "ListOpenDependents": 1, "ListPendingProposalsForDocuments": 1, "ListTaskContextProposals": 1, "ListTaskWorkOrderAuditPins": 1, "ListTaskWorkOrders": 1},
	"approved bounded=false warm":   {"GetLatestSpecVersion": 1, "GetTask": 1, "ListActivityMarkersForTasks": 1, "ListArtifactsForLineage": 1, "ListDependencyBlockers": 1, "ListDocumentMetadata": 1, "ListEvents": 1, "ListInterventions": 1, "ListJobs": 1, "ListNextActionHistory": 1, "ListOpenDependents": 1, "ListPendingProposalsForDocuments": 1, "ListTaskContextProposals": 1, "ListTaskWorkOrderAuditPins": 1, "ListTaskWorkOrders": 1},
	"approved bounded=true cold":    {"GetApprovedSpecVersion": 1, "GetLatestSpecVersion": 1, "GetTask": 2, "ListActivityMarkersForTasks": 1, "ListArtifactsForLineage": 1, "ListDependencyBlockers": 1, "ListDocumentMetadata": 1, "ListEvents": 1, "ListInterventions": 1, "ListJobs": 1, "ListNextActionHistory": 1, "ListOpenDependents": 1, "ListPendingProposalsForDocuments": 1, "ListReviewRoundSeats": 1, "ListTaskContextProposals": 1, "ListTaskWorkOrderAuditPins": 1, "ListTaskWorkOrders": 1},
	"approved bounded=true warm":    {"GetApprovedSpecVersion": 1, "GetLatestSpecVersion": 1, "GetTask": 1, "ListActivityMarkersForTasks": 1, "ListArtifactsForLineage": 1, "ListDependencyBlockers": 1, "ListDocumentMetadata": 1, "ListEvents": 1, "ListInterventions": 1, "ListJobs": 1, "ListNextActionHistory": 1, "ListOpenDependents": 1, "ListPendingProposalsForDocuments": 1, "ListReviewRoundSeats": 1, "ListTaskContextProposals": 1, "ListTaskWorkOrderAuditPins": 1, "ListTaskWorkOrders": 1},
	"merged bounded=false cold":     {"GetLatestSpecVersion": 1, "GetTask": 1, "ListActivityMarkersForTasks": 1, "ListArtifactsForLineage": 1, "ListDependencyBlockers": 1, "ListDocumentMetadata": 1, "ListEvents": 1, "ListInterventions": 1, "ListJobs": 1, "ListOpenDependents": 1, "ListPendingProposalsForDocuments": 1, "ListTaskContextProposals": 1, "ListTaskWorkOrderAuditPins": 1, "ListTaskWorkOrders": 1},
	"merged bounded=false warm":     {"GetLatestSpecVersion": 1, "GetTask": 1, "ListActivityMarkersForTasks": 1, "ListArtifactsForLineage": 1, "ListDependencyBlockers": 1, "ListDocumentMetadata": 1, "ListEvents": 1, "ListInterventions": 1, "ListJobs": 1, "ListOpenDependents": 1, "ListPendingProposalsForDocuments": 1, "ListTaskContextProposals": 1, "ListTaskWorkOrderAuditPins": 1, "ListTaskWorkOrders": 1},
	"merged bounded=true cold":      {"GetApprovedSpecVersion": 1, "GetLatestSpecVersion": 1, "GetTask": 1, "ListActivityMarkersForTasks": 1, "ListArtifactsForLineage": 1, "ListDependencyBlockers": 1, "ListDocumentMetadata": 1, "ListEvents": 1, "ListInterventions": 1, "ListJobs": 1, "ListOpenDependents": 1, "ListPendingProposalsForDocuments": 1, "ListReviewRoundSeats": 1, "ListTaskContextProposals": 1, "ListTaskWorkOrderAuditPins": 1, "ListTaskWorkOrders": 1},
	"merged bounded=true warm":      {"GetApprovedSpecVersion": 1, "GetLatestSpecVersion": 1, "GetTask": 1, "ListActivityMarkersForTasks": 1, "ListArtifactsForLineage": 1, "ListDependencyBlockers": 1, "ListDocumentMetadata": 1, "ListEvents": 1, "ListInterventions": 1, "ListJobs": 1, "ListOpenDependents": 1, "ListPendingProposalsForDocuments": 1, "ListReviewRoundSeats": 1, "ListTaskContextProposals": 1, "ListTaskWorkOrderAuditPins": 1, "ListTaskWorkOrders": 1},
}

// measureDetailVectors reads every branch through the real route, complete
// and bounded, with cold and warm readiness, checks the read budget, and
// returns each request's per-method store-call vector.
func measureDetailVectors(t *testing.T, f *detailFixture, label string) map[string]map[string]int {
	t.Helper()
	d := newDetailServer(f)
	vectors := map[string]map[string]int{}
	for _, branch := range detailBranches {
		for _, bounded := range []bool{false, true} {
			for _, warmth := range []string{"cold", "warm"} {
				id := f.branches[branch]
				if warmth == "cold" {
					d.server.mergeReadiness.forget(store.WithWorkspace(context.Background(), "demo"), id)
				} else {
					// The warm entry predates the request's task read.
					d.clock = d.clock.Add(time.Second)
				}
				d.counter.reset()
				hooks := d.hooks
				response := d.get(t, detailPath(id, bounded))
				key := fmt.Sprintf("%s bounded=%v %s", branch, bounded, warmth)
				if response.Code != http.StatusOK {
					t.Fatalf("%s %s: status %d %s", label, key, response.Code, response.Body)
				}
				calls := d.counter.reset()
				readiness := branch == "gate" || branch == "approved"
				wantTask, wantHooks := 1, 0
				if readiness && warmth == "cold" {
					wantTask, wantHooks = 2, 1
				}
				if calls["GetTask"] != wantTask || d.hooks-hooks != wantHooks {
					t.Fatalf("%s %s: GetTask=%d hooks=%d, want %d and %d", label, key, calls["GetTask"], d.hooks-hooks, wantTask, wantHooks)
				}
				if calls["ListEvents"] != 1 || calls["ListTaskWorkOrders"] != 1 || calls["ListTaskWorkOrderAuditPins"] != 1 || calls["ListArtifactsForLineage"] != 1 {
					t.Fatalf("%s %s: full reads %v", label, key, calls)
				}
				for _, name := range []string{"ListTaskTranscriptCaptures", "ListTaskActivitySnapshots", "ListDocumentMetadata"} {
					if calls[name] > 1 {
						t.Fatalf("%s %s: %s called %d times", label, key, name, calls[name])
					}
				}
				for _, name := range detailForbidden {
					if calls[name] != 0 {
						t.Fatalf("%s %s: forbidden %s called %d times", label, key, name, calls[name])
					}
				}
				vectors[key] = calls
			}
		}
	}
	return vectors
}

func requireDetailVectors(t *testing.T, label string, vectors map[string]map[string]int) {
	t.Helper()
	for key, calls := range vectors {
		want, ok := detailCallVectors[key]
		if !ok {
			t.Errorf("%s: no recorded vector; got %#v", key, calls)
			continue
		}
		if !reflect.DeepEqual(want, calls) {
			t.Fatalf("%s %s: vector %v, want %v", label, key, calls, want)
		}
	}
}

func TestTaskDetailStoreCallsStayFixed(t *testing.T) {
	for _, size := range []int{1, 5} {
		label := fmt.Sprintf("size %d", size)
		requireDetailVectors(t, label, measureDetailVectors(t, newDetailFixture(t, size), label))
	}
}

// TestTaskDetailStoreCallsStayFixedPerShape grows each shape alone, then all
// of them together, and requires the same complete and bounded vectors.
func TestTaskDetailStoreCallsStayFixedPerShape(t *testing.T) {
	const large = 6
	grow := map[string]func(*detailShapes){
		"orders":    func(s *detailShapes) { s.orders = large },
		"attempts":  func(s *detailShapes) { s.attempts = large },
		"citations": func(s *detailShapes) { s.citations = large },
		"context":   func(s *detailShapes) { s.context = large },
		"artifacts": func(s *detailShapes) { s.artifacts = large },
		"history":   func(s *detailShapes) { s.history = 40 * large },
		"reviews":   func(s *detailShapes) { s.reviews = large },
		"cycles":    func(s *detailShapes) { s.cycles = large },
		"all":       func(s *detailShapes) { *s = uniformShapes(large); s.history = 40 * large },
	}
	for name, apply := range grow {
		shapes := uniformShapes(1)
		apply(&shapes)
		label := "grown " + name
		requireDetailVectors(t, label, measureDetailVectors(t, newShapedDetailFixture(t, shapes), label))
	}
}

// detailPNG encodes a distinct valid PNG per task and index, so each
// evidence artifact has its own content address.
func detailPNG(t *testing.T, taskID string, index int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2+index, 1+len(taskID)%7))
	for i, b := range []byte(taskID) {
		img.Set(i%img.Bounds().Dx(), 0, color.RGBA{R: b, G: byte(index), B: byte(i), A: 255})
	}
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// detailRequest builds the same authenticated, routed request context the
// middleware builds for the operator bearer token, so the new handler and the
// legacy oracle read exactly the same inputs.
func detailRequest(t *testing.T, id string, bounded bool) *http.Request {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, detailPath(id, bounded), nil)
	route := chi.NewRouteContext()
	route.URLParams.Add("id", id)
	ctx := context.WithValue(request.Context(), chi.RouteCtxKey, route)
	credential := core.AuthenticatedCredential{ID: "legacy", OwnerUserID: "local-operator", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}
	ctx = store.WithWorkspace(store.WithCredential(store.WithActor(ctx, store.Actor{ID: "user:local-operator", Role: core.ActorUser}), credential), "demo")
	return request.WithContext(ctx)
}

func serveDetail(t *testing.T, handler func(http.ResponseWriter, *http.Request), id string, bounded bool) *httptest.ResponseRecorder {
	t.Helper()
	response := httptest.NewRecorder()
	handler(response, detailRequest(t, id, bounded))
	return response
}

// withoutTaskContext removes task.context, which the legacy assembly lost
// for approved and merge-gate tasks: its post-readiness reload replaced the
// task after the context was computed.
func withoutTaskContext(t *testing.T, body []byte) ([]byte, json.RawMessage) {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatal(err)
	}
	var task map[string]json.RawMessage
	if err := json.Unmarshal(fields["task"], &task); err != nil {
		t.Fatalf("task field: %v in %s", err, body)
	}
	context := task["context"]
	delete(task, "context")
	fields["task"], _ = json.Marshal(task)
	out, _ := json.Marshal(fields)
	return out, context
}

func TestTaskDetailBodiesMatchPreviousAssembly(t *testing.T) {
	for _, size := range []int{1, 4} {
		f := newDetailFixture(t, size)
		d := newDetailServer(f)
		for _, branch := range detailBranches {
			for _, bounded := range []bool{false, true} {
				id := f.branches[branch]
				label := fmt.Sprintf("size %d %s bounded=%v", size, branch, bounded)
				legacy := serveDetail(t, func(w http.ResponseWriter, r *http.Request) { legacyTaskActivity(d.server, w, r) }, id, bounded)
				current := serveDetail(t, d.server.getTaskActivity, id, bounded)
				if legacy.Code != http.StatusOK || current.Code != http.StatusOK {
					t.Fatalf("%s: legacy %d %s, current %d %s", label, legacy.Code, legacy.Body, current.Code, current.Body)
				}
				if legacy.Header().Get("X-Conveyor-Detail-View") != current.Header().Get("X-Conveyor-Detail-View") {
					t.Fatalf("%s: view headers differ", label)
				}
				if branch != "gate" && branch != "approved" {
					if !bytes.Equal(legacy.Body.Bytes(), current.Body.Bytes()) {
						t.Fatalf("%s: body differs\nlegacy:  %s\ncurrent: %s", label, legacy.Body, current.Body)
					}
					continue
				}
				legacyRest, legacyContext := withoutTaskContext(t, legacy.Body.Bytes())
				currentRest, currentContext := withoutTaskContext(t, current.Body.Bytes())
				if !bytes.Equal(legacyRest, currentRest) {
					t.Fatalf("%s: body outside task.context differs\nlegacy:  %s\ncurrent: %s", label, legacyRest, currentRest)
				}
				events, err := f.st.ListEvents(f.ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				want, err := store.TaskContextFromEvents(f.ctx, f.st, events)
				if err != nil {
					t.Fatal(err)
				}
				if want.Proposals, err = f.st.ListTaskContextProposals(f.ctx, id, core.TaskContextProposalProposed); err != nil {
					t.Fatal(err)
				}
				wantJSON, _ := json.Marshal(want)
				if string(currentContext) != string(wantJSON) || string(legacyContext) != "{}" {
					t.Fatalf("%s: context current=%s want=%s legacy=%s", label, currentContext, wantJSON, legacyContext)
				}
			}
		}
	}
}

func TestTaskDetailCapabilitiesMatchPerCapabilityAuthority(t *testing.T) {
	roles := []core.WorkspaceRole{core.WorkspaceRoleViewer, core.WorkspaceRoleExecutor, core.WorkspaceRoleContributor, core.WorkspaceRoleMaintainer, core.WorkspaceRoleOperator, ""}
	credentials := map[string]core.AuthenticatedCredential{
		"user operator scope": {ID: "pat", OwnerUserID: "usr_member", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator},
		"user plain scope":    {ID: "pat", OwnerUserID: "usr_member", Kind: core.CredentialUser},
		"agent":               {ID: "agent", OwnerUserID: "usr_member", Kind: retiredAgentKind, Scope: core.CredentialScopeOperator},
		// A worker reaches reads through its actor, without a user credential.
		"worker": {},
	}
	for _, role := range roles {
		for name, credential := range credentials {
			for _, scoped := range []bool{true, false} {
				for _, configured := range []bool{true, false} {
					label := fmt.Sprintf("role=%q %s scoped=%v memberships=%v", role, name, scoped, configured)
					members := &membershipFixture{roles: map[string]map[string]core.WorkspaceRole{}}
					if role != "" {
						members.roles["usr_member"] = map[string]core.WorkspaceRole{"demo": role}
					}
					counted := &countingMemberships{MembershipStore: members}
					server := NewServer(store.NewMemory())
					if configured {
						server.Memberships = counted
					}
					ctx := store.WithActor(t.Context(), store.Actor{ID: store.WorkerActorID("detail-worker"), Role: core.ActorWorker})
					if credential.Kind != "" {
						ctx = store.WithCredential(ctx, credential)
					}
					if scoped {
						ctx = store.WithWorkspace(ctx, "demo")
					}
					want, wantErr := server.nextActionOptionsFor(ctx)
					single := counted.single
					counted.single = 0
					got, gotErr := server.detailNextActionOptions(ctx)
					if wantErr != nil || gotErr != nil || !reflect.DeepEqual(want.Capabilities, got.Capabilities) {
						t.Fatalf("%s: batched %v (%v), per capability %v (%v)", label, got.Capabilities, gotErr, want.Capabilities, wantErr)
					}
					if got.MergeReadiness == nil || counted.single != 0 || counted.batch > 1 || (counted.batch == 1) != (single > 0) {
						t.Fatalf("%s: batch=%d single=%d (per-capability path made %d)", label, counted.batch, counted.single, single)
					}
				}
			}
		}
	}
	// A revoked binding grants nothing, and an authority failure fails closed.
	members := &membershipFixture{roles: map[string]map[string]core.WorkspaceRole{"usr_member": {"demo": core.WorkspaceRoleOperator}}}
	server := NewServer(store.NewMemory())
	server.Memberships = members
	ctx := store.WithWorkspace(store.WithCredential(t.Context(), credentials["user plain scope"]), "demo")
	if granted, err := server.detailNextActionOptions(ctx); err != nil || len(granted.Capabilities) != len(nextActionCapabilities) {
		t.Fatalf("operator binding: %v %v", granted.Capabilities, err)
	}
	delete(members.roles, "usr_member")
	if revoked, err := server.detailNextActionOptions(ctx); err != nil || len(revoked.Capabilities) != 0 {
		t.Fatalf("revoked binding: %v %v", revoked.Capabilities, err)
	}
	members.authorizeErrs = map[core.Capability]error{core.CapabilityRecoverWork: errors.New("authority unavailable")}
	if _, err := server.detailNextActionOptions(ctx); err == nil {
		t.Fatal("authority failure granted capabilities")
	}

	// Through the route, an authority failure answers 500 and the batch
	// replaces the four per-capability decisions.
	f := newDetailFixture(t, 1)
	d := newDetailServer(f)
	counted := &countingMemberships{MembershipStore: &membershipFixture{roles: map[string]map[string]core.WorkspaceRole{"local-operator": {"demo": core.WorkspaceRoleOperator}}}}
	d.server.Memberships = counted
	if response := d.get(t, detailPath(f.branches["checkpoint"], true)); response.Code != http.StatusOK || counted.batch != 1 {
		t.Fatalf("routed read: %d batch=%d single=%d %s", response.Code, counted.batch, counted.single, response.Body)
	}
	counted.MembershipStore.(*membershipFixture).authorizeErrs = map[core.Capability]error{core.CapabilityConfirmDocuments: errors.New("authority unavailable")}
	// Route admission is a separate decision; fail only the detail batch.
	d.server.Memberships = &batchFailingMemberships{MembershipStore: counted}
	if response := d.get(t, detailPath(f.branches["checkpoint"], true)); response.Code != http.StatusInternalServerError {
		t.Fatalf("authority failure: %d %s", response.Code, response.Body)
	}
}

// batchFailingMemberships admits routes but fails the detail's batch.
type batchFailingMemberships struct{ store.MembershipStore }

func (b *batchFailingMemberships) AuthorizeWorkspace(ctx context.Context, userID, workspaceID string, capability core.Capability) (bool, error) {
	return true, nil
}

func (b *batchFailingMemberships) AuthorizeWorkspaceCapabilities(context.Context, string, string, []core.Capability) (map[core.Capability]bool, error) {
	return nil, errors.New("authority unavailable")
}

// metadataFailingStore fails the detail's one document-metadata set read.
type metadataFailingStore struct{ store.Store }

func (m metadataFailingStore) ListDocumentMetadata(context.Context, []string) (store.DocumentMetadataSet, error) {
	return store.DocumentMetadataSet{}, errors.New("metadata unavailable")
}

func TestTaskDetailDocumentAndArtifactSelections(t *testing.T) {
	f := &detailFixture{batchHTTPFixture: newBatchHTTPFixture(t), branches: map[string]string{}}
	task := f.task(t, "selections", core.TaskRunning, "")
	// A requirement and a System Design share one ID: the citation resolves
	// to the requirement, the design attachment to the design.
	shared := f.requirement(t, "shared", true)
	f.design(t, shared)
	design := f.design(t, "dsn-selection-"+strings.ToLower(core.NewTaskID()))
	if _, err := f.st.UpdateTaskContext(f.ctx, task.ID, store.TaskContextChange{Add: store.TaskContextInput{RequirementIDs: []string{shared}, DesignIDs: []string{shared, design}}}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.ArchiveSystemDesign(f.ctx, design, "operator", nil); err != nil {
		t.Fatal(err)
	}
	f.order(t, task, core.StageImplement, func(order *core.WorkOrder) {
		order.LastAttemptOutcome = core.WorkOrderOutcomeReleased
		order.Checkpoint = &core.WorkOrderCheckpoint{DecisionRequest: "Decide the shared document.", Class: core.WorkOrderCheckpointClassAuthorityConflict, Citations: []core.WorkOrderAuthorityConflictCitation{{DocumentID: shared, CitedVersion: 1}, {DocumentID: design, CitedVersion: 1}, {DocumentID: shared, CitedVersion: 1}}}
	})
	// One content linked to the task twice, as an attachment and as
	// evidence, beside artifacts that tie on creation time.
	evidence := detailPNG(t, task.ID, 9)
	for _, role := range []core.ArtifactRole{core.ArtifactRoleTaskContext, core.ArtifactRoleVerificationEvidence} {
		if _, err := f.st.CreateArtifact(f.ctx, core.Artifact{Workspace: "demo", Name: "shared.png", ContentType: "image/png", Role: role, TaskID: task.ID, CreatedAt: f.now}, evidence); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 4; i++ {
		if _, err := f.st.CreateArtifact(f.ctx, core.Artifact{Workspace: "demo", Name: fmt.Sprintf("tie-%d.txt", i), ContentType: "text/plain", Role: core.ArtifactRoleTaskContext, TaskID: task.ID, CreatedAt: f.now}, []byte(fmt.Sprintf("tie %d %s", i, task.ID))); err != nil {
			t.Fatal(err)
		}
	}
	d := newDetailServer(f)
	legacy := serveDetail(t, func(w http.ResponseWriter, r *http.Request) { legacyTaskActivity(d.server, w, r) }, task.ID, false)
	current := serveDetail(t, d.server.getTaskActivity, task.ID, false)
	if legacy.Code != http.StatusOK || current.Code != http.StatusOK {
		t.Fatalf("legacy %d, current %d %s", legacy.Code, current.Code, current.Body)
	}
	var legacyBody, currentBody struct {
		Task                 core.Task              `json:"task"`
		WorkOrders           []json.RawMessage      `json:"work_orders"`
		Attachments          []core.Artifact        `json:"attachments"`
		VerificationEvidence []core.Artifact        `json:"verification_evidence"`
		Rest                 map[string]interface{} `json:"-"`
	}
	if err := json.Unmarshal(legacy.Body.Bytes(), &legacyBody); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(current.Body.Bytes(), &currentBody); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(legacyBody.Task.Context, currentBody.Task.Context) || !reflect.DeepEqual(legacyBody.WorkOrders, currentBody.WorkOrders) {
		t.Fatalf("context or checkpoint differs:\nlegacy:  %+v %s\ncurrent: %+v %s", legacyBody.Task.Context, legacyBody.WorkOrders, currentBody.Task.Context, currentBody.WorkOrders)
	}
	if len(currentBody.Task.Context.Designs) != 2 || currentBody.Task.Context.Designs[0].Title == "" || !strings.Contains(string(currentBody.WorkOrders[0]), `"document_kind":"requirement"`) {
		t.Fatalf("shared ID lost a tier: %+v %s", currentBody.Task.Context, currentBody.WorkOrders[0])
	}
	// Ties keep the legacy membership, in the deterministic (created_at, id,
	// role) order of the task-node read.
	for name, pair := range map[string][2][]core.Artifact{"attachments": {legacyBody.Attachments, currentBody.Attachments}, "evidence": {legacyBody.VerificationEvidence, currentBody.VerificationEvidence}} {
		was, now := append([]core.Artifact(nil), pair[0]...), pair[1]
		sort.Slice(was, func(i, j int) bool {
			if !was[i].CreatedAt.Equal(was[j].CreatedAt) {
				return was[i].CreatedAt.Before(was[j].CreatedAt)
			}
			if was[i].ID != was[j].ID {
				return was[i].ID < was[j].ID
			}
			return was[i].Role < was[j].Role
		})
		if !reflect.DeepEqual(was, now) {
			t.Fatalf("%s: legacy (sorted) %+v, current %+v", name, was, now)
		}
	}
	if len(currentBody.Attachments) != 5 || len(currentBody.VerificationEvidence) != 1 || currentBody.VerificationEvidence[0].DownloadURL != "/v1/artifacts/"+currentBody.VerificationEvidence[0].ID {
		t.Fatalf("attachments=%+v evidence=%+v", currentBody.Attachments, currentBody.VerificationEvidence)
	}

	// A citation with neither row fails both assemblies.
	missing := f.task(t, "missing citation", core.TaskRunning, "")
	f.order(t, missing, core.StageImplement, func(order *core.WorkOrder) {
		order.LastAttemptOutcome = core.WorkOrderOutcomeReleased
		order.Checkpoint = &core.WorkOrderCheckpoint{DecisionRequest: "Decide.", Class: core.WorkOrderCheckpointClassAuthorityConflict, Citations: []core.WorkOrderAuthorityConflictCitation{{DocumentID: "missing-document", CitedVersion: 1}}}
	})
	if legacy, current := serveDetail(t, func(w http.ResponseWriter, r *http.Request) { legacyTaskActivity(d.server, w, r) }, missing.ID, false), serveDetail(t, d.server.getTaskActivity, missing.ID, false); legacy.Code != http.StatusInternalServerError || current.Code != http.StatusInternalServerError {
		t.Fatalf("missing citation: legacy %d, current %d", legacy.Code, current.Code)
	}
	// A failed metadata set read fails closed.
	failing := NewServer(metadataFailingStore{f.st})
	if response := serveDetail(t, failing.getTaskActivity, task.ID, true); response.Code != http.StatusInternalServerError {
		t.Fatalf("metadata failure: %d %s", response.Code, response.Body)
	}
}

// decisionFailingStore fails the detail's one cited-decision read.
type decisionFailingStore struct{ store.Store }

func (decisionFailingStore) ListCitedDecisions(context.Context, []string) (map[string]core.Decision, error) {
	return nil, errors.New("decisions unavailable")
}

// The task detail states each decision citation with its title, replacement,
// and proposals and no version, beside unchanged document citations. One read
// serves the cards and the next action, so they agree (component-work-orders
// rule 9; component-http-api, Request-scoped detail reads; DEC-199).
func TestTaskDetailDecisionCheckpoint(t *testing.T) {
	f := &detailFixture{batchHTTPFixture: newBatchHTTPFixture(t), branches: map[string]string{}}
	human := store.WithActor(f.ctx, store.Actor{ID: "operator", Role: core.ActorHuman})
	propose := func(supersedes string) string {
		t.Helper()
		decision, err := f.st.ProposeDecision(human, core.Decision{Statement: "Detail decision\nwith two lines.", Context: "Fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator, Supersedes: supersedes})
		if err != nil {
			t.Fatal(err)
		}
		return decision.ID
	}
	confirm := func(id string) string {
		t.Helper()
		if _, err := f.st.ConfirmDecision(human, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	requirement := f.requirement(t, "decision detail", true)
	cited := confirm(propose(""))
	won, left := propose(cited), propose(cited)
	stop := func(name string, citations ...core.WorkOrderAuthorityConflictCitation) core.Task {
		t.Helper()
		task := f.task(t, name, core.TaskRunning, "")
		f.order(t, task, core.StageImplement, func(order *core.WorkOrder) {
			order.LastAttemptID, order.LastAttemptOutcome = "attempt-"+task.ID, core.WorkOrderOutcomeReleased
			order.Checkpoint = &core.WorkOrderCheckpoint{DecisionRequest: "Replace the cited decision.", Class: core.WorkOrderCheckpointClassAuthorityConflict, Citations: citations}
		})
		return task
	}
	alone := stop("decision only", core.WorkOrderAuthorityConflictCitation{DocumentID: cited}, core.WorkOrderAuthorityConflictCitation{DocumentID: cited, StatementOrSectionID: "2"})
	mixed := stop("mixed", core.WorkOrderAuthorityConflictCitation{DocumentID: requirement, CitedVersion: 1}, core.WorkOrderAuthorityConflictCitation{DocumentID: cited})
	documents := stop("documents only", core.WorkOrderAuthorityConflictCitation{DocumentID: requirement, CitedVersion: 1})

	type citationJSON struct {
		DocumentID string `json:"document_id"`
		Kind       string `json:"document_kind"`
		Title      string `json:"document_title"`
		Cited      *int   `json:"cited_version"`
		Current    *int   `json:"current_confirmed_version"`
		Clause     string `json:"statement_or_section_id"`
		Successor  string `json:"confirmed_successor_id"`
		Newer      *bool  `json:"newer_confirmed"`
		Pending    []struct {
			ID         string    `json:"id"`
			Title      string    `json:"title"`
			Tier       string    `json:"tier"`
			Version    *int      `json:"version"`
			Origin     string    `json:"origin_type"`
			ProposedAt time.Time `json:"proposed_at"`
			Supersedes string    `json:"supersedes"`
			CanConfirm *bool     `json:"can_confirm"`
			Reason     string    `json:"confirm_withheld_reason"`
		} `json:"pending_proposals"`
	}
	type checkpointJSON struct {
		Citations []citationJSON `json:"citations"`
		Direction string         `json:"suggested_direction"`
	}
	d := newDetailServer(f)
	read := func(task core.Task, decisionReads int) (checkpointJSON, nextaction.NextAction) {
		t.Helper()
		var checkpoint checkpointJSON
		for _, bounded := range []bool{false, true} {
			d.counter.reset()
			response := d.get(t, detailPath(task.ID, bounded))
			if response.Code != http.StatusOK {
				t.Fatalf("detail bounded=%v: %d %s", bounded, response.Code, response.Body)
			}
			if calls := d.counter.reset(); calls["ListCitedDecisions"] != decisionReads {
				t.Fatalf("detail bounded=%v read decisions %d times, want %d", bounded, calls["ListCitedDecisions"], decisionReads)
			}
			var body struct {
				WorkOrders []struct {
					Checkpoint checkpointJSON `json:"checkpoint"`
				} `json:"work_orders"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || len(body.WorkOrders) != 1 {
				t.Fatalf("detail body (%v): %s", err, response.Body)
			}
			checkpoint = body.WorkOrders[0].Checkpoint
		}
		var action nextaction.NextAction
		batchHTTPGet(t, d.server, "/v1/tasks/"+task.ID+"/next-action?workspace_id=demo", &action)
		return checkpoint, action
	}
	requireDecision := func(label string, got citationJSON, clause, successor string, pending ...string) {
		t.Helper()
		if got.DocumentID != cited || got.Kind != "decision" || got.Title != "Detail decision with two lines." || got.Cited != nil || got.Current != nil || got.Clause != clause || got.Successor != successor || got.Newer == nil || *got.Newer != (successor != "") || got.Pending == nil || len(got.Pending) != len(pending) {
			t.Fatalf("%s: citation = %+v, want %s by %q with %v", label, got, cited, successor, pending)
		}
		for i, id := range pending {
			proposal := got.Pending[i]
			reason := ""
			if successor != "" {
				reason = cited + " was replaced by " + successor + ". You can dismiss " + id + "."
			}
			if proposal.ID != id || proposal.Tier != "decision" || proposal.Version != nil || proposal.Title != "Detail decision with two lines." || proposal.Origin != "operator" || proposal.ProposedAt.IsZero() || proposal.Supersedes != cited || proposal.CanConfirm == nil || *proposal.CanConfirm != (successor == "") || proposal.Reason != reason {
				t.Fatalf("%s: proposal = %+v, want %s with reason %q", label, proposal, id, reason)
			}
		}
	}
	requireDocument := func(label string, got citationJSON, current int) {
		t.Helper()
		if got.DocumentID != requirement || got.Kind != "requirement" || got.Cited == nil || *got.Cited != 1 || got.Current == nil || *got.Current != current || got.Successor != "" || got.Newer == nil || *got.Newer != (current > 1) || len(got.Pending) != 0 {
			t.Fatalf("%s: citation = %+v, want the requirement at v%d", label, got, current)
		}
	}
	direction := func(action nextaction.NextAction) string {
		for _, choice := range action.Choices {
			if choice.ID == "answer" {
				return choice.Direction
			}
		}
		t.Fatalf("no answer choice in %+v", action.Choices)
		return ""
	}
	check := func(label, successor string, current int, aloneDirection, mixedDirection string, pending ...string) {
		t.Helper()
		got, action := read(alone, 1)
		requireDecision(label+" alone", got.Citations[0], "", successor, pending...)
		requireDecision(label+" alone, second clause", got.Citations[1], "2", successor, pending...)
		if got.Direction != aloneDirection || direction(action) != aloneDirection {
			t.Fatalf("%s alone: detail direction %q, next action %q, want %q", label, got.Direction, direction(action), aloneDirection)
		}
		got, action = read(mixed, 1)
		requireDocument(label+" mixed", got.Citations[0], current)
		requireDecision(label+" mixed", got.Citations[1], "", successor, pending...)
		if got.Direction != mixedDirection || direction(action) != mixedDirection {
			t.Fatalf("%s mixed: detail direction %q, next action %q, want %q", label, got.Direction, direction(action), mixedDirection)
		}
	}
	const prefix = "Continue under the newly confirmed authority: "
	check("two proposals", "", 1, "", "", won, left)
	confirm(won)
	check("one won", won, 1, "", "", left)
	if _, err := f.st.DismissDecision(human, left); err != nil {
		t.Fatal(err)
	}
	check("answered beside an unanswered document", won, 1, prefix+cited+" by "+won+".", "")
	revised, err := f.st.ProposeRequirementVersion(f.ctx, core.RequirementVersion{RequirementID: requirement, Content: "# Decision detail v2", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "The read states both."}}, Origin: core.RequirementOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = f.st.ConfirmRequirementVersion(f.ctx, requirement, revised.Version); err != nil {
		t.Fatal(err)
	}
	last := confirm(propose(won))
	check("replaced twice", last, 2, prefix+cited+" by "+last+".", prefix+requirement+" v2, "+cited+" by "+last+".")

	// A stop that cites documents only reads no decision.
	if got, _ := read(documents, 0); got.Direction != prefix+requirement+" v2." {
		t.Fatalf("document direction = %q", got.Direction)
	}
	// The standalone activity assembly reads the same decisions.
	orders, err := f.st.ListTaskWorkOrders(f.ctx, mixed.ID)
	if err != nil {
		t.Fatal(err)
	}
	views, err := d.server.checkpointWorkOrderViews(f.ctx, orders, nil)
	if err != nil || len(views) != 1 || views[0].Checkpoint.Citations[1].ConfirmedSuccessorID != last || views[0].Checkpoint.SuggestedDirection == "" {
		t.Fatalf("standalone views = %+v, %v", views, err)
	}
	// A checkpoint stored before decision citations decodes unchanged.
	const stored = `{"decision_request":"Decide.","class":"authority_conflict","citations":[{"document_id":"req-old","cited_version":3,"statement_or_section_id":"REQ-1"}]}`
	var legacy core.WorkOrderCheckpoint
	if err = json.Unmarshal([]byte(stored), &legacy); err != nil {
		t.Fatal(err)
	}
	if raw, err := json.Marshal(legacy); err != nil || string(raw) != stored {
		t.Fatalf("legacy checkpoint = %s (%v), want %s", raw, err, stored)
	}

	// A failed read, and a citation of a decision the workspace does not
	// have, fail the detail instead of dropping the citation.
	failing := NewServer(decisionFailingStore{f.st})
	if response := serveDetail(t, failing.getTaskActivity, alone.ID, true); response.Code != http.StatusInternalServerError {
		t.Fatalf("decision read failure: %d %s", response.Code, response.Body)
	}
	missing := stop("missing decision", core.WorkOrderAuthorityConflictCitation{DocumentID: "DEC-999"})
	if response := serveDetail(t, d.server.getTaskActivity, missing.ID, true); response.Code != http.StatusInternalServerError {
		t.Fatalf("missing decision: %d %s", response.Code, response.Body)
	}
}

// gatedHook is a readiness hook whose calls block until released, so tests
// order concurrent readers with channels instead of sleeps.
type gatedHook struct {
	mu      sync.Mutex
	calls   int
	entered chan struct{}
	release chan struct{}
	result  func(context.Context, core.Task) (dispatch.MergeReadiness, error)
}

func newGatedHook(result func(context.Context, core.Task) (dispatch.MergeReadiness, error)) *gatedHook {
	return &gatedHook{entered: make(chan struct{}, 16), release: make(chan struct{}), result: result}
}

func (g *gatedHook) call(ctx context.Context, task core.Task) (dispatch.MergeReadiness, error) {
	g.mu.Lock()
	g.calls++
	g.mu.Unlock()
	g.entered <- struct{}{}
	select {
	case <-g.release:
	case <-ctx.Done():
		return dispatch.MergeReadiness{}, ctx.Err()
	}
	return g.result(ctx, task)
}

func (g *gatedHook) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls
}

func mergeable(_ context.Context, task core.Task) (dispatch.MergeReadiness, error) {
	return dispatch.MergeReadiness{State: "MERGEABLE", HeadSHA: task.ApprovedHeadSHA}, nil
}

func TestTaskDetailReadinessCache(t *testing.T) {
	now := time.Date(2026, 10, 29, 2, 0, 0, 0, time.UTC)
	ctx := store.WithWorkspace(t.Context(), "demo")
	task := core.Task{ID: "task-a", State: core.TaskApproved, ApprovedHeadSHA: "head-1"}
	immediate := func(result func(context.Context, core.Task) (dispatch.MergeReadiness, error)) (*int, func(context.Context, core.Task) (dispatch.MergeReadiness, error)) {
		calls := 0
		return &calls, func(ctx context.Context, task core.Task) (dispatch.MergeReadiness, error) {
			calls++
			return result(ctx, task)
		}
	}

	t.Run("ConcurrentMissesShareOneCall", func(t *testing.T) {
		cache := &mergeReadinessCache{clock: func() time.Time { return now }}
		hook := newGatedHook(mergeable)
		results := make(chan bool, 4)
		go func() {
			_, fresh, err := cache.readObserved(ctx, task, hook.call, now)
			results <- err == nil && fresh
		}()
		<-hook.entered
		for i := 0; i < 3; i++ {
			go func() {
				_, fresh, err := cache.readObserved(ctx, task, hook.call, now)
				results <- err == nil && fresh
			}()
		}
		close(hook.release)
		for i := 0; i < 4; i++ {
			if !<-results {
				t.Fatal("a reader of the shared call failed or was not fresh")
			}
		}
		if hook.count() != 1 {
			t.Fatalf("hook calls = %d, want 1", hook.count())
		}
	})

	t.Run("ExpiryKeysAndFailures", func(t *testing.T) {
		clock := now
		cache := &mergeReadinessCache{clock: func() time.Time { return clock }}
		calls, hook := immediate(mergeable)
		read := func(task core.Task, since time.Time) bool {
			t.Helper()
			_, fresh, err := cache.readObserved(ctx, task, hook, since)
			if err != nil {
				t.Fatal(err)
			}
			return fresh
		}
		if !read(task, clock) || *calls != 1 {
			t.Fatalf("first read calls=%d", *calls)
		}
		clock = clock.Add(time.Second)
		// An entry stored before the caller's task read is not fresh.
		if read(task, clock) || *calls != 1 {
			t.Fatalf("warm read calls=%d", *calls)
		}
		// An entry stored at or after the caller's task read is fresh.
		if !read(task, clock.Add(-2*time.Second)) || *calls != 1 {
			t.Fatalf("entry newer than the read: calls=%d", *calls)
		}
		for _, changed := range []core.Task{
			{ID: "task-a", State: core.TaskApproved, ApprovedHeadSHA: "head-2"},
			{ID: "task-a", State: core.TaskApproved, ApprovedHeadSHA: "head-2", MergeApproval: true},
			{ID: "task-a", State: core.TaskAwaiting, GateKind: core.GateKindMergeApproval, ReviewedHeadSHA: "head-2", MergeApproval: true},
			{ID: "task-b", State: core.TaskApproved, ApprovedHeadSHA: "head-2"},
		} {
			before := *calls
			read(changed, clock)
			if *calls != before+1 {
				t.Fatalf("key change %+v reused another key's entry", changed)
			}
		}
		// Other keys' entries never evicted the first key's entry.
		before := *calls
		read(task, clock)
		if *calls != before {
			t.Fatal("another key's entry evicted this key's entry")
		}
		otherWorkspace := store.WithWorkspace(t.Context(), "other")
		if _, _, err := cache.readObserved(otherWorkspace, task, hook, clock); err != nil || *calls != before+1 {
			t.Fatalf("workspace collision: calls=%d err=%v", *calls, err)
		}
		before = *calls
		clock = clock.Add(mergeReadinessReuse)
		read(task, clock)
		if *calls != before+1 {
			t.Fatal("an expired entry was reused")
		}
		failures, failing := immediate(func(context.Context, core.Task) (dispatch.MergeReadiness, error) {
			return dispatch.MergeReadiness{}, github.CategorizeError(errors.New("forge unavailable"))
		})
		fail := core.Task{ID: "task-fail", State: core.TaskApproved, ApprovedHeadSHA: "head-1"}
		for i := 0; i < 2; i++ {
			if _, _, err := cache.readObserved(ctx, fail, failing, clock); err == nil {
				t.Fatal("failure answered success")
			}
		}
		if *failures != 2 || cache.lastKnown(ctx, fail) != nil {
			t.Fatalf("failure was cached: calls=%d", *failures)
		}
	})

	t.Run("CancelledWaiterReturnsAlone", func(t *testing.T) {
		cache := &mergeReadinessCache{clock: func() time.Time { return now }}
		hook := newGatedHook(mergeable)
		leader := make(chan error, 1)
		go func() {
			_, _, err := cache.readObserved(ctx, task, hook.call, now)
			leader <- err
		}()
		<-hook.entered
		waiterCtx, cancel := context.WithCancel(ctx)
		cancel()
		if _, _, err := cache.readObserved(waiterCtx, task, hook.call, now); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled waiter err = %v", err)
		}
		close(hook.release)
		if err := <-leader; err != nil {
			t.Fatal(err)
		}
		if cache.lastKnown(ctx, task) == nil || hook.count() != 1 {
			t.Fatalf("leader result not stored or extra calls: %d", hook.count())
		}
	})

	t.Run("LeaderCancellationLetsLiveWaiterCall", func(t *testing.T) {
		cache := &mergeReadinessCache{clock: func() time.Time { return now }}
		hook := newGatedHook(mergeable)
		leaderCtx, cancelLeader := context.WithCancel(ctx)
		leader := make(chan error, 1)
		go func() {
			_, _, err := cache.readObserved(leaderCtx, task, hook.call, now)
			leader <- err
		}()
		<-hook.entered
		waiter := make(chan error, 1)
		go func() {
			_, fresh, err := cache.readObserved(ctx, task, hook.call, now)
			if err == nil && !fresh {
				err = errors.New("waiter result not fresh")
			}
			waiter <- err
		}()
		cancelLeader()
		if err := <-leader; !errors.Is(err, context.Canceled) {
			t.Fatalf("leader err = %v", err)
		}
		<-hook.entered
		close(hook.release)
		if err := <-waiter; err != nil {
			t.Fatal(err)
		}
		if hook.count() != 2 {
			t.Fatalf("hook calls = %d, want the waiter's own call", hook.count())
		}
	})

	t.Run("OverlappingKeysKeepTheNewerEntry", func(t *testing.T) {
		// An older head's flight finishes after a newer head's: the newer
		// entry stays readable and its hook runs once in the window.
		cache := &mergeReadinessCache{clock: func() time.Time { return now }}
		oldHead := task
		newHead := core.Task{ID: task.ID, State: core.TaskApproved, ApprovedHeadSHA: "head-2"}
		oldHook := newGatedHook(mergeable)
		newCalls, newHook := immediate(mergeable)
		oldDone := make(chan error, 1)
		go func() {
			_, _, err := cache.readObserved(ctx, oldHead, oldHook.call, now)
			oldDone <- err
		}()
		<-oldHook.entered
		if _, _, err := cache.readObserved(ctx, newHead, newHook, now); err != nil || *newCalls != 1 {
			t.Fatalf("new head read: calls=%d err=%v", *newCalls, err)
		}
		close(oldHook.release)
		if err := <-oldDone; err != nil {
			t.Fatal(err)
		}
		if known := cache.lastKnown(ctx, newHead); known == nil || known.HeadSHA != "head-2" {
			t.Fatalf("the older completion evicted the newer entry: %+v", known)
		}
		if _, fresh, err := cache.readObserved(ctx, newHead, newHook, now.Add(time.Second)); err != nil || fresh || *newCalls != 1 {
			t.Fatalf("second new-head read: calls=%d fresh=%v err=%v", *newCalls, fresh, err)
		}
		if cache.lastKnown(ctx, oldHead) == nil || oldHook.count() != 1 {
			t.Fatalf("old head entry missing or extra calls: %d", oldHook.count())
		}
		// forget drops every key's entry for the task.
		cache.forget(ctx, task.ID)
		if cache.lastKnown(ctx, newHead) != nil || cache.lastKnown(ctx, oldHead) != nil {
			t.Fatal("forget kept an entry")
		}
	})

	t.Run("ForgetKeepsOldFlightOut", func(t *testing.T) {
		cache := &mergeReadinessCache{clock: func() time.Time { return now }}
		hook := newGatedHook(mergeable)
		leader := make(chan error, 1)
		go func() {
			_, _, err := cache.readObserved(ctx, task, hook.call, now)
			leader <- err
		}()
		<-hook.entered
		cache.forget(ctx, task.ID)
		close(hook.release)
		if err := <-leader; err != nil {
			t.Fatal(err)
		}
		if cache.lastKnown(ctx, task) != nil {
			t.Fatal("a flight from before forget stored its result")
		}
	})
}

// mutatingHookStore reports the post-hook task state once the hook has run,
// as a readiness read that begins a refresh review would.
type mutatingHookStore struct {
	store.Store
	mu     sync.Mutex
	mutate bool
}

func (m *mutatingHookStore) GetTask(ctx context.Context, id string) (core.Task, error) {
	task, err := m.Store.GetTask(ctx, id)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err == nil && m.mutate {
		task.State = core.TaskRunning
	}
	return task, err
}

func TestTaskDetailReadinessThroughRoute(t *testing.T) {
	f := newDetailFixture(t, 1)
	d := newDetailServer(f)
	failures := 0
	d.server.OnMergeReadiness = func(context.Context, core.Task) (dispatch.MergeReadiness, error) {
		failures++
		return dispatch.MergeReadiness{}, github.CategorizeError(errors.New("forge unavailable"))
	}
	// An approved task without readiness answers 503.
	if response := d.get(t, detailPath(f.branches["approved"], false)); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("approved failure: %d %s", response.Code, response.Body)
	}
	// A failed gate peek renders without merge_readiness or a merge choice.
	response := d.get(t, detailPath(f.branches["gate"], true))
	if response.Code != http.StatusOK {
		t.Fatalf("gate failure: %d %s", response.Code, response.Body)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if _, present := body["merge_readiness"]; present {
		t.Fatalf("gate failure carried readiness: %s", body["merge_readiness"])
	}
	if failures != 2 {
		t.Fatalf("hook calls = %d; failures must not be cached", failures)
	}
	// The projection then offers no merge choice; a successful peek does.
	nextAction := func() string {
		t.Helper()
		response := d.get(t, "/v1/tasks/"+f.branches["gate"]+"/next-action?workspace_id=demo")
		if response.Code != http.StatusOK {
			t.Fatalf("next action: %d %s", response.Code, response.Body)
		}
		return response.Body.String()
	}
	if action := nextAction(); strings.Contains(action, "/merge\"") {
		t.Fatalf("failed peek offered the merge choice: %s", action)
	}
	d.server.OnMergeReadiness = func(_ context.Context, task core.Task) (dispatch.MergeReadiness, error) {
		return dispatch.MergeReadiness{State: "MERGEABLE", HeadSHA: task.ReviewedHeadSHA}, nil
	}
	if response := d.get(t, detailPath(f.branches["gate"], true)); response.Code != http.StatusOK {
		t.Fatalf("gate success: %d", response.Code)
	}
	if action := nextAction(); !strings.Contains(action, "/merge\"") {
		t.Fatalf("successful peek offered no merge choice: %s", action)
	}
	// A hook that writes task state yields the post-hook task in the body.
	mutating := &mutatingHookStore{Store: f.st}
	server := NewServer(mutating)
	server.BearerToken, server.Workspace = "operator-token", "demo"
	server.OnMergeReadiness = func(_ context.Context, task core.Task) (dispatch.MergeReadiness, error) {
		mutating.mu.Lock()
		mutating.mutate = true
		mutating.mu.Unlock()
		return dispatch.MergeReadiness{State: "STALE", HeadSHA: "moved"}, nil
	}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, detailPath(f.branches["approved"], false), nil)
	request.Header.Set("Authorization", "Bearer operator-token")
	server.Handler().ServeHTTP(recorder, request)
	var item struct {
		Task           core.Task                `json:"task"`
		MergeReadiness *dispatch.MergeReadiness `json:"merge_readiness"`
	}
	if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &item) != nil || item.Task.State != core.TaskRunning || item.MergeReadiness == nil || item.MergeReadiness.State != "STALE" {
		t.Fatalf("post-hook state: %d %s", recorder.Code, recorder.Body)
	}
}

// tokenCredentials authenticates fixed bearer tokens to fixed credentials.
type tokenCredentials map[string]core.AuthenticatedCredential

func (c tokenCredentials) VerifyCredential(_ context.Context, token string) (core.AuthenticatedCredential, error) {
	if credential, ok := c[token]; ok {
		return credential, nil
	}
	return core.AuthenticatedCredential{}, core.ErrInvalidCredential
}

// TestTaskDetailCapabilitiesThroughRoute authenticates every caller through
// the real route against a live membership authority: each role, a user
// without a binding, a revoked binding, an agent (refused: the route admits
// human credentials only), and an operator-scope user
// on a server without a membership authority. Over an ordinary task and a
// verification-disposition task, it checks the admission answer, that the
// handler makes one batched decision and no per-capability decision, and
// that the body equals the per-capability assembly for the same caller.
func TestTaskDetailCapabilitiesThroughRoute(t *testing.T) {
	f := newDetailFixture(t, 1)
	disposition := f.task(t, "disposition", core.TaskRunning, "")
	f.order(t, disposition, core.StageVerify, func(order *core.WorkOrder) {
		order.LastAttemptID, order.LastAttemptOutcome = "attempt-"+disposition.ID, core.WorkOrderOutcomeReleased
		order.Checkpoint = &core.WorkOrderCheckpoint{Verification: &core.WorkOrderVerificationCheckpoint{ContextID: "context-" + disposition.ID, HeadSHA: "head", Reason: "unresolved", RequiredAction: "dispose", OperationIDs: []string{"operation-" + disposition.ID}}}
	})
	roles := []core.WorkspaceRole{core.WorkspaceRoleViewer, core.WorkspaceRoleExecutor, core.WorkspaceRoleContributor, core.WorkspaceRoleMaintainer, core.WorkspaceRoleOperator}
	credentials := tokenCredentials{}
	members := &membershipFixture{workspaces: []core.Workspace{{ID: "demo"}}, roles: map[string]map[string]core.WorkspaceRole{}}
	for _, role := range roles {
		owner := "usr_" + string(role)
		credentials["tok-"+string(role)] = core.AuthenticatedCredential{ID: "pat-" + string(role), OwnerUserID: owner, Kind: core.CredentialUser}
		members.roles[owner] = map[string]core.WorkspaceRole{"demo": role}
	}
	credentials["tok-missing"] = core.AuthenticatedCredential{ID: "pat-missing", OwnerUserID: "usr_missing", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}
	credentials["tok-revoked"] = core.AuthenticatedCredential{ID: "pat-revoked", OwnerUserID: "usr_revoked", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}
	credentials["tok-agent"] = core.AuthenticatedCredential{ID: "agent-1", OwnerUserID: "usr_operator", Kind: retiredAgentKind, Scope: core.CredentialScopeOperator}
	// The revoked caller held a binding that is gone before the request.
	members.roles["usr_revoked"] = map[string]core.WorkspaceRole{"demo": core.WorkspaceRoleOperator}
	delete(members.roles, "usr_revoked")

	d := newDetailServer(f)
	counted := &countingMemberships{MembershipStore: members}
	d.server.Credentials, d.server.Workspaces, d.server.Memberships = credentials, members, counted
	// The configured-token fallback without any membership authority.
	fallback := newDetailServer(f)

	type caller struct {
		name       string
		server     *Server
		token      string
		credential core.AuthenticatedCredential
		status     int
		batch      int
	}
	var callers []caller
	for _, role := range roles {
		callers = append(callers, caller{"role " + string(role), d.server, "tok-" + string(role), credentials["tok-"+string(role)], http.StatusOK, 1})
	}
	callers = append(callers,
		caller{"missing binding", d.server, "tok-missing", credentials["tok-missing"], http.StatusNotFound, 0},
		caller{"revoked binding", d.server, "tok-revoked", credentials["tok-revoked"], http.StatusNotFound, 0},
		// The REST detail admits human credentials only.
		caller{"agent", d.server, "tok-agent", credentials["tok-agent"], http.StatusUnauthorized, 0},
		caller{"operator scope without memberships", fallback.server, "operator-token", core.AuthenticatedCredential{ID: "legacy", OwnerUserID: "local-operator", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}, http.StatusOK, 0},
	)
	for _, c := range callers {
		for _, id := range []string{f.branches["checkpoint"], disposition.ID} {
			label := fmt.Sprintf("%s task %s", c.name, id)
			counted.single, counted.batch = 0, 0
			request := httptest.NewRequest(http.MethodGet, detailPath(id, true), nil)
			request.Header.Set("Authorization", "Bearer "+c.token)
			response := httptest.NewRecorder()
			c.server.Handler().ServeHTTP(response, request)
			if response.Code != c.status {
				t.Fatalf("%s: status %d, want %d: %s", label, response.Code, c.status, response.Body)
			}
			if c.status != http.StatusOK {
				// Admission refuses the caller before the handler.
				if counted.batch != 0 {
					t.Fatalf("%s: refused caller reached the detail batch", label)
				}
				continue
			}
			// Workspace resolution checks membership, then the route admits
			// the caller; durable stores answer both from one memoized binding.
			admission := 0
			if c.server == d.server {
				admission = 2
			}
			if counted.batch != c.batch || counted.single != admission {
				t.Fatalf("%s: batch=%d single=%d, want batch=%d and only the %d admission decision", label, counted.batch, counted.single, c.batch, admission)
			}
			// The per-capability assembly for the same authenticated caller.
			legacyRequest := detailRequest(t, id, true)
			ctx := store.WithCredential(legacyRequest.Context(), c.credential)
			ctx = store.WithActor(ctx, store.Actor{ID: store.UserActorID(c.credential.OwnerUserID), Role: core.ActorUser})
			legacy := httptest.NewRecorder()
			legacyTaskActivity(c.server, legacy, legacyRequest.WithContext(ctx))
			if legacy.Code != http.StatusOK || !bytes.Equal(legacy.Body.Bytes(), response.Body.Bytes()) {
				t.Fatalf("%s: route body differs from the per-capability assembly\nroute:  %s\nlegacy: %s", label, response.Body, legacy.Body)
			}
		}
	}
	// The disposition task's next action is the verification disposition.
	response := fallback.get(t, detailPath(disposition.ID, true))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"kind":"verification_disposition"`) {
		t.Fatalf("disposition fixture: %d %s", response.Code, response.Body)
	}
}
