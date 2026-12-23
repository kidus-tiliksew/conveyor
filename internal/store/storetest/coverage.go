package storetest

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// suiteMethods declares the public methods each suite exercises, including
// its shared fixtures and taskops command adapters. Additions to Backend
// require an explicit declaration and a behavioral case (DEC-38).
var suiteMethods = map[string][]string{
	"BoardConformance":             strings.Fields(`CreateTask GetTask ListTaskWorkOrders ListTasksFilteredWithoutBody ListWorkOrdersForTasks ListActivityMarkersForTasks ListLatestPullRequestEventsForTasks`),
	"Crates":                       strings.Fields(`AppendEvent ArchiveRequirement ClearTaskCrate ConfirmRequirementVersion CrateNames CreateCrate CreateRequirement CreateTask CreateTaskWithAttachments CreateTaskWithDependenciesAndContext FirstCrateRetargetBase GetCrate GetRequirement GetTask IsCrateBranch ListArtifacts ListCrateActivity ListCrateMembers ListCrateMembersLimited ListCrates ListEvents ListTaskContextEvents ListTaskContextProposals ListTaskPage ListTasks ListTasksFiltered ListWorkOrders ReadCrateInsightInputs SetTaskCrate UpdateCrate UpdateTaskContext BootstrapWorkspaceConfig GetCrateBriefing GetTaskByIntakeKey RecordCrateBriefing ListCratesWithBriefings JoinTaskCrate CreateWorkspace ApproveCratePlanCommand ApplyTaskCommand CancelTaskCommand CancelRiskOrderCommand GetApprovedSpecVersion GetLatestSpecVersion GetSpecVersion ListInterventions ListTaskRiskOrders ListTasksFilteredWithoutBody ListBlockingTaskIDs Log IsDurable`),
	"ChangeNotices":                strings.Fields(`Changes EnablePeers AppendEvent ListEvents CreateTask GetTask Log CreateWorkspace GetWorkspace WorkspaceConfig UpdateWorkspaceConfig NextDeadline CreateJob CreateWorkOrderCommand GetWorkOrder ClaimWorkOrderCommand UpdateWorkOrderCommand RecordCheckStatusDeadline ClearCheckStatusDeadline CreateRequirement ProposeRequirementVersion ConfirmRequirementVersion DismissRequirementVersion CreateSystemDesign ProposeSystemDesignVersion ConfirmSystemDesignVersion DismissSystemDesignVersion ProposeDecision ConfirmDecision DismissDecision BootstrapIdentity VerifyPersonalAccessToken GetCallerIdentity ProvisionIdentityUser GrantWorkspaceRole RevokeWorkspaceRole`),
	"RiskRatings":                  strings.Fields(`RecordRiskRating RaiseTaskRiskTier ListTaskRiskRatings ListRiskRatingsForTasks AcceptReviewDecisionCommand CreateReviewRoundCommand CreateTask GetTask ListEvents CreateSpecVersion ApproveSpecVersion CreateTaskWithDependenciesAndContext`),
	"PlanRiskOrders":               strings.Fields(`ApplyTaskCommand AttachTaskPlanCommand ChangeTaskPolicyCommand ApproveSpecVersion AutoApproveSpecVersionIfUnapproved MaterializeApprovedSpecVersionAtGate CreateTask CreateTaskWithDependenciesAndContext GetTask GetWorkOrder GetLatestSpecVersion GetApprovedSpecVersion ListTaskRiskOrders ListRiskOrdersForTasks ListTaskRiskRatings ListEvents ClaimWorkOrderCommand CompleteRiskOrderCommand CancelRiskOrderCommand RaiseTaskRiskTier ListElapsedWorkOrderTaskIDs ApplyWorkOrderClock ReleaseWorkerClaimCommand`),
	"LifecycleRules":               strings.Fields(`AcceptReviewDecisionCommand AppendEvent ApplyTaskCommand BootstrapIdentity CancelRiskOrderCommand CancelTaskCommand ChangeTaskPolicyCommand ClaimWorkOrderCommand ConfirmRequirementVersion CreateConflictFixCommand CreateJob CreateRequirement CreateReviewRoundCommand CreateRiskOrderCommand CreateTask CreateWorkOrderCommand GetCallerIdentity GetPullRequestClose GetTask GetWorkOrder GrantWorkspaceRole ListEvents ListInterventions ListJobs ListReviewRoundSeats ListTaskContextProposals ListTaskRiskOrders ListTaskRiskRatings ListTaskWorkOrders MergeTaskAtGateCommand ProposeTaskContext ProvisionIdentityUser QueuePullRequestClose StartOverTaskCommand SubmitImplementationCommand UpdateWorkOrderCommand UpdateWorkspaceConfig VerifyPersonalAccessToken WithTaskSideEffectLock WorkspaceConfig`),
	"TaskApprovals":                strings.Fields(`RecordTaskApproval ListTaskApprovals ListTaskApprovalsForTasks ListClaimEventsForTasks CreateTask GetTask ListEvents AppendEvent CreateJob ListTaskWorkOrders ListTaskRiskRatings MergeTaskAtGateCommand ApplyTaskCommand ListInterventions`),
	"ReviewPolicyStatuses":         strings.Fields(`QueueReviewPolicyStatus GetReviewPolicyStatus ListReviewPolicyStatuses UpdateReviewPolicyStatus ListOpenReviewPolicyStatuses ListReviewPolicyReconciliationTasks RaiseTaskRiskTier CreateTask GetTask ListTasks ListEvents ListTaskApprovals ApplyTaskCommand Log`),
	"HeadRiskOrders":               strings.Fields(`EnsureHeadRiskOrderCommand SubmitImplementationCommand CreateReviewRoundCommand RetryReviewRoundCommand UpdateWorkOrderCommand ListElapsedWorkOrderTaskIDs ApplyWorkOrderClock CompleteRiskOrderCommand CancelRiskOrderCommand ListTaskRiskOrders ClaimWorkOrderCommand RecordRiskRating ListTaskRiskRatings ChangeTaskPolicyCommand CancelTaskCommand ApplyTaskCommand CreateTask GetTask GetWorkOrder ListEvents CreateJob UpdateJob CreateWorkOrderCommand ListTaskWorkOrders ListReviewRoundSeats ListWorkOrdersForTasks ListCompactEvents GetApprovedSpecVersion Log ReconcileQueuedTasks RecordVerificationPullRequest MarkTaskApprovalStale AttachTaskPlanCommand ApproveSpecVersion CountEvents CreateStageWorkOrderCommand CreateRiskOrderCommand EnsureTaskEnqueued`),
	"DocumentationGate":            strings.Fields(`RecordDocumentationGateEvidence GetDocumentationGateEvidence CreateTask GetTask ListEvents CreateReviewRoundCommand AcceptReviewDecisionCommand`),
	"NextAction":                   strings.Fields(`ListFactoryActs CountOperatorAttention CreateTask AppendEvent GetTask ListTasks ListTaskContextProposals`),
	"Verification":                 strings.Fields(`AcceptReviewDecisionCommand AdvanceTaskRefreshHead ApplyVerification Changes ClaimWorkOrderCommand ConfirmSystemDesignVersion CreateReviewRoundCommand CreateSystemDesign CreateTask ExpireVerificationChunks GetWorkOrder ListJobs ListTaskWorkOrders MarkTaskApprovalStale NextDeadline ProposeSystemDesignVersion ReadVerification ReadVerificationArtifact ReconcileVerificationClaims ReconcileVerificationDeliveries RecordVerificationPullRequest RecoverWorkOrderCommand ReleaseWorkerClaimCommand RunVerificationDelivery TranslateVerificationPublication`),
	"ImplementerEvidence":          strings.Fields(`WriteImplementerEvidence ExpireImplementerUploads ClaimWorkOrderCommand CreateArtifact CreateStageWorkOrderCommand CreateTask GetArtifact GetWorkOrder ListArtifacts ListEvents NextDeadline RecoverWorkOrderCommand ReleaseWorkerClaimCommand RenewWorkerClaimCommand SubmitImplementationCommand`),
	"ArtifactRepair":               strings.Fields(`RepairArtifactMetadata CreateArtifact GetArtifact ListArtifacts ListEvents`),
	"FeatureRetirement":            strings.Fields(`BootstrapWorkspaceConfig CreateArtifact CreatePlanningSession CreateRequirement CreateTask GetArtifact GetArtifactForPlanningSession GetTask ListArtifacts ListArtifactsForLineage ListArtifactsForOwners ListTasks UpdateTaskClassification`),
	"TaskStartOver":                strings.Fields(`StartOverTaskCommand CreateTask GetTask ListTasks ListEvents AppendEvent AttachTaskBranch CancelTaskCommand WithTaskSideEffectLock Log IsDurable QueuePullRequestClose GetPullRequestClose UpdatePullRequestClose CreateTaskWithDependenciesAndContext ListTaskContextEvents ListTaskContextProposals GetRequirement GetSystemDesign GetRequirementVersion GetSystemDesignVersion CreateRequirement ProposeRequirementVersion ConfirmRequirementVersion CreateSystemDesign ProposeSystemDesignVersion ConfirmSystemDesignVersion DismissSystemDesignVersion CreateSpecVersion ApproveSpecVersion GetLatestSpecVersion`),
	"ManualAssignmentPosition":     strings.Fields(`ProvisionIdentityUser GrantWorkspaceRole ConfigureGitHubAppKeyEncryptionKey CreateTask GetTask CreateJob CreateWorkOrderCommand CreateStageWorkOrderCommand SetTaskAssigneeCommand ListEvents ListLiveWorkOrders ListTaskWorkOrdersStored GetWorkOrder ClaimWorkOrderCommand ReleaseWorkerClaimCommand`),
	"OperatorRecoveryTargets":      strings.Fields(`CreateTask GetTask CreateStageWorkOrderCommand CreateReviewRoundCommand GetWorkOrder ClaimWorkOrderCommand UpdateWorkOrderCommand ReleaseWorkerClaimCommand ApplyWorkOrderClock ListTaskWorkOrdersStored ListReviewRoundSeats ListJobs ListEvents RecoverWorkOrderCommand RetryReviewRoundCommand RecoverInterruptedReviewRoundCommand RedispatchWorkOrderCommand`),
	"EmptyProjections":             strings.Fields(`GetLatestJob GetReferenceDocument GetReferenceDocumentVersion GetSpecVersion GetSystemDesignVersion GetTaskByIntakeKey GetTranscript ListActiveSystemDesignDriftCounts ListActivityMarkers ListActivityMarkersForTasks ListCallerAttentionTaskPage ListCheckpointContextCandidates ListDependentTaskIDs ListGovernanceDesigns ListJobs ListLineageContextRecords ListLineageNodeRecords ListPlanningBundles ListRequirementDeliveryEventsForTasks ListRequirementDeliveryLineageByRequirement ListRequirementEvents ListRequirementEventsForRequirements ListRequirementVersionSummaries ListSystemDesignEvents ListSystemDesignVersionSummaries ListTaskPage ListWorkOrders ListWorkOrdersForTasks RequirementExists`),
	"MonitorPullRequestEvents":     strings.Fields(`CreateTask AppendEvent ListEvents ListMonitorPullRequestEventsForTasks ListRequirementDeliveryEventsForTasks`),
	"CorpusWindow":                 strings.Fields(`ArchiveRequirement ArchiveSystemDesign BootstrapWorkspaceConfig ConfirmDecision ConfirmRequirementVersion ConfirmSystemDesignVersion CreateReferenceDocument CreateRequirement CreateSystemDesign CreateTask DeleteReferenceDocument DismissDecision DismissDecisionSupersessionSweep DismissRequirementVersion DismissSystemDesignVersion GetDecision ListDecisionPage ListDecisions ListPageDesignDriftCounts ListReferenceDocumentPage ListReferenceDocumentVersionPage ListReferenceDocumentVersions ListReferenceDocuments ListRequirementPage ListRequirementPageDrift ListRequirementVersionPage ListRequirementVersions ListRequirements ListSystemDesignPage ListSystemDesignVersionPage ListSystemDesignVersions ListSystemDesigns ListUnresolvedDrift ProposeDecision ProposeRequirementVersion ProposeSystemDesignVersion RecordDrift ResolveDrift SupersedeReferenceDocument`),
	"PlanningHistoryWindows":       strings.Fields(`AppendPlanningMessage ArchiveRequirement ArchiveSystemDesign BootstrapWorkspaceConfig ConfirmDecision ConfirmRequirementVersion ConfirmSystemDesignVersion CreatePlanningBundle CreatePlanningSession CreateRequirement CreateSystemDesign CreateTask DismissDecision DismissSystemDesignVersion ListPendingProposals ListPlanningBundlePage ListPlanningBundles ListPlanningMessagePage ListPlanningMessages ListPlanningSessionPage ListPlanningSessions PendingProposalsProjection PendingProposalsProjectionPage ProposeDecision ProposeRequirementVersion ProposeSystemDesignVersion ProposeTaskContext`),
	"ListPages":                    strings.Fields(`AppendEvent CreateJob CreateTask ListEventPage ListEvents ListJobPage ListJobs ListRecoveryActPage`),
	"EventRecency":                 strings.Fields(`AppendEvent ApplyTaskCommand ClaimWorkOrderCommand ConfirmRequirementVersion ConfirmSystemDesignVersion CountEventsSinceHumanIntervention CreateIntervention CreateJob CreateRequirement CreateStageWorkOrderCommand CreateSystemDesign CreateTask CreateWorkOrderCommand GetDispatchFailure GetTask GetWorkOrder ListActivityMarkersForTasks ListCheckpointContextCandidates ListDocumentEventPage ListEvents ListEventsAfter ListCompactEvents ListInterventions ListLineageNodeStatuses ListReferenceDocumentEvents ListRequirementEvents ListRequirementEventsForRequirements ListSystemDesignEvents ListTaskWorkOrders ListTasksFiltered ReadTaskEventStream ReadTaskEventWindow RecordDispatchFailure RecoverWorkOrderCommand RedispatchWorkOrderCommand ReleaseWorkerClaimCommand RequestChangesCommand ResolveCausalSystemDesignMerge StartOverTaskCommand`),
	"ProjectionReads":              strings.Fields(`CountEventsSinceHumanIntervention CreateStageWorkOrderCommand CreateTask GetLatestJob GetTranscript ListEvents ListEventsAfter ListJobs ListLineageContextRecords ListLineageNodeRecords UpdateJob UpsertTranscript ValidateTaskDependencies WithTaskSideEffectLock`),
	"RepositoryInstall":            strings.Fields(`ListRepositoryInstallTasks CreateTaskWithDependenciesAndContext WorkspaceConfig UpdateWorkspaceConfig RuntimeConfig WithTaskSideEffectLock`),
	"WorkspaceControl":             strings.Fields(`BootstrapWorkspaceConfig GetWorkspace ListWorkspaces Log ReconcileBlueprintClosures ReconcileGitHubLifecycles ReconcileQueuedTasks RuntimeConfig UpdateWorkspaceConfig WorkspaceConfig`),
	"CommandRefusals":              strings.Fields(`ApplyTaskCommand CancelPlanRevisionWorkOrderCommand ChangeTaskPolicyCommand ClaimWorkOrderCommand CreateConflictFixCommand CreateIntervention CreateStageWorkOrderCommand CreateTask GetArtifact GetTask GetWorkOrder ListEvents RemoveTaskDependency RequestChangesCommand`),
	"ApprovalRefresh":              strings.Fields(`AdvanceTaskRefreshHead BindTaskApproval CreateTask GetTask MarkTaskApprovalStale SkipTaskRefresh`),
	"PlanningReads":                strings.Fields(`ApprovePlanningBundle CreateArtifact CreatePlanningBundle CreatePlanningSession CreateReferenceDocument GetArtifactForPlanningSession GetReferenceDocument GetReferenceDocumentVersion ListReferenceDocumentVersions ListTasks RejectPlanningBundle`),
	"Blueprint":                    strings.Fields(`ApplyTaskCommand ApproveSpecVersion ApproveSpecVersionAndMaterialize CountEvents CreateSpecVersion CreateTask GetApprovedSpecVersion GetLatestSpecVersion GetTask ListBlockingTaskIDs ListEvents ListTasks`),
	"Requirements":                 strings.Fields(`AbandonPlanningSession AttachSourcedTaskContext AcknowledgeRequirementStaleness AppendEvent AppendPlanningMessage ApplyTaskCommand ArchiveRequirement ArchiveSystemDesign ClaimWorkOrderCommand ConfirmRequirementServes ConfirmRequirementVersion ConfirmSystemDesignVersion ConfirmTaskContextProposal CreateArtifact CreateJob CreatePlanningSession CreateRequirement CreateSystemDesign CreateTask CreateWorkspace DismissRequirementServes DismissRequirementVersion DismissSystemDesignVersion DismissTaskContextProposal FinalizePlanningSession GetArtifact GetPlanningSession GetRequirement GetRequirementVersion GetSystemDesign GetSystemDesignVersion GetTask LineageNodeExists ListArtifacts ListDocumentEventPage ListEvents ListLineageLinks ListPendingProposals ListPendingProposalsForDocuments ListPlanningMessages ListPlanningSessions ListRequirementEvents ListRequirementServes ListRequirementVersions ListRequirements ListSystemDesignEvents ListSystemDesigns ListTaskContextProposals ListTasks PendingProposalsProjection PinPlanningSessionRepo ProposeRequirementServes ProposeRequirementVersion ProposeSystemDesignVersion ProposeTaskContext RebuildLineage RecordDrift RecordPlanningExplorationTokens RecordSystemDesignConsulted ResolveDrift RestoreRequirement RestoreSystemDesign UpdateTaskContext WithPlanningSessionFinalization WithPlanningSessionRun`),
	"Lineage":                      strings.Fields(`AcceptReviewDecisionCommand AddTaskDependency AppendEvent ConfirmDecision ConfirmRequirementVersion ConfirmSystemDesignVersion CreateArtifact CreateJob CreatePlanningSession CreateReferenceDocument CreateRequirement CreateSpecVersion CreateSystemDesign CreateTask CreateTaskWithDependencies CreateTaskWithDependenciesAndContext DismissDecision FinalizePlanningSession GetDecision GetTask ListArtifactsForLineage ListEvents ListLineageLinks ListLineageNeighborhood ListLineageNodeRecords ListLineageKindLinks ListLineageNodeStatuses ListRequirementDeliveryLineage ListRequirementDeliveryLineageByRequirement ListSystemDesignEvents ListSystemDesignVersions ProposeDecision ProposeRequirementVersion ProposeSystemDesignVersion RebuildLineage RecordReferenceDocumentConsulted RemoveTaskDependency SupersedeReferenceDocument UpdateTaskContext`),
	"PlanRevision":                 strings.Fields(`ApproveSpecVersion ClaimWorkOrderCommand CreateJob CreateSpecVersion CreateTask GetTask GetWorkOrder ListEvents ReleaseWorkerClaimCommand RequestPlanRevisionCommand ApplyWorkOrderClock ListElapsedWorkOrderTaskIDs RecoverWorkOrderCommand`),
	"ReferenceDocuments":           strings.Fields(`AppendEvent CreatePlanningSession CreateReferenceDocument CreateTask DeleteReferenceDocument ListReferenceDocumentEvents ListReferenceDocuments RecordReferenceDocumentConsulted SupersedeReferenceDocument`),
	"PlanningBundles":              strings.Fields(`ApprovePlanningBundle ConfirmRequirementVersion ConfirmSystemDesignVersion CreatePlanningBundle CreatePlanningSession CreateRequirement CreateSystemDesign EnsureTaskEnqueued FinalizePlanningSession GetPlanningBundle GetRequirementVersion ListEvents ListLineageLinks RebuildLineage UpdateTaskContext`),
	"SystemDesignDrift":            strings.Fields(`AppendEvent ArchiveSystemDesign AttachSubmissionGovernance CloseArchivedSystemDesignDrift ConfirmRequirementVersion ConfirmSystemDesignVersion CreateRequirement CreateSystemDesign CreateTask DismissRequirementVersion GetSystemDesign GetSystemDesignVersion LinkTask ListActiveSystemDesignDriftCounts ListEvents ListGovernanceDesigns ListRequirementVersions ListSystemDesignEvents ListTaskContextProposals MonitorStatus Observe ProposeSystemDesignVersion RecordDrift ResolveCausalSystemDesignMerge ResolveDrift RestoreSystemDesign`),
	"TaskOperationsPagination":     strings.Fields(`CreateTask ListTaskOperations ListTasks ListTasksFiltered`),
	"ActivityValidation":           strings.Fields(`ReadActivityValidation ReadActivityInputs AppendEvent BootstrapIdentity BootstrapWorkspaceConfig ClaimWorkOrderCommand ConfirmDecision ConfirmRequirementVersion ConfirmSystemDesignVersion ConfirmTaskContextProposal CreateJob CreateRequirement CreateSystemDesign CreateTask CreateTaskWithDependencies CreateWorkOrderCommand GrantWorkspaceRole ListActivityMarkersForTasks ListWorkOrdersForTasks ProposeDecision ProposeRequirementVersion ProposeTaskContext ProvisionIdentityUser RenewWorkerClaimCommand SetTaskAssigneeCommand UpdateTaskClassification`),
	"TaskMap":                      strings.Fields(`ListTaskMap ReadActivityInputs ListDependencyBlockers ListNextActionEvents ListLatestSpecVersionNumbers ListTaskHeads ListNextActionHistory ListOpenDependents ListTaskContextDesignPins ListDocumentHeads ListTasksForRecovery AppendEvent ApplyTaskCommand ArchiveRequirement BootstrapWorkspaceConfig ConfirmRequirementVersion CreateRequirement CreateSpecVersion CreateTaskWithDependencies GetLatestSpecVersion GetTask ListCompactEvents ListEvents ProposeRequirementVersion ProposeTaskContext UpdateTaskContext`),
	"TaskMapFinishedBound":         strings.Fields(`ListTaskMap ListDependencyBlockers AppendEvent ApplyTaskCommand ArchiveRequirement ConfirmRequirementVersion CreateRequirement CreateTaskWithDependencies GetTask UpdateTaskContext`),
	"TaskUpdatedRange":             strings.Fields(`CreateTask AppendEvent ListEvents ListTasksFiltered ListTasksFilteredWithoutBody ListTaskPage ListTaskOperations`),
	"ContextFreshness":             strings.Fields(`RecordContextObservation RecordInProcessContextObservation ListEvents GetWorkOrder`),
	"OverlappingReports":           strings.Fields(`ReportWorkOrderCommand SubmitImplementationCommand UpdateJob WithTaskSideEffectLock AcceptReviewDecisionCommand ClaimWorkOrderCommand CreateStageWorkOrderCommand CreateTask GetTask GetWorkOrder ListEvents ListJobs RenewWorkerClaimCommand UpdateWorkOrderCommand`),
	"WorkOrders":                   strings.Fields(`AcceptReviewDecisionCommand CreateReviewRoundCommand CreateWorkOrderCommand ListJobPage ListWorkOrdersForTasks GetWorkOrderWithoutSnapshots GetWorkOrderGovernancePin GetTaskRepository ListTaskDesignContextEvents OtherWorkOrderHoldsSession ListLiveWorkOrders ListLiveWorkOrderPage ListWorkOrders SubmitImplementationCommand ChangeTaskPolicyCommand ClaimBaseConflictCheck CreateJob CancelTaskCommand ClaimWorkOrderCommand CreateStageWorkOrderCommand CreateTask GetLatestJob GetTask GetWorkOrder ListEvents ListJobs ListTaskWorkOrders ListTaskWorkOrderAuditPins ListTaskWorkOrdersSnapshot ListTaskWorkOrdersStored PreemptWorkOrderCommand RecoverWorkOrderCommand RedispatchWorkOrderCommand ReleaseWorkerClaimCommand RenewWorkerClaimCommand UpdateJob UpdateWorkOrderCommand ApplyWorkOrderClock AppendEvent CreateSystemDesign ProposeSystemDesignVersion ConfirmSystemDesignVersion GetSystemDesign GetSystemDesignVersion UpdateTaskContext ListTaskContextEvents ListTaskContextProposals ListGovernanceDesigns ListDecisions CreateRiskOrderCommand ListElapsedWorkOrderTaskIDs WorkspaceConfig UpdateWorkspaceConfig AddTaskDependency RemoveTaskDependency ListBlockingTaskIDs ApplyTaskCommand BootstrapIdentity VerifyPersonalAccessToken GetCallerIdentity ProvisionIdentityUser GrantWorkspaceRole RevokeWorkspaceRole BootstrapWorkspaceConfig RequestPlanRevisionCommand CreateSpecVersion ApproveSpecVersion CreateConflictFixCommand CompleteRiskOrderCommand`),
	"CheckStatusDeadline":          strings.Fields(`AppendEvent ClearCheckStatusDeadline CreateTask EnqueueCheckStatusRetry GetTask ListCheckStatusEvents ListTasksFiltered Log RecordCheckStatusDeadline`),
	"GateRefresh":                  strings.Fields(`AcceptReviewDecisionCommand AdvanceTaskRefreshHead ApplyTaskCommand CreateReviewRoundCommand CreateTask GetTask ListEvents ListTaskApprovals ListTaskWorkOrders ListTasksFiltered SkipTaskRefresh`),
	"GateProofAtomic":              strings.Fields(`CreateTask ApplyTaskCommand GetTask MergeTaskAtGateCommand ListInterventions ListEvents ListTaskApprovals`),
	"ReviewSummary":                strings.Fields(`RecordReviewSummaryCommand AcceptReviewDecisionCommand ClaimWorkOrderCommand CreateReviewRoundCommand CreateTask GetTask ListEvents ListInterventions ListJobs ListTaskWorkOrdersStored`),
	"ReviewFailFast":               strings.Fields(`AcceptReviewDecisionCommand AddReviewSeatsCommand ClaimWorkOrderCommand CreateReviewRoundCommand CreateTask GetTask GetWorkOrder ListEvents ListReviewRoundSeats ListTaskWorkOrders RecordReviewSummaryCommand RenewWorkerClaimCommand ApplyVerification CreateStageWorkOrderCommand RetryReviewRoundCommand UpdateWorkOrderCommand ApplyWorkOrderClock ListElapsedWorkOrderTaskIDs`),
	"FindingLedger":                strings.Fields(`ListTaskFindings RecordFindingDispositionsCommand AdjudicateFindingsCommand AcceptReviewDecisionCommand CreateReviewRoundCommand CreateTask GetTask ListEvents ClaimWorkOrderCommand CreateJob ApplyTaskCommand`),
	"AdvisoryPolish":               strings.Fields(`CompleteAdvisoryPolishSubmissionCommand ClearAdvisoryPolishExemptionCommand AcceptReviewDecisionCommand CreateTask GetTask ListEvents ClaimWorkOrderCommand CreateJob CreateWorkOrderCommand`),
	"SeatApprovalCoverage":         strings.Fields(`ListSeatApprovalCoverage ListReviewRoundSeats CreateReviewRoundCommand AcceptReviewDecisionCommand SubmitImplementationCommand CreateTask GetTask ClaimWorkOrderCommand CreateJob ApplyTaskCommand`),
	"RequirementInsight":           strings.Fields(`ReadRequirementInsightInputs GetRequirementInsightHeadline RecordRequirementInsightHeadline ApplyTaskCommand ArchiveRequirement BootstrapWorkspaceConfig ConfirmRequirementVersion ConfirmSystemDesignVersion CreateRequirement CreateSystemDesign CreateTaskWithDependencies GetRequirement GetTask ListEvents ListLineageLinks ListRequirementEvents ListRequirementVersions ListTasks ListWorkOrders ProposeRequirementVersion ProposeTaskContext UpdateTaskContext GetRequirementVersion`),
	"ClaimFailureStall":            strings.Fields(`ClaimWorkOrderCommand CreateStageWorkOrderCommand CreateTask GetWorkOrder ListTaskWorkOrdersStored ListWorkOrderClaimFailures RecordWorkOrderClaimFailure`),
	"Decisions":                    strings.Fields(`ArchiveSystemDesign BootstrapWorkspaceConfig ConfirmDecision ConfirmRequirementVersion ConfirmSystemDesignVersion CreateReferenceDocument CreateRequirement CreateSystemDesign DismissDecision DismissDecisionSupersessionSweep GetDecision ListDecisionCitations ListDecisions ProposeDecision ProposeRequirementVersion ProposeSystemDesignVersion SupersedeReferenceDocument`),
	"Monitor":                      strings.Fields(`AdvanceMonitorTip AppendEvent AuditMonitor AuditTask BootstrapWorkspaceConfig CancelTaskCommand CreateTask FindOpenMonitorTask LinkRecoveryTask LinkTask ListEvents ListLatestPullRequestEventsForTasks ListUnresolvedDrift MonitorMergeCommitState MonitorOriginsForTasks MonitorStatus MonitorStatusPage MonitorTip Observe RecordDrift RecordMonitorFailure RecordMonitorSuccess ResolveDrift WithMonitorSignalClassLock`),
	"Membership":                   strings.Fields(`AuthorizeDeployment AuthorizeInstanceAdministration AuthorizeWorkspace AuthorizeWorkspaceUsers AuthorizeWorkspaceCapabilities BootstrapIdentity BootstrapWorkspaceConfig GrantWorkspaceRole ListWorkspaceInvitations ListWorkspaceMembers ListWorkspacesForUser ProvisionIdentityUser RecordInvitationDelivery RevokeWorkspaceInvitation RevokeWorkspaceRole VerifyPersonalAccessToken`),
	"InvitationSessions":           strings.Fields(`BootstrapIdentity BootstrapWorkspaceConfig GetCallerIdentity GrantWorkspaceRole IssueInvitationSignInLink IssueSignInLink ListWorkspaceInvitations ProvisionIdentityUser RedeemSignInLink RevokeDashboardSession RevokeWorkspaceInvitation SetOwnDisplayName SetOwnPassword SignInWithPassword VerifyDashboardSession VerifyPersonalAccessToken`),
	"GitHubApps":                   strings.Fields(`ConfigureGitHubAppKeyEncryptionKey ListGitHubAppKeysForRedaction StoreWorkspaceGitHubApp RecordWorkspaceGitHubAppInstallation GetWorkspaceGitHubAppStatus GetWorkspaceGitHubAppForUse DeleteWorkspaceGitHubApp SetWorkspaceGitHubWebhookSecret GetWorkspaceGitHubWebhookSecretForUse RecordGitHubWebhookDelivery ForgetGitHubWebhookDelivery GitHubWebhookStatus IsDurable ListEvents`),
	"Tokens":                       strings.Fields(`AgentActorOwners BootstrapIdentity IssueOwnPersonalAccessToken ListOwnPersonalAccessTokens RevokeOwnPersonalAccessToken VerifyCredential VerifyPersonalAccessToken`),
	"Environments":                 strings.Fields(`BootstrapWorkspaceConfig CheckEnvironmentKey CreateEnvironment IgnoreEnvironmentSuggestion IssueEnvironmentKey ListEnvironmentRecords ListEnvironmentSuggestions ListEnvironments RecordEnvironmentReport RecordFeedbackSignal RevokeEnvironmentKey UpdateEnvironment VerifyCredential VerifyPersonalAccessToken`),
	"Feedback":                     strings.Fields(`BootstrapWorkspaceConfig CheckEnvironmentKey CheckFeedbackRepositories CreateEnvironment CreateTask IssueEnvironmentKey ListEnvironmentRecords ListEnvironmentSuggestions ListEvents ListFeedbackDeploys ListFeedbackRunningVersions ListFeedbackSignals ListTasks ListWorkOrders RecordFeedbackGitHubDeploy RecordFeedbackSignal RevokeEnvironmentKey UpdateEnvironment UpdateWorkspaceConfig WorkspaceConfig`),
	"FeedbackReportActs":           strings.Fields(`AppendEvent BootstrapWorkspaceConfig Changes ClaimFeedbackReportLinking ClearTaskCrate CountCrateOpenFeedbackReports CreateCrate CreateEnvironment CreateTask FinishFeedbackReportLinking GetFeedbackReport GetTask IssueEnvironmentKey ListEnvironmentFeedbackReports ListEvents ListFeedbackReportLinks ListFeedbackReports ListInboxFeedbackReports ListTasks ReadFeedbackReport ReadFeedbackReports ReadFixTaskFeedbackReports RecordFeedbackReportAct RecordFeedbackReports RecordFeedbackSignal SetTaskCrate UpdateCrate UpdateEnvironment`),
	"FeedbackReportLinking":        strings.Fields(`AppendEvent BootstrapWorkspaceConfig Changes ClaimFeedbackReportLinking CreateEnvironment CreateTask FindFeedbackServiceSignal FinishFeedbackReportLinking IssueEnvironmentKey ListEnvironmentFeedbackReports ListFeedbackDeploys ListFeedbackMergedTasks ListFeedbackReportLinks ListFeedbackReportNotes ListPendingFeedbackReports ReadFeedbackReportLineRead RecordFeedbackGitHubDeploy RecordFeedbackReportLineRead RecordFeedbackReports RecordFeedbackSignal SaveFeedbackLineProgress SaveFeedbackTimingResult`),
	"FeedbackStatus":               strings.Fields(`AdmitFeedbackComparisons AdmitFeedbackFill FillFeedbackGitHubRepository RecordFeedbackFillRetry AppendEvent BootstrapWorkspaceConfig ClaimFeedbackResolution CreateCrate CreateEnvironment CreateTask GetTask IssueEnvironmentKey ListEvents ListFeedbackBranchHeads ListFeedbackComparisons ListFeedbackMergedTasks ListWorkOrders ReadFeedbackInputs RecordFeedbackBranchHead RecordFeedbackComparisons RecordFeedbackResolution RecordFeedbackSignal`),
	"FeedbackReportFixCheck":       strings.Fields(`AppendEvent BootstrapWorkspaceConfig Changes ClaimFeedbackFixCheck ClaimFeedbackReportLinking CreateEnvironment CreateTask IssueEnvironmentKey ListDueFeedbackFixChecks ListEnvironmentFeedbackReports ReadActivityValidation RecordFeedbackReportAct RecordFeedbackReports RecordFeedbackSignal SaveFeedbackFixCheck SaveFeedbackLineProgress`),
	"FeedbackReportReplyMessages":  strings.Fields(`BootstrapWorkspaceConfig ClaimFeedbackFixCheck CountCrateOpenFeedbackReports CreateCrate CreateEnvironment CreateTask GetFeedbackReport IssueEnvironmentKey ListEnvironmentFeedbackReports ListFeedbackReports ListInboxFeedbackReports ReadActivityValidation ReadFeedbackReport ReadFeedbackReports ReadFixTaskFeedbackReports RecordFeedbackReportAct RecordFeedbackReports RecordReplyMessage UpdateCrate`),
	"FeedbackReports":              strings.Fields(`BootstrapWorkspaceConfig Changes CheckFeedbackReportRepositories CreateEnvironment CreateTask IssueEnvironmentKey ListEnvironmentFeedbackReports ListEnvironmentRecords ListEnvironmentSuggestions ListEvents ListFeedbackDeploys ListFeedbackRunningVersions ListFeedbackSignals ListTasks ListWorkOrders RecordFeedbackReports RecordFeedbackSignal RevokeEnvironmentKey UpdateEnvironment`),
	"OAuth":                        strings.Fields(`BootstrapIdentity DeleteExpiredOAuthClients ExchangeOAuthAuthorizationCode GetOAuthClient IssueOAuthAuthorizationCode IssueOwnPersonalAccessToken ListOwnOAuthGrants ProvisionIdentityUser RefreshOAuthTokens RegisterOAuthClient RevokeOAuthToken RevokeOwnOAuthGrant VerifyCredential VerifyOAuthAccessToken VerifyPersonalAccessToken`),
	"Notifications":                strings.Fields(`BootstrapIdentity BootstrapWorkspaceConfig GetCallerIdentity GetNotificationPreferences GrantWorkspaceRole InsertNotificationDigestEntry ListDueNotificationDigestEntries ListNotificationRecipients MarkNotificationDigestEntriesDelivered ProvisionIdentityUser PutNotificationPreferences RevokeWorkspaceRole VerifyPersonalAccessToken GetTaskSubscription ListTaskSubscriptions SetTaskSubscription EnsureTaskSubscription CreateTask GetTask`),
	"QueueReentry":                 strings.Fields(`AddTaskDependency ApplyTaskCommand ApplyWorkOrderClock BootstrapWorkspaceConfig ChangeTaskPolicyCommand ClaimWorkOrderCommand ConfirmSystemDesignVersion CreateStageWorkOrderCommand CreateSystemDesign CreateTask GetWorkOrder ListEvents ListLiveWorkOrderPage ListLiveWorkOrders ListTaskWorkOrdersStored ListWorkOrders ListWorkOrdersForTasks PreemptWorkOrderCommand ProposeSystemDesignVersion RedispatchWorkOrderCommand ReleaseWorkerClaimCommand WithTaskSideEffectLock`),
	"MutationOutcomes":             strings.Fields(`AttachTaskBranch UpdateTaskContext ListTaskContextEvents ProposeTaskContext ConfirmTaskContextProposal DismissTaskContextProposal CreateRequirement ConfirmRequirementVersion CreatePlanningSession CreatePlanningBundle ApprovePlanningBundle AddTaskDependency RemoveTaskDependency CreateTask GetTask`),
	"StartOverSubscriptions":       strings.Fields(`StartOverTaskCommand BootstrapIdentity CreateTask GetTask ListTasks ListEvents GetTaskSubscription SetTaskSubscription ListTaskSubscriptions`),
	"StagePreferences":             strings.Fields(`BootstrapIdentity CreateWorkspace GetCallerIdentity GetStagePreferences GrantWorkspaceRole ProvisionIdentityUser UpdateStagePreferences VerifyPersonalAccessToken`),
	"AutomaticPublicationRecovery": strings.Fields(`AutomaticPublicationRetryCommand CreateJob CreateTask GetGitHubLifecycle GetReviewPublication ListAutomaticPublicationRetries ListEvents QueueGitHubLifecycle QueueReviewPublication ReconcileReviewPublications UpdateGitHubLifecycle UpdateReviewPublication`),
	"ActivityMarkerReviewRounds":   strings.Fields(`AcceptReviewDecisionCommand ApplyWorkOrderClock ClaimWorkOrderCommand CreateJob CreateReviewRoundCommand CreateTask GetTask GetWorkOrder ListActivityMarkers ListActivityMarkersForTasks ListDependencyBlockers ListElapsedWorkOrderTaskIDs ListEvents ListTaskWorkOrders ListWorkOrdersForTasks ReadActivityInputs RecoverInterruptedReviewRoundCommand RetryReviewRoundCommand UpdateWorkOrderCommand UpdateWorkspaceConfig WorkspaceConfig`),
	"TaskDetailReads":              strings.Fields(`ArchiveRequirement ArchiveSystemDesign ConfirmDecision ConfirmRequirementVersion ConfirmSystemDesignVersion CreateJob CreateRequirement CreateSystemDesign CreateTask CreateWorkOrderCommand CreateWorkspace DismissDecision GetRequirement GetSystemDesign GetTask GetTaskByIntakeKey GetWorkOrder ListCitedDecisions ListDocumentMetadata ReleaseWorkerClaimCommand ClaimWorkOrderCommand`),
	"RequirementDetailReads":       strings.Fields(`ListRequirementDetailTasks ListRequirementFollowUps ListLatestPlanSummaries ApproveSpecVersion CreateSpecVersion CreateTask CreateWorkspace GetLatestSpecVersion GetTask ListRequirementVersionSummaries ListSystemDesignVersionSummaries CreateRequirement ProposeRequirementVersion ConfirmRequirementVersion GetRequirement ListRequirementVersions CreateSystemDesign ProposeSystemDesignVersion ConfirmSystemDesignVersion GetSystemDesign ListSystemDesignVersions`),
	"ReconcileReads":               strings.Fields(`AppendEvent ApplyTaskCommand ApplyVerification ApproveSpecVersion CreateSpecVersion CreateTask GetLatestSpecVersion GetTask GetWorkOrder ListAutomaticReviewEvents ListEvents ListGitHubLifecycleReconcileTaskIDs ListTasks QueueGitHubLifecycle ReadVerification ReconcileVerificationClaims RuntimeConfig StartOverTaskCommand UpdateWorkOrderCommand UpdateWorkspaceConfig WorkspaceConfig CreateCrate GetCrate`),
	"CompanionClaimEligibility":    strings.Fields(`AcceptReviewDecisionCommand AppendEvent ClaimWorkOrderCommand CreateWorkspace ListCallerAttentionTaskPage ListTaskMap ListTaskPage ListTasksFiltered ListWorkOrders CompleteRiskOrderCommand ConfigureGitHubAppKeyEncryptionKey CreateArtifact CreateCompanionConnection CreateJob CreateReviewRoundCommand CreateRiskOrderCommand CreateStageWorkOrderCommand CreateTask CreateWorkOrderCommand GetTask GetTranscript GetWorkOrder GrantWorkspaceRole ListArtifactsForLineage ListEvents ListJobs ProvisionIdentityUser RecoverWorkOrderCommand ReleaseWorkerClaimCommand RenewWorkerClaimCommand ReplaceCompanionRoster RequestPlanRevisionCommand RevokeCompanionConnection RevokeWorkspaceRole SetTaskAssigneeCommand SubmitImplementationCommand UpdateCompanionConnection UpdateJob UpdateWorkOrderCommand UpsertTranscript WithTaskSideEffectLock`),
	"CompanionAssignmentCascade":   strings.Fields(`AppendCompanionEvent ClaimWorkOrderCommand ConfigureGitHubAppKeyEncryptionKey CreateCompanionConnection CreateStageWorkOrderCommand CreateTask CreateWorkspace GetCompanionConnection GetTask GetWorkOrder GrantWorkspaceRole ListEvents ListWorkOrders ProvisionIdentityUser RecordCompanionWebhookDelivery RenewWorkerClaimCommand ReplaceCompanionRoster RevokeCompanionConnection RevokeWorkspaceRole RotateCompanionToken RotateCompanionWebhookSecret SetTaskAssigneeCommand UpdateCompanionConnection VerifyCompanionToken`),
	"Companions":                   strings.Fields(`AppendCompanionEvent ClaimWorkOrderCommand ConfigureGitHubAppKeyEncryptionKey CreateCompanionConnection CreateStageWorkOrderCommand CreateTask CreateWorkspace GetCompanionAgent GetCompanionConnection GetCompanionWebhookSecretForUse GetWorkOrder GrantWorkspaceRole ListCompanionAgents ListCompanionConnections ListCompanionEvents ListCompanionWebhookTargets ListTaskWorkOrders ListWorkOrders ListWorkOrdersForTasks ProvisionIdentityUser RecordCompanionWebhookDelivery RecoverWorkOrderCommand ReleaseWorkerClaimCommand RenewWorkerClaimCommand ReplaceCompanionRoster RevokeCompanionConnection RotateCompanionToken RotateCompanionWebhookSecret UpdateCompanionConnection VerifyCompanionToken`),
	"Forum":                        strings.Fields(`AddForumThreadLink AdvanceForumReadCursor ArchiveForumSubforum BootstrapWorkspaceConfig ClaimWorkOrderCommand ConfigureGitHubAppKeyEncryptionKey CountForumClaimPosts CreateCompanionConnection CreateForumComment CreateForumSubforum CreateForumThread CreateStageWorkOrderCommand CreateTask CreateWorkspace GetForumGraduatedLink GetForumSubforum GetForumThread GetForumThreadLink GetTask GetWorkOrder GrantWorkspaceRole ListEvents ListForumComments ListForumMembers ListForumSubforums ListForumThreadLinks ListForumThreads ListTaskContextProposals ProvisionIdentityUser RecordForumGraduation ReleaseWorkerClaimCommand RemoveForumThreadLink ReplaceCompanionRoster RevokeCompanionConnection UpdateCompanionConnection UpdateForumSubforum UpdateForumThread`),
	"ForumSubscriptions":           strings.Fields(`BootstrapWorkspaceConfig ConfigureGitHubAppKeyEncryptionKey CreateForumThread CreateWorkspace EnsureForumThreadSubscription GetForumThreadSubscription GrantWorkspaceRole ListForumThreadSubscriptions ProvisionIdentityUser SetForumThreadSubscription`),
	"ReplyLinks":                   strings.Fields(`ActiveReplyLink BootstrapWorkspaceConfig Changes CreateCrate CreateReplyLink ReplyLinkByDigest RevokeReplyLink UpdateCrate`),
}

