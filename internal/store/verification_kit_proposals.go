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
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

// The audit events of a verification kit proposal. They name the proposal and
// the exact kit, and hold none of the proposal's text.
const (
	VerificationKitProposedEvent = "verification_kit.proposed"
	VerificationKitApprovedEvent = "verification_kit.approved"
	VerificationKitRejectedEvent = "verification_kit.rejected"
)

const (
	VerificationKitProposalDefaultLimit = 25
	VerificationKitProposalMaxLimit     = 100
	VerificationKitProposalMaxOffset    = 100000
	// VerificationKitTextMax bounds the scenario and the expected result, and
	// VerificationKitReasonMax the reason of a decision, in characters.
	VerificationKitTextMax   = 4000
	VerificationKitReasonMax = 1000
	verificationKitNameMax   = 255
)

var (
	ErrVerificationKitProposalInvalid = errors.New("invalid verification kit proposal")
	// ErrVerificationKitProposalDecided refuses a second decision that differs
	// from the stored one.
	ErrVerificationKitProposalDecided = errors.New("the verification kit proposal already has a decision")
	// ErrVerificationKitProposalChanged refuses a decision that names another
	// kit digest than the proposal does.
	ErrVerificationKitProposalChanged = errors.New("the decision names a different kit digest than the proposal")
	// ErrVerificationKitProposalActor refuses a write by anyone but a person.
	ErrVerificationKitProposalActor = errors.New("only a person can propose or decide a verification kit")
)

type VerificationKitProposalState string

const (
	VerificationKitPending  VerificationKitProposalState = "pending"
	VerificationKitApproved VerificationKitProposalState = "approved"
	VerificationKitRejected VerificationKitProposalState = "rejected"
)

func (s VerificationKitProposalState) Known() bool {
	return s == VerificationKitPending || s == VerificationKitApproved || s == VerificationKitRejected
}

// VerificationKitTarget is one pin of the proposed kit with the text that the
// pinned version held at proposal time.
type VerificationKitTarget struct {
	verification.Pin
	Title string `json:"title"`
	// Statement is the text of a pinned acceptance criterion.
	Statement string `json:"statement,omitempty"`
}

// VerificationKitProposalInput is what the server resolved for one proposal.
// Kit is the normalized manifest entry that KitDigest covers.
type VerificationKitProposalInput struct {
	Repository     string                  `json:"repository"`
	SourceSHA      string                  `json:"source_sha"`
	KitID          string                  `json:"kit_id"`
	KitDigest      string                  `json:"kit_digest"`
	Scenario       string                  `json:"scenario"`
	ExpectedResult string                  `json:"expected_result"`
	Targets        []VerificationKitTarget `json:"targets"`
	Kit            json.RawMessage         `json:"kit,omitempty"`
}

// VerificationKitProposal is one immutable proposal and the single decision on
// it. An approval covers exactly this digest with exactly this text.
type VerificationKitProposal struct {
	ID          string `json:"id"`
	WorkspaceID string `json:"workspace_id"`
	VerificationKitProposalInput
	ProposedBy     string                       `json:"proposed_by"`
	CreatedAt      time.Time                    `json:"created_at"`
	State          VerificationKitProposalState `json:"state"`
	DecidedBy      string                       `json:"decided_by,omitempty"`
	DecidedAt      *time.Time                   `json:"decided_at,omitempty"`
	DecisionReason string                       `json:"decision_reason,omitempty"`
}

// VerificationKitProposalQuery selects one page, newest first. An empty state
// or repository selects every one.
type VerificationKitProposalQuery struct {
	State         VerificationKitProposalState
	Repository    string
	Limit, Offset int
}

func (q VerificationKitProposalQuery) Normalized() VerificationKitProposalQuery {
	if q.Limit <= 0 {
		q.Limit = VerificationKitProposalDefaultLimit
	}
	q.Limit, q.Offset = min(q.Limit, VerificationKitProposalMaxLimit), min(max(q.Offset, 0), VerificationKitProposalMaxOffset)
	return q
}

// VerificationKitProposalPage leaves Kit out of its items.
type VerificationKitProposalPage struct {
	Items []VerificationKitProposal `json:"items"`
	Total int                       `json:"total"`
}

// VerificationKitDecision approves or rejects one proposal. KitDigest repeats
// the digest that the person read.
type VerificationKitDecision struct {
	ProposalID string
	KitDigest  string
	State      VerificationKitProposalState
	Reason     string
}

// VerificationKitRef names the exact content of one kit.
type VerificationKitRef struct{ KitID, Digest string }

