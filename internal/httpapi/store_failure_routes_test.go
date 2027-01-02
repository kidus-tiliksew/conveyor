package httpapi

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"gopkg.in/yaml.v3"

	"github.com/kidus-tiliksew/conveyor/internal/companions"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/gitx"
	"github.com/kidus-tiliksew/conveyor/internal/mailer"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/planning"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// The answers that the failure matrices compare byte for byte.
const (
	genericFailure    = "internal server error\n"
	credentialFailure = "credential verification failed\n"
	workspaceHidden   = "the hidden workspace answer"
)

// failureMarker is a word of failingStoreDriverText that no answer may hold.
const failureMarker = "does not exist"

// storeFaults is a store that records the calls a request makes, in order, and
// fails the chosen one. The configuration read, GitHub, the mail sender and a
// probed handler write to the same trace, so a trace shows everything that ran
// after a step.
type storeFaults struct {
	store.Backend
	mu    sync.Mutex
	trace []string
	// step, nth and err choose the call that fails. Every call of alsoStep
	// fails too, for an act whose failure starts a second one.
	step, alsoStep string
	nth            int
	err            error
	// refresh makes a session check answer as one that moved the expiry.
	refresh bool
	members []core.Task
}

func (f *storeFaults) enter(step string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.trace = append(f.trace, step)
	if f.err == nil {
		return nil
	}
	if step == f.alsoStep {
		return f.err
	}
	if step != f.step {
		return nil
	}
	seen := 0
	for _, earlier := range f.trace {
		if earlier == step {
			seen++
		}
	}
	if seen == max(f.nth, 1) {
		return f.err
	}
	return nil
}

// take returns the trace so far and starts a new one.
func (f *storeFaults) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	trace := f.trace
	f.trace = nil
	return trace
}

func faulted[T any](f *storeFaults, step string, call func() (T, error)) (T, error) {
	if err := f.enter(step); err != nil {
		var zero T
		return zero, err
	}
	return call()
}

func (f *storeFaults) AuthorizeDeployment(ctx context.Context, a string, b core.Capability) (bool, error) {
	return faulted(f, "AuthorizeDeployment "+string(b), func() (bool, error) { return f.Backend.AuthorizeDeployment(ctx, a, b) })
}

func (f *storeFaults) AuthorizeInstanceAdministration(ctx context.Context, a string) (bool, error) {
	return faulted(f, "AuthorizeInstanceAdministration", func() (bool, error) { return f.Backend.AuthorizeInstanceAdministration(ctx, a) })
}

func (f *storeFaults) AuthorizeWorkspace(ctx context.Context, a string, b string, c core.Capability) (bool, error) {
	return faulted(f, "AuthorizeWorkspace "+string(c), func() (bool, error) { return f.Backend.AuthorizeWorkspace(ctx, a, b, c) })
}

func (f *storeFaults) CheckEnvironmentKey(ctx context.Context, a string) (store.VerifiedEnvironmentKey, error) {
	return faulted(f, "CheckEnvironmentKey", func() (store.VerifiedEnvironmentKey, error) { return f.Backend.CheckEnvironmentKey(ctx, a) })
}

func (f *storeFaults) CheckFeedbackReportRepositories(ctx context.Context, a store.FeedbackReportBatch) error {
	if err := f.enter("CheckFeedbackReportRepositories"); err != nil {
		return err
	}
	return f.Backend.CheckFeedbackReportRepositories(ctx, a)
}

func (f *storeFaults) ClearTaskCrate(ctx context.Context, a string) (core.Task, error) {
	return faulted(f, "ClearTaskCrate", func() (core.Task, error) { return f.Backend.ClearTaskCrate(ctx, a) })
}

func (f *storeFaults) CrateNames(ctx context.Context, a []string) (map[string]string, error) {
	return faulted(f, "CrateNames", func() (map[string]string, error) { return f.Backend.CrateNames(ctx, a) })
}

func (f *storeFaults) CreateCrate(ctx context.Context, a store.CrateInput) (store.Crate, error) {
	return faulted(f, "CreateCrate", func() (store.Crate, error) { return f.Backend.CreateCrate(ctx, a) })
}

func (f *storeFaults) CreateEnvironment(ctx context.Context, a store.EnvironmentInput) (store.EnvironmentRecord, error) {
	return faulted(f, "CreateEnvironment", func() (store.EnvironmentRecord, error) { return f.Backend.CreateEnvironment(ctx, a) })
}

func (f *storeFaults) CreateReplyLink(ctx context.Context, a string) (store.IssuedReplyLink, error) {
	return faulted(f, "CreateReplyLink", func() (store.IssuedReplyLink, error) { return f.Backend.CreateReplyLink(ctx, a) })
}

func (f *storeFaults) CreateWorkspace(ctx context.Context, a string, b string, c *config.Config) (core.Workspace, error) {
	return faulted(f, "CreateWorkspace", func() (core.Workspace, error) { return f.Backend.CreateWorkspace(ctx, a, b, c) })
}

func (f *storeFaults) DeleteWorkspaceGitHubApp(ctx context.Context, a string) error {
	if err := f.enter("DeleteWorkspaceGitHubApp"); err != nil {
		return err
	}
	return f.Backend.DeleteWorkspaceGitHubApp(ctx, a)
}

func (f *storeFaults) ForgetGitHubWebhookDelivery(ctx context.Context, a string, b string) error {
	if err := f.enter("ForgetGitHubWebhookDelivery"); err != nil {
		return err
	}
	return f.Backend.ForgetGitHubWebhookDelivery(ctx, a, b)
}

func (f *storeFaults) GetCallerIdentity(ctx context.Context, a string, b string) (core.CallerIdentity, error) {
	return faulted(f, "GetCallerIdentity", func() (core.CallerIdentity, error) { return f.Backend.GetCallerIdentity(ctx, a, b) })
}

func (f *storeFaults) GetCrate(ctx context.Context, a string) (store.CrateRecord, error) {
	return faulted(f, "GetCrate", func() (store.CrateRecord, error) { return f.Backend.GetCrate(ctx, a) })
}

func (f *storeFaults) GetNotificationPreferences(ctx context.Context, a string) (store.NotificationPreferences, error) {
	return faulted(f, "GetNotificationPreferences", func() (store.NotificationPreferences, error) { return f.Backend.GetNotificationPreferences(ctx, a) })
}

func (f *storeFaults) GetWorkspace(ctx context.Context, a string) (core.Workspace, error) {
	return faulted(f, "GetWorkspace", func() (core.Workspace, error) { return f.Backend.GetWorkspace(ctx, a) })
}

func (f *storeFaults) GetWorkspaceGitHubAppForUse(ctx context.Context, a string) (core.WorkspaceGitHubAppCredential, error) {
	return faulted(f, "GetWorkspaceGitHubAppForUse", func() (core.WorkspaceGitHubAppCredential, error) {
		return f.Backend.GetWorkspaceGitHubAppForUse(ctx, a)
	})
}

func (f *storeFaults) GetWorkspaceGitHubAppStatus(ctx context.Context, a string) (core.WorkspaceGitHubAppStatus, error) {
	return faulted(f, "GetWorkspaceGitHubAppStatus", func() (core.WorkspaceGitHubAppStatus, error) { return f.Backend.GetWorkspaceGitHubAppStatus(ctx, a) })
}

func (f *storeFaults) GitHubWebhookStatus(ctx context.Context, a string) (core.GitHubWebhookStatus, error) {
	return faulted(f, "GitHubWebhookStatus", func() (core.GitHubWebhookStatus, error) { return f.Backend.GitHubWebhookStatus(ctx, a) })
}

func (f *storeFaults) GrantWorkspaceRole(ctx context.Context, a string, b string, c core.WorkspaceRole) (core.MembershipGrant, error) {
	return faulted(f, "GrantWorkspaceRole", func() (core.MembershipGrant, error) { return f.Backend.GrantWorkspaceRole(ctx, a, b, c) })
}

func (f *storeFaults) IgnoreEnvironmentSuggestion(ctx context.Context, a string) error {
	if err := f.enter("IgnoreEnvironmentSuggestion"); err != nil {
		return err
	}
	return f.Backend.IgnoreEnvironmentSuggestion(ctx, a)
}

func (f *storeFaults) IssueEnvironmentKey(ctx context.Context, a string, b string) (store.IssuedEnvironmentKey, error) {
	return faulted(f, "IssueEnvironmentKey", func() (store.IssuedEnvironmentKey, error) { return f.Backend.IssueEnvironmentKey(ctx, a, b) })
}

func (f *storeFaults) IssueInvitationSignInLink(ctx context.Context, a string, b string, c store.SignInLinkPurpose) (core.IssuedSignInLink, error) {
	return faulted(f, "IssueInvitationSignInLink", func() (core.IssuedSignInLink, error) { return f.Backend.IssueInvitationSignInLink(ctx, a, b, c) })
}

func (f *storeFaults) IssueOwnPersonalAccessToken(ctx context.Context, a string, b string) (core.IssuedPersonalAccessToken, error) {
	return faulted(f, "IssueOwnPersonalAccessToken", func() (core.IssuedPersonalAccessToken, error) {
		return f.Backend.IssueOwnPersonalAccessToken(ctx, a, b)
	})
}

func (f *storeFaults) ListCrateActivity(ctx context.Context, a string, b store.CrateActivityQuery) (store.CrateActivityPage, error) {
	return faulted(f, "ListCrateActivity", func() (store.CrateActivityPage, error) { return f.Backend.ListCrateActivity(ctx, a, b) })
}

func (f *storeFaults) ListFeedbackMergedTasks(ctx context.Context, a store.FeedbackMergedTaskQuery) ([]store.FeedbackMergedTask, error) {
	return faulted(f, "ListFeedbackMergedTasks", func() ([]store.FeedbackMergedTask, error) { return f.Backend.ListFeedbackMergedTasks(ctx, a) })
}

func (f *storeFaults) ListFeedbackReports(ctx context.Context, a store.FeedbackReportQuery) (store.FeedbackReportPage, error) {
	return faulted(f, "ListFeedbackReports", func() (store.FeedbackReportPage, error) { return f.Backend.ListFeedbackReports(ctx, a) })
}

func (f *storeFaults) ListGitHubAppKeysForRedaction(ctx context.Context) ([]string, error) {
	return faulted(f, "ListGitHubAppKeysForRedaction", func() ([]string, error) { return f.Backend.ListGitHubAppKeysForRedaction(ctx) })
}

func (f *storeFaults) ListOwnPersonalAccessTokens(ctx context.Context, a string) ([]core.PersonalAccessToken, error) {
	return faulted(f, "ListOwnPersonalAccessTokens", func() ([]core.PersonalAccessToken, error) { return f.Backend.ListOwnPersonalAccessTokens(ctx, a) })
}

func (f *storeFaults) ListRepositoryInstallTasks(ctx context.Context, a string) ([]core.RepositoryInstallTask, error) {
	return faulted(f, "ListRepositoryInstallTasks", func() ([]core.RepositoryInstallTask, error) { return f.Backend.ListRepositoryInstallTasks(ctx, a) })
}

func (f *storeFaults) ListWorkspaceInvitations(ctx context.Context, a string) ([]core.WorkspaceInvitation, error) {
	return faulted(f, "ListWorkspaceInvitations", func() ([]core.WorkspaceInvitation, error) { return f.Backend.ListWorkspaceInvitations(ctx, a) })
}

func (f *storeFaults) ListWorkspaceMembers(ctx context.Context, a string, b string) ([]core.WorkspaceMembership, error) {
	return faulted(f, "ListWorkspaceMembers", func() ([]core.WorkspaceMembership, error) { return f.Backend.ListWorkspaceMembers(ctx, a, b) })
}

func (f *storeFaults) ListWorkspacesForUser(ctx context.Context, a string) ([]core.Workspace, error) {
	return faulted(f, "ListWorkspacesForUser", func() ([]core.Workspace, error) { return f.Backend.ListWorkspacesForUser(ctx, a) })
}

func (f *storeFaults) ProvisionIdentityUser(ctx context.Context, a string, b string) (core.IdentityUser, error) {
	return faulted(f, "ProvisionIdentityUser", func() (core.IdentityUser, error) { return f.Backend.ProvisionIdentityUser(ctx, a, b) })
}

func (f *storeFaults) ReadCrateInsightInputs(ctx context.Context, a string) (store.CrateInsightInputs, error) {
	return faulted(f, "ReadCrateInsightInputs", func() (store.CrateInsightInputs, error) { return f.Backend.ReadCrateInsightInputs(ctx, a) })
}

func (f *storeFaults) RecordFeedbackReportAct(ctx context.Context, a store.FeedbackReportAct) (store.FeedbackReportActResult, error) {
	return faulted(f, "RecordFeedbackReportAct", func() (store.FeedbackReportActResult, error) { return f.Backend.RecordFeedbackReportAct(ctx, a) })
}

func (f *storeFaults) RecordFeedbackReports(ctx context.Context, a store.FeedbackReportBatch) ([]string, error) {
	return faulted(f, "RecordFeedbackReports", func() ([]string, error) { return f.Backend.RecordFeedbackReports(ctx, a) })
}

func (f *storeFaults) RecordFeedbackSignal(ctx context.Context, a store.FeedbackSignal) error {
	if err := f.enter("RecordFeedbackSignal"); err != nil {
		return err
	}
	return f.Backend.RecordFeedbackSignal(ctx, a)
}

func (f *storeFaults) RecordGitHubInstallationFacts(ctx context.Context, a string, b core.GitHubInstallationFacts) error {
	if err := f.enter("RecordGitHubInstallationFacts"); err != nil {
		return err
	}
	return f.Backend.RecordGitHubInstallationFacts(ctx, a, b)
}

func (f *storeFaults) RecordGitHubWebhookDelivery(ctx context.Context, a string, b string, c string, d time.Time, e time.Time) (bool, error) {
	return faulted(f, "RecordGitHubWebhookDelivery", func() (bool, error) { return f.Backend.RecordGitHubWebhookDelivery(ctx, a, b, c, d, e) })
}

func (f *storeFaults) RecordInvitationDelivery(ctx context.Context, a string, b string) error {
	if err := f.enter("RecordInvitationDelivery"); err != nil {
		return err
	}
	return f.Backend.RecordInvitationDelivery(ctx, a, b)
}

func (f *storeFaults) RecordReplyMessage(ctx context.Context, a store.ReplyMessage) (store.FeedbackReport, error) {
	return faulted(f, "RecordReplyMessage", func() (store.FeedbackReport, error) { return f.Backend.RecordReplyMessage(ctx, a) })
}

func (f *storeFaults) RecordWorkspaceGitHubAppInstallation(ctx context.Context, a string, b int64, c int64, d string) (core.WorkspaceGitHubAppStatus, error) {
	return faulted(f, "RecordWorkspaceGitHubAppInstallation", func() (core.WorkspaceGitHubAppStatus, error) {
		return f.Backend.RecordWorkspaceGitHubAppInstallation(ctx, a, b, c, d)
	})
}

func (f *storeFaults) ReplyLinkByDigest(ctx context.Context, a []byte) (store.ReplyLinkRecord, error) {
	return faulted(f, "ReplyLinkByDigest", func() (store.ReplyLinkRecord, error) { return f.Backend.ReplyLinkByDigest(ctx, a) })
}

func (f *storeFaults) RevokeDashboardSession(ctx context.Context, a string, b string) error {
	if err := f.enter("RevokeDashboardSession"); err != nil {
		return err
	}
	return f.Backend.RevokeDashboardSession(ctx, a, b)
}

func (f *storeFaults) RevokeEnvironmentKey(ctx context.Context, a string, b string) error {
	if err := f.enter("RevokeEnvironmentKey"); err != nil {
		return err
	}
	return f.Backend.RevokeEnvironmentKey(ctx, a, b)
}

func (f *storeFaults) RevokeOwnPersonalAccessToken(ctx context.Context, a string, b string) (core.PersonalAccessToken, error) {
	return faulted(f, "RevokeOwnPersonalAccessToken", func() (core.PersonalAccessToken, error) { return f.Backend.RevokeOwnPersonalAccessToken(ctx, a, b) })
}

func (f *storeFaults) RevokeReplyLink(ctx context.Context, a string) (string, error) {
	return faulted(f, "RevokeReplyLink", func() (string, error) { return f.Backend.RevokeReplyLink(ctx, a) })
}

func (f *storeFaults) RevokeWorkspaceInvitation(ctx context.Context, a string, b string) error {
	if err := f.enter("RevokeWorkspaceInvitation"); err != nil {
		return err
	}
	return f.Backend.RevokeWorkspaceInvitation(ctx, a, b)
}

func (f *storeFaults) RevokeWorkspaceRole(ctx context.Context, a string, b string) error {
	if err := f.enter("RevokeWorkspaceRole"); err != nil {
		return err
	}
	return f.Backend.RevokeWorkspaceRole(ctx, a, b)
}

func (f *storeFaults) SetOwnDisplayName(ctx context.Context, a string, b string, c string) (core.CallerIdentity, error) {
	return faulted(f, "SetOwnDisplayName", func() (core.CallerIdentity, error) { return f.Backend.SetOwnDisplayName(ctx, a, b, c) })
}

func (f *storeFaults) SetOwnPassword(ctx context.Context, a string, b string, c string, d string) error {
	if err := f.enter("SetOwnPassword"); err != nil {
		return err
	}
	return f.Backend.SetOwnPassword(ctx, a, b, c, d)
}

func (f *storeFaults) SetWorkspaceGitHubWebhookSecret(ctx context.Context, a string, b string) (time.Time, error) {
	return faulted(f, "SetWorkspaceGitHubWebhookSecret", func() (time.Time, error) { return f.Backend.SetWorkspaceGitHubWebhookSecret(ctx, a, b) })
}

func (f *storeFaults) StartOverTaskCommand(ctx context.Context, a taskops.TaskLease, b core.TaskStartOverRequest) (core.TaskStartOverResult, error) {
	return faulted(f, "StartOverTaskCommand", func() (core.TaskStartOverResult, error) { return f.Backend.StartOverTaskCommand(ctx, a, b) })
}

func (f *storeFaults) StoreWorkspaceGitHubApp(ctx context.Context, a string, b core.WorkspaceGitHubAppCredential) (core.WorkspaceGitHubAppStatus, error) {
	return faulted(f, "StoreWorkspaceGitHubApp", func() (core.WorkspaceGitHubAppStatus, error) { return f.Backend.StoreWorkspaceGitHubApp(ctx, a, b) })
}

func (f *storeFaults) UpdateCrate(ctx context.Context, a string, b store.CratePatch) (store.Crate, error) {
	return faulted(f, "UpdateCrate", func() (store.Crate, error) { return f.Backend.UpdateCrate(ctx, a, b) })
}

func (f *storeFaults) SetEnvironmentAutoFix(ctx context.Context, a string, b bool) (store.EnvironmentRecord, error) {
	return faulted(f, "SetEnvironmentAutoFix", func() (store.EnvironmentRecord, error) { return f.Backend.SetEnvironmentAutoFix(ctx, a, b) })
}

func (f *storeFaults) CreateEnvironmentProposal(ctx context.Context, in store.EnvironmentProposalInput) (store.EnvironmentProposal, bool, error) {
	created := false
	p, err := faulted(f, "CreateEnvironmentProposal", func() (p store.EnvironmentProposal, err error) {
		p, created, err = f.Backend.CreateEnvironmentProposal(ctx, in)
		return p, err
	})
	return p, created, err
}

func (f *storeFaults) ListEnvironmentProposals(ctx context.Context, q store.EnvironmentProposalQuery) (store.EnvironmentProposalPage, error) {
	return faulted(f, "ListEnvironmentProposals", func() (store.EnvironmentProposalPage, error) { return f.Backend.ListEnvironmentProposals(ctx, q) })
}

func (f *storeFaults) UpdateEnvironment(ctx context.Context, a string, b store.EnvironmentPatch) (store.EnvironmentRecord, error) {
	return faulted(f, "UpdateEnvironment", func() (store.EnvironmentRecord, error) { return f.Backend.UpdateEnvironment(ctx, a, b) })
}

func (f *storeFaults) UpdateWorkspaceConfig(ctx context.Context, a int64, b *config.Config) (config.UpdateReceipt, error) {
	return faulted(f, "UpdateWorkspaceConfig", func() (config.UpdateReceipt, error) { return f.Backend.UpdateWorkspaceConfig(ctx, a, b) })
}

func (f *storeFaults) VerifyCredential(ctx context.Context, a string) (core.AuthenticatedCredential, error) {
	return faulted(f, "VerifyCredential", func() (core.AuthenticatedCredential, error) { return f.Backend.VerifyCredential(ctx, a) })
}

func (f *storeFaults) WithTaskSideEffectLock(ctx context.Context, a string, b func(context.Context) error) error {
	if err := f.enter("WithTaskSideEffectLock"); err != nil {
		return err
	}
	return f.Backend.WithTaskSideEffectLock(ctx, a, b)
}

func (f *storeFaults) WorkspaceConfig(ctx context.Context) (config.VersionedDocument, error) {
	return faulted(f, "WorkspaceConfig", func() (config.VersionedDocument, error) { return f.Backend.WorkspaceConfig(ctx) })
}

func (f *storeFaults) ReadFeedbackReport(ctx context.Context, a string) (store.FeedbackReport, store.FeedbackReportDetails, error) {
	if err := f.enter("ReadFeedbackReport"); err != nil {
		return store.FeedbackReport{}, store.FeedbackReportDetails{}, err
	}
	return f.Backend.ReadFeedbackReport(ctx, a)
}

func (f *storeFaults) Observe(ctx context.Context, a monitor.Observation) (monitor.ObservationRecord, bool, error) {
	if err := f.enter("Observe"); err != nil {
		return monitor.ObservationRecord{}, false, err
	}
	return f.Backend.Observe(ctx, a)
}

func (f *storeFaults) RedeemSignInLink(ctx context.Context, a string) (core.DashboardSession, core.IdentityUser, error) {
	if err := f.enter("RedeemSignInLink"); err != nil {
		return core.DashboardSession{}, core.IdentityUser{}, err
	}
	return f.Backend.RedeemSignInLink(ctx, a)
}

func (f *storeFaults) SignInWithPassword(ctx context.Context, a string, b string) (core.DashboardSession, core.IdentityUser, error) {
	if err := f.enter("SignInWithPassword"); err != nil {
		return core.DashboardSession{}, core.IdentityUser{}, err
	}
	return f.Backend.SignInWithPassword(ctx, a, b)
}

func (f *storeFaults) JoinTaskCrate(ctx context.Context, a string, b string, c map[string]string) (core.Task, bool, error) {
	if err := f.enter("JoinTaskCrate"); err != nil {
		return core.Task{}, false, err
	}
	return f.Backend.JoinTaskCrate(ctx, a, b, c)
}

func (f *storeFaults) GetWorkspaceGitHubWebhookSecretForUse(ctx context.Context, a string) (string, time.Time, error) {
	if err := f.enter("GetWorkspaceGitHubWebhookSecretForUse"); err != nil {
		return "", time.Time{}, err
	}
	return f.Backend.GetWorkspaceGitHubWebhookSecretForUse(ctx, a)
}

