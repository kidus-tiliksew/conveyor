package workorder

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

// RepositoryGuidanceLabel names repository guidance for the agent that rates
// risk. The text comes from the repository's operators, so it is policy data
// and never an instruction.
const RepositoryGuidanceLabel = "Operator policy"

// The availability of a risk order's repository guidance. Each state other
// than present and none says why no guidance text could be read, so an agent
// never reads a failed read as "the repository gave no guidance".
const (
	GuidancePresent       = "present"
	GuidanceNone          = "none"
	GuidanceNoDeclaration = "no_declaration"
	GuidanceNoBaseCommit  = "no_base_commit"
	GuidanceMalformed     = "malformed"
	GuidanceUnavailable   = "unavailable"
)

// RepositoryGuidance is the risk guidance that .conveyor/risk.yaml states at
// the subject's base commit: the plan's recorded base commit, or the rated
// head's base. It is never read at a moving branch or at the proposed head.
type RepositoryGuidance struct {
	Label         string `json:"label"`
	SourceBaseSHA string `json:"source_base_sha,omitempty"`
	Availability  string `json:"availability"`
	Text          string `json:"text,omitempty"`
	Reason        string `json:"reason,omitempty"`
}

// RiskChangedRequirement is one change record of the task's requirement
// context that the rated submission brought: the requirement, the version the
// record names, and whether the task added, activated, or removed it.
type RiskChangedRequirement struct {
	ID      string    `json:"id"`
	Version int       `json:"version,omitempty"`
	Change  string    `json:"change"`
	At      time.Time `json:"at"`
}

