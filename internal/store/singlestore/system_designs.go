package singlestore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

func (s *Store) CreateSystemDesign(ctx context.Context, document core.SystemDesign, first core.SystemDesignVersion) (core.SystemDesign, core.SystemDesignVersion, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateSystemDesign")
	document.ID, document.Title, document.Category = strings.TrimSpace(document.ID), strings.TrimSpace(document.Title), strings.TrimSpace(document.Category)
	if document.ID == "" || document.Title == "" || document.Category == "" {
		return document, first, fmt.Errorf("system design id, title, and category are required")
	}
	if err := core.ValidateSystemDesignID(document.ID); err != nil {
		return document, first, err
	}
	document = document.WithoutArchive()
	document.Slug = core.CreatedDocumentSlug(document.ID, document.Title, document.Slug)
	if err := core.NormalizeSystemDesignVersion(&first); err != nil {
		return document, first, err
	}
	now := time.Now().UTC()
	document.Workspace, document.CurrentVersion = documentWorkspace(ctx), 0
	document.CreatedAt, document.UpdatedAt = now, now
	first.Workspace, first.DocumentID, first.Version = documentWorkspace(ctx), document.ID, 1
	first.Confirmed, first.ConfirmedBy, first.ConfirmedAt, first.CreatedAt = false, "", time.Time{}, now
	first.DismissalNote = ""
	first.Dismissed, first.DismissedBy, first.DismissedAt = false, "", time.Time{}
	governs, _ := json.Marshal(first.Governs)
	err := s.documentTx(ctx, func(tx *sql.Tx) error {
		draft, reopening, err := lockDraftIdentityTx(ctx, tx, "system_designs", "id", document.ID)
		if err != nil {
			return err
		}
		if reopening && !draft.dismissed {
			return store.ErrSystemDesignIDConflict
		}
		if held, err := releaseDraftSlugTx(ctx, tx, "system_designs", document.Slug, document.ID); err != nil {
			return err
		} else if held {
			return store.ErrSystemDesignSlugConflict
		}
		if reopening {
			document.CreatedAt = draft.createdAt
			if err := reopenDraftTx(ctx, tx, "system_designs", document.ID, document.Title, document.Slug, now); err != nil {
				return err
			}
			if _, err := documentExec(ctx, tx, `UPDATE system_designs SET category=? WHERE workspace_id=? AND id=?`, document.Category, documentWorkspace(ctx), document.ID); err != nil {
				return err
			}
			if err := documentRow(ctx, tx, `SELECT coalesce(max(version),0)+1 FROM system_design_versions WHERE workspace_id=? AND document_id=?`, documentWorkspace(ctx), document.ID).Scan(&first.Version); err != nil {
				return err
			}
		} else if _, err := documentExec(ctx, tx, `INSERT INTO system_designs (workspace_id,id,slug,title,category,current_version,created_at,updated_at) VALUES (?,?,?,?,?,NULL,?,?)`, documentWorkspace(ctx), document.ID, document.Slug, document.Title, document.Category, now, now); err != nil {
			return err
		}
		if _, err := documentExec(ctx, tx, `INSERT INTO system_design_versions (workspace_id,document_id,version,content,governs,origin,origin_session_id,origin_task_id,created_at) VALUES (?,?,?,?,?,?,?,?,?)`, documentWorkspace(ctx), document.ID, first.Version, first.Content, governs, string(first.Origin), nullString(first.OriginSessionID), nullString(first.OriginTaskID), now); err != nil {
			return err
		}
		if !reopening {
			if err := insertWorkspaceEvent(ctx, tx, core.Event{Kind: "system_design.created", Payload: core.JSONPayload(map[string]any{"workspace_id": documentWorkspace(ctx), "document_id": document.ID, "title": document.Title, "category": document.Category})}); err != nil {
				return err
			}
		}
		return insertSystemDesignProposalEvent(ctx, tx, first)
	})
	if conflict := systemDesignCreateConflict(err, document); conflict != nil {
		return core.SystemDesign{}, core.SystemDesignVersion{}, conflict
	}
	return document, first, err
}

// systemDesignCreateConflict maps a duplicate of the document's primary key or
// slug key to its domain conflict. It returns nil for every other error.
func systemDesignCreateConflict(err error, document core.SystemDesign) error {
	switch {
	case isDuplicateKey(err, "PRIMARY"):
		return fmt.Errorf("%w: %s", store.ErrSystemDesignIDConflict, document.ID)
	case isDuplicateKey(err, "system_designs_workspace_id_slug_key"):
		return fmt.Errorf("%w: %s", store.ErrSystemDesignSlugConflict, document.Slug)
	}
	return nil
}

