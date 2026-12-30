package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// The audit events of an environment proposal. They name the proposal and its
// digest, and hold none of its payload.
const (
	EnvironmentProposedEvent         = "environment.proposed"
	EnvironmentProposalApprovedEvent = "environment.proposal_approved"
	EnvironmentProposalRejectedEvent = "environment.proposal_rejected"
)

const (
	EnvironmentProposalDefaultLimit = 25
	EnvironmentProposalMaxLimit     = 100
	EnvironmentProposalMaxOffset    = 100000
	environmentProposalPayloadMax   = 64 << 10
	environmentProposalReasonMax    = 1000
	environmentSetupNameMax         = 100
	environmentConfigReferenceMax   = 200
	environmentConfigReferenceCount = 20
)

type EnvironmentProposalKind string

const (
	EnvironmentProposalCreate    EnvironmentProposalKind = "create_environment"
	EnvironmentProposalUpdate    EnvironmentProposalKind = "update_environment"
	EnvironmentProposalIssueKey  EnvironmentProposalKind = "issue_key"
	EnvironmentProposalRevokeKey EnvironmentProposalKind = "revoke_key"
	// The approval of a pipeline or a watcher binding records consent to its
	// specification. Conveyor deploys and installs nothing.
	EnvironmentProposalPipeline EnvironmentProposalKind = "deploy_pipeline"
	EnvironmentProposalWatcher  EnvironmentProposalKind = "watcher_binding"
)

// EnvironmentProposalKinds lists every kind in the order that people read them.
var EnvironmentProposalKinds = []EnvironmentProposalKind{EnvironmentProposalCreate, EnvironmentProposalUpdate, EnvironmentProposalIssueKey, EnvironmentProposalRevokeKey, EnvironmentProposalPipeline, EnvironmentProposalWatcher}

type EnvironmentProposalState string

const (
	EnvironmentProposalPending  EnvironmentProposalState = "pending"
	EnvironmentProposalApproved EnvironmentProposalState = "approved"
	EnvironmentProposalRejected EnvironmentProposalState = "rejected"
)

func (s EnvironmentProposalState) Known() bool {
	return s == EnvironmentProposalPending || s == EnvironmentProposalApproved || s == EnvironmentProposalRejected
}

var (
	// ErrEnvironmentProposalNotFound also answers for another workspace.
	ErrEnvironmentProposalNotFound = fmt.Errorf("%w: environment proposal", ErrNotFound)
	// ErrEnvironmentProposalConflict refuses a request ID that already names
	// other content.
	ErrEnvironmentProposalConflict = errors.New("the request ID already names another environment proposal")
	// ErrEnvironmentProposalDecided refuses a second decision that differs from
	// the stored one.
	ErrEnvironmentProposalDecided = errors.New("the environment proposal already has a decision")
	// ErrEnvironmentProposalChanged refuses a decision on a digest that the
	// proposal does not have.
	ErrEnvironmentProposalChanged = errors.New("the decision names other content than the environment proposal")
	// ErrEnvironmentProposalStale refuses an approval while the target differs
	// from the record that the proposal described. A target that has the reviewed
	// values again passes, because the approval then does what the person read.
	ErrEnvironmentProposalStale = errors.New("the environment changed after the proposal")
	// ErrEnvironmentProposalActor refuses a write by anyone but a person.
	ErrEnvironmentProposalActor = errors.New("only a person can propose or decide an environment change")
)

// EnvironmentProposalPayload holds the fields of one kind. A member that the
// kind does not take stays absent. It has no field for a key value, a key hash,
// or the automatic fix policy, so no proposal can carry one.
type EnvironmentProposalPayload struct {
	Name               *string            `json:"name,omitempty"`
	TrackedBranches    *map[string]string `json:"tracked_branches,omitempty"`
	GitHubEnvironments *[]string          `json:"github_environments,omitempty"`
	// VersionRule is absent, null to clear the rule, or the rule.
	VersionRule         json.RawMessage `json:"version_rule,omitempty"`
	TimingWindowMinutes *int            `json:"timing_window_minutes,omitempty"`
	Archived            *bool           `json:"archived,omitempty"`
	PreviewURL          *string         `json:"preview_url,omitempty"`
	Label               string          `json:"label,omitempty"`
	KeyID               string          `json:"key_id,omitempty"`
	Repository          string          `json:"repository,omitempty"`
	Pipeline            string          `json:"pipeline,omitempty"`
	Service             string          `json:"service,omitempty"`
	ConfigReferences    []string        `json:"config_references,omitempty"`
}

