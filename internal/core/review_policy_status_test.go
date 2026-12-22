package core

import (
	"strings"
	"testing"
)

// The policy status row lifecycle (component-git-delivery invariant 37).
func TestReviewPolicyStatusTransitions(t *testing.T) {
	allowed := map[[2]ReviewPolicyStatusState]bool{}
	for from, targets := range reviewPolicyStatusTransitions {
		for _, to := range targets {
			allowed[[2]ReviewPolicyStatusState{from, to}] = true
		}
	}
	states := []ReviewPolicyStatusState{ReviewPolicyStatusQueued, ReviewPolicyStatusRetrying, ReviewPolicyStatusPublished, ReviewPolicyStatusFailed}
	for _, from := range states {
		for _, to := range states {
			err := TransitionReviewPolicyStatus(from, to)
			if allowed[[2]ReviewPolicyStatusState{from, to}] != (err == nil) {
				t.Errorf("%s -> %s err=%v", from, to, err)
			}
		}
	}
	// A failed row is reopened or retried, never marked published without
	// an attempt.
	if TransitionReviewPolicyStatus(ReviewPolicyStatusFailed, ReviewPolicyStatusPublished) == nil {
		t.Fatal("a failed row moved straight to published")
	}
	if TransitionReviewPolicyStatus("", ReviewPolicyStatusQueued) == nil {
		t.Fatal("an unknown state moved")
	}
}

func TestReviewPolicyStatusValidate(t *testing.T) {
	good := ReviewPolicyStatus{TaskID: "t", HeadSHA: "h", Desired: PolicyStatusPending, State: ReviewPolicyStatusQueued, ForgeAuthorClass: ForgeAuthorWorkspace}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	// Every row but the author class rows has the valid class, so each row
	// fails for the reason it names.
	for name, tc := range map[string]struct {
		row  ReviewPolicyStatus
		want string
	}{
		"NoTask":              {ReviewPolicyStatus{HeadSHA: "h", Desired: PolicyStatusPending, State: ReviewPolicyStatusQueued, ForgeAuthorClass: ForgeAuthorWorkspace}, "needs a task and a head"},
		"BlankHead":           {ReviewPolicyStatus{TaskID: "t", HeadSHA: " ", Desired: PolicyStatusPending, State: ReviewPolicyStatusQueued, ForgeAuthorClass: ForgeAuthorWorkspace}, "needs a task and a head"},
		"FailureDesired":      {ReviewPolicyStatus{TaskID: "t", HeadSHA: "h", Desired: "failure", State: ReviewPolicyStatusQueued, ForgeAuthorClass: ForgeAuthorWorkspace}, `desired state "failure"`},
		"PublishedWithout":    {ReviewPolicyStatus{TaskID: "t", HeadSHA: "h", Desired: PolicyStatusSuccess, State: ReviewPolicyStatusPublished, ForgeAuthorClass: ForgeAuthorWorkspace}, "names the state GitHub accepted"},
		"BadPublished":        {ReviewPolicyStatus{TaskID: "t", HeadSHA: "h", Desired: PolicyStatusSuccess, Published: "error", State: ReviewPolicyStatusPublished, ForgeAuthorClass: ForgeAuthorWorkspace}, `published state "error"`},
		"UnknownLifecycleRow": {ReviewPolicyStatus{TaskID: "t", HeadSHA: "h", Desired: PolicyStatusSuccess, State: "skipped", ForgeAuthorClass: ForgeAuthorWorkspace}, `state "skipped" is unknown`},
		"NoAuthor":            {ReviewPolicyStatus{TaskID: "t", HeadSHA: "h", Desired: PolicyStatusPending, State: ReviewPolicyStatusQueued}, `author class ""`},
		"ExecutingUserAuthor": {ReviewPolicyStatus{TaskID: "t", HeadSHA: "h", Desired: PolicyStatusPending, State: ReviewPolicyStatusQueued, ForgeAuthorClass: ForgeAuthorExecutingUser}, `author class "executing_user"`},
		"UnknownAuthor":       {ReviewPolicyStatus{TaskID: "t", HeadSHA: "h", Desired: PolicyStatusPending, State: ReviewPolicyStatusQueued, ForgeAuthorClass: "host"}, `author class "host"`},
	} {
		if err := tc.row.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s err=%v, want %q", name, err, tc.want)
		}
	}
}

func TestMergeBypassValidate(t *testing.T) {
	good := MergeBypass{ForgeActor: UnknownForgeActor, HeadSHA: "h", MissingAgentReviews: 1}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, bypass := range map[string]MergeBypass{
		"NoHead":         {ForgeActor: "a", MissingHumanApprovals: 1},
		"NoActor":        {HeadSHA: "h", MissingHumanApprovals: 1},
		"NothingMissing": {ForgeActor: "a", HeadSHA: "h"},
		"Negative":       {ForgeActor: "a", HeadSHA: "h", MissingHumanApprovals: -1, MissingAgentReviews: 1},
	} {
		if err := bypass.Validate(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	for _, only := range []MergeBypass{
		{ForgeActor: "a", HeadSHA: "h", TrustedAuthorApprovalNeeded: true},
		{ForgeActor: "a", HeadSHA: "h", NonAuthorApprovalNeeded: true},
		{ForgeActor: "a", HeadSHA: "h", AuthorWaiverNeeded: true},
	} {
		if err := only.Validate(); err != nil {
			t.Errorf("an author condition alone was refused: %+v %v", only, err)
		}
	}
}