func (s *Store) GetSystemDesign(ctx context.Context, id string) (core.SystemDesign, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetSystemDesign")
	item := core.SystemDesign{Workspace: documentWorkspace(ctx), ID: id}
	var current *int
	var archivedAt *time.Time
	err := documentRow(ctx, s.db, `SELECT slug,title,category,current_version,archived_at,archived_by,archive_reason,archive_note,superseded_by,created_at,updated_at FROM system_designs WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), id).Scan(&item.Slug, &item.Title, &item.Category, &current, &archivedAt, &item.ArchivedBy, &item.ArchiveReason, &item.ArchiveNote, &item.SupersededBy, &item.CreatedAt, &item.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return item, fmt.Errorf("%w: system design %s", store.ErrNotFound, id)
	}
	if current != nil {
		item.CurrentVersion = *current
	}
	if archivedAt != nil {
		item.Archived, item.ArchivedAt = true, *archivedAt
	}
	return item, err
}

func (s *Store) ListSystemDesigns(ctx context.Context, includeArchived bool) ([]core.SystemDesign, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListSystemDesigns")
	rows, err := documentRows(ctx, s.db, systemDesignSelect+` WHERE workspace_id=? AND (? OR archived_at IS NULL) ORDER BY category,title,id`, documentWorkspace(ctx), includeArchived)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.SystemDesign{}
	for rows.Next() {
		item, scanErr := scanSystemDesign(rows, "")
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) ListSystemDesignPage(ctx context.Context, includeArchived bool, page store.PageQuery) ([]core.SystemDesign, int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListSystemDesignPage")
	return readDocumentWindow(ctx, s, page, documentWindow{
		selection: systemDesignSelect, table: `system_designs`,
		where: ` WHERE workspace_id=? AND (? OR archived_at IS NULL)`, order: `category,title,id`,
		args: []any{documentWorkspace(ctx), includeArchived},
	}, func(rows *documentResultSet) (core.SystemDesign, error) { return scanSystemDesign(rows, "") })
}

func (s *Store) ArchiveSystemDesign(ctx context.Context, id, actor string, supersededBy []string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "ArchiveSystemDesign")
	return s.setSystemDesignArchived(ctx, id, actor, true, supersededBy)
}
func (s *Store) RestoreSystemDesign(ctx context.Context, id, actor string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RestoreSystemDesign")
	return s.setSystemDesignArchived(ctx, id, actor, false, nil)
}
func (s *Store) setSystemDesignArchived(ctx context.Context, id, actor string, archived bool, supersededBy []string) error {
	return s.documentTx(ctx, func(tx *sql.Tx) error {
		if err := lockArchiveAndDecisionsTx(ctx, tx); err != nil {
			return err
		}
		var current *int
		var archivedAt *time.Time
		var storedSupersedingIDs []string
		var archiveReason string
		if err := documentRow(ctx, tx, `SELECT current_version,archived_at,superseded_by,archive_reason FROM system_designs WHERE workspace_id=? AND id=? FOR UPDATE`, documentWorkspace(ctx), id).Scan(&current, &archivedAt, &storedSupersedingIDs, &archiveReason); err != nil {
			return notFound(err, "system design %s", id)
		}
		if !archived && archiveReason == core.ArchiveReasonOnlyProposalDismissed {
			return &store.DocumentRestoreConflict{DocumentID: id}
		}
		if (archivedAt != nil) == archived {
			if archived {
				return applyArchiveEffectsTx(ctx, tx, core.DecisionSweepTierSystemDesign, id, time.Now().UTC())
			}
			return nil
		}
		accepted := append([]string{}, storedSupersedingIDs...)
		if archived {
			var err error
			accepted, err = validateSupersededByTx(ctx, tx, documentWorkspace(ctx), id, supersededBy)
			if err != nil {
				return err
			}
		}
		now := time.Now().UTC()
		if archived {
			if _, err := documentExec(ctx, tx, `UPDATE system_designs SET archived_at=?,archived_by=?,superseded_by=?,updated_at=? WHERE workspace_id=? AND id=?`, now, actor, accepted, now, documentWorkspace(ctx), id); err != nil {
				return err
			}
		} else if _, err := documentExec(ctx, tx, `UPDATE system_designs SET archived_at=NULL,archived_by='',archive_reason='',archive_note='',superseded_by='[]',updated_at=? WHERE workspace_id=? AND id=?`, now, documentWorkspace(ctx), id); err != nil {
			return err
		}
		version := 0
		if current != nil {
			version = *current
		}
		kind := "system_design.restored"
		if archived {
			kind = "system_design.archived"
		}
		payload := map[string]any{"workspace_id": documentWorkspace(ctx), "document_id": id, "version": version, "actor": actor, "at": now, "superseded_by": accepted}
		if err := insertWorkspaceEvent(ctx, tx, core.Event{Kind: kind, Payload: core.JSONPayload(payload)}); err != nil {
			return err
		}
		if archived {
			return applyArchiveEffectsTx(ctx, tx, core.DecisionSweepTierSystemDesign, id, now)
		}
		return recheckRestoredDocumentSweepsTx(ctx, tx, core.DecisionSweepTierSystemDesign, id, version)
	})
}

func (s *Store) ProposeSystemDesignVersion(ctx context.Context, version core.SystemDesignVersion) (core.SystemDesignVersion, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ProposeSystemDesignVersion")
	if err := core.NormalizeSystemDesignVersion(&version); err != nil {
		return version, err
	}
	err := s.documentTx(ctx, func(tx *sql.Tx) error {
		var latest int
		if err := documentRow(ctx, tx, `SELECT 1 FROM system_designs WHERE workspace_id=? AND id=? FOR UPDATE`, documentWorkspace(ctx), version.DocumentID).Scan(new(int)); err != nil {
			return notFound(err, "system design %s", version.DocumentID)
		}
		if archived, archiveErr := documentArchivedTx(ctx, tx, "system_designs", documentWorkspace(ctx), version.DocumentID); archiveErr != nil {
			return archiveErr
		} else if archived {
			draft, _, draftErr := lockDraftIdentityTx(ctx, tx, "system_designs", "id", version.DocumentID)
			if draftErr != nil {
				return draftErr
			}
			if !draft.dismissed {
				return &store.SystemDesignArchivedError{DocumentID: version.DocumentID}
			}
			title, slug := core.ReopenedDraftIdentity(draft.id, draft.title, draft.slug, version.Content)
			if held, err := releaseDraftSlugTx(ctx, tx, "system_designs", slug, draft.id); err != nil {
				return err
			} else if held {
				return fmt.Errorf("%w: %s", store.ErrSystemDesignSlugConflict, slug)
			}
			if err := reopenDraftTx(ctx, tx, "system_designs", draft.id, title, slug, time.Now().UTC()); err != nil {
				return err
			}
		}
		if version.Origin == core.SystemDesignOriginImplementation {
			rows, queryErr := documentRows(ctx, tx, systemDesignVersionSelect+` WHERE workspace_id=? AND document_id=? AND origin=? AND origin_task_id=? AND NOT confirmed AND NOT dismissed ORDER BY version`, documentWorkspace(ctx), version.DocumentID, string(version.Origin), version.OriginTaskID)
			if queryErr != nil {
				return queryErr
			}
			for rows.Next() {
				existing, scanErr := scanSystemDesignVersion(rows, version.DocumentID, 0)
				if scanErr != nil {
					rows.Close()
					return scanErr
				}
				if core.NormalizeSystemDesignContent(existing.Content) == version.Content {
					rows.Close()
					existing.Deduplicated = true
					version = existing
					return nil
				}
			}
			if rowsErr := rows.Err(); rowsErr != nil {
				rows.Close()
				return rowsErr
			}
			rows.Close()
		}
		if err := documentRow(ctx, tx, `SELECT coalesce(max(version),0) FROM system_design_versions WHERE workspace_id=? AND document_id=?`, documentWorkspace(ctx), version.DocumentID).Scan(&latest); err != nil {
			return err
		}
		version.Workspace, version.Version, version.Confirmed = documentWorkspace(ctx), latest+1, false
		version.ConfirmedBy, version.ConfirmedAt, version.CreatedAt = "", time.Time{}, time.Now().UTC()
		version.DismissalNote = ""
		version.Dismissed, version.DismissedBy, version.DismissedAt = false, "", time.Time{}
		governs, _ := json.Marshal(version.Governs)
		if _, err := documentExec(ctx, tx, `INSERT INTO system_design_versions (workspace_id,document_id,version,content,governs,origin,origin_session_id,origin_task_id,created_at) VALUES (?,?,?,?,?,?,?,?,?)`, documentWorkspace(ctx), version.DocumentID, version.Version, version.Content, governs, string(version.Origin), nullString(version.OriginSessionID), nullString(version.OriginTaskID), version.CreatedAt); err != nil {
			return err
		}
		if _, err := documentExec(ctx, tx, `UPDATE system_designs SET updated_at=? WHERE workspace_id=? AND id=?`, version.CreatedAt, documentWorkspace(ctx), version.DocumentID); err != nil {
			return err
		}
		return insertSystemDesignProposalEvent(ctx, tx, version)
	})
	return version, err
}

func insertSystemDesignProposalEvent(ctx context.Context, tx *sql.Tx, version core.SystemDesignVersion) error {
	return insertWorkspaceEvent(ctx, tx, core.Event{Kind: "system_design.version_proposed", Payload: core.JSONPayload(map[string]any{"workspace_id": documentWorkspace(ctx), "document_id": version.DocumentID, "version": version.Version, "origin": version.Origin, "origin_session_id": version.OriginSessionID, "origin_task_id": version.OriginTaskID, "governs": version.Governs})})
}

func (s *Store) ConfirmSystemDesignVersion(ctx context.Context, documentID string, version int, expectedCurrentVersion ...int) (core.SystemDesign, core.SystemDesignVersion, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ConfirmSystemDesignVersion")
	var document core.SystemDesign
	var confirmed core.SystemDesignVersion
	err := s.documentTx(ctx, func(tx *sql.Tx) error {
		var current *int
		// The previous title is read under the same row lock as the current
		// version (req-document-operating-surfaces AC-6.1).
		var previousTitle string
		if err := documentRow(ctx, tx, `SELECT current_version, title FROM system_designs WHERE workspace_id=? AND id=? FOR UPDATE`, documentWorkspace(ctx), documentID).Scan(&current, &previousTitle); err != nil {
			return notFound(err, "system design %s", documentID)
		}
		if archived, archiveErr := documentArchivedTx(ctx, tx, "system_designs", documentWorkspace(ctx), documentID); archiveErr != nil {
			return archiveErr
		} else if archived {
			return &store.SystemDesignArchivedError{DocumentID: documentID}
		}
		currentVersion := 0
		if current != nil {
			currentVersion = *current
		}
		if len(expectedCurrentVersion) > 1 {
			return fmt.Errorf("at most one expected current system design version may be supplied")
		}
		if len(expectedCurrentVersion) == 1 && expectedCurrentVersion[0] != currentVersion {
			expected := expectedCurrentVersion[0]
			return &store.SystemDesignVersionConflict{DocumentID: documentID, Requested: version, Current: currentVersion, Expected: &expected}
		}
		var err error
		confirmed, err = scanSystemDesignVersion(documentRow(ctx, tx, systemDesignVersionSelect+` WHERE workspace_id=? AND document_id=? AND version=?`, documentWorkspace(ctx), documentID, version), documentID, version)
		if err != nil {
			return err
		}
		if confirmed.Confirmed && currentVersion == version {
			document, err = scanSystemDesign(documentRow(ctx, tx, systemDesignSelect+` WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), documentID), documentID)
			return err
		}
		if confirmed.Dismissed {
			return &store.SystemDesignVersionConflict{DocumentID: documentID, Requested: version, Current: currentVersion}
		}
		if version < currentVersion {
			return &store.SystemDesignVersionConflict{DocumentID: documentID, Requested: version, Current: currentVersion}
		}
		if err = core.NormalizeSystemDesignVersion(&confirmed); err != nil {
			return err
		}
		actor, now := store.ActorFromContext(ctx), time.Now().UTC()
		dismissedRows, dismissErr := documentRows(ctx, tx, `SELECT version FROM system_design_versions WHERE workspace_id=? AND document_id=? AND version<? AND confirmed=false AND dismissed=false FOR UPDATE`, documentWorkspace(ctx), documentID, version)
		if dismissErr != nil {
			return dismissErr
		}
		var dismissed []int
		for dismissedRows.Next() {
			var dismissedVersion int
			if err = dismissedRows.Scan(&dismissedVersion); err != nil {
				dismissedRows.Close()
				return err
			}
			dismissed = append(dismissed, dismissedVersion)
		}
		if err = dismissedRows.Err(); err != nil {
			dismissedRows.Close()
			return err
		}
		dismissedRows.Close()
		if _, err = documentExec(ctx, tx, `UPDATE system_design_versions SET dismissed=true,dismissed_by=?,dismissed_at=?,dismissal_note=NULLIF(?,'') WHERE workspace_id=? AND document_id=? AND version<? AND confirmed=false AND dismissed=false`, actor.ID, now, store.DocumentDismissalNote(ctx), documentWorkspace(ctx), documentID, version); err != nil {
			return err
		}
		if _, err = documentExec(ctx, tx, `UPDATE system_design_versions SET confirmed=true,confirmed_by=?,confirmed_at=? WHERE workspace_id=? AND document_id=? AND version=?`, actor.ID, now, documentWorkspace(ctx), documentID, version); err != nil {
			return err
		}
		title, renamed := core.ConfirmedDocumentTitle(previousTitle, confirmed.Content)
		if _, err = documentExec(ctx, tx, `UPDATE system_designs SET current_version=?,title=?,updated_at=? WHERE workspace_id=? AND id=?`, version, title, now, documentWorkspace(ctx), documentID); err != nil {
			return err
		}
		confirmed.Confirmed, confirmed.ConfirmedBy, confirmed.ConfirmedAt = true, actor.ID, now
		document, err = scanSystemDesign(documentRow(ctx, tx, systemDesignSelect+` WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), documentID), documentID)
		if err != nil {
			return err
		}
		for _, dismissedVersion := range dismissed {
			if err = insertWorkspaceEvent(ctx, tx, core.Event{Kind: "system_design.version_dismissed", Payload: core.JSONPayload(store.DocumentDismissalEventPayload(ctx, map[string]any{"workspace_id": documentWorkspace(ctx), "document_id": documentID, "version": dismissedVersion, "dismissed_by": actor.ID, "confirmed_version": version}))}); err != nil {
				return err
			}
		}
		cited, citedErr := citedDecisionIDsTx(ctx, tx, confirmed.Content)
		if citedErr != nil {
			return citedErr
		}
		if err = insertWorkspaceEvent(ctx, tx, core.Event{Kind: "system_design.version_confirmed", Payload: core.JSONPayload(map[string]any{"workspace_id": documentWorkspace(ctx), "document_id": documentID, "version": version, "supersedes_version": currentVersion, "confirmed_by": actor.ID, "origin": confirmed.Origin, "origin_session_id": confirmed.OriginSessionID, "origin_task_id": confirmed.OriginTaskID, "governs": confirmed.Governs, "cited_decision_ids": cited})}); err != nil {
			return err
		}
		if renamed {
			if err = insertWorkspaceEvent(ctx, tx, core.Event{Kind: store.SystemDesignTitleChangedEvent, Payload: core.JSONPayload(store.SystemDesignTitleChangedPayload(documentWorkspace(ctx), documentID, previousTitle, title, version, actor.ID))}); err != nil {
				return err
			}
		}
		if err = recomputeDecisionSweepsForDocumentTx(ctx, tx, core.DecisionSweepTierSystemDesign, documentID, confirmed.Content); err != nil {
			return err
		}
		if err = reconcileConfirmedSystemDesignDriftTx(ctx, tx, documentID, version, now); err != nil {

			return err
		}
		return activatePendingTaskContextTx(ctx, tx, documentWorkspace(ctx), documentID, version, true)
	})
	return document, confirmed, err
}

func (s *Store) DismissSystemDesignVersion(ctx context.Context, documentID string, version int) (core.SystemDesign, core.SystemDesignVersion, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "DismissSystemDesignVersion")
	var (
		document  core.SystemDesign
		dismissed core.SystemDesignVersion
	)
	err := s.documentTx(ctx, func(tx *sql.Tx) error {
		var err error
		document, dismissed, err = dismissSystemDesignVersionTx(ctx, tx, documentID, version)
		return err
	})
	return document, dismissed, err
}

func dismissSystemDesignVersionTx(ctx context.Context, tx *sql.Tx, documentID string, version int) (core.SystemDesign, core.SystemDesignVersion, error) {
	var document core.SystemDesign
	var dismissed core.SystemDesignVersion
	err := func() error {
		var current *int
		if err := documentRow(ctx, tx, `SELECT current_version FROM system_designs
			WHERE workspace_id=? AND id=? FOR UPDATE`, documentWorkspace(ctx), documentID).Scan(&current); err != nil {
			return notFound(err, "system design %s", documentID)
		}
		currentVersion := 0
		if current != nil {
			currentVersion = *current
		}
		var err error
		dismissed, err = scanSystemDesignVersion(documentRow(ctx, tx, systemDesignVersionSelect+
			` WHERE workspace_id=? AND document_id=? AND version=?`, documentWorkspace(ctx), documentID, version), documentID, version)
		if err != nil {
			return err
		}
		if dismissed.Confirmed {
			return &store.SystemDesignVersionDismissalConflict{DocumentID: documentID, Requested: version, Current: currentVersion, Reason: store.VersionDismissalConfirmed}
		}
		if version < currentVersion {
			return &store.SystemDesignVersionDismissalConflict{DocumentID: documentID, Requested: version, Current: currentVersion, Reason: store.VersionDismissalSuperseded, SupersededBy: currentVersion}
		}
		if dismissed.Dismissed {
			return &store.SystemDesignVersionDismissalConflict{DocumentID: documentID, Requested: version, Current: currentVersion, Reason: store.VersionDismissalDismissed}
		}
		actor, now := store.ActorFromContext(ctx), time.Now().UTC()
		if _, err = documentExec(ctx, tx, `UPDATE system_design_versions
			SET dismissed=true,dismissed_by=?,dismissed_at=?,dismissal_note=NULLIF(?,'')
			WHERE workspace_id=? AND document_id=? AND version=?`, actor.ID, now, store.DocumentDismissalNote(ctx), documentWorkspace(ctx), documentID, version); err != nil {
			return err
		}
		if _, err = documentExec(ctx, tx, `UPDATE system_designs SET updated_at=?
			WHERE workspace_id=? AND id=?`, now, documentWorkspace(ctx), documentID); err != nil {
			return err
		}
		dismissed.DismissalNote = store.DocumentDismissalNote(ctx)
		dismissed.Dismissed, dismissed.DismissedBy, dismissed.DismissedAt = true, actor.ID, now

		if err = insertWorkspaceEvent(ctx, tx, core.Event{Kind: "system_design.version_dismissed", Payload: core.JSONPayload(store.DocumentDismissalEventPayload(ctx, map[string]any{
			"workspace_id": documentWorkspace(ctx), "document_id": documentID, "version": version, "dismissed_by": actor.ID,
		}))}); err != nil {
			return err
		}
		if _, err = archiveDismissedDocumentTx(ctx, tx, "system_design", documentID, now); err != nil {
			return err
		}
		document, err = scanSystemDesign(documentRow(ctx, tx, systemDesignSelect+` WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), documentID), documentID)
		return err
	}()
	return document, dismissed, err
}