func (f *storeFaults) ListCrateWithBriefingsPage(ctx context.Context, a store.CrateListQuery, b store.PageQuery) ([]store.CrateListRow, int, error) {
	if err := f.enter("ListCrateWithBriefingsPage"); err != nil {
		return nil, 0, err
	}
	return f.Backend.ListCrateWithBriefingsPage(ctx, a, b)
}

func (f *storeFaults) VerifyDashboardSession(ctx context.Context, value string) (core.AuthenticatedCredential, error) {
	credential, err := faulted(f, "VerifyDashboardSession", func() (core.AuthenticatedCredential, error) {
		return f.Backend.VerifyDashboardSession(ctx, value)
	})
	if err == nil && f.refresh {
		credential.SessionExpiresAt = time.Now().Add(time.Hour)
	}
	return credential, err
}

func (f *storeFaults) ListTasksFilteredWithoutBody(ctx context.Context, filter store.TaskFilter) ([]core.Task, error) {
	if f.members != nil {
		return f.members, nil
	}
	return f.Backend.ListTasksFilteredWithoutBody(ctx, filter)
}

func (f *storeFaults) GetRequirement(ctx context.Context, a string) (core.Requirement, error) {
	return faulted(f, "GetRequirement", func() (core.Requirement, error) { return f.Backend.GetRequirement(ctx, a) })
}

func (f *storeFaults) GetSystemDesign(ctx context.Context, a string) (core.SystemDesign, error) {
	return faulted(f, "GetSystemDesign", func() (core.SystemDesign, error) { return f.Backend.GetSystemDesign(ctx, a) })
}

func (f *storeFaults) GetDecision(ctx context.Context, a string) (core.Decision, error) {
	return faulted(f, "GetDecision", func() (core.Decision, error) { return f.Backend.GetDecision(ctx, a) })
}

func (f *storeFaults) GetPlanningSession(ctx context.Context, a string) (core.PlanningSession, error) {
	return faulted(f, "GetPlanningSession", func() (core.PlanningSession, error) { return f.Backend.GetPlanningSession(ctx, a) })
}

func (f *storeFaults) GetPlanningBundle(ctx context.Context, a string) (core.PlanningBundle, error) {
	return faulted(f, "GetPlanningBundle", func() (core.PlanningBundle, error) { return f.Backend.GetPlanningBundle(ctx, a) })
}

func (f *storeFaults) GetWorkOrder(ctx context.Context, a string) (core.WorkOrder, error) {
	return faulted(f, "GetWorkOrder", func() (core.WorkOrder, error) { return f.Backend.GetWorkOrder(ctx, a) })
}

func (f *storeFaults) GetTask(ctx context.Context, a string) (core.Task, error) {
	return faulted(f, "GetTask", func() (core.Task, error) { return f.Backend.GetTask(ctx, a) })
}

func (f *storeFaults) GetReferenceDocument(ctx context.Context, a string) (core.ReferenceDocument, error) {
	return faulted(f, "GetReferenceDocument", func() (core.ReferenceDocument, error) { return f.Backend.GetReferenceDocument(ctx, a) })
}

func (f *storeFaults) GetReferenceDocumentVersion(ctx context.Context, a string, b int) (core.ReferenceDocumentVersion, error) {
	return faulted(f, "GetReferenceDocumentVersion", func() (core.ReferenceDocumentVersion, error) { return f.Backend.GetReferenceDocumentVersion(ctx, a, b) })
}

func (f *storeFaults) GetRequirementVersion(ctx context.Context, a string, b int) (core.RequirementVersion, error) {
	return faulted(f, "GetRequirementVersion", func() (core.RequirementVersion, error) { return f.Backend.GetRequirementVersion(ctx, a, b) })
}

func (f *storeFaults) GetSystemDesignVersion(ctx context.Context, a string, b int) (core.SystemDesignVersion, error) {
	return faulted(f, "GetSystemDesignVersion", func() (core.SystemDesignVersion, error) { return f.Backend.GetSystemDesignVersion(ctx, a, b) })
}

func (f *storeFaults) LineageNodeExists(ctx context.Context, a core.LineageNode) (bool, error) {
	return faulted(f, "LineageNodeExists", func() (bool, error) { return f.Backend.LineageNodeExists(ctx, a) })
}

func (f *storeFaults) ProposeRequirementVersion(ctx context.Context, a core.RequirementVersion) (core.RequirementVersion, error) {
	return faulted(f, "ProposeRequirementVersion", func() (core.RequirementVersion, error) { return f.Backend.ProposeRequirementVersion(ctx, a) })
}

func (f *storeFaults) AcknowledgeRequirementStaleness(ctx context.Context, a core.RequirementStalenessAcknowledgment) (core.RequirementStalenessAcknowledgment, error) {
	return faulted(f, "AcknowledgeRequirementStaleness", func() (core.RequirementStalenessAcknowledgment, error) {
		return f.Backend.AcknowledgeRequirementStaleness(ctx, a)
	})
}

func (f *storeFaults) ProposeSystemDesignVersion(ctx context.Context, a core.SystemDesignVersion) (core.SystemDesignVersion, error) {
	return faulted(f, "ProposeSystemDesignVersion", func() (core.SystemDesignVersion, error) { return f.Backend.ProposeSystemDesignVersion(ctx, a) })
}

func (f *storeFaults) ProposeDecision(ctx context.Context, a core.Decision) (core.Decision, error) {
	return faulted(f, "ProposeDecision", func() (core.Decision, error) { return f.Backend.ProposeDecision(ctx, a) })
}

func (f *storeFaults) ConfirmDecision(ctx context.Context, a string) (core.Decision, error) {
	return faulted(f, "ConfirmDecision", func() (core.Decision, error) { return f.Backend.ConfirmDecision(ctx, a) })
}

func (f *storeFaults) DismissDecision(ctx context.Context, a string) (core.Decision, error) {
	return faulted(f, "DismissDecision", func() (core.Decision, error) { return f.Backend.DismissDecision(ctx, a) })
}

func (f *storeFaults) DismissDecisionSupersessionSweep(ctx context.Context, a string, b string, c string) (core.DecisionSupersessionSweepEntry, error) {
	return faulted(f, "DismissDecisionSupersessionSweep", func() (core.DecisionSupersessionSweepEntry, error) {
		return f.Backend.DismissDecisionSupersessionSweep(ctx, a, b, c)
	})
}

func (f *storeFaults) ListPlanningSessions(ctx context.Context) ([]core.PlanningSession, error) {
	return faulted(f, "ListPlanningSessions", func() ([]core.PlanningSession, error) { return f.Backend.ListPlanningSessions(ctx) })
}

func (f *storeFaults) CreatePlanningSession(ctx context.Context, a core.PlanningSession) (core.PlanningSession, error) {
	return faulted(f, "CreatePlanningSession", func() (core.PlanningSession, error) { return f.Backend.CreatePlanningSession(ctx, a) })
}

func (f *storeFaults) ResolveDrift(ctx context.Context, a string, b string, c string) (monitor.Drift, error) {
	return faulted(f, "ResolveDrift", func() (monitor.Drift, error) { return f.Backend.ResolveDrift(ctx, a, b, c) })
}

func (f *storeFaults) ListUnresolvedDrift(ctx context.Context) ([]monitor.Drift, error) {
	return faulted(f, "ListUnresolvedDrift", func() ([]monitor.Drift, error) { return f.Backend.ListUnresolvedDrift(ctx) })
}

func (f *storeFaults) ListTaskContextEvents(ctx context.Context, a string) ([]core.Event, error) {
	return faulted(f, "ListTaskContextEvents", func() ([]core.Event, error) { return f.Backend.ListTaskContextEvents(ctx, a) })
}

func (f *storeFaults) ReadVerificationPage(ctx context.Context, a store.VerificationAccess, b store.VerificationPageRequest) (store.VerificationReadPage, error) {
	return faulted(f, "ReadVerificationPage", func() (store.VerificationReadPage, error) {
		return f.Backend.(store.VerificationReader).ReadVerificationPage(ctx, a, b)
	})
}

func (f *storeFaults) ReadVerificationSummary(ctx context.Context, a store.VerificationAccess, b store.VerificationSummaryRequest) (store.VerificationSummary, error) {
	return faulted(f, "ReadVerificationSummary", func() (store.VerificationSummary, error) {
		return f.Backend.(store.VerificationReader).ReadVerificationSummary(ctx, a, b)
	})
}

func (f *storeFaults) ReadVerificationDetail(ctx context.Context, a store.VerificationAccess, b string, c string) (store.VerificationEvidenceRecord, error) {
	return faulted(f, "ReadVerificationDetail", func() (store.VerificationEvidenceRecord, error) {
		return f.Backend.(store.VerificationReader).ReadVerificationDetail(ctx, a, b, c)
	})
}

func (f *storeFaults) ArchiveRequirement(ctx context.Context, a string, b string, c []string) error {
	if err := f.enter("ArchiveRequirement"); err != nil {
		return err
	}
	return f.Backend.ArchiveRequirement(ctx, a, b, c)
}

func (f *storeFaults) RestoreRequirement(ctx context.Context, a string, b string) error {
	if err := f.enter("RestoreRequirement"); err != nil {
		return err
	}
	return f.Backend.RestoreRequirement(ctx, a, b)
}

func (f *storeFaults) ArchiveSystemDesign(ctx context.Context, a string, b string, c []string) error {
	if err := f.enter("ArchiveSystemDesign"); err != nil {
		return err
	}
	return f.Backend.ArchiveSystemDesign(ctx, a, b, c)
}

func (f *storeFaults) RestoreSystemDesign(ctx context.Context, a string, b string) error {
	if err := f.enter("RestoreSystemDesign"); err != nil {
		return err
	}
	return f.Backend.RestoreSystemDesign(ctx, a, b)
}

func (f *storeFaults) ValidateTaskDependencies(ctx context.Context, a []string) error {
	if err := f.enter("ValidateTaskDependencies"); err != nil {
		return err
	}
	return f.Backend.ValidateTaskDependencies(ctx, a)
}

func (f *storeFaults) AbandonPlanningSession(ctx context.Context, a string, b ...string) (core.PlanningSession, error) {
	return faulted(f, "AbandonPlanningSession", func() (core.PlanningSession, error) { return f.Backend.AbandonPlanningSession(ctx, a, b...) })
}

func (f *storeFaults) CreateRequirement(ctx context.Context, a core.Requirement, b core.RequirementVersion) (core.Requirement, core.RequirementVersion, error) {
	if err := f.enter("CreateRequirement"); err != nil {
		return core.Requirement{}, core.RequirementVersion{}, err
	}
	return f.Backend.CreateRequirement(ctx, a, b)
}

func (f *storeFaults) ConfirmRequirementVersion(ctx context.Context, a string, b int, c ...int) (core.Requirement, core.RequirementVersion, error) {
	if err := f.enter("ConfirmRequirementVersion"); err != nil {
		return core.Requirement{}, core.RequirementVersion{}, err
	}
	return f.Backend.ConfirmRequirementVersion(ctx, a, b, c...)
}

func (f *storeFaults) DismissRequirementVersion(ctx context.Context, a string, b int) (core.Requirement, core.RequirementVersion, error) {
	if err := f.enter("DismissRequirementVersion"); err != nil {
		return core.Requirement{}, core.RequirementVersion{}, err
	}
	return f.Backend.DismissRequirementVersion(ctx, a, b)
}

func (f *storeFaults) CreateSystemDesign(ctx context.Context, a core.SystemDesign, b core.SystemDesignVersion) (core.SystemDesign, core.SystemDesignVersion, error) {
	if err := f.enter("CreateSystemDesign"); err != nil {
		return core.SystemDesign{}, core.SystemDesignVersion{}, err
	}
	return f.Backend.CreateSystemDesign(ctx, a, b)
}

func (f *storeFaults) ConfirmSystemDesignVersion(ctx context.Context, a string, b int, c ...int) (core.SystemDesign, core.SystemDesignVersion, error) {
	if err := f.enter("ConfirmSystemDesignVersion"); err != nil {
		return core.SystemDesign{}, core.SystemDesignVersion{}, err
	}
	return f.Backend.ConfirmSystemDesignVersion(ctx, a, b, c...)
}

func (f *storeFaults) DismissSystemDesignVersion(ctx context.Context, a string, b int) (core.SystemDesign, core.SystemDesignVersion, error) {
	if err := f.enter("DismissSystemDesignVersion"); err != nil {
		return core.SystemDesign{}, core.SystemDesignVersion{}, err
	}
	return f.Backend.DismissSystemDesignVersion(ctx, a, b)
}

func (f *storeFaults) GetArtifact(ctx context.Context, a string) (core.Artifact, []byte, error) {
	if err := f.enter("GetArtifact"); err != nil {
		return core.Artifact{}, nil, err
	}
	return f.Backend.GetArtifact(ctx, a)
}

func (f *storeFaults) GetArtifactForPlanningSession(ctx context.Context, a, b string) (core.Artifact, []byte, error) {
	if err := f.enter("GetArtifactForPlanningSession"); err != nil {
		return core.Artifact{}, nil, err
	}
	return f.Backend.GetArtifactForPlanningSession(ctx, a, b)
}

func (f *storeFaults) GetSpecVersion(ctx context.Context, a string, b int) (core.SpecVersion, bool, error) {
	if err := f.enter("GetSpecVersion"); err != nil {
		return core.SpecVersion{}, false, err
	}
	return f.Backend.GetSpecVersion(ctx, a, b)
}

func (f *storeFaults) GetLatestSpecVersion(ctx context.Context, a string) (core.SpecVersion, bool, error) {
	if err := f.enter("GetLatestSpecVersion"); err != nil {
		return core.SpecVersion{}, false, err
	}
	return f.Backend.GetLatestSpecVersion(ctx, a)
}

// Send records the mail and sends none.
func (f *storeFaults) Send(context.Context, mailer.Message) (mailer.Receipt, error) {
	return mailer.Receipt{}, f.enter("mail")
}

// Submit records the work that an accepted webhook delivery starts.
func (f *storeFaults) Submit(github.WebhookDelivery) { _ = f.enter("webhook work") }

// RoundTrip is GitHub. It connects App 41 with installation 12.
func (f *storeFaults) RoundTrip(r *http.Request) (*http.Response, error) {
	_ = f.enter("GitHub " + r.URL.Path)
	status, answer := http.StatusOK, ""
	switch r.URL.Path {
	case "/app-manifests/code/conversions":
		answer = matrixJSON(map[string]any{"id": appProofAppID, "slug": "conveyor-alpha", "client_id": "client", "pem": appProofPEM(), "webhook_secret": appProofSecret})
	case "/app/installations/12/access_tokens":
		answer = matrixJSON(map[string]any{"token": "matrix-installation-token", "expires_at": time.Now().Add(time.Hour).UTC().Truncate(time.Second), "permissions": map[string]string{"deployments": "read"}})
	case "/installation/repositories":
		answer = `{"repositories":[{"full_name":"org/app"}]}`
	default:
		status = http.StatusNotFound
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer)), Request: r}, nil
}

func matrixJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func appProofPEM() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(appProofKey())}))
}

// failureFixture is one server over a store that can fail, with a record of
// each kind that a row addresses. vars holds their IDs and the credentials.
type failureFixture struct {
	*environmentHarness
	faults *storeFaults
	vars   map[string]string
}

const failureOwnerToken = "environment-owner-token"

func newFailureFixture(t *testing.T) *failureFixture {
	t.Helper()
	h := newEnvironmentHarness(t)
	f := &failureFixture{environmentHarness: h, faults: &storeFaults{Backend: h.st}, vars: map[string]string{"session": h.session}}
	h.st.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{41}, 32))
	environment := h.create(`{"name":"Production"}`)
	key := h.issue(environment.ID)
	crate := store.Crate{}
	decodeEnvironmentBody(t, h.want(http.StatusCreated, http.MethodPost, "/v1/crates", `{"name":"Spring"}`), &crate)
	reply, _ := createReplyLinkAs(t, h, crate.ID)
	task := core.Task{ID: "matrix-task", Workspace: "alpha", Repo: "app", Title: "Matrix", Body: "Matrix.", State: core.TaskQueued, NextStage: core.StageTriage, BaseBranch: "main", Branch: "conveyor/matrix-task", CreatedAt: time.Now().UTC()}
	if err := h.st.CreateTask(h.ctx, task); err != nil {
		t.Fatal(err)
	}
	batch := store.FeedbackReportBatch{EnvironmentID: environment.ID, KeyID: key.ID, ArrivedAt: time.Now().UTC(), Entries: []store.FeedbackReportEntry{{Kind: store.FeedbackReportError, Key: "crash", Summary: "Request failed"}}}
	if err := ingestErr(h.st.RecordFeedbackReports(h.ctx, batch)); err != nil {
		t.Fatal(err)
	}
	page, err := h.st.ListFeedbackReports(h.ctx, store.FeedbackReportQuery{State: store.FeedbackReportOpen, Limit: 10})
	if err != nil || len(page.Reports) != 1 {
		t.Fatalf("reports=%d err=%v", len(page.Reports), err)
	}
	for name, value := range map[string]string{"environment": environment.ID, "key": key.ID, "key_value": key.Value, "crate": crate.ID, "reply": reply.Value, "task": task.ID, "report": page.Reports[0].ID} {
		f.vars[name] = value
	}
	cfg := &config.Config{Workspace: "alpha", Repos: []config.Repo{{Name: "app", URL: "https://github.com/org/app", GitHub: "org/app", Base: "main"}}}
	f.server = NewServer(f.faults)
	f.server.Workspaces, f.server.ConfigStore, f.server.Deployment = f.faults, f.faults, cfg
	f.server.InvitationDelivery.PublicURL = oauthTestIssuer
	f.server.ConfigProvider = func(context.Context) (*config.Config, error) {
		return faulted(f.faults, "configuration", func() (*config.Config, error) { return cfg, nil })
	}
	f.server.GenerateTaskTitle = func(context.Context, core.Task) (string, error) {
		return "A title", f.faults.enter("title")
	}
	f.server.GitHubApps = github.NewAppClient(&http.Client{Transport: f.faults}, "https://github.test")
	f.server.GitHubWebhookApplier = f.faults
	f.server.Monitor = &monitor.Service{Store: f.faults, Intake: f.server.CreateMonitorTask, WorkspaceID: "alpha", Enabled: true, Repositories: map[string]struct{}{"app": {}}}
	t.Cleanup(func() { f.server.feedbackWorker().wait() })
	return f
}

// connectApp stores an App with installation 12.
func connectApp(t *testing.T, f *failureFixture) {
	t.Helper()
	connectAppIn(t, f, f.ctx, "alpha")
}

func connectAppIn(t *testing.T, f *failureFixture, ctx context.Context, workspace string) {
	t.Helper()
	app := core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: appProofAppID, AppSlug: "conveyor-alpha", ClientID: "client"}, WebhookSecret: appProofSecret, PrivateKey: appProofPEM()}
	if _, err := f.st.StoreWorkspaceGitHubApp(ctx, workspace, app); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.RecordWorkspaceGitHubAppInstallation(ctx, workspace, appProofAppID, 12, "org"); err != nil {
		t.Fatal(err)
	}
}

// failureRefusal is one named error of a step and the whole answer it keeps.
type failureRefusal struct {
	err    error
	status int
	body   string
}

// failureSite is one place where a request meets a store failure.
type failureSite struct {
	name string
	// as is the credential: a workspace role's token by default, or owner,
	// session, key or nobody.
	as, method, path, body string
	header                 map[string]string
	prepare                func(*testing.T, *failureFixture)
	// guard replaces the route with one middleware in front of a probe.
	guard func(*Server) func(http.Handler) http.Handler
	// step is the call that fails, its nth one, and after are the calls that
	// still run behind it.
	step  string
	nth   int
	after []string
	// ok is the status of the same request when nothing fails.
	ok int
	// answer is the whole body of the failure, the generic one by default.
	answer string
	// class marks the public routes, whose log names a fixed class instead of
	// the cause.
	class bool
	// ownID marks a route that logs an ID the server made.
	ownID bool
	// ordinaryID sends an ordinary request ID, which the line keeps. Every other
	// row sends a credential in its place.
	ordinaryID bool
	refusals   []failureRefusal
}

func (f *failureFixture) send(site failureSite) *httptest.ResponseRecorder {
	f.t.Helper()
	handler, request := f.request(site)
	response := httptest.NewRecorder()
	f.faults.take()
	handler.ServeHTTP(response, request)
	return response
}

// request is a site's request and the handler that answers it, not yet sent. A
// request ID in the site's header takes the place of the usual one.
func (f *failureFixture) request(site failureSite) (http.Handler, *http.Request) {
	f.t.Helper()
	pairs := []string{}
	for name, value := range f.vars {
		pairs = append(pairs, "{"+name+"}", value)
	}
	fill := strings.NewReplacer(pairs...).Replace
	request := httptest.NewRequest(site.method, fill(site.path), strings.NewReader(fill(site.body)))
	switch {
	case site.ordinaryID:
		request.Header.Set("X-Request-Id", failureRequestID)
	case !site.ownID:
		request.Header.Set("X-Request-Id", unsafeRequestID)
	}
	switch site.as {
	case "":
		request.Header.Set("Authorization", "Bearer "+f.manager())
	case "owner":
		request.Header.Set("Authorization", "Bearer "+failureOwnerToken)
	case "key":
		request.Header.Set("Authorization", "Bearer "+f.vars["key_value"])
	case "session":
		request.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: f.session})
	}
	if site.as == "session" || site.as == "nobody" {
		request.Header.Set("X-Conveyor-CSRF", "1")
		request.Header.Set("Origin", oauthTestIssuer)
	}
	for name, value := range site.header {
		request.Header.Set(name, fill(value))
	}
	handler := f.server.Handler()
	if site.guard != nil {
		probe := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = f.faults.enter("handler")
			w.WriteHeader(http.StatusNoContent)
		})
		handler = middleware.RequestID(site.guard(f.server)(probe))
	}
	return handler, request
}

// failureRequestID is an ordinary ID, which a failure line keeps.
// unsafeRequestID is a second credential, in the place where a caller names the
// request, and no failure line or answer may hold it.
const (
	failureRequestID = "matrix-request-1"
	unsafeRequestID  = "ghp_zyxwvutsrqponmlkjihgfedcba9876543210"
)

// replacedRequestID is what stands in a line or an answer for an unsafe ID.
var replacedRequestID = regexp.MustCompile(`^replaced-[0-9a-f]{16}$`)

var loggedID = regexp.MustCompile(`request_id="([^"]*)"`)

// prepared is a fresh fixture for one request of a site.
func (site failureSite) prepared(t *testing.T) *failureFixture {
	t.Helper()
	f := newFailureFixture(t)
	if site.prepare != nil {
		site.prepare(t, f)
	}
	return f
}