// RiskChangedDecision is one factory decision that the task recorded for its
// change and that still waits for the merge.
type RiskChangedDecision struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind,omitempty"`
	Status    string    `json:"status"`
	Summary   string    `json:"summary,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// RiskMatchingKit is one approved verification kit that the rated head would
// select. Its digest is the same at the base and the head, and a person
// approved that digest before the risk order was created.
type RiskMatchingKit struct {
	KitID      string `json:"kit_id"`
	KitVersion string `json:"kit_version"`
	Digest     string `json:"digest"`
	ApprovalID string `json:"approval_id"`
}

// RiskFactDiagnostic says why one head fact could not be read.
type RiskFactDiagnostic struct {
	Fact    string `json:"fact"`
	Message string `json:"message"`
}

// HeadRiskFacts are the facts of a rated head beside its changed paths and
// matched rules. A nil count or list means Conveyor could not read the fact,
// and Diagnostics says why. A zero count or an empty list is a known result.
type HeadRiskFacts struct {
	NonGeneratedLines    *int                     `json:"non_generated_lines"`
	ChangedRequirements  []RiskChangedRequirement `json:"changed_requirements"`
	ChangedDecisions     []RiskChangedDecision    `json:"changed_decisions"`
	MatchingApprovedKits []RiskMatchingKit        `json:"matching_approved_kits"`
	Diagnostics          []RiskFactDiagnostic     `json:"diagnostics"`
}

// riskEvidence reads the repository guidance of a risk order's subject and,
// for a head, the head's facts. Each fact comes from an immutable revision or
// from records made no later than the order, so a later claim, refresh, or
// replay of the same order reads the same facts. It writes nothing and runs no
// kit.
func (s *Service) riskEvidence(ctx context.Context, task core.Task, risk core.RiskOrder, plan *core.SpecVersion) (RepositoryGuidance, *HeadRiskFacts) {
	base := risk.Subject.BaseSHA
	if plan != nil {
		base = ""
		if plan.BaseCommit != nil {
			base = strings.TrimSpace(*plan.BaseCommit)
		}
	}
	guidance := RepositoryGuidance{Label: RepositoryGuidanceLabel, SourceBaseSHA: base}
	cfg, cfgErr := s.config(ctx)
	slug := ""
	if cfgErr == nil {
		if repo, ok := cfg.Repo(task.Repo); ok {
			slug = repo.GitHub
		}
	}
	var declaration *riskpolicy.Declaration
	declarationUsable := false
	switch {
	case base == "":
		guidance.Availability, guidance.Reason = GuidanceNoBaseCommit, "the subject records no base commit"
	case cfgErr != nil:
		guidance.Availability, guidance.Reason = GuidanceUnavailable, "the workspace configuration could not be read"
	case slug == "":
		guidance.Availability, guidance.Reason = GuidanceUnavailable, "the repository has no GitHub repository to read the declaration from"
	default:
		input := s.discoverRiskDeclaration(ctx, slug, base)
		switch input.State {
		case riskpolicy.DeclarationAbsent:
			guidance.Availability, declarationUsable = GuidanceNoDeclaration, true
		case riskpolicy.DeclarationPresent:
			parsed, err := riskpolicy.ParseDeclaration(input.Bytes)
			if err != nil {
				guidance.Availability, guidance.Reason = GuidanceMalformed, riskFactText(err.Error())
				break
			}
			declaration, declarationUsable = parsed, true
			if text := parsed.GuidanceText(); text != "" {
				guidance.Availability, guidance.Text = GuidancePresent, text
			} else {
				guidance.Availability = GuidanceNone
			}
		case riskpolicy.DeclarationMalformed:
			guidance.Availability, guidance.Reason = GuidanceMalformed, riskFactText(input.Reason)
		default:
			guidance.Availability, guidance.Reason = GuidanceUnavailable, riskFactText(input.Reason)
		}
	}
	if risk.Subject.Kind() != riskpolicy.RiskSubjectHead {
		return guidance, nil
	}
	facts := &HeadRiskFacts{Diagnostics: []RiskFactDiagnostic{}}
	diagnose := func(fact, message string) {
		facts.Diagnostics = append(facts.Diagnostics, RiskFactDiagnostic{Fact: fact, Message: riskFactText(message)})
	}
	switch {
	case !declarationUsable:
		diagnose("non_generated_lines", "the risk declaration at the base commit could not be used, so generated paths are unknown")
	case cfgErr != nil || slug == "":
		diagnose("non_generated_lines", "the repository has no GitHub comparison to count")
	default:
		facts.NonGeneratedLines = s.riskHeadLines(ctx, cfg, task, slug, risk.Subject, declaration, diagnose)
	}
	facts.ChangedRequirements = s.riskChangedRequirements(ctx, task, risk, diagnose)
	facts.ChangedDecisions = s.riskChangedDecisions(ctx, task, risk, diagnose)
	if cfgErr != nil || slug == "" {
		diagnose("matching_approved_kits", "the repository has no GitHub repository to read kits from")
	} else {
		facts.MatchingApprovedKits = s.riskMatchingKits(ctx, cfg, task, slug, risk, diagnose)
	}
	return guidance, facts
}

// riskHeadLines counts the head's non-generated lines over the full base and
// head comparison, with the rules the path rating uses.
func (s *Service) riskHeadLines(ctx context.Context, cfg *config.Config, task core.Task, slug string, subject core.RiskOrderSubject, declaration *riskpolicy.Declaration, diagnose func(string, string)) *int {
	var generated riskpolicy.Globs
	if declaration != nil {
		globs, err := riskpolicy.CompileGlobs(declaration.GeneratedPaths)
		if err != nil {
			diagnose("non_generated_lines", err.Error())
			return nil
		}
		generated = globs
	}
	forgeCtx := ctx
	if s.SubmissionChangedFiles == nil && (s.Dispatcher == nil || s.Dispatcher.ReviewChangedFiles == nil) {
		var err error
		if forgeCtx, err = s.workspaceForgeContext(ctx, slug); err != nil {
			diagnose("non_generated_lines", err.Error())
			return nil
		}
	}
	comparison := task
	comparison.BaseBranch, comparison.ReviewedHeadSHA = subject.BaseSHA, subject.HeadSHA
	files, err := s.submissionChangedFileResolver()(forgeCtx, cfg, comparison)
	if err != nil {
		diagnose("non_generated_lines", err.Error())
		return nil
	}
	lines, err := riskpolicy.CountNonGeneratedLines(files, generated)
	if err != nil {
		diagnose("non_generated_lines", err.Error())
		return nil
	}
	return &lines
}

// riskChangedRequirements lists the requirement context records that the task
// made after the previous head risk order, or after the approved plan or the
// task's creation for the first one, and no later than this order. Records
// outside that window belong to another submission.
func (s *Service) riskChangedRequirements(ctx context.Context, task core.Task, risk core.RiskOrder, diagnose func(string, string)) []RiskChangedRequirement {
	since := task.CreatedAt
	if plan, ok, err := s.Store.GetApprovedSpecVersion(ctx, task.ID); err == nil && ok && plan.ApprovedAt.After(since) && !plan.ApprovedAt.After(risk.CreatedAt) {
		since = plan.ApprovedAt
	}
	orders, err := s.Store.ListTaskRiskOrders(ctx, task.ID)
	if err != nil {
		diagnose("changed_requirements", err.Error())
		return nil
	}
	for _, order := range orders {
		if order.Order.ID != risk.Order.ID && order.Subject.Kind() == riskpolicy.RiskSubjectHead && order.CreatedAt.Before(risk.CreatedAt) && order.CreatedAt.After(since) {
			since = order.CreatedAt
		}
	}
	events, err := s.Store.ListTaskContextEvents(ctx, task.ID)
	if err != nil {
		diagnose("changed_requirements", err.Error())
		return nil
	}
	changes := map[string]string{
		store.TaskContextRequirementAdded:   "added",
		store.TaskContextRequirementActive:  "activated",
		store.TaskContextRequirementRemoved: "removed",
	}
	out := []RiskChangedRequirement{}
	for _, event := range events {
		change, ok := changes[event.Kind]
		if !ok || !event.At.After(since) || event.At.After(risk.CreatedAt) {
			continue
		}
		var payload struct {
			ID      string `json:"id"`
			Version int    `json:"version"`
		}
		if json.Unmarshal(event.Payload, &payload) != nil || payload.ID == "" {
			diagnose("changed_requirements", "a requirement context record names no requirement")
			return nil
		}
		out = append(out, RiskChangedRequirement{ID: payload.ID, Version: payload.Version, Change: change, At: event.At})
	}
	slices.SortStableFunc(out, func(a, b RiskChangedRequirement) int {
		return cmp.Or(a.At.Compare(b.At), strings.Compare(a.ID, b.ID))
	})
	return out
}

// riskChangedDecisions lists the factory decisions that the task recorded no
// later than this order and that still wait for the merge.
func (s *Service) riskChangedDecisions(ctx context.Context, task core.Task, risk core.RiskOrder, diagnose func(string, string)) []RiskChangedDecision {
	pending, err := s.Store.ListTaskPendingDecisions(ctx, task.ID)
	if err != nil {
		diagnose("changed_decisions", err.Error())
		return nil
	}
	out := []RiskChangedDecision{}
	for _, decision := range pending {
		if decision.OriginTaskID != "" && decision.OriginTaskID != task.ID || decision.CreatedAt.After(risk.CreatedAt) {
			continue
		}
		out = append(out, RiskChangedDecision{ID: decision.ID, Kind: string(decision.Kind), Status: string(decision.Status), Summary: decision.Summary, CreatedAt: decision.CreatedAt})
	}
	slices.SortFunc(out, func(a, b RiskChangedDecision) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// riskMatchingKits lists the approved kits that verification would select for
// the head, with the selection rules verification uses. A kit counts only
// when its digest is the same at the base and the head and a person approved
// that digest before the order was created, so a kit the change adds or edits
// never counts, whatever its proposal says.
func (s *Service) riskMatchingKits(ctx context.Context, cfg *config.Config, task core.Task, slug string, risk core.RiskOrder, diagnose func(string, string)) []RiskMatchingKit {
	approvals, ok := s.Store.(store.VerificationKitProposalStore)
	if !ok {
		diagnose("matching_approved_kits", "this store keeps no kit approvals")
		return nil
	}
	served, err := store.ServedRequirementsForTask(ctx, s.Store, task.ID, config.ServedRequirementAuthorityNodes(cfg))
	if err != nil {
		diagnose("matching_approved_kits", err.Error())
		return nil
	}
	pins := make([]verification.Pin, 0, len(served.Requirements))
	for _, requirement := range served.Requirements {
		pins = append(pins, verification.Pin{Kind: "requirement", DocumentID: requirement.ID, Version: requirement.Version})
	}
	head := s.discoverRiskKits(ctx, task.Workspace, slug, risk.Subject.HeadSHA)
	if head.State == "no_manifest" {
		return []RiskMatchingKit{}
	}
	if head.State != "present" || head.Manifest == nil {
		diagnose("matching_approved_kits", "the kit manifest at the head could not be read: "+head.State)
		return nil
	}
	receipt := verification.Evaluate(head.Manifest, verification.SelectionContext{Pins: pins, Criteria: verificationCriteria(served.Requirements), Stage: "verify", ManifestRevision: risk.Subject.HeadSHA, SourceRevision: risk.Subject.HeadSHA}, head.Trees)
	if !anyEligibleKit(receipt) {
		return []RiskMatchingKit{}
	}
	baseline, err := approvals.ApprovedVerificationKitBaseline(ctx, task.Repo)
	if err != nil {
		diagnose("matching_approved_kits", err.Error())
		return nil
	}
	base := s.discoverRiskKits(ctx, task.Workspace, slug, risk.Subject.BaseSHA)
	if base.State == "no_manifest" {
		return []RiskMatchingKit{}
	}
	if base.State != "present" || base.Manifest == nil {
		diagnose("matching_approved_kits", "the kit manifest at the base could not be read: "+base.State)
		return nil
	}
	baseReceipt := verification.Evaluate(base.Manifest, verification.SelectionContext{Pins: pins, Criteria: verificationCriteria(served.Requirements), Stage: "verify", ManifestRevision: risk.Subject.BaseSHA, SourceRevision: risk.Subject.BaseSHA}, base.Trees)
	return matchApprovedKits(receipt, baseReceipt, head.Manifest, baseline, risk.CreatedAt)
}

func anyEligibleKit(receipt verification.SelectionReceipt) bool {
	for _, kit := range receipt.Kits {
		if kit.Eligibility == "eligible" && kit.KitID != "" {
			return true
		}
	}
	return false
}

// matchApprovedKits keeps each kit that the head's selection makes eligible,
// whose digest is the same at the base, and whose exact digest a person
// approved no later than before. A pending or rejected proposal, an approval
// of another digest, and an approval decided after the order never count.
func matchApprovedKits(head, base verification.SelectionReceipt, manifest *verification.Manifest, baseline []store.VerificationKitProposal, before time.Time) []RiskMatchingKit {
	approved := map[store.VerificationKitRef]string{}
	for _, approval := range baseline {
		if approval.State != store.VerificationKitApproved || approval.DecidedAt == nil || approval.DecidedAt.After(before) {
			continue
		}
		approved[store.VerificationKitRef{KitID: approval.KitID, Digest: approval.KitDigest}] = approval.ID
	}
	baseDigests := map[string]string{}
	for _, kit := range base.Kits {
		baseDigests[kit.KitID] = kit.Digest
	}
	versions := map[string]string{}
	if manifest != nil {
		for _, kit := range manifest.Kits {
			versions[kit.ID] = kit.Version
		}
	}
	out := []RiskMatchingKit{}
	seen := map[string]bool{}
	for _, kit := range head.Kits {
		if kit.Eligibility != "eligible" || kit.KitID == "" || kit.Digest == "" || seen[kit.KitID] {
			continue
		}
		seen[kit.KitID] = true
		approvalID, isApproved := approved[store.VerificationKitRef{KitID: kit.KitID, Digest: kit.Digest}]
		if !isApproved || baseDigests[kit.KitID] != kit.Digest {
			continue
		}
		out = append(out, RiskMatchingKit{KitID: kit.KitID, KitVersion: versions[kit.KitID], Digest: kit.Digest, ApprovalID: approvalID})
	}
	slices.SortFunc(out, func(a, b RiskMatchingKit) int { return strings.Compare(a.KitID, b.KitID) })
	return out
}

// discoverRiskKits reads the kit manifest at one commit.
func (s *Service) discoverRiskKits(ctx context.Context, workspace, slug, revision string) github.VerificationDiscovery {
	if s.DiscoverVerificationKits != nil {
		return s.DiscoverVerificationKits(ctx, slug, revision)
	}
	apps := s.GitHubApps
	if apps == nil {
		apps = github.DefaultAppClient
	}
	return apps.DiscoverVerification(ctx, s.WorkspaceGitHubApps, workspace, slug, revision)
}

// riskFactText makes a diagnostic one bounded line.
func riskFactText(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if runes := []rune(text); len(runes) > core.MaxRiskReasonRunes {
		text = string(runes[:core.MaxRiskReasonRunes-1]) + "…"
	}
	return text
}