// EnvironmentProposalPayloadFromPatch holds the fields that the patch names.
func EnvironmentProposalPayloadFromPatch(patch EnvironmentPatch) EnvironmentProposalPayload {
	payload := EnvironmentProposalPayload{
		Name: patch.Name, TrackedBranches: patch.TrackedBranches, GitHubEnvironments: patch.GitHubEnvironments,
		TimingWindowMinutes: patch.TimingWindowMinutes, Archived: patch.Archived, PreviewURL: patch.PreviewURL,
	}
	if patch.VersionRuleSet {
		payload.VersionRule = core.JSONPayload(patch.VersionRule)
	}
	return payload
}

// Patch reads the environment fields back.
func (p EnvironmentProposalPayload) Patch() (EnvironmentPatch, error) {
	patch := EnvironmentPatch{
		Name: p.Name, TrackedBranches: p.TrackedBranches, GitHubEnvironments: p.GitHubEnvironments,
		TimingWindowMinutes: p.TimingWindowMinutes, Archived: p.Archived, PreviewURL: p.PreviewURL,
	}
	if len(p.VersionRule) > 0 {
		patch.VersionRuleSet = true
		if err := json.Unmarshal(p.VersionRule, &patch.VersionRule); err != nil {
			return EnvironmentPatch{}, errors.New("stored environment proposal rule is unreadable")
		}
	}
	return patch, nil
}

func (p EnvironmentProposalPayload) input() (EnvironmentInput, error) {
	patch, err := p.Patch()
	if err != nil {
		return EnvironmentInput{}, err
	}
	if patch.Name == nil {
		return EnvironmentInput{}, environmentFieldError("name", "name is required")
	}
	input := EnvironmentInput{Name: *patch.Name, VersionRule: patch.VersionRule, TimingWindowMinutes: patch.TimingWindowMinutes}
	if patch.TrackedBranches != nil {
		input.TrackedBranches = *patch.TrackedBranches
	}
	if patch.GitHubEnvironments != nil {
		input.GitHubEnvironments = *patch.GitHubEnvironments
	}
	if patch.Archived != nil {
		input.Archived = *patch.Archived
	}
	if patch.PreviewURL != nil {
		input.PreviewURL = *patch.PreviewURL
	}
	return input, nil
}

// EnvironmentProposalInput is one request. RequestID is the caller's name for
// it, so a repeat finds the same proposal.
type EnvironmentProposalInput struct {
	RequestID     string
	Kind          EnvironmentProposalKind
	EnvironmentID string
	Payload       EnvironmentProposalPayload
}

// EnvironmentProposal is one immutable request and the single decision on it.
type EnvironmentProposal struct {
	ID            string                     `json:"id"`
	WorkspaceID   string                     `json:"workspace_id"`
	Kind          EnvironmentProposalKind    `json:"kind"`
	EnvironmentID string                     `json:"environment_id,omitempty"`
	Payload       EnvironmentProposalPayload `json:"payload"`
	// Digest covers the request and the state of its target, which are together
	// what a person reviews. A decision repeats it.
	Digest string `json:"digest"`
	// RequestDigest covers the request alone and tells a repeat from a conflict.
	RequestDigest string `json:"-"`
	// TargetDigest is the target environment's state at proposal time.
	TargetDigest        string                   `json:"-"`
	ProposedBy          string                   `json:"proposed_by"`
	CreatedAt           time.Time                `json:"created_at"`
	State               EnvironmentProposalState `json:"state"`
	DecidedBy           string                   `json:"decided_by,omitempty"`
	DecidedAt           *time.Time               `json:"decided_at,omitempty"`
	DecisionReason      string                   `json:"decision_reason,omitempty"`
	ResultEnvironmentID string                   `json:"result_environment_id,omitempty"`
	ResultKeyID         string                   `json:"result_key_id,omitempty"`
}

