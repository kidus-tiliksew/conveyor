package workorder

import (
	"context"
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

// RiskChangedRequirement, RiskChangedDecision, and RiskFactDiagnostic are the
// records that a head's submission or refresh stored with its risk order.
type (
	RiskChangedRequirement = core.RiskChangedRequirement
	RiskChangedDecision    = core.RiskChangedDecision
	RiskFactDiagnostic     = core.RiskFactDiagnostic
)

// RiskMatchingKit is one approved verification kit that the rated head would
// select. Its digest is the same at the base and the head, and a person
// approved that digest before the risk order was created.
type RiskMatchingKit struct {
	KitID      string `json:"kit_id"`
	KitVersion string `json:"kit_version"`
	Digest     string `json:"digest"`
	ApprovalID string `json:"approval_id"`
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
	// The changed records and the kit selection inputs come from what the
	// submission or refresh stored with the order, so a later change of the
	// task or of the documents never changes them.
	recorded := risk.Evidence
	unrecorded := map[string]bool{}
	if recorded == nil {
		for _, fact := range []string{"changed_requirements", "changed_decisions", "matching_approved_kits"} {
			diagnose(fact, "the risk order was created before submission facts were recorded")
		}
	} else {
		for _, missing := range recorded.Unavailable {
			unrecorded[missing.Fact] = true
			diagnose(missing.Fact, missing.Message)
		}
		if !unrecorded["changed_requirements"] && recorded.ChangedRequirements != nil {
			facts.ChangedRequirements = slices.Clone(recorded.ChangedRequirements)
		}
		if !unrecorded["changed_decisions"] && recorded.ChangedDecisions != nil {
			facts.ChangedDecisions = slices.Clone(recorded.ChangedDecisions)
		}
	}
	switch {
	case recorded == nil:
	case unrecorded["selection_pins"] || recorded.SelectionPins == nil:
		diagnose("matching_approved_kits", "the risk order recorded no kit selection inputs")
	case cfgErr != nil || slug == "":
		diagnose("matching_approved_kits", "the repository has no GitHub repository to read kits from")
	default:
		facts.MatchingApprovedKits = s.riskMatchingKits(ctx, task, slug, risk, *recorded, diagnose)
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
	if s.SubmissionChangedFiles == nil && (s.Dispatcher == nil || s.Dispatcher.ChangedFilesReader() == nil) {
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

// riskMatchingKits lists the approved kits that verification would select for
// the head, with the selection rules verification uses. A kit counts only
// when its digest is the same at the base and the head and a person approved
// that digest before the order was created, so a kit the change adds or edits
// never counts, whatever its proposal says.
func (s *Service) riskMatchingKits(ctx context.Context, task core.Task, slug string, risk core.RiskOrder, recorded core.RiskOrderEvidence, diagnose func(string, string)) []RiskMatchingKit {
	approvals, ok := s.Store.(store.VerificationKitProposalStore)
	if !ok {
		diagnose("matching_approved_kits", "this store keeps no kit approvals")
		return nil
	}
	pins, criteria := riskVerificationPins(recorded.SelectionPins), riskVerificationPins(recorded.Criteria)
	head := s.discoverRiskKits(ctx, task.Workspace, slug, risk.Subject.HeadSHA)
	if head.State == "no_manifest" {
		return []RiskMatchingKit{}
	}
	if head.State != "present" || head.Manifest == nil {
		diagnose("matching_approved_kits", "the kit manifest at the head could not be read: "+head.State)
		return nil
	}
	receipt := verification.Evaluate(head.Manifest, verification.SelectionContext{Pins: pins, Criteria: criteria, Stage: "verify", ManifestRevision: risk.Subject.HeadSHA, SourceRevision: risk.Subject.HeadSHA}, head.Trees)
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
	baseReceipt := verification.Evaluate(base.Manifest, verification.SelectionContext{Pins: pins, Criteria: criteria, Stage: "verify", ManifestRevision: risk.Subject.BaseSHA, SourceRevision: risk.Subject.BaseSHA}, base.Trees)
	return matchApprovedKits(receipt, baseReceipt, head.Manifest, baseline, risk.CreatedAt)
}

// riskVerificationPins turns recorded pins into kit selection pins.
func riskVerificationPins(recorded []core.RiskEvidencePin) []verification.Pin {
	pins := make([]verification.Pin, 0, len(recorded))
	for _, pin := range recorded {
		pins = append(pins, verification.Pin{Kind: pin.Kind, DocumentID: pin.DocumentID, Version: pin.Version, AcceptanceCriterionID: pin.AcceptanceCriterionID})
	}
	return pins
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
