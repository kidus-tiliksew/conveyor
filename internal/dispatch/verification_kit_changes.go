package dispatch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	github "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

// The states of a pull request's effect on approved verification kits.
const (
	KitChangesUnchanged        = "unchanged"
	KitChangesApprovalRequired = "approval_required"
	KitChangesApproved         = "approved"
	KitChangesUnavailable      = "unavailable"
)

const (
	// MergeReadinessKitChanges is the readiness of a pull request that can
	// merge on GitHub while its kit change still holds it.
	MergeReadinessKitChanges = "KIT_CHANGE_HELD"

	MergeKitChangeCode        = "merge_kit_change_unapproved"
	MergeKitChangesUnreadCode = "merge_kit_changes_unread"
	KitChangeStaleCode        = "kit_change_stale"
	KitChangeNotRequiredCode  = "kit_change_not_required"
	KitChangeTaskClosedCode   = "kit_change_task_closed"
	KitChangeNotApprovedCode  = "kit_change_task_not_approved"
	// KitChangePullRequestDoneCode refuses a decision that comes after GitHub
	// finished the pull request.
	KitChangePullRequestDoneCode = "kit_change_pull_request_finished"
	KitChangeRejectedCode        = "kit_change_rejected"
	KitChangeDecidedCode         = "kit_change_already_approved"
	kitChangeUnchangedApproval   = "Conveyor recorded no approval of the kit change."
	kitChangeUnchangedTask       = "Conveyor rejected nothing, and the task stays as it was."
	kitChangeApprovedKits        = "The pull request changes or removes approved verification checks: "

	// kitMergePending is the reason of a hold while GitHub has no test merge of
	// the current base branch and head, and kitMergeConflict of one that has
	// none because the two conflict.
	kitMergePending  = "merge_result_pending"
	kitMergeConflict = "conflicting"
	// kitBaseChanged is the reason of a hold on a pull request that goes to
	// another branch than its task.
	kitBaseChanged = "base_changed"
	// kitMergeResultReads bounds the reads of a test merge that GitHub still
	// makes. The waits between them grow by kitMergeResultWait.
	kitMergeResultReads = 3
	kitMergeResultWait  = 200 * time.Millisecond

	// kitChangesUnreadFailure is the fixed text that the wait for a retry shows.
	kitChangesUnreadFailure = "The comparison with the approved verification checks failed."

	kitChangesReadLimit = 30 * time.Second
	maxKitSnapshots     = 16
)

var (
	// ErrKitChangeHeld reports a merge that waits for a person to approve a
	// change to an approved verification kit.
	ErrKitChangeHeld = errors.New("a change to an approved verification kit needs a person's approval")
	// errKitStoreMissing keeps a missing reader from passing as an empty set of
	// approvals.
	errKitStoreMissing = errors.New("verification kit approvals are not available on this store")
)

// KitChangeSummary groups the protected differences of one kit.
type KitChangeSummary struct {
	KitID     string                   `json:"kit_id"`
	Exercises []string                 `json:"exercises"`
	Paths     []string                 `json:"paths"`
	Changes   []verification.KitChange `json:"changes"`
}

// KitChangeApproval is the recorded decision as a reader sees it.
type KitChangeApproval struct {
	ApprovedBy string    `json:"approved_by"`
	ApprovedAt time.Time `json:"approved_at"`
	Reason     string    `json:"reason,omitempty"`
}

// VerificationKitChanges states what a task's pull request does to the
// approved kits of its repository.
type VerificationKitChanges struct {
	TaskID       string             `json:"task_id"`
	Repository   string             `json:"repository"`
	PullRequest  int                `json:"pull_request,omitempty"`
	BaseSHA      string             `json:"base_sha,omitempty"`
	MergeBaseSHA string             `json:"merge_base_sha,omitempty"`
	HeadSHA      string             `json:"head_sha,omitempty"`
	State        string             `json:"state"`
	Reason       string             `json:"reason,omitempty"`
	Message      string             `json:"message"`
	ChangeDigest string             `json:"change_digest,omitempty"`
	ApprovalIDs  []string           `json:"approval_ids"`
	Kits         []KitChangeSummary `json:"kits"`
	Approval     *KitChangeApproval `json:"approval,omitempty"`
	NextStep     *core.RefusalStep  `json:"next_step,omitempty"`

	change store.VerificationKitChange
	// finished says that the pull request already merged or closed on GitHub.
	finished bool
}

// Held reports whether the pull request must not merge now.
func (c VerificationKitChanges) Held() bool {
	return c.State != KitChangesUnchanged && c.State != KitChangesApproved
}

// KitChangeHold is the part of a hold that merge readiness carries.
type KitChangeHold struct {
	State        string `json:"state"`
	Reason       string `json:"reason,omitempty"`
	Message      string `json:"message"`
	ChangeDigest string `json:"change_digest,omitempty"`
}