// EnvironmentProposalQuery selects one page, newest first. An empty state
// selects every one.
type EnvironmentProposalQuery struct {
	State         EnvironmentProposalState
	Limit, Offset int
}

func (q EnvironmentProposalQuery) Normalized() EnvironmentProposalQuery {
	if q.Limit <= 0 {
		q.Limit = EnvironmentProposalDefaultLimit
	}
	q.Limit, q.Offset = min(q.Limit, EnvironmentProposalMaxLimit), min(max(q.Offset, 0), EnvironmentProposalMaxOffset)
	return q
}

type EnvironmentProposalPage struct {
	Items []EnvironmentProposal `json:"items"`
	Total int                   `json:"total"`
}

// EnvironmentProposalDecision approves or rejects one proposal. Digest repeats
// the digest that the person read.
type EnvironmentProposalDecision struct {
	ProposalID string
	Digest     string
	State      EnvironmentProposalState
	Reason     string
}

// EnvironmentProposalOutcome is a decided proposal. Key is set only by the
// decision that issued it, and no later read or repeat returns it.
type EnvironmentProposalOutcome struct {
	EnvironmentProposal
	Key *IssuedEnvironmentKey `json:"key,omitempty"`
}

// EnvironmentProposalStore keeps the environment proposals of the bound
// workspace. A proposal of another workspace reads as missing. Writes share the
// serialization of EnvironmentStore, so no environment change can come between
// the checks of an approval and its effect.
type EnvironmentProposalStore interface {
	// CreateEnvironmentProposal stores a pending proposal with its event and
	// changes no environment. The same person's repeat of a request ID returns
	// the stored proposal, decided or not, with created false, and refuses other
	// content with ErrEnvironmentProposalConflict.
	CreateEnvironmentProposal(context.Context, EnvironmentProposalInput) (proposal EnvironmentProposal, created bool, err error)
	ListEnvironmentProposals(context.Context, EnvironmentProposalQuery) (EnvironmentProposalPage, error)
	GetEnvironmentProposal(context.Context, string) (EnvironmentProposal, error)
	// DecideEnvironmentProposal moves a pending proposal once. The decision, its
	// effect, and their events commit together or not at all. The same person's
	// identical repeat returns the stored decision and repeats no effect.
	DecideEnvironmentProposal(context.Context, EnvironmentProposalDecision) (EnvironmentProposalOutcome, error)
}