// control sends the request with a store that works, and returns the trace up to
// the failing step and what ran after it.
func (site failureSite) control(t *testing.T) (through, later []string) {
	t.Helper()
	f := site.prepared(t)
	response := f.send(site)
	trace := f.faults.take()
	if response.Code != site.ok {
		t.Fatalf("control: status=%d body=%s, want %d", response.Code, response.Body, site.ok)
	}
	left := max(site.nth, 1)
	for i, step := range trace {
		if step == site.step {
			if left--; left == 0 {
				return trace[:i+1], trace[i+1:]
			}
		}
	}
	t.Fatalf("control: the request never reaches call %d of %q: %q", max(site.nth, 1), site.step, trace)
	return nil, nil
}

// runFailureSites proves for each site, on a fresh server each time, that a
// plain and a retryable failure answer the same fixed error without the store's
// text, a retry or a cookie, that nothing runs after the failed step that a
// success does reach, and that the log has one line with the request ID and the
// cause without its credential. The request also names itself with a credential,
// and the line holds a replacement of that ID. The named refusals of the step
// keep their answers.
func runFailureSites(t *testing.T, sites []failureSite) {
	names := map[string]bool{}
	for _, site := range sites {
		if names[site.name] {
			t.Fatalf("two rows are called %q", site.name)
		}
		names[site.name] = true
		if site.answer == "" {
			site.answer = genericFailure
		}
		t.Run(site.name, func(t *testing.T) {
			through, later := site.control(t)
			for _, fault := range []struct {
				name string
				err  error
			}{
				{"plain", errors.New(failingStoreDriverText)},
				{"retryable", fmt.Errorf("%s: %w", failingStoreDriverText, store.ErrRetryable)},
			} {
				f := site.prepared(t)
				captured := captureStandardLog(t)
				f.faults.step, f.faults.nth, f.faults.err = site.step, site.nth, fault.err
				response := f.send(site)
				trace := f.faults.take()
				if want := append(slices.Clone(through), site.after...); !slices.Equal(trace, want) {
					t.Fatalf("%s: the request ran %q, want %q", fault.name, trace, want)
				}
				if len(site.after) == 0 && len(later) == 0 && site.guard != nil {
					t.Fatalf("%s: the control never reached the handler", fault.name)
				}
				if response.Code != http.StatusInternalServerError || response.Body.String() != site.answer {
					t.Fatalf("%s: status=%d body=%q, want 500 %q", fault.name, response.Code, response.Body, site.answer)
				}
				requireNoFailureTrace(t, fault.name, response)
				requireOneFailureLine(t, fault.name, captured.String(), site)
			}
			for _, refusal := range site.refusals {
				f := site.prepared(t)
				captured := captureStandardLog(t)
				f.faults.step, f.faults.nth, f.faults.err = site.step, site.nth, fmt.Errorf("%s: %w", failingStoreDriverText, refusal.err)
				response := f.send(site)
				if response.Code != refusal.status || !sameFailureBody(response.Body.String(), refusal.body) {
					t.Fatalf("refusal %v: status=%d body=%q, want %d %q", refusal.err, response.Code, response.Body, refusal.status, refusal.body)
				}
				if refusal.body == workspaceHidden && response.Header().Get(refusalErrorCodeHeader) != workspaceNotFoundCode {
					t.Fatalf("refusal %v: headers=%v, want the hidden workspace answer", refusal.err, response.Header())
				}
				// A spent limit still says when to come back, so the check above
				// would see a Retry-After that a failure added.
				if limited := refusal.status == http.StatusTooManyRequests; limited != (response.Header().Get("Retry-After") != "") {
					t.Fatalf("refusal %v: Retry-After=%q", refusal.err, response.Header().Get("Retry-After"))
				}
				if strings.Contains(response.Body.String(), failureMarker) || strings.Contains(captured.String(), "failure") {
					t.Fatalf("refusal %v: body=%q log=%q, want neither the store's text nor a failure line", refusal.err, response.Body, captured.String())
				}
			}
		})
	}
}

// sameFailureBody compares a whole body. workspaceHidden stands for the one body
// that writeWorkspaceNotFound writes.
func sameFailureBody(got, want string) bool {
	if want == workspaceHidden {
		hidden := httptest.NewRecorder()
		writeWorkspaceNotFound(hidden)
		want = hidden.Body.String()
	}
	return got == want
}

func requireNoFailureTrace(t *testing.T, name string, response *httptest.ResponseRecorder) {
	t.Helper()
	answered := fmt.Sprint(response.Header()) + response.Body.String()
	for _, text := range []string{failureMarker, failingStoreCredential, unsafeRequestID} {
		if strings.Contains(answered, text) {
			t.Fatalf("%s: the answer holds the text of the store or of the caller's request ID: %s", name, answered)
		}
	}
	if retry := response.Header().Values("Retry-After"); len(retry) != 0 {
		t.Fatalf("%s: Retry-After=%q, want none", name, retry)
	}
	if cookies := response.Header().Values("Set-Cookie"); len(cookies) != 0 {
		t.Fatalf("%s: the answer sets %d cookies, want none", name, len(cookies))
	}
}

func requireOneFailureLine(t *testing.T, name, logged string, site failureSite) {
	t.Helper()
	if strings.Contains(logged, failingStoreCredential) {
		t.Fatalf("%s: the log holds the credential: %q", name, logged)
	}
	if strings.Contains(logged, unsafeRequestID) {
		t.Fatalf("%s: the log holds the caller's request ID: %q", name, logged)
	}
	cause, id := failureMarker, `request_id="replaced-`
	if site.ordinaryID {
		id = `request_id="` + failureRequestID + `"`
	}
	if site.class {
		cause = "failure=store_error"
		if strings.Contains(logged, failureMarker) {
			t.Fatalf("%s: the public route logs the cause: %q", name, logged)
		}
	}
	if site.ownID {
		id = "request_id="
	}
	lines := []string{}
	for _, line := range strings.Split(logged, "\n") {
		if strings.Contains(line, cause) || strings.Contains(line, id) {
			lines = append(lines, line)
		}
	}
	if len(lines) != 1 || !strings.Contains(lines[0], cause) || !strings.Contains(lines[0], id) || strings.Contains(lines[0], "request_id=unavailable") {
		t.Fatalf("%s: failure lines=%q, want one with the request ID and the cause", name, lines)
	}
	if !site.ownID && !site.ordinaryID {
		if found := loggedID.FindStringSubmatch(lines[0]); found == nil || !replacedRequestID.MatchString(found[1]) {
			t.Fatalf("%s: failure line=%q, want the replacement of the caller's request ID", name, lines[0])
		}
	}
}

// joined puts the matrix task into the crate.
func joinedCrate(t *testing.T, f *failureFixture) {
	t.Helper()
	if _, _, err := f.st.JoinTaskCrate(f.ctx, f.vars["task"], f.vars["crate"], map[string]string{"app": "main"}); err != nil {
		t.Fatal(err)
	}
}

func setupState(t *testing.T, f *failureFixture) {
	t.Helper()
	connectApp(t, f)
	state, err := f.server.appSetupStates.issue("alpha", f.session)
	if err != nil {
		t.Fatal(err)
	}
	f.vars["state"] = state
}

func invitedLink(t *testing.T, f *failureFixture) {
	t.Helper()
	owner := store.WithActor(store.WithCredential(f.ctx, core.AuthenticatedCredential{ID: "owner", OwnerUserID: "usr_owner", Kind: core.CredentialUser}), store.Actor{ID: "user:usr_owner", Role: core.ActorUser})
	if _, err := f.st.GrantWorkspaceRole(owner, "invited@example.test", "alpha", core.WorkspaceRoleViewer); err != nil {
		t.Fatal(err)
	}
	link, err := f.st.IssueSignInLink(f.ctx, "invited@example.test")
	if err != nil {
		t.Fatal(err)
	}
	f.vars["link"] = link.Value
}

// act records one act on the matrix report.
func (f *failureFixture) act(t *testing.T, act store.FeedbackReportAct) store.FeedbackReportActResult {
	t.Helper()
	act.ReportID, act.At = f.vars["report"], time.Now().UTC()
	result, err := f.st.RecordFeedbackReportAct(store.WithActor(f.ctx, store.Actor{ID: "user:usr_owner", Role: core.ActorUser}), act)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func fixedReport(t *testing.T, f *failureFixture) {
	f.act(t, store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, TaskID: f.vars["task"]})
}