func (c VerificationKitChanges) hold() KitChangeHold {
	return KitChangeHold{State: c.State, Reason: c.Reason, Message: c.Message, ChangeDigest: c.ChangeDigest}
}

// kitSnapshotCache keeps the declared kits of a few commits. A commit's
// content never changes, so a kept entry is never out of date. It holds no
// decision: every caller reads the approvals again. The zero value is ready.
type kitSnapshotCache struct {
	mu        sync.Mutex
	snapshots map[string]verification.KitSnapshot
}

func (c *kitSnapshotCache) get(key string) (verification.KitSnapshot, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	snapshot, ok := c.snapshots[key]
	return snapshot, ok
}

func (c *kitSnapshotCache) put(key string, snapshot verification.KitSnapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.snapshots == nil || len(c.snapshots) >= maxKitSnapshots {
		c.snapshots = map[string]verification.KitSnapshot{}
	}
	c.snapshots[key] = snapshot
}

// kitReadError is a comparison that lacks evidence. reason is a stable word
// that a reader can act on.
type kitReadError struct {
	reason string
	err    error
}

func (e *kitReadError) Error() string {
	if e.err != nil {
		return e.reason + ": " + e.err.Error()
	}
	return e.reason
}
func (e *kitReadError) Unwrap() error { return e.err }

// kitSnapshot reads the kits that one commit declares. Only an answer that
// settles what the commit holds becomes a snapshot.
func (d *Dispatcher) kitSnapshot(ctx context.Context, workspace, githubRepo, sha string) (verification.KitSnapshot, error) {
	key := strings.Join([]string{workspace, strings.ToLower(githubRepo), sha}, "\x00")
	if snapshot, ok := d.kitSnapshots.get(key); ok {
		return snapshot, nil
	}
	if d.DiscoverKits == nil {
		return verification.KitSnapshot{}, &kitReadError{reason: "no_app"}
	}
	found := d.DiscoverKits(ctx, githubRepo, sha)
	snapshot := verification.KitSnapshot{Revision: sha, ManifestHash: found.ManifestHash, Manifest: found.Manifest, Trees: found.Trees}
	switch {
	case ctx.Err() != nil:
		return verification.KitSnapshot{}, &kitReadError{reason: "transport", err: ctx.Err()}
	case found.State == "no_manifest":
		snapshot.ManifestHash, snapshot.Manifest, snapshot.Trees = "", nil, nil
	case found.State == "present" && found.Manifest != nil && found.ManifestHash != "":
	case found.State == "malformed" && found.ManifestHash != "":
		// The manifest was read whole. Its faults are the commit's own.
	case found.State == "present" || found.State == "":
		return verification.KitSnapshot{}, &kitReadError{reason: "unavailable"}
	default:
		return verification.KitSnapshot{}, &kitReadError{reason: found.State}
	}
	d.kitSnapshots.put(key, snapshot)
	return snapshot, nil
}

// kitMergeResult names the two commits that the guard compares: the base branch
// and what the merge makes of it.
// finished says that the pull request already merged or closed.
type kitMergeResult struct {
	base, result string
	finished     bool
}

func pullRequestFinished(pr github.PullRequest) bool {
	return pr.Merged || strings.EqualFold(pr.State, "closed")
}

