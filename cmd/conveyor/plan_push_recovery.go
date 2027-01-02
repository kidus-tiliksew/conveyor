package main

// Push records, proposal state, and intent recovery for `conveyor plan push`
// (feature-local-planning-drafts LP-2, LP-5 recovery column; req-local-planning
// AC-3.6, AC-3.13; DEC-83(1)). No factory route takes an idempotency key for
// proposals, so an interrupted post is resolved by reading factory state back.

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// Push record phases (LP-2).
const (
	PlanPushIntent   = "intent"
	PlanPushPosted   = "posted"
	PlanPushDropping = "dropping"
)

// Proposal states push reports (AC-3.6). A task has no proposal; once posted
// it is created.
const (
	planProposalPending   = "pending"
	planProposalConfirmed = "confirmed"
	planProposalDismissed = "dismissed"
	planProposalCreated   = "created"
)

// planProposalState is the factory state of one posted record.
type planProposalState struct {
	State  string
	Detail string
}

// proposalState reads the factory state of a posted record.
func (p *planPusher) proposalState(ctx context.Context, item PlanItem, record PlanPushRecord) (planProposalState, error) {
	detail := fmt.Sprintf("%s v%d", record.ServerID, record.Version)
	switch item.Kind {
	case PlanKindRequirement:
		requirement, found, err := p.api.requirement(ctx, record.ServerID)
		if err != nil {
			return planProposalState{}, fmt.Errorf("read requirement %s: %w", record.ServerID, err)
		}
		if !found {
			return planProposalState{}, fmt.Errorf("%s: the server no longer holds pushed requirement %s", item.ID, record.ServerID)
		}
		versions, err := p.api.requirementVersions(ctx, record.ServerID)
		if err != nil {
			return planProposalState{}, fmt.Errorf("read requirement %s versions: %w", record.ServerID, err)
		}
		for _, version := range versions {
			if version.Version != record.Version {
				continue
			}
			switch {
			case version.Confirmed:
				return planProposalState{State: planProposalConfirmed, Detail: detail}, nil
			case version.Retired && version.RetiredByVersion > 0:
				return planProposalState{State: planProposalDismissed, Detail: fmt.Sprintf("%s (retired by confirmed v%d)", detail, version.RetiredByVersion)}, nil
			case version.Retired:
				return planProposalState{State: planProposalDismissed, Detail: detail}, nil
			case requirement.CurrentVersion > version.Version:
				return planProposalState{State: planProposalDismissed, Detail: fmt.Sprintf("%s (superseded by confirmed v%d)", detail, requirement.CurrentVersion)}, nil
			}
			return planProposalState{State: planProposalPending, Detail: detail}, nil
		}
		return planProposalState{}, fmt.Errorf("%s: the server holds no version v%d of requirement %s", item.ID, record.Version, record.ServerID)
	case PlanKindSystemDesign:
		design, found, err := p.api.systemDesign(ctx, record.ServerID)
		if err != nil {
			return planProposalState{}, fmt.Errorf("read system design %s: %w", record.ServerID, err)
		}
		if !found {
			return planProposalState{}, fmt.Errorf("%s: the server no longer holds pushed System Design document %s", item.ID, record.ServerID)
		}
		versions, err := p.api.systemDesignVersions(ctx, record.ServerID)
		if err != nil {
			return planProposalState{}, fmt.Errorf("read system design %s versions: %w", record.ServerID, err)
		}
		for _, version := range versions {
			if version.Version != record.Version {
				continue
			}
			switch {
			case version.Confirmed:
				return planProposalState{State: planProposalConfirmed, Detail: detail}, nil
			case version.Dismissed:
				return planProposalState{State: planProposalDismissed, Detail: detail}, nil
			case design.CurrentVersion > version.Version:
				return planProposalState{State: planProposalDismissed, Detail: fmt.Sprintf("%s (superseded by confirmed v%d)", detail, design.CurrentVersion)}, nil
			}
			return planProposalState{State: planProposalPending, Detail: detail}, nil
		}
		return planProposalState{}, fmt.Errorf("%s: the server holds no version v%d of System Design document %s", item.ID, record.Version, record.ServerID)
	case PlanKindDecision:
		decision, found, err := p.api.decision(ctx, record.ServerID)
		if err != nil {
			return planProposalState{}, fmt.Errorf("read decision %s: %w", record.ServerID, err)
		}
		if !found {
			return planProposalState{}, fmt.Errorf("%s: the server no longer holds pushed decision %s", item.ID, record.ServerID)
		}
		switch decision.Status {
		case core.DecisionConfirmed:
			return planProposalState{State: planProposalConfirmed, Detail: decision.ID}, nil
		case core.DecisionSuperseded:
			return planProposalState{State: planProposalConfirmed, Detail: fmt.Sprintf("%s (superseded by %s)", decision.ID, decision.SupersededBy)}, nil
		case core.DecisionDismissed:
			return planProposalState{State: planProposalDismissed, Detail: decision.ID}, nil
		}
		return planProposalState{State: planProposalPending, Detail: decision.ID}, nil
	case PlanKindTask:
		task, found, err := p.api.task(ctx, record.ServerID)
		if err != nil {
			return planProposalState{}, fmt.Errorf("read task %s: %w", record.ServerID, err)
		}
		if !found {
			return planProposalState{}, fmt.Errorf("%s: the server no longer holds pushed task %s", item.ID, record.ServerID)
		}
		return planProposalState{State: planProposalCreated, Detail: fmt.Sprintf("task %s (%s)", task.ID, task.State)}, nil
	}
	return planProposalState{}, fmt.Errorf("%s: unknown item kind %q", item.ID, item.Kind)
}

