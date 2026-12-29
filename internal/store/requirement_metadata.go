package store

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
)

// RequirementMetadataNode is what the metadata checks need to know about
// another requirement. Every field but Archived comes from its current confirmed
// version. CurrentVersion is zero, and the rest is empty, without one.
type RequirementMetadataNode struct {
	ParentID       string
	Archived       bool
	CurrentVersion int
	Format         core.RequirementFormat
	Statements     []core.RequirementStatement
}

// RequirementMetadataLookup reads one requirement of the bound workspace inside
// the caller's transaction. An unknown ID is ErrNotFound.
type RequirementMetadataLookup func(id string) (RequirementMetadataNode, error)

// RequirementMetadataState is what a requirement's confirmed versions fix for
// its next one.
type RequirementMetadataState struct {
	// Current is the metadata of the current confirmed version.
	Current core.RequirementMetadata
	// LegacyIDs are the statement and criterion IDs of every confirmed legacy
	// version. An ID that only a draft used was never citable, so it is absent.
	LegacyIDs []string
}

// RequirementMetadataStateOf derives the state from versions in version order.
// It ignores every version that is not confirmed.
func RequirementMetadataStateOf(versions []core.RequirementVersion) RequirementMetadataState {
	state := RequirementMetadataState{Current: core.RequirementMetadata{Format: core.RequirementFormatLegacy}}
	seen := map[string]bool{}
	for _, version := range versions {
		if !version.Confirmed {
			continue
		}
		// Confirmation only moves forward, so the last confirmed version is current.
		state.Current = version.RequirementMetadata.Clone()
		if version.Format == core.RequirementFormatStory {
			continue
		}
		for _, statement := range version.Statements {
			for _, id := range core.RequirementStatementIDs(statement) {
				if !seen[id] {
					seen[id] = true
					state.LegacyIDs = append(state.LegacyIDs, id)
				}
			}
		}
	}
	return state
}

// ResolveRequirementMetadata replaces a proposal's metadata input with the
// values that the version stores, and refuses input that has no stored form.
func ResolveRequirementMetadata(version *core.RequirementVersion, state RequirementMetadataState) error {
	metadata, current := version.RequirementMetadata.Clone(), state.Current.Clone()
	if metadata.Format == "" {
		metadata.Format = cmp.Or(current.Format, core.RequirementFormatLegacy)
	}
	if metadata.Format != core.RequirementFormatLegacy && metadata.Format != core.RequirementFormatStory {
		return Refusef("requirement format %q is unknown; use legacy or story", metadata.Format)
	}
	if metadata.RelatedRequirementIDs == nil {
		metadata.RelatedRequirementIDs = current.RelatedRequirementIDs
	}
	for i, id := range metadata.RelatedRequirementIDs {
		if metadata.RelatedRequirementIDs[i] = strings.TrimSpace(id); metadata.RelatedRequirementIDs[i] == "" {
			return Refusef("related_requirement_ids contains an empty ID")
		}
	}
	slices.Sort(metadata.RelatedRequirementIDs)
	metadata.RelatedRequirementIDs = slices.Compact(metadata.RelatedRequirementIDs)
	if metadata.LegacyReplacements == nil {
		metadata.LegacyReplacements = current.LegacyReplacements
	}
	for i := range metadata.LegacyReplacements {
		entry := &metadata.LegacyReplacements[i]
		entry.SourceID = strings.TrimSpace(entry.SourceID)
		entry.TargetRequirementID = strings.TrimSpace(entry.TargetRequirementID)
		entry.TargetCriterionID = strings.TrimSpace(entry.TargetCriterionID)
		entry.TargetVersion = 0
		if held, ok := current.Replacement(entry.SourceID); ok && held.SameTarget(*entry) {
			entry.TargetVersion = held.TargetVersion
		}
	}
	slices.SortStableFunc(metadata.LegacyReplacements, func(a, b core.RequirementReplacement) int {
		return cmp.Compare(a.SourceID, b.SourceID)
	})
	// One stored form of an empty list keeps the comparison of two proposals exact.
	if len(metadata.RelatedRequirementIDs) == 0 {
		metadata.RelatedRequirementIDs = nil
	}
	if len(metadata.LegacyReplacements) == 0 {
		metadata.LegacyReplacements = nil
	}
	version.RequirementMetadata = metadata
	return nil
}