// readKitMergeResult finds the merge of an open pull request that GitHub
// already made as a test. Conveyor asks GitHub for the same kind of merge, so
// its tree is what would land, whatever Git does with a rename or with edits on
// both sides. The test merge counts only when it combines this head with the
// base branch as it is now. GitHub makes it again after either one moves, and
// a new read of the pull request asks for that.
//
// The caller merges pr by its number, so every read here keeps to that number,
// head and base branch. Another pull request of the same head can go to a
// branch without the kit and says nothing about this one. For the same reason a
// pull request to another branch than the task's gives no evidence.
func (d *Dispatcher) readKitMergeResult(ctx context.Context, githubRepo string, task core.Task, pr github.PullRequest) (kitMergeResult, error) {
	none := kitMergeResult{}
	if pr.HeadSHA == "" {
		return none, &kitReadError{reason: "head_unknown"}
	}
	if d.KitPullRequest == nil || d.CommitParents == nil || d.KitBaseHead == nil || d.MergeBase == nil {
		return none, &kitReadError{reason: "no_app"}
	}
	branch := cmp.Or(pr.BaseRef, task.BaseBranch)
	if !pr.Merged && task.BaseBranch != "" && branch != task.BaseBranch {
		return none, &kitReadError{reason: kitBaseChanged}
	}
	number, head := pr.Number, pr.HeadSHA
	for attempt := 0; ; attempt++ {
		if pr.Mergeable == "CONFLICTING" && !pr.Merged {
			return none, &kitReadError{reason: kitMergeConflict}
		}
		if pr.MergeCommitSHA != "" && (pr.Merged || pr.Mergeable != "UNKNOWN") {
			parents, err := d.CommitParents(ctx, githubRepo, pr.MergeCommitSHA)
			if err != nil {
				return none, &kitReadError{reason: "comparison_unread", err: err}
			}
			if pr.Merged && len(parents) > 0 {
				return kitMergeResult{parents[0], pr.MergeCommitSHA, true}, nil
			}
			tip, state := d.KitBaseHead(ctx, githubRepo, branch)
			if state != "present" {
				return none, &kitReadError{reason: cmp.Or(state, "unavailable")}
			}
			if slices.Equal(parents, []string{tip, head}) {
				return kitMergeResult{tip, pr.MergeCommitSHA, pullRequestFinished(pr)}, nil
			}
		}
		if attempt == kitMergeResultReads-1 {
			return none, &kitReadError{reason: kitMergePending}
		}
		select {
		case <-ctx.Done():
			return none, &kitReadError{reason: "transport", err: ctx.Err()}
		case <-time.After(time.Duration(attempt+1) * kitMergeResultWait):
		}
		again, err := d.KitPullRequest(ctx, githubRepo, number)
		switch {
		case err != nil:
			return none, &kitReadError{reason: "pull_request_unread", err: err}
		case again.Number != number:
			return none, &kitReadError{reason: "pull_request_changed"}
		case again.HeadSHA != head:
			return none, &kitReadError{reason: "head_moved"}
		case cmp.Or(again.BaseRef, branch) != branch:
			return none, &kitReadError{reason: kitBaseChanged}
		}
		pr = again
	}
}

// kitContract is one approved source of protection with its identity.
type kitContract struct {
	id       string
	contract verification.KitContract
}

// protectKit works out what a person approved of one kit that the base
// declares. An exact digest match covers the whole kit. Otherwise the base
// holds later additions, and each approved commit shows which parts were
// approved. A commit that GitHub no longer has cannot show that, so the whole
// kit stays protected.
func (d *Dispatcher) protectKit(ctx context.Context, workspace, githubRepo, kitID string, base verification.KitSnapshot, approvals []store.VerificationKitProposal, merged []store.VerificationKitChangeApproval) (whole bool, contracts []kitContract, err error) {
	_, digest, _, err := base.KitAt(kitID)
	if err != nil {
		return false, nil, err
	}
	for _, approval := range approvals {
		if approval.KitID == kitID && digest != "" && approval.KitDigest == digest {
			whole = true
			contracts = append(contracts, kitContract{id: approval.ID})
		}
	}
	if whole {
		return true, contracts, nil
	}
	for _, approval := range approvals {
		if approval.KitID != kitID {
			continue
		}
		snapshot, readErr := d.kitSnapshot(ctx, workspace, githubRepo, approval.SourceSHA)
		var unread *kitReadError
		if errors.As(readErr, &unread) && unread.reason != "unknown_revision" {
			return false, nil, readErr
		}
		contract, sourceDigest, found, err := snapshot.KitAt(kitID)
		if err != nil {
			return false, nil, err
		}
		if !found || sourceDigest != approval.KitDigest {
			whole = true
		}
		contracts = append(contracts, kitContract{approval.ID, contract})
	}
	for _, approval := range merged {
		for _, change := range approval.Changes {
			if contract := change.Contract(); change.KitID == kitID && contract != nil {
				contracts = append(contracts, kitContract{approval.ChangeDigest, contract})
			}
		}
	}
	return whole, contracts, nil
}