func reconcileConfirmedSystemDesignDriftTx(ctx context.Context, tx *sql.Tx, documentID string, version int, resolvedAt time.Time) error {
	rows, err := documentRows(ctx, tx, `SELECT id,COALESCE(task_id,'') FROM repository_drift WHERE workspace_id=? AND system_design_id=? AND kind='lineaged_merge' AND system_design_version<? AND resolved_at IS NULL FOR UPDATE`, documentWorkspace(ctx), documentID, version)
	if err != nil {
		return err
	}
	type reconciledDrift struct{ id, taskID string }
	var reconciled []reconciledDrift
	for rows.Next() {
		var drift reconciledDrift
		if err = rows.Scan(&drift.id, &drift.taskID); err != nil {
			rows.Close()
			return err
		}
		reconciled = append(reconciled, drift)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, drift := range reconciled {
		if _, err = documentExec(ctx, tx, `UPDATE repository_drift SET resolved_at=?,outcome='design_document_updated' WHERE workspace_id=? AND id=?`, resolvedAt, documentWorkspace(ctx), drift.id); err != nil {
			return err
		}
		payload := core.JSONPayload(map[string]any{
			"drift_id": drift.id, "outcome": "design_document_updated", "resolved_at": resolvedAt,
			"document_id": documentID, "confirmed_version": version,
		})
		if err = insertEvent(ctx, tx, core.Event{TaskID: drift.taskID, Kind: "monitor.drift_reconciled", At: resolvedAt, Payload: payload}); err != nil {
			return err
		}
		if err = insertWorkspaceEvent(ctx, tx, core.Event{Kind: "system_design.drift_resolved", At: resolvedAt, Payload: core.JSONPayload(map[string]any{
			"workspace_id": documentWorkspace(ctx), "document_id": documentID, "drift_id": drift.id,
			"outcome": "design_document_updated", "resolved_at": resolvedAt, "confirmed_version": version,
		})}); err != nil {
			return err
		}
	}
	return nil
}

func closeOpenSystemDesignDriftTx(ctx context.Context, tx *sql.Tx, documentID string, resolvedAt time.Time) error {
	rows, err := documentRows(ctx, tx, `SELECT id,COALESCE(task_id,'') FROM repository_drift WHERE workspace_id=? AND system_design_id=? AND resolved_at IS NULL FOR UPDATE`, documentWorkspace(ctx), documentID)
	if err != nil {
		return err
	}
	type closedDrift struct{ id, taskID string }
	var closed []closedDrift
	for rows.Next() {
		var drift closedDrift
		if err = rows.Scan(&drift.id, &drift.taskID); err != nil {
			rows.Close()
			return err
		}
		closed = append(closed, drift)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, drift := range closed {
		if _, err = documentExec(ctx, tx, `UPDATE repository_drift SET resolved_at=?,outcome='document_archived' WHERE workspace_id=? AND id=?`, resolvedAt, documentWorkspace(ctx), drift.id); err != nil {
			return err
		}
		payload := core.JSONPayload(map[string]any{
			"drift_id": drift.id, "outcome": "document_archived", "resolved_at": resolvedAt,
			"document_id": documentID,
		})
		if err = insertEvent(ctx, tx, core.Event{TaskID: drift.taskID, Kind: "monitor.drift_reconciled", At: resolvedAt, Payload: payload}); err != nil {
			return err
		}
		if err = insertWorkspaceEvent(ctx, tx, core.Event{Kind: "system_design.drift_resolved", At: resolvedAt, Payload: core.JSONPayload(map[string]any{
			"workspace_id": documentWorkspace(ctx), "document_id": documentID, "drift_id": drift.id,
			"outcome": "document_archived", "resolved_at": resolvedAt,
		})}); err != nil {
			return err
		}
	}
	return nil
}

// closeOpenRequirementDriftTx closes the open drift that names an archived
// requirement. Drift linked by an amendment also names a design. That design's
// history gets its own closure under the design's ID, never the requirement's.
func closeOpenRequirementDriftTx(ctx context.Context, tx *sql.Tx, requirementID string, resolvedAt time.Time) error {
	rows, err := documentRows(ctx, tx, `SELECT id,task_id,COALESCE(system_design_id,'') FROM repository_drift WHERE workspace_id=? AND requirement_id=? AND resolved_at IS NULL FOR UPDATE`, documentWorkspace(ctx), requirementID)
	if err != nil {
		return err
	}
	type openDrift struct{ id, taskID, designID string }
	var open []openDrift
	for rows.Next() {
		var drift openDrift
		if err = rows.Scan(&drift.id, &drift.taskID, &drift.designID); err != nil {
			rows.Close()
			return err
		}
		open = append(open, drift)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, drift := range open {
		result, err := documentExec(ctx, tx, `UPDATE repository_drift SET resolved_at=?,outcome='document_archived' WHERE workspace_id=? AND id=? AND resolved_at IS NULL`, resolvedAt, documentWorkspace(ctx), drift.id)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed == 0 {
			continue
		}
		if err = insertEvent(ctx, tx, core.Event{TaskID: drift.taskID, Kind: "monitor.drift_reconciled", At: resolvedAt, Payload: core.JSONPayload(map[string]any{
			"drift_id": drift.id, "outcome": "document_archived", "resolved_at": resolvedAt,
			"requirement_id": requirementID,
		})}); err != nil {
			return err
		}
		if drift.designID == "" {
			continue
		}
		if err = insertWorkspaceEvent(ctx, tx, core.Event{Kind: "system_design.drift_resolved", At: resolvedAt, Payload: core.JSONPayload(map[string]any{
			"workspace_id": documentWorkspace(ctx), "document_id": drift.designID, "drift_id": drift.id,
			"outcome": "document_archived", "resolved_at": resolvedAt,
		})}); err != nil {
			return err
		}
	}
	return nil
}

// applyArchiveEffectsTx clears the open flags and closes the open drift of one
// archived document that the transaction has locked. Every archive path and the
// start-up repair call it, so they all leave the same state and events. It
// changes only open rows, so a repeat with nothing open writes nothing.
func applyArchiveEffectsTx(ctx context.Context, tx *sql.Tx, tier, documentID string, now time.Time) error {
	if err := clearArchivedDecisionSweepsTx(ctx, tx, tier, documentID, now); err != nil {
		return err
	}
	if tier == core.DecisionSweepTierRequirement {
		return closeOpenRequirementDriftTx(ctx, tx, documentID, now)
	}
	return closeOpenSystemDesignDriftTx(ctx, tx, documentID, now)
}

// CloseArchivedSystemDesignDrift repairs the documents that an earlier release
// archived without the archive effects.
func (s *Store) CloseArchivedSystemDesignDrift(ctx context.Context) error {
	ctx = dbmetrics.WithReadLabel(ctx, "CloseArchivedSystemDesignDrift")
	refs, err := s.archivedDocumentsToRepair(ctx)
	if err != nil {
		return err
	}
	return s.repairArchivedDocuments(ctx, refs)
}

// archivedDocumentRef names one archived document that still has open rows.
type archivedDocumentRef struct{ tier, id string }

// archivedDocumentsToRepair lists the archived documents that still have an
// open flag or open drift. It reads outside a transaction, so a start with
// nothing to repair takes no lock and writes nothing, not even a lock row.
// Requirements come first, so drift that names both an archived requirement and
// an archived design closes under the requirement.
func (s *Store) archivedDocumentsToRepair(ctx context.Context) ([]archivedDocumentRef, error) {
	ws := documentWorkspace(ctx)
	rows, err := documentRows(ctx, s.db, `SELECT tier,id FROM (
SELECT 'requirement' AS tier,r.id AS id FROM requirements r
  JOIN decision_supersession_sweeps s ON s.workspace_id=r.workspace_id AND s.document_id=r.id
  WHERE r.workspace_id=? AND r.archived_at IS NOT NULL AND s.document_tier='requirement' AND s.status='open'
UNION
SELECT 'requirement' AS tier,r.id AS id FROM requirements r
  JOIN repository_drift f ON f.workspace_id=r.workspace_id AND f.requirement_id=r.id
  WHERE r.workspace_id=? AND r.archived_at IS NOT NULL AND f.resolved_at IS NULL
UNION
SELECT 'system_design' AS tier,d.id AS id FROM system_designs d
  JOIN decision_supersession_sweeps s ON s.workspace_id=d.workspace_id AND s.document_id=d.id
  WHERE d.workspace_id=? AND d.archived_at IS NOT NULL AND s.document_tier='system_design' AND s.status='open'
UNION
SELECT 'system_design' AS tier,d.id AS id FROM system_designs d
  JOIN repository_drift f ON f.workspace_id=d.workspace_id AND f.system_design_id=d.id
  WHERE d.workspace_id=? AND d.archived_at IS NOT NULL AND f.resolved_at IS NULL
) candidates ORDER BY tier,id`, ws, ws, ws, ws)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var refs []archivedDocumentRef
	for rows.Next() {
		var ref archivedDocumentRef
		if err = rows.Scan(&ref.tier, &ref.id); err != nil {
			return nil, err
		}
		refs = append(refs, ref)
	}
	return refs, rows.Err()
}

// repairArchivedDocuments applies the archive effects to the listed documents.
// A person can restore a document after the list was read, so each one is
// locked and checked again, and a restored document is left alone. Every
// document is locked before the first effect, because drift rows come after
// documents in the lock order.
func (s *Store) repairArchivedDocuments(ctx context.Context, refs []archivedDocumentRef) error {
	if len(refs) == 0 {
		return nil
	}
	return s.documentTx(ctx, func(tx *sql.Tx) error {
		if err := lockArchiveAndDecisionsTx(ctx, tx); err != nil {
			return err
		}
		archived := make([]archivedDocumentRef, 0, len(refs))
		for _, ref := range refs {
			table := "requirements"
			if ref.tier == core.DecisionSweepTierSystemDesign {
				table = "system_designs"
			}
			var archivedAt *time.Time
			if err := documentRow(ctx, tx, "SELECT archived_at FROM "+table+" WHERE workspace_id=? AND id=? FOR UPDATE", documentWorkspace(ctx), ref.id).Scan(&archivedAt); err != nil {
				return notFound(err, "%s %s", ref.tier, ref.id)
			}
			if archivedAt != nil {
				archived = append(archived, ref)
			}
		}
		now := time.Now().UTC()
		for _, ref := range archived {
			if err := applyArchiveEffectsTx(ctx, tx, ref.tier, ref.id, now); err != nil {
				return err
			}
		}
		return nil
	})
}

const systemDesignSelect = `SELECT workspace_id,id,slug,title,category,current_version,archived_at,archived_by,archive_reason,archive_note,superseded_by,created_at,updated_at FROM system_designs`
const systemDesignVersionSelect = `SELECT workspace_id,document_id,version,content,governs,origin,coalesce(origin_session_id,''),coalesce(origin_task_id,''),confirmed,coalesce(confirmed_by,''),confirmed_at,dismissed,coalesce(dismissed_by,''),dismissed_at,created_at,COALESCE(dismissal_note,'') FROM system_design_versions`

func scanSystemDesign(row documentScanner, id string) (core.SystemDesign, error) {
	var item core.SystemDesign
	var current *int
	var archivedAt *time.Time
	err := row.Scan(&item.Workspace, &item.ID, &item.Slug, &item.Title, &item.Category, &current, &archivedAt, &item.ArchivedBy, &item.ArchiveReason, &item.ArchiveNote, &item.SupersededBy, &item.CreatedAt, &item.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return item, fmt.Errorf("%w: system design %s", store.ErrNotFound, id)
	}
	if current != nil {
		item.CurrentVersion = *current
	}
	if archivedAt != nil {
		item.Archived, item.ArchivedAt = true, *archivedAt
	}
	return item, err
}
func scanSystemDesignVersion(row documentScanner, id string, version int) (core.SystemDesignVersion, error) {
	var item core.SystemDesignVersion
	var raw []byte
	var origin string
	var confirmedAt *time.Time
	var dismissedAt *time.Time
	err := row.Scan(&item.Workspace, &item.DocumentID, &item.Version, &item.Content, &raw, &origin, &item.OriginSessionID, &item.OriginTaskID, &item.Confirmed, &item.ConfirmedBy, &confirmedAt, &item.Dismissed, &item.DismissedBy, &dismissedAt, &item.CreatedAt, &item.DismissalNote)
	if errors.Is(err, sql.ErrNoRows) {
		return item, fmt.Errorf("%w: system design %s has no version %d", store.ErrNotFound, id, version)
	}
	if err != nil {
		return item, err
	}
	item.Origin = core.SystemDesignOrigin(origin)
	if err = json.Unmarshal(raw, &item.Governs); err != nil {
		return item, err
	}
	if confirmedAt != nil {
		item.ConfirmedAt = *confirmedAt
	}
	if dismissedAt != nil {
		item.DismissedAt = *dismissedAt
	}
	return item, nil
}

// documentArchivedTx keeps historical migration tests able to seed an older
// schema with the current store before migrating it forward.
func documentArchivedTx(ctx context.Context, tx *sql.Tx, table, workspaceID, id string) (bool, error) {
	if table != "requirements" && table != "system_designs" {
		return false, fmt.Errorf("unsupported archival table %q", table)
	}
	columnExists, err := archivalColumnExistsTx(ctx, tx, table)
	if err != nil || !columnExists {
		return false, err
	}
	var archivedAt *time.Time
	err = documentRow(ctx, tx, fmt.Sprintf(`SELECT archived_at FROM %s WHERE workspace_id=? AND id=?`, table), workspaceID, id).Scan(&archivedAt)
	return archivedAt != nil, err
}

// validateSupersededByTx locks replacement authority while the
// archive transition commits (req-document-archive REQ-1/AC-1.7).
func validateSupersededByTx(ctx context.Context, tx *sql.Tx, workspaceID, targetID string, ids []string) ([]string, error) {
	accepted := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, candidate := range ids {
		candidate = strings.TrimSpace(candidate)
		if candidate == targetID {
			return nil, &store.SupersededByInvalidError{DocumentID: candidate, Reason: "is the document being archived"}
		}
		if candidate == "" {
			return nil, &store.SupersededByInvalidError{DocumentID: "(empty)", Reason: "is unknown in this workspace"}
		}
		if seen[candidate] {
			continue
		}
		seen[candidate] = true

		exists, live, archived := false, false, false
		for _, table := range []string{"requirements", "system_designs"} {
			var current *int
			var archivedAt *time.Time
			err := documentRow(ctx, tx, fmt.Sprintf(`SELECT current_version,archived_at FROM %s WHERE workspace_id=? AND id=? FOR UPDATE`, table), workspaceID, candidate).Scan(&current, &archivedAt)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return nil, err
			}
			exists = true
			archived = archived || archivedAt != nil
			live = live || (archivedAt == nil && current != nil && *current > 0)
		}
		if !live {
			reason := "is unknown in this workspace"
			if archived {
				reason = "is archived"
			} else if exists {
				reason = "has no confirmed version"
			}
			return nil, &store.SupersededByInvalidError{DocumentID: candidate, Reason: reason}
		}
		accepted = append(accepted, candidate)
	}
	return accepted, nil
}

func archivalColumnExistsTx(ctx context.Context, tx *sql.Tx, table string) (bool, error) {
	return table == "requirements" || table == "system_designs", nil
}

func (s *Store) GetSystemDesignVersion(ctx context.Context, id string, version int) (core.SystemDesignVersion, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetSystemDesignVersion")
	return scanSystemDesignVersion(documentRow(ctx, s.db, systemDesignVersionSelect+` WHERE workspace_id=? AND document_id=? AND version=?`, documentWorkspace(ctx), id, version), id, version)
}
func (s *Store) ListSystemDesignVersions(ctx context.Context, id string) ([]core.SystemDesignVersion, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListSystemDesignVersions")
	rows, err := documentRows(ctx, s.db, systemDesignVersionSelect+` WHERE workspace_id=? AND document_id=? ORDER BY version`, documentWorkspace(ctx), id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.SystemDesignVersion{}
	for rows.Next() {
		item, scanErr := scanSystemDesignVersion(rows, id, 0)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) ListSystemDesignVersionPage(ctx context.Context, documentID string, page store.PageQuery) ([]core.SystemDesignVersion, int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListSystemDesignVersionPage")
	return readDocumentWindow(ctx, s, page, documentWindow{
		selection: systemDesignVersionSelect, table: `system_design_versions`,
		where: ` WHERE workspace_id=? AND document_id=?`, order: `version`,
		args: []any{documentWorkspace(ctx), documentID},
	}, func(rows *documentResultSet) (core.SystemDesignVersion, error) {
		return scanSystemDesignVersion(rows, documentID, 0)
	})
}

func (s *Store) ListGovernanceDesigns(ctx context.Context, repository string) ([]core.GovernanceDesignContext, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListGovernanceDesigns")
	rows, err := documentRows(ctx, s.db, `SELECT d.id,d.title,d.category,v.version,v.governs
		FROM system_designs d JOIN system_design_versions v
		  ON v.workspace_id=d.workspace_id AND v.document_id=d.id AND v.version=d.current_version
		WHERE d.workspace_id=? AND d.archived_at IS NULL ORDER BY d.id`, documentWorkspace(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]core.GovernanceDesignContext, 0)
	for rows.Next() {
		var item core.GovernanceDesignContext
		var governs []byte
		if err = rows.Scan(&item.ID, &item.Title, &item.Category, &item.Version, &governs); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(governs, &item.Governs); err != nil {
			return nil, err
		}
		if core.GovernsRepositoryPaths(item.Governs, repository) {
			out = append(out, item)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	for start := 0; start < len(out); start += 100 {
		chunk := out[start:min(start+100, len(out))]
		clauses := make([]string, 0, len(chunk))
		args := []any{documentWorkspace(ctx)}
		for _, item := range chunk {
			clauses = append(clauses, "(document_id=? AND version=?)")
			args = append(args, item.ID, item.Version)
		}
		contentRows, err := documentRows(ctx, s.db, `SELECT document_id,version,content FROM system_design_versions WHERE workspace_id=? AND (`+strings.Join(clauses, " OR ")+`)`, args...)
		if err != nil {
			return nil, err
		}
		for contentRows.Next() {
			var id, content string
			var version int
			if err := contentRows.Scan(&id, &version, &content); err != nil {
				contentRows.Close()
				return nil, err
			}
			for i := range chunk {
				if chunk[i].ID == id && chunk[i].Version == version {
					chunk[i].Content = content
				}
			}
		}
		err = contentRows.Err()
		contentRows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// systemDesignVersionSummaryQuery reads the listed current version and every
// pending version of the requested designs in version order. The %[1]s list
// pairs each requested ID with the current version its listed row named. Any
// other version is not selected.
const systemDesignVersionSummaryQuery = `SELECT v.workspace_id,v.document_id,v.version,v.content,v.governs,v.origin,coalesce(v.origin_session_id,''),coalesce(v.origin_task_id,''),v.confirmed,coalesce(v.confirmed_by,''),v.confirmed_at,v.dismissed,coalesce(v.dismissed_by,''),v.dismissed_at,v.created_at,COALESCE(v.dismissal_note,'')
FROM system_design_versions v JOIN system_designs d
  ON d.workspace_id=v.workspace_id AND d.id=v.document_id
WHERE v.workspace_id=? AND v.document_id IN (%[2]s)
  AND ((v.document_id,v.version) IN (%[1]s) OR (NOT v.confirmed AND NOT v.dismissed))
ORDER BY v.document_id,v.version`

// ListSystemDesignVersionSummaries reads each requested design's listed
// current version and pending versions in one query per selection chunk, with
// their content. The current version is the one each listed row named, so a
// confirmation after the row read cannot drop the listed current version
// (component-persistence; component-document-corpus).
func (s *Store) ListSystemDesignVersionSummaries(ctx context.Context, selections []store.DocumentVersionSelection) (map[string][]core.SystemDesignVersion, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListSystemDesignVersionSummaries")
	out := map[string][]core.SystemDesignVersion{}
	selected := store.UniqueDocumentVersionSelections(selections)
	if len(selected) == 0 {
		return out, nil
	}
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	err = eachDocumentVersionChunk(selected, func(pairMarks string, pairArgs []any, idMarks string, idArgs []any) error {
		args := append(append([]any{ws}, idArgs...), pairArgs...)
		rows, queryErr := documentRows(ctx, s.db, fmt.Sprintf(systemDesignVersionSummaryQuery, pairMarks, idMarks), args...)
		if queryErr != nil {
			return queryErr
		}
		defer rows.Close()
		for rows.Next() {
			item, scanErr := scanSystemDesignVersion(rows, "", 0)
			if scanErr != nil {
				return scanErr
			}
			out[item.DocumentID] = append(out[item.DocumentID], item)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// hotReadLookup adds the generated digest predicate only when this Store found
// the lookup's column and key ready. The original comparison is always kept, so
// a legacy schema runs the same authoritative predicate without naming a missing
// identifier.
func (s *Store) hotReadLookup(indexName, column, original, value string) (string, []any) {
	if s.hotReadIndexReady(indexName) {
		return column + "=SHA2(?,256) AND " + original, []any{value, value}
	}
	return original, []any{value}
}

func (s *Store) ListSystemDesignEvents(ctx context.Context, id string) ([]core.Event, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListSystemDesignEvents")
	filter, filterArgs := s.hotReadLookup("events_document_key_idx", "event_document_key", "BINARY JSON_EXTRACT_STRING(payload_json,'document_id')=BINARY ?", id)
	rows, err := documentRows(ctx, s.db, `SELECT id,COALESCE(task_id,''),COALESCE(job_id,''),kind,actor_id,actor_role,payload_json,at,workspace_id FROM events_columnstore WHERE workspace_id=? AND kind LIKE 'system_design.%' AND `+filter+` ORDER BY at,id`, append([]any{documentWorkspace(ctx)}, filterArgs...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.Event{}
	for rows.Next() {
		var row core.Event
		var eventWorkspace string
		if err = rows.Scan(&row.ID, &row.TaskID, &row.JobID, &row.Kind, &row.ActorID, &row.ActorRole, &row.Payload, &row.At, &eventWorkspace); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *Store) RecordSystemDesignConsulted(ctx context.Context, documentID string, version int, sessionID, workOrderID string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordSystemDesignConsulted")
	if workOrderID != "" {
		return s.recordSystemDesignRead(ctx, documentID, version, sessionID, workOrderID)
	}
	return s.documentTx(ctx, func(tx *sql.Tx) error {
		if err := requireSystemDesignConsultationTarget(ctx, tx, documentID, version, sessionID, workOrderID); err != nil {
			return err
		}
		return insertSystemDesignConsulted(ctx, tx, documentID, version, sessionID, workOrderID)
	})
}

// recordSystemDesignRead records one read key once across concurrent calls and
// service instances. Workspace events spread across partitions, so a lock and
// a count alone can miss a predecessor's event: the key's claim row names the
// event and each holder waits until it is visible (component-persistence,
// SingleStore claimed records). A section read takes no corpus-wide lock
// (req-design-delivery REQ-5).
func (s *Store) recordSystemDesignRead(ctx context.Context, documentID string, version int, sessionID, workOrderID string) error {
	ws, err := workspace(ctx)
	if err != nil {
		return err
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if err := requireSystemDesignConsultationTarget(ctx, tx, documentID, version, sessionID, workOrderID); err != nil {
			return err
		}
		claim := strings.Join([]string{ws, "conveyor:design-read-consulted", sessionID, workOrderID, documentID, strconv.Itoa(version)}, "\x00")
		if _, found, err := awaitClaimedRecord(ctx, tx, claim, ws, ""); err != nil || found {
			return err
		}
		// A key without a claim can still have an event written before claims
		// named these records. Those events stay unchanged and still count.
		var consulted bool
		if err := documentRow(ctx, tx, `SELECT EXISTS(SELECT 1 FROM events_columnstore WHERE workspace_id=?
			AND kind='system_design.consulted' AND JSON_EXTRACT_STRING(payload_json,'document_id')=?
			AND JSON_EXTRACT_STRING(payload_json,'version')=? AND JSON_EXTRACT_STRING(payload_json,'session_id')=?
			AND JSON_EXTRACT_STRING(payload_json,'work_order_id')=?)`, ws, documentID, strconv.Itoa(version), sessionID, workOrderID).Scan(&consulted); err != nil || consulted {
			return err
		}
		if err := insertSystemDesignConsulted(ctx, tx, documentID, version, sessionID, workOrderID); err != nil {
			return err
		}
		return recordLastInserted(ctx, tx, claim, claimedEventsTable)
	})
}

func requireSystemDesignConsultationTarget(ctx context.Context, tx *sql.Tx, documentID string, version int, sessionID, workOrderID string) error {
	var exists bool
	if err := documentRow(ctx, tx, `SELECT EXISTS(SELECT 1 FROM system_design_versions WHERE workspace_id=? AND document_id=? AND version=?)
		AND CASE WHEN ? <> '' THEN EXISTS(SELECT 1 FROM work_orders WHERE workspace_id=? AND id=?)
		ELSE EXISTS(SELECT 1 FROM planning_sessions WHERE workspace_id=? AND id=?) END`, documentWorkspace(ctx), documentID, version, workOrderID, documentWorkspace(ctx), workOrderID, documentWorkspace(ctx), sessionID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("%w: system design consultation target", store.ErrNotFound)
	}
	return nil
}

func insertSystemDesignConsulted(ctx context.Context, tx *sql.Tx, documentID string, version int, sessionID, workOrderID string) error {
	return insertWorkspaceEvent(ctx, tx, core.Event{Kind: "system_design.consulted", Payload: core.JSONPayload(map[string]any{
		"workspace_id": documentWorkspace(ctx), "document_id": documentID, "version": version,
		"session_id": sessionID, "work_order_id": workOrderID,
	})})
}

func (s *Store) ListActiveSystemDesignDriftCounts(ctx context.Context) (map[string]int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListActiveSystemDesignDriftCounts")
	rows, err := documentRows(ctx, s.db, `SELECT system_design_id,COUNT(*) FROM repository_drift WHERE workspace_id=? AND resolved_at IS NULL AND system_design_id IS NOT NULL GROUP BY system_design_id`, documentWorkspace(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var id string
		var n int
		if err = rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}
