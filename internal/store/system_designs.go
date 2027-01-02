package store

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func (m *memory) CreateSystemDesign(ctx context.Context, document core.SystemDesign, first core.SystemDesignVersion) (core.SystemDesign, core.SystemDesignVersion, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.SystemDesign{}, core.SystemDesignVersion{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	workspace := workspaceOrDefault(ctx, document.Workspace)
	document.ID, document.Title, document.Category = strings.TrimSpace(document.ID), strings.TrimSpace(document.Title), strings.TrimSpace(document.Category)
	if document.ID == "" || document.Title == "" || document.Category == "" {
		return core.SystemDesign{}, core.SystemDesignVersion{}, fmt.Errorf("system design id, title, and category are required")
	}
	if err := core.ValidateSystemDesignID(document.ID); err != nil {
		return core.SystemDesign{}, core.SystemDesignVersion{}, err
	}
	document = document.WithoutArchive()
	document.Slug = core.CreatedDocumentSlug(document.ID, document.Title, document.Slug)
	key := memoryScopedKey{workspace: workspace, id: document.ID}
	draft, reopening := m.systemDesigns[key]
	if reopening && !draft.DismissedDraft() {
		return core.SystemDesign{}, core.SystemDesignVersion{}, fmt.Errorf("%w: %s", ErrSystemDesignIDConflict, document.ID)
	}
	slugHolder, err := m.systemDesignSlugHolderLocked(key, document.Slug)
	if err != nil {
		return core.SystemDesign{}, core.SystemDesignVersion{}, err
	}
	if err := core.NormalizeSystemDesignVersion(&first); err != nil {
		return core.SystemDesign{}, core.SystemDesignVersion{}, err
	}
	now := time.Now().UTC()
	document.Workspace, document.CurrentVersion, document.UpdatedAt = workspace, 0, now
	if document.CreatedAt.IsZero() {
		document.CreatedAt = now
	}
	if reopening {
		// The dismissed versions stay in history, so the document keeps its
		// creation time.
		document.CreatedAt = draft.CreatedAt
	}
	first.Workspace, first.DocumentID, first.Version = workspace, document.ID, len(m.systemDesignVersions[key])+1
	first.Confirmed, first.ConfirmedBy, first.ConfirmedAt = false, "", time.Time{}
	first.DismissalNote = ""
	first.Dismissed, first.DismissedBy, first.DismissedAt = false, "", time.Time{}
	if first.CreatedAt.IsZero() {
		first.CreatedAt = now
	}
	m.releaseSystemDesignSlugLocked(slugHolder)
	m.systemDesigns[key], m.systemDesignVersions[key] = document, append(m.systemDesignVersions[key], first)
	if !reopening {
		m.appendEventLocked(ctx, core.Event{Kind: "system_design.created", Payload: core.JSONPayload(map[string]any{
			"workspace_id": workspace, "document_id": document.ID, "title": document.Title, "category": document.Category,
		})})
	}
	m.appendSystemDesignProposalEventLocked(ctx, first)
	return document, first, nil
}

// systemDesignSlugHolderLocked returns the dismissed draft that must give up
// slug to the document at key, or nil when the slug is free. Every other
// holder is a conflict.
func (m *memory) systemDesignSlugHolderLocked(key memoryScopedKey, slug string) (*memoryScopedKey, error) {
	for existingKey, existing := range m.systemDesigns {
		if existingKey.workspace != key.workspace || existingKey == key || existing.Slug != slug {
			continue
		}
		if !existing.DismissedDraft() {
			return nil, fmt.Errorf("%w: %s", ErrSystemDesignSlugConflict, slug)
		}
		return &existingKey, nil
	}
	return nil, nil
}

func (m *memory) releaseSystemDesignSlugLocked(holder *memoryScopedKey) {
	if holder == nil {
		return
	}
	taken := map[string]bool{}
	for key, existing := range m.systemDesigns {
		if key.workspace == holder.workspace {
			taken[existing.Slug] = true
		}
	}
	draft := m.systemDesigns[*holder]
	released := core.ReleasedDraftSlug(draft.Slug, draft.ID, 1)
	for ordinal := 2; taken[released]; ordinal++ {
		released = core.ReleasedDraftSlug(draft.Slug, draft.ID, ordinal)
	}
	draft.Slug = released
	m.systemDesigns[*holder] = draft
}

func (m *memory) GetSystemDesign(ctx context.Context, id string) (core.SystemDesign, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	item, ok := m.systemDesigns[memoryScopedKey{workspace: workspaceOrDefault(ctx, ""), id: id}]
	if !ok {
		return core.SystemDesign{}, fmt.Errorf("%w: system design %s", ErrNotFound, id)
	}
	item.SupersededBy = append([]string(nil), item.SupersededBy...)
	return item, nil
}

func (m *memory) ListSystemDesigns(ctx context.Context, includeArchived bool) ([]core.SystemDesign, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace := workspaceOrDefault(ctx, "")
	out := []core.SystemDesign{}
	for key, item := range m.systemDesigns {
		if key.workspace == workspace && (includeArchived || !item.Archived) {
			item.SupersededBy = append([]string(nil), item.SupersededBy...)
			out = append(out, item)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Category != out[j].Category {
			return out[i].Category < out[j].Category
		}
		if out[i].Title != out[j].Title {
			return out[i].Title < out[j].Title
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (m *memory) ListSystemDesignPage(ctx context.Context, includeArchived bool, page PageQuery) ([]core.SystemDesign, int, error) {
	if err := page.Validate(); err != nil {
		return nil, 0, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace := workspaceOrDefault(ctx, "")
	selected := []core.SystemDesign{}
	for key, item := range m.systemDesigns {
		if key.workspace == workspace && (includeArchived || !item.Archived) {
			selected = append(selected, item)
		}
	}
	window, total := memoryWindow(page, selected, func(a, b core.SystemDesign) int {
		return cmp.Or(cmp.Compare(a.Category, b.Category), cmp.Compare(a.Title, b.Title), cmp.Compare(a.ID, b.ID))
	})
	for i := range window {
		window[i].SupersededBy = append([]string(nil), window[i].SupersededBy...)
	}
	return window, total, nil
}

func (m *memory) ArchiveSystemDesign(ctx context.Context, id, actor string, supersededBy []string) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	return m.setSystemDesignArchived(ctx, id, actor, true, supersededBy)
}

func (m *memory) RestoreSystemDesign(ctx context.Context, id, actor string) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	return m.setSystemDesignArchived(ctx, id, actor, false, nil)
}

func (m *memory) setSystemDesignArchived(ctx context.Context, id, actor string, archived bool, supersededBy []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	workspace := workspaceOrDefault(ctx, "")
	key := memoryScopedKey{workspace: workspace, id: id}
	document, ok := m.systemDesigns[key]
	if !ok {
		return fmt.Errorf("%w: system design %s", ErrNotFound, id)
	}
	if !archived && document.ArchiveReason == core.ArchiveReasonOnlyProposalDismissed {
		return &DocumentRestoreConflict{DocumentID: id}
	}
	if document.Archived == archived {
		if archived {
			m.applyArchiveEffectsLocked(ctx, core.DecisionSweepTierSystemDesign, id, time.Now().UTC())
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
			versions := m.systemDesignVersions[key]
			if document.CurrentVersion > len(versions) || !versions[document.CurrentVersion-1].Confirmed {
				return fmt.Errorf("system design %s current version %d is not confirmed", id, document.CurrentVersion)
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
	m.systemDesigns[key] = document
	kind := "system_design.restored"
	if archived {
		kind = "system_design.archived"
	}
	payload := map[string]any{
		"workspace_id": workspace, "document_id": id, "version": document.CurrentVersion,
		"actor": actor, "at": now, "superseded_by": accepted,
	}
	m.appendEventLocked(ctx, core.Event{Kind: kind, Payload: core.JSONPayload(payload)})
	if archived {
		m.applyArchiveEffectsLocked(ctx, core.DecisionSweepTierSystemDesign, id, now)
	} else if document.CurrentVersion > 0 {
		m.recomputeDecisionSweepsForDocumentLocked(ctx, core.DecisionSweepTierSystemDesign, id, restoredContent)
	}
	return nil

}

func (m *memory) ProposeSystemDesignVersion(ctx context.Context, version core.SystemDesignVersion) (core.SystemDesignVersion, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.SystemDesignVersion{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	workspace := workspaceOrDefault(ctx, version.Workspace)
	key := memoryScopedKey{workspace: workspace, id: version.DocumentID}
	document, ok := m.systemDesigns[key]
	if !ok {
		return core.SystemDesignVersion{}, fmt.Errorf("%w: system design %s", ErrNotFound, version.DocumentID)
	}
	if document.Archived && !document.DismissedDraft() {
		return core.SystemDesignVersion{}, &SystemDesignArchivedError{DocumentID: version.DocumentID}
	}
	if err := core.NormalizeSystemDesignVersion(&version); err != nil {
		return core.SystemDesignVersion{}, err
	}
	versions := m.systemDesignVersions[key]
	if version.Origin == core.SystemDesignOriginImplementation {
		for _, existing := range versions {
			if existing.Origin == version.Origin && existing.OriginTaskID == version.OriginTaskID &&
				!existing.Confirmed && !existing.Dismissed && core.NormalizeSystemDesignContent(existing.Content) == version.Content {
				existing.Deduplicated = true
				return existing, nil
			}
		}
	}
	if document.DismissedDraft() {
		document.Title, document.Slug = core.ReopenedDraftIdentity(document.ID, document.Title, document.Slug, version.Content)
		slugHolder, err := m.systemDesignSlugHolderLocked(key, document.Slug)
		if err != nil {
			return core.SystemDesignVersion{}, err
		}
		m.releaseSystemDesignSlugLocked(slugHolder)
		document.Archived, document.ArchivedBy, document.ArchivedAt = false, "", time.Time{}
		document.ArchiveReason, document.ArchiveNote, document.SupersededBy = "", "", nil
	}
	version.Workspace, version.Version, version.Confirmed = workspace, len(versions)+1, false
	version.ConfirmedBy, version.ConfirmedAt = "", time.Time{}
	version.DismissalNote = ""
	version.Dismissed, version.DismissedBy, version.DismissedAt = false, "", time.Time{}
	if version.CreatedAt.IsZero() {
		version.CreatedAt = time.Now().UTC()
	}
	m.systemDesignVersions[key] = append(versions, version)
	document.UpdatedAt = version.CreatedAt
	m.systemDesigns[key] = document
	m.appendSystemDesignProposalEventLocked(ctx, version)
	return version, nil
}

func (m *memory) appendSystemDesignProposalEventLocked(ctx context.Context, version core.SystemDesignVersion) {
	m.appendEventLocked(ctx, core.Event{Kind: "system_design.version_proposed", Payload: core.JSONPayload(map[string]any{
		"workspace_id": version.Workspace, "document_id": version.DocumentID, "version": version.Version,
		"origin": version.Origin, "origin_session_id": version.OriginSessionID, "origin_task_id": version.OriginTaskID, "governs": version.Governs,
	})})
}

func (m *memory) ConfirmSystemDesignVersion(ctx context.Context, documentID string, version int, expectedCurrentVersion ...int) (core.SystemDesign, core.SystemDesignVersion, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.SystemDesign{}, core.SystemDesignVersion{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	workspace := workspaceOrDefault(ctx, "")
	key := memoryScopedKey{workspace: workspace, id: documentID}
	document, ok := m.systemDesigns[key]
	if !ok {
		return core.SystemDesign{}, core.SystemDesignVersion{}, fmt.Errorf("%w: system design %s", ErrNotFound, documentID)
	}
	if document.Archived {
		return core.SystemDesign{}, core.SystemDesignVersion{}, &SystemDesignArchivedError{DocumentID: documentID}
	}
	if len(expectedCurrentVersion) > 1 {
		return core.SystemDesign{}, core.SystemDesignVersion{}, fmt.Errorf("at most one expected current system design version may be supplied")
	}
	if len(expectedCurrentVersion) == 1 && expectedCurrentVersion[0] != document.CurrentVersion {
		expected := expectedCurrentVersion[0]
		return core.SystemDesign{}, core.SystemDesignVersion{}, &SystemDesignVersionConflict{DocumentID: documentID, Requested: version, Current: document.CurrentVersion, Expected: &expected}
	}
	versions := m.systemDesignVersions[key]
	if version < 1 || version > len(versions) {
		return core.SystemDesign{}, core.SystemDesignVersion{}, fmt.Errorf("%w: system design %s has no version %d", ErrNotFound, documentID, version)
	}
	confirmed := versions[version-1]
	if confirmed.Dismissed {
		return core.SystemDesign{}, core.SystemDesignVersion{}, &SystemDesignVersionConflict{DocumentID: documentID, Requested: version, Current: document.CurrentVersion}
	}
	if confirmed.Confirmed && document.CurrentVersion == version {
		return document, confirmed, nil
	}
	if version < document.CurrentVersion {
		return core.SystemDesign{}, core.SystemDesignVersion{}, &SystemDesignVersionConflict{DocumentID: documentID, Requested: version, Current: document.CurrentVersion}
	}
	if err := core.NormalizeSystemDesignVersion(&confirmed); err != nil {
		return core.SystemDesign{}, core.SystemDesignVersion{}, err
	}
	actor, now := ActorFromContext(ctx), time.Now().UTC()
	dismissed := make([]int, 0)
	for index := range versions {
		if versions[index].Version < version && !versions[index].Confirmed && !versions[index].Dismissed {
			versions[index].DismissalNote = DocumentDismissalNote(ctx)
			versions[index].Dismissed, versions[index].DismissedBy, versions[index].DismissedAt = true, actor.ID, now
			dismissed = append(dismissed, versions[index].Version)
		}
	}
	confirmed.Confirmed, confirmed.ConfirmedBy, confirmed.ConfirmedAt = true, actor.ID, now
	versions[version-1] = confirmed
	m.systemDesignVersions[key] = versions
	predecessor := document.CurrentVersion
	previousTitle := document.Title
	title, renamed := core.ConfirmedDocumentTitle(previousTitle, confirmed.Content)
	document.CurrentVersion, document.Title, document.UpdatedAt = version, title, now
	m.systemDesigns[key] = document
	for _, dismissedVersion := range dismissed {
		m.appendEventLocked(ctx, core.Event{Kind: "system_design.version_dismissed", Payload: core.JSONPayload(DocumentDismissalEventPayload(ctx, map[string]any{
			"workspace_id": workspace, "document_id": documentID, "version": dismissedVersion,
			"dismissed_by": actor.ID, "confirmed_version": version,
		}))})
	}
	m.appendEventLocked(ctx, core.Event{Kind: "system_design.version_confirmed", Payload: core.JSONPayload(map[string]any{
		"workspace_id": workspace, "document_id": documentID, "version": version, "supersedes_version": predecessor,
		"confirmed_by": actor.ID, "origin": confirmed.Origin, "origin_session_id": confirmed.OriginSessionID,
		"origin_task_id": confirmed.OriginTaskID, "governs": confirmed.Governs,
		"cited_decision_ids": m.citedDecisionIDsLocked(workspace, confirmed.Content),
	})})
	if renamed {
		m.appendEventLocked(ctx, core.Event{Kind: SystemDesignTitleChangedEvent, Payload: core.JSONPayload(SystemDesignTitleChangedPayload(workspace, documentID, previousTitle, title, version, actor.ID))})
	}
	m.recomputeDecisionSweepsForDocumentLocked(ctx, core.DecisionSweepTierSystemDesign, documentID, confirmed.Content)
	m.reconcileConfirmedSystemDesignDriftLocked(ctx, documentID, version, now)

	m.activatePendingDesignContextLocked(ctx, workspace, documentID, version)
	return document, confirmed, nil
}

func (m *memory) DismissSystemDesignVersion(ctx context.Context, documentID string, version int) (core.SystemDesign, core.SystemDesignVersion, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.SystemDesign{}, core.SystemDesignVersion{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.dismissSystemDesignVersionLocked(ctx, documentID, version)
}

func (m *memory) dismissSystemDesignVersionLocked(ctx context.Context, documentID string, version int) (core.SystemDesign, core.SystemDesignVersion, error) {
	workspace := workspaceOrDefault(ctx, "")
	key := memoryScopedKey{workspace: workspace, id: documentID}
	document, ok := m.systemDesigns[key]
	if !ok {
		return core.SystemDesign{}, core.SystemDesignVersion{}, fmt.Errorf("%w: system design %s", ErrNotFound, documentID)
	}
	versions := m.systemDesignVersions[key]
	if version < 1 || version > len(versions) {
		return core.SystemDesign{}, core.SystemDesignVersion{}, fmt.Errorf("%w: system design %s has no version %d", ErrNotFound, documentID, version)
	}
	dismissed := versions[version-1]
	if dismissed.Confirmed {
		return core.SystemDesign{}, core.SystemDesignVersion{}, &SystemDesignVersionDismissalConflict{DocumentID: documentID, Requested: version, Current: document.CurrentVersion, Reason: VersionDismissalConfirmed}
	}
	if version < document.CurrentVersion {
		return core.SystemDesign{}, core.SystemDesignVersion{}, &SystemDesignVersionDismissalConflict{DocumentID: documentID, Requested: version, Current: document.CurrentVersion, Reason: VersionDismissalSuperseded, SupersededBy: document.CurrentVersion}
	}
	if dismissed.Dismissed {
		return core.SystemDesign{}, core.SystemDesignVersion{}, &SystemDesignVersionDismissalConflict{DocumentID: documentID, Requested: version, Current: document.CurrentVersion, Reason: VersionDismissalDismissed}
	}
	actor, now := ActorFromContext(ctx), time.Now().UTC()
	dismissed.DismissalNote = DocumentDismissalNote(ctx)
	dismissed.Dismissed, dismissed.DismissedBy, dismissed.DismissedAt = true, actor.ID, now
	versions[version-1] = dismissed
	m.systemDesignVersions[key] = versions
	document.UpdatedAt = now
	m.systemDesigns[key] = document
	m.appendEventLocked(ctx, core.Event{Kind: "system_design.version_dismissed", Payload: core.JSONPayload(DocumentDismissalEventPayload(ctx, map[string]any{
		"workspace_id": workspace, "document_id": documentID, "version": version, "dismissed_by": actor.ID,
	}))})
	if document.CurrentVersion == 0 && !document.Archived {
		pending := false
		for _, candidate := range versions {
			if !candidate.Confirmed && !candidate.Dismissed {
				pending = true
				break
			}
		}
		if !pending {
			document.Archived, document.ArchivedBy, document.ArchivedAt = true, actor.ID, now
			document.ArchiveReason, document.ArchiveNote = core.ArchiveReasonOnlyProposalDismissed, DocumentDismissalNote(ctx)
			document.SupersededBy = nil
			m.systemDesigns[key] = document
			m.appendEventLocked(ctx, core.Event{Kind: "system_design.archived", Payload: core.JSONPayload(DismissalArchiveEventPayload(ctx, workspace, "document_id", documentID, actor.ID, now))})
			m.applyArchiveEffectsLocked(ctx, core.DecisionSweepTierSystemDesign, documentID, now)
		}
	}
	return document, dismissed, nil
}

func (m *memory) GetSystemDesignVersion(ctx context.Context, documentID string, version int) (core.SystemDesignVersion, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	versions := m.systemDesignVersions[memoryScopedKey{workspace: workspaceOrDefault(ctx, ""), id: documentID}]
	if version < 1 || version > len(versions) {
		return core.SystemDesignVersion{}, fmt.Errorf("%w: system design %s has no version %d", ErrNotFound, documentID, version)
	}
	return versions[version-1], nil
}

func (m *memory) ListSystemDesignVersions(ctx context.Context, documentID string) ([]core.SystemDesignVersion, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	versions := m.systemDesignVersions[memoryScopedKey{workspace: workspaceOrDefault(ctx, ""), id: documentID}]
	return append([]core.SystemDesignVersion(nil), versions...), nil
}

func (m *memory) ListSystemDesignVersionPage(ctx context.Context, documentID string, page PageQuery) ([]core.SystemDesignVersion, int, error) {
	if err := page.Validate(); err != nil {
		return nil, 0, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	stored := m.systemDesignVersions[memoryScopedKey{workspace: workspaceOrDefault(ctx, ""), id: documentID}]
	window, total := memoryVersionWindow(page, stored)
	return window, total, nil
}

func (m *memory) ListGovernanceDesigns(ctx context.Context, repository string) ([]core.GovernanceDesignContext, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace := workspaceOrDefault(ctx, "")
	out := make([]core.GovernanceDesignContext, 0)
	for key, document := range m.systemDesigns {
		if key.workspace != workspace || document.CurrentVersion < 1 || document.Archived {
			continue
		}
		versions := m.systemDesignVersions[key]
		if document.CurrentVersion > len(versions) {
			continue
		}
		version := versions[document.CurrentVersion-1]
		if core.GovernsRepositoryPaths(version.Governs, repository) {
			out = append(out, core.GovernanceDesignContext{ID: document.ID, Title: document.Title, Category: document.Category, Version: version.Version, Content: version.Content, Governs: append([]core.GovernedScope(nil), version.Governs...)})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (m *memory) ListSystemDesignEvents(ctx context.Context, documentID string) ([]core.Event, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []core.Event{}
	workspace := workspaceOrDefault(ctx, "")
	for _, event := range m.events[""] {
		var payload map[string]any
		if strings.HasPrefix(event.Kind, "system_design.") && json.Unmarshal(event.Payload, &payload) == nil &&
			payload["workspace_id"] == workspace && payload["document_id"] == documentID {
			out = append(out, event)
		}
	}
	return out, nil
}

func (m *memory) RecordSystemDesignConsulted(ctx context.Context, documentID string, version int, sessionID, workOrderID string) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	workspace := workspaceOrDefault(ctx, "")
	key := memoryScopedKey{workspace: workspace, id: documentID}
	found := false
	for _, candidate := range m.systemDesignVersions[key] {
		if candidate.Version == version {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("%w: system design %s version %d", ErrNotFound, documentID, version)
	}
	if workOrderID != "" {
		if _, ok := m.workOrders[workOrderID]; !ok {
			return fmt.Errorf("%w: work order %s", ErrNotFound, workOrderID)
		}
	} else if _, ok := m.planningSessions[memoryScopedKey{workspace: workspace, id: sessionID}]; !ok {
		return fmt.Errorf("%w: planning session %s", ErrNotFound, sessionID)
	}
	if workOrderID != "" && m.systemDesignReadConsultedLocked(workspace, documentID, version, sessionID, workOrderID) {
		return nil
	}
	m.appendEventLocked(ctx, core.Event{Kind: "system_design.consulted", Payload: core.JSONPayload(map[string]any{
		"workspace_id": workspace, "document_id": documentID, "version": version,
		"session_id": sessionID, "work_order_id": workOrderID,
	})})
	return nil
}

// systemDesignReadConsultedLocked reports whether this exact read key already
// has a consultation event. Planning-session and delivery_no_revision records
// carry no work order, so they never match (req-design-delivery REQ-5).
func (m *memory) systemDesignReadConsultedLocked(workspace, documentID string, version int, sessionID, workOrderID string) bool {
	for _, event := range m.events[""] {
		if event.Kind != "system_design.consulted" {
			continue
		}
		var payload struct {
			WorkspaceID string `json:"workspace_id"`
			DocumentID  string `json:"document_id"`
			Version     int    `json:"version"`
			SessionID   string `json:"session_id"`
			WorkOrderID string `json:"work_order_id"`
		}
		if json.Unmarshal(event.Payload, &payload) == nil && payload.WorkspaceID == workspace && payload.DocumentID == documentID &&
			payload.Version == version && payload.SessionID == sessionID && payload.WorkOrderID == workOrderID {
			return true
		}
	}
	return false
}

func (m *memory) ProposeDecision(ctx context.Context, decision core.Decision) (core.Decision, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Decision{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	workspace := workspaceOrDefault(ctx, decision.Workspace)
	if decision.ID == "" {
		decision.ID = m.nextDecisionIDLocked(workspace)
	}
	decision, err := PrepareProposedDecision(decision)
	if err != nil {
		return core.Decision{}, err
	}
	if err := CheckDecisionRequirements(&memoryDecisionRows{m: m, ctx: ctx, workspace: workspace}, decision); err != nil {
		return core.Decision{}, err
	}
	key := memoryScopedKey{workspace: workspace, id: decision.ID}
	if _, exists := m.decisions[key]; exists {
		return core.Decision{}, fmt.Errorf("%w: %s", ErrDecisionIDConflict, decision.ID)
	}
	if decision.Supersedes != "" {
		predecessor, ok := m.decisions[memoryScopedKey{workspace: workspace, id: decision.Supersedes}]
		if !ok || predecessor.Status != core.DecisionConfirmed {
			return core.Decision{}, fmt.Errorf("%w: decision %s can supersede only a confirmed decision", ErrDecisionSupersessionConflict, decision.ID)
		}
	}
	decision.Workspace = workspace
	if decision.CreatedAt.IsZero() {
		decision.CreatedAt = time.Now().UTC()
	}
	m.decisions[key] = decision
	m.appendEventLocked(ctx, core.Event{Kind: "decision.proposed", Payload: core.JSONPayload(DecisionProposedPayload(workspace, decision))})
	return decision.WithDefaults(), nil
}

func (m *memory) DismissDecision(ctx context.Context, id string) (core.Decision, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Decision{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	workspace := workspaceOrDefault(ctx, "")
	key := memoryScopedKey{workspace: workspace, id: id}
	decision, ok := m.decisions[key]
	if !ok {
		return core.Decision{}, fmt.Errorf("%w: decision %s", ErrNotFound, id)
	}
	if decision.Status == core.DecisionDismissed {
		return m.decisionWithSupersessionSweepLocked(decision), nil
	}
	if decision.Status != core.DecisionProposed {
		return core.Decision{}, fmt.Errorf("%w: decision %s is %s and cannot be dismissed", ErrDecisionSupersessionConflict, id, decision.Status)
	}
	actor, now := ActorFromContext(ctx), time.Now().UTC()
	decision.Status, decision.DismissedBy, decision.DismissedAt = core.DecisionDismissed, actor.ID, now
	m.decisions[key] = decision
	m.appendEventLocked(ctx, core.Event{Kind: "decision.dismissed", Payload: core.JSONPayload(map[string]any{
		"workspace_id": workspace, "decision_id": id, "dismissed_by": actor.ID, "supersedes": decision.Supersedes,
	})})
	return m.decisionWithSupersessionSweepLocked(decision), nil
}

func (m *memory) ConfirmDecision(ctx context.Context, id string) (core.Decision, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Decision{}, err
	}
	m.mu.RLock()
	replaced := m.decisions[memoryScopedKey{workspace: workspaceOrDefault(ctx, ""), id: id}].Supersedes
	m.mu.RUnlock()
	if replaced == "" {
		return m.confirmDecision(ctx, id)
	}
	var decision core.Decision
	err := m.WithTaskSideEffectLock(ctx, DecisionReplaceLockKey(replaced), func(ctx context.Context) (err error) {
		decision, err = m.confirmDecision(ctx, id)
		return err
	})
	return decision, err
}

func (m *memory) confirmDecision(ctx context.Context, id string) (core.Decision, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Decision{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	workspace := workspaceOrDefault(ctx, "")
	key := memoryScopedKey{workspace: workspace, id: id}
	decision, ok := m.decisions[key]
	if !ok {
		return core.Decision{}, fmt.Errorf("%w: decision %s", ErrNotFound, id)
	}
	if decision.Status == core.DecisionConfirmed {
		return m.decisionWithSupersessionSweepLocked(decision), nil
	}
	if decision.Status != core.DecisionProposed {
		return core.Decision{}, fmt.Errorf("%w: decision %s is %s and cannot be confirmed", ErrDecisionSupersessionConflict, id, decision.Status)
	}
	if err := DecisionConfirmRefusal(decision); err != nil {
		return core.Decision{}, err
	}
	if decision.Supersedes != "" {
		priorKey := memoryScopedKey{workspace: workspace, id: decision.Supersedes}
		prior, exists := m.decisions[priorKey]
		if !exists || prior.Status != core.DecisionConfirmed || prior.SupersededBy != "" {
			return core.Decision{}, fmt.Errorf("%w: %s is no longer confirmed", ErrDecisionSupersessionConflict, decision.Supersedes)
		}
		actor, now := ActorFromContext(ctx), time.Now().UTC()
		prior.Status, prior.SupersededBy = core.DecisionSuperseded, decision.ID
		m.decisions[priorKey] = prior
		decision.Status, decision.ConfirmedBy, decision.ConfirmedAt = core.DecisionConfirmed, actor.ID, now
		m.decisions[key] = decision
	} else {
		actor, now := ActorFromContext(ctx), time.Now().UTC()
		decision.Status, decision.ConfirmedBy, decision.ConfirmedAt = core.DecisionConfirmed, actor.ID, now
		m.decisions[key] = decision
	}
	actor := ActorFromContext(ctx)
	m.appendEventLocked(ctx, core.Event{Kind: "decision.confirmed", Payload: core.JSONPayload(map[string]any{
		"workspace_id": workspace, "decision_id": id, "confirmed_by": actor.ID, "supersedes": decision.Supersedes,
	})})
	m.recomputeDecisionSupersessionSweepLocked(ctx, decision)
	return m.decisionWithSupersessionSweepLocked(decision), nil
}

func (m *memory) GetDecision(ctx context.Context, id string) (core.Decision, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	item, ok := m.decisions[memoryScopedKey{workspace: workspaceOrDefault(ctx, ""), id: id}]
	if !ok {
		return core.Decision{}, fmt.Errorf("%w: decision %s", ErrNotFound, id)
	}
	return m.decisionWithSupersessionSweepLocked(item), nil
}

func (m *memory) ListDecisions(ctx context.Context) ([]core.Decision, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace := workspaceOrDefault(ctx, "")
	out := []core.Decision{}
	for key, item := range m.decisions {
		if key.workspace == workspace {
			out = append(out, m.decisionWithSupersessionSweepLocked(item))
		}
	}
	sort.Slice(out, func(i, j int) bool { return decisionOrdinal(out[i].ID) < decisionOrdinal(out[j].ID) })
	return out, nil
}

func (m *memory) ListDecisionPage(ctx context.Context, page PageQuery, filter DecisionPageFilter) ([]core.Decision, int, error) {
	if err := page.Validate(); err != nil {
		return nil, 0, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace := workspaceOrDefault(ctx, "")
	selected := []core.Decision{}
	for key, item := range m.decisions {
		if key.workspace == workspace && (filter.OriginTaskID == "" || item.OriginTaskID == filter.OriginTaskID) {
			selected = append(selected, item)
		}
	}
	window, total := memoryWindow(page, selected, func(a, b core.Decision) int {
		return cmp.Or(cmp.Compare(decisionOrdinal(a.ID), decisionOrdinal(b.ID)), cmp.Compare(a.ID, b.ID))
	})
	for i := range window {
		window[i] = m.decisionWithSupersessionSweepLocked(window[i])
	}
	return window, total, nil
}

// ListDecisionCitations reads the workspace's decision IDs and every live
// requirement and System Design document's current confirmed version under one
// read lock (component-document-corpus, Decision citations).
func (m *memory) ListDecisionCitations(ctx context.Context) ([]core.DecisionCitation, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace := workspaceOrDefault(ctx, "")
	decisionIDs := []string{}
	for key := range m.decisions {
		if key.workspace == workspace {
			decisionIDs = append(decisionIDs, key.id)
		}
	}
	sources := []core.DecisionCitationSource{}
	for key, document := range m.requirements {
		if key.workspace == workspace && document.CurrentVersion > 0 && !document.Archived {
			content := m.requirementVersions[key][document.CurrentVersion-1].Content
			sources = append(sources, core.DecisionCitationSource{Tier: core.DecisionSweepTierRequirement, DocumentID: document.ID, Title: document.Title, Version: document.CurrentVersion, Content: content})
		}
	}
	for key, document := range m.systemDesigns {
		if key.workspace == workspace && document.CurrentVersion > 0 && !document.Archived {
			content := m.systemDesignVersions[key][document.CurrentVersion-1].Content
			sources = append(sources, core.DecisionCitationSource{Tier: core.DecisionSweepTierSystemDesign, DocumentID: document.ID, Title: document.Title, Version: document.CurrentVersion, Content: content})
		}
	}
	return core.DeriveDecisionCitations(decisionIDs, sources), nil
}

// ListDecisionCitationPage cuts one page from ListDecisionCitations, which
// already holds the served order.
func (m *memory) ListDecisionCitationPage(ctx context.Context, page PageQuery) ([]core.DecisionCitation, int, error) {
	if err := page.Validate(); err != nil {
		return nil, 0, err
	}
	citations, err := m.ListDecisionCitations(ctx)
	if err != nil {
		return nil, 0, err
	}
	start, end := pageBounds(page, len(citations))
	window := append(make([]core.DecisionCitation, 0, end-start), citations[start:end]...)
	return window, len(citations), nil
}

func decisionOrdinal(id string) int { n, _ := strconv.Atoi(strings.TrimPrefix(id, "DEC-")); return n }

func (m *memory) recomputeDecisionSupersessionSweepLocked(ctx context.Context, decision core.Decision) {
	if decision.Supersedes == "" {
		return
	}
	workspace := workspaceOrDefault(ctx, decision.Workspace)
	for key, document := range m.requirements {
		if key.workspace == workspace && document.CurrentVersion > 0 && !document.Archived {
			content := m.requirementVersions[key][document.CurrentVersion-1].Content
			m.recomputeDecisionSweepEntryLocked(ctx, decision, core.DecisionSweepTierRequirement, document.ID, content)
		}
	}
	for key, document := range m.systemDesigns {
		if key.workspace == workspace && document.CurrentVersion > 0 && !document.Archived {
			content := m.systemDesignVersions[key][document.CurrentVersion-1].Content
			m.recomputeDecisionSweepEntryLocked(ctx, decision, core.DecisionSweepTierSystemDesign, document.ID, content)
		}
	}
	for key, document := range m.referenceDocuments {
		if key.workspace == workspace && document.DeletedAt.IsZero() && document.CurrentVersion > 0 {
			content := m.referenceDocumentVersions[key][document.CurrentVersion-1].Content
			m.recomputeDecisionSweepEntryLocked(ctx, decision, core.DecisionSweepTierReferenceDocument, document.ID, content)
		}
	}
}

// citedDecisionIDsLocked returns the workspace decisions that confirmed
// content names as whole tokens, in numeric order, for the confirmation
// event's cited_decision_ids (component-document-corpus; DEC-90(2);
// req-260802-72fc68 AC-6.3).
func (m *memory) citedDecisionIDsLocked(workspace, content string) []string {
	tokens := core.DecisionTokens(content)
	cited := make([]string, 0, len(tokens))
	for _, id := range tokens {
		if _, ok := m.decisions[memoryScopedKey{workspace: workspace, id: id}]; ok {
			cited = append(cited, id)
		}
	}
	return cited
}

func (m *memory) recomputeDecisionSweepsForDocumentLocked(ctx context.Context, tier, documentID, content string) {
	workspace := workspaceOrDefault(ctx, "")
	for key, decision := range m.decisions {
		if key.workspace != workspace || decision.Supersedes == "" || decision.ConfirmedAt.IsZero() {
			continue
		}
		m.recomputeDecisionSweepEntryLocked(ctx, decision, tier, documentID, content)
	}
}

func (m *memory) recomputeDecisionSweepEntryLocked(ctx context.Context, decision core.Decision, tier, documentID, content string) {
	key := memoryDecisionSweepKey{workspace: decision.Workspace, decisionID: decision.ID, documentTier: tier, documentID: documentID}
	entry, exists := m.decisionSupersessionSweeps[key]
	matches := core.ContainsDecisionToken(content, decision.Supersedes)
	actor, now := ActorFromContext(ctx), time.Now().UTC()
	if matches && (!exists || entry.Status == core.DecisionSweepAutoCleared) {
		eventKind := "decision.supersession_sweep_opened"
		if exists {
			eventKind = "decision.supersession_sweep_reopened"
		}
		entry = core.DecisionSupersessionSweepEntry{
			DecisionID: decision.ID, SupersededDecisionID: decision.Supersedes,
			DocumentID: documentID, DocumentTier: tier, Status: core.DecisionSweepOpen,
			DetectedBy: actor.ID, DetectedAt: now,
		}
		m.decisionSupersessionSweeps[key] = entry
		m.appendEventLocked(ctx, core.Event{Kind: eventKind, Payload: core.JSONPayload(entry)})
		return
	}
	if !matches && exists && entry.Status == core.DecisionSweepOpen {
		entry.Status, entry.ResolvedBy, entry.ResolvedAt = core.DecisionSweepAutoCleared, actor.ID, now
		m.decisionSupersessionSweeps[key] = entry
		m.appendEventLocked(ctx, core.Event{Kind: "decision.supersession_sweep_auto_cleared", Payload: core.JSONPayload(entry)})
	}
}

// clearArchivedDecisionSweepsLocked clears the open flags of one archived
// document. An archived document governs nothing, so nobody has to answer them.
// Dismissed and cleared flags keep their recorded state.
func (m *memory) clearArchivedDecisionSweepsLocked(ctx context.Context, tier, documentID string, resolvedAt time.Time) {
	workspace, actor := workspaceOrDefault(ctx, ""), ActorFromContext(ctx)
	for key, entry := range m.decisionSupersessionSweeps {
		if key.workspace != workspace || key.documentTier != tier || key.documentID != documentID || entry.Status != core.DecisionSweepOpen {
			continue
		}
		entry.Status, entry.ResolvedBy, entry.ResolvedAt = core.DecisionSweepAutoCleared, actor.ID, resolvedAt
		m.decisionSupersessionSweeps[key] = entry
		m.appendEventLocked(ctx, core.Event{Kind: "decision.supersession_sweep_auto_cleared", Payload: core.JSONPayload(entry)})
	}
}

func (m *memory) decisionWithSupersessionSweepLocked(decision core.Decision) core.Decision {
	entries := make([]core.DecisionSupersessionSweepEntry, 0)
	clean := true
	for key, entry := range m.decisionSupersessionSweeps {
		if key.workspace == decision.Workspace && key.decisionID == decision.ID {
			entries = append(entries, entry)
			clean = clean && entry.Status != core.DecisionSweepOpen
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].DocumentTier == entries[j].DocumentTier {
			return entries[i].DocumentID < entries[j].DocumentID
		}
		return entries[i].DocumentTier < entries[j].DocumentTier
	})
	decision.Sweep = core.DecisionSupersessionSweep{Clean: clean, Entries: entries}
	return decision.WithDefaults()
}

func (m *memory) DismissDecisionSupersessionSweep(ctx context.Context, decisionID, documentTier, documentID string) (core.DecisionSupersessionSweepEntry, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.DecisionSupersessionSweepEntry{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := memoryDecisionSweepKey{workspace: workspaceOrDefault(ctx, ""), decisionID: decisionID, documentTier: documentTier, documentID: documentID}
	entry, ok := m.decisionSupersessionSweeps[key]
	if !ok {
		return entry, fmt.Errorf("%w: decision sweep entry %s/%s/%s", ErrNotFound, decisionID, documentTier, documentID)
	}
	if entry.Status == core.DecisionSweepDismissed {
		return entry, nil
	}
	if entry.Status != core.DecisionSweepOpen {
		return entry, fmt.Errorf("%w: entry is %s and cannot be dismissed", ErrDecisionSweepTransition, entry.Status)
	}
	actor, now := ActorFromContext(ctx), time.Now().UTC()
	entry.Status, entry.ResolvedBy, entry.ResolvedAt = core.DecisionSweepDismissed, actor.ID, now
	m.decisionSupersessionSweeps[key] = entry
	m.appendEventLocked(ctx, core.Event{Kind: "decision.supersession_sweep_dismissed", Payload: core.JSONPayload(entry)})
	return entry, nil
}