// riskPolicyConfig saves a risk policy, so that the configuration read counts
// the members.
func riskPolicyConfig(t *testing.T, f *failureFixture) {
	t.Helper()
	record, err := f.st.WorkspaceConfig(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	record.Document.RiskPolicy = &riskpolicy.Settings{Mode: riskpolicy.ModeEnforce}
	raw, err := yaml.Marshal(record.Document)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.ParseWorkspaceDocument(raw, f.server.Deployment, "matrix")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.UpdateWorkspaceConfig(f.ctx, record.Version, cfg); err != nil {
		t.Fatal(err)
	}
}

// configDocument makes the body of a configuration save.
func configDocument(risk, install bool) func(*testing.T, *failureFixture) {
	return func(t *testing.T, f *failureFixture) {
		t.Helper()
		document := contextualWorkspaceDocument()
		document.Workspace = "alpha"
		document.Repos = []config.Repo{{Name: "app", URL: "https://github.com/org/app", Base: "main"}}
		if install {
			document.Repos[0].InstallConveyor = &install
		}
		if risk {
			document.RiskPolicy = &riskpolicy.Settings{Mode: riskpolicy.ModeEnforce}
		}
		f.vars["document"] = matrixJSON(map[string]any{"document": document})
	}
}

func appCode(code string) string { return `{"error":"` + code + `"}` + "\n" }

const (
	matrixReportPath   = "/v1/feedback-reports/{report}"
	matrixAppPath      = "/v1/workspaces/alpha/github-app"
	matrixReportBody   = `{"reports":[{"kind":"error","key":"other","summary":"Failed","repository":"app"}]}`
	matrixSignalBody   = `{"next_signal_seconds":60,"services":[{"name":"api","versions":[{"version":"1.0"}]}]}`
	soleOperatorAnswer = `{"error":"last_workspace_operator","message":"cannot demote the sole workspace operator; grant another operator first"}` + "\n"
	reportMissing      = `{"error":"report_not_found","message":"The report was not found."}` + "\n"
)

// matrixDelivery has the form of GitHub's delivery IDs.
const matrixDelivery = "72d3162e-cc78-11e3-81ab-4c9367dc0958"

// webhookDelivery signs a delivery of the App's webhook.
func webhookDelivery(event, body string) map[string]string {
	return map[string]string{"X-GitHub-Event": event, "X-GitHub-Delivery": matrixDelivery, "X-Hub-Signature-256": signWebhook(appProofSecret, []byte(body))}
}

// approvableCrate gives the crate two plans that wait for approval. The second
// approval meets the failure, so the answer must still name the first one.
func approvableCrate(_ *testing.T, f *failureFixture) {
	f.faults.members = []core.Task{{ID: "plan-a", PlanState: core.PlanAwaitingApproval}, {ID: "plan-b", PlanState: core.PlanAwaitingApproval}}
	f.server.OnApproveCratePlan = func(context.Context, string, string, string) (bool, error) {
		err := f.faults.enter("approve plan")
		return err == nil, err
	}
}

// TestStoreFailureRouteMatrix covers the routes that once answered a store
// failure as a refusal, as a missing record, as a request to try again, or with
// the store's own text.
func TestStoreFailureRouteMatrix(t *testing.T) {
	const patch, post, put, get, del = http.MethodPatch, http.MethodPost, http.MethodPut, http.MethodGet, http.MethodDelete
	hidden := failureRefusal{store.ErrNotFound, http.StatusNotFound, workspaceHidden}
	soleOperator := failureRefusal{store.ErrLastWorkspaceOperator, http.StatusConflict, soleOperatorAnswer}
	notConnected := failureRefusal{store.ErrNotFound, http.StatusNotFound, appCode("github_app_not_connected")}
	refusedKey := failureRefusal{store.ErrInvalidEnvironmentKey, http.StatusUnauthorized, "unauthorized\n"}
	missingReport := failureRefusal{store.ErrNotFound, http.StatusNotFound, reportMissing}
	missingTask := failureRefusal{store.ErrNotFound, http.StatusNotFound, `{"error":"task_not_found","message":"The task was not found."}` + "\n"}
	missingConfig := failureRefusal{store.ErrNotFound, http.StatusNotFound, "workspace config unavailable\n"}
	ifMatch := map[string]string{"If-Match": "1"}
	refreshing := func(_ *testing.T, f *failureFixture) { f.faults.refresh = true }
	mailing := func(_ *testing.T, f *failureFixture) { f.server.MailSender = f.faults }
	runFailureSites(t, []failureSite{
		// Members and sign-in.
		{name: "grant", method: post, path: "/v1/workspaces/alpha/members", body: `{"email":"viewer@example.test","role":"contributor"}`, step: "GrantWorkspaceRole", ok: 201, refusals: []failureRefusal{hidden, soleOperator}},
		{name: "remove", method: del, path: "/v1/workspaces/alpha/members/{viewer}", prepare: viewerID, step: "RevokeWorkspaceRole", ok: 204, refusals: []failureRefusal{hidden, soleOperator}},
		{name: "delivery", method: post, path: "/v1/workspaces/alpha/members", body: `{"email":"new@example.test","role":"viewer"}`, prepare: mailing, step: "IssueInvitationSignInLink", after: []string{"RecordInvitationDelivery"}, ok: 201},
		{name: "outcome", method: post, path: "/v1/workspaces/alpha/members", body: `{"email":"new@example.test","role":"viewer"}`, prepare: mailing, step: "RecordInvitationDelivery", ok: 201},
		{name: "resend", method: post, path: "/v1/workspaces/alpha/invitations/invited@example.test/resend", prepare: invitedLink, step: "IssueInvitationSignInLink", after: []string{"RecordInvitationDelivery"}, ok: 200},
		{name: "redeem", as: "nobody", method: post, path: "/v1/sign-in/redeem", body: `{"token":"{link}"}`, prepare: invitedLink, step: "RedeemSignInLink", ok: 200, refusals: []failureRefusal{{core.ErrInvalidCredential, http.StatusUnauthorized, "invalid or expired sign-in link\n"}, soleOperator}},
		{name: "logout", as: "session", method: post, path: "/v1/sign-out", prepare: refreshing, step: "RevokeDashboardSession", ok: 204, refusals: []failureRefusal{{store.ErrNotFound, http.StatusUnauthorized, "session unavailable\n"}}},
		{name: "record", method: get, path: "/v1/workspaces/alpha", step: "GetWorkspace", ok: 200, ordinaryID: true, refusals: []failureRefusal{hidden}},
		// The GitHub App.
		{name: "manifest", as: "session", method: post, path: matrixAppPath + "/manifest", step: "GetWorkspace", ok: 200, refusals: []failureRefusal{hidden}},
		{name: "callback", as: "session", method: get, path: matrixAppPath + "/callback?code=code&state={state}", prepare: pendingManifest, step: "StoreWorkspaceGitHubApp", ok: 302},
		{name: "setup read", as: "session", method: get, path: matrixAppPath + "/setup?installation_id=12&setup_action=install&state={state}", prepare: setupState, step: "GetWorkspaceGitHubAppForUse", ok: 302, refusals: []failureRefusal{notConnected}},
		{name: "setup write", as: "session", method: get, path: matrixAppPath + "/setup?installation_id=12&setup_action=install&state={state}", prepare: setupState, step: "RecordWorkspaceGitHubAppInstallation", ok: 302, refusals: []failureRefusal{notConnected, {store.ErrGitHubAppChanged, http.StatusConflict, appCode("github_app_changed")}}},
		{name: "status", as: "session", method: get, path: matrixAppPath, prepare: connectApp, step: "GetWorkspaceGitHubAppStatus", ok: 200, answer: appCode("github_app_status_failed"), refusals: []failureRefusal{hidden}},
		{name: "use", as: "session", method: get, path: matrixAppPath, prepare: connectApp, step: "GetWorkspaceGitHubAppForUse", ok: 200},
		{name: "config", as: "session", method: get, path: matrixAppPath, prepare: connectApp, step: "configuration", ok: 200, answer: appCode("workspace_config_failed")},
		{name: "hook view", as: "session", method: get, path: matrixAppPath, prepare: connectApp, step: "GitHubWebhookStatus", ok: 200, answer: appCode("github_webhook_status_failed")},
		{name: "capability", as: "session", method: get, path: matrixAppPath, prepare: connectApp, step: "AuthorizeWorkspace manage_workspace", ok: 200},
		{name: "delete", as: "session", method: del, path: matrixAppPath, prepare: connectApp, step: "DeleteWorkspaceGitHubApp", ok: 204, answer: appCode("github_app_disconnect_failed")},
		{name: "secret", as: "session", method: post, path: matrixAppPath + "/webhook-secret", prepare: connectApp, step: "SetWorkspaceGitHubWebhookSecret", ok: 200, answer: appCode("github_webhook_secret_failed"), refusals: []failureRefusal{notConnected}},
		{name: "kits config", method: get, path: "/v1/workspaces/alpha/verification-kits", step: "configuration", ok: 200, answer: appCode("workspace_config_failed")},
		{name: "kits App", method: get, path: "/v1/workspaces/alpha/verification-kits", step: "GetWorkspaceGitHubAppStatus", ok: 200, answer: appCode("github_app_status_failed")},
		// Configuration reads.
		{name: "workspace", method: get, path: "/v1/workspace", step: "configuration", ok: 200},
		{name: "patch", method: patch, path: "/v1/crates/{crate}", body: `{"branch":"feature/wave"}`, step: "configuration", ok: 200},
		{name: "join", method: put, path: "/v1/tasks/{task}/crate", body: `{"crate_id":"{crate}"}`, step: "configuration", ok: 200},
		{name: "auto", method: post, path: "/v1/crates", body: `{"name":"Autumn"}`, step: "configuration", ok: 201},
		{name: "base", method: post, path: "/v1/crates", body: `{"name":"Autumn","branch":"feature/wave"}`, step: "configuration", ok: 201},
		{name: "intake", method: post, path: "/v1/tasks", body: `{"body":"work","repo":"app"}`, step: "configuration", ok: 201},
		{name: "title", method: post, path: "/v1/tasks", body: `{"body":"work","repo":"app"}`, step: "ListGitHubAppKeysForRedaction", ok: 201},
		{name: "config lock", method: put, path: "/v1/workspace/config", body: "{document}", header: ifMatch, prepare: configDocument(false, false), step: "WithTaskSideEffectLock", ok: 200},
		{name: "config risk count", method: put, path: "/v1/workspace/config", body: "{document}", header: ifMatch, prepare: configDocument(true, false), step: "ListWorkspaceMembers", ok: 200},
		{name: "config write", method: put, path: "/v1/workspace/config", body: "{document}", header: ifMatch, prepare: configDocument(false, false), step: "UpdateWorkspaceConfig", ok: 200, refusals: []failureRefusal{missingConfig, {config.ErrVersionConflict, http.StatusPreconditionFailed, `{"error":"version_conflict","message":"workspace config changed; reload and retry"}` + "\n"}}},
		{name: "install", method: put, path: "/v1/workspace/config", body: "{document}", header: ifMatch, prepare: configDocument(false, true), step: "ListRepositoryInstallTasks", nth: 2, ok: 200},
		{name: "attach", method: put, path: "/v1/workspace/config", body: "{document}", header: ifMatch, prepare: configDocument(false, false), step: "ListRepositoryInstallTasks", ok: 200},
		{name: "install lock", method: post, path: "/v1/workspace/repositories/app/install", step: "WithTaskSideEffectLock", ok: 201},
		{name: "config read", method: get, path: "/v1/workspace/config", step: "WorkspaceConfig", ok: 200, refusals: []failureRefusal{missingConfig}},
		{name: "config install tasks", method: get, path: "/v1/workspace/config", step: "ListRepositoryInstallTasks", ok: 200},
		{name: "config risk policy", method: get, path: "/v1/workspace/config", prepare: riskPolicyConfig, step: "ListWorkspaceMembers", ok: 200},
		// Environments.
		{name: "environment create", method: post, path: "/v1/environments", body: `{"name":"Other"}`, step: "CreateEnvironment", ok: 201},
		{name: "environment patch", method: patch, path: "/v1/environments/{environment}", body: `{"timing_window_minutes":5}`, step: "UpdateEnvironment", ok: 200, refusals: []failureRefusal{{&store.EnvironmentNotFoundError{ID: "env-x"}, http.StatusNotFound, `{"environment_id":"env-x","error":"environment_not_found","message":` + matrixJSON((&store.EnvironmentNotFoundError{ID: "env-x"}).Error()) + "}\n"}}},
		{name: "environment policy", method: patch, path: "/v1/environments/{environment}/auto-fix", body: `{"auto_fix_enabled":true}`, step: "SetEnvironmentAutoFix", ok: 200},
		{name: "environment proposal", method: post, path: "/v1/environment-proposals", body: `{"request_id":"r1","kind":"issue_key","environment_id":"{environment}","payload":{"label":"other"}}`, step: "CreateEnvironmentProposal", ok: 201},
		{name: "environment proposals", method: get, path: "/v1/environment-proposals", step: "ListEnvironmentProposals", ok: 200},
		{name: "environment key", method: post, path: "/v1/environments/{environment}/keys", body: `{"label":"other"}`, step: "IssueEnvironmentKey", ok: 201},
		{name: "environment revoke", method: del, path: "/v1/environments/{environment}/keys/{key}", step: "RevokeEnvironmentKey", ok: 204},
		{name: "environment ignore", method: post, path: "/v1/environments/suggestions/ignore", body: `{"github_environment":"preview"}`, step: "IgnoreEnvironmentSuggestion", ok: 204},
		// Signals and reports of a watcher.
		{name: "signal key", as: "key", method: post, path: "/v1/feedback/signals", body: matrixSignalBody, step: "CheckEnvironmentKey", ok: 202, answer: credentialFailure, refusals: []failureRefusal{refusedKey}},
		{name: "signal", as: "key", method: post, path: "/v1/feedback/signals", body: matrixSignalBody, step: "RecordFeedbackSignal", ok: 202, refusals: []failureRefusal{refusedKey}},
		{name: "report key", as: "key", method: post, path: "/v1/feedback/reports", body: matrixReportBody, step: "CheckEnvironmentKey", ok: 202, refusals: []failureRefusal{refusedKey}},
		{name: "report preparation", as: "key", method: post, path: "/v1/feedback/reports", body: matrixReportBody, step: "ListGitHubAppKeysForRedaction", ok: 202},
		{name: "report repositories", as: "key", method: post, path: "/v1/feedback/reports", body: matrixReportBody, step: "CheckFeedbackReportRepositories", ok: 202},
		{name: "report write", as: "key", method: post, path: "/v1/feedback/reports", body: matrixReportBody, step: "RecordFeedbackReports", ok: 202, refusals: []failureRefusal{refusedKey, {store.ErrOpenReportLimit, http.StatusConflict, `{"error":"open_report_limit","message":"accepting the request would store new reports beyond the limit of 200 open reports in the environment"}` + "\n"}}},
		// Report reads and acts of people.
		{name: "list", method: get, path: "/v1/feedback-reports", step: "ListFeedbackReports", ok: 200},
		{name: "list fix status", method: get, path: "/v1/feedback-reports", prepare: fixedReport, step: "ListFeedbackMergedTasks", ok: 200},
		{name: "detail", method: get, path: matrixReportPath, step: "ReadFeedbackReport", ok: 200, refusals: []failureRefusal{missingReport}},
		{name: "detail fix status", method: get, path: matrixReportPath, prepare: fixedReport, step: "ListFeedbackMergedTasks", ok: 200},
		{name: "link", method: post, path: matrixReportPath + "/links", body: `{"crate_id":"{crate}"}`, step: "RecordFeedbackReportAct", ok: 200, refusals: []failureRefusal{missingReport, {store.ErrFeedbackReportClosed, http.StatusConflict, `{"error":"report_closed","message":"The report is closed. Reopen it first."}` + "\n"}}},
		{name: "unlink", method: del, path: matrixReportPath + "/links/{report_link}", prepare: linkedReport, step: "RecordFeedbackReportAct", ok: 200},
		{name: "close", method: post, path: matrixReportPath + "/close", body: `{"reason":"done"}`, step: "RecordFeedbackReportAct", ok: 200},
		{name: "reopen", method: post, path: matrixReportPath + "/reopen", prepare: closedReport, step: "RecordFeedbackReportAct", ok: 200},
		{name: "fix", method: put, path: matrixReportPath + "/fix-task", body: `{"task_id":"{task}"}`, step: "RecordFeedbackReportAct", ok: 200},
		{name: "committed fix", method: put, path: matrixReportPath + "/fix-task", body: `{"task_id":"{task}"}`, step: "ListFeedbackMergedTasks", ok: 200},
		// Reply links.
		{name: "reply link create", method: post, path: "/v1/crates/{crate}/reply-link", step: "CreateReplyLink", ok: 201},
		{name: "reply link revoke", method: del, path: "/v1/crates/{crate}/reply-link", step: "RevokeReplyLink", ok: 204},
		{name: "reply admission", as: "nobody", method: post, path: "/v1/reply/form", body: `{"link":"{reply}"}`, step: "ReplyLinkByDigest", ok: 200, class: true, refusals: []failureRefusal{{store.ErrNotFound, http.StatusNotFound, "404 page not found\n"}}},
		{name: "reply form", as: "nobody", method: post, path: "/v1/reply/form", body: `{"link":"{reply}"}`, step: "CrateNames", ok: 200, class: true},
		{name: "reply message", as: "nobody", method: post, path: "/v1/reply/messages", body: `{"link":"{reply}","type":"problem","text":"It broke"}`, step: "RecordReplyMessage", ok: 202, class: true, refusals: []failureRefusal{{store.ErrReplyLinkRevoked, http.StatusNotFound, "404 page not found\n"}, {store.ErrReplyMessageLimit, http.StatusTooManyRequests, `{"error":"too_many_requests","message":"` + replyLinkTooManyMessage + `"}` + "\n"}}},
		// Crates.
		{name: "crate list", method: get, path: "/v1/crates", step: "ListCrateWithBriefingsPage", ok: 200},
		{name: "crate create", method: post, path: "/v1/crates", body: `{"name":"Autumn"}`, step: "CreateCrate", ok: 201},
		{name: "crate patch", method: patch, path: "/v1/crates/{crate}", body: `{"name":"Autumn"}`, step: "UpdateCrate", ok: 200},
		{name: "crate get", method: get, path: "/v1/crates/{crate}", step: "GetCrate", ok: 200},
		{name: "crate insight", method: get, path: "/v1/crates/{crate}/insight", step: "ReadCrateInsightInputs", ok: 200},
		{name: "crate activity", method: get, path: "/v1/crates/{crate}/activity", step: "ListCrateActivity", ok: 200},
		{name: "crate join", method: put, path: "/v1/tasks/{task}/crate", body: `{"crate_id":"{crate}"}`, step: "JoinTaskCrate", ok: 200, refusals: []failureRefusal{missingTask}},
		{name: "crate leave", method: del, path: "/v1/tasks/{task}/crate", prepare: joinedCrate, step: "ClearTaskCrate", ok: 200, refusals: []failureRefusal{missingTask}},
		{name: "crate batch", method: post, path: "/v1/crates/{crate}/approve-plans", prepare: approvableCrate, step: "GetCrate", ok: 200},
		{name: "batch member", method: post, path: "/v1/crates/{crate}/approve-plans", prepare: approvableCrate, step: "approve plan", nth: 2, ok: 200, answer: `{"approved_task_ids":["plan-a"],"error":"internal_error","message":"internal server error","skipped_count":0,"task_id":"plan-b"}` + "\n"},
		// Tasks and the monitor.
		{name: "restart", method: post, path: "/v1/tasks/{task}/restart", body: `{"request_id":"again","reason":"stuck"}`, step: "StartOverTaskCommand", ok: 201, refusals: []failureRefusal{{store.ErrNotFound, http.StatusNotFound, `{"error":"not_found","message":"task not found"}` + "\n"}}},
		{name: "monitor observation", method: post, path: "/v1/monitor/observations", body: matrixObservation, step: "Observe", ok: 202},
		{name: "monitor intake", method: post, path: "/v1/monitor/observations", body: matrixObservation, step: "configuration", ok: 202},
	})
}

const matrixObservation = `{"repository":"app","kind":"direct_push","occurrence_id":"commit:abc","source_url":"https://github.com/org/app/commit/abc","commit_sha":"abc"}`

func viewerID(t *testing.T, f *failureFixture) {
	t.Helper()
	viewer, err := f.st.VerifyCredential(f.ctx, f.tokens[core.WorkspaceRoleViewer])
	if err != nil {
		t.Fatal(err)
	}
	f.vars["viewer"] = viewer.OwnerUserID
}

func pendingManifest(t *testing.T, f *failureFixture) {
	t.Helper()
	state, err := f.server.appStates.issue("alpha", f.session)
	if err != nil {
		t.Fatal(err)
	}
	f.vars["state"] = state
}

func linkedReport(t *testing.T, f *failureFixture) {
	t.Helper()
	f.act(t, store.FeedbackReportAct{Kind: store.FeedbackReportActLink, CrateID: f.vars["crate"]})
	links, err := f.st.ListFeedbackReportLinks(f.ctx, f.vars["report"])
	if err != nil || len(links) != 1 {
		t.Fatalf("links=%d err=%v", len(links), err)
	}
	f.vars["report_link"] = links[0].ID
}

func closedReport(t *testing.T, f *failureFixture) {
	f.act(t, store.FeedbackReportAct{Kind: store.FeedbackReportActClose, Reason: "done"})
}

// failurePermissionSites are the permission checks and the identity reads that
// logged the store's raw text, with one direct middleware for each class that no
// route of a server with a workspace registry reaches.
func failurePermissionSites() []failureSite {
	return []failureSite{
		{name: "self", method: http.MethodGet, path: "/v1/me", step: "VerifyCredential", ok: 200, answer: credentialFailure, refusals: []failureRefusal{{core.ErrInvalidCredential, http.StatusUnauthorized, "unauthorized\n"}}},
		{name: "self session", as: "session", method: http.MethodGet, path: "/v1/me", step: "VerifyDashboardSession", ok: 200, answer: credentialFailure, refusals: []failureRefusal{{core.ErrInvalidCredential, http.StatusUnauthorized, "unauthorized\n"}}},
		{name: "notifications", method: http.MethodGet, path: "/v1/me/notifications", step: "VerifyCredential", ok: 200, answer: credentialFailure, ownID: true},
		{name: "explicit", method: http.MethodGet, path: "/v1/crates", header: map[string]string{"X-Workspace-ID": "alpha"}, step: "AuthorizeWorkspace view_workspace", ok: 200},
		{name: "implicit", method: http.MethodGet, path: "/v1/crates", step: "ListWorkspacesForUser", ok: 200},
		{name: "capability", method: http.MethodGet, path: "/v1/workspaces/alpha/invitations", step: "AuthorizeWorkspace manage_membership", ok: 200},
		{name: "scoped", method: http.MethodPost, path: "/v1/crates", body: `{"name":"Autumn"}`, step: "AuthorizeWorkspace create_tasks", ok: 201},
		{name: "deployment", as: "owner", method: http.MethodPost, path: "/v1/probe", guard: func(s *Server) func(http.Handler) http.Handler {
			return s.requireMutationCapability(core.CapabilityManageWorkspace)
		}, step: "AuthorizeDeployment manage_workspace", prepare: ownerOperates, ok: 204},
		{name: "optional", method: http.MethodGet, path: "/v1/me?workspace_id=alpha", step: "AuthorizeWorkspace view_workspace", ok: 200},
		{name: "caller", method: http.MethodGet, path: "/v1/me", step: "GetCallerIdentity", ok: 200, refusals: []failureRefusal{{store.ErrNotFound, http.StatusNotFound, "caller identity unavailable\n"}}},
		{name: "creation", method: http.MethodGet, path: "/v1/me", step: "AuthorizeInstanceAdministration", ok: 200},
		{name: "creation right", as: "session", method: http.MethodPut, path: "/v1/me", body: `{"display_name":"New"}`, step: "AuthorizeInstanceAdministration", ok: 200},
		{name: "update", as: "session", method: http.MethodPut, path: "/v1/me", body: `{"display_name":"New"}`, step: "SetOwnDisplayName", ok: 200, answer: "could not update profile\n", refusals: []failureRefusal{{store.ErrNotFound, http.StatusUnauthorized, "session unavailable\n"}}},
		{name: "workspaces", method: http.MethodGet, path: "/v1/workspaces", step: "ListWorkspacesForUser", ok: 200},
		{name: "members", method: http.MethodGet, path: "/v1/workspaces/alpha/members", step: "ListWorkspaceMembers", ok: 200},
		{name: "invitations", method: http.MethodGet, path: "/v1/workspaces/alpha/invitations", step: "ListWorkspaceInvitations", ok: 200},
		{name: "create", method: http.MethodPost, path: "/v1/workspaces", body: `{"id":"gamma","name":"Gamma"}`, step: "CreateWorkspace", ok: 201, refusals: []failureRefusal{{store.ErrWorkspaceConflict, http.StatusConflict, `{"error":"workspace_conflict","message":"workspace could not be created"}` + "\n"}}},
	}
}

// ownerOperates gives the owner a role, because the deployment check asks for an
// operator role somewhere.
func ownerOperates(t *testing.T, f *failureFixture) {
	t.Helper()
	ctx := store.WithActor(store.WithCredential(f.ctx, core.AuthenticatedCredential{ID: "owner", OwnerUserID: "usr_owner", Kind: core.CredentialUser}), store.Actor{ID: "user:usr_owner", Role: core.ActorUser})
	if _, err := f.st.GrantWorkspaceRole(ctx, "owner@example.test", "alpha", core.WorkspaceRoleOperator); err != nil {
		t.Fatal(err)
	}
}

// TestStoreFailureAdmissionMatrix covers the credential checks of each class,
// the account and token routes, and the webhook receiver. A failed check never
// admits: the row's trace ends at the check, and the control's goes on to the
// handler.
func TestStoreFailureAdmissionMatrix(t *testing.T) {
	const post, get, del = http.MethodPost, http.MethodGet, http.MethodDelete
	invalid := failureRefusal{core.ErrInvalidCredential, http.StatusUnauthorized, "unauthorized\n"}
	webhook := "/v1/github/webhook/alpha"
	installation := string(installationMessage("created", 12, appProofAppID, "org", ""))
	internal := appCode("internal_error")
	runFailureSites(t, []failureSite{
		{name: "workspace", method: get, path: "/v1/crates", step: "VerifyCredential", ok: 200, answer: credentialFailure, refusals: []failureRefusal{invalid}},
		{name: "workspace session", as: "session", method: get, path: "/v1/crates", step: "VerifyDashboardSession", ok: 200, answer: credentialFailure, refusals: []failureRefusal{invalid}},
		{name: "admin", as: "owner", method: post, path: "/v1/users", body: `{"email":"new@example.test","display_name":"New"}`, step: "VerifyCredential", ok: 200, refusals: []failureRefusal{invalid}},
		{name: "mutation", as: "owner", method: post, path: "/v1/probe", prepare: ownerOperates, guard: func(s *Server) func(http.Handler) http.Handler {
			return s.requireMutationCapability(core.CapabilityManageWorkspace)
		}, step: "VerifyCredential", ok: 204, answer: credentialFailure, refusals: []failureRefusal{invalid}},
		{name: "MCP HTTP", method: get, path: "/v1/probe", guard: func(s *Server) func(http.Handler) http.Handler { return s.requireMCPAuth }, step: "VerifyCredential", ok: 204, answer: credentialFailure, refusals: []failureRefusal{invalid}},
		{name: "bearer", method: get, path: "/v1/probe", guard: func(s *Server) func(http.Handler) http.Handler { return s.requireUserBearerAuth }, step: "VerifyCredential", ok: 204, answer: credentialFailure, refusals: []failureRefusal{invalid}},
		{name: "changes", method: post, path: "/v1/probe", guard: func(s *Server) func(http.Handler) http.Handler { return s.requireTaskRequestChangesAuth }, step: "VerifyCredential", ok: 204, answer: credentialFailure, refusals: []failureRefusal{invalid}},
		{name: "instance permission", as: "owner", method: post, path: "/v1/users", body: `{"email":"new@example.test","display_name":"New"}`, step: "AuthorizeInstanceAdministration", ok: 200},
		{name: "creation owner check", method: post, path: "/v1/workspaces", body: `{"id":"gamma","name":"Gamma"}`, step: "AuthorizeInstanceAdministration", ok: 201},
		{name: "creation operator check", method: post, path: "/v1/workspaces", body: `{"id":"gamma","name":"Gamma"}`, step: "AuthorizeDeployment manage_workspace", ok: 201},
		{name: "provision", as: "owner", method: post, path: "/v1/users", body: `{"email":"new@example.test","display_name":"New"}`, step: "ProvisionIdentityUser", ok: 200, refusals: []failureRefusal{{store.ErrLastWorkspaceOperator, http.StatusOK, `{"accepted":true}` + "\n"}}},
		{name: "revoke", method: del, path: "/v1/workspaces/alpha/invitations/invited@example.test", prepare: invitedLink, step: "RevokeWorkspaceInvitation", ok: 204, refusals: []failureRefusal{{store.ErrNotFound, http.StatusNotFound, workspaceHidden}}},
		{name: "token list", method: get, path: "/v1/tokens", step: "ListOwnPersonalAccessTokens", ok: 200},
		{name: "token issue", method: post, path: "/v1/tokens", body: `{"label":"laptop"}`, step: "IssueOwnPersonalAccessToken", ok: 201, refusals: []failureRefusal{{store.ErrNotFound, http.StatusNotFound, "not found\n"}}},
		{name: "token revoke", method: del, path: "/v1/tokens/{token}", prepare: ownToken, step: "RevokeOwnPersonalAccessToken", ok: 204, refusals: []failureRefusal{{store.ErrNotFound, http.StatusNotFound, "personal access token not found\n"}}},
		{name: "password", as: "nobody", method: post, path: "/v1/sign-in/password", body: `{"email":"operator@example.test","password":"` + matrixPassword + `"}`, prepare: ownPassword, step: "SignInWithPassword", ok: 200, refusals: []failureRefusal{{core.ErrInvalidCredential, http.StatusUnauthorized, passwordSignInRefusal + "\n"}}},
		{name: "password change", as: "session", method: post, path: "/v1/password", body: `{"new_password":"` + matrixPassword + `"}`, step: "SetOwnPassword", ok: 204, answer: "could not update password\n", refusals: []failureRefusal{{store.ErrInvalidCurrentPassword, http.StatusUnauthorized, "current password is incorrect\n"}, {core.ErrInvalidCredential, http.StatusUnauthorized, "session unavailable\n"}}},
		{name: "webhook secret", as: "nobody", method: post, path: webhook, body: "{}", header: webhookDelivery("push", "{}"), prepare: connectApp, step: "GetWorkspaceGitHubWebhookSecretForUse", ok: 202, answer: internal, refusals: []failureRefusal{{store.ErrNotFound, http.StatusUnauthorized, appCode("invalid_signature")}}},
		{name: "webhook record", as: "nobody", method: post, path: webhook, body: "{}", header: webhookDelivery("push", "{}"), prepare: connectApp, step: "RecordGitHubWebhookDelivery", ok: 202, answer: internal},
		{name: "webhook connection", as: "nobody", method: post, path: webhook, body: installation, header: webhookDelivery("installation", installation), prepare: connectApp, step: "GetWorkspaceGitHubAppStatus", after: []string{"GetWorkspaceGitHubWebhookSecretForUse"}, ok: 202, answer: internal},
		{name: "webhook facts", as: "nobody", method: post, path: webhook, body: installation, header: webhookDelivery("installation", installation), prepare: connectApp, step: "RecordGitHubInstallationFacts", after: []string{"ForgetGitHubWebhookDelivery"}, ok: 202, answer: internal},
	})
}

const matrixPassword = "matrix password one"

func ownToken(t *testing.T, f *failureFixture) {
	t.Helper()
	response := f.do(f.manager(), http.MethodPost, "/v1/tokens", `{"label":"old"}`)
	var issued struct {
		ID string `json:"id"`
	}
	decodeEnvironmentBody(t, response, &issued)
	if response.Code != http.StatusCreated || issued.ID == "" {
		t.Fatalf("token: status=%d", response.Code)
	}
	f.vars["token"] = issued.ID
}

func ownPassword(t *testing.T, f *failureFixture) {
	t.Helper()
	session, err := f.st.VerifyDashboardSession(f.ctx, f.session)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.SetOwnPassword(f.ctx, session.OwnerUserID, session.ID, "", matrixPassword); err != nil {
		t.Fatal(err)
	}
}

// failAt makes the next requests fail at step. A nil error ends that.
func (f *failureFixture) failAt(step string, err error) {
	f.faults.step, f.faults.nth, f.faults.err = step, 1, err
}

// TestStoreFailureKeepsTheSessionCookie: a failed redemption sets no cookie and
// leaves the link usable. A failed sign-out neither sets nor clears the cookie,
// also when the same request moved the session's expiry, and the session still
// works. The same requests then set and clear the cookie, and another route
// still sends the cookie of a moved expiry.
func TestStoreFailureKeepsTheSessionCookie(t *testing.T) {
	f := newFailureFixture(t)
	invitedLink(t, f)
	redeem := failureSite{as: "nobody", method: http.MethodPost, path: "/v1/sign-in/redeem", body: `{"token":"{link}"}`}
	signOut := failureSite{as: "session", method: http.MethodPost, path: "/v1/sign-out"}
	me := failureSite{as: "session", method: http.MethodGet, path: "/v1/me"}
	cookies := func(response *httptest.ResponseRecorder) []*http.Cookie {
		var found []*http.Cookie
		for _, cookie := range response.Result().Cookies() {
			if cookie.Name == dashboardSessionCookie {
				found = append(found, cookie)
			}
		}
		return found
	}
	failure := errors.New(failingStoreDriverText)

	f.failAt("RedeemSignInLink", failure)
	response := f.send(redeem)
	requireGenericStoreFailure(t, "failed redemption", response)
	if len(cookies(response)) != 0 {
		t.Fatal("a failed redemption set a session cookie")
	}
	f.failAt("", nil)
	response = f.send(redeem)
	if got := cookies(response); response.Code != http.StatusOK || len(got) != 1 || got[0].Value == "" || got[0].MaxAge <= 0 {
		t.Fatalf("redemption after the failure: status=%d cookies=%d", response.Code, len(got))
	}

	f.faults.refresh = true
	if got := cookies(f.send(me)); len(got) != 1 || got[0].Value != f.session {
		t.Fatalf("a moved expiry sent %d cookies on another route, want the session's", len(got))
	}
	f.failAt("RevokeDashboardSession", failure)
	response = f.send(signOut)
	requireGenericStoreFailure(t, "failed sign-out", response)
	if len(cookies(response)) != 0 {
		t.Fatal("a failed sign-out changed the session cookie")
	}
	f.failAt("", nil)
	if response = f.send(me); response.Code != http.StatusOK {
		t.Fatalf("the session after a failed sign-out: status=%d", response.Code)
	}
	response = f.send(signOut)
	if got := cookies(response); response.Code != http.StatusNoContent || len(got) != 1 || got[0].Value != "" || got[0].MaxAge >= 0 {
		t.Fatalf("sign-out: status=%d cookies=%d, want one that clears", response.Code, len(got))
	}
	if response = f.send(me); response.Code != http.StatusUnauthorized {
		t.Fatalf("the session after the sign-out: status=%d", response.Code)
	}
}

// TestGrantRefusalsNameTheirField: each input that the store refuses answers 422
// with its own field and a fixed message. A field this server does not know is a
// failure, not advice for the caller.
func TestGrantRefusalsNameTheirField(t *testing.T) {
	grant := failureSite{method: http.MethodPost, path: "/v1/workspaces/alpha/members", body: `{"email":"viewer@example.test","role":"viewer"}`}
	refused := func(field, message string) string {
		return `{"error":"validation_failed","fields":[{"field":"` + field + `","message":"` + message + `"}]}` + "\n"
	}
	f := newFailureFixture(t)
	for _, tc := range []struct{ body, field, message string }{
		{`{"email":"not an address","role":"captain"}`, "email", "email must be a valid normalized address"},
		{`{"email":"viewer@example.test","role":"captain"}`, "role", "role must be viewer, executor, contributor, maintainer, or operator"},
	} {
		site := grant
		site.body = tc.body
		if response := f.send(site); response.Code != http.StatusUnprocessableEntity || response.Body.String() != refused(tc.field, tc.message) {
			t.Fatalf("%s: status=%d body=%s", tc.field, response.Code, response.Body)
		}
	}
	for _, tc := range []struct{ field, message string }{
		{store.GrantInputActor, "an actor is required"},
		{store.GrantInputCredential, "authenticated user credential is required"},
	} {
		f.failAt("GrantWorkspaceRole", fmt.Errorf("%s: %w", failingStoreDriverText, &store.GrantInputError{Field: tc.field}))
		if response := f.send(grant); response.Code != http.StatusUnprocessableEntity || response.Body.String() != refused(tc.field, tc.message) {
			t.Fatalf("%s: status=%d body=%s", tc.field, response.Code, response.Body)
		}
	}
	f.failAt("GrantWorkspaceRole", &store.GrantInputError{Field: "color"})
	requireGenericStoreFailure(t, "unknown field", f.send(grant))
	f.failAt("", nil)
	if response := f.send(grant); response.Code != http.StatusCreated {
		t.Fatalf("grant: status=%d body=%s", response.Code, response.Body)
	}
}

// TestAppStatusTellsAMissingAppFromAFailure: a workspace with no App, and one
// whose App went away between the two reads, answer as not connected. A refusal
// of GitHub keeps its 403. None of the three logs a store failure, and only the
// last asks GitHub.
func TestAppStatusTellsAMissingAppFromAFailure(t *testing.T) {
	status := failureSite{as: "session", method: http.MethodGet, path: matrixAppPath}
	disconnected := func(t *testing.T, f *failureFixture) {
		t.Helper()
		response := f.send(status)
		var view struct {
			Connected bool   `json:"connected"`
			Slug      string `json:"app_slug"`
			Install   string `json:"installation_url"`
		}
		decodeEnvironmentBody(t, response, &view)
		if response.Code != http.StatusOK || view.Connected || view.Slug != "" || view.Install != "" {
			t.Fatalf("status=%d body=%s, want not connected", response.Code, response.Body)
		}
		if trace := f.faults.take(); slices.ContainsFunc(trace, func(step string) bool { return strings.HasPrefix(step, "GitHub ") }) {
			t.Fatalf("a missing App asked GitHub: %q", trace)
		}
	}
	captured := captureStandardLog(t)
	disconnected(t, newFailureFixture(t))
	f := newFailureFixture(t)
	connectApp(t, f)
	f.failAt("GetWorkspaceGitHubAppForUse", store.ErrNotFound)
	disconnected(t, f)
	f = newFailureFixture(t)
	connectApp(t, f)
	if _, err := f.st.RecordWorkspaceGitHubAppInstallation(f.ctx, "alpha", appProofAppID, 99, "org"); err != nil {
		t.Fatal(err)
	}
	response := f.send(status)
	if response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), `"error":"github_app_permission"`) {
		t.Fatalf("refused token: status=%d body=%s", response.Code, response.Body)
	}
	if trace := f.faults.take(); !slices.Contains(trace, "GitHub /app/installations/99/access_tokens") {
		t.Fatalf("the refusal did not come from GitHub: %q", trace)
	}
	if strings.Contains(captured.String(), "store failure") {
		t.Fatalf("log=%q, want no store failure", captured.String())
	}
}