// compareKitsForMerge finds the protected differences of one pull request and
// the approvals that protect them. finished says that the pull request merged or
// closed by the last read. It reads GitHub only for a repository with
// an approved kit, and the approved commits only for a kit that differs.
func (d *Dispatcher) compareKitsForMerge(ctx context.Context, kits store.VerificationKitProposalStore, task core.Task, githubRepo string, events []core.Event, pr github.PullRequest, approvals []store.VerificationKitProposal) (change store.VerificationKitChange, finished bool, err error) {
	workspace, _ := store.WorkspaceFromContext(ctx)
	change = store.VerificationKitChange{WorkspaceID: workspace, Repository: task.Repo, TaskID: task.ID, PullRequest: pr.Number, HeadSHA: pr.HeadSHA, ApprovalIDs: []string{}, Changes: []verification.KitChange{}}
	ctx, cancel := context.WithTimeout(ctx, kitChangesReadLimit)
	defer cancel()
	merge, err := d.readKitMergeResult(ctx, githubRepo, task, pr)
	if err != nil {
		return change, finished, err
	}
	finished = merge.finished
	// The branch point and the recorded base stay the same while other work
	// reaches the base branch, so such work does not void a decision.
	if change.MergeBaseSHA, err = d.MergeBase(ctx, githubRepo, merge.base, change.HeadSHA); err != nil {
		return change, finished, &kitReadError{reason: "comparison_unread", err: err}
	}
	change.BaseSHA = cmp.Or(store.RecordedHeadBase(events, pr.HeadSHA), change.MergeBaseSHA)
	base, err := d.kitSnapshot(ctx, workspace, githubRepo, merge.base)
	if err != nil {
		return change, finished, err
	}
	result, err := d.kitSnapshot(ctx, workspace, githubRepo, merge.result)
	if err != nil {
		return change, finished, err
	}
	// Most pull requests touch no approved kit, and this pass needs no approved
	// commit to tell.
	protected := map[string]verification.KitProtection{}
	for _, approval := range approvals {
		protected[approval.KitID] = verification.KitProtection{Whole: true}
	}
	touched, err := verification.CompareKits(base, result, protected)
	if err != nil || len(touched) == 0 {
		return change, finished, err
	}
	merged, err := kits.MergedVerificationKitChanges(ctx, task.Repo)
	if err != nil {
		return change, finished, err
	}
	protected = map[string]verification.KitProtection{}
	sources := map[string][]kitContract{}
	for _, candidate := range touched {
		id := candidate.KitID
		if _, done := protected[id]; done {
			continue
		}
		whole, contracts, err := d.protectKit(ctx, workspace, githubRepo, id, base, approvals, merged)
		if err != nil {
			return change, finished, err
		}
		protection := verification.KitProtection{Whole: whole}
		for _, source := range contracts {
			if source.contract != nil {
				protection.Contracts = append(protection.Contracts, source.contract)
			}
		}
		protected[id], sources[id] = protection, contracts
	}
	if change.Changes, err = verification.CompareKits(base, result, protected); err != nil {
		return change, finished, err
	}
	for _, difference := range change.Changes {
		for _, source := range sources[difference.KitID] {
			if source.contract == nil || protected[difference.KitID].Whole || source.contract.Covers(difference) {
				change.ApprovalIDs = append(change.ApprovalIDs, source.id)
			}
		}
	}
	slices.Sort(change.ApprovalIDs)
	change.ApprovalIDs = slices.Compact(change.ApprovalIDs)
	return change, finished, nil
}

// approvedKits reads every approved kit of a repository.
func (d *Dispatcher) approvedKits(ctx context.Context, repository string) (store.VerificationKitProposalStore, []store.VerificationKitProposal, error) {
	if d.KitApprovals == nil {
		if d.Store.IsDurable() {
			return nil, nil, errKitStoreMissing
		}
		// An in-memory fixture that wraps its store holds no kit approval.
		return nil, nil, nil
	}
	approvals, err := d.KitApprovals.ApprovedVerificationKitBaseline(ctx, repository)
	return d.KitApprovals, approvals, err
}

func unchangedKits(task core.Task) VerificationKitChanges {
	return VerificationKitChanges{TaskID: task.ID, Repository: task.Repo, State: KitChangesUnchanged, Message: "The pull request leaves every approved verification check as it is.", ApprovalIDs: []string{}, Kits: []KitChangeSummary{}}
}

// kitChanges compares pr with the approved kits and reads the decision on the
// result. A failed store read is an error. Missing GitHub evidence is the
// unavailable state, which holds the merge.
func (d *Dispatcher) kitChanges(ctx context.Context, task core.Task, githubRepo string, pr github.PullRequest) (VerificationKitChanges, error) {
	out := unchangedKits(task)
	out.PullRequest, out.BaseSHA, out.HeadSHA = pr.Number, pr.BaseSHA, pr.HeadSHA
	out.finished = pullRequestFinished(pr)
	kits, approvals, err := d.approvedKits(ctx, task.Repo)
	if err != nil || len(approvals) == 0 {
		return out, err
	}
	events, err := d.Store.ListEvents(ctx, task.ID)
	if err != nil {
		return out, err
	}
	change, finished, err := d.compareKitsForMerge(ctx, kits, task, githubRepo, events, pr, approvals)
	out.finished = out.finished || finished
	var unread *kitReadError
	if errors.As(err, &unread) {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		log.Printf("[task %s] compare approved verification kits: %s", task.ID, store.DriverLogMessage(unread.Error()))
		return out.unavailable(unread.reason), nil
	}
	if err != nil {
		return out, err
	}
	out.BaseSHA, out.MergeBaseSHA = change.BaseSHA, change.MergeBaseSHA
	if len(change.Changes) == 0 {
		return out, nil
	}
	out.change, out.ApprovalIDs, out.ChangeDigest, out.Kits = change, change.ApprovalIDs, change.Digest(), summarizeKitChanges(change.Changes)
	names := []string{}
	for _, kit := range out.Kits {
		names = append(names, kit.KitID)
	}
	if approval, ok := store.VerificationKitChangeApprovalFor(events, change); ok {
		out.State, out.Message = KitChangesApproved, "A person approved this change to approved verification checks: "+strings.Join(names, ", ")+"."
		out.Approval = &KitChangeApproval{ApprovedBy: approval.ApprovedBy, ApprovedAt: approval.ApprovedAt, Reason: approval.Reason}
		return out, nil
	}
	out.State, out.Message = KitChangesApprovalRequired, kitChangeApprovedKits+strings.Join(names, ", ")+"."
	out.NextStep = core.OperatorStep("Read the kit changes of the task. Approve them, or ask the agent to restore the checks. A person who can decide gates must do this.", "conveyor task status "+task.ID)
	return out, nil
}