// earlierPendingVersions returns the earlier versions of a dismissed record
// that still wait for a decision. The next record must keep them, or a later
// drop would report success while one of them can still be confirmed. A failed
// read, or a version missing from the factory's list, is an error, because a
// shorter list would forget that version.
func (p *planPusher) earlierPendingVersions(ctx context.Context, item PlanItem, record PlanPushRecord) ([]int, error) {
	var pending []int
	for _, version := range record.PendingVersions {
		earlier := record
		earlier.Version = version
		state, err := p.proposalState(ctx, item, earlier)
		if err != nil {
			return nil, err
		}
		if state.State == planProposalPending {
			pending = append(pending, version)
		}
	}
	return pending, nil
}

// followDismissedDraft records the newest version of a dismissed draft that a
// create reopens, also when another draft pushed it. All its versions are
// dismissed, so a later recovery knows that none of them is the lost post, even
// when one holds the same text.
func (p *planPusher) followDismissedDraft(ctx context.Context, entry *planPushEntry) error {
	item := entry.Item
	if item.Mode != PlanModeCreate {
		return nil
	}
	if item.Kind == PlanKindRequirement {
		if requirement, held := p.requirements[item.ID]; !held || !requirement.DismissedDraft() {
			return nil
		}
		versions, err := p.api.requirementVersions(ctx, item.ID)
		if err != nil {
			return fmt.Errorf("read requirement %s versions: %w", item.ID, err)
		}
		for _, version := range versions {
			entry.Dismissed = max(entry.Dismissed, version.Version)
		}
		return nil
	}
	if design, held := p.designs[item.ID]; !held || !design.DismissedDraft() {
		return nil
	}
	entry.Reopens = true
	versions, err := p.api.systemDesignVersions(ctx, item.ID)
	if err != nil {
		return fmt.Errorf("read system design %s versions: %w", item.ID, err)
	}
	for _, version := range versions {
		entry.Dismissed = max(entry.Dismissed, version.Version)
	}
	return nil
}

// planNormalizeContent applies the factory's content normalization for the
// kind: the requirement parser's edge trimming, or
// conveyor:internal/core/system_design.go#NormalizeSystemDesignContent.
func planNormalizeContent(kind PlanItemKind, content string) string {
	if kind == PlanKindRequirement {
		if document, err := planRequirementContent(content); err == nil {
			return document.Markdown
		}
		return strings.TrimSpace(strings.ReplaceAll(content, "\r\n", "\n"))
	}
	return core.NormalizeSystemDesignContent(content)
}

// planDocumentRecovery is the read-back outcome for a document intent.
type planDocumentRecovery struct {
	// Adopted holds the matching version; zero means post again.
	Adopted int
	// Held reports a created document's ID held with no matching version.
	Held bool
	// Unclaimed is a pending version that can be the lost post of an item
	// that changed since; zero means there is none.
	Unclaimed int
	// Ambiguous names every version that can be the lost post when the text
	// fits more than one and at least one of them still waits.
	Ambiguous []string
	// Moved is a pending version with the item's text and another parent, format,
	// or replacement list. It can be the lost post of the item before that
	// changed, or the version of another person. Difference says what differs.
	Moved      int
	Difference string
}