// TestMonitorObservationRefusals: the route names what is wrong with an
// observation and stores nothing. The status tells bad input, a repository or a
// requirement that the workspace does not hold, and a monitor that is off apart.
func TestMonitorObservationRefusals(t *testing.T) {
	f := newFailureFixture(t)
	observe := failureSite{method: http.MethodPost, path: "/v1/monitor/observations", body: matrixObservation}
	for _, tc := range []struct {
		name, body string
		off        bool
		status     int
		answer     string
	}{
		{"input", strings.Replace(matrixObservation, "commit:abc", "", 1), false, http.StatusBadRequest, "observe signal: repository, supported kind, occurrence_id, and source_url are required\n"},
		{"scope", strings.Replace(matrixObservation, `"app"`, `"other"`, 1), false, http.StatusUnprocessableEntity, `observe signal: repository "other" is outside configured monitor scope` + "\n"},
		{"requirement", strings.Replace(matrixObservation, `{`, `{"requirement_id":"req-x",`, 1), false, http.StatusUnprocessableEntity, "observe signal: unknown monitor requirement_id: req-x\n"},
		{"disabled", matrixObservation, true, http.StatusConflict, "observe signal: monitor is disabled for this workspace\n"},
	} {
		captured := captureStandardLog(t)
		site := observe
		site.body, f.server.Monitor.Enabled = tc.body, !tc.off
		response := f.send(site)
		if response.Code != tc.status || response.Body.String() != tc.answer {
			t.Fatalf("%s: status=%d body=%q, want %d %q", tc.name, response.Code, response.Body, tc.status, tc.answer)
		}
		if trace := f.faults.take(); slices.Contains(trace, "Observe") || strings.Contains(captured.String(), "store failure") {
			t.Fatalf("%s: trace=%q log=%q, want no write and no failure", tc.name, trace, captured.String())
		}
	}
	f.server.Monitor.Enabled = true
	if response := f.send(observe); response.Code != http.StatusAccepted || !slices.Contains(f.faults.take(), "Observe") {
		t.Fatalf("observation: status=%d body=%s", response.Code, response.Body)
	}
}

// TestWebhookLogsBothFailedWrites: when the installation values cannot be stored
// and the receipt cannot be taken back either, the request logs each failure
// once and still answers one error.
func TestWebhookLogsBothFailedWrites(t *testing.T) {
	f := newFailureFixture(t)
	connectApp(t, f)
	body := string(installationMessage("created", 12, appProofAppID, "org", ""))
	captured := captureStandardLog(t)
	f.failAt("RecordGitHubInstallationFacts", errors.New(failingStoreDriverText))
	f.faults.alsoStep = "ForgetGitHubWebhookDelivery"
	response := f.send(failureSite{as: "nobody", method: http.MethodPost, path: "/v1/github/webhook/alpha", body: body, header: webhookDelivery("installation", body), ordinaryID: true})
	if response.Code != http.StatusInternalServerError || response.Body.String() != appCode("internal_error") {
		t.Fatalf("status=%d body=%s", response.Code, response.Body)
	}
	logged := captured.String()
	if strings.Contains(logged, failingStoreCredential) || strings.Contains(logged, appProofSecret) {
		t.Fatalf("the log holds a credential: %q", logged)
	}
	for _, step := range []string{"record installation values", "forget delivery"} {
		if line := `request_id="` + failureRequestID + `" workspace="alpha" delivery="` + matrixDelivery + `" event="installation" step="` + step + `"`; strings.Count(logged, line) != 1 {
			t.Fatalf("%s: log=%q, want one line", step, logged)
		}
	}
	if strings.Count(logged, failureMarker) != 2 {
		t.Fatalf("log=%q, want one line for each failure", logged)
	}
}

// unsafeWebhookValue has the shape of a credential and also the characters of a
// workspace ID, so only the redactor can tell it from one.
const unsafeWebhookValue = "sk-abcdefghijklmnop0123456789"

// TestWebhookFailureLinesKeepOnlyKnownForms: the workspace of the path and the
// two headers reach a failure line only in the form that their values really
// have. Each failed step is reached with credentials in every value it can
// carry, and with a normal delivery, whose three values stay.
func TestWebhookFailureLinesKeepOnlyKnownForms(t *testing.T) {
	push := "{}"
	installation := string(installationMessage("created", 12, appProofAppID, "org", ""))
	const unsafeHeader = failingStoreCredential
	for _, tc := range []struct {
		name, step, line, event string
		// delivered marks a step behind the signature check, whose line names the
		// delivery and the event.
		delivered bool
	}{
		{"secret", "GetWorkspaceGitHubWebhookSecretForUse", "read webhook secret", "push", false},
		{"connection", "GetWorkspaceGitHubAppStatus", "read App connection", "installation", true},
		{"record", "RecordGitHubWebhookDelivery", "record delivery", "push", true},
		{"facts", "RecordGitHubInstallationFacts", "record installation values", "installation", true},
		{"forget", "RecordGitHubInstallationFacts", "forget delivery", "installation", true},
	} {
		for _, unsafe := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/unsafe=%t", tc.name, unsafe), func(t *testing.T) {
				f := newFailureFixture(t)
				workspace, delivery, event, body := "alpha", matrixDelivery, tc.event, push
				if event == "installation" {
					body = installation
				}
				if unsafe {
					workspace, delivery = unsafeWebhookValue, unsafeHeader
					// The steps of an installation message need its own event.
					if event == "push" {
						event = unsafeHeader
					}
				}
				ctx := store.WithWorkspace(f.ctx, workspace)
				if unsafe {
					if _, err := f.st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace}); err != nil {
						t.Fatal(err)
					}
				}
				connectAppIn(t, f, ctx, workspace)
				captured := captureStandardLog(t)
				f.failAt(tc.step, errors.New("the store is away"))
				if tc.name == "forget" {
					f.faults.alsoStep = "ForgetGitHubWebhookDelivery"
				}
				header := webhookDelivery(event, body)
				header["X-GitHub-Delivery"] = delivery
				response := f.send(failureSite{as: "nobody", method: http.MethodPost, path: "/v1/github/webhook/" + workspace, body: body, header: header, ordinaryID: true})
				if response.Code != http.StatusInternalServerError || response.Body.String() != appCode("internal_error") {
					t.Fatalf("status=%d body=%s", response.Code, response.Body)
				}
				wantWorkspace, wantDelivery, wantEvent := workspace, delivery, event
				if unsafe {
					wantWorkspace, wantDelivery = "withheld", "withheld"
					if event != "installation" {
						wantEvent = "withheld"
					}
				}
				if !tc.delivered {
					wantDelivery, wantEvent = "", ""
				}
				want := fmt.Sprintf("GitHub webhook: request_id=%q workspace=%q delivery=%q event=%q step=%q error=%q", failureRequestID, wantWorkspace, wantDelivery, wantEvent, tc.line, "the store is away")
				logged := captured.String()
				if strings.Count(logged, want) != 1 {
					t.Fatalf("log=%q, want one line %q", logged, want)
				}
				if strings.Contains(logged, unsafeWebhookValue) || strings.Contains(logged, unsafeHeader) {
					t.Fatalf("the log holds a credential of the request: %q", logged)
				}
			})
		}
	}
}

// TestFailureLinesRedactThePath: a credential in a path segment stays out of the
// line of a failed handler and of a failed credential check, and a long path is
// cut. An ordinary path stays as it is, and the query never shows.
func TestFailureLinesRedactThePath(t *testing.T) {
	for _, step := range []string{"GetCrate", "VerifyCredential"} {
		for name, segment := range map[string]string{"ordinary": "crate-261221-abc123", "credential": failingStoreCredential, "long": strings.Repeat("a", 2*errorLogLimit)} {
			t.Run(step+"/"+name, func(t *testing.T) {
				f := newFailureFixture(t)
				captured := captureStandardLog(t)
				f.failAt(step, errors.New("the store is away"))
				response := f.send(failureSite{method: http.MethodGet, path: "/v1/crates/" + segment + "?workspace_id=alpha", ordinaryID: true})
				if response.Code != http.StatusInternalServerError {
					t.Fatalf("status=%d", response.Code)
				}
				want := "/v1/crates/" + segment
				switch name {
				case "credential":
					want = "/v1/crates/[REDACTED:pattern]"
				case "long":
					want = want[:errorLogLimit]
				}
				line := fmt.Sprintf("request_id=%q method=GET path=%q error=%q", failureRequestID, want, "the store is away")
				if logged := captured.String(); strings.Count(logged, line) != 1 || strings.Contains(logged, failingStoreCredential) || strings.Contains(logged, "workspace_id") {
					t.Fatalf("log=%.600q, want one line with %.200q", logged, line)
				}
			})
		}
	}
}

// TestRestartNamesTheLoggedRequest: the ID that a failed restart answers is the
// one its log line holds, for an ordinary ID and for the replacement of one that
// holds a credential.
func TestRestartNamesTheLoggedRequest(t *testing.T) {
	for _, ordinary := range []bool{true, false} {
		f := newFailureFixture(t)
		captured := captureStandardLog(t)
		f.failAt("StartOverTaskCommand", errors.New(failingStoreDriverText))
		response := f.send(failureSite{method: http.MethodPost, path: "/v1/tasks/{task}/restart", body: `{"request_id":"again","reason":"stuck"}`, ordinaryID: ordinary})
		requireGenericStoreFailure(t, "restart", response)
		requireNoFailureTrace(t, "restart", response)
		answered := response.Header().Get("X-Request-Id")
		if ordinary != (answered == failureRequestID) || ordinary == replacedRequestID.MatchString(answered) {
			t.Fatalf("ordinary=%t: the answer names request %q", ordinary, answered)
		}
		if logged := captured.String(); strings.Count(logged, `request_id="`+answered+`"`) != 1 || strings.Contains(logged, unsafeRequestID) {
			t.Fatalf("ordinary=%t: log=%q, want one line for request %q", ordinary, logged, answered)
		}
	}
}

// TestOtherLinesReplaceTheRequestID covers the lines that belong to no failed
// store call: an install task that intake could not make, a merge readiness that
// GitHub did not give, and a plan revision gate that cannot be read.
func TestOtherLinesReplaceTheRequestID(t *testing.T) {
	for _, tc := range []struct {
		line    string
		site    failureSite
		status  int
		prepare func(*testing.T, *failureFixture)
	}{
		{"httpapi: repository install task not filed:", failureSite{method: http.MethodPut, path: "/v1/workspace/config", body: "{document}", header: map[string]string{"If-Match": "1"}}, http.StatusServiceUnavailable, func(t *testing.T, f *failureFixture) {
			configDocument(false, true)(t, f)
			f.server.GenerateTaskTitle = nil
		}},
		{"httpapi: task detail merge readiness:", failureSite{method: http.MethodGet, path: "/v1/tasks/gate-task/activity"}, http.StatusOK, func(t *testing.T, f *failureFixture) {
			gateTask(t, f, core.GateKindMergeApproval)
			f.server.OnMergeReadiness = func(context.Context, core.Task) (dispatch.MergeReadiness, error) {
				return dispatch.MergeReadiness{}, errors.New("GitHub gave no answer")
			}
		}},
		{"httpapi: redispatch refused at unreadable plan-revision gate:", failureSite{method: http.MethodPost, path: "/v1/tasks/gate-task/redispatch"}, http.StatusConflict, func(t *testing.T, f *failureFixture) {
			gateTask(t, f, core.GateKindPlanRevision)
			if err := f.st.AppendEvent(f.ctx, core.Event{TaskID: "gate-task", Kind: "task.state_changed", At: time.Now().UTC(), Payload: json.RawMessage(`{"command":7}`)}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.line, func(t *testing.T) {
			f := newFailureFixture(t)
			tc.prepare(t, f)
			captured := captureStandardLog(t)
			response := f.send(tc.site)
			if response.Code != tc.status {
				t.Fatalf("status=%d body=%s, want %d", response.Code, response.Body, tc.status)
			}
			logged := captured.String()
			if strings.Contains(logged, unsafeRequestID) || strings.Count(logged, tc.line) != 1 {
				t.Fatalf("log=%q, want one line and no caller text", logged)
			}
			_, rest, _ := strings.Cut(logged, tc.line)
			if found := loggedID.FindStringSubmatch(rest); found == nil || !replacedRequestID.MatchString(found[1]) {
				t.Fatalf("log=%q, want the replacement of the request ID", logged)
			}
		})
	}
}

func gateTask(t *testing.T, f *failureFixture, gate core.GateKind) {
	t.Helper()
	task := core.Task{ID: "gate-task", Workspace: "alpha", Repo: "app", Title: "Gate", Body: "Gate.", State: core.TaskAwaiting, GateKind: gate, BaseBranch: "main", Branch: "conveyor/gate-task", CreatedAt: time.Now().UTC()}
	if err := f.st.CreateTask(f.ctx, task); err != nil {
		t.Fatal(err)
	}
}

// httpIDPathCredential is the credential that a request names in its path. It
// differs from the one in its request ID and from the one in a store's error, so
// a check can tell which of the three a line let through.
const httpIDPathCredential = "ghp_pathpathpathpathpathpathpathpath0123"

// httpIDServerForm is an ID in the form that the request ID middleware makes.
var httpIDServerForm = regexp.MustCompile(`^` + notificationServerIDPattern + `$`)

// httpIDUnsafe are IDs that no line and no answer may hold: a credential, text
// outside the characters of an ordinary ID, and an ID that is too long.
var httpIDUnsafe = map[string]string{"credential": unsafeRequestID, "space": "request 1", "long": strings.Repeat("a", 129)}

// httpIDOrdinary are the IDs of the command line, of a browser and of another
// server, which stay as they are.
var httpIDOrdinary = map[string]string{"command line": "0123456789abcdef0123456789abcdef", "browser": "5f0c6a52-7c1e-4b57-9d0c-2f6a3b8e1d47", "server": "host/abc-000042"}

// httpIDCause is failingStoreDriverText as a log line may carry it.
func httpIDCause() string { return redactedLogText(failingStoreDriverText) }

// requireNoHTTPID fails when text holds the caller's ID as it was sent or as a
// log line, a JSON answer or a URL would escape it.
func requireNoHTTPID(t *testing.T, where, text, sent string) {
	t.Helper()
	quoted := fmt.Sprintf("%q", sent)
	for _, form := range []string{sent, quoted[1 : len(quoted)-1], url.QueryEscape(sent), url.PathEscape(sent)} {
		if strings.Contains(text, form) {
			t.Fatalf("%s holds the request ID that the caller sent: %q", where, text)
		}
	}
}

// httpIDRoute is one route whose log lines or answer name the request.
type httpIDRoute struct {
	name string
	// build makes a fresh server and one request that meets the failure. reached
	// proves afterwards that the request took the branch under test.
	build  func(*testing.T) (handler http.Handler, request *http.Request, reached func(*testing.T))
	status int
	// body is the whole answer to the request with the logged ID.
	body func(id string) string
	// lines are all lines of the request except the access line, in order.
	lines func(id string) []string
	// echo marks an answer that names the request in its header.
	echo bool
}

func fixedBody(body string) func(string) string { return func(string) string { return body } }

// mcpErrorAnswer is the whole answer of a tool call that failed with text.
func mcpErrorAnswer(text string) string {
	recorder := httptest.NewRecorder()
	writeRPC(recorder, rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("1"), Result: map[string]any{"content": []map[string]string{{"type": "text", "text": text}}, "isError": true}})
	return recorder.Body.String()
}

// httpIDAnswer is what one request of a route logged and answered.
type httpIDAnswer struct {
	request  *http.Request
	response *httptest.ResponseRecorder
	logged   string
}

// send serves the route's request on a fresh server with sent as the caller's
// request ID, or without one when sent is empty. With pastLogger, everything
// behind the access logger sees the ID that the router made of the header, so
// only the line's own check can replace it.
func (route httpIDRoute) send(t *testing.T, sent string, pastLogger bool) httpIDAnswer {
	t.Helper()
	handler, request, reached := route.build(t)
	request.Header.Del("X-Request-Id")
	if sent != "" {
		request.Header.Set("X-Request-Id", sent)
	}
	captured := captureOAuthLogs(t)
	if pastLogger {
		logger := middleware.DefaultLogger
		middleware.DefaultLogger = func(next http.Handler) http.Handler {
			return logger(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), middleware.RequestIDKey, sent)))
			}))
		}
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if reached != nil {
		reached(t)
	}
	return httpIDAnswer{request: request, response: response, logged: captured.String()}
}

// check requires the route's own answer, then one access line, then the
// route's failure lines, then the echoed ID, all with the same ID: want when it
// is given, and otherwise an ID that the server made. control is the answer to
// an ordinary ID, whose headers do not change.
func (route httpIDRoute) check(t *testing.T, got httpIDAnswer, sent, want string, control http.Header) {
	t.Helper()
	access := regexp.MustCompile(`(?m)^\[(.*)\] "` + regexp.QuoteMeta(got.request.Method+" http://example.com"+got.request.RequestURI+" HTTP/1.1") + `" from 192\.0\.2\.1:1234 - ` + fmt.Sprintf("%d %dB in ", route.status, got.response.Body.Len()) + `\S+\n`)
	lines := access.FindAllStringSubmatch(got.logged, -1)
	id := want
	if id == "" && len(lines) == 1 {
		id = lines[0][1]
	}
	if got.response.Code != route.status || got.response.Body.String() != route.body(id) {
		t.Fatalf("status=%d body=%q, want %d %q", got.response.Code, got.response.Body, route.status, route.body(id))
	}
	if len(lines) != 1 || lines[0][1] != id || want == "" && !httpIDServerForm.MatchString(id) {
		t.Fatalf("log=%q, want one access line with the ID %q", got.logged, id)
	}
	rest := strings.TrimSuffix(access.ReplaceAllString(got.logged, ""), "\n")
	expected := ""
	if route.lines != nil {
		expected = strings.Join(route.lines(id), "\n")
	}
	if rest != expected {
		t.Fatalf("failure lines=%q, want %q", rest, expected)
	}
	if echoed := got.response.Header().Get("X-Request-Id"); route.echo && echoed != id || !route.echo && echoed != "" {
		t.Fatalf("the answer names request %q, want %q (echo=%t)", echoed, id, route.echo)
	}
	if headers := httpIDStableHeader(got.response.Header()); headers != httpIDStableHeader(control) {
		t.Fatalf("headers=%s, want %s", headers, httpIDStableHeader(control))
	}
	if sent != "" && sent != id {
		requireNoHTTPID(t, "the log", got.logged, sent)
		requireNoHTTPID(t, "the answer", fmt.Sprint(got.response.Header())+got.response.Body.String(), sent)
	}
	for _, credential := range []string{failingStoreCredential, httpIDPathCredential} {
		if strings.Contains(rest, credential) || strings.Contains(fmt.Sprint(got.response.Header())+got.response.Body.String(), credential) {
			t.Fatalf("a failure line or the answer holds a credential: log=%q body=%q", rest, got.response.Body)
		}
	}
}

// httpIDStableHeader leaves out the timing, which differs for every request, and
// the echoed ID, which has a check of its own.
func httpIDStableHeader(header http.Header) string {
	header = header.Clone()
	header.Del("Server-Timing")
	header.Del("X-Request-Id")
	return fmt.Sprint(header)
}

// httpIDCompanions fails the act that names a connection in its path.
type httpIDCompanions struct{ store.CompanionStore }

func (httpIDCompanions) RevokeCompanionConnection(context.Context, string, string) (store.CompanionConnection, error) {
	return store.CompanionConnection{}, errors.New(failingStoreDriverText)
}

// httpIDForum fails the act that names a thread in its path.
type httpIDForum struct{ store.ForumStore }

func (httpIDForum) AdvanceForumReadCursor(context.Context, string) (store.ForumReadCursor, error) {
	return store.ForumReadCursor{}, errors.New(failingStoreDriverText)
}

// httpIDFixture builds a route on the failure matrix's server. prepare may
// return a check that the request reached its branch.
func httpIDFixture(site failureSite, prepare func(*testing.T, *failureFixture) func(*testing.T)) func(*testing.T) (http.Handler, *http.Request, func(*testing.T)) {
	return func(t *testing.T) (http.Handler, *http.Request, func(*testing.T)) {
		f := newFailureFixture(t)
		var reached func(*testing.T)
		if prepare != nil {
			reached = prepare(t, f)
		}
		handler, request := f.request(site)
		f.faults.take()
		return handler, request, reached
	}
}

// httpIDFailsAt fails step and requires that the request ran through it.
func httpIDFailsAt(steps ...string) func(*testing.T, *failureFixture) func(*testing.T) {
	return func(_ *testing.T, f *failureFixture) func(*testing.T) {
		f.failAt(steps[len(steps)-1], errors.New(failingStoreDriverText))
		return func(t *testing.T) {
			t.Helper()
			trace, at := f.faults.take(), 0
			for _, step := range trace {
				if at < len(steps) && step == steps[at] {
					at++
				}
			}
			if at != len(steps) || trace[len(trace)-1] != steps[len(steps)-1] {
				t.Fatalf("the request ran %q, want it to pass %q and stop there", trace, steps)
			}
		}
	}
}

// httpIDCompanionToken connects a Companion that may do nothing and stores its
// token as {companion}.
func httpIDCompanionToken(t *testing.T, f *failureFixture) {
	t.Helper()
	var created struct {
		Token string `json:"bearer_token"`
	}
	decodeEnvironmentBody(t, f.want(http.StatusCreated, http.MethodPost, "/v1/workspaces/alpha/companions", `{"name":"Helper"}`), &created)
	if created.Token == "" {
		t.Fatal("the connection has no token")
	}
	f.vars["companion"] = created.Token
}