func (c VerificationKitChanges) unavailable(reason string) VerificationKitChanges {
	c.State, c.Reason = KitChangesUnavailable, reason
	mergeBase := core.OperatorStep("Ask the agent to merge the base branch into the pull request and submit it again.", "conveyor task status "+c.TaskID)
	switch reason {
	case kitMergePending:
		c.Message = "GitHub has not finished its test merge with the current base branch, so Conveyor cannot compare the approved verification checks yet."
		c.NextStep = core.FactoryStep("Conveyor reads the test merge again at its next read or merge attempt.")
		return c
	case kitMergeConflict:
		c.Message = "The pull request has a merge conflict with its base branch, so Conveyor cannot compare the approved verification checks."
		c.NextStep = mergeBase
		return c
	}
	if reason == kitBaseChanged {
		c.Message = "The pull request goes to another branch than its task, so Conveyor cannot compare the approved verification checks."
		c.NextStep = core.OperatorStep("Set the base branch of the pull request on GitHub back to the base branch of the task.", "conveyor task status "+c.TaskID)
		return c
	}
	if reason == "no_pull_request" {
		c.Message = "The task has no pull request to compare with the approved verification checks."
		return c
	}
	c.Message = "Conveyor could not compare the pull request with the approved verification checks (" + reason + ")."
	c.NextStep = core.OperatorStep("Check that the workspace GitHub App can read the repository. Then read the kit changes of the task again.", "conveyor task status "+c.TaskID)
	return c
}

func summarizeKitChanges(changes []verification.KitChange) []KitChangeSummary {
	out := []KitChangeSummary{}
	for _, change := range changes {
		if len(out) == 0 || out[len(out)-1].KitID != change.KitID {
			out = append(out, KitChangeSummary{KitID: change.KitID, Exercises: []string{}, Paths: []string{}})
		}
		kit := &out[len(out)-1]
		kit.Changes = append(kit.Changes, change)
		switch change.Kind {
		case verification.KitItemExercise:
			kit.Exercises = append(kit.Exercises, change.Name)
		case verification.KitItemFile:
			kit.Paths = append(kit.Paths, change.Name)
		}
	}
	return out
}

// refusal is the typed answer to a merge that the kit change holds. An
// approval that is missing is definitive, so no automatic retry repeats the
// merge. Missing evidence can arrive later, so a retry reads it again.
func (c VerificationKitChanges) refusal(unchanged string) *core.Refusal {
	if c.State == KitChangesUnavailable {
		return core.NewRefusal(fmt.Errorf("approved verification kits could not be compared: %w", ErrMergeReadinessPending), MergeKitChangesUnreadCode, c.Message, unchanged, c.NextStep)
	}
	return core.NewRefusal(ineligibleMerge(ErrKitChangeHeld), MergeKitChangeCode, c.Message, unchanged, c.NextStep)
}

// refuseKitChangesLocked is the last check of an approved task's merge before
// anything reaches GitHub. It ignores the task's gates, because no setting
// turns this protection off.
//
// An automatic merge without evidence counts as an unanswered read of the pull
// request, so the task has a retry and a deadline and does not wait unseen.
func (d *Dispatcher) refuseKitChangesLocked(ctx context.Context, task core.Task, act mergeAct, githubRepo string, pr github.PullRequest) error {
	changes, err := d.kitChanges(ctx, task, githubRepo, pr)
	if err != nil {
		return err
	}
	if _, err := d.recordKitChanges(ctx, changes); err != nil || !changes.Held() {
		return err
	}
	refusal := changes.refusal(mergeUnchangedMerge)
	if changes.State == KitChangesUnavailable && unreadPullRequestApplies(task, act) {
		return d.recordUnreadPullRequest(ctx, task, act, changes.unreadFailure(), refusal)
	}
	return refusal
}

// unreadFailure is the fixed text that the wait for a new comparison shows.
func (c VerificationKitChanges) unreadFailure() string {
	if c.Reason == kitMergePending {
		return pullRequestMergeabilityUnknown
	}
	return kitChangesUnreadFailure
}

