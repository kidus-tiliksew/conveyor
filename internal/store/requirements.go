package store

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
)

// Requirement and planning-session persistence for the in-memory store.
// Requirements are versioned and confirmed, never gated (component-document-corpus);
// planning sessions are durable and produce at most one artifact.

// PlanningFinalizeRequest finalizes a session against exactly one produced
// artifact. A finalized session never carries approval authority: producing a
// blueprint parent task leaves the operator approval gate untouched.
type PlanningFinalizeRequest struct {
	SessionID string
	// RequirementID and TaskID are mutually exclusive.
	RequirementID        string
	TaskID               string
	SystemDesignID       string
	BundleID             string
	TranscriptArtifactID string
	// Title is the produced artifact's title, which replaces the session's
	// goal-derived provisional title. An empty title
	// leaves the provisional one in place.
	Title string
}

// RequirementExistsError refuses a new requirement whose ID the workspace
// already holds. A caller tells this conflict from invalid input by its type.
type RequirementExistsError struct{ RequirementID string }

func (e *RequirementExistsError) Error() string {
	return fmt.Sprintf("requirement %s already exists", e.RequirementID)
}

type missingRecordError struct{ text string }

func (e *missingRecordError) Error() string        { return e.text }
func (e *missingRecordError) Is(target error) bool { return target == ErrNotFound }

// Missingf is an ErrNotFound whose text is exactly the formatted sentence, for a
// record whose answer already had its own sentence before it had a type.
func Missingf(format string, args ...any) error {
	return &missingRecordError{text: fmt.Sprintf(format, args...)}
}

// NormalizeRequirementVersionDocument enforces that the denormalized statement
// JSON is exactly the machine fence stored in Content. Older callers that pass
// prose plus statements are normalized into the canonical fenced document at
// this persistence boundary. Historical feature-migration seeds are the sole
// exception: migration 046 intentionally preserved their prose verbatim.
func NormalizeRequirementVersionDocument(version *core.RequirementVersion) error {
	if version.Origin == core.RequirementOriginFeatureMigration && len(version.Statements) == 0 {
		return nil
	}
	document, err := pipeline.ParseRequirementDocument(version.Content)
	if err != nil {
		if !strings.Contains(version.Content, "```conveyor:") {
			document, err = pipeline.RenderRequirementDocument(version.Content, version.Statements)
			if err == nil {
				version.Content = document.Markdown
				return nil
			}
		}
		return fmt.Errorf("requirement content/statement coherence: %w", err)
	}
	if !reflect.DeepEqual(document.Statements, version.Statements) {
		return fmt.Errorf("requirement content/statement coherence: stored statements diverge from the conveyor:requirements fence")
	}
	return nil
}

// Validate keeps the produced-artifact contract exclusive. A session that
// produced nothing is abandoned, not finalized.
func (r PlanningFinalizeRequest) Validate() error {
	produced := 0
	for _, id := range []string{r.RequirementID, r.TaskID, r.SystemDesignID, r.BundleID} {
		if id != "" {
			produced++
		}
	}
	if produced > 1 {
		return fmt.Errorf("planning session produces a requirement, a system design, a blueprint task, or a bundle, never more than one")
	}
	if produced == 0 {
		return fmt.Errorf("planning session finalize requires a produced requirement, system design, blueprint task, or bundle")
	}
	return nil
}