// recoverDocument resolves a requirement or System Design intent record by
// the LP-5 recovery column. A create adopts the newest version whose
// normalized content equals the request; a 404 posts again. A revise adopts
// the newest such version above base_version; none posts again. A requirement
// version must also give the parent that the request gives. digest is the
// item's current digest. When it differs from the digest of a post that
// followed a dismissal, the text no longer identifies that post. A pending
// version newer than every version the record names is then reported, because
// it can be the lost post or a version of another person. The same text does
// not identify the post either when two such versions hold it, because no
// version names its author. The same holds for any two versions that fit the
// request while one of them waits, whatever the record names.
func (p *planPusher) recoverDocument(ctx context.Context, item PlanItem, content string, record PlanPushRecord, digest string) (planDocumentRecovery, error) {
	type version struct {
		number    int
		content   string
		parent    string
		metadata  core.RequirementMetadata
		closed    bool
		dismissed bool
	}
	var versions, laterConfirmed []version
	var baseMetadata, currentMetadata core.RequirementMetadata
	current, reopenable, wantParent, currentParent := 0, false, "", ""
	switch item.Kind {
	case PlanKindRequirement:
		requirement, found, err := p.api.requirement(ctx, item.ID)
		if err != nil {
			return planDocumentRecovery{}, fmt.Errorf("read requirement %s: %w", item.ID, err)
		}
		if !found {
			return planDocumentRecovery{}, nil
		}
		current, reopenable, currentParent = requirement.CurrentVersion, requirement.DismissedDraft(), requirement.ParentID
		listed, err := p.api.requirementVersions(ctx, item.ID)
		if err != nil {
			return planDocumentRecovery{}, fmt.Errorf("read requirement %s versions: %w", item.ID, err)
		}
		for _, entry := range listed {
			versions = append(versions, version{entry.Version, entry.Content, entry.ParentID, entry.RequirementMetadata, entry.Confirmed || entry.Retired, entry.Retired})
			// A revision that states no parent keeps the one of its base version.
			if item.Mode == PlanModeRevise && entry.Version == item.BaseVersion {
				wantParent, baseMetadata = entry.ParentID, entry.RequirementMetadata
			}
			if entry.Version == current {
				currentMetadata = entry.RequirementMetadata
			}
			if entry.Confirmed && entry.Version > item.BaseVersion {
				laterConfirmed = append(laterConfirmed, version{number: entry.Version, parent: entry.ParentID, metadata: entry.RequirementMetadata})
			}
		}
	case PlanKindSystemDesign:
		design, found, err := p.api.systemDesign(ctx, item.ID)
		if err != nil {
			return planDocumentRecovery{}, fmt.Errorf("read system design %s: %w", item.ID, err)
		}
		if !found {
			return planDocumentRecovery{}, nil
		}
		current, reopenable = design.CurrentVersion, design.DismissedDraft()
		listed, err := p.api.systemDesignVersions(ctx, item.ID)
		if err != nil {
			return planDocumentRecovery{}, fmt.Errorf("read system design %s versions: %w", item.ID, err)
		}
		for _, entry := range listed {
			versions = append(versions, version{entry.Version, entry.Content, "", core.RequirementMetadata{}, entry.Confirmed || entry.Dismissed, entry.Dismissed})
		}
	}
	if item.ParentID != nil {
		wantParent = *item.ParentID
	}
	want := planNormalizeContent(item.Kind, content)
	// inherited reports a value that a revision can have taken from a version
	// that another person confirmed between the push's checks and its post.
	inherited := func(candidate version, same func(later version) bool) bool {
		return item.Mode == PlanModeRevise && record.Digest == digest &&
			slices.ContainsFunc(laterConfirmed, func(later version) bool {
				return later.number < candidate.number && same(later)
			})
	}
	inPlace := func(candidate version) bool {
		return candidate.parent == wantParent || item.ParentID == nil &&
			inherited(candidate, func(later version) bool { return later.parent == candidate.parent })
	}
	// The text alone cannot tell two conversions with other replacements apart.
	mapped := func(candidate version) bool {
		return planStatedMetadata(item, baseMetadata).matches(candidate.metadata) ||
			inherited(candidate, func(later version) bool {
				return planStatedMetadata(item, later.metadata).matches(candidate.metadata)
			})
	}
	// placed reports a version with the place, the format, and the replacements
	// that the request gives.
	placed := func(candidate version) bool { return inPlace(candidate) && mapped(candidate) }
	waits := func(candidate version) bool { return !candidate.closed && candidate.number > current }
	// foreign reports a version that cannot be the lost post, so its text must
	// not lead to its adoption: a waiting version that is older than one the
	// record names and is not named itself, or a version that was dismissed
	// before the lost post.
	foreign := func(version) bool { return false }
	if record.Version > 0 {
		named := append([]int{record.Version}, record.PendingVersions...)
		newest := slices.Max(named)
		held := map[int]bool{}
		for _, candidate := range versions {
			held[candidate.number] = true
		}
		for _, number := range named {
			// A list without a version that the record names is incomplete,
			// so it can also lack the lost post.
			if !held[number] {
				return planDocumentRecovery{}, fmt.Errorf("%s: the server holds no version v%d of %s %s", item.ID, number, planDocumentNoun(item.Kind), item.ID)
			}
		}
		var equal []string
		equalWaits := false
		for _, candidate := range versions {
			if candidate.number <= newest {
				continue
			}
			if record.Digest != digest {
				// An equal text proves nothing here: it can be the text of
				// another person.
				if waits(candidate) {
					return planDocumentRecovery{Unclaimed: candidate.number}, nil
				}
				continue
			}
			if planNormalizeContent(item.Kind, candidate.content) != want || !placed(candidate) {
				continue
			}
			// A closed version counts, because it can be the lost post while
			// the waiting one belongs to another person.
			state := "closed"
			if waits(candidate) {
				state, equalWaits = "pending", true
			}
			equal = append(equal, fmt.Sprintf("v%d (%s)", candidate.number, state))
		}
		if len(equal) > 1 && equalWaits {
			return planDocumentRecovery{Ambiguous: equal}, nil
		}
		foreign = func(candidate version) bool {
			// The lost post followed the dismissal of record.Version, so a
			// version dismissed up to there is an earlier post. A redraft can
			// repeat its text, for example to change only the title. An item
			// that changed since the lost post needs a new proposal when that
			// post was dismissed too.
			if candidate.dismissed && (candidate.number <= record.Version || record.Digest != digest) {
				return true
			}
			return waits(candidate) && candidate.number < newest && !slices.Contains(named, candidate.number)
		}
	}
	// keeps reports an item that states no parent, so its confirmation must not
	// move the requirement.
	keeps := item.Kind == PlanKindRequirement && item.Mode == PlanModeRevise && item.ParentID == nil
	adopted, moved := 0, version{}
	var possible []version
	for _, candidate := range versions {
		if item.Mode == PlanModeRevise && candidate.number <= item.BaseVersion || foreign(candidate) {
			continue
		}
		if planNormalizeContent(item.Kind, candidate.content) != want {
			continue
		}
		// A version that the record names has its answer, so it is not the lost
		// post.
		answered := candidate.number == record.Version || slices.Contains(record.PendingVersions, candidate.number)
		if placed(candidate) && !answered {
			possible = append(possible, candidate)
		}
		// Confirming a version that holds an older value of a field that the item
		// leaves out would undo another person's change.
		upToDate := !waits(candidate) || (!keeps || candidate.parent == currentParent) &&
			(item.Mode != PlanModeRevise || planStatedMetadata(item, currentMetadata).matches(candidate.metadata))
		if placed(candidate) && upToDate {
			adopted = max(adopted, candidate.number)
		} else if waits(candidate) && !answered && candidate.number > moved.number {
			moved = candidate
		}
	}
	// No version names its author, so two that can both be the lost post stay
	// apart until each pending one has its answer. Taking one could later dismiss
	// the proposal of another person.
	if len(possible) > 1 && slices.ContainsFunc(possible, waits) {
		var ambiguous []string
		for _, candidate := range possible {
			state := "closed"
			if waits(candidate) {
				state = "pending"
			}
			ambiguous = append(ambiguous, fmt.Sprintf("v%d (%s, %s)", candidate.number, state, planParentPhrase(candidate.parent)))
		}
		return planDocumentRecovery{Ambiguous: ambiguous}, nil
	}
	// An unchanged item adopts only its own move. A changed one cannot tell
	// whether the lost post is the version with the old parent.
	if moved.number > 0 && (adopted == 0 || record.Digest != digest) {
		difference := planParentPhrase(moved.parent)
		if inPlace(moved) && (!keeps || moved.parent == currentParent) {
			difference = "has another format or other legacy_replacements"
		}
		return planDocumentRecovery{Moved: moved.number, Difference: difference}, nil
	}
	if adopted > 0 {
		return planDocumentRecovery{Adopted: adopted}, nil
	}
	// A dismissed draft does not hold its ID, so a create posts again and
	// reopens it.
	return planDocumentRecovery{Held: item.Mode == PlanModeCreate && len(record.PendingVersions) == 0 && !reopenable}, nil
}