// runPlanningHistoryWindows pins the paged reads of planning sessions, their
// messages, planning bundles, and pending document proposals. Each page keeps
// the unpaged read's rows and order, counts the whole list, and stays in its
// workspace (DEC-197 rule 5; component-persistence; component-http-api). Both
// workspaces hold the same IDs, so a read that drops its workspace filter
// serves or counts the other workspace's rows.
func runPlanningHistoryWindows(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	awayWorkspace := x.Workspace + "-planning-" + core.NewTaskID()[:6]
	away := store.WithWorkspace(ctx, awayWorkspace)
	_, err := st.BootstrapWorkspaceConfig(away, &config.Config{Workspace: awayWorkspace, Repos: x.Config.Repos})
	requireOK(t, err)
	past := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	future := time.Date(2126, 12, 1, 9, 0, 0, 0, time.UTC)

	session := func(ctx context.Context, id string) {
		t.Helper()
		_, err := st.CreatePlanningSession(ctx, core.PlanningSession{ID: id, Title: "Window " + id, Goal: core.PlanningGoalBundle, Model: "model-" + id, PrimaryRepo: "conveyor", PinnedRevisions: map[string]string{"conveyor": id}})
		requireOK(t, err)
	}
	message := func(ctx context.Context, sessionID string, seq int) {
		t.Helper()
		text := fmt.Sprintf("%s says %d", sessionID, seq)
		stored, err := st.AppendPlanningMessage(ctx, core.PlanningMessage{SessionID: sessionID, Role: core.PlanningMessageUser, Content: text, Parts: json.RawMessage(`[{"type": "text", "text": "` + text + `"}]`)})
		requireOK(t, err)
		if stored.Seq != seq {
			t.Fatalf("message of %s got seq %d, want %d", sessionID, stored.Seq, seq)
		}
	}
	revision := func(id string, at time.Time) core.RequirementVersion {
		return core.RequirementVersion{RequirementID: id, Content: "# Window " + id, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Page the list."}}, Origin: core.RequirementOriginOperator, CreatedAt: at}
	}
	requirement := func(ctx context.Context, id string, at time.Time) {
		t.Helper()
		_, _, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Slug: id, Title: "Window " + id}, revision(id, at))
		requireOK(t, err)
	}
	reviseRequirement := func(ctx context.Context, id string, at time.Time) {
		t.Helper()
		_, err := st.ProposeRequirementVersion(ctx, revision(id, at))
		requireOK(t, err)
	}
	confirmRequirement := func(ctx context.Context, id string, version int) {
		t.Helper()
		_, _, err := st.ConfirmRequirementVersion(ctx, id, version)
		requireOK(t, err)
	}
	designText := func(id string) core.SystemDesignVersion {
		return core.SystemDesignVersion{DocumentID: id, Content: "# Window " + id + "\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator}
	}
	design := func(ctx context.Context, id string) {
		t.Helper()
		_, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: id, Slug: id, Title: "Window " + id, Category: "Architecture"}, designText(id))
		requireOK(t, err)
	}
	reviseDesign := func(ctx context.Context, id string) {
		t.Helper()
		_, err := st.ProposeSystemDesignVersion(ctx, designText(id))
		requireOK(t, err)
	}
	confirmDesign := func(ctx context.Context, id string) {
		t.Helper()
		_, _, err := st.ConfirmSystemDesignVersion(ctx, id, 1)
		requireOK(t, err)
	}
	decision := func(ctx context.Context, id string) {
		t.Helper()
		_, err := st.ProposeDecision(ctx, core.Decision{ID: id, Statement: "Window " + id + ".", Context: "Window fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator})
		requireOK(t, err)
	}
	bundle := func(ctx context.Context, id string, at time.Time) {
		t.Helper()
		_, err := st.CreatePlanningBundle(ctx, core.PlanningBundle{ID: id, SessionID: "session-window-a", Title: "Window " + id, CreatedAt: at,
			Documents: []core.PlanningBundleDocument{{Kind: core.PlanningBundleRequirement, ID: "req-window-a", Version: 1}},
			Tasks:     []core.PlanningBundleTask{{MemberID: "one", Title: "Window task", Body: "Fixture.", Repo: "conveyor"}}})
		requireOK(t, err)
	}

	// The backend sets a proposal's time, except a requirement version's. The
	// three revisions of the past time tie, so ID and then version order them.
	requirement(ctx, "req-window-b", past)
	requirement(ctx, "req-window-a", past)
	reviseRequirement(ctx, "req-window-a", past)
	requirement(ctx, "req-window-late", future)
	design(ctx, "design-window-b")
	decision(ctx, "DEC-2")
	design(ctx, "design-window-a")
	decision(ctx, "DEC-1")
	// None of the next proposals is pending.
	requirement(ctx, "req-window-confirmed", past)
	confirmRequirement(ctx, "req-window-confirmed", 1)
	requirement(ctx, "req-window-retired", past)
	reviseRequirement(ctx, "req-window-retired", past)
	confirmRequirement(ctx, "req-window-retired", 2)
	requirement(ctx, "req-window-archived", past)
	confirmRequirement(ctx, "req-window-archived", 1)
	reviseRequirement(ctx, "req-window-archived", past)
	requireOK(t, st.ArchiveRequirement(ctx, "req-window-archived", "operator", nil))
	design(ctx, "design-window-archived")
	confirmDesign(ctx, "design-window-archived")
	reviseDesign(ctx, "design-window-archived")
	requireOK(t, st.ArchiveSystemDesign(ctx, "design-window-archived", "operator", nil))
	design(ctx, "design-window-dismissed")
	confirmDesign(ctx, "design-window-dismissed")
	reviseDesign(ctx, "design-window-dismissed")
	_, _, err = st.DismissSystemDesignVersion(ctx, "design-window-dismissed", 2)
	requireOK(t, err)
	decision(ctx, "DEC-3")
	_, err = st.ConfirmDecision(ctx, "DEC-3")
	requireOK(t, err)
	decision(ctx, "DEC-4")
	_, err = st.DismissDecision(ctx, "DEC-4")
	requireOK(t, err)
	// The proposed context of an open task is in the queue and in no page.
	task := core.Task{ID: "planning-window-" + core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", Branch: "planning-window-" + core.NewTaskID(), State: core.TaskRunning, CreatedAt: past}
	requireOK(t, st.CreateTask(ctx, task))
	_, suppressed, err := st.ProposeTaskContext(ctx, core.TaskContextProposalInput{TaskID: task.ID, TargetKind: core.TaskContextProposalRequirement, TargetID: "req-window-confirmed", Source: core.TaskContextProposalTriage, Justification: "Window context."})
	requireOK(t, err)
	if suppressed {
		t.Fatal("the context proposal was suppressed")
	}
	requirement(away, "req-window-a", past)
	design(away, "design-window-a")
	decision(away, "DEC-1")

	// A session's latest message moves it to the front.
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		session(ctx, "session-window-"+id)
	}
	for seq := 1; seq <= 2; seq++ {
		message(ctx, "session-window-d", seq)
	}
	for seq := 1; seq <= 5; seq++ {
		message(ctx, "session-window-b", seq)
	}
	session(away, "session-window-b")
	session(away, "session-window-a")
	session(away, "session-window-away")
	for seq := 1; seq <= 3; seq++ {
		message(away, "session-window-b", seq)
	}

	// Two bundles of one time meet at a page boundary, and only the ID orders
	// them.
	bundle(ctx, "bundle-window-old", past.Add(-time.Hour))
	bundle(ctx, "bundle-window-c", past)
	bundle(ctx, "bundle-window-b", past)
	bundle(ctx, "bundle-window-a", past)
	bundle(ctx, "bundle-window-new", past.Add(time.Hour))
	bundle(away, "bundle-window-a", past)
	bundle(away, "bundle-window-c", past.Add(time.Hour))

	corpusWindowRead[core.PlanningSession]{name: "sessions", limit: 2, page: st.ListPlanningSessionPage, whole: st.ListPlanningSessions,
		key:  func(row core.PlanningSession) string { return row.ID },
		want: []string{"session-window-b", "session-window-d", "session-window-e", "session-window-c", "session-window-a"},
		away: []string{"session-window-b", "session-window-away", "session-window-a"},
	}.run(t, ctx, away)
	t.Run("sessions are copies", func(t *testing.T) {
		first := store.PageQuery{Limit: 1}
		rows, _, err := st.ListPlanningSessionPage(ctx, first)
		requireOK(t, err)
		rows[0].PinnedRevisions["conveyor"] = "changed"
		if rows, _, err = st.ListPlanningSessionPage(ctx, first); err != nil || rows[0].PinnedRevisions["conveyor"] != "session-window-b" {
			t.Fatalf("a caller changed the stored session: %+v, err %v", rows, err)
		}
	})
	messageKeys := func(sessionID string, count int) []string {
		keys := make([]string, count)
		for i := range keys {
			keys[i] = fmt.Sprintf("%s %d", sessionID, i+1)
		}
		return keys
	}
	corpusWindowRead[core.PlanningMessage]{name: "messages", limit: 2, want: messageKeys("session-window-b", 5), away: messageKeys("session-window-b", 3),
		page: func(ctx context.Context, page store.PageQuery) ([]core.PlanningMessage, int, error) {
			return st.ListPlanningMessagePage(ctx, "session-window-b", page)
		},
		whole: func(ctx context.Context) ([]core.PlanningMessage, error) {
			return st.ListPlanningMessages(ctx, "session-window-b")
		},
		key: func(row core.PlanningMessage) string { return fmt.Sprintf("%s %d", row.SessionID, row.Seq) },
	}.run(t, ctx, away)
	t.Run("messages of another session", func(t *testing.T) {
		page := store.PageQuery{Limit: 200}
		rows, total, err := st.ListPlanningMessagePage(ctx, "session-window-d", page)
		requireOK(t, err)
		if len(rows) != 2 || total != 2 || rows[1].Content != "session-window-d says 2" {
			t.Fatalf("second session = %+v of %d", rows, total)
		}
		// The second workspace has no session of this ID, and no workspace
		// has the last one.
		for _, read := range []struct {
			ctx context.Context
			id  string
		}{{away, "session-window-d"}, {ctx, "session-window-absent"}} {
			if rows, total, err = st.ListPlanningMessagePage(read.ctx, read.id, page); err != nil || rows == nil || len(rows) != 0 || total != 0 {
				t.Fatalf("messages of %s = %+v of %d, err %v, want an empty list", read.id, rows, total, err)
			}
		}
	})
	corpusWindowRead[core.PlanningBundle]{name: "bundles", limit: 2, page: st.ListPlanningBundlePage, whole: st.ListPlanningBundles,
		key:  func(row core.PlanningBundle) string { return row.ID },
		want: []string{"bundle-window-new", "bundle-window-a", "bundle-window-b", "bundle-window-c", "bundle-window-old"},
		away: []string{"bundle-window-c", "bundle-window-a"},
	}.run(t, ctx, away)

	isContext := func(row core.PendingProposal) bool { return row.Tier == "task_context" }
	corpusWindowRead[core.PendingProposal]{name: "pending", limit: 3, page: st.PendingProposalsProjectionPage,
		whole: func(ctx context.Context) ([]core.PendingProposal, error) {
			rows, err := st.ListPendingProposals(ctx)
			return slices.DeleteFunc(rows, isContext), err
		},
		key: func(row core.PendingProposal) string {
			return fmt.Sprintf("%s %s v%d", row.Tier, row.ID, row.Version)
		},
		want: []string{"requirement req-window-a v1", "requirement req-window-a v2", "requirement req-window-b v1",
			"system_design design-window-b v1", "decision DEC-2 v0", "system_design design-window-a v1", "decision DEC-1 v0",
			"requirement req-window-late v1"},
		away: []string{"requirement req-window-a v1", "system_design design-window-a v1", "decision DEC-1 v0"},
	}.run(t, ctx, away)
	t.Run("unpaged queue keeps task context", func(t *testing.T) {
		queue, err := st.PendingProposalsProjection(ctx)
		requireOK(t, err)
		at := slices.IndexFunc(queue.Items, isContext)
		if len(queue.Items) != 9 || at < 0 || queue.Items[at].ID != "req-window-confirmed" || queue.Items[at].OriginID != task.ID {
			t.Fatalf("unpaged queue = %+v, want the 8 document proposals and the task's context", queue.Items)
		}
	})
}