// ValidateRequirementMetadata checks a version's resolved metadata against its
// own statements and the current confirmed corpus. publish is true at
// confirmation, which needs a confirmed target for each new link and records the
// target version of each new replacement. A link or a replacement that the
// confirmed version already holds passes, so later changes to another
// requirement never block a text revision.
//
// The caller holds the workspace's document lock from before the first lookup to
// the commit.
func ValidateRequirementMetadata(version *core.RequirementVersion, state RequirementMetadataState, publish bool, lookup RequirementMetadataLookup) error {
	story := version.Format == core.RequirementFormatStory
	if story {
		if err := core.ValidateRequirementStory(version.Statements); err != nil {
			return Refuse(err)
		}
		// The statements come from what the parser reads. The text can hold more.
		if err := pipeline.ValidateRequirementStoryBlock(version.Content); err != nil {
			return Refuse(err)
		}
	} else if state.Current.Format == core.RequirementFormatStory {
		return Refusef("requirement %s has the story format and cannot return to the legacy format", version.RequirementID)
	}
	for _, id := range version.RelatedRequirementIDs {
		if slices.Contains(state.Current.RelatedRequirementIDs, id) {
			continue
		}
		if id == version.RequirementID {
			return Refusef("requirement %s cannot be related to itself", id)
		}
		if _, err := requirementMetadataTarget("related requirement", id, publish, lookup); err != nil {
			return err
		}
	}
	return validateRequirementReplacements(version, state, publish, lookup)
}

// requirementMetadataTarget reads a requirement that a new link or replacement
// names. A proposal can name a draft, because both can be proposed together.
func requirementMetadataTarget(role, id string, publish bool, lookup RequirementMetadataLookup) (RequirementMetadataNode, error) {
	node, err := lookup(id)
	switch {
	case errors.Is(err, ErrNotFound):
		return node, Missingf("%s %s not found", role, id)
	case err != nil:
		return node, fmt.Errorf("read %s %s: %w", role, id, err)
	case node.Archived:
		return node, Refusef("%s %s is archived", role, id)
	case publish && node.CurrentVersion == 0:
		return node, Refusef("%s %s has no confirmed version", role, id)
	}
	return node, nil
}

func validateRequirementReplacements(version *core.RequirementVersion, state RequirementMetadataState, publish bool, lookup RequirementMetadataLookup) error {
	if version.Format != core.RequirementFormatStory {
		if len(version.LegacyReplacements) > 0 {
			return Refusef("legacy_replacements needs the story format")
		}
		return nil
	}
	mapped := map[string]bool{}
	for i := range version.LegacyReplacements {
		entry := &version.LegacyReplacements[i]
		if mapped[entry.SourceID] {
			return Refusef("legacy_replacements names %s more than once", entry.SourceID)
		}
		mapped[entry.SourceID] = true
		if !slices.Contains(state.LegacyIDs, entry.SourceID) {
			return Refusef("legacy_replacements names %q, which no confirmed legacy version of requirement %s has", entry.SourceID, version.RequirementID)
		}
		if held, ok := state.Current.Replacement(entry.SourceID); ok && held.SameTarget(*entry) {
			entry.TargetVersion = held.TargetVersion
			continue
		}
		targetVersion, err := validateRequirementReplacement(version, *entry, publish, lookup)
		if err != nil {
			return err
		}
		if publish {
			entry.TargetVersion = targetVersion
		}
	}
	for _, id := range state.LegacyIDs {
		// The number can name other text in the new format, so the store never
		// guesses that a kept number means the same.
		if !mapped[id] {
			return Refusef("legacy_replacements has no entry for %s of requirement %s", id, version.RequirementID)
		}
	}
	return nil
}