// planMetadata is the format and the replacements that a request results in.
type planMetadata core.RequirementMetadata

// planStatedMetadata returns what the item states, with the values of held for
// each field that it leaves out.
func planStatedMetadata(item PlanItem, held core.RequirementMetadata) planMetadata {
	result := planMetadata(held)
	if item.Format != "" {
		result.Format = item.Format
	}
	if item.LegacyReplacements != nil {
		result.LegacyReplacements = item.LegacyReplacements
	}
	return result
}

// matches compares the format and the target of each replacement. The server
// sets target versions itself, so a different one is no difference.
func (m planMetadata) matches(stored core.RequirementMetadata) bool {
	if cmp.Or(m.Format, core.RequirementFormatLegacy) != cmp.Or(stored.Format, core.RequirementFormatLegacy) ||
		len(m.LegacyReplacements) != len(stored.LegacyReplacements) {
		return false
	}
	for _, entry := range m.LegacyReplacements {
		if other, held := stored.Replacement(entry.SourceID); !held || !entry.SameTarget(other) {
			return false
		}
	}
	return true
}

// planDecisionEqual compares a server decision with the fields push sends.
func planDecisionEqual(decision core.Decision, body map[string]any) bool {
	field := func(name string) string {
		value, _ := body[name].(string)
		return strings.TrimSpace(value)
	}
	if summary, scoped := body["summary"].(string); scoped && strings.TrimSpace(decision.Summary) != strings.TrimSpace(summary) {
		return false
	}
	return strings.TrimSpace(decision.Statement) == field("statement") &&
		strings.TrimSpace(decision.Context) == field("context") &&
		strings.TrimSpace(decision.AlternativesRejected) == field("alternatives_rejected") &&
		strings.TrimSpace(decision.Supersedes) == field("supersedes") &&
		planDecisionLinksEqual(decision, body)
}