// VerificationKitProposalStore keeps the kit proposals of the bound workspace.
// A proposal of another workspace reads as missing. Nothing here takes part in
// kit selection.
type VerificationKitProposalStore interface {
	// CreateVerificationKitProposal stores a pending proposal with its audit
	// event. An identical proposal returns the stored one, decided or not, with
	// created false.
	CreateVerificationKitProposal(context.Context, VerificationKitProposalInput) (proposal VerificationKitProposal, created bool, err error)
	ListVerificationKitProposals(context.Context, VerificationKitProposalQuery) (VerificationKitProposalPage, error)
	GetVerificationKitProposal(context.Context, string) (VerificationKitProposal, error)
	// DecideVerificationKitProposal moves a pending proposal once, with its
	// audit event. The same person's identical repeat returns the stored
	// decision. An approval locks every pinned document and refuses with a
	// VerificationKitTargetError when one pin no longer resolves, so no document
	// change can come between that check and the approval.
	DecideVerificationKitProposal(context.Context, VerificationKitDecision) (VerificationKitProposal, error)
	// ApprovedVerificationKits returns the approved baseline of a repository:
	// for each named kit, the latest approval of exactly that digest. A kit
	// without one is absent. The approvals leave Kit out.
	ApprovedVerificationKits(ctx context.Context, repository string, kits []VerificationKitRef) (map[VerificationKitRef]VerificationKitProposal, error)
	// ApprovedVerificationKitBaseline returns every approval of a repository,
	// oldest decision first and without Kit. It has no page limit, because a
	// caller that protects approved kits must not miss one.
	ApprovedVerificationKitBaseline(ctx context.Context, repository string) ([]VerificationKitProposal, error)
	// MergedVerificationKitChanges returns the kit changes of a repository that
	// a person approved and that a merged task landed at the approved head,
	// oldest first.
	MergedVerificationKitChanges(ctx context.Context, repository string) ([]VerificationKitChangeApproval, error)
}

func verificationKitInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrVerificationKitProposalInvalid, fmt.Sprintf(format, args...))
}

func lowerHex(s string, lengths ...int) bool {
	return slices.Contains(lengths, len(s)) && strings.Trim(s, "0123456789abcdef") == ""
}

func verificationKitText(field, text string, limit int, required bool) error {
	if required && strings.TrimSpace(text) == "" {
		return verificationKitInvalid("%s is required", field)
	}
	if !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
		return verificationKitInvalid("%s holds text that cannot be stored", field)
	}
	if utf8.RuneCountInString(text) > limit {
		return verificationKitInvalid("%s exceeds %d characters", field, limit)
	}
	return nil
}

// CheckVerificationKitText checks the two texts that the proposer writes.
func CheckVerificationKitText(scenario, expectedResult string) error {
	if err := verificationKitText("scenario", scenario, VerificationKitTextMax, true); err != nil {
		return err
	}
	return verificationKitText("expected_result", expectedResult, VerificationKitTextMax, true)
}

func verificationKitActor(ctx context.Context) (Actor, error) {
	actor, err := RequireActor(ctx)
	if err == nil && actor.Role != core.ActorHuman {
		err = ErrVerificationKitProposalActor
	}
	return actor, err
}

// VerificationKitProposalID is the digest of everything that a person approves,
// so an identical retry finds the same row and any other text or kit content is
// another proposal.
func VerificationKitProposalID(in VerificationKitProposalInput) string {
	// Encoding a list of strings always succeeds.
	identity, _ := json.Marshal([]string{in.Repository, in.SourceSHA, in.KitID, in.KitDigest, in.Scenario, in.ExpectedResult})
	sum := sha256.Sum256(identity)
	return "vkp_" + hex.EncodeToString(sum[:])
}

// PrepareVerificationKitProposal checks the actor, the workspace and the input
// before a backend opens its transaction.
func PrepareVerificationKitProposal(ctx context.Context, workspace string, in VerificationKitProposalInput) (VerificationKitProposal, error) {
	actor, err := verificationKitActor(ctx)
	if err != nil {
		return VerificationKitProposal{}, err
	}
	if workspace == "" {
		return VerificationKitProposal{}, ErrWorkspaceRequired
	}
	for field, name := range map[string]string{"repository": in.Repository, "kit_id": in.KitID} {
		if err := verificationKitText(field, name, verificationKitNameMax, true); err != nil {
			return VerificationKitProposal{}, err
		}
	}
	if !lowerHex(in.SourceSHA, 40, 64) || !lowerHex(in.KitDigest, 64) {
		return VerificationKitProposal{}, verificationKitInvalid("source_sha and kit_digest must be full lowercase hexadecimal digests")
	}
	if err := CheckVerificationKitText(in.Scenario, in.ExpectedResult); err != nil {
		return VerificationKitProposal{}, err
	}
	if len(in.Targets) == 0 {
		return VerificationKitProposal{}, verificationKitInvalid("the kit pins no requirement, acceptance criterion or System Design")
	}
	if !json.Valid(in.Kit) {
		return VerificationKitProposal{}, verificationKitInvalid("the kit entry is missing")
	}
	in.Targets, in.Kit = slices.Clone(in.Targets), slices.Clone(in.Kit)
	return VerificationKitProposal{ID: VerificationKitProposalID(in), WorkspaceID: workspace, VerificationKitProposalInput: in,
		ProposedBy: actor.ID, CreatedAt: time.Now().UTC().Truncate(time.Microsecond), State: VerificationKitPending}, nil
}