var (
	environmentRequestID       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,99}$`)
	environmentTargetID        = regexp.MustCompile(`^env-[0-9a-z-]{1,40}$`)
	environmentTargetKeyID     = regexp.MustCompile(`^envkey_[A-Za-z0-9_-]{1,40}$`)
	environmentSetupName       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._/-]*$`)
	environmentConfigReference = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._/-]*$`)
	environmentProposalDigest  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func environmentProposalActor(ctx context.Context) (Actor, error) {
	actor, err := RequireActor(ctx)
	if err == nil && actor.Role != core.ActorHuman {
		err = ErrEnvironmentProposalActor
	}
	return actor, err
}

func digestEnvironmentJSON(value any) string {
	sum := sha256.Sum256(core.JSONPayload(value))
	return hex.EncodeToString(sum[:])
}

// environmentTargetDigest covers the whole record, so an approval applies only
// to the environment that the proposal described.
func environmentTargetDigest(environment Environment) string {
	return digestEnvironmentJSON(CloneEnvironment(environment))
}

// checkEnvironmentPayloadFields refuses a member that the kind does not take,
// so a reviewer never reads a field that has no effect.
func checkEnvironmentPayloadFields(kind EnvironmentProposalKind, p EnvironmentProposalPayload) error {
	setup := p.Repository != "" || p.Pipeline != "" || p.Service != "" || len(p.ConfigReferences) > 0
	record := p.Name != nil || p.TrackedBranches != nil || p.GitHubEnvironments != nil || len(p.VersionRule) > 0 || p.TimingWindowMinutes != nil || p.Archived != nil || p.PreviewURL != nil
	var foreign bool
	switch kind {
	case EnvironmentProposalCreate, EnvironmentProposalUpdate:
		foreign = setup || p.Label != "" || p.KeyID != ""
	case EnvironmentProposalIssueKey:
		foreign = setup || record || p.KeyID != ""
	case EnvironmentProposalRevokeKey:
		foreign = setup || record || p.Label != ""
	case EnvironmentProposalPipeline:
		foreign = record || p.Label != "" || p.KeyID != "" || p.Service != ""
	case EnvironmentProposalWatcher:
		foreign = record || p.Label != "" || p.KeyID != "" || p.Pipeline != ""
	default:
		return environmentFieldError("kind", "kind is not a kind of environment proposal")
	}
	if foreign {
		return environmentFieldError("payload", "payload holds a field that this kind does not take")
	}
	return nil
}

// checkEnvironmentProposalText refuses free text of a proposal that holds a
// known credential or looks like a random token. Every reader of the workspace
// sees this text. Names from Git and GitHub do not pass here, because a real
// branch name can look random.
func checkEnvironmentProposalText(field, value string) error {
	if err := checkEnvironmentSecret(field, value); err != nil {
		return err
	}
	if holdsOpaqueToken(value) {
		return environmentFieldError(field, "%s must not hold a credential or other secret", field)
	}
	return nil
}

func normalizeEnvironmentSetup(field, name string, p *EnvironmentProposalPayload) (string, error) {
	if err := checkEnvironmentProposalText(field, name); err != nil {
		return "", err
	}
	name, err := normalizeEnvironmentText(field, name, environmentSetupNameMax)
	if err != nil {
		return "", err
	}
	// Plain names and references leave no room for a script or a command.
	if !environmentSetupName.MatchString(name) {
		return "", environmentFieldError(field, "%s must hold only letters, digits, spaces, and . _ / -", field)
	}
	if p.Repository == "" {
		return "", environmentFieldError("repository", "repository is required")
	}
	if len(p.ConfigReferences) > environmentConfigReferenceCount {
		return "", environmentFieldError("config_references", "config_references must list at most %d references", environmentConfigReferenceCount)
	}
	for _, reference := range p.ConfigReferences {
		if err := checkEnvironmentProposalText("config_references", reference); err != nil {
			return "", err
		}
		if len(reference) > environmentConfigReferenceMax || !environmentConfigReference.MatchString(reference) {
			return "", environmentFieldError("config_references", "each of config_references must name a file or a setting, with at most %d letters, digits, and . _ / -", environmentConfigReferenceMax)
		}
	}
	return name, nil
}

// normalizeEnvironmentProposal applies every rule that needs no stored record.
func normalizeEnvironmentProposal(in EnvironmentProposalInput) (EnvironmentProposalInput, error) {
	none := EnvironmentProposalInput{}
	if !environmentRequestID.MatchString(in.RequestID) || checkEnvironmentSecret("request_id", in.RequestID) != nil {
		return none, environmentFieldError("request_id", "request_id must be 1 to 100 letters, digits, and . _ : -, and hold no secret")
	}
	if err := checkEnvironmentPayloadFields(in.Kind, in.Payload); err != nil {
		return none, err
	}
	if in.Kind == EnvironmentProposalCreate {
		if in.EnvironmentID != "" {
			return none, environmentFieldError("environment_id", "a new environment has no environment_id")
		}
	} else if !environmentTargetID.MatchString(in.EnvironmentID) {
		return none, environmentFieldError("environment_id", "environment_id must be the ID of an environment")
	}
	switch in.Kind {
	case EnvironmentProposalCreate:
		input, err := in.Payload.input()
		if err == nil {
			input, err = NormalizeEnvironmentInput(input)
		}
		if err != nil {
			return none, err
		}
		// The defaults are written out, so the reviewer reads the whole record.
		in.Payload = EnvironmentProposalPayloadFromPatch(EnvironmentPatch{
			Name: &input.Name, TrackedBranches: &input.TrackedBranches, GitHubEnvironments: &input.GitHubEnvironments,
			VersionRuleSet: true, VersionRule: input.VersionRule, TimingWindowMinutes: input.TimingWindowMinutes, Archived: &input.Archived, PreviewURL: &input.PreviewURL,
		})
	case EnvironmentProposalUpdate:
		patch, err := in.Payload.Patch()
		if err == nil {
			patch, err = NormalizeEnvironmentPatch(patch)
		}
		if err != nil {
			return none, err
		}
		in.Payload = EnvironmentProposalPayloadFromPatch(patch)
	case EnvironmentProposalIssueKey:
		if err := checkEnvironmentProposalText("label", in.Payload.Label); err != nil {
			return none, err
		}
		label, err := NormalizeEnvironmentKeyLabel(in.Payload.Label)
		if err != nil {
			return none, err
		}
		in.Payload = EnvironmentProposalPayload{Label: label}
	case EnvironmentProposalRevokeKey:
		if !environmentTargetKeyID.MatchString(in.Payload.KeyID) || checkEnvironmentSecret("key_id", in.Payload.KeyID) != nil {
			return none, environmentFieldError("key_id", "key_id must be the ID of a key, and never its value")
		}
	case EnvironmentProposalPipeline:
		name, err := normalizeEnvironmentSetup("pipeline", in.Payload.Pipeline, &in.Payload)
		if err != nil {
			return none, err
		}
		in.Payload.Pipeline = name
	case EnvironmentProposalWatcher:
		name, err := normalizeEnvironmentSetup("service", in.Payload.Service, &in.Payload)
		if err != nil {
			return none, err
		}
		in.Payload.Service = name
	}
	if len(core.JSONPayload(in.Payload)) > environmentProposalPayloadMax {
		return none, environmentFieldError("payload", "payload must be at most %d bytes", environmentProposalPayloadMax)
	}
	return in, nil
}

// PrepareEnvironmentProposal checks the actor, the workspace, and the request
// before a backend takes its lock.
func PrepareEnvironmentProposal(ctx context.Context, workspace string, in EnvironmentProposalInput) (EnvironmentProposal, error) {
	actor, err := environmentProposalActor(ctx)
	if err != nil {
		return EnvironmentProposal{}, err
	}
	if workspace == "" {
		return EnvironmentProposal{}, ErrWorkspaceRequired
	}
	if in, err = normalizeEnvironmentProposal(in); err != nil {
		return EnvironmentProposal{}, err
	}
	// The ID binds the request ID to its person, so one person's name for a
	// request never meets another's.
	identity := digestEnvironmentJSON([]string{actor.ID, in.RequestID})
	return EnvironmentProposal{
		ID: "envp_" + identity[:32], WorkspaceID: workspace, Kind: in.Kind, EnvironmentID: in.EnvironmentID, Payload: in.Payload,
		RequestDigest: digestEnvironmentJSON([]any{in.Kind, in.EnvironmentID, in.Payload}),
		ProposedBy:    actor.ID, CreatedAt: EnvironmentTime(time.Now()), State: EnvironmentProposalPending,
	}, nil
}

// Repeat answers a request whose ID is already stored.
func (p EnvironmentProposal) Repeat(stored EnvironmentProposal) (EnvironmentProposal, error) {
	if stored.RequestDigest != p.RequestDigest {
		return EnvironmentProposal{}, ErrEnvironmentProposalConflict
	}
	return stored, nil
}

func (p EnvironmentProposal) reviewDigest() string {
	return digestEnvironmentJSON([]string{p.ID, p.RequestDigest, p.TargetDigest})
}

// EnvironmentProposalView is what a proposal is checked against, read under the
// lock that serializes the workspace's environment changes.
type EnvironmentProposalView struct {
	Environments []Environment
	// Keys holds the keys of the target that are not revoked.
	Keys         []EnvironmentKey
	Repositories map[string]bool
}

func (v EnvironmentProposalView) target(id string) (Environment, bool) {
	for _, environment := range v.Environments {
		if environment.ID == id {
			return environment, true
		}
	}
	return Environment{}, false
}

// Pin checks a new proposal against the current records and pins its target.
func (p EnvironmentProposal) Pin(view EnvironmentProposalView) (EnvironmentProposal, error) {
	target, err := p.check(view)
	if err != nil {
		return EnvironmentProposal{}, err
	}
	if p.Kind != EnvironmentProposalCreate {
		p.TargetDigest = environmentTargetDigest(target)
	}
	p.Digest = p.reviewDigest()
	return p, nil
}

// check applies the rules that need the workspace's records.
func (p EnvironmentProposal) check(view EnvironmentProposalView) (Environment, error) {
	if p.Kind == EnvironmentProposalCreate {
		input, err := p.Payload.input()
		if err != nil {
			return Environment{}, err
		}
		if err := CheckEnvironmentRepositories(input.TrackedBranches, view.Repositories); err != nil {
			return Environment{}, err
		}
		if input.Archived {
			return Environment{}, nil
		}
		return Environment{}, CheckEnvironmentConflicts(Environment{Name: input.Name, GitHubEnvironments: input.GitHubEnvironments}, view.Environments)
	}
	target, found := view.target(p.EnvironmentID)
	if !found {
		return Environment{}, &EnvironmentNotFoundError{ID: p.EnvironmentID}
	}
	switch p.Kind {
	case EnvironmentProposalUpdate:
		patch, err := p.Payload.Patch()
		if err != nil {
			return Environment{}, err
		}
		if err := CheckEnvironmentEditable(target, patch); err != nil {
			return Environment{}, err
		}
		if patch.TrackedBranches != nil {
			if err := CheckEnvironmentRepositories(*patch.TrackedBranches, view.Repositories); err != nil {
				return Environment{}, err
			}
		}
		next, kind, _ := ApplyEnvironmentPatch(target, patch)
		if kind == "" {
			return Environment{}, environmentFieldError("payload", "payload changes nothing in the environment")
		}
		return target, CheckEnvironmentConflicts(next, view.Environments)
	case EnvironmentProposalRevokeKey:
		for _, key := range view.Keys {
			if key.ID == p.Payload.KeyID {
				return target, nil
			}
		}
		return Environment{}, &EnvironmentNotFoundError{ID: target.ID, KeyID: p.Payload.KeyID}
	}
	if target.Archived {
		return Environment{}, &EnvironmentArchivedError{ID: target.ID}
	}
	if p.Kind == EnvironmentProposalIssueKey {
		if len(view.Keys) >= MaxEnvironmentKeys {
			return Environment{}, &EnvironmentKeyLimitError{ID: target.ID}
		}
		return target, nil
	}
	if !view.Repositories[p.Payload.Repository] {
		return Environment{}, environmentFieldError("repository", "repository is not a repository of the workspace")
	}
	return target, nil
}

// PrepareEnvironmentProposalDecision checks the actor and the decision before a
// backend takes its lock.
func PrepareEnvironmentProposalDecision(ctx context.Context, decision EnvironmentProposalDecision) (Actor, EnvironmentProposalDecision, error) {
	actor, err := environmentProposalActor(ctx)
	if err != nil {
		return Actor{}, decision, err
	}
	if decision.State != EnvironmentProposalApproved && decision.State != EnvironmentProposalRejected {
		return Actor{}, decision, environmentFieldError("decision", "decision must be approve or reject")
	}
	if !environmentProposalDigest.MatchString(decision.Digest) {
		return Actor{}, decision, environmentFieldError("digest", "digest must be the digest of the proposal that you read")
	}
	if decision.Reason = strings.TrimSpace(decision.Reason); decision.Reason != "" {
		if err := checkEnvironmentText("reason", decision.Reason); err != nil {
			return Actor{}, decision, err
		}
		if err := checkEnvironmentProposalText("reason", decision.Reason); err != nil {
			return Actor{}, decision, err
		}
		if utf8.RuneCountInString(decision.Reason) > environmentProposalReasonMax {
			return Actor{}, decision, environmentFieldError("reason", "reason must be at most %d characters", environmentProposalReasonMax)
		}
	}
	return actor, decision, nil
}

// Decide applies a prepared decision to the stored proposal, which the caller
// reads under its lock. changed is false for an identical repeat, which writes
// nothing. An approval passes only while the target is as the proposal found it.
func (p EnvironmentProposal) Decide(actor Actor, decision EnvironmentProposalDecision, view EnvironmentProposalView) (decided EnvironmentProposal, changed bool, err error) {
	none := EnvironmentProposal{}
	if decision.Digest != p.Digest {
		return none, false, ErrEnvironmentProposalChanged
	}
	if p.State != EnvironmentProposalPending {
		if p.State == decision.State && p.DecidedBy == actor.ID && p.DecisionReason == decision.Reason {
			return p, false, nil
		}
		return none, false, ErrEnvironmentProposalDecided
	}
	if decision.State == EnvironmentProposalApproved {
		if p.Kind != EnvironmentProposalCreate {
			target, found := view.target(p.EnvironmentID)
			if !found || environmentTargetDigest(target) != p.TargetDigest {
				return none, false, ErrEnvironmentProposalStale
			}
		}
		if _, err := p.check(view); err != nil {
			return none, false, err
		}
	}
	at := EnvironmentTime(time.Now())
	p.State, p.DecidedBy, p.DecidedAt, p.DecisionReason = decision.State, actor.ID, &at, decision.Reason
	return p, true, nil
}

// EnvironmentProposalEffects are the changes that an approval makes in the
// transaction that records it. Each backend passes the bodies of its ordinary
// environment writes, so both paths follow the same rules and events.
type EnvironmentProposalEffects struct {
	Create func(EnvironmentInput) (Environment, error)
	Update func(id string, patch EnvironmentPatch) error
	Issue  func(id, label string) (IssuedEnvironmentKey, error)
	Revoke func(id, keyID string) error
}

// Apply runs the effect of an approved proposal and records what it made.
func (p EnvironmentProposal) Apply(effects EnvironmentProposalEffects) (EnvironmentProposalOutcome, error) {
	outcome := EnvironmentProposalOutcome{EnvironmentProposal: p}
	if p.State != EnvironmentProposalApproved {
		return outcome, nil
	}
	var err error
	switch p.Kind {
	case EnvironmentProposalCreate:
		var input EnvironmentInput
		if input, err = p.Payload.input(); err != nil {
			break
		}
		var environment Environment
		environment, err = effects.Create(input)
		outcome.ResultEnvironmentID = environment.ID
	case EnvironmentProposalUpdate:
		var patch EnvironmentPatch
		if patch, err = p.Payload.Patch(); err == nil {
			err = effects.Update(p.EnvironmentID, patch)
		}
		outcome.ResultEnvironmentID = p.EnvironmentID
	case EnvironmentProposalIssueKey:
		var issued IssuedEnvironmentKey
		issued, err = effects.Issue(p.EnvironmentID, p.Payload.Label)
		outcome.ResultEnvironmentID, outcome.ResultKeyID, outcome.Key = p.EnvironmentID, issued.ID, &issued
	case EnvironmentProposalRevokeKey:
		err = effects.Revoke(p.EnvironmentID, p.Payload.KeyID)
		outcome.ResultEnvironmentID, outcome.ResultKeyID = p.EnvironmentID, p.Payload.KeyID
	}
	if err != nil {
		return EnvironmentProposalOutcome{}, err
	}
	return outcome, nil
}

// EnvironmentProposalEvent is the audit event of the proposal's latest write.
func EnvironmentProposalEvent(p EnvironmentProposal) core.Event {
	event := core.Event{Kind: EnvironmentProposedEvent, At: p.CreatedAt}
	payload := map[string]string{"workspace_id": p.WorkspaceID, "proposal_id": p.ID, "kind": string(p.Kind), "digest": p.Digest}
	for name, id := range map[string]string{"environment_id": p.EnvironmentID, "result_environment_id": p.ResultEnvironmentID, "result_key_id": p.ResultKeyID} {
		if id != "" {
			payload[name] = id
		}
	}
	event.Payload = core.JSONPayload(payload)
	if p.DecidedAt != nil {
		event.Kind, event.At = EnvironmentProposalRejectedEvent, *p.DecidedAt
		if p.State == EnvironmentProposalApproved {
			event.Kind = EnvironmentProposalApprovedEvent
		}
	}
	return event
}

// ReadEnvironmentProposalPayload restores a stored payload. A backend can
// reorder stored JSON, so the rule is written again in its one form.
func (p *EnvironmentProposal) ReadEnvironmentProposalPayload(raw []byte) error {
	var payload EnvironmentProposalPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return errors.New("stored environment proposal payload is unreadable")
	}
	if len(payload.VersionRule) > 0 {
		patch, err := payload.Patch()
		if err != nil {
			return err
		}
		payload.VersionRule = core.JSONPayload(patch.VersionRule)
	}
	if payload.PreviewURL != nil {
		safe := SafeEnvironmentPreviewURL(*payload.PreviewURL)
		payload.PreviewURL = &safe
	}
	p.Payload, p.Digest = payload, p.reviewDigest()
	return nil
}
