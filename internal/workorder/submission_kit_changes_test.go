package workorder

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

type approvedKitStore struct {
	store.VerificationKitProposalStore
	approved []store.VerificationKitProposal
}

func (s approvedKitStore) ApprovedVerificationKitBaseline(context.Context, string) ([]store.VerificationKitProposal, error) {
	return s.approved, nil
}

func (s approvedKitStore) MergedVerificationKitChanges(context.Context, string) ([]store.VerificationKitChangeApproval, error) {
	return nil, nil
}

// A submission that removes an approved kit goes on to its next stage, and its
// result says that the merge waits for a person.
func TestSubmissionReportsAHeldKitChange(t *testing.T) {
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	f := documentationSubmission(t, "absent", "", []string{"internal/server.go"})
	at := time.Now()
	f.service.Dispatcher.KitApprovals = approvedKitStore{approved: []store.VerificationKitProposal{{ID: "vkp_one", DecidedAt: &at, State: store.VerificationKitApproved,
		VerificationKitProposalInput: store.VerificationKitProposalInput{Repository: f.task.Repo, KitID: "checkout", SourceSHA: strings.Repeat("c", 40), KitDigest: strings.Repeat("1", 64)}}}}
	f.service.Dispatcher.ViewPullRequest = func(context.Context, string, string) (github.PullRequest, error) {
		return github.PullRequest{Number: 1, State: "open", BaseSHA: base, MergeCommitSHA: head, HeadSHA: head}, nil
	}
	f.service.Dispatcher.MergeBase = func(context.Context, string, string, string) (string, error) { return base, nil }
	f.service.Dispatcher.KitBaseHead = func(context.Context, string, string) (string, string) { return base, "present" }
	f.service.Dispatcher.CommitParents = func(context.Context, string, string) ([]string, error) { return []string{base, head}, nil }
	f.service.Dispatcher.DiscoverKits = func(_ context.Context, _, sha string) github.VerificationDiscovery {
		switch sha {
		case base:
			return github.VerificationDiscovery{State: "present", ManifestHash: "hash", Manifest: &verification.Manifest{SchemaVersion: 1, Kits: []verification.Kit{{ID: "checkout"}}}}
		case head:
			return github.VerificationDiscovery{State: "no_manifest"}
		}
		return github.VerificationDiscovery{State: "unknown_revision"}
	}
	result, err := f.service.SubmitForReview(f.ctx, f.job.ID, "implementer", head)
	if err != nil {
		t.Fatalf("the hold refused the submission: %v", err)
	}
	held, _ := result["verification_kit_changes"].(*dispatch.VerificationKitChanges)
	if held == nil || held.State != dispatch.KitChangesApprovalRequired || held.ChangeDigest == "" || held.Kits[0].KitID != "checkout" {
		t.Fatalf("result %+v", result)
	}
	task, err := f.st.GetTask(f.ctx, f.task.ID)
	if err != nil || result["await_review"] != true || (task.NextStage != core.StageReview && task.NextStage != core.StageVerify) {
		t.Fatalf("task %+v after the submission, %v", task, err)
	}
}