// retryHiddenKitChange makes Conveyor compare again after a read, not a merge,
// hid the question of a task that it merges itself. It records the same failed
// read, deadline and retry as an automatic merge, so the question comes back
// without a person. A later read completes a retry that an earlier one failed
// to record, and a failed read on record already has its deadline. Retries
// that ended open again, as after any later failed read. A task that a person
// merges keeps its merge question and compares at that act.
func (d *Dispatcher) retryHiddenKitChange(ctx context.Context, task core.Task, changes VerificationKitChanges) error {
	if !unreadPullRequestApplies(task, mergeAct{}) {
		return nil
	}
	head := store.CheckStatusHead(task)
	status, err := d.foldCheckStatus(ctx, task.ID, head)
	if err != nil {
		return err
	}
	if status.ReadFailure != "" && !status.RetriesExhausted && task.CheckStatusDeadline != nil && task.CheckStatusDeadlineHead == head {
		return d.arrangeCheckReadRetry(ctx, task.ID, nil)
	}
	err = d.recordUnreadPullRequest(ctx, task, mergeAct{}, changes.unreadFailure(), changes.refusal(mergeUnchangedMerge))
	if !errors.Is(err, ErrCheckStatusUnread) {
		return err
	}
	return d.arrangeCheckReadRetry(ctx, task.ID, err)
}

// recordKitChanges keeps the task's record equal to the latest comparison, so
// every reader can tell whether a change waits for a person without asking
// GitHub. It writes only when the result differs from the last one.
//
// A comparison without evidence is no clean result, and the merge stays held.
// It still ends the question, because both decision routes refuse until a
// comparison succeeds. unread reports that the record says so, from this call
// or an earlier one.
func (d *Dispatcher) recordKitChanges(ctx context.Context, changes VerificationKitChanges) (unread bool, err error) {
	events, err := d.Store.ListVerificationKitChangeEvents(ctx, []string{changes.TaskID})
	if err != nil {
		return false, err
	}
	standing := store.StandingVerificationKitChange(events[changes.TaskID])
	if changes.State == KitChangesUnavailable {
		if standing == nil {
			recorded := events[changes.TaskID]
			return len(recorded) > 0 && recorded[len(recorded)-1].Kind == store.VerificationKitChangeUnreadEvent, nil
		}
		if err := d.Store.AppendEvent(ctx, core.Event{TaskID: changes.TaskID, Kind: store.VerificationKitChangeUnreadEvent, Payload: core.JSONPayload(map[string]any{
			"repository": changes.Repository, "pull_request": changes.PullRequest, "head_sha": changes.HeadSHA, "change_digest": standing.ChangeDigest, "reason": changes.Reason,
		})}); err != nil {
			return false, err
		}
		return true, nil
	}
	same := standing != nil && standing.ChangeDigest == changes.ChangeDigest
	if changes.State == KitChangesApprovalRequired {
		if same {
			return false, nil
		}
		found := store.VerificationKitChangeObservation{Repository: changes.Repository, PullRequest: changes.PullRequest, BaseSHA: changes.BaseSHA, HeadSHA: changes.HeadSHA, ChangeDigest: changes.ChangeDigest, Message: changes.Message}
		for _, kit := range changes.Kits {
			found.Kits = append(found.Kits, kit.KitID)
		}
		return false, d.appendWatched(ctx, core.Event{TaskID: changes.TaskID, Kind: store.VerificationKitChangeHeldEvent, Payload: core.JSONPayload(found)})
	}
	if standing == nil || same {
		return false, nil
	}
	return false, d.Store.AppendEvent(ctx, core.Event{TaskID: changes.TaskID, Kind: store.VerificationKitChangeClearedEvent, Payload: core.JSONPayload(map[string]any{
		"repository": changes.Repository, "pull_request": changes.PullRequest, "head_sha": changes.HeadSHA, "change_digest": standing.ChangeDigest, "state": changes.State,
	})})
}

// observeKitChanges compares and records for an automatic merge that another
// hold already stops, so the person sees the kit change before that hold. A
// failure is only logged, because the merge stays stopped either way.
func (d *Dispatcher) observeKitChanges(ctx context.Context, task core.Task, githubRepo string, pr github.PullRequest) {
	changes, err := d.kitChanges(ctx, task, githubRepo, pr)
	if err == nil {
		_, err = d.recordKitChanges(ctx, changes)
	}
	if err != nil {
		log.Printf("[task %s] record approved verification kit changes: %s", task.ID, store.DriverLogMessage(err.Error()))
	}
}