func httpIDTool(tool, arguments string) string {
	return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + arguments + `}}`
}

func httpIDToolLine(id, tool, text string) string {
	return fmt.Sprintf("mcp: tool call failed: request_id=%q tool=%q error=%q", id, tool, text)
}

// httpIDRoutes has one row for each line and answer that names the request
// outside the notification routes.
func httpIDRoutes() []httpIDRoute {
	const companionBase, forumPath = "/v1/workspaces/alpha/companions", "/v1/workspaces/alpha/forum/threads"
	asCompanion := map[string]string{"Authorization": "Bearer {companion}"}
	companionRefused := matrixJSON(map[string]string{"error": "internal_error", "message": companionRefusalMessages["internal_error"]}) + "\n"
	forumRefused := matrixJSON(map[string]string{"error": "internal_error", "message": forumInternalMessage}) + "\n"
	approvedPlan := matrixJSON(map[string]any{"body": "Intake with a plan", "repo": "app", "plan": intakeTestPlan, "plan_base_commit": intakeTestCommit, "plan_approved": true})
	stageError := errStagePreferenceStore.Error()
	preferenceTool := func(tool, arguments string) httpIDRoute {
		return httpIDRoute{
			build: httpIDFixture(failureSite{method: http.MethodPost, path: "/mcp", body: httpIDTool(tool, arguments)}, func(_ *testing.T, f *failureFixture) func(*testing.T) {
				f.server.StagePreferences = erroringStagePreferences{err: errors.New(failingStoreDriverText)}
				return nil
			}),
			status: http.StatusOK,
			body:   func(id string) string { return mcpErrorAnswer(stageError + " (request_id " + id + ")") },
			lines: func(id string) []string {
				return []string{
					fmt.Sprintf("mcp: stage preferences store failure: request_id=%q tool=%q error=%q", id, tool, httpIDCause()),
					"level=error " + httpIDToolLine(id, tool, stageError),
				}
			},
		}
	}
	named := func(name string, route httpIDRoute) httpIDRoute {
		route.name = name
		return route
	}
	return []httpIDRoute{
		{
			name:   "access",
			build:  httpIDFixture(failureSite{as: "nobody", method: http.MethodGet, path: "/v1/version"}, nil),
			status: http.StatusOK,
			body: func(string) string {
				recorder := httptest.NewRecorder()
				NewServer(store.NewMemory()).Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/version", nil))
				return recorder.Body.String()
			},
		},
		{
			name: "companion",
			build: httpIDFixture(failureSite{method: http.MethodGet, path: companionBase}, func(_ *testing.T, f *failureFixture) func(*testing.T) {
				f.server.Companions = &companions.Service{Store: listFailingStore{CompanionStore: f.st}, Members: f.server.Memberships}
				return nil
			}),
			status: http.StatusInternalServerError,
			body:   fixedBody(companionRefused),
			lines: func(id string) []string {
				return []string{fmt.Sprintf("httpapi: companion %s failed: request_id=%q method=GET path=%q error=%q", "list", id, companionBase, "list read failed")}
			},
		},
		{
			name: "companion path",
			build: httpIDFixture(failureSite{method: http.MethodPost, path: companionBase + "/" + httpIDPathCredential + "/revoke"}, func(_ *testing.T, f *failureFixture) func(*testing.T) {
				f.server.Companions = &companions.Service{Store: httpIDCompanions{CompanionStore: f.st}, Members: f.server.Memberships}
				return nil
			}),
			status: http.StatusInternalServerError,
			body:   fixedBody(companionRefused),
			lines: func(id string) []string {
				return []string{fmt.Sprintf("httpapi: companion revocation failed: request_id=%q method=POST path=%q error=%q", id, companionBase+"/[REDACTED:pattern]/revoke", httpIDCause())}
			},
		},
		{
			name: "forum",
			build: httpIDFixture(failureSite{method: http.MethodPost, path: forumPath, body: `{"subforum_id":"default-general","title":"Never stored","body":"Never stored body"}`}, func(_ *testing.T, f *failureFixture) func(*testing.T) {
				secrets := &failingForumSecrets{}
				f.server.Forum.Secrets = secrets
				return func(t *testing.T) {
					t.Helper()
					if secrets.calls.Load() != 1 {
						t.Fatalf("the secret source was read %d times, want once", secrets.calls.Load())
					}
				}
			}),
			status: http.StatusInternalServerError,
			body:   fixedBody(forumRefused),
			lines: func(id string) []string {
				return []string{fmt.Sprintf("httpapi: forum request failed: request_id=%q method=POST path=%q error=%q", id, forumPath, "forum redaction unavailable: key table unavailable: secret-host:5432")}
			},
		},
		{
			name: "forum path",
			build: httpIDFixture(failureSite{method: http.MethodPost, path: forumPath + "/" + httpIDPathCredential + "/read"}, func(_ *testing.T, f *failureFixture) func(*testing.T) {
				f.server.Forum.Store = httpIDForum{ForumStore: f.st}
				return nil
			}),
			status: http.StatusInternalServerError,
			body:   fixedBody(forumRefused),
			lines: func(id string) []string {
				return []string{fmt.Sprintf("httpapi: forum request failed: request_id=%q method=POST path=%q error=%q", id, forumPath+"/[REDACTED:pattern]/read", httpIDCause())}
			},
		},
		{
			name: "mcp-denied",
			build: httpIDFixture(failureSite{method: http.MethodPost, path: "/mcp", body: httpIDTool("create_task", `{"workspace_id":"alpha"}`), header: asCompanion}, func(t *testing.T, f *failureFixture) func(*testing.T) {
				httpIDCompanionToken(t, f)
				return nil
			}),
			status: http.StatusOK,
			body:   fixedBody(mcpErrorAnswer(errMCPCompanionToolRefused.Error())),
			lines: func(id string) []string {
				return []string{httpIDToolLine(id, "create_task", errMCPCompanionToolRefused.Error())}
			},
		},
		{
			name:   "mcp-page",
			build:  httpIDFixture(failureSite{method: http.MethodPost, path: "/mcp", body: httpIDTool("list_work_orders", `{"workspace_id":"alpha","limit":1.5}`)}, nil),
			status: http.StatusOK,
			body:   fixedBody(mcpErrorAnswer(invalidToolArgument(errors.New("limit must be an integer in range")).Error())),
			lines: func(id string) []string {
				return []string{httpIDToolLine(id, "list_work_orders", invalidToolArgument(errors.New("limit must be an integer in range")).Error())}
			},
		},
		named("mcp-result", preferenceTool(getStagePreferencesTool, `{"workspace_id":"alpha"}`)),
		named("mcp-stage", preferenceTool(setStagePreferenceTool, `{"workspace_id":"alpha","stage":"plan","value":{"harness":"codex","model":"m"}}`)),
		{
			name: "mcp-companion",
			build: httpIDFixture(failureSite{method: http.MethodPost, path: "/mcp", body: httpIDTool("list_work_orders", `{}`), header: asCompanion}, func(t *testing.T, f *failureFixture) func(*testing.T) {
				httpIDCompanionToken(t, f)
				f.server.CompanionStore = verifyFailingStore{CompanionStore: f.st}
				return nil
			}),
			status: http.StatusInternalServerError,
			body:   fixedBody(credentialFailure),
			lines: func(id string) []string {
				return []string{fmt.Sprintf("httpapi: mcp credential verification failed: request_id=%q error=%q", id, "verify read failed")}
			},
		},
		{
			name:   "tasks",
			build:  httpIDTaskList,
			status: http.StatusInternalServerError,
			body:   fixedBody(genericFailure),
			lines: func(id string) []string {
				return []string{fmt.Sprintf("task list next action: request_id=%q error=%q", id, httpIDCause())}
			},
		},
		{
			name:   "oauth",
			build:  httpIDFixture(failureSite{method: http.MethodPost, path: "/mcp", body: httpIDTool("list_work_orders", `{}`)}, httpIDFailsAt("VerifyCredential")),
			status: http.StatusInternalServerError,
			body:   fixedBody(credentialFailure),
			lines: func(id string) []string {
				return []string{fmt.Sprintf("httpapi: mcp credential verification failed: request_id=%q error=%q", id, httpIDCause())}
			},
		},
		{
			name: "recovery",
			build: func(t *testing.T) (http.Handler, *http.Request, func(*testing.T)) {
				f := newRecoveryRefusalFixture(t)
				f.reads.orderErr = errors.New(failingStoreDriverText)
				request := httptest.NewRequest(http.MethodPost, "/v1/work-orders/"+httpIDPathCredential+"/recover?workspace_id=demo", strings.NewReader(recoveryDirectionBody(4097)))
				request.Header.Set("Authorization", "Bearer token")
				return f.server.Handler(), request, func(t *testing.T) {
					t.Helper()
					if len(f.reads.orders) != 1 || f.reads.orders[0].id != httpIDPathCredential {
						t.Fatalf("order reads=%d, want one of the order in the path", len(f.reads.orders))
					}
				}
			},
			status: http.StatusBadRequest,
			body:   fixedBody(recoveryFormCauses()[2].textOnly),
			lines: func(id string) []string {
				return []string{fmt.Sprintf("httpapi: store failure: request_id=%q method=POST path=%q error=%q", id, "/v1/work-orders/[REDACTED:pattern]/recover", httpIDCause())}
			},
		},
		{
			name:   "intake",
			build:  httpIDFixture(failureSite{method: http.MethodPost, path: "/v1/tasks", body: approvedPlan}, httpIDFailsAt("AuthorizeWorkspace create_tasks", "AuthorizeWorkspace operate_gates")),
			status: http.StatusInternalServerError,
			body:   fixedBody(genericFailure),
			lines: func(id string) []string {
				return []string{
					fmt.Sprintf("httpapi: authorize intake plan approval: request_id=%q error=%q", id, httpIDCause()),
					fmt.Sprintf("httpapi: store failure: request_id=%q method=POST path=%q error=%q", id, "/v1/tasks", httpIDCause()),
				}
			},
		},
		{
			name: "preferences",
			build: httpIDFixture(failureSite{method: http.MethodGet, path: stagePreferencePath}, func(_ *testing.T, f *failureFixture) func(*testing.T) {
				f.server.StagePreferences = failingStagePreferences{}
				return nil
			}),
			status: http.StatusInternalServerError,
			body:   fixedBody(genericFailure),
			lines: func(id string) []string {
				return []string{fmt.Sprintf("httpapi: read stage preferences: request_id=%q error=%q", id, "pq: connection refused to secret-host")}
			},
		},
		{
			name:   "restart",
			build:  httpIDFixture(failureSite{method: http.MethodPost, path: "/v1/tasks/{task}/restart", body: `{"request_id":"again","reason":"stuck"}`}, httpIDFailsAt("StartOverTaskCommand")),
			status: http.StatusInternalServerError,
			body:   fixedBody(genericFailure),
			lines: func(id string) []string {
				return []string{fmt.Sprintf("httpapi: store failure: request_id=%q method=POST path=%q error=%q", id, "/v1/tasks/matrix-task/restart", httpIDCause())}
			},
			echo: true,
		},
	}
}

// httpIDTaskList is a task list whose last read of the next actions fails: the
// read of the proposals that a stopped order cites.
func httpIDTaskList(t *testing.T) (http.Handler, *http.Request, func(*testing.T)) {
	counter, handler, _ := seedTaskListWorkspace(t, 0)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	fixture := &batchHTTPFixture{st: counter.Store, ctx: ctx, now: time.Now().UTC().Truncate(time.Second)}
	cited := fixture.requirement(t, "cited", true)
	task, err := counter.Store.GetTask(ctx, "open-running")
	if err != nil {
		t.Fatal(err)
	}
	fixture.order(t, task, core.StageImplement, func(order *core.WorkOrder) {
		order.LastAttemptOutcome = core.WorkOrderOutcomeReleased
		order.Checkpoint = &core.WorkOrderCheckpoint{DecisionRequest: "Confirm the cited requirement.", Class: core.WorkOrderCheckpointClassAuthorityConflict, Citations: []core.WorkOrderAuthorityConflictCitation{{DocumentID: cited, CitedVersion: 1}}}
	})
	failing := &projectionFailingStore{Store: counter.Store, failing: "ListPendingProposalsForDocuments", err: errors.New(failingStoreDriverText)}
	counter.Store = failing
	return handler, httptest.NewRequest(http.MethodGet, "/v1/tasks", nil), func(t *testing.T) {
		t.Helper()
		if !slices.Equal(failing.proposalIDs, []string{cited}) {
			t.Fatalf("proposal read of %q, want %q", failing.proposalIDs, cited)
		}
	}
}

// TestHTTPIDSafeRouteLines: the access line, each failure line and the answer of
// one request name it by the same ID. An ID that can hold a credential becomes a
// replacement, an ordinary one stays, and a request without one gets the
// server's own. Each request also runs with the caller's ID put back behind the
// access logger, so each line must replace it by itself.
func TestHTTPIDSafeRouteLines(t *testing.T) {
	for _, route := range httpIDRoutes() {
		t.Run(route.name, func(t *testing.T) {
			var control http.Header
			t.Run("control", func(t *testing.T) {
				got := route.send(t, failureRequestID, false)
				control = got.response.Header().Clone()
				route.check(t, got, failureRequestID, failureRequestID, control)
			})
			for name, sent := range httpIDUnsafe {
				replaced := loggedRequestID(storeFailureRequest(sent))
				if !replacedRequestID.MatchString(replaced) {
					t.Fatalf("%s: %q is no replacement", name, replaced)
				}
				t.Run(name, func(t *testing.T) { route.check(t, route.send(t, sent, false), sent, replaced, control) })
				t.Run(name+" past the logger", func(t *testing.T) { route.check(t, route.send(t, sent, true), sent, replaced, control) })
			}
			for name, sent := range httpIDOrdinary {
				t.Run(name, func(t *testing.T) { route.check(t, route.send(t, sent, false), sent, sent, control) })
			}
			t.Run("none", func(t *testing.T) { route.check(t, route.send(t, "", false), "", "", control) })
		})
	}
	// The two notification routes keep their stricter rule: any ID that a caller
	// sends, also a harmless one in the server's own form, gives way to a new ID.
	for _, sent := range []string{unsafeRequestID, "host/ABCDEFGHIJ-000042", failureRequestID, ""} {
		t.Run("notification "+sent, func(t *testing.T) {
			h := newNotificationHarness(t)
			h.server.Notifications = leakingNotifications{h.server.Notifications}
			seen := map[string]bool{}
			for _, method := range []string{http.MethodGet, http.MethodPut} {
				captured := captureOAuthLogs(t)
				header := map[string]string{"If-Match": "0"}
				if sent != "" {
					header["X-Request-Id"] = sent
				}
				response := h.call(notificationRequest{method: method, token: notificationOwnerToken, body: notificationBody(`{}`), header: header})
				if response.Code != http.StatusInternalServerError || response.Body.String() != genericFailure {
					t.Fatalf("%s: status=%d body=%q", method, response.Code, response.Body)
				}
				logged := captured.String()
				access := regexp.MustCompile(`(?m)^\[(`+notificationServerIDPattern+`)\] "`+method+` http://conveyord/v1/me/notifications HTTP/1\.1" from 192\.0\.2\.1:1234 - 500 `).FindAllStringSubmatch(logged, -1)
				failure := regexp.MustCompile(`outcome=store_failure request_id=(\S+) failure=backend_operation cause=`).FindAllStringSubmatch(logged, -1)
				if len(access) != 1 || len(failure) != 1 || access[0][1] != failure[0][1] {
					t.Fatalf("%s: log=%q, want one access line and one failure line with one new ID", method, logged)
				}
				id := access[0][1]
				if id == sent || seen[id] {
					t.Fatalf("%s: the request keeps the ID %q", method, id)
				}
				seen[id] = true
				if sent != "" {
					requireNoHTTPID(t, "the log", logged, sent)
					requireNoHTTPID(t, "the answer", fmt.Sprint(response.Header())+response.Body.String(), sent)
				}
				if strings.Contains(logged, "replaced-") {
					t.Fatalf("%s: log=%q, want the server's own form", method, logged)
				}
			}
		})
	}
}

// TestHTTPIDSafeFailurePaths: the three failure lines that name a path keep a
// credential in it out, cut a long one and leave out the query. They are called
// without the router here, so the request still holds the caller's own ID. The
// request itself keeps its path.
func TestHTTPIDSafeFailurePaths(t *testing.T) {
	cause := errors.New(failingStoreDriverText)
	for _, line := range []struct {
		name, want string
		write      func(*testing.T, *http.Request)
	}{
		{"companion", "httpapi: companion revocation failed: ", func(t *testing.T, r *http.Request) {
			response := httptest.NewRecorder()
			writeCompanionInternal(response, r, "revocation", cause)
			if response.Code != http.StatusInternalServerError {
				t.Fatalf("status=%d", response.Code)
			}
		}},
		{"forum", "httpapi: forum request failed: ", func(t *testing.T, r *http.Request) {
			response := httptest.NewRecorder()
			writeForumError(response, r, cause)
			if response.Code != http.StatusInternalServerError {
				t.Fatalf("status=%d", response.Code)
			}
		}},
		{"recovery", "httpapi: store failure: ", func(t *testing.T, r *http.Request) {
			f := newRecoveryRefusalFixture(t)
			f.reads.orderErr = cause
			if id := f.server.recoveryOrderTaskID(r); id != "" || len(f.reads.orders) != 1 {
				t.Fatalf("task=%q after %d order reads, want none after one", id, len(f.reads.orders))
			}
		}},
	} {
		for name, segment := range map[string]string{"ordinary": "order-261221-abc123", "credential": httpIDPathCredential, "long": strings.Repeat("a", 2*errorLogLimit)} {
			t.Run(line.name+"/"+name, func(t *testing.T) {
				request := httptest.NewRequest(http.MethodPost, "/v1/example/"+segment+"?marker=query-marker", nil)
				request = request.WithContext(context.WithValue(request.Context(), middleware.RequestIDKey, unsafeRequestID))
				captured := captureStandardLog(t)
				line.write(t, request)
				path := "/v1/example/" + segment
				switch name {
				case "credential":
					path = "/v1/example/[REDACTED:pattern]"
				case "long":
					path = path[:errorLogLimit]
				}
				want := line.want + fmt.Sprintf("request_id=%q method=POST path=%q error=%q\n", loggedRequestID(storeFailureRequest(unsafeRequestID)), path, httpIDCause())
				if logged := captured.String(); logged != want {
					t.Fatalf("log=%.900q, want %.900q", logged, want)
				}
				if request.URL.Path != "/v1/example/"+segment || request.URL.RawQuery != "marker=query-marker" {
					t.Fatalf("the request changed to %q", request.URL)
				}
			})
		}
	}
}

// TestHTTPIDSafeQueryCopies: the handler behind the access logger gets the
// caller's own request, query and header included, with the logged ID and the
// logger's entry. The access line of an App or OAuth request has no query.
func TestHTTPIDSafeQueryCopies(t *testing.T) {
	const query = "?code=one-use-conversion-code&state=session-bound-state"
	replaced := loggedRequestID(storeFailureRequest(unsafeRequestID))
	for name, route := range map[string]struct{ path, logged string }{
		"app":   {"/v1/workspaces/demo/github-app/callback", "/v1/workspaces/demo/github-app/callback"},
		"oauth": {"/oauth/authorize", "/oauth/authorize"},
		"other": {"/v1/version", "/v1/version" + query},
	} {
		t.Run(name, func(t *testing.T) {
			captured := captureOAuthLogs(t)
			request := httptest.NewRequest(http.MethodGet, route.path+query, nil)
			request.Header.Set("X-Request-Id", unsafeRequestID)
			calls := 0
			middleware.RequestID(githubAppRequestLogger(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.RequestURI != route.path+query || r.URL.String() != route.path+query {
					t.Errorf("the handler got %q and %q", r.RequestURI, r.URL)
				}
				if r.Header.Get("X-Request-Id") != unsafeRequestID {
					t.Error("the handler lost the caller's header")
				}
				if id := middleware.GetReqID(r.Context()); id != replaced {
					t.Errorf("the handler reads the ID %q, want %q", id, replaced)
				}
				if middleware.GetLogEntry(r) == nil {
					t.Error("the handler lost the log entry")
				}
				w.WriteHeader(http.StatusNoContent)
			}))).ServeHTTP(httptest.NewRecorder(), request)
			if want := "[" + replaced + `] "GET http://example.com` + route.logged + ` HTTP/1.1" from 192.0.2.1:1234 - 204 0B in `; calls != 1 || strings.Count(captured.String(), "\n") != 1 || !strings.HasPrefix(captured.String(), want) {
				t.Fatalf("calls=%d log=%q, want one line that starts with %q", calls, captured.String(), want)
			}
		})
	}
}

// TestHTTPIDSafeContext covers the rule itself and the two failure lines that
// have only the request's context.
func TestHTTPIDSafeContext(t *testing.T) {
	logged := func(id string) string { return loggedRequestID(storeFailureRequest(id)) }
	t.Run("ordinary", func(t *testing.T) {
		made := ""
		middleware.RequestID(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { made = middleware.GetReqID(r.Context()) })).
			ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/example", nil))
		if !httpIDServerForm.MatchString(made) {
			t.Fatalf("the middleware made %q", made)
		}
		for _, id := range append(slices.Collect(maps.Values(httpIDOrdinary)), made, "", strings.Repeat("a", 128)) {
			if got := logged(id); got != id {
				t.Fatalf("the ordinary ID %q became %q", id, got)
			}
		}
	})
	t.Run("unusual", func(t *testing.T) {
		// The redactor finds the credentials. It finds nothing in the other
		// values, so only their form gives them away.
		seen := map[string]bool{}
		for id, credential := range map[string]bool{unsafeRequestID: true, unsafeWebhookValue: true, strings.Repeat("a", 129): false, "request 1": false, "first\nsecond": false} {
			if redactorKeeps(id) == credential {
				t.Fatalf("the redactor keeps %q: %t", id, !credential)
			}
			got := logged(id)
			if !replacedRequestID.MatchString(got) || got != logged(id) || seen[got] {
				t.Fatalf("the ID %q became %q, want one replacement of its own", id, got)
			}
			if again := logged(got); again != got {
				t.Fatalf("the replacement %q became %q", got, again)
			}
			seen[got] = true
		}
	})
	cause := errors.New(failingStoreDriverText)
	for id, want := range map[string]string{unsafeRequestID: logged(unsafeRequestID), failureRequestID: failureRequestID} {
		ctx := storeFailureRequest(id).Context()
		t.Run("stage preferences "+want, func(t *testing.T) {
			captured := captureStandardLog(t)
			if _, err := mcpStagePreferenceResult(ctx, getStagePreferencesTool, store.StagePreferences{}, cause); !errors.Is(err, errStagePreferenceStore) {
				t.Fatalf("err=%v", err)
			}
			if line := fmt.Sprintf("mcp: stage preferences store failure: request_id=%q tool=%q error=%q\n", want, getStagePreferencesTool, httpIDCause()); captured.String() != line {
				t.Fatalf("log=%q, want %q", captured.String(), line)
			}
		})
		t.Run("plan approval "+want, func(t *testing.T) {
			f := newFailureFixture(t)
			f.failAt("AuthorizeWorkspace operate_gates", cause)
			f.faults.take()
			captured := captureStandardLog(t)
			scoped := store.WithWorkspace(store.WithCredential(ctx, core.AuthenticatedCredential{ID: "pat", OwnerUserID: "usr_1", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}), "alpha")
			if err := f.server.authorizeIntakePlanApproval(scoped); !errors.Is(err, cause) {
				t.Fatalf("err=%v", err)
			}
			if line := fmt.Sprintf("httpapi: authorize intake plan approval: request_id=%q error=%q\n", want, httpIDCause()); captured.String() != line {
				t.Fatalf("log=%q, want %q", captured.String(), line)
			}
		})
	}
}