// validateRequirementReplacement checks one new entry and returns the version of
// its target that the entry names.
func validateRequirementReplacement(version *core.RequirementVersion, entry core.RequirementReplacement, publish bool, lookup RequirementMetadataLookup) (int, error) {
	_, _, criterion := core.AcceptanceCriterionNumber(entry.SourceID)
	switch {
	case entry.TargetRequirementID == "":
		return 0, Refusef("the replacement of %s needs a target_requirement_id", entry.SourceID)
	case criterion && entry.TargetCriterionID == "":
		return 0, Refusef("the replacement of criterion %s needs a target_criterion_id", entry.SourceID)
	case !criterion && entry.TargetCriterionID != "":
		return 0, Refusef("the replacement of statement %s is a requirement and takes no target_criterion_id", entry.SourceID)
	}
	statements, targetVersion := version.Statements, version.Version
	if entry.TargetRequirementID != version.RequirementID {
		node, err := requirementMetadataTarget("replacement requirement", entry.TargetRequirementID, publish, lookup)
		if err != nil {
			return 0, err
		}
		if node.CurrentVersion == 0 {
			// Confirmation checks the rest, once the draft is confirmed.
			return 0, nil
		}
		if node.Format != core.RequirementFormatStory {
			return 0, Refusef("replacement requirement %s does not have the story format", entry.TargetRequirementID)
		}
		below, err := requirementIsBelow(node, version.RequirementID, lookup)
		if err != nil {
			return 0, err
		}
		if !below {
			return 0, Refusef("replacement requirement %s is not below requirement %s in the tree", entry.TargetRequirementID, version.RequirementID)
		}
		statements, targetVersion = node.Statements, node.CurrentVersion
	}
	if criterion && requirementCriterion(statements, entry.TargetCriterionID) == nil {
		return 0, Refusef("the replacement of %s names %s, which requirement %s does not have", entry.SourceID, entry.TargetCriterionID, entry.TargetRequirementID)
	}
	return targetVersion, nil
}

// requirementIsBelow follows confirmed parents from node up to ancestor.
func requirementIsBelow(node RequirementMetadataNode, ancestor string, lookup RequirementMetadataLookup) (bool, error) {
	visited := map[string]bool{}
	for id := node.ParentID; id != "" && !visited[id]; id = node.ParentID {
		if id == ancestor {
			return true, nil
		}
		visited[id] = true
		var err error
		if node, err = lookup(id); err != nil {
			return false, fmt.Errorf("read parent requirement %s: %w", id, err)
		}
	}
	return false, nil
}

func requirementCriterion(statements []core.RequirementStatement, id string) *core.AcceptanceCriterion {
	for _, statement := range statements {
		for _, criterion := range statement.AcceptanceCriteria {
			if criterion.ID == id {
				return &criterion
			}
		}
	}
	return nil
}

func requirementStatementByID(statements []core.RequirementStatement, id string) *core.RequirementStatement {
	for _, statement := range statements {
		if statement.ID == id {
			return &statement
		}
	}
	return nil
}

// EncodeRequirementMetadata returns the stored form of a version's metadata. It
// is nil for a legacy version without links, which is how every version from
// before the column reads.
func EncodeRequirementMetadata(metadata core.RequirementMetadata) ([]byte, error) {
	if metadata.Format != core.RequirementFormatStory && len(metadata.RelatedRequirementIDs) == 0 && len(metadata.LegacyReplacements) == 0 {
		return nil, nil
	}
	return json.Marshal(metadata)
}

// DecodeRequirementMetadata reads the stored form.
func DecodeRequirementMetadata(raw []byte) (core.RequirementMetadata, error) {
	var metadata core.RequirementMetadata
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &metadata); err != nil {
			return core.RequirementMetadata{}, fmt.Errorf("decode requirement metadata: %w", err)
		}
	}
	metadata.Format = cmp.Or(metadata.Format, core.RequirementFormatLegacy)
	return metadata, nil
}