// SubmittedKitChanges tells a submission about a hold on the head it just
// recorded. It returns nil when nothing holds the head. It never fails the
// submission, because verification and review go on during a hold and the
// merge compares again.
func (d *Dispatcher) SubmittedKitChanges(ctx context.Context, taskID string) *VerificationKitChanges {
	changes := VerificationKitChanges{TaskID: taskID, ApprovalIDs: []string{}, Kits: []KitChangeSummary{}}
	task, err := d.Store.GetTask(ctx, taskID)
	if err == nil {
		changes, err = d.ReadVerificationKitChanges(ctx, task)
	}
	if err == nil {
		_, err = d.recordKitChanges(ctx, changes)
	}
	if err != nil {
		log.Printf("[task %s] compare approved verification kits at submission: %s", taskID, store.DriverLogMessage(err.Error()))
		changes = changes.unavailable("storage")
	}
	if !changes.Held() {
		return nil
	}
	return &changes
}

// kitChangePullRequest reads the pull request that the comparison is about.
func (d *Dispatcher) kitChangePullRequest(ctx context.Context, task core.Task) (string, github.PullRequest, error) {
	cfg, err := d.currentConfig(ctx)
	if err != nil {
		return "", github.PullRequest{}, err
	}
	repo, ok := cfg.Repo(task.Repo)
	if !ok || strings.TrimSpace(repo.GitHub) == "" {
		return "", github.PullRequest{}, &kitReadError{reason: "repository_unavailable"}
	}
	pr, err := d.ViewPullRequest(ctx, repo.GitHub, task.Branch)
	switch {
	case errors.Is(err, github.ErrPullRequestNotFound):
		return "", github.PullRequest{}, &kitReadError{reason: "no_pull_request", err: err}
	case err != nil:
		return "", github.PullRequest{}, &kitReadError{reason: "pull_request_unread", err: err}
	}
	return repo.GitHub, pr, nil
}

// ReadVerificationKitChanges compares the task's pull request as it is now. It
// writes nothing.
func (d *Dispatcher) ReadVerificationKitChanges(ctx context.Context, task core.Task) (VerificationKitChanges, error) {
	out := unchangedKits(task)
	if _, approvals, err := d.approvedKits(ctx, task.Repo); err != nil || len(approvals) == 0 {
		return out, err
	}
	githubRepo, pr, err := d.kitChangePullRequest(ctx, task)
	var unread *kitReadError
	if errors.As(err, &unread) {
		if ctx.Err() != nil {
			return VerificationKitChanges{}, ctx.Err()
		}
		return out.unavailable(unread.reason), nil
	}
	if err != nil {
		return VerificationKitChanges{}, err
	}
	return d.kitChanges(ctx, task, githubRepo, pr)
}

// VerificationKitChangeDecision repeats what the person read.
type VerificationKitChangeDecision struct {
	BaseSHA, HeadSHA, ChangeDigest, Reason string
}

// ApproveVerificationKitChanges records the person's approval of exactly the
// change that they read. It compares again under the task lock, so a moved
// head, a new approval or missing evidence writes nothing. The merge then goes
// on through its ordinary checks.
func (d *Dispatcher) ApproveVerificationKitChanges(ctx context.Context, task core.Task, decision VerificationKitChangeDecision) (VerificationKitChanges, error) {
	var out VerificationKitChanges
	err := d.withTaskSideEffectLock(ctx, task.ID, func(ctx context.Context) error {
		current, err := d.Store.GetTask(ctx, task.ID)
		if err != nil {
			return err
		}
		if out, err = d.ReadVerificationKitChanges(ctx, current); err != nil {
			return err
		}
		named := decision.ChangeDigest == out.ChangeDigest && decision.BaseSHA == out.BaseSHA && decision.HeadSHA == out.HeadSHA
		reread := core.OperatorStep("Read the kit changes of the task again.", "")
		switch {
		case out.State == KitChangesApproved && named:
			return nil
		case current.State == core.TaskMerged || current.State == core.TaskClosed:
			return core.NewRefusal(store.Refusef("the task is %s", current.State), KitChangeTaskClosedCode, "The task is finished, so its kit change takes no approval.", kitChangeUnchangedApproval, nil)
		case out.State == KitChangesUnavailable:
			return out.refusal(kitChangeUnchangedApproval)
		case out.State == KitChangesUnchanged:
			return core.NewRefusal(store.Refusef("the pull request changes no approved kit"), KitChangeNotRequiredCode, "The pull request changes no approved verification check now.", kitChangeUnchangedApproval, reread)
		case !named:
			return core.NewRefusal(store.Refusef("the kit change differs from the one in the request"), KitChangeStaleCode, "The kit change is not the one that you read.", kitChangeUnchangedApproval, reread)
		}
		history, err := d.Store.ListEvents(ctx, task.ID)
		if err != nil {
			return err
		}
		if store.VerificationKitChangeRejected(history, out.ChangeDigest) {
			return core.NewRefusal(store.Refusef("the kit change was rejected"), KitChangeRejectedCode, "A person rejected this kit change, and the agent has not submitted the task again.", kitChangeUnchangedApproval, core.OperatorStep("Wait until the agent submits the task again. Then read its kit changes.", "conveyor task status "+task.ID))
		}
		event, err := store.VerificationKitChangeApprovalEvent(ctx, out.change, decision.Reason)
		if err != nil {
			return err
		}
		if err = d.Store.AppendEvent(ctx, event); err != nil {
			return err
		}
		events, err := d.Store.ListEvents(ctx, task.ID)
		if err != nil {
			return err
		}
		approval, ok := store.VerificationKitChangeApprovalFor(events, out.change)
		if !ok {
			return errors.New("the recorded kit change approval could not be read back")
		}
		out.State, out.NextStep, out.Message = KitChangesApproved, nil, "Your approval of the kit change is recorded."
		out.Approval = &KitChangeApproval{ApprovedBy: approval.ApprovedBy, ApprovedAt: approval.ApprovedAt, Reason: approval.Reason}
		return nil
	})
	if err != nil {
		return VerificationKitChanges{}, err
	}
	// An approved task with the merge gate off waits for nobody now, and a
	// repeated approval resumes a merge that an earlier one could not finish.
	d.MergeVerifiedRefresh(ctx, task.ID)
	return out, nil
}