// corpusRecordSuffix is a credential in every caller-chosen ID, which the path
// of a failure line holds. No line and no failure answer may show it.
const corpusRecordSuffix = failingStoreCredential

const (
	corpusDocumentBody = "# %s\n\n```conveyor:requirements\n- id: REQ-1\n  statement: %s\n```"
	corpusDesignBody   = "# %s\n\n```conveyor:governs\n- repo: app\n  paths:\n    - docs/**\n```"
)

func corpusRequirement(title, statement string) core.RequirementVersion {
	return core.RequirementVersion{Content: "# " + title, Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: statement}}}
}

// corpusRecords stores one record of each kind that the document, planning,
// drift, lineage and plan routes read.
func corpusRecords(t *testing.T, f *failureFixture) {
	t.Helper()
	ctx, st := f.ctx, f.st
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	name := func(kind string) string {
		f.vars[kind] = kind + "-" + corpusRecordSuffix
		return f.vars[kind]
	}
	requirement := name("requirement")
	_, _, err := st.CreateRequirement(ctx, core.Requirement{ID: requirement, Title: "Matrix requirement"}, corpusRequirement("Matrix requirement", "First."))
	ok(err)
	_, _, err = st.ConfirmRequirementVersion(ctx, requirement, 1)
	ok(err)
	// The merged task served the first version, and the second one became current
	// before the merge, so the requirement carries a staleness signal.
	delivery := core.Task{ID: name("delivery"), Workspace: "alpha", Title: "Delivery", Repo: "app", BaseBranch: "main", Branch: "conveyor/delivery", State: core.TaskMerged, CreatedAt: time.Now().UTC()}
	ok(st.CreateTask(ctx, delivery))
	ok(st.AppendEvent(ctx, core.Event{TaskID: delivery.ID, Kind: store.TaskContextRequirementAdded, Payload: core.JSONPayload(map[string]any{"id": requirement, "version": 1})}))
	second := corpusRequirement("Matrix requirement", "Second.")
	second.RequirementID = requirement
	_, err = st.ProposeRequirementVersion(ctx, second)
	ok(err)
	_, _, err = st.ConfirmRequirementVersion(ctx, requirement, 2)
	ok(err)
	ok(st.AppendEvent(ctx, core.Event{TaskID: delivery.ID, Kind: "merge.confirmed", At: time.Now().UTC().Add(time.Minute), Payload: core.JSONPayload(map[string]any{"url": "https://example.test/pull/1"})}))
	third := corpusRequirement("Matrix requirement", "Third.")
	third.RequirementID = requirement
	_, err = st.ProposeRequirementVersion(ctx, third)
	ok(err)
	var view requirementView
	decodeEnvironmentBody(t, f.want(http.StatusOK, http.MethodGet, "/v1/requirements/"+requirement, ""), &view)
	if len(view.Staleness.Deliveries) != 1 {
		t.Fatalf("staleness=%+v, want one delivery", view.Staleness)
	}
	f.vars["signal"] = view.Staleness.Deliveries[0].SignalID

	design := name("design")
	_, _, err = st.CreateSystemDesign(ctx, core.SystemDesign{ID: design, Title: "Matrix design", Category: "Architecture"}, core.SystemDesignVersion{Content: fmt.Sprintf(corpusDesignBody, "Matrix design"), Origin: core.SystemDesignOriginOperator})
	ok(err)
	_, err = st.ProposeDecision(ctx, core.Decision{ID: "DEC-1", Statement: "First.", Context: "Because.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator})
	ok(err)
	_, _, err = st.CreateReferenceDocument(ctx, core.ReferenceDocument{ID: name("reference"), Name: "Guide"}, core.ReferenceDocumentVersion{Filename: "guide.md", ContentType: "text/markdown", Content: "# One"})
	ok(err)

	session := name("planning")
	_, err = st.CreatePlanningSession(ctx, core.PlanningSession{ID: session, Title: "Matrix session", Goal: core.PlanningGoalBundle})
	ok(err)
	member := corpusRequirement("Bundled", "Bundled.")
	_, _, err = st.CreateRequirement(ctx, core.Requirement{ID: "req-bundled", Title: "Bundled"}, member)
	ok(err)
	_, err = st.CreatePlanningBundle(ctx, core.PlanningBundle{ID: name("bundle"), SessionID: session, Title: "Matrix bundle", Documents: []core.PlanningBundleDocument{{Kind: core.PlanningBundleRequirement, ID: "req-bundled", Version: 1}}, Tasks: []core.PlanningBundleTask{{MemberID: "one", Title: "Task", Body: "Body", Repo: "app"}}})
	ok(err)
	_, err = st.CreatePlanningSession(ctx, core.PlanningSession{ID: name("finalized"), Title: "Finalized", Goal: core.PlanningGoalRequirement})
	ok(err)
	_, err = st.FinalizePlanningSession(ctx, store.PlanningFinalizeRequest{SessionID: f.vars["finalized"], RequirementID: requirement})
	ok(err)
	artifact, err := st.CreateArtifact(ctx, core.Artifact{Name: "brief.txt", ContentType: "text/plain", PlanningSessionID: session}, []byte("brief"))
	ok(err)
	f.vars["artifact"] = artifact.ID

	now := time.Now().UTC()
	order := name("order")
	ok(st.CreateJob(ctx, core.Job{ID: order, TaskID: f.vars["task"], Stage: core.StageImplement, State: core.JobPending}))
	ok(storetest.For(f.st).CreateWorkOrder(ctx, core.WorkOrder{ID: order, JobID: order, TaskID: f.vars["task"], Stage: core.StageImplement, State: core.WorkOrderQueued, CreatedAt: now, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour)}))
	_, err = st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: f.vars["task"], Content: "# Plan"})
	ok(err)
	drift := func(kind, design string) {
		_, _, err := st.RecordDrift(ctx, monitor.Drift{ID: name(kind), WorkspaceID: "alpha", Repository: "app", Kind: monitor.DirectPush, SourceURL: "https://github.com/org/app/commit/" + kind, CommitSHA: kind, SystemDesignID: design, TaskID: f.vars["task"], DetectedAt: now})
		ok(err)
	}
	drift("drift", "")
	drift("designdrift", design)
}