// planDecisionLinksEqual compares the links that push sent with the links the
// factory holds. A request without links matches only a decision without
// links, so a retry never adopts a decision whose scope differs in either
// direction. The factory stores links normalized, so only order and repeats
// are set aside here. The live record is not normalized as new input, because
// the defaults of a live read would make an old decision look linked.
func planDecisionLinksEqual(decision core.Decision, body map[string]any) bool {
	sentIDs, _ := body["requirement_ids"].([]any)
	var sent []string
	for _, value := range sentIDs {
		id, _ := value.(string)
		sent = append(sent, id)
	}
	if !slices.Equal(planSortedSet(sent), planSortedSet(decision.RequirementIDs)) {
		return false
	}
	sentScopes, _ := body["governs"].([]any)
	sentPaths := map[string][]string{}
	for _, value := range sentScopes {
		scope, _ := value.(map[string]any)
		repository, _ := scope["repository"].(string)
		paths, _ := scope["paths"].([]any)
		for _, path := range paths {
			text, _ := path.(string)
			sentPaths[repository] = append(sentPaths[repository], text)
		}
	}
	heldPaths := map[string][]string{}
	for _, scope := range decision.Governs {
		heldPaths[scope.Repository] = append(heldPaths[scope.Repository], scope.Paths...)
	}
	return maps.EqualFunc(sentPaths, heldPaths, func(a, b []string) bool {
		return slices.Equal(planSortedSet(a), planSortedSet(b))
	})
}

// planSortedSet returns values sorted and without repeats, as a new slice.
func planSortedSet(values []string) []string {
	result := slices.Clone(values)
	slices.Sort(result)
	return slices.Compact(result)
}

// planIntakeKey is the task intake key `plan:<draft_id>:<item-id>:<digest>`
// (LP-5 task row).
func planIntakeKey(draftID, itemID, digest string) string {
	return "plan:" + draftID + ":" + itemID + ":" + digest
}