// RejectVerificationKitChanges sends the task back to the agent with the
// person's reason. It compares again under the task lock that an approval and
// a merge also take, so only one of them acts on the change. Every refusal
// comes before the first write.
func (d *Dispatcher) RejectVerificationKitChanges(ctx context.Context, task core.Task, decision VerificationKitChangeDecision) (core.Task, error) {
	request := taskops.KitChangeRejection{TaskID: task.ID, BaseSHA: decision.BaseSHA, HeadSHA: decision.HeadSHA, ChangeDigest: decision.ChangeDigest, Reason: decision.Reason}
	if _, err := store.PrepareVerificationKitRejection(ctx, request); err != nil {
		return core.Task{}, err
	}
	var out core.Task
	err := d.withTaskSideEffectLock(ctx, task.ID, func(ctx context.Context) error {
		current, err := d.Store.GetTask(ctx, task.ID)
		if err != nil {
			return err
		}
		reread := core.OperatorStep("Read the kit changes of the task again.", "conveyor task status "+task.ID)
		refuse := func(code, message string) error {
			return core.NewRefusal(store.Refusef("the kit change was not rejected: %s", code), code, message, kitChangeUnchangedTask, reread)
		}
		switch current.State {
		case core.TaskApproved:
		case core.TaskMerged, core.TaskClosed:
			return refuse(KitChangeTaskClosedCode, "The task is finished, so its kit change takes no rejection.")
		default:
			return refuse(KitChangeNotApprovedCode, "The review of the task has not approved this pull request, so its kit change takes no rejection now.")
		}
		changes, err := d.ReadVerificationKitChanges(ctx, current)
		if err != nil {
			return err
		}
		named := decision.ChangeDigest == changes.ChangeDigest && decision.BaseSHA == changes.BaseSHA && decision.HeadSHA == changes.HeadSHA
		switch {
		case changes.finished:
			// GitHub can merge before Conveyor hears of it, so the task still
			// reads as approved. Nothing is left to correct in that pull request.
			return refuse(KitChangePullRequestDoneCode, "The pull request already merged or closed on GitHub, so its kit change takes no rejection.")
		case changes.State == KitChangesUnavailable:
			return changes.refusal(kitChangeUnchangedTask)
		case changes.State == KitChangesUnchanged:
			return refuse(KitChangeNotRequiredCode, "The pull request changes no approved verification check now.")
		case !named || changes.HeadSHA != store.CheckStatusHead(current):
			return refuse(KitChangeStaleCode, "The kit change is not the one that you read.")
		case changes.State == KitChangesApproved:
			return refuse(KitChangeDecidedCode, "A person already approved this kit change.")
		}
		if request.MaxBounces = current.SetupContract.MaxBounces; request.MaxBounces <= 0 {
			cfg, err := d.currentConfig(ctx)
			if err != nil {
				return err
			}
			request.MaxBounces = cfg.MaxBounces
		}
		jobs, err := d.Store.ListJobs(ctx, current.ID)
		if err != nil {
			return err
		}
		for _, job := range jobs {
			if job.Stage == core.StageReview {
				request.JobID = job.ID
			}
		}
		request.PullRequest = changes.PullRequest
		// The person can read the change before a merge or a submission recorded
		// it, and the command decides only a recorded change.
		if _, err := d.recordKitChanges(ctx, changes); err != nil {
			return err
		}
		out, err = taskops.New(d.Store).RejectKitChange(ctx, request)
		if errors.Is(err, store.ErrVerificationKitChangeNotPending) {
			return refuse(KitChangeStaleCode, "The kit change is not the one that you read.")
		}
		return err
	})
	return out, err
}