func (m *memory) CreateRequirement(ctx context.Context, requirement core.Requirement, first core.RequirementVersion) (core.Requirement, core.RequirementVersion, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Requirement{}, core.RequirementVersion{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	workspace := workspaceOrDefault(ctx, requirement.Workspace)
	if requirement.ID == "" {
		return core.Requirement{}, core.RequirementVersion{}, Refusef("requirement id is required")
	}
	if requirement.Title == "" {
		return core.Requirement{}, core.RequirementVersion{}, Refusef("requirement title is required")
	}
	requirement = requirement.WithoutArchive()
	// Only a confirmation sets the current parent.
	requirement.ParentID = ""
	requirement.Slug = core.CreatedDocumentSlug(requirement.ID, requirement.Title, requirement.Slug)
	key := memoryScopedKey{workspace: workspace, id: requirement.ID}
	draft, reopening := m.requirements[key]
	if reopening && !draft.DismissedDraft() {
		return core.Requirement{}, core.RequirementVersion{}, &RequirementExistsError{RequirementID: requirement.ID}
	}
	slugHolder, err := m.requirementSlugHolderLocked(key, requirement.Slug)
	if err != nil {
		return core.Requirement{}, core.RequirementVersion{}, err
	}
	if err := core.ValidateRequirementOrigin(first); err != nil {
		return core.Requirement{}, core.RequirementVersion{}, Refuse(err)
	}
	if err := core.ValidateRequirementStatements(first.Statements); err != nil {
		return core.Requirement{}, core.RequirementVersion{}, Refuse(err)
	}
	if err := NormalizeRequirementVersionDocument(&first); err != nil {
		return core.Requirement{}, core.RequirementVersion{}, Refuse(err)
	}
	ResolveRequirementParent(&first, "")
	if err := ValidateRequirementParent(requirement.ID, first.ParentID, "", false, m.requirementParentLookupLocked(workspace)); err != nil {
		return core.Requirement{}, core.RequirementVersion{}, err
	}
	first.RequirementID = requirement.ID
	if err := ResolveRequirementMetadata(&first, RequirementMetadataState{}); err != nil {
		return core.Requirement{}, core.RequirementVersion{}, err
	}
	if err := ValidateRequirementMetadata(&first, RequirementMetadataState{}, false, m.requirementMetadataLookupLocked(workspace)); err != nil {
		return core.Requirement{}, core.RequirementVersion{}, err
	}
	now := time.Now().UTC()
	requirement.Workspace = workspace
	// current_version stays zero: a new document is visibly pending, never
	// silently authoritative.
	requirement.CurrentVersion = 0
	requirement.StatementHighWaterMark = core.RequirementStatementHighWaterMark(first.Statements)
	if requirement.CreatedAt.IsZero() {
		requirement.CreatedAt = now
	}
	requirement.UpdatedAt = now
	if reopening {
		// The dismissed versions stay in history, so the document keeps its
		// creation time and its mark.
		requirement.CreatedAt = draft.CreatedAt
		requirement.StatementHighWaterMark = max(draft.StatementHighWaterMark, requirement.StatementHighWaterMark)
	}

	first.Workspace = workspace
	first.Version = len(m.requirementVersions[key]) + 1
	first.Confirmed = false
	first.ConfirmedBy = ""
	first.ConfirmedAt = time.Time{}
	first.Retired = false
	first.RetiredBy = ""
	first.RetiredAt = time.Time{}
	first.DismissalNote = ""
	first.RetiredByVersion = 0
	if first.CreatedAt.IsZero() {
		first.CreatedAt = now
	}

	m.releaseRequirementSlugLocked(slugHolder)
	m.requirements[key] = requirement
	m.requirementVersions[key] = append(m.requirementVersions[key], first.Clone())
	if !reopening {
		m.appendEventLocked(ctx, core.Event{Kind: "requirement.created", Payload: core.JSONPayload(map[string]any{
			"workspace_id": workspace, "requirement_id": requirement.ID,
			"slug": requirement.Slug, "title": requirement.Title,
		})})
	}
	m.appendEventLocked(ctx, core.Event{Kind: "requirement.version_proposed", Payload: core.JSONPayload(map[string]any{
		"workspace_id": workspace, "requirement_id": requirement.ID, "version": first.Version,
		"origin": first.Origin, "origin_session_id": first.OriginSessionID, "origin_task_id": first.OriginTaskID, "origin_drift_id": first.OriginDriftID,
		"statement_count": len(first.Statements),
	})})
	return requirement, first, nil
}

// requirementParentLookupLocked reads the parent check's nodes. The caller holds
// the write lock.
func (m *memory) requirementParentLookupLocked(workspace string) RequirementParentLookup {
	return func(id string) (RequirementParentNode, error) {
		requirement, ok := m.requirements[memoryScopedKey{workspace: workspace, id: id}]
		if !ok {
			return RequirementParentNode{}, ErrNotFound
		}
		return RequirementParentNode{ParentID: requirement.ParentID, Confirmed: requirement.CurrentVersion > 0, Archived: requirement.Archived}, nil
	}
}

// requirementMetadataLookupLocked reads the metadata check's nodes. The caller
// holds the write lock.
func (m *memory) requirementMetadataLookupLocked(workspace string) RequirementMetadataLookup {
	return func(id string) (RequirementMetadataNode, error) {
		key := memoryScopedKey{workspace: workspace, id: id}
		requirement, ok := m.requirements[key]
		if !ok {
			return RequirementMetadataNode{}, ErrNotFound
		}
		node := RequirementMetadataNode{ParentID: requirement.ParentID, Archived: requirement.Archived, CurrentVersion: requirement.CurrentVersion}
		if versions := m.requirementVersions[key]; node.CurrentVersion > 0 && node.CurrentVersion <= len(versions) {
			current := versions[node.CurrentVersion-1]
			node.Format, node.Statements = current.Format, current.Statements
		}
		return node, nil
	}
}

// requirementSlugHolderLocked returns the dismissed draft that must give up
// slug to the document at key, or nil when the slug is free. Every other
// holder is a conflict.
func (m *memory) requirementSlugHolderLocked(key memoryScopedKey, slug string) (*memoryScopedKey, error) {
	for existingKey, existing := range m.requirements {
		if existingKey.workspace != key.workspace || existingKey == key || existing.Slug != slug {
			continue
		}
		if !existing.DismissedDraft() {
			return nil, fmt.Errorf("%w: %s", ErrRequirementSlugConflict, slug)
		}
		return &existingKey, nil
	}
	return nil, nil
}

func (m *memory) releaseRequirementSlugLocked(holder *memoryScopedKey) {
	if holder == nil {
		return
	}
	taken := map[string]bool{}
	for key, existing := range m.requirements {
		if key.workspace == holder.workspace {
			taken[existing.Slug] = true
		}
	}
	draft := m.requirements[*holder]
	released := core.ReleasedDraftSlug(draft.Slug, draft.ID, 1)
	for ordinal := 2; taken[released]; ordinal++ {
		released = core.ReleasedDraftSlug(draft.Slug, draft.ID, ordinal)
	}
	draft.Slug = released
	m.requirements[*holder] = draft
}

func (m *memory) GetRequirement(ctx context.Context, id string) (core.Requirement, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	requirement, ok := m.requirements[memoryScopedKey{workspace: workspaceOrDefault(ctx, ""), id: id}]
	if !ok {
		return core.Requirement{}, fmt.Errorf("%w: requirement %s", ErrNotFound, id)
	}
	requirement.SupersededBy = append([]string(nil), requirement.SupersededBy...)
	return requirement, nil
}

func (m *memory) ListRequirements(ctx context.Context, includeArchived bool) ([]core.Requirement, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace := workspaceOrDefault(ctx, "")
	out := []core.Requirement{}
	for key, requirement := range m.requirements {
		if key.workspace == workspace && (includeArchived || !requirement.Archived) {
			requirement.SupersededBy = append([]string(nil), requirement.SupersededBy...)
			out = append(out, requirement)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Title != out[j].Title {
			return out[i].Title < out[j].Title
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// memoryWindow orders the rows a document window read selected and returns the
// page's rows with the count of every selected row. The caller holds the read
// lock and passes rows it owns.
func memoryWindow[T any](page PageQuery, rows []T, compare func(a, b T) int) ([]T, int) {
	slices.SortFunc(rows, compare)
	start, end := pageBounds(page, len(rows))
	return rows[start:end:end], len(rows)
}

func (m *memory) ListRequirementPage(ctx context.Context, includeArchived bool, page PageQuery) ([]core.Requirement, int, error) {
	if err := page.Validate(); err != nil {
		return nil, 0, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace := workspaceOrDefault(ctx, "")
	selected := []core.Requirement{}
	for key, requirement := range m.requirements {
		if key.workspace == workspace && (includeArchived || !requirement.Archived) {
			selected = append(selected, requirement)
		}
	}
	window, total := memoryWindow(page, selected, func(a, b core.Requirement) int {
		return cmp.Or(cmp.Compare(a.Title, b.Title), cmp.Compare(a.ID, b.ID))
	})
	for i := range window {
		window[i].SupersededBy = append([]string(nil), window[i].SupersededBy...)
	}
	return window, total, nil
}

func (m *memory) ArchiveRequirement(ctx context.Context, id, actor string, supersededBy []string) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	return m.setRequirementArchived(ctx, id, actor, true, supersededBy)
}

func (m *memory) RestoreRequirement(ctx context.Context, id, actor string) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	return m.setRequirementArchived(ctx, id, actor, false, nil)
}

func (m *memory) setRequirementArchived(ctx context.Context, id, actor string, archived bool, supersededBy []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	workspace := workspaceOrDefault(ctx, "")
	key := memoryScopedKey{workspace: workspace, id: id}
	document, ok := m.requirements[key]
	if !ok {
		return fmt.Errorf("%w: requirement %s", ErrNotFound, id)
	}
	if !archived && document.ArchiveReason == core.ArchiveReasonOnlyProposalDismissed {
		return &DocumentRestoreConflict{DocumentID: id}
	}
	if document.Archived == archived {
		if archived {
			// The monitor can record drift on an archived requirement, so a
			// repeat archive still closes what arrived since.
			m.applyArchiveEffectsLocked(ctx, core.DecisionSweepTierRequirement, id, time.Now().UTC())
		}
		return nil
	}
	accepted, restoredContent := []string{}, ""
	if archived {
		var err error
		accepted, err = m.validateSupersededByLocked(workspace, id, supersededBy)
		if err != nil {
			return err
		}
	} else {
		accepted = append([]string(nil), document.SupersededBy...)
		if document.CurrentVersion > 0 {
			versions := m.requirementVersions[key]
			if document.CurrentVersion > len(versions) || !versions[document.CurrentVersion-1].Confirmed {
				return fmt.Errorf("requirement %s current version %d is not confirmed", id, document.CurrentVersion)
			}
			restoredContent = versions[document.CurrentVersion-1].Content
		}
	}
	now := time.Now().UTC()
	document.Archived, document.UpdatedAt = archived, now
	document.ArchiveReason, document.ArchiveNote = "", ""
	if archived {
		document.ArchivedBy, document.ArchivedAt = actor, now
		document.SupersededBy = append([]string(nil), accepted...)
	} else {
		document.ArchivedBy, document.ArchivedAt = "", time.Time{}
		document.SupersededBy = nil
	}
	m.requirements[key] = document
	kind := "requirement.restored"
	if archived {
		kind = "requirement.archived"
	}
	payload := map[string]any{
		"workspace_id": workspace, "requirement_id": id, "version": document.CurrentVersion,
		"actor": actor, "at": now, "superseded_by": accepted,
	}
	m.appendEventLocked(ctx, core.Event{Kind: kind, Payload: core.JSONPayload(payload)})
	if archived {
		m.applyArchiveEffectsLocked(ctx, core.DecisionSweepTierRequirement, id, now)
	} else if document.CurrentVersion > 0 {
		m.recomputeDecisionSweepsForDocumentLocked(ctx, core.DecisionSweepTierRequirement, id, restoredContent)
	}
	return nil
}

// validateSupersededByLocked keeps replacement authority live and
// workspace-local (req-document-archive REQ-1/AC-1.7).
func (m *memory) validateSupersededByLocked(workspace, targetID string, ids []string) ([]string, error) {
	accepted := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, candidate := range ids {
		candidate = strings.TrimSpace(candidate)
		if candidate == targetID {
			return nil, &SupersededByInvalidError{DocumentID: candidate, Reason: "is the document being archived"}
		}
		if candidate == "" {
			return nil, &SupersededByInvalidError{DocumentID: "(empty)", Reason: "is unknown in this workspace"}
		}
		if seen[candidate] {
			continue
		}
		seen[candidate] = true
		requirement, requirementOK := m.requirements[memoryScopedKey{workspace: workspace, id: candidate}]
		design, designOK := m.systemDesigns[memoryScopedKey{workspace: workspace, id: candidate}]
		if (!requirementOK || requirement.Archived || requirement.CurrentVersion <= 0) && (!designOK || design.Archived || design.CurrentVersion <= 0) {
			reason := "is unknown in this workspace"
			if (requirementOK && requirement.Archived) || (designOK && design.Archived) {
				reason = "is archived"
			} else if requirementOK || designOK {
				reason = "has no confirmed version"
			}
			return nil, &SupersededByInvalidError{DocumentID: candidate, Reason: reason}
		}
		accepted = append(accepted, candidate)
	}
	return accepted, nil
}

func (m *memory) ProposeRequirementVersion(ctx context.Context, version core.RequirementVersion) (core.RequirementVersion, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.RequirementVersion{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	workspace := workspaceOrDefault(ctx, version.Workspace)
	key := memoryScopedKey{workspace: workspace, id: version.RequirementID}
	requirement, ok := m.requirements[key]
	if !ok {
		return core.RequirementVersion{}, Missingf("requirement %s not found", version.RequirementID)
	}
	if requirement.Archived && !requirement.DismissedDraft() {
		return core.RequirementVersion{}, &RequirementArchivedError{RequirementID: version.RequirementID}
	}
	if err := core.ValidateRequirementOrigin(version); err != nil {
		return core.RequirementVersion{}, Refuse(err)
	}
	if err := NormalizeRequirementVersionDocument(&version); err != nil {
		return core.RequirementVersion{}, Refuse(err)
	}
	ResolveRequirementParent(&version, requirement.ParentID)
	if err := ValidateRequirementParent(version.RequirementID, version.ParentID, requirement.ParentID, false, m.requirementParentLookupLocked(workspace)); err != nil {
		return core.RequirementVersion{}, err
	}
	existing := m.requirementVersions[key]
	metadataState := RequirementMetadataStateOf(existing)
	if err := ResolveRequirementMetadata(&version, metadataState); err != nil {
		return core.RequirementVersion{}, err
	}
	if err := ValidateRequirementMetadata(&version, metadataState, false, m.requirementMetadataLookupLocked(workspace)); err != nil {
		return core.RequirementVersion{}, err
	}
	if version.Origin == core.RequirementOriginImplementation {
		for _, previous := range existing {
			if previous.Origin == version.Origin && previous.OriginTaskID == version.OriginTaskID &&
				!previous.Confirmed && !previous.Retired && previous.Content == version.Content && previous.ParentID == version.ParentID && previous.RequirementMetadata.Equal(version.RequirementMetadata) {
				previous = previous.Clone()
				previous.Deduplicated = true
				return previous, nil
			}
		}
	}
	// Every REQ-n the document has ever issued, so reinstating a statement that
	// an unconfirmed proposal dropped is not mistaken for identifier reuse. The
	// numbers of dismissed versions stay free until a first confirmation.
	var issued, dismissed []string
	for _, previous := range existing {
		for _, statement := range previous.Statements {
			if previous.Retired {
				dismissed = append(dismissed, core.RequirementStatementIDs(statement)...)
			} else {
				issued = append(issued, core.RequirementStatementIDs(statement)...)
			}
		}
	}
	if err := core.ValidateRequirementProposal(requirement.CurrentVersion, requirement.StatementHighWaterMark, issued, dismissed, version.Statements); err != nil {
		return core.RequirementVersion{}, Refuse(err)
	}
	if requirement.DismissedDraft() {
		requirement.Title, requirement.Slug = core.ReopenedDraftIdentity(requirement.ID, requirement.Title, requirement.Slug, version.Content)
		slugHolder, err := m.requirementSlugHolderLocked(key, requirement.Slug)
		if err != nil {
			return core.RequirementVersion{}, err
		}
		m.releaseRequirementSlugLocked(slugHolder)
		requirement.Archived, requirement.ArchivedBy, requirement.ArchivedAt = false, "", time.Time{}
		requirement.ArchiveReason, requirement.ArchiveNote, requirement.SupersededBy = "", "", nil
	}
	now := time.Now().UTC()
	version.Workspace = workspace
	version.Version = len(existing) + 1
	// A proposal is never born confirmed, whatever the caller supplied.
	version.Confirmed = false
	version.ConfirmedBy = ""
	version.ConfirmedAt = time.Time{}
	version.Retired = false
	version.RetiredBy = ""
	version.RetiredAt = time.Time{}
	version.DismissalNote = ""
	version.RetiredByVersion = 0
	if version.CreatedAt.IsZero() {
		version.CreatedAt = now
	}
	m.requirementVersions[key] = append(existing, version.Clone())
	if mark := core.RequirementStatementHighWaterMark(version.Statements); mark > requirement.StatementHighWaterMark {
		requirement.StatementHighWaterMark = mark
	}
	requirement.UpdatedAt = now
	m.requirements[key] = requirement
	m.appendEventLocked(ctx, core.Event{Kind: "requirement.version_proposed", Payload: core.JSONPayload(map[string]any{
		"workspace_id": workspace, "requirement_id": version.RequirementID, "version": version.Version,
		"origin": version.Origin, "origin_session_id": version.OriginSessionID, "origin_task_id": version.OriginTaskID, "origin_drift_id": version.OriginDriftID,
		"statement_count": len(version.Statements),
	})})
	return version, nil
}

func (m *memory) ConfirmRequirementVersion(ctx context.Context, requirementID string, version int, expectedCurrentVersion ...int) (core.Requirement, core.RequirementVersion, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Requirement{}, core.RequirementVersion{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	workspace := workspaceOrDefault(ctx, "")
	key := memoryScopedKey{workspace: workspace, id: requirementID}
	requirement, ok := m.requirements[key]
	if !ok {
		return core.Requirement{}, core.RequirementVersion{}, Missingf("requirement %s not found", requirementID)
	}
	if requirement.Archived {
		return core.Requirement{}, core.RequirementVersion{}, &RequirementArchivedError{RequirementID: requirementID}
	}
	versions := m.requirementVersions[key]
	if len(expectedCurrentVersion) > 1 {
		return core.Requirement{}, core.RequirementVersion{}, Refusef("at most one expected current requirement version may be supplied")
	}
	if len(expectedCurrentVersion) == 1 && expectedCurrentVersion[0] != requirement.CurrentVersion {
		expected := expectedCurrentVersion[0]
		return core.Requirement{}, core.RequirementVersion{}, &RequirementVersionConflict{
			RequirementID: requirementID, Requested: version, Current: requirement.CurrentVersion, Expected: &expected,
		}
	}
	if version < 1 || version > len(versions) {
		return core.Requirement{}, core.RequirementVersion{}, Missingf("requirement %s has no version %d", requirementID, version)
	}
	index := version - 1
	confirmed := versions[index].Clone()
	if confirmed.Confirmed && version == requirement.CurrentVersion {
		return requirement, confirmed, nil
	}
	if confirmed.Retired {
		return core.Requirement{}, core.RequirementVersion{}, &RequirementVersionSuperseded{
			RequirementID: requirementID, Requested: version, Current: requirement.CurrentVersion,
			SupersededBy: confirmed.RetiredByVersion,
		}
	}
	// Confirmation is where a real statement block becomes mandatory, so a
	// migration seed cannot become current intent unedited.
	if err := core.ConfirmableRequirementVersion(confirmed); err != nil {
		return core.Requirement{}, core.RequirementVersion{}, Refuse(err)
	}
	// Confirmation moves forward only. Re-confirming a superseded version would
	// silently revert intent the operator already advanced past.
	if version < requirement.CurrentVersion {
		return core.Requirement{}, core.RequirementVersion{}, &RequirementVersionSuperseded{
			RequirementID: requirementID, Requested: version, Current: requirement.CurrentVersion,
			SupersededBy: requirement.CurrentVersion,
		}
	}
	// Other confirmations can have changed the tree since the proposal.
	if err := ValidateRequirementParent(requirementID, confirmed.ParentID, requirement.ParentID, true, m.requirementParentLookupLocked(workspace)); err != nil {
		return core.Requirement{}, core.RequirementVersion{}, err
	}
	// Other confirmations can also have converted this requirement or changed a
	// requirement that this version names.
	if err := ValidateRequirementMetadata(&confirmed, RequirementMetadataStateOf(versions), true, m.requirementMetadataLookupLocked(workspace)); err != nil {
		return core.Requirement{}, core.RequirementVersion{}, err
	}
	actor := ActorFromContext(ctx)
	now := time.Now().UTC()
	for retiredIndex := range versions {
		retired := versions[retiredIndex]
		if retired.Version >= version || retired.Confirmed || retired.Retired {
			continue
		}
		retired.DismissalNote = DocumentDismissalNote(ctx)
		retired.Retired, retired.RetiredBy, retired.RetiredAt, retired.RetiredByVersion = true, actor.ID, now, version
		versions[retiredIndex] = retired
		m.appendEventLocked(ctx, core.Event{Kind: "requirement.version_retired", Payload: core.JSONPayload(DocumentDismissalEventPayload(ctx, map[string]any{
			"workspace_id": workspace, "requirement_id": requirementID, "version": retired.Version,
			"retired_by": actor.ID, "confirmed_version": version,
		}))})
	}
	confirmed.Confirmed = true
	confirmed.ConfirmedBy = actor.ID
	confirmed.ConfirmedAt = now
	versions[index] = confirmed.Clone()
	m.requirementVersions[key] = versions
	previousConfirmedVersion := requirement.CurrentVersion
	previousTitle := requirement.Title
	title, renamed := core.ConfirmedDocumentTitle(previousTitle, confirmed.Content)
	requirement.CurrentVersion = version
	requirement.ParentID = confirmed.ParentID
	requirement.Title = title
	requirement.UpdatedAt = now
	m.requirements[key] = requirement
	payload := map[string]any{
		"workspace_id": workspace, "requirement_id": requirementID, "version": version,
		"origin": confirmed.Origin, "confirmed_by": actor.ID, "supersedes_version": previousConfirmedVersion,
		"cited_decision_ids": m.citedDecisionIDsLocked(workspace, confirmed.Content),
	}
	if confirmed.DerivedFrom != nil {
		payload["derived_document_id"], payload["derived_document_version"], payload["derived_section_anchor"], payload["derived_target_id"] = confirmed.DerivedFrom.DocumentID, confirmed.DerivedFrom.Version, confirmed.DerivedFrom.SectionAnchor, confirmed.DerivedFrom.TargetID
	}
	m.appendEventLocked(ctx, core.Event{Kind: "requirement.version_confirmed", Payload: core.JSONPayload(payload)})
	if renamed {
		m.appendEventLocked(ctx, core.Event{Kind: RequirementTitleChangedEvent, Payload: core.JSONPayload(RequirementTitleChangedPayload(workspace, requirementID, previousTitle, title, version, actor.ID))})
	}
	m.recomputeDecisionSweepsForDocumentLocked(ctx, core.DecisionSweepTierRequirement, requirementID, confirmed.Content)
	m.activatePendingRequirementContextLocked(ctx, workspace, requirementID, version)
	m.reconcileConfirmedRequirementDriftLocked(ctx, workspace, requirementID, confirmed, now)
	return requirement, confirmed, nil
}

func (m *memory) DismissRequirementVersion(ctx context.Context, requirementID string, version int) (core.Requirement, core.RequirementVersion, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Requirement{}, core.RequirementVersion{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.dismissRequirementVersionLocked(ctx, requirementID, version)
}

func (m *memory) dismissRequirementVersionLocked(ctx context.Context, requirementID string, version int) (core.Requirement, core.RequirementVersion, error) {
	workspace := workspaceOrDefault(ctx, "")
	key := memoryScopedKey{workspace: workspace, id: requirementID}
	requirement, ok := m.requirements[key]
	if !ok {
		return core.Requirement{}, core.RequirementVersion{}, fmt.Errorf("%w: requirement %s", ErrNotFound, requirementID)
	}
	if requirement.Archived && requirement.ArchiveReason != core.ArchiveReasonOnlyProposalDismissed {
		return core.Requirement{}, core.RequirementVersion{}, &RequirementArchivedError{RequirementID: requirementID}
	}
	versions := m.requirementVersions[key]
	if version < 1 || version > len(versions) {
		return core.Requirement{}, core.RequirementVersion{}, fmt.Errorf("%w: requirement %s has no version %d", ErrNotFound, requirementID, version)
	}
	dismissed := versions[version-1].Clone()
	if dismissed.Confirmed {
		return core.Requirement{}, core.RequirementVersion{}, &RequirementVersionDismissalConflict{RequirementID: requirementID, Requested: version, Current: requirement.CurrentVersion, Reason: VersionDismissalConfirmed}
	}
	if dismissed.Retired {
		reason := VersionDismissalDismissed
		if dismissed.RetiredByVersion > 0 {
			reason = VersionDismissalSuperseded
		}
		return core.Requirement{}, core.RequirementVersion{}, &RequirementVersionDismissalConflict{RequirementID: requirementID, Requested: version, Current: requirement.CurrentVersion, Reason: reason, SupersededBy: dismissed.RetiredByVersion}
	}
	if version < requirement.CurrentVersion {
		return core.Requirement{}, core.RequirementVersion{}, &RequirementVersionDismissalConflict{RequirementID: requirementID, Requested: version, Current: requirement.CurrentVersion, Reason: VersionDismissalSuperseded, SupersededBy: requirement.CurrentVersion}
	}
	actor, now := ActorFromContext(ctx), time.Now().UTC()
	dismissed.DismissalNote = DocumentDismissalNote(ctx)
	dismissed.Retired, dismissed.RetiredBy, dismissed.RetiredAt, dismissed.RetiredByVersion = true, actor.ID, now, 0
	versions[version-1] = dismissed.Clone()
	m.requirementVersions[key] = versions
	requirement.UpdatedAt = now
	m.requirements[key] = requirement
	m.appendEventLocked(ctx, core.Event{Kind: "requirement.version_dismissed", Payload: core.JSONPayload(DocumentDismissalEventPayload(ctx, map[string]any{
		"workspace_id": workspace, "requirement_id": requirementID, "version": version, "dismissed_by": actor.ID,
	}))})
	if requirement.CurrentVersion == 0 && !requirement.Archived {
		pending := false
		for _, candidate := range versions {
			if !candidate.Confirmed && !candidate.Retired {
				pending = true
				break
			}
		}
		if !pending {
			requirement.Archived, requirement.ArchivedBy, requirement.ArchivedAt = true, actor.ID, now
			requirement.ArchiveReason, requirement.ArchiveNote = core.ArchiveReasonOnlyProposalDismissed, DocumentDismissalNote(ctx)
			requirement.SupersededBy = nil
			m.requirements[key] = requirement
			m.appendEventLocked(ctx, core.Event{Kind: "requirement.archived", Payload: core.JSONPayload(DismissalArchiveEventPayload(ctx, workspace, "requirement_id", requirementID, actor.ID, now))})
			m.applyArchiveEffectsLocked(ctx, core.DecisionSweepTierRequirement, requirementID, now)
		}
	}
	return requirement, dismissed, nil
}

func (m *memory) GetRequirementVersion(ctx context.Context, requirementID string, version int) (core.RequirementVersion, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	versions := m.requirementVersions[memoryScopedKey{workspace: workspaceOrDefault(ctx, ""), id: requirementID}]
	if version < 1 || version > len(versions) {
		return core.RequirementVersion{}, fmt.Errorf("%w: requirement %s has no version %d", ErrNotFound, requirementID, version)
	}
	return versions[version-1].Clone(), nil
}

func (m *memory) ListRequirementVersions(ctx context.Context, requirementID string) ([]core.RequirementVersion, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	stored := m.requirementVersions[memoryScopedKey{workspace: workspaceOrDefault(ctx, ""), id: requirementID}]
	out := make([]core.RequirementVersion, len(stored))
	for i, version := range stored {
		out[i] = version.Clone()
	}
	return out, nil
}

func (m *memory) ListRequirementVersionPage(ctx context.Context, requirementID string, page PageQuery) ([]core.RequirementVersion, int, error) {
	if err := page.Validate(); err != nil {
		return nil, 0, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	stored := m.requirementVersions[memoryScopedKey{workspace: workspaceOrDefault(ctx, ""), id: requirementID}]
	window, total := memoryVersionWindow(page, stored)
	for i := range window {
		window[i] = window[i].Clone()
	}
	return window, total, nil
}

// memoryVersionWindow copies one page of a document's versions. Versions are
// stored in version order, so the page needs no sort.
func memoryVersionWindow[T any](page PageQuery, stored []T) ([]T, int) {
	start, end := pageBounds(page, len(stored))
	return append(make([]T, 0, end-start), stored[start:end]...), len(stored)
}

func (m *memory) AcknowledgeRequirementStaleness(ctx context.Context, acknowledgment core.RequirementStalenessAcknowledgment) (core.RequirementStalenessAcknowledgment, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.RequirementStalenessAcknowledgment{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	workspace := workspaceOrDefault(ctx, "")
	if _, ok := m.requirements[memoryScopedKey{workspace: workspace, id: acknowledgment.RequirementID}]; !ok {
		return core.RequirementStalenessAcknowledgment{}, fmt.Errorf("%w: requirement %s", ErrNotFound, acknowledgment.RequirementID)
	}
	actor := ActorFromContext(ctx)
	if actor.Role != core.ActorHuman {
		return core.RequirementStalenessAcknowledgment{}, Refusef("requirement staleness acknowledgments require a human operator")
	}
	if acknowledgment.SignalID == "" || acknowledgment.DeliveryTaskID == "" || acknowledgment.DeliveryEventID <= 0 || acknowledgment.AcknowledgedThrough.IsZero() {
		return core.RequirementStalenessAcknowledgment{}, Refusef("complete requirement staleness acknowledgment is required")
	}
	acknowledgment.AcknowledgedBy = actor.ID
	acknowledgment.AcknowledgedAt = time.Now().UTC()
	m.appendEventLocked(ctx, core.Event{Kind: "requirement.staleness_acknowledged", At: acknowledgment.AcknowledgedAt, Payload: core.JSONPayload(map[string]any{
		"workspace_id": workspace, "requirement_id": acknowledgment.RequirementID,
		"signal_id": acknowledgment.SignalID, "delivery_task_id": acknowledgment.DeliveryTaskID,
		"delivery_event_id": acknowledgment.DeliveryEventID, "acknowledged_through": acknowledgment.AcknowledgedThrough,
		"acknowledged_by": acknowledgment.AcknowledgedBy, "acknowledged_at": acknowledgment.AcknowledgedAt,
	})})
	return acknowledgment, nil
}

func (m *memory) ProposeRequirementServes(ctx context.Context, blueprintTaskID, requirementID string, source core.RequirementServesSource, confirm bool) (core.RequirementServesLink, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.RequirementServesLink{}, err
	}
	proposal, _, err := m.proposeTaskContext(ctx, core.TaskContextProposalInput{TaskID: blueprintTaskID, TargetKind: core.TaskContextProposalRequirement,
		TargetID: requirementID, Source: core.TaskContextProposalSource(source), Justification: "This confirmed requirement is relevant task context."}, true)
	if err != nil {
		return core.RequirementServesLink{}, err
	}
	if confirm {
		proposal, err = m.transitionTaskContextProposal(ctx, blueprintTaskID, core.TaskContextProposalRequirement, requirementID, core.TaskContextProposalConfirmed, true)
		if err != nil {
			return core.RequirementServesLink{}, err
		}
	}
	return requirementServesFromProposal(proposal), nil
}

func (m *memory) ConfirmRequirementServes(ctx context.Context, blueprintTaskID, requirementID string) (core.RequirementServesLink, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.RequirementServesLink{}, err
	}
	proposal, err := m.transitionTaskContextProposal(ctx, blueprintTaskID, core.TaskContextProposalRequirement, requirementID, core.TaskContextProposalConfirmed, true)
	return requirementServesFromProposal(proposal), err
}

func (m *memory) DismissRequirementServes(ctx context.Context, blueprintTaskID, requirementID string) (core.RequirementServesLink, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.RequirementServesLink{}, err
	}
	proposal, err := m.transitionTaskContextProposal(ctx, blueprintTaskID, core.TaskContextProposalRequirement, requirementID, core.TaskContextProposalDismissed, true)
	if err == nil {
		m.mu.Lock()
		m.lineage.remove(lineageLinkKey(core.LineageLink{Workspace: proposal.Workspace, SrcType: core.LineageRequirement, SrcID: proposal.TargetID, DstType: core.LineageBlueprint, DstID: proposal.TaskID, Kind: "serves"}))
		m.mu.Unlock()
	}
	return requirementServesFromProposal(proposal), err
}

func (m *memory) ListRequirementServes(ctx context.Context) ([]core.RequirementServesLink, error) {
	proposals, err := m.ListTaskContextProposals(ctx, "", "")
	if err != nil {
		return nil, err
	}
	links := []core.RequirementServesLink{}
	for _, proposal := range proposals {
		if proposal.TargetKind == core.TaskContextProposalRequirement {
			links = append(links, requirementServesFromProposal(proposal))
		}
	}
	sort.Slice(links, func(i, j int) bool {
		if links[i].BlueprintTaskID != links[j].BlueprintTaskID {
			return links[i].BlueprintTaskID < links[j].BlueprintTaskID
		}
		return links[i].RequirementID < links[j].RequirementID
	})
	return links, nil
}

// The three joined reads of a blueprint page. Each selects by the page's IDs
// under one read lock and copies only what it selects.
func (m *memory) ListBlueprintLinks(ctx context.Context, taskIDs []string) ([]core.RequirementServesLink, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace, tasks := workspaceOrDefault(ctx, ""), HistoryLinksIDs(taskIDs)
	links := []core.RequirementServesLink{}
	for _, proposal := range m.taskContextProposals {
		if _, named := slices.BinarySearch(tasks, proposal.TaskID); named && proposal.Workspace == workspace && proposal.TargetKind == core.TaskContextProposalRequirement {
			links = append(links, requirementServesFromProposal(proposal))
		}
	}
	slices.SortFunc(links, func(a, b core.RequirementServesLink) int {
		return cmp.Or(cmp.Compare(a.BlueprintTaskID, b.BlueprintTaskID), cmp.Compare(a.RequirementID, b.RequirementID))
	})
	return links, nil
}

func (m *memory) ListBlueprintRequirements(ctx context.Context, requirementIDs []string) ([]core.Requirement, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace := workspaceOrDefault(ctx, "")
	out := []core.Requirement{}
	for _, id := range HistoryLinksIDs(requirementIDs) {
		if requirement, ok := m.requirements[memoryScopedKey{workspace: workspace, id: id}]; ok && !requirement.Archived {
			requirement.SupersededBy = append([]string(nil), requirement.SupersededBy...)
			out = append(out, requirement)
		}
	}
	return out, nil
}

func (m *memory) ListBlueprintSessions(ctx context.Context, taskIDs []string) ([]core.PlanningSession, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace, tasks := workspaceOrDefault(ctx, ""), HistoryLinksIDs(taskIDs)
	out := []core.PlanningSession{}
	for key, session := range m.planningSessions {
		if _, named := slices.BinarySearch(tasks, session.ProducedTaskID); named && key.workspace == workspace {
			out = append(out, clonePlanningSession(session))
		}
	}
	slices.SortFunc(out, func(a, b core.PlanningSession) int {
		return cmp.Or(b.UpdatedAt.Compare(a.UpdatedAt), cmp.Compare(a.ID, b.ID))
	})
	return out, nil
}

func requirementServesFromProposal(proposal core.TaskContextProposal) core.RequirementServesLink {
	return core.RequirementServesLink{BlueprintTaskID: proposal.TaskID, RequirementID: proposal.TargetID,
		State: core.RequirementServesState(proposal.State), Source: core.RequirementServesSource(proposal.Source),
		CreatedByEventID: proposal.CreatedByEventID, DecisionEventID: proposal.DecisionEventID, ProposedBy: proposal.ProposedBy,
		DecidedBy: proposal.DecidedBy, Workspace: proposal.Workspace, CreatedAt: proposal.CreatedAt, UpdatedAt: proposal.UpdatedAt}
}

func (m *memory) CreatePlanningSession(ctx context.Context, session core.PlanningSession) (core.PlanningSession, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.PlanningSession{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	workspace := workspaceOrDefault(ctx, session.Workspace)
	if session.ID == "" {
		return core.PlanningSession{}, Refusef("planning session id is required")
	}
	key := memoryScopedKey{workspace: workspace, id: session.ID}
	if _, exists := m.planningSessions[key]; exists {
		return core.PlanningSession{}, Refusef("planning session %s already exists", session.ID)
	}
	if session.RequirementContextID != "" {
		if _, ok := m.requirements[memoryScopedKey{workspace: workspace, id: session.RequirementContextID}]; !ok {
			return core.PlanningSession{}, Refusef("requirement %s not found", session.RequirementContextID)
		}
	}
	if session.SystemDesignContextID != "" {
		if _, ok := m.systemDesigns[memoryScopedKey{workspace: workspace, id: session.SystemDesignContextID}]; !ok {
			return core.PlanningSession{}, Refusef("system design %s not found", session.SystemDesignContextID)
		}
	}
	goal, err := core.NormalizePlanningSessionGoal(session.Goal)
	if err != nil {
		return core.PlanningSession{}, Refuse(err)
	}
	session.Goal = goal
	now := time.Now().UTC()
	session.Workspace = workspace
	session.Status = core.PlanningSessionActive
	session.ProducedRequirementID = ""
	session.ProducedTaskID = ""
	session.ProducedSystemDesignID = ""
	session.ProducedSystemDesignID = ""
	session.TranscriptArtifactID = ""
	session.FinalizedAt = time.Time{}
	if session.CreatedAt.IsZero() {
		session.CreatedAt = now
	}
	session.UpdatedAt = now
	session.PinnedRevisions = cloneStringMap(session.PinnedRevisions)
	m.planningSessions[key] = clonePlanningSession(session)
	m.appendEventLocked(ctx, core.Event{Kind: "planning_session.created", Payload: core.JSONPayload(map[string]any{
		"workspace_id": workspace, "session_id": session.ID, "title": session.Title,
		"requirement_context_id":   session.RequirementContextID,
		"system_design_context_id": session.SystemDesignContextID,
		"promotion":                session.Promotion,
		"goal":                     string(session.Goal),
	})})
	return clonePlanningSession(session), nil
}

func (m *memory) GetPlanningSession(ctx context.Context, id string) (core.PlanningSession, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	session, ok := m.planningSessions[memoryScopedKey{workspace: workspaceOrDefault(ctx, ""), id: id}]
	if !ok {
		return core.PlanningSession{}, Missingf("planning session %s not found", id)
	}
	return clonePlanningSession(session), nil
}

func (m *memory) ListPlanningSessions(ctx context.Context) ([]core.PlanningSession, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := m.planningSessionsLocked(workspaceOrDefault(ctx, ""))
	slices.SortFunc(out, comparePlanningSessions)
	for i := range out {
		out[i] = clonePlanningSession(out[i])
	}
	return out, nil
}

func (m *memory) ListPlanningSessionPage(ctx context.Context, page PageQuery) ([]core.PlanningSession, int, error) {
	if err := page.Validate(); err != nil {
		return nil, 0, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	window, total := memoryWindow(page, m.planningSessionsLocked(workspaceOrDefault(ctx, "")), comparePlanningSessions)
	for i := range window {
		window[i] = clonePlanningSession(window[i])
	}
	return window, total, nil
}

// planningSessionsLocked selects the workspace's sessions in no order. The
// caller clones each one it returns.
func (m *memory) planningSessionsLocked(workspace string) []core.PlanningSession {
	selected := []core.PlanningSession{}
	for key, session := range m.planningSessions {
		if key.workspace == workspace {
			selected = append(selected, session)
		}
	}
	return selected
}

// comparePlanningSessions orders the latest changed session first.
func comparePlanningSessions(a, b core.PlanningSession) int {
	return cmp.Or(b.UpdatedAt.Compare(a.UpdatedAt), cmp.Compare(a.ID, b.ID))
}

func (m *memory) PinPlanningSessionRepo(ctx context.Context, sessionID, repo, revision string) (core.PlanningSession, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.PlanningSession{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	workspace := workspaceOrDefault(ctx, "")
	key := memoryScopedKey{workspace: workspace, id: sessionID}
	session, ok := m.planningSessions[key]
	if !ok {
		return core.PlanningSession{}, fmt.Errorf("planning session %s not found", sessionID)
	}
	if session.Status != core.PlanningSessionActive {
		return core.PlanningSession{}, fmt.Errorf("planning session %s is %s and cannot pin repositories", sessionID, session.Status)
	}
	repo, revision = strings.TrimSpace(repo), strings.TrimSpace(revision)
	if repo == "" || revision == "" {
		return core.PlanningSession{}, fmt.Errorf("planning repository and revision are required")
	}
	session.PinnedRevisions = cloneStringMap(session.PinnedRevisions)
	if existing := session.PinnedRevisions[repo]; existing != "" {
		if existing != revision {
			return clonePlanningSession(session), fmt.Errorf(
				"planning repository %s is already pinned at %s; cannot repin at %s", repo, existing, revision)
		}
		return clonePlanningSession(session), nil
	}
	session.PinnedRevisions[repo] = revision
	session.UpdatedAt = time.Now().UTC()
	m.planningSessions[key] = clonePlanningSession(session)
	m.appendEventLocked(ctx, core.Event{Kind: "planning_session.repo_pinned", Payload: core.JSONPayload(map[string]any{
		"workspace_id": workspace, "session_id": sessionID, "repo": repo, "revision": revision,
	})})
	return clonePlanningSession(session), nil
}

func (m *memory) RecordPlanningExplorationTokens(ctx context.Context, sessionID string, tokens int) (core.PlanningSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	workspace := workspaceOrDefault(ctx, "")
	key := memoryScopedKey{workspace: workspace, id: sessionID}
	session, ok := m.planningSessions[key]
	if !ok {
		return core.PlanningSession{}, fmt.Errorf("planning session %s not found", sessionID)
	}
	if tokens < 0 {
		return core.PlanningSession{}, fmt.Errorf("planning exploration tokens must not be negative")
	}
	session.ExplorationTokensUsed += tokens
	session.UpdatedAt = time.Now().UTC()
	m.planningSessions[key] = clonePlanningSession(session)
	return clonePlanningSession(session), nil
}

func cloneStringMap(values map[string]string) map[string]string {
	if values == nil {
		return map[string]string{}
	}
	out := make(map[string]string, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func clonePlanningSession(session core.PlanningSession) core.PlanningSession {
	session.PinnedRevisions = cloneStringMap(session.PinnedRevisions)
	if session.Promotion != nil {
		promotion := *session.Promotion
		session.Promotion = &promotion
	}
	return session
}

func (m *memory) AppendPlanningMessage(ctx context.Context, message core.PlanningMessage) (core.PlanningMessage, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.PlanningMessage{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	workspace := workspaceOrDefault(ctx, message.Workspace)
	key := memoryScopedKey{workspace: workspace, id: message.SessionID}
	session, ok := m.planningSessions[key]
	if !ok {
		return core.PlanningMessage{}, fmt.Errorf("planning session %s not found", message.SessionID)
	}
	if session.Status != core.PlanningSessionActive {
		return core.PlanningMessage{}, fmt.Errorf("planning session %s is %s and accepts no further messages", message.SessionID, session.Status)
	}
	if !message.Role.Valid() {
		return core.PlanningMessage{}, fmt.Errorf("invalid planning message role %q", message.Role)
	}
	now := time.Now().UTC()
	existing := m.planningMessages[key]
	message.Workspace = workspace
	message.Seq = len(existing) + 1
	if message.CreatedAt.IsZero() {
		message.CreatedAt = now
	}
	m.planningMessages[key] = append(existing, message)
	session.UpdatedAt = now
	m.planningSessions[key] = session
	m.appendEventLocked(ctx, core.Event{Kind: "planning_session.message_appended", Payload: core.JSONPayload(map[string]any{
		"workspace_id": workspace, "session_id": message.SessionID,
		"seq": message.Seq, "role": message.Role,
	})})
	return message, nil
}

func (m *memory) ListPlanningMessages(ctx context.Context, sessionID string) ([]core.PlanningMessage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	stored := m.planningMessages[memoryScopedKey{workspace: workspaceOrDefault(ctx, ""), id: sessionID}]
	out := make([]core.PlanningMessage, len(stored))
	copy(out, stored)
	return out, nil
}

// ListPlanningMessagePage copies one page of the session's messages, which are
// stored in seq order.
func (m *memory) ListPlanningMessagePage(ctx context.Context, sessionID string, page PageQuery) ([]core.PlanningMessage, int, error) {
	if err := page.Validate(); err != nil {
		return nil, 0, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	window, total := memoryVersionWindow(page, m.planningMessages[memoryScopedKey{workspace: workspaceOrDefault(ctx, ""), id: sessionID}])
	return window, total, nil
}

func (m *memory) FinalizePlanningSession(ctx context.Context, request PlanningFinalizeRequest) (core.PlanningSession, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.PlanningSession{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	workspace := workspaceOrDefault(ctx, "")
	key := memoryScopedKey{workspace: workspace, id: request.SessionID}
	session, ok := m.planningSessions[key]
	if !ok {
		return core.PlanningSession{}, fmt.Errorf("planning session %s not found", request.SessionID)
	}
	if err := request.Validate(); err != nil {
		return core.PlanningSession{}, err
	}
	if session.Status == core.PlanningSessionFinalized {
		// Idempotent for an identical finalize; any difference in the recorded
		// lineage — produced artifact or archived transcript — is a
		// contradiction, not a retry, so it must not overwrite what was stored.
		if session.ProducedRequirementID == request.RequirementID &&
			session.ProducedTaskID == request.TaskID &&
			session.ProducedSystemDesignID == request.SystemDesignID &&
			session.ProducedBundleID == request.BundleID &&
			session.TranscriptArtifactID == request.TranscriptArtifactID {
			return clonePlanningSession(session), nil
		}
		return core.PlanningSession{}, fmt.Errorf(
			"planning session %s is already finalized with different lineage", request.SessionID)
	}
	if session.Status != core.PlanningSessionActive {
		// Abandonment is terminal. In particular, an in-flight planning run
		// must not resurrect a session after the abandon request wins this
		// lock.
		return core.PlanningSession{}, fmt.Errorf(
			"planning session %s is %s and cannot be finalized", request.SessionID, session.Status)
	}
	if request.RequirementID != "" {
		if _, exists := m.requirements[memoryScopedKey{workspace: workspace, id: request.RequirementID}]; !exists {
			return core.PlanningSession{}, fmt.Errorf("requirement %s not found", request.RequirementID)
		}
	}
	if request.TaskID != "" {
		// m.tasks is keyed by id alone, so the workspace has to be compared
		// explicitly. Postgres enforces the same thing structurally through the
		// composite (workspace_id, produced_task_id) foreign key.
		task, exists := m.tasks[request.TaskID]
		if !exists || task.Workspace != workspace {
			return core.PlanningSession{}, fmt.Errorf("task %s not found", request.TaskID)
		}
	}
	if request.SystemDesignID != "" {
		if _, exists := m.systemDesigns[memoryScopedKey{workspace: workspace, id: request.SystemDesignID}]; !exists {
			return core.PlanningSession{}, fmt.Errorf("system design %s not found", request.SystemDesignID)
		}
	}
	if request.BundleID != "" {
		if _, exists := m.planningBundles[memoryScopedKey{workspace: workspace, id: request.BundleID}]; !exists {
			return core.PlanningSession{}, fmt.Errorf("planning bundle %s not found", request.BundleID)
		}
	}
	if request.TranscriptArtifactID != "" {
		if _, exists := m.artifacts[memoryArtifactKey{workspace: workspace, id: request.TranscriptArtifactID}]; !exists {
			return core.PlanningSession{}, fmt.Errorf("artifact %s not found", request.TranscriptArtifactID)
		}
	}
	if session.RequirementContextID != "" && request.TaskID != "" {
		if _, err := m.validateTaskContextLocked(workspace, TaskContextInput{RequirementIDs: []string{session.RequirementContextID}}); err != nil {
			return core.PlanningSession{}, err
		}
	}
	for artifactKey, stored := range m.artifacts {
		if artifactKey.workspace != workspace {
			continue
		}
		for index := range stored.links {
			link := &stored.links[index]
			if link.PlanningSessionID != session.ID || link.ID == request.TranscriptArtifactID {
				continue
			}
			link.PlanningSessionID = ""
			link.RequirementID = request.RequirementID
			link.TaskID = request.TaskID
			stored.meta = *link
		}
		m.artifacts[artifactKey] = stored
	}
	now := time.Now().UTC()
	session.Status = core.PlanningSessionFinalized
	session.ProducedRequirementID = request.RequirementID
	session.ProducedTaskID = request.TaskID
	session.ProducedSystemDesignID = request.SystemDesignID
	session.ProducedBundleID = request.BundleID
	session.TranscriptArtifactID = request.TranscriptArtifactID
	if title := strings.TrimSpace(request.Title); title != "" {
		session.Title = title
	}
	session.FinalizedAt = now
	session.UpdatedAt = now
	m.planningSessions[key] = session
	m.appendEventLocked(ctx, core.Event{Kind: "planning_session.finalized", Payload: core.JSONPayload(map[string]any{
		"workspace_id": workspace, "session_id": session.ID, "title": session.Title,
		"produced_requirement_id":   session.ProducedRequirementID,
		"produced_task_id":          session.ProducedTaskID,
		"produced_system_design_id": session.ProducedSystemDesignID,
		"produced_bundle_id":        session.ProducedBundleID,
		"transcript_artifact_id":    session.TranscriptArtifactID,
	})})
	if session.RequirementContextID != "" && session.ProducedTaskID != "" {
		if _, err := m.attachSourcedTaskContextLocked(ctx, workspace, session.ProducedTaskID, []SourcedTaskContextAttachment{{
			Kind: TaskContextKindRequirement, ID: session.RequirementContextID,
			Source: TaskContextSourcePlanning, Justification: PlanningContextJustification,
		}}); err != nil {
			return core.PlanningSession{}, err
		}
	}
	return clonePlanningSession(session), nil
}

func (m *memory) AbandonPlanningSession(ctx context.Context, sessionID string, reasons ...string) (core.PlanningSession, error) {
	// The abandonment event records the caller's actor, so a missing actor is
	// refused before the session changes (component-persistence, Actor context).
	if _, err := RequireActor(ctx); err != nil {
		return core.PlanningSession{}, err
	}
	var abandoned core.PlanningSession
	err := m.withPlanningSessionLock(ctx, sessionID, func(lockedCtx context.Context) error {
		m.mu.Lock()
		defer m.mu.Unlock()
		workspace := workspaceOrDefault(lockedCtx, "")
		key := memoryScopedKey{workspace: workspace, id: sessionID}
		session, ok := m.planningSessions[key]
		if !ok {
			return Missingf("planning session %s not found", sessionID)
		}
		if session.Status == core.PlanningSessionAbandoned {
			abandoned = clonePlanningSession(session)
			return nil
		}
		if session.Status == core.PlanningSessionFinalized {
			// Abandoning would strand what the session produced.
			return Refusef("planning session %s is already finalized", sessionID)
		}
		session.Status = core.PlanningSessionAbandoned
		session.UpdatedAt = time.Now().UTC()
		m.planningSessions[key] = session
		payload := map[string]any{"workspace_id": workspace, "session_id": session.ID}
		if reason := firstTrimmed(reasons); reason != "" {
			payload["reason"] = reason
		}
		m.appendEventLocked(lockedCtx, core.Event{Kind: "planning_session.abandoned", Payload: core.JSONPayload(payload)})
		abandoned = clonePlanningSession(session)
		return nil
	})
	if err != nil {
		return core.PlanningSession{}, err
	}
	return clonePlanningSession(abandoned), nil
}

func firstTrimmed(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return strings.TrimSpace(values[0])
}

func (m *memory) ListPlanningSessionEvents(ctx context.Context, sessionID string) ([]core.Event, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace := workspaceOrDefault(ctx, "")
	var out []core.Event
	for _, events := range m.events {
		for _, event := range events {
			var payload map[string]any
			if json.Unmarshal(event.Payload, &payload) == nil && payload["workspace_id"] == workspace && payload["session_id"] == sessionID {
				out = append(out, event)
			}
		}
	}
	return out, nil
}