// RequirementResolutionReader is the part of a store that the lookup reads.
type RequirementResolutionReader interface {
	GetRequirement(ctx context.Context, id string) (core.Requirement, error)
	GetRequirementVersion(ctx context.Context, requirementID string, version int) (core.RequirementVersion, error)
}

// ResolveRequirementLocalID finds what a statement or criterion ID of one
// requirement names now. A confirmed replacement answers before a local ID,
// because the new format can use the same number for other text. A positive
// version reads that version alone, so a later conversion does not change the
// answer. A malformed ID is a refusal, and an unknown one is ErrNotFound.
func ResolveRequirementLocalID(ctx context.Context, st RequirementResolutionReader, requirementID, localID string, version int) (core.RequirementResolution, error) {
	_, statementID := core.RequirementStatementNumber(localID)
	_, _, criterionID := core.AcceptanceCriterionNumber(localID)
	if !statementID && !criterionID {
		return core.RequirementResolution{}, Refusef("%q is not a statement or criterion ID; use REQ-n or AC-n.m", localID)
	}
	requirement, err := st.GetRequirement(ctx, requirementID)
	if err != nil {
		return core.RequirementResolution{}, err
	}
	explicit := version > 0
	if !explicit {
		if version = requirement.CurrentVersion; version == 0 {
			return core.RequirementResolution{}, Missingf("requirement %s has no confirmed version", requirementID)
		}
	}
	source, err := st.GetRequirementVersion(ctx, requirementID, version)
	if err != nil {
		return core.RequirementResolution{}, err
	}
	resolution := core.RequirementResolution{RequirementID: requirementID, LocalID: localID, SourceVersion: version}
	target, text, textID := requirement, source, localID
	// A proposal's replacements are not confirmed, so they answer nothing.
	if entry, ok := source.Replacement(localID); ok && source.Confirmed {
		resolution.Replaced, textID = true, entry.TargetCriterionID
		if target, text, err = replacementText(ctx, st, requirement, entry, explicit); err != nil {
			return core.RequirementResolution{}, err
		}
	}
	switch {
	case criterionID:
		resolution.Criterion = requirementCriterion(text.Statements, textID)
	case resolution.Replaced && len(text.Statements) == 1:
		resolution.Statement = &text.Statements[0]
	case !resolution.Replaced:
		resolution.Statement = requirementStatementByID(text.Statements, textID)
	}
	if resolution.Statement == nil && resolution.Criterion == nil {
		return core.RequirementResolution{}, Missingf("requirement %s version %d has no %s", requirementID, version, localID)
	}
	resolution.TargetRequirementID, resolution.TargetTitle, resolution.TargetVersion = target.ID, target.Title, text.Version
	resolution.Confirmed, resolution.Archived = text.Confirmed, target.Archived
	resolution.Historical = version != requirement.CurrentVersion || text.Version != target.CurrentVersion
	resolution.ActiveAuthority = resolution.Confirmed && !resolution.Archived && !resolution.Historical
	return resolution, nil
}

// replacementText reads the requirement and version that an entry names. The
// current version answers a current lookup. When it no longer has the criterion,
// or for a historical lookup, the version from the confirmation answers.
func replacementText(ctx context.Context, st RequirementResolutionReader, source core.Requirement, entry core.RequirementReplacement, historical bool) (core.Requirement, core.RequirementVersion, error) {
	target := source
	var err error
	if entry.TargetRequirementID != source.ID {
		if target, err = st.GetRequirement(ctx, entry.TargetRequirementID); err != nil {
			return target, core.RequirementVersion{}, err
		}
	}
	if !historical && target.CurrentVersion != entry.TargetVersion {
		current, err := st.GetRequirementVersion(ctx, target.ID, target.CurrentVersion)
		if err != nil || entry.TargetCriterionID == "" || requirementCriterion(current.Statements, entry.TargetCriterionID) != nil {
			return target, current, err
		}
	}
	text, err := st.GetRequirementVersion(ctx, target.ID, entry.TargetVersion)
	return target, text, err
}