// PrepareVerificationKitDecision checks the actor and the decision, and returns
// the actor that the decision names.
func PrepareVerificationKitDecision(ctx context.Context, decision VerificationKitDecision) (Actor, error) {
	actor, err := verificationKitActor(ctx)
	if err != nil {
		return Actor{}, err
	}
	if decision.State != VerificationKitApproved && decision.State != VerificationKitRejected {
		return Actor{}, verificationKitInvalid("a decision approves or rejects")
	}
	return actor, verificationKitText("reason", decision.Reason, VerificationKitReasonMax, false)
}

// Decide applies a prepared decision to the stored proposal, which the caller
// holds locked. changed is false for an identical repeat, which writes nothing.
func (p VerificationKitProposal) Decide(actor Actor, decision VerificationKitDecision) (decided VerificationKitProposal, changed bool, err error) {
	if decision.KitDigest != p.KitDigest {
		return VerificationKitProposal{}, false, ErrVerificationKitProposalChanged
	}
	if p.State != VerificationKitPending {
		if p.State == decision.State && p.DecidedBy == actor.ID && p.DecisionReason == decision.Reason {
			return p, false, nil
		}
		return VerificationKitProposal{}, false, ErrVerificationKitProposalDecided
	}
	at := time.Now().UTC().Truncate(time.Microsecond)
	p.State, p.DecidedBy, p.DecidedAt, p.DecisionReason = decision.State, actor.ID, &at, decision.Reason
	return p, true, nil
}

// VerificationKitProposalEvent is the audit event of the proposal's latest
// write.
func VerificationKitProposalEvent(p VerificationKitProposal) core.Event {
	event := core.Event{Kind: VerificationKitProposedEvent, At: p.CreatedAt, Payload: core.JSONPayload(map[string]any{
		"proposal_id": p.ID, "repository": p.Repository, "source_sha": p.SourceSHA, "kit_id": p.KitID, "kit_digest": p.KitDigest,
	})}
	if p.DecidedAt != nil {
		event.Kind, event.At = VerificationKitRejectedEvent, *p.DecidedAt
		if p.State == VerificationKitApproved {
			event.Kind = VerificationKitApprovedEvent
		}
	}
	return event
}

// LatestVerificationKitApprovals keeps the newest approval of each named kit. A
// row for the same digest under another kit ID matches nothing.
func LatestVerificationKitApprovals(kits []VerificationKitRef, approved []VerificationKitProposal) map[VerificationKitRef]VerificationKitProposal {
	out := map[VerificationKitRef]VerificationKitProposal{}
	slices.SortFunc(approved, func(a, b VerificationKitProposal) int {
		return cmp.Or(b.DecidedAt.Compare(*a.DecidedAt), strings.Compare(a.ID, b.ID))
	})
	for _, p := range approved {
		ref := VerificationKitRef{KitID: p.KitID, Digest: p.KitDigest}
		if _, found := out[ref]; !found && slices.Contains(kits, ref) {
			out[ref] = p
		}
	}
	return out
}

// SortVerificationKitBaseline orders approvals the same way on every backend.
func SortVerificationKitBaseline(approved []VerificationKitProposal) []VerificationKitProposal {
	slices.SortFunc(approved, func(a, b VerificationKitProposal) int {
		return cmp.Or(a.DecidedAt.Compare(*b.DecidedAt), strings.Compare(a.ID, b.ID))
	})
	return approved
}

// VerificationKitDigests lists each named digest once.
func VerificationKitDigests(kits []VerificationKitRef) []string {
	out := []string{}
	for _, kit := range kits {
		if !slices.Contains(out, kit.Digest) {
			out = append(out, kit.Digest)
		}
	}
	return out
}

func VerificationKitProposalNotFound(id string) error {
	return fmt.Errorf("%w: verification kit proposal %s", ErrNotFound, id)
}