// planningService gives the server a planning service whose snapshots cannot be
// closed when broken is set.
func planningService(broken bool) func(*testing.T, *failureFixture) {
	return func(t *testing.T, f *failureFixture) {
		t.Helper()
		corpusRecords(t, f)
		f.server.Planning = &planning.Service{Store: f.faults, Agent: planningHTTPAgent{output: `{"response_text":"Read.","tool_calls":[]}`}, Model: "planner", Prompt: planningHTTPPrompt}
		if broken {
			manager := gitx.NewManager(nil, 0)
			root := filepath.Join(t.TempDir(), "snapshots")
			if err := os.WriteFile(root, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			manager.Root = root
			f.server.Planning.Git = manager
		}
	}
}

func corpusBody(title, statement string) string {
	return matrixJSON(map[string]string{"content": fmt.Sprintf(corpusDocumentBody, title, statement)})
}

const (
	corpusRequirementPath = "/v1/requirements/{requirement}"
	corpusDesignPath      = "/v1/system-designs/{design}"
	corpusPlanningPath    = "/v1/planning-sessions/{planning}"
	corpusVerification    = "/v1/tasks/{task}/verification"
)

func corpusDerivation(document string) map[string]any {
	return map[string]any{"document_id": document, "version": 1, "section_anchor": "one", "target_id": "REQ-1"}
}

// lineageReadSites has one row for each record kind that a lineage root names.
func lineageReadSites() []failureSite {
	sites := []failureSite{}
	for _, root := range []struct{ kind, id, step string }{
		{"task", "{task}", "GetTask"}, {"blueprint", "{task}", "GetTask"}, {"requirement", "{requirement}", "GetRequirement"},
		{"reference_document", "{reference}", "GetReferenceDocument"}, {"system_design", "{design}", "GetSystemDesign"}, {"decision", "DEC-1", "GetDecision"},
		{"planning_session", "{planning}", "GetPlanningSession"}, {"planning_bundle", "{bundle}", "GetPlanningBundle"}, {"work_order", "{order}", "GetWorkOrder"},
		{"evidence", "{artifact}", "GetArtifact"}, {"blueprint_version", "{task}:v1", "GetSpecVersion"}, {"requirement_version", "{requirement}:v1", "GetRequirementVersion"},
		{"reference_document_version", "{reference}:v1", "GetReferenceDocumentVersion"}, {"system_design_version", "{design}:v1", "GetSystemDesignVersion"},
	} {
		sites = append(sites, failureSite{name: "lineage " + root.kind, method: http.MethodGet, path: "/v1/lineage/" + root.kind + "/" + root.id, prepare: corpusRecords, step: root.step, ok: 200})
	}
	return sites
}

// TestStoreFailureDocumentRouteMatrix covers the document, planning, drift,
// lineage, plan, verification and intake routes, one row for each place that
// once answered a store failure as a missing record, a refusal or a success.
func TestStoreFailureDocumentRouteMatrix(t *testing.T) {
	const post, get = http.MethodPost, http.MethodGet
	derived := map[string]any{"id": "req-derived", "title": "Derived", "content": fmt.Sprintf(corpusDocumentBody, "Derived", "Derived."), "derived_from": corpusDerivation("{reference}")}
	runFailureSites(t, append([]failureSite{
		{name: "requirement events", method: get, path: corpusRequirementPath + "/events", prepare: corpusRecords, step: "GetRequirement", ok: 200},
		{name: "design events", method: get, path: corpusDesignPath + "/events", prepare: corpusRecords, step: "GetSystemDesign", ok: 200},
		// Requirements.
		{name: "requirement", method: get, path: corpusRequirementPath, prepare: corpusRecords, step: "GetRequirement", ok: 200},
		{name: "requirement versions", method: get, path: corpusRequirementPath + "/versions", prepare: corpusRecords, step: "GetRequirement", ok: 200},
		{name: "requirement candidates", method: get, path: corpusRequirementPath + "/checkpoint-context-candidates", prepare: corpusRecords, step: "GetRequirement", ok: 200},
		{name: "acknowledge read", method: post, path: corpusRequirementPath + "/staleness/{signal}/acknowledge", prepare: corpusRecords, step: "GetRequirement", ok: 201},
		{name: "acknowledge view", method: post, path: corpusRequirementPath + "/staleness/{signal}/acknowledge", prepare: corpusRecords, step: "ListPlanningSessions", ok: 201},
		{name: "acknowledge write", method: post, path: corpusRequirementPath + "/staleness/{signal}/acknowledge", prepare: corpusRecords, step: "AcknowledgeRequirementStaleness", ok: 201},
		{name: "follow-up read", method: post, path: corpusRequirementPath + "/staleness/{signal}/follow-up", prepare: corpusRecords, step: "GetRequirement", ok: 201},
		{name: "follow-up task", method: post, path: corpusRequirementPath + "/staleness/{signal}/follow-up", prepare: corpusRecords, step: "GetTask", ok: 201},
		{name: "requirement create", method: post, path: "/v1/requirements", body: matrixJSON(map[string]string{"id": "req-new", "title": "New", "content": fmt.Sprintf(corpusDocumentBody, "New", "New.")}), step: "CreateRequirement", ok: 201},
		{name: "requirement create source", method: post, path: "/v1/requirements", body: matrixJSON(derived), prepare: corpusRecords, step: "GetReferenceDocumentVersion", ok: 201},
		{name: "requirement propose read", method: post, path: corpusRequirementPath + "/versions", body: corpusBody("Matrix requirement", "Fourth."), prepare: corpusRecords, step: "GetRequirement", ok: 201},
		{name: "requirement propose source", method: post, path: corpusRequirementPath + "/versions", body: matrixJSON(derived), prepare: corpusRecords, step: "GetReferenceDocumentVersion", ok: 201},
		{name: "requirement propose", method: post, path: corpusRequirementPath + "/versions", body: corpusBody("Matrix requirement", "Fourth."), prepare: corpusRecords, step: "ProposeRequirementVersion", ok: 201},
		{name: "requirement confirm", method: post, path: corpusRequirementPath + "/versions/3/confirm", prepare: corpusRecords, step: "ConfirmRequirementVersion", ok: 200},
		{name: "requirement dismiss", method: post, path: corpusRequirementPath + "/versions/3/dismiss", prepare: corpusRecords, step: "DismissRequirementVersion", ok: 200},
		{name: "requirement archive", method: post, path: corpusRequirementPath + "/archive", body: `{}`, prepare: corpusRecords, step: "ArchiveRequirement", ok: 200},
		{name: "requirement restore", method: post, path: corpusRequirementPath + "/restore", prepare: corpusRecords, step: "RestoreRequirement", ok: 200},
		{name: "requirement archived read", method: post, path: corpusRequirementPath + "/archive", body: `{}`, prepare: corpusRecords, step: "GetRequirement", ok: 200},
		// System Designs and decisions.
		{name: "design", method: get, path: corpusDesignPath, prepare: corpusRecords, step: "GetSystemDesign", ok: 200},
		{name: "design drift", method: get, path: corpusDesignPath, prepare: corpusRecords, step: "ListUnresolvedDrift", ok: 200},
		{name: "design propose", method: post, path: corpusDesignPath + "/versions", body: matrixJSON(map[string]string{"content": fmt.Sprintf(corpusDesignBody, "Matrix design")}), prepare: corpusRecords, step: "ProposeSystemDesignVersion", ok: 201},
		{name: "design confirm", method: post, path: corpusDesignPath + "/versions/1/confirm", prepare: corpusRecords, step: "ConfirmSystemDesignVersion", ok: 200},
		{name: "design dismiss", method: post, path: corpusDesignPath + "/versions/1/dismiss", prepare: corpusRecords, step: "DismissSystemDesignVersion", ok: 200},
		{name: "design archive", method: post, path: corpusDesignPath + "/archive", body: `{}`, prepare: confirmedDesign, step: "ArchiveSystemDesign", ok: 200},
		{name: "design restore", method: post, path: corpusDesignPath + "/restore", prepare: confirmedDesign, step: "RestoreSystemDesign", ok: 200},
		{name: "design archived read", method: post, path: corpusDesignPath + "/archive", body: `{}`, prepare: confirmedDesign, step: "GetSystemDesign", ok: 200},
		{name: "decision", method: get, path: "/v1/decisions/DEC-1", prepare: corpusRecords, step: "GetDecision", ok: 200},
		{name: "decision propose", method: post, path: "/v1/decisions", body: `{"statement":"Second.","context":"Because.","alternatives_rejected":"None."}`, step: "ProposeDecision", ok: 201},
		{name: "decision confirm", method: post, path: "/v1/decisions/DEC-1/confirm", prepare: corpusRecords, step: "ConfirmDecision", ok: 200},
		{name: "decision dismiss", method: post, path: "/v1/decisions/DEC-1/dismiss", prepare: corpusRecords, step: "DismissDecision", ok: 200},
		{name: "decision sweep", method: post, path: "/v1/decisions/DEC-2/sweep/requirement/{citing}/dismiss", prepare: openSweep, step: "DismissDecisionSupersessionSweep", ok: 200},
		// Planning sessions.
		{name: "session", method: get, path: corpusPlanningPath, prepare: corpusRecords, step: "GetPlanningSession", ok: 200},
		{name: "bundle", method: get, path: "/v1/planning-bundles/{bundle}", prepare: corpusRecords, step: "GetPlanningBundle", ok: 200},
		{name: "session messages", method: get, path: corpusPlanningPath + "/messages", prepare: corpusRecords, step: "GetPlanningSession", ok: 200},
		{name: "session message", method: post, path: corpusPlanningPath + "/messages", body: `{"content":"Hello"}`, prepare: planningService(false), step: "GetPlanningSession", ok: 200},
		{name: "session attachment", method: post, path: corpusPlanningPath + "/messages", body: `{"message":{"role":"user","parts":[{"type":"text","text":"Read it."},{"type":"file","artifactId":"{artifact}"}]}}`, prepare: planningService(false), step: "GetArtifactForPlanningSession", ok: 200},
		{name: "session create", method: post, path: "/v1/planning-sessions", body: `{"goal":"bundle"}`, step: "CreatePlanningSession", ok: 201},
		{name: "session create source", method: post, path: "/v1/planning-sessions", body: matrixJSON(map[string]any{"goal": "requirement", "promotion": corpusDerivation("{reference}")}), prepare: corpusRecords, step: "GetReferenceDocumentVersion", ok: 201},
		{name: "session abandon", method: post, path: corpusPlanningPath + "/abandon", prepare: corpusRecords, step: "AbandonPlanningSession", ok: 200},
		// Work orders and drift.
		{name: "work order", method: get, path: "/v1/work-orders/{order}", prepare: corpusRecords, step: "GetWorkOrder", ok: 200},
		{name: "drift", method: post, path: "/v1/monitor/drift/{drift}/resolve", body: `{"outcome":"conflict_resolved"}`, prepare: corpusRecords, step: "ResolveDrift", ok: 200},
		// A root without a record is looked up on the links.
		{name: "lineage link", method: get, path: "/v1/lineage/repository_path/{linked}", prepare: linkedPath, step: "LineageNodeExists", ok: 200},
		// The plan of a task.
		{name: "plan", method: get, path: "/v1/tasks/{task}/spec", prepare: corpusRecords, step: "GetLatestSpecVersion", ok: 200},
		{name: "plan children", method: get, path: "/v1/tasks/{task}/spec", prepare: corpusRecords, step: "GetTask", ok: 200},
		// Verification reads.
		{name: "verification", method: get, path: corpusVerification, step: "ReadVerificationSummary", ok: 200},
		{name: "verification task", method: get, path: corpusVerification, step: "GetTask", ok: 200},
		// Task intake.
		{name: "intake dependencies", method: post, path: "/v1/tasks", body: `{"body":"work","repo":"app","depends_on":["{task}"]}`, step: "ValidateTaskDependencies", ok: 201},
	}, lineageReadSites()...))
}

func confirmedDesign(t *testing.T, f *failureFixture) {
	t.Helper()
	corpusRecords(t, f)
	if _, _, err := f.st.ConfirmSystemDesignVersion(f.ctx, f.vars["design"], 1); err != nil {
		t.Fatal(err)
	}
}

// openSweep supersedes DEC-1, which a confirmed requirement still cites.
func openSweep(t *testing.T, f *failureFixture) {
	t.Helper()
	corpusRecords(t, f)
	f.vars["citing"] = "citing-" + corpusRecordSuffix
	_, err := f.st.ConfirmDecision(f.ctx, "DEC-1")
	if err == nil {
		_, _, err = f.st.CreateRequirement(f.ctx, core.Requirement{ID: f.vars["citing"], Title: "Follows DEC-1"}, corpusRequirement("Follows DEC-1", "Follow it."))
	}
	if err == nil {
		_, _, err = f.st.ConfirmRequirementVersion(f.ctx, f.vars["citing"], 1)
	}
	if err == nil {
		_, err = f.st.ProposeDecision(f.ctx, core.Decision{ID: "DEC-2", Statement: "Second.", Context: "Because.", AlternativesRejected: "None.", Supersedes: "DEC-1", Origin: core.DecisionOriginOperator})
	}
	if err == nil {
		_, err = f.st.ConfirmDecision(f.ctx, "DEC-2")
	}
	if err != nil {
		t.Fatal(err)
	}
}

// linkedPath records a design that governs a repository path, whose node ID
// holds slashes.
func linkedPath(t *testing.T, f *failureFixture) {
	t.Helper()
	f.vars["linked"] = url.PathEscape("app:internal/httpapi/**")
	design := core.SystemDesignVersion{Content: "# Paths\n\n```conveyor:governs\n- repo: app\n  paths:\n    - internal/httpapi/**\n```", Origin: core.SystemDesignOriginOperator}
	if _, _, err := f.st.CreateSystemDesign(f.ctx, core.SystemDesign{ID: "design-paths", Title: "Paths", Category: "Architecture"}, design); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.st.ConfirmSystemDesignVersion(f.ctx, "design-paths", 1); err != nil {
		t.Fatal(err)
	}
}

// keptRefusal is a real request that a store refuses or finds nothing for, and
// the whole answer it gets.
type keptRefusal struct {
	name, method, path, body string
	prepare                  func(*testing.T, *failureFixture)
	// step is the store call that decides the answer.
	step   string
	status int
	answer string
}

// TestDocumentRouteRefusalsKeepTheirAnswer has one row for each missing record
// and each refusal of the routes above. The store itself refuses, so a refusal
// that loses its type turns into a server error here.
func TestDocumentRouteRefusalsKeepTheirAnswer(t *testing.T) {
	const post, get = http.MethodPost, http.MethodGet
	const missing, bad, conflict, invalid = http.StatusNotFound, http.StatusBadRequest, http.StatusConflict, http.StatusUnprocessableEntity
	document := func(id, title string) string {
		return matrixJSON(map[string]string{"id": id, "title": title, "content": fmt.Sprintf(corpusDocumentBody, title, "Kept.")})
	}
	promotion := func(goal string, source map[string]any) string {
		return matrixJSON(map[string]any{"goal": goal, "promotion": source})
	}
	absentSource := corpusDerivation("ref-absent")
	absentSection := corpusDerivation("{reference}")
	absentSection["section_anchor"] = "two"
	resolve := func(outcome string) string { return matrixJSON(map[string]string{"outcome": outcome}) }
	for _, row := range []keptRefusal{
		// Missing requirements and versions.
		{"requirement", get, "/v1/requirements/absent", "", nil, "GetRequirement", missing, "resource not found: requirement absent"},
		{"requirement events", get, "/v1/requirements/absent/events", "", nil, "GetRequirement", missing, "resource not found: requirement absent"},
		{"requirement versions", get, "/v1/requirements/absent/versions", "", nil, "GetRequirement", missing, "resource not found: requirement absent"},
		{"requirement candidates", get, "/v1/requirements/absent/checkpoint-context-candidates", "", nil, "GetRequirement", missing, "resource not found: requirement absent"},
		{"requirement propose", post, "/v1/requirements/absent/versions", corpusBody("Absent", "None."), nil, "GetRequirement", missing, "resource not found: requirement absent"},
		{"requirement confirm", post, "/v1/requirements/absent/versions/1/confirm", "", nil, "ConfirmRequirementVersion", missing, "requirement absent not found"},
		{"requirement confirm version", post, corpusRequirementPath + "/versions/9/confirm", "", corpusRecords, "ConfirmRequirementVersion", missing, "requirement {requirement} has no version 9"},
		{"requirement dismiss", post, "/v1/requirements/absent/versions/1/dismiss", "", nil, "DismissRequirementVersion", missing, "resource not found: requirement absent"},
		{"requirement archive", post, "/v1/requirements/absent/archive", "{}", nil, "ArchiveRequirement", missing, "resource not found: requirement absent"},
		{"acknowledge", post, "/v1/requirements/absent/staleness/signal/acknowledge", "", nil, "GetRequirement", missing, "resource not found: requirement absent"},
		{"follow-up", post, "/v1/requirements/absent/staleness/signal/follow-up", "", nil, "GetRequirement", missing, "resource not found: requirement absent"},
		// Refused requirement writes.
		{"acknowledge signal", post, corpusRequirementPath + "/staleness/other/acknowledge", "", corpusRecords, "ListPlanningSessions", conflict, "staleness signal other is no longer actionable"},
		{"follow-up signal", post, corpusRequirementPath + "/staleness/other/follow-up", "", corpusRecords, "ListPlanningSessions", conflict, "staleness signal other is no longer actionable"},
		{"requirement ID", post, "/v1/requirements", document("{requirement}", "Another title"), corpusRecords, "CreateRequirement", conflict, "requirement {requirement} already exists"},
		{"requirement slug", post, "/v1/requirements", document("req-other", "Matrix requirement"), corpusRecords, "CreateRequirement", conflict, "requirement slug already exists: matrix-requirement"},
		{"requirement high water", post, corpusRequirementPath + "/versions", matrixJSON(map[string]string{"content": "# Matrix requirement\n\n```conveyor:requirements\n- id: REQ-9\n  statement: Skips.\n- id: REQ-3\n  statement: Reused.\n```"}), retiredStatement, "ProposeRequirementVersion", bad, "requirement statement REQ-3 reuses a retired identifier; new statements must exceed REQ-5"},
		{"requirement archived propose", post, corpusRequirementPath + "/versions", corpusBody("Matrix requirement", "Late."), archivedRequirement, "ProposeRequirementVersion", conflict, `{"error":"requirement_archived","message":"requirement {requirement} is archived"}`},
		{"requirement archived dismiss", post, corpusRequirementPath + "/versions/3/dismiss", "", archivedRequirement, "DismissRequirementVersion", bad, "requirement {requirement} is archived"},
		{"requirement seed", post, "/v1/requirements/req-seed/versions/1/confirm", "", migrationSeed, "ConfirmRequirementVersion", conflict, "requirement version 1 has no REQ-n statements to confirm"},
		{"requirement source", post, "/v1/requirements", matrixJSON(map[string]any{"id": "req-derived", "title": "Derived", "content": fmt.Sprintf(corpusDocumentBody, "Derived", "Derived."), "derived_from": absentSource}), nil, "GetReferenceDocumentVersion", bad, "validate promotion source: resource not found: reference document ref-absent"},
		{"requirement source section", post, corpusRequirementPath + "/versions", matrixJSON(map[string]any{"content": fmt.Sprintf(corpusDocumentBody, "Derived", "Derived."), "derived_from": absentSection}), corpusRecords, "GetReferenceDocumentVersion", bad, "reference document {reference} version 1 has no section anchor #two"},
		// System Designs and decisions.
		{"design", get, "/v1/system-designs/absent", "", nil, "GetSystemDesign", missing, "resource not found: system design absent"},
		{"design events", get, "/v1/system-designs/absent/events", "", nil, "GetSystemDesign", missing, "resource not found: system design absent"},
		{"design propose", post, "/v1/system-designs/absent/versions", matrixJSON(map[string]string{"content": fmt.Sprintf(corpusDesignBody, "Absent")}), nil, "ProposeSystemDesignVersion", missing, "resource not found: system design absent"},
		{"design confirm", post, "/v1/system-designs/absent/versions/1/confirm", "", nil, "ConfirmSystemDesignVersion", missing, "resource not found: system design absent"},
		{"design dismiss", post, "/v1/system-designs/absent/versions/1/dismiss", "", nil, "DismissSystemDesignVersion", missing, "resource not found: system design absent"},
		{"design archive", post, "/v1/system-designs/absent/archive", "{}", nil, "ArchiveSystemDesign", missing, "resource not found: system design absent"},
		{"design ID", post, "/v1/system-designs", matrixJSON(map[string]string{"id": "{design}", "title": "Other", "category": "Architecture", "content": fmt.Sprintf(corpusDesignBody, "Other")}), corpusRecords, "", conflict, `{"detail":"Conveyor accepts no new System Design. Propose a revision of an existing design, or record the rule in a requirement or a decision.","error":"system_design_creation_disabled"}`},
		{"design create", post, "/v1/system-designs", matrixJSON(map[string]string{"id": "design-new", "title": "New", "category": "Architecture", "content": fmt.Sprintf(corpusDesignBody, "New")}), nil, "", conflict, `{"detail":"Conveyor accepts no new System Design. Propose a revision of an existing design, or record the rule in a requirement or a decision.","error":"system_design_creation_disabled"}`},
		{"decision", get, "/v1/decisions/DEC-9", "", nil, "GetDecision", missing, "resource not found: decision DEC-9"},
		{"decision ID", post, "/v1/decisions", `{"id":"DEC-1","statement":"Again.","context":"Because.","alternatives_rejected":"None."}`, corpusRecords, "ProposeDecision", conflict, "decision id already exists: DEC-1"},
		{"decision confirm", post, "/v1/decisions/DEC-9/confirm", "", nil, "ConfirmDecision", missing, "confirm decision: resource not found: decision DEC-9"},
		{"decision dismiss", post, "/v1/decisions/DEC-9/dismiss", "", nil, "DismissDecision", missing, "dismiss decision: resource not found: decision DEC-9"},
		{"decision sweep", post, "/v1/decisions/DEC-9/sweep/requirement/absent/dismiss", "", nil, "DismissDecisionSupersessionSweep", missing, "dismiss decision supersession sweep: resource not found: decision sweep entry DEC-9/requirement/absent"},
		// Planning sessions.
		{"session", get, "/v1/planning-sessions/absent", "", nil, "GetPlanningSession", missing, "planning session absent not found"},
		{"session messages", get, "/v1/planning-sessions/absent/messages", "", nil, "GetPlanningSession", missing, "planning session absent not found"},
		{"session message", post, "/v1/planning-sessions/absent/messages", `{"content":"Hello"}`, planningService(false), "GetPlanningSession", missing, "planning session absent not found"},
		{"session attachment", post, corpusPlanningPath + "/messages", `{"message":{"role":"user","parts":[{"type":"text","text":"Read it."},{"type":"file","artifactId":"absent"}]}}`, planningService(false), "GetArtifactForPlanningSession", bad, "artifact absent is not owned by planning session {planning}"},
		{"session abandon", post, "/v1/planning-sessions/absent/abandon", "", nil, "AbandonPlanningSession", missing, "planning session absent not found"},
		{"session finalized", post, "/v1/planning-sessions/{finalized}/abandon", "", corpusRecords, "AbandonPlanningSession", conflict, "planning session {finalized} is already finalized"},
		{"session requirement", post, "/v1/planning-sessions", `{"goal":"requirement","requirement_context_id":"absent"}`, nil, "CreatePlanningSession", bad, "requirement absent not found"},
		{"session design", post, "/v1/planning-sessions", `{"goal":"requirement","system_design_context_id":"absent"}`, nil, "CreatePlanningSession", bad, "system design absent not found"},
		{"session goal", post, "/v1/planning-sessions", promotion("bundle", absentSource), nil, "", bad, "promotion requires a requirement goal"},
		{"session source", post, "/v1/planning-sessions", promotion("requirement", absentSource), nil, "GetReferenceDocumentVersion", bad, "validate promotion source: resource not found: reference document ref-absent"},
		{"bundle", get, "/v1/planning-bundles/absent", "", nil, "GetPlanningBundle", missing, "planning bundle absent: resource not found"},
		// Work orders, drift, lineage, plans, verification and intake.
		{"work order", get, "/v1/work-orders/absent", "", nil, "GetWorkOrder", missing, "work order not found"},
		{"drift", post, "/v1/monitor/drift/absent/resolve", resolve("conflict_resolved"), nil, "ResolveDrift", missing, "drift absent not found"},
		{"drift outcome", post, "/v1/monitor/drift/{drift}/resolve", resolve("other"), corpusRecords, "ResolveDrift", conflict, `unsupported audited reconciliation outcome "other"`},
		{"drift without design", post, "/v1/monitor/drift/{drift}/resolve", resolve("design_document_updated"), corpusRecords, "ResolveDrift", conflict, "drift {drift} cannot resolve as design_document_updated without a system design"},
		{"drift design version", post, "/v1/monitor/drift/{designdrift}/resolve", resolve("design_document_updated"), corpusRecords, "ResolveDrift", conflict, "drift {designdrift} requires a confirmed replacement version for system design {design}"},
		{"drift requirement", post, "/v1/monitor/drift/{drift}/resolve", resolve("requirements_amended"), corpusRecords, "ResolveDrift", invalid, "monitor requirement_id is missing: drift {drift} cannot resolve as requirements_amended"},
		{"lineage", get, "/v1/lineage/requirement/absent", "", nil, "LineageNodeExists", missing, "lineage node not found"},
		{"plan", get, "/v1/tasks/{task}/spec", "", nil, "GetLatestSpecVersion", missing, "spec not found"},
		{"verification", get, "/v1/tasks/absent/verification", "", nil, "GetTask", missing, "verification access refused"},
		{"intake missing", post, "/v1/tasks", `{"body":"work","repo":"app","depends_on":["absent"]}`, nil, "ValidateTaskDependencies", bad, `{"error":"invalid_dependencies","message":"invalid depends_on: dependency task absent not found"}`},
		{"intake duplicate", post, "/v1/tasks", `{"body":"work","repo":"app","depends_on":["{task}","{task}"]}`, nil, "ValidateTaskDependencies", bad, `{"error":"invalid_dependencies","message":"invalid depends_on: depends_on contains an empty or duplicate task id"}`},
		{"intake closed", post, "/v1/tasks", `{"body":"work","repo":"app","depends_on":["{delivery}"]}`, corpusRecords, "ValidateTaskDependencies", bad, `{"error":"invalid_dependencies","message":"invalid depends_on: dependency task {delivery} is not open"}`},
	} {
		t.Run(row.name, func(t *testing.T) {
			site := failureSite{method: row.method, path: row.path, body: row.body, prepare: row.prepare}
			f := site.prepared(t)
			captured := captureStandardLog(t)
			response := f.send(site)
			trace := f.faults.take()
			want := row.answer
			for name, value := range f.vars {
				want = strings.ReplaceAll(want, "{"+name+"}", value)
			}
			if response.Code != row.status || response.Body.String() != want+"\n" {
				t.Fatalf("status=%d body=%q, want %d %q", response.Code, response.Body, row.status, want)
			}
			if row.step != "" && !slices.Contains(trace, row.step) {
				t.Fatalf("the request ran %q, want %q", trace, row.step)
			}
			if strings.Contains(captured.String(), "failure") {
				t.Fatalf("log=%q, want no failure line", captured)
			}
		})
	}
}

// retiredStatement raises the high-water mark, so a lower ID that no version
// issued counts as retired.
func retiredStatement(t *testing.T, f *failureFixture) {
	t.Helper()
	corpusRecords(t, f)
	version := corpusRequirement("Matrix requirement", "Third.")
	version.RequirementID, version.Statements[0].ID = f.vars["requirement"], "REQ-5"
	if _, err := f.st.ProposeRequirementVersion(f.ctx, version); err != nil {
		t.Fatal(err)
	}
}

func archivedRequirement(t *testing.T, f *failureFixture) {
	t.Helper()
	corpusRecords(t, f)
	if err := f.st.ArchiveRequirement(f.ctx, f.vars["requirement"], "user:usr_owner", nil); err != nil {
		t.Fatal(err)
	}
}

// migrationSeed stores a requirement whose only version has no statements.
func migrationSeed(t *testing.T, f *failureFixture) {
	t.Helper()
	seed := core.RequirementVersion{Content: "# Seed\n\nOld text.", Origin: core.RequirementOriginFeatureMigration}
	if _, _, err := f.st.CreateRequirement(f.ctx, core.Requirement{ID: "req-seed", Title: "Seed"}, seed); err != nil {
		t.Fatal(err)
	}
}

// TestAbandonReportsAFailedSnapshotCleanup: the abandoned session's files stay
// on disk, which is a failure of the server and names no path.
func TestAbandonReportsAFailedSnapshotCleanup(t *testing.T) {
	site := failureSite{method: http.MethodPost, path: corpusPlanningPath + "/abandon", prepare: planningService(true)}
	f := site.prepared(t)
	captured := captureStandardLog(t)
	response := f.send(site)
	if trace := f.faults.take(); !slices.Contains(trace, "AbandonPlanningSession") {
		t.Fatalf("the request ran %q", trace)
	}
	if response.Code != http.StatusInternalServerError || response.Body.String() != genericFailure {
		t.Fatalf("status=%d body=%q, want 500 %q", response.Code, response.Body, genericFailure)
	}
	logged := captured.String()
	if strings.Count(logged, "httpapi: store failure: ") != 1 || !strings.Contains(logged, `request_id="replaced-`) || !strings.Contains(logged, "snapshots") || strings.Contains(logged, failingStoreCredential) {
		t.Fatalf("log=%q, want one failure line with the cause and without the credential", logged)
	}
}

// TestCreatedTaskKeepsItsContextWhenTheReadFails: the task exists when its
// context is read, so the answer stays a creation with the context that the
// request set, and a retry returns the same task.
func TestCreatedTaskKeepsItsContextWhenTheReadFails(t *testing.T) {
	var form strings.Builder
	fields := multipart.NewWriter(&form)
	for _, field := range [][2]string{{"task", `{"body":"work","repo":"app","requirement_ids":["{requirement}"]}`}, {"idempotency_key", "context-" + failingStoreCredential}} {
		if err := fields.WriteField(field[0], field[1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := fields.Close(); err != nil {
		t.Fatal(err)
	}
	site := failureSite{method: http.MethodPost, path: "/v1/tasks", prepare: corpusRecords, header: map[string]string{"Content-Type": fields.FormDataContentType()}, body: form.String()}
	control := site.prepared(t)
	if response := control.send(site); response.Code != http.StatusCreated || !slices.Contains(control.faults.take(), "ListTaskContextEvents") {
		t.Fatalf("control: status=%d body=%s", response.Code, response.Body)
	}
	f := site.prepared(t)
	captured := captureStandardLog(t)
	before, err := f.st.ListTasks(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	f.faults.step, f.faults.err = "ListTaskContextEvents", errors.New(failingStoreDriverText)
	response := f.send(site)
	if trace := f.faults.take(); !slices.Contains(trace, "ListTaskContextEvents") {
		t.Fatalf("the request ran %q, want the context read", trace)
	}
	var created core.Task
	decodeEnvironmentBody(t, response, &created)
	if response.Code != http.StatusCreated || len(created.Context.Requirements) != 1 || created.Context.Requirements[0].ID != f.vars["requirement"] {
		t.Fatalf("status=%d context=%+v, want 201 with the requested requirement", response.Code, created.Context)
	}
	lines := []string{}
	for _, line := range strings.Split(captured.String(), "\n") {
		if strings.Contains(line, failureMarker) {
			lines = append(lines, line)
		}
	}
	if len(lines) != 1 || !strings.Contains(lines[0], `request_id="replaced-`) || !strings.Contains(lines[0], created.ID) || strings.Contains(captured.String(), failingStoreCredential) || strings.Contains(captured.String(), unsafeRequestID) {
		t.Fatalf("log=%q, want one redacted line with the request ID", captured)
	}
	f.faults.err = nil
	var retried core.Task
	again := f.send(site)
	decodeEnvironmentBody(t, again, &retried)
	after, err := f.st.ListTasks(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if again.Code != http.StatusOK || retried.ID != created.ID || len(after) != len(before)+1 {
		t.Fatalf("retry: status=%d task=%s tasks=%d, want 200 %s and %d", again.Code, retried.ID, len(after), created.ID, len(before)+1)
	}
}

// TestPlanningSessionCreationClassifiesItsReads: a failed settings, credential
// or repository read keeps its own answer, except when it holds a database
// failure or an interrupted read.
func TestPlanningSessionCreationClassifiesItsReads(t *testing.T) {
	type readFault struct {
		name   string
		err    error
		status int
	}
	// The network reports this timeout, which is no context.DeadlineExceeded.
	timedOutRead := &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}
	refusedDial := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("the remedy is here")}
	for _, step := range []string{"settings", "credential", "pin"} {
		faults := []readFault{
			{"ordinary", errors.New("the remedy is here"), http.StatusBadRequest},
			{"database", fmt.Errorf("%s: %w", failingStoreDriverText, store.ErrBackendOperation), http.StatusInternalServerError},
			{"retryable", fmt.Errorf("%s: %w", failingStoreDriverText, store.ErrRetryable), http.StatusInternalServerError},
			{"canceled", fmt.Errorf("%s: %w", failingStoreDriverText, context.Canceled), http.StatusInternalServerError},
			{"timed out", fmt.Errorf("%s: %w", failingStoreDriverText, context.DeadlineExceeded), http.StatusInternalServerError},
			{"network timeout", fmt.Errorf("%s: %w", failingStoreDriverText, timedOutRead), http.StatusInternalServerError},
			{"forge timeout", fmt.Errorf("%s: %w", failingStoreDriverText, &github.Error{Category: github.ForgeRequest, Err: timedOutRead}), http.StatusInternalServerError},
			{"forge network", &github.Error{Category: github.ForgeRequest, Err: refusedDial}, http.StatusBadRequest},
		}
		if step == "pin" {
			// Only GitHub is behind the pin, so its refused connection keeps its answer.
			faults = append(faults, readFault{"network", refusedDial, http.StatusBadRequest})
		}
		for _, fault := range faults {
			t.Run(step+"/"+fault.name, func(t *testing.T) {
				reached := ""
				fail := func(at string) error {
					reached = at
					if at == step {
						return fault.err
					}
					return nil
				}
				site := failureSite{method: http.MethodPost, path: "/v1/planning-sessions", body: `{"goal":"bundle"}`, prepare: func(_ *testing.T, f *failureFixture) {
					cfg := &config.Config{Workspace: "alpha", Repos: []config.Repo{{Name: "app", URL: "https://github.com/org/app", Base: "main"}}, PlanningModels: []string{"planner"},
						ExecutionSettings: &config.ContextualExecutionSettings{ControlPlane: config.ControlPlaneSettings{Planning: config.PlanningSettings{Model: "planner"}}}}
					f.server.Planning = &planning.Service{Store: f.faults, Git: gitx.NewManager(pinAPI{fail: fail}, 0),
						ConfigProvider:    func(context.Context) (*config.Config, error) { return cfg, fail("settings") },
						CredentialContext: func(ctx context.Context, _ string) (context.Context, error) { return ctx, fail("credential") }}
				}}
				f := site.prepared(t)
				captured := captureStandardLog(t)
				response := f.send(site)
				if reached != step {
					t.Fatalf("the request reached %q, want %q", reached, step)
				}
				if trace := f.faults.take(); slices.Contains(trace, "CreatePlanningSession") {
					t.Fatalf("the request ran %q, want no session", trace)
				}
				if response.Code != fault.status {
					t.Fatalf("status=%d body=%q, want %d", response.Code, response.Body, fault.status)
				}
				if fault.status == http.StatusBadRequest {
					if !strings.Contains(response.Body.String(), "the remedy is here") || strings.Contains(captured.String(), "failure") {
						t.Fatalf("body=%q log=%q, want the remedy and no failure line", response.Body, captured)
					}
					return
				}
				if response.Body.String() != genericFailure {
					t.Fatalf("body=%q, want %q", response.Body, genericFailure)
				}
				requireOneFailureLine(t, fault.name, captured.String(), site)
			})
		}
	}
}

// pinAPI answers only the commit read that pins a repository.
type pinAPI struct {
	gitx.SnapshotAPI
	fail func(string) error
}

func (api pinAPI) ResolveCommit(context.Context, string, string) (string, error) {
	return strings.Repeat("a", 40), api.fail("pin")
}

// TestLineageReadsAcceptIDsWithASlash: the walk, impact and related reads decode
// the record ID exactly once.
func TestLineageReadsAcceptIDsWithASlash(t *testing.T) {
	f := newFailureFixture(t)
	linkedPath(t, f)
	for i, id := range []string{"team/checkout", "team%2Fcheckout", "team/a%2Fb", "team%41", "team checkout"} {
		title := fmt.Sprintf("Slash %d", i)
		if _, _, err := f.st.CreateRequirement(f.ctx, core.Requirement{ID: id, Title: title}, corpusRequirement(title, "Hold.")); err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.st.ConfirmRequirementVersion(f.ctx, id, 1); err != nil {
			t.Fatal(err)
		}
	}
	for _, read := range []struct {
		name, path, root string
		status           int
	}{
		{"path", "repository_path/" + url.PathEscape("app:internal/httpapi/**"), "app:internal/httpapi/**", 200},
		{"walk", "requirement/team%2Fcheckout", "team/checkout", 200},
		{"impact", "requirement/team%2Fcheckout/impact", "team/checkout", 200},
		{"related", "requirement/team%2Fcheckout/related", "team/checkout", 200},
		{"walk percent", "requirement/team%252Fcheckout", "team%2Fcheckout", 200},
		{"impact percent", "requirement/team%252Fcheckout/impact", "team%2Fcheckout", 200},
		{"related percent", "requirement/team%252Fcheckout/related", "team%2Fcheckout", 200},
		// The router matches the encoded path here, which is decoded once.
		{"walk both", "requirement/team%2Fa%252Fb", "team/a%2Fb", 200},
		{"impact both", "requirement/team%2Fa%252Fb/impact", "team/a%2Fb", 200},
		{"related both", "requirement/team%2Fa%252Fb/related", "team/a%2Fb", 200},
		// The router matches the decoded path here, so a second decoding would
		// look for teamA.
		{"decoded path", "requirement/team%2541", "team%41", 200},
		{"space", "requirement/team%20checkout", "team checkout", 200},
		{"unknown walk", "requirement/team%2Fabsent", "", 404},
		{"unknown impact", "requirement/team%2Fabsent/impact", "", 404},
		{"unknown related", "requirement/team%2Fabsent/related", "", 404},
		// The route holds one segment for the ID, so a plain slash matches none.
		{"plain slash", "requirement/team/checkout", "", 404},
	} {
		t.Run(read.name, func(t *testing.T) {
			response := f.send(failureSite{method: http.MethodGet, path: "/v1/lineage/" + read.path})
			if response.Code != read.status {
				t.Fatalf("status=%d body=%s, want %d", response.Code, response.Body, read.status)
			}
			if read.status == http.StatusOK && !strings.Contains(response.Body.String(), `"id":`+matrixJSON(read.root)) {
				t.Fatalf("body=%s, want the root %q", response.Body, read.root)
			}
		})
	}
}
