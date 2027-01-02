package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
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
	document.Workspace, document.CurrentVersion = workspace(ctx), 0
	document.CreatedAt, document.UpdatedAt = now, now
	first.Workspace, first.DocumentID, first.Version = workspace(ctx), document.ID, 1
	first.Confirmed, first.ConfirmedBy, first.ConfirmedAt, first.CreatedAt = false, "", time.Time{}, now
	first.DismissalNote = ""
	first.Dismissed, first.DismissedBy, first.DismissedAt = false, "", time.Time{}
	governs, _ := json.Marshal(first.Governs)
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockArchiveAndDecisionsTx(ctx, tx); err != nil {
			return err
		}
		draft, reopening, err := lockDraftIdentityTx(ctx, tx, "system_designs", "id", document.ID)
		if err != nil {
			return err
		}
		if reopening && !draft.dismissed {
			return store.ErrSystemDesignIDConflict
		}
		if reopening {
			if err := reopenDraftTx(ctx, tx, "system_designs", document.ID, document.Title, document.Slug, now); err != nil {
				return err
			}
			document.CreatedAt = draft.createdAt
			if _, err := tx.Exec(ctx, `UPDATE system_designs SET category=$3 WHERE workspace_id=$1 AND id=$2`, workspace(ctx), document.ID, document.Category); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `SELECT coalesce(max(version),0)+1 FROM system_design_versions WHERE workspace_id=$1 AND document_id=$2`, workspace(ctx), document.ID).Scan(&first.Version); err != nil {
				return err
			}
		} else {
			if err := releaseDraftSlugTx(ctx, tx, "system_designs", document.Slug, document.ID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO system_designs (workspace_id,id,slug,title,category,current_version,created_at,updated_at) VALUES ($1,$2,$3,$4,$5,NULL,$6,$6)`, workspace(ctx), document.ID, document.Slug, document.Title, document.Category, now); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO system_design_versions (workspace_id,document_id,version,content,governs,origin,origin_session_id,origin_task_id,created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`, workspace(ctx), document.ID, first.Version, first.Content, governs, string(first.Origin), nullString(first.OriginSessionID), nullString(first.OriginTaskID), now); err != nil {
			return err
		}
		if !reopening {
			if err := insertWorkspaceEvent(ctx, q, core.Event{Kind: "system_design.created", Payload: core.JSONPayload(map[string]any{"workspace_id": workspace(ctx), "document_id": document.ID, "title": document.Title, "category": document.Category})}); err != nil {
				return err
			}
		}
		return insertSystemDesignProposalEvent(ctx, q, first)
	})
	if err != nil {
		// inTx translates both unique constraints to their sentinels; name
		// the conflicting ID or slug.
		switch {
		case err == store.ErrSystemDesignIDConflict:
			return core.SystemDesign{}, core.SystemDesignVersion{}, fmt.Errorf("%w: %s", store.ErrSystemDesignIDConflict, document.ID)
		case err == store.ErrSystemDesignSlugConflict:
			return core.SystemDesign{}, core.SystemDesignVersion{}, fmt.Errorf("%w: %s", store.ErrSystemDesignSlugConflict, document.Slug)
		}
	}
	return document, first, err
}

func (s *Store) GetSystemDesign(ctx context.Context, id string) (core.SystemDesign, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetSystemDesign")
	item := core.SystemDesign{Workspace: workspace(ctx), ID: id}
	var current *int
	var archivedAt *time.Time
	err := s.boundary.QueryRow(ctx, `SELECT slug,title,category,current_version,archived_at,archived_by,archive_reason,archive_note,superseded_by,created_at,updated_at FROM system_designs WHERE workspace_id=$1 AND id=$2`, workspace(ctx), id).Scan(&item.Slug, &item.Title, &item.Category, &current, &archivedAt, &item.ArchivedBy, &item.ArchiveReason, &item.ArchiveNote, &item.SupersededBy, &item.CreatedAt, &item.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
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
	rows, err := s.boundary.Query(ctx, systemDesignSelect+` WHERE workspace_id=$1 AND ($2 OR archived_at IS NULL) ORDER BY category,title,id`, workspace(ctx), includeArchived)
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
		where: ` WHERE workspace_id=$1 AND ($2 OR archived_at IS NULL)`, order: `category,title,id`,
		args: []any{workspace(ctx), includeArchived},
	}, func(rows pgx.Rows) (core.SystemDesign, error) { return scanSystemDesign(rows, "") })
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
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockArchiveAndDecisionsTx(ctx, tx); err != nil {
			return err
		}
		var current *int
		var archivedAt *time.Time
		var storedSupersedingIDs []string
		var archiveReason string
		if err := tx.QueryRow(ctx, `SELECT current_version,archived_at,superseded_by,archive_reason FROM system_designs WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), id).Scan(&current, &archivedAt, &storedSupersedingIDs, &archiveReason); err != nil {
			return notFound(err, "system design %s", id)
		}
		if !archived && archiveReason == core.ArchiveReasonOnlyProposalDismissed {
			return &store.DocumentRestoreConflict{DocumentID: id}
		}
		if (archivedAt != nil) == archived {
			if archived {
				return applyArchiveEffectsTx(ctx, tx, q, core.DecisionSweepTierSystemDesign, id, time.Now().UTC())
			}
			return nil
		}
		accepted := append([]string{}, storedSupersedingIDs...)
		if archived {
			var err error
			accepted, err = validateSupersededByTx(ctx, tx, workspace(ctx), id, supersededBy)
			if err != nil {
				return err
			}
		}
		now := time.Now().UTC()
		if archived {
			if _, err := tx.Exec(ctx, `UPDATE system_designs SET archived_at=$3,archived_by=$4,superseded_by=$5,updated_at=$3 WHERE workspace_id=$1 AND id=$2`, workspace(ctx), id, now, actor, accepted); err != nil {
				return err
			}
		} else if _, err := tx.Exec(ctx, `UPDATE system_designs SET archived_at=NULL,archived_by='',archive_reason='',archive_note='',superseded_by='{}',updated_at=$3 WHERE workspace_id=$1 AND id=$2`, workspace(ctx), id, now); err != nil {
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
		payload := map[string]any{"workspace_id": workspace(ctx), "document_id": id, "version": version, "actor": actor, "at": now, "superseded_by": accepted}
		if err := insertWorkspaceEvent(ctx, q, core.Event{Kind: kind, Payload: core.JSONPayload(payload)}); err != nil {
			return err
		}
		if archived {
			return applyArchiveEffectsTx(ctx, tx, q, core.DecisionSweepTierSystemDesign, id, now)
		}
		return recheckRestoredDocumentSweepsTx(ctx, tx, q, core.DecisionSweepTierSystemDesign, id, version)
	})
}

func (s *Store) ProposeSystemDesignVersion(ctx context.Context, version core.SystemDesignVersion) (core.SystemDesignVersion, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ProposeSystemDesignVersion")
	if err := core.NormalizeSystemDesignVersion(&version); err != nil {
		return version, err
	}
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var latest int
		if err := lockArchiveAndDecisionsTx(ctx, tx); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT 1 FROM system_designs WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), version.DocumentID).Scan(new(int)); err != nil {
			return notFound(err, "system design %s", version.DocumentID)
		}
		if archived, archiveErr := documentArchivedTx(ctx, tx, "system_designs", workspace(ctx), version.DocumentID); archiveErr != nil {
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
			if err := reopenDraftTx(ctx, tx, "system_designs", draft.id, title, slug, time.Now().UTC()); err != nil {
				return err
			}
		}
		if version.Origin == core.SystemDesignOriginImplementation {
			rows, queryErr := tx.Query(ctx, systemDesignVersionSelect+` WHERE workspace_id=$1 AND document_id=$2 AND origin=$3 AND origin_task_id=$4 AND NOT confirmed AND NOT dismissed ORDER BY version`, workspace(ctx), version.DocumentID, string(version.Origin), version.OriginTaskID)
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
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(version),0) FROM system_design_versions WHERE workspace_id=$1 AND document_id=$2`, workspace(ctx), version.DocumentID).Scan(&latest); err != nil {
			return err
		}
		version.Workspace, version.Version, version.Confirmed = workspace(ctx), latest+1, false
		version.ConfirmedBy, version.ConfirmedAt, version.CreatedAt = "", time.Time{}, time.Now().UTC()
		version.DismissalNote = ""
		version.Dismissed, version.DismissedBy, version.DismissedAt = false, "", time.Time{}
		governs, _ := json.Marshal(version.Governs)
		if _, err := tx.Exec(ctx, `INSERT INTO system_design_versions (workspace_id,document_id,version,content,governs,origin,origin_session_id,origin_task_id,created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`, workspace(ctx), version.DocumentID, version.Version, version.Content, governs, string(version.Origin), nullString(version.OriginSessionID), nullString(version.OriginTaskID), version.CreatedAt); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE system_designs SET updated_at=$3 WHERE workspace_id=$1 AND id=$2`, workspace(ctx), version.DocumentID, version.CreatedAt); err != nil {
			return err
		}
		return insertSystemDesignProposalEvent(ctx, q, version)
	})
	return version, err
}

func insertSystemDesignProposalEvent(ctx context.Context, q *db.Queries, version core.SystemDesignVersion) error {
	return insertWorkspaceEvent(ctx, q, core.Event{Kind: "system_design.version_proposed", Payload: core.JSONPayload(map[string]any{"workspace_id": workspace(ctx), "document_id": version.DocumentID, "version": version.Version, "origin": version.Origin, "origin_session_id": version.OriginSessionID, "origin_task_id": version.OriginTaskID, "governs": version.Governs})})
}

func (s *Store) ConfirmSystemDesignVersion(ctx context.Context, documentID string, version int, expectedCurrentVersion ...int) (core.SystemDesign, core.SystemDesignVersion, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ConfirmSystemDesignVersion")
	var document core.SystemDesign
	var confirmed core.SystemDesignVersion
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var current *int
		// The previous title is read under the same row lock as the current
		// version (req-document-operating-surfaces AC-6.1).
		var previousTitle string
		if err := tx.QueryRow(ctx, `SELECT current_version, title FROM system_designs WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), documentID).Scan(&current, &previousTitle); err != nil {
			return notFound(err, "system design %s", documentID)
		}
		if archived, archiveErr := documentArchivedTx(ctx, tx, "system_designs", workspace(ctx), documentID); archiveErr != nil {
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
		confirmed, err = scanSystemDesignVersion(tx.QueryRow(ctx, systemDesignVersionSelect+` WHERE workspace_id=$1 AND document_id=$2 AND version=$3`, workspace(ctx), documentID, version), documentID, version)
		if err != nil {
			return err
		}
		if confirmed.Confirmed && currentVersion == version {
			document, err = scanSystemDesign(tx.QueryRow(ctx, systemDesignSelect+` WHERE workspace_id=$1 AND id=$2`, workspace(ctx), documentID), documentID)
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
		dismissedRows, dismissErr := tx.Query(ctx, `UPDATE system_design_versions SET dismissed=true,dismissed_by=$4,dismissed_at=$5,dismissal_note=NULLIF($6,'') WHERE workspace_id=$1 AND document_id=$2 AND version<$3 AND confirmed=false AND dismissed=false RETURNING version`, workspace(ctx), documentID, version, actor.ID, now, store.DocumentDismissalNote(ctx))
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
		if _, err = tx.Exec(ctx, `UPDATE system_design_versions SET confirmed=true,confirmed_by=$4,confirmed_at=$5 WHERE workspace_id=$1 AND document_id=$2 AND version=$3`, workspace(ctx), documentID, version, actor.ID, now); err != nil {
			return err
		}
		title, renamed := core.ConfirmedDocumentTitle(previousTitle, confirmed.Content)
		if _, err = tx.Exec(ctx, `UPDATE system_designs SET current_version=$3,title=$5,updated_at=$4 WHERE workspace_id=$1 AND id=$2`, workspace(ctx), documentID, version, now, title); err != nil {
			return err
		}
		confirmed.Confirmed, confirmed.ConfirmedBy, confirmed.ConfirmedAt = true, actor.ID, now
		document, err = scanSystemDesign(tx.QueryRow(ctx, systemDesignSelect+` WHERE workspace_id=$1 AND id=$2`, workspace(ctx), documentID), documentID)
		if err != nil {
			return err
		}
		for _, dismissedVersion := range dismissed {
			if err = insertWorkspaceEvent(ctx, q, core.Event{Kind: "system_design.version_dismissed", Payload: core.JSONPayload(store.DocumentDismissalEventPayload(ctx, map[string]any{"workspace_id": workspace(ctx), "document_id": documentID, "version": dismissedVersion, "dismissed_by": actor.ID, "confirmed_version": version}))}); err != nil {
				return err
			}
		}
		cited, citedErr := citedDecisionIDsTx(ctx, tx, confirmed.Content)
		if citedErr != nil {
			return citedErr
		}
		if err = insertWorkspaceEvent(ctx, q, core.Event{Kind: "system_design.version_confirmed", Payload: core.JSONPayload(map[string]any{"workspace_id": workspace(ctx), "document_id": documentID, "version": version, "supersedes_version": currentVersion, "confirmed_by": actor.ID, "origin": confirmed.Origin, "origin_session_id": confirmed.OriginSessionID, "origin_task_id": confirmed.OriginTaskID, "governs": confirmed.Governs, "cited_decision_ids": cited})}); err != nil {
			return err
		}
		if renamed {
			if err = insertWorkspaceEvent(ctx, q, core.Event{Kind: store.SystemDesignTitleChangedEvent, Payload: core.JSONPayload(store.SystemDesignTitleChangedPayload(workspace(ctx), documentID, previousTitle, title, version, actor.ID))}); err != nil {
				return err
			}
		}
		if err = recomputeDecisionSweepsForDocumentTx(ctx, tx, q, core.DecisionSweepTierSystemDesign, documentID, confirmed.Content); err != nil {
			return err
		}
		if err = reconcileConfirmedSystemDesignDriftTx(ctx, tx, q, documentID, version, now); err != nil {

			return err
		}
		return activatePendingTaskContextTx(ctx, tx, q, workspace(ctx), documentID, version, true)
	})
	return document, confirmed, err
}

func (s *Store) DismissSystemDesignVersion(ctx context.Context, documentID string, version int) (core.SystemDesign, core.SystemDesignVersion, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "DismissSystemDesignVersion")
	var (
		document  core.SystemDesign
		dismissed core.SystemDesignVersion
	)
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var err error
		document, dismissed, err = dismissSystemDesignVersionTx(ctx, tx, q, documentID, version)
		return err
	})
	return document, dismissed, err
}

func dismissSystemDesignVersionTx(ctx context.Context, tx pgx.Tx, q *db.Queries, documentID string, version int) (core.SystemDesign, core.SystemDesignVersion, error) {
	var document core.SystemDesign
	var dismissed core.SystemDesignVersion
	err := func() error {
		var current *int
		if err := tx.QueryRow(ctx, `SELECT current_version FROM system_designs
			WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), documentID).Scan(&current); err != nil {
			return notFound(err, "system design %s", documentID)
		}
		currentVersion := 0
		if current != nil {
			currentVersion = *current
		}
		var err error
		dismissed, err = scanSystemDesignVersion(tx.QueryRow(ctx, systemDesignVersionSelect+
			` WHERE workspace_id=$1 AND document_id=$2 AND version=$3`, workspace(ctx), documentID, version), documentID, version)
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
		if _, err = tx.Exec(ctx, `UPDATE system_design_versions
			SET dismissed=true,dismissed_by=$4,dismissed_at=$5,dismissal_note=NULLIF($6,'')
			WHERE workspace_id=$1 AND document_id=$2 AND version=$3`,
			workspace(ctx), documentID, version, actor.ID, now, store.DocumentDismissalNote(ctx)); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE system_designs SET updated_at=$3
			WHERE workspace_id=$1 AND id=$2`, workspace(ctx), documentID, now); err != nil {
			return err
		}
		dismissed.DismissalNote = store.DocumentDismissalNote(ctx)
		dismissed.Dismissed, dismissed.DismissedBy, dismissed.DismissedAt = true, actor.ID, now

		if err = insertWorkspaceEvent(ctx, q, core.Event{Kind: "system_design.version_dismissed", Payload: core.JSONPayload(store.DocumentDismissalEventPayload(ctx, map[string]any{
			"workspace_id": workspace(ctx), "document_id": documentID, "version": version, "dismissed_by": actor.ID,
		}))}); err != nil {
			return err
		}
		if _, err = archiveDismissedDocumentTx(ctx, tx, q, "system_design", documentID, now); err != nil {
			return err
		}
		document, err = scanSystemDesign(tx.QueryRow(ctx, systemDesignSelect+` WHERE workspace_id=$1 AND id=$2`, workspace(ctx), documentID), documentID)
		return err
	}()
	return document, dismissed, err
}

func reconcileConfirmedSystemDesignDriftTx(ctx context.Context, tx pgx.Tx, q *db.Queries, documentID string, version int, resolvedAt time.Time) error {
	rows, err := tx.Query(ctx, `UPDATE repository_drift
		SET resolved_at=$4,outcome='design_document_updated'
		WHERE workspace_id=$1 AND system_design_id=$2 AND kind='lineaged_merge'
		  AND system_design_version<$3 AND resolved_at IS NULL
		RETURNING id,task_id`, workspace(ctx), documentID, version, resolvedAt)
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
		payload := core.JSONPayload(map[string]any{
			"drift_id": drift.id, "outcome": "design_document_updated", "resolved_at": resolvedAt,
			"document_id": documentID, "confirmed_version": version,
		})
		if err = insertEvent(ctx, q, core.Event{TaskID: drift.taskID, Kind: "monitor.drift_reconciled", At: resolvedAt, Payload: payload}); err != nil {
			return err
		}
		if err = insertWorkspaceEvent(ctx, q, core.Event{Kind: "system_design.drift_resolved", At: resolvedAt, Payload: core.JSONPayload(map[string]any{
			"workspace_id": workspace(ctx), "document_id": documentID, "drift_id": drift.id,
			"outcome": "design_document_updated", "resolved_at": resolvedAt, "confirmed_version": version,
		})}); err != nil {
			return err
		}
	}
	return nil
}

func closeOpenSystemDesignDriftTx(ctx context.Context, tx pgx.Tx, q *db.Queries, documentID string, resolvedAt time.Time) error {
	rows, err := tx.Query(ctx, `UPDATE repository_drift
		SET resolved_at=$3,outcome='document_archived'
		WHERE workspace_id=$1 AND system_design_id=$2 AND resolved_at IS NULL
		RETURNING id,task_id`, workspace(ctx), documentID, resolvedAt)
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
		payload := core.JSONPayload(map[string]any{
			"drift_id": drift.id, "outcome": "document_archived", "resolved_at": resolvedAt,
			"document_id": documentID,
		})
		if err = insertEvent(ctx, q, core.Event{TaskID: drift.taskID, Kind: "monitor.drift_reconciled", At: resolvedAt, Payload: payload}); err != nil {
			return err
		}
		if err = insertWorkspaceEvent(ctx, q, core.Event{Kind: "system_design.drift_resolved", At: resolvedAt, Payload: core.JSONPayload(map[string]any{
			"workspace_id": workspace(ctx), "document_id": documentID, "drift_id": drift.id,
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
func closeOpenRequirementDriftTx(ctx context.Context, tx pgx.Tx, q *db.Queries, requirementID string, resolvedAt time.Time) error {
	rows, err := tx.Query(ctx, `UPDATE repository_drift
		SET resolved_at=$3,outcome='document_archived'
		WHERE workspace_id=$1 AND requirement_id=$2 AND resolved_at IS NULL
		RETURNING id,task_id,COALESCE(system_design_id,'')`, workspace(ctx), requirementID, resolvedAt)
	if err != nil {
		return err
	}
	type closedDrift struct{ id, taskID, designID string }
	var closed []closedDrift
	for rows.Next() {
		var drift closedDrift
		if err = rows.Scan(&drift.id, &drift.taskID, &drift.designID); err != nil {
			rows.Close()
			return err
		}
		closed = append(closed, drift)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, drift := range closed {
		if err = insertEvent(ctx, q, core.Event{TaskID: drift.taskID, Kind: "monitor.drift_reconciled", At: resolvedAt, Payload: core.JSONPayload(map[string]any{
			"drift_id": drift.id, "outcome": "document_archived", "resolved_at": resolvedAt,
			"requirement_id": requirementID,
		})}); err != nil {
			return err
		}
		if drift.designID == "" {
			continue
		}
		if err = insertWorkspaceEvent(ctx, q, core.Event{Kind: "system_design.drift_resolved", At: resolvedAt, Payload: core.JSONPayload(map[string]any{
			"workspace_id": workspace(ctx), "document_id": drift.designID, "drift_id": drift.id,
			"outcome": "document_archived", "resolved_at": resolvedAt,
		})}); err != nil {
			return err
		}
	}
	return nil
}

// clearArchivedDecisionSweepsTx clears the open flags of one archived document.
// An archived document governs nothing, so nobody has to answer them. Dismissed
// and cleared flags keep their recorded state.
func clearArchivedDecisionSweepsTx(ctx context.Context, tx pgx.Tx, q *db.Queries, tier, documentID string, resolvedAt time.Time) error {
	cleared, err := tx.Query(ctx, `UPDATE decision_supersession_sweeps s
		SET status='auto_cleared',resolved_by=$4,resolved_at=$5
		WHERE s.workspace_id=$1 AND s.document_tier=$2 AND s.document_id=$3 AND s.status='open'
		RETURNING `+decisionSweepReturning,
		workspace(ctx), tier, documentID, store.ActorFromContext(ctx).ID, resolvedAt)
	if err != nil {
		return err
	}
	return appendDecisionSweepEvents(ctx, cleared, q, "decision.supersession_sweep_auto_cleared")
}

// applyArchiveEffectsTx clears the open flags and closes the open drift of one
// archived document that the transaction has locked. Every archive path and the
// start-up repair call it, so they all leave the same state and events. It
// changes only open rows, so a repeat with nothing open writes nothing.
func applyArchiveEffectsTx(ctx context.Context, tx pgx.Tx, q *db.Queries, tier, documentID string, now time.Time) error {
	if err := clearArchivedDecisionSweepsTx(ctx, tx, q, tier, documentID, now); err != nil {
		return err
	}
	if tier == core.DecisionSweepTierRequirement {
		return closeOpenRequirementDriftTx(ctx, tx, q, documentID, now)
	}
	return closeOpenSystemDesignDriftTx(ctx, tx, q, documentID, now)
}

// recheckRestoredDocumentSweepsTx checks a restored document's confirmed text
// against every confirmed replacing decision. That includes a decision
// confirmed during the archive, whose own scan skipped the document. A document
// with no confirmed version has no text that counts, so it gets no flag.
func recheckRestoredDocumentSweepsTx(ctx context.Context, tx pgx.Tx, q *db.Queries, tier, documentID string, version int) error {
	if version <= 0 {
		return nil
	}
	query := `SELECT content FROM requirement_versions WHERE workspace_id=$1 AND requirement_id=$2 AND version=$3 AND confirmed`
	if tier == core.DecisionSweepTierSystemDesign {
		query = `SELECT content FROM system_design_versions WHERE workspace_id=$1 AND document_id=$2 AND version=$3 AND confirmed`
	}
	var content string
	if err := tx.QueryRow(ctx, query, workspace(ctx), documentID, version).Scan(&content); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%s %s current version %d is not confirmed", tier, documentID, version)
		}
		return err
	}
	return recomputeDecisionSweepsForDocumentTx(ctx, tx, q, tier, documentID, content)
}

// lockArchiveAndDecisionsTx puts a person's archive or restore, the start-up
// repair and a decision's confirmation in one order for the workspace. Without
// it, a decision confirmed beside a restore could miss the document while the
// restore misses the decision, and no flag would open. A creation or proposal
// takes it too, because a draft that it reopens can lock a second document for
// its slug, and two of them could then wait for each other. It is the first
// statement of its transaction, so every later read sees what an earlier holder
// committed.
func lockArchiveAndDecisionsTx(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('conveyor:document-archive:' || $1, 0))`, workspace(ctx))
	return err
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
// nothing to repair takes no lock and writes nothing. Requirements come first,
// so drift that names both an archived requirement and an archived design closes
// under the requirement.
func (s *Store) archivedDocumentsToRepair(ctx context.Context) ([]archivedDocumentRef, error) {
	rows, err := s.boundary.Query(ctx, `
SELECT 'requirement' AS tier,r.id AS id FROM requirements r
  JOIN decision_supersession_sweeps s ON s.workspace_id=r.workspace_id AND s.document_id=r.id
  WHERE r.workspace_id=$1 AND r.archived_at IS NOT NULL AND s.document_tier='requirement' AND s.status='open'
UNION
SELECT 'requirement',r.id FROM requirements r
  JOIN repository_drift f ON f.workspace_id=r.workspace_id AND f.requirement_id=r.id
  WHERE r.workspace_id=$1 AND r.archived_at IS NOT NULL AND f.resolved_at IS NULL
UNION
SELECT 'system_design',d.id FROM system_designs d
  JOIN decision_supersession_sweeps s ON s.workspace_id=d.workspace_id AND s.document_id=d.id
  WHERE d.workspace_id=$1 AND d.archived_at IS NOT NULL AND s.document_tier='system_design' AND s.status='open'
UNION
SELECT 'system_design',d.id FROM system_designs d
  JOIN repository_drift f ON f.workspace_id=d.workspace_id AND f.system_design_id=d.id
  WHERE d.workspace_id=$1 AND d.archived_at IS NOT NULL AND f.resolved_at IS NULL
ORDER BY tier,id`, workspace(ctx))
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
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockArchiveAndDecisionsTx(ctx, tx); err != nil {
			return err
		}
		archived := make([]archivedDocumentRef, 0, len(refs))
		for _, ref := range refs {
			table := "requirements"
			if ref.tier == core.DecisionSweepTierSystemDesign {
				table = "system_designs"
			}
			var still bool
			if err := tx.QueryRow(ctx, "SELECT archived_at IS NOT NULL FROM "+table+" WHERE workspace_id=$1 AND id=$2 FOR UPDATE", workspace(ctx), ref.id).Scan(&still); err != nil {
				return notFound(err, "%s %s", ref.tier, ref.id)
			}
			if still {
				archived = append(archived, ref)
			}
		}
		now := time.Now().UTC()
		for _, ref := range archived {
			if err := applyArchiveEffectsTx(ctx, tx, q, ref.tier, ref.id, now); err != nil {
				return err
			}
		}
		return nil
	})
}

const systemDesignSelect = `SELECT workspace_id,id,slug,title,category,current_version,archived_at,archived_by,archive_reason,archive_note,superseded_by,created_at,updated_at FROM system_designs`
const systemDesignVersionSelect = `SELECT workspace_id,document_id,version,content,governs,origin,coalesce(origin_session_id,''),coalesce(origin_task_id,''),confirmed,coalesce(confirmed_by,''),confirmed_at,dismissed,coalesce(dismissed_by,''),dismissed_at,created_at,COALESCE(dismissal_note,'') FROM system_design_versions`

func scanSystemDesign(row pgx.Row, id string) (core.SystemDesign, error) {
	var item core.SystemDesign
	var current *int
	var archivedAt *time.Time
	err := row.Scan(&item.Workspace, &item.ID, &item.Slug, &item.Title, &item.Category, &current, &archivedAt, &item.ArchivedBy, &item.ArchiveReason, &item.ArchiveNote, &item.SupersededBy, &item.CreatedAt, &item.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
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
func scanSystemDesignVersion(row pgx.Row, id string, version int) (core.SystemDesignVersion, error) {
	var item core.SystemDesignVersion
	var raw []byte
	var origin string
	var confirmedAt *time.Time
	var dismissedAt *time.Time
	err := row.Scan(&item.Workspace, &item.DocumentID, &item.Version, &item.Content, &raw, &origin, &item.OriginSessionID, &item.OriginTaskID, &item.Confirmed, &item.ConfirmedBy, &confirmedAt, &item.Dismissed, &item.DismissedBy, &dismissedAt, &item.CreatedAt, &item.DismissalNote)
	if errors.Is(err, pgx.ErrNoRows) {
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
func documentArchivedTx(ctx context.Context, tx pgx.Tx, table, workspaceID, id string) (bool, error) {
	if table != "requirements" && table != "system_designs" {
		return false, fmt.Errorf("unsupported archival table %q", table)
	}
	columnExists, err := archivalColumnExistsTx(ctx, tx, table)
	if err != nil || !columnExists {
		return false, err
	}
	var archivedAt *time.Time
	err = tx.QueryRow(ctx, fmt.Sprintf(`SELECT archived_at FROM %s WHERE workspace_id=$1 AND id=$2`, table), workspaceID, id).Scan(&archivedAt)
	return archivedAt != nil, err
}

// validateSupersededByTx locks replacement authority while the
// archive transition commits (req-document-archive REQ-1/AC-1.7).
func validateSupersededByTx(ctx context.Context, tx pgx.Tx, workspaceID, targetID string, ids []string) ([]string, error) {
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
			err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT current_version,archived_at FROM %s WHERE workspace_id=$1 AND id=$2 FOR SHARE`, table), workspaceID, candidate).Scan(&current, &archivedAt)
			if errors.Is(err, pgx.ErrNoRows) {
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

func archivalColumnExistsTx(ctx context.Context, tx pgx.Tx, table string) (bool, error) {
	var columnExists bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM information_schema.columns
		WHERE table_schema=current_schema() AND table_name=$1 AND column_name='archived_at'
	)`, table).Scan(&columnExists)
	return columnExists, err
}

func (s *Store) GetSystemDesignVersion(ctx context.Context, id string, version int) (core.SystemDesignVersion, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetSystemDesignVersion")
	return scanSystemDesignVersion(s.boundary.QueryRow(ctx, systemDesignVersionSelect+` WHERE workspace_id=$1 AND document_id=$2 AND version=$3`, workspace(ctx), id, version), id, version)
}
func (s *Store) ListSystemDesignVersions(ctx context.Context, id string) ([]core.SystemDesignVersion, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListSystemDesignVersions")
	rows, err := s.boundary.Query(ctx, systemDesignVersionSelect+` WHERE workspace_id=$1 AND document_id=$2 ORDER BY version`, workspace(ctx), id)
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
		where: ` WHERE workspace_id=$1 AND document_id=$2`, order: `version`,
		args: []any{workspace(ctx), documentID},
	}, func(rows pgx.Rows) (core.SystemDesignVersion, error) {
		return scanSystemDesignVersion(rows, documentID, 0)
	})
}

func (s *Store) ListGovernanceDesigns(ctx context.Context, repository string) ([]core.GovernanceDesignContext, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListGovernanceDesigns")
	// One statement selects the governing designs with their content.
	// Repository identity and a non-empty path list are tested on one scope
	// element, so another repository's paths cannot admit a document that
	// governs no path here (req-task-authority-boundary REQ-5). The column is
	// checked to hold an array, and the element tests never raise on another
	// shape, so a design whose governs value does not decode fails this read
	// only when one of its scope elements governs paths in this repository.
	rows, err := s.boundary.Query(ctx, `SELECT d.id,d.title,d.category,v.version,v.content,v.governs
		FROM system_designs d JOIN system_design_versions v
		  ON v.workspace_id=d.workspace_id AND v.document_id=d.id AND v.version=d.current_version
		WHERE d.workspace_id=$1 AND d.archived_at IS NULL AND EXISTS (
			SELECT 1 FROM jsonb_array_elements(v.governs) AS governed_scope
			WHERE jsonb_typeof(governed_scope)='object' AND governed_scope->>'repository'=$2
			  AND jsonb_typeof(governed_scope->'paths')='array' AND governed_scope->'paths'<>'[]'::jsonb
		) ORDER BY d.id`, workspace(ctx), repository)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]core.GovernanceDesignContext, 0)
	for rows.Next() {
		var item core.GovernanceDesignContext
		var governs []byte
		if err = rows.Scan(&item.ID, &item.Title, &item.Category, &item.Version, &item.Content, &governs); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(governs, &item.Governs); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// systemDesignVersionSummarySelect reads the listed current version and every
// pending version of the requested designs in version order. q pairs each
// requested ID with the current version its listed row named. Any other
// version is not selected.
const systemDesignVersionSummarySelect = `SELECT v.workspace_id,v.document_id,v.version,v.content,v.governs,v.origin,coalesce(v.origin_session_id,''),coalesce(v.origin_task_id,''),v.confirmed,coalesce(v.confirmed_by,''),v.confirmed_at,v.dismissed,coalesce(v.dismissed_by,''),v.dismissed_at,v.created_at,COALESCE(v.dismissal_note,'')
FROM unnest($2::text[],$3::integer[]) AS q(id,current_version)
JOIN system_designs d ON d.workspace_id=$1 AND d.id=q.id
JOIN system_design_versions v ON v.workspace_id=d.workspace_id AND v.document_id=d.id`

// ListSystemDesignVersionSummaries reads each requested design's listed
// current version and pending versions in one set query, with their content.
// The current version is the one each listed row named, so a confirmation
// after the row read cannot drop the listed current version
// (component-persistence; component-document-corpus).
func (s *Store) ListSystemDesignVersionSummaries(ctx context.Context, selections []store.DocumentVersionSelection) (map[string][]core.SystemDesignVersion, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListSystemDesignVersionSummaries")
	out := map[string][]core.SystemDesignVersion{}
	selected := store.UniqueDocumentVersionSelections(selections)
	if len(selected) == 0 {
		return out, nil
	}
	ids, versions := make([]string, len(selected)), make([]int32, len(selected))
	for i, selection := range selected {
		ids[i], versions[i] = selection.ID, int32(selection.CurrentVersion)
	}
	rows, err := s.boundary.Query(ctx, systemDesignVersionSummarySelect+
		` WHERE v.version=q.current_version OR (NOT v.confirmed AND NOT v.dismissed)
		ORDER BY v.document_id,v.version`, workspace(ctx), ids, versions)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		item, scanErr := scanSystemDesignVersion(rows, "", 0)
		if scanErr != nil {
			return nil, scanErr
		}
		out[item.DocumentID] = append(out[item.DocumentID], item)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
func (s *Store) ListSystemDesignEvents(ctx context.Context, id string) ([]core.Event, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListSystemDesignEvents")
	rows, err := s.boundary.Query(ctx, `SELECT id,task_id,job_id,kind,actor_id,actor_role,payload_json,at,workspace_id FROM events WHERE workspace_id=$1 AND kind LIKE 'system_design.%' AND payload_json->>'document_id'=$2 ORDER BY at,id`, workspace(ctx), id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.Event{}
	for rows.Next() {
		var row db.Event
		if err = rows.Scan(&row.ID, &row.TaskID, &row.JobID, &row.Kind, &row.ActorID, &row.ActorRole, &row.PayloadJson, &row.At, &row.WorkspaceID); err != nil {
			return nil, err
		}
		out = append(out, eventFromDB(row))
	}
	return out, rows.Err()
}

func (s *Store) RecordSystemDesignConsulted(ctx context.Context, documentID string, version int, sessionID, workOrderID string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordSystemDesignConsulted")
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM system_design_versions WHERE workspace_id=$1 AND document_id=$2 AND version=$3)
			AND CASE WHEN $5 <> '' THEN EXISTS(SELECT 1 FROM work_orders WHERE workspace_id=$1 AND id=$5)
			ELSE EXISTS(SELECT 1 FROM planning_sessions WHERE workspace_id=$1 AND id=$4) END`,
			workspace(ctx), documentID, version, sessionID, workOrderID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: system design consultation target", store.ErrNotFound)
		}
		if workOrderID != "" {
			// One read key records once across concurrent calls and service
			// instances: the work-order row serializes the check and the write.
			// Planning-session and delivery_no_revision records carry no work
			// order and never match (req-design-delivery REQ-5).
			var locked string
			if err := tx.QueryRow(ctx, `SELECT id FROM work_orders WHERE workspace_id=$1 AND id=$2 FOR NO KEY UPDATE`, workspace(ctx), workOrderID).Scan(&locked); err != nil {
				return notFound(err, "work order %s", workOrderID)
			}
			// The LIKE predicate selects events_system_design_document_idx.
			var consulted bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE workspace_id=$1
				AND kind LIKE 'system_design.%' AND kind='system_design.consulted' AND payload_json->>'document_id'=$2
				AND payload_json->>'version'=$3 AND payload_json->>'session_id'=$4 AND payload_json->>'work_order_id'=$5)`,
				workspace(ctx), documentID, strconv.Itoa(version), sessionID, workOrderID).Scan(&consulted); err != nil {
				return err
			}
			if consulted {
				return nil
			}
		}
		return insertWorkspaceEvent(ctx, q, core.Event{Kind: "system_design.consulted", Payload: core.JSONPayload(map[string]any{
			"workspace_id": workspace(ctx), "document_id": documentID, "version": version,
			"session_id": sessionID, "work_order_id": workOrderID,
		})})
	})
}

func (s *Store) ProposeDecision(ctx context.Context, decision core.Decision) (core.Decision, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ProposeDecision")
	decision, err := store.PrepareProposedDecision(decision)
	if err != nil {
		return decision, err
	}
	if err = store.CheckDecisionRepositories(ctx, s, decision); err != nil {
		return decision, err
	}
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if decision.ID == "" {
			id, err := nextDecisionIDTx(ctx, tx)
			if err != nil {
				return err
			}
			decision.ID = id
		} else {
			n, _ := strconv.Atoi(strings.TrimPrefix(decision.ID, "DEC-"))
			if _, err := tx.Exec(ctx, `INSERT INTO decision_sequences(workspace_id,high_water_mark) VALUES($1,$2) ON CONFLICT(workspace_id) DO UPDATE SET high_water_mark=greatest(decision_sequences.high_water_mark,excluded.high_water_mark)`, workspace(ctx), n); err != nil {
				return err
			}
		}
		if decision.Supersedes != "" {
			var status string
			if err := tx.QueryRow(ctx, `SELECT status FROM decisions WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), decision.Supersedes).Scan(&status); err != nil {
				return notFound(err, "decision %s", decision.Supersedes)
			}
			if status != string(core.DecisionConfirmed) {
				return fmt.Errorf("%w: decision %s can supersede only a confirmed decision", store.ErrDecisionSupersessionConflict, decision.ID)
			}
		}
		if err := store.CheckDecisionRequirements(&decisionRows{s: s, ctx: ctx, tx: tx, q: q}, decision); err != nil {
			return err
		}
		decision.Workspace, decision.CreatedAt = workspace(ctx), time.Now().UTC()
		if err := insertDecisionTx(ctx, tx, decision); err != nil {
			return err
		}
		return insertWorkspaceEvent(ctx, q, core.Event{Kind: "decision.proposed", Payload: core.JSONPayload(store.DecisionProposedPayload(workspace(ctx), decision))})
	})
	if err != nil {
		switch {
		case err == store.ErrDecisionIDConflict:
			return decision, fmt.Errorf("%w: %s", store.ErrDecisionIDConflict, decision.ID)
		case err == store.ErrDecisionSupersessionConflict:
			return decision, fmt.Errorf("%w: %s", store.ErrDecisionSupersessionConflict, decision.Supersedes)
		}
	}
	return decision.WithDefaults(), err
}

func (s *Store) ConfirmDecision(ctx context.Context, id string) (core.Decision, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ConfirmDecision")
	var decision core.Decision
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		// What a decision replaces never changes, so this read needs no lock.
		var replaced string
		err := tx.QueryRow(ctx, `SELECT coalesce(supersedes,'') FROM decisions WHERE workspace_id=$1 AND id=$2`, workspace(ctx), id).Scan(&replaced)
		if err != nil {
			return notFound(err, "decision %s", id)
		}
		if err = lockDecisionReplacementTx(ctx, tx, replaced); err != nil {
			return err
		}
		err = lockArchiveAndDecisionsTx(ctx, tx)
		if err != nil {
			return err
		}
		decision, err = scanDecision(tx.QueryRow(ctx, decisionSelect+` WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), id), id)
		if err != nil {
			return err
		}
		if decision.Status == core.DecisionConfirmed {
			return nil
		}
		if decision.Status != core.DecisionProposed {
			return fmt.Errorf("%w: decision %s is %s and cannot be confirmed", store.ErrDecisionSupersessionConflict, id, decision.Status)
		}
		if err = store.DecisionConfirmRefusal(decision); err != nil {
			return err
		}
		actor, now := store.ActorFromContext(ctx), time.Now().UTC()
		if decision.Supersedes != "" {
			var predecessorStatus string
			if err = tx.QueryRow(ctx, `SELECT status FROM decisions WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), decision.Supersedes).Scan(&predecessorStatus); err != nil {
				return notFound(err, "decision %s", decision.Supersedes)
			}
			if predecessorStatus != string(core.DecisionConfirmed) {
				return fmt.Errorf("%w: %s is no longer confirmed", store.ErrDecisionSupersessionConflict, decision.Supersedes)
			}
			if _, err = tx.Exec(ctx, `UPDATE decisions SET status='superseded',superseded_by=$3 WHERE workspace_id=$1 AND id=$2 AND status='confirmed'`, workspace(ctx), decision.Supersedes, id); err != nil {
				return err
			}
		}
		if _, err = tx.Exec(ctx, `UPDATE decisions SET status='confirmed',confirmed_by=$3,confirmed_at=$4 WHERE workspace_id=$1 AND id=$2`, workspace(ctx), id, actor.ID, now); err != nil {
			return err
		}
		decision.Status, decision.ConfirmedBy, decision.ConfirmedAt = core.DecisionConfirmed, actor.ID, now
		if err = insertWorkspaceEvent(ctx, q, core.Event{Kind: "decision.confirmed", Payload: core.JSONPayload(map[string]any{"workspace_id": workspace(ctx), "decision_id": id, "confirmed_by": actor.ID, "supersedes": decision.Supersedes})}); err != nil {
			return err
		}
		return recomputeDecisionSupersessionSweepTx(ctx, tx, q, decision)
	})
	if err != nil {
		// Only the translated unique-constraint sentinel itself is the
		// concurrent-supersession race; callback refusals already carry
		// their own message.
		if err == store.ErrDecisionSupersessionConflict {
			return decision, fmt.Errorf("%w: %s", store.ErrDecisionSupersessionConflict, decision.Supersedes)
		}
	}
	if err == nil {
		decision, err = s.GetDecision(ctx, id)
	}
	return decision, err
}

func (s *Store) DismissDecision(ctx context.Context, id string) (core.Decision, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "DismissDecision")
	var decision core.Decision
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var err error
		decision, err = scanDecision(tx.QueryRow(ctx, decisionSelect+` WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), id), id)
		if err != nil {
			return err
		}
		if decision.Status == core.DecisionDismissed {
			return nil
		}
		if decision.Status != core.DecisionProposed {
			return fmt.Errorf("%w: decision %s is %s and cannot be dismissed", store.ErrDecisionSupersessionConflict, id, decision.Status)
		}
		actor, now := store.ActorFromContext(ctx), time.Now().UTC()
		if _, err = tx.Exec(ctx, `UPDATE decisions SET status='dismissed',dismissed_by=$3,dismissed_at=$4 WHERE workspace_id=$1 AND id=$2`, workspace(ctx), id, actor.ID, now); err != nil {
			return err
		}
		decision.Status, decision.DismissedBy, decision.DismissedAt = core.DecisionDismissed, actor.ID, now
		return insertWorkspaceEvent(ctx, q, core.Event{Kind: "decision.dismissed", Payload: core.JSONPayload(map[string]any{"workspace_id": workspace(ctx), "decision_id": id, "dismissed_by": actor.ID, "supersedes": decision.Supersedes})})
	})
	if err == nil {
		decision, err = s.GetDecision(ctx, id)
	}
	return decision, err
}

const decisionSelect = `SELECT workspace_id,id,statement,context,alternatives_rejected,status,origin,coalesce(origin_session_id,''),coalesce(origin_task_id,''),coalesce(supersedes,''),coalesce(confirmed_by,''),confirmed_at,coalesce(dismissed_by,''),dismissed_at,coalesce(superseded_by,''),created_at,kind,summary,requirement_ids,governs,target_state,transition_rules,rollback_plan,author_kind,owner_kind,coalesce(adopted_by,''),adopted_at FROM decisions`

func scanDecision(row pgx.Row, id string) (core.Decision, error) {
	var item core.Decision
	var status, origin string
	var confirmedAt, dismissedAt, adoptedAt *time.Time
	var requirementIDs, governs []byte
	err := row.Scan(&item.Workspace, &item.ID, &item.Statement, &item.Context, &item.AlternativesRejected, &status, &origin, &item.OriginSessionID, &item.OriginTaskID, &item.Supersedes, &item.ConfirmedBy, &confirmedAt, &item.DismissedBy, &dismissedAt, &item.SupersededBy, &item.CreatedAt,
		&item.Kind, &item.Summary, &requirementIDs, &governs, &item.TargetState, &item.TransitionRules, &item.RollbackPlan, &item.AuthorKind, &item.OwnerKind, &item.AdoptedBy, &adoptedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return item, fmt.Errorf("%w: decision %s", store.ErrNotFound, id)
	}
	if err != nil {
		return item, err
	}
	if err = store.DecodeDecisionLinks(&item, requirementIDs, governs); err != nil {
		return item, err
	}
	item.Status, item.Origin = core.DecisionStatus(status), core.DecisionOrigin(origin)
	if confirmedAt != nil {
		item.ConfirmedAt = *confirmedAt
	}
	if dismissedAt != nil {
		item.DismissedAt = *dismissedAt
	}
	if adoptedAt != nil {
		item.AdoptedAt = *adoptedAt
	}
	return item.WithDefaults(), nil
}
func (s *Store) GetDecision(ctx context.Context, id string) (core.Decision, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetDecision")
	item, err := scanDecision(s.boundary.QueryRow(ctx, decisionSelect+` WHERE workspace_id=$1 AND id=$2`, workspace(ctx), id), id)
	if err != nil {
		return item, err
	}
	entries, err := s.listDecisionSupersessionSweeps(ctx, id)
	item.Sweep = decisionSupersessionSweep(entries)
	return item, err
}
func (s *Store) ListDecisions(ctx context.Context) ([]core.Decision, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListDecisions")
	rows, err := s.boundary.Query(ctx, decisionSelect+` WHERE workspace_id=$1 ORDER BY substring(id from 5)::integer`, workspace(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.Decision{}
	for rows.Next() {
		item, scanErr := scanDecision(rows, "")
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, item)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	entries, err := s.listDecisionSupersessionSweeps(ctx, "")
	if err != nil {
		return nil, err
	}
	byDecision := make(map[string][]core.DecisionSupersessionSweepEntry)
	for _, entry := range entries {
		byDecision[entry.DecisionID] = append(byDecision[entry.DecisionID], entry)
	}
	for i := range out {
		out[i].Sweep = decisionSupersessionSweep(byDecision[out[i].ID])
	}
	return out, nil
}

// ListDecisionPage reads one page of ListDecisions, then the supersession
// records of that page's decisions in one statement. An origin task filter
// narrows the count and the page alike, so the total stays exact.
func (s *Store) ListDecisionPage(ctx context.Context, page store.PageQuery, filter store.DecisionPageFilter) ([]core.Decision, int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListDecisionPage")
	where, args := ` WHERE workspace_id=$1`, []any{workspace(ctx)}
	if filter.OriginTaskID != "" {
		where, args = where+` AND origin_task_id=$2`, append(args, filter.OriginTaskID)
	}
	decisions, total, err := readDocumentWindow(ctx, s, page, documentWindow{
		selection: decisionSelect, table: `decisions`,
		where: where, order: `substring(id from 5)::integer,id`,
		args: args,
	}, func(rows pgx.Rows) (core.Decision, error) { return scanDecision(rows, "") })
	if err != nil {
		return nil, 0, err
	}
	ids := make([]string, len(decisions))
	for i := range decisions {
		ids[i] = decisions[i].ID
	}
	entries, err := s.listPageDecisionSweeps(ctx, ids)
	if err != nil {
		return nil, 0, err
	}
	for i := range decisions {
		decisions[i].Sweep = decisionSupersessionSweep(entries[decisions[i].ID])
	}
	return decisions, total, nil
}

// listPageDecisionSweeps reads the supersession records of the named
// decisions, grouped by decision. No ID runs no statement.
func (s *Store) listPageDecisionSweeps(ctx context.Context, decisionIDs []string) (map[string][]core.DecisionSupersessionSweepEntry, error) {
	entries := map[string][]core.DecisionSupersessionSweepEntry{}
	if len(decisionIDs) == 0 {
		return entries, nil
	}
	rows, err := s.boundary.Query(ctx, decisionSupersessionSweepSelect+
		` WHERE workspace_id=$1 AND decision_id=ANY($2::text[]) ORDER BY decision_id,document_tier,document_id`, workspace(ctx), decisionIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		entry, scanErr := scanDecisionSupersessionSweep(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		entries[entry.DecisionID] = append(entries[entry.DecisionID], entry)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return entries, nil
}

const decisionSupersessionSweepSelect = `SELECT decision_id,superseded_decision_id,document_tier,document_id,status,detected_by,detected_at,resolved_by,resolved_at FROM decision_supersession_sweeps`

type decisionSupersessionSweepScanner interface {
	Scan(dest ...any) error
}

func scanDecisionSupersessionSweep(row decisionSupersessionSweepScanner) (core.DecisionSupersessionSweepEntry, error) {
	var entry core.DecisionSupersessionSweepEntry
	var status string
	var resolvedAt *time.Time
	err := row.Scan(&entry.DecisionID, &entry.SupersededDecisionID, &entry.DocumentTier, &entry.DocumentID, &status, &entry.DetectedBy, &entry.DetectedAt, &entry.ResolvedBy, &resolvedAt)
	entry.Status = core.DecisionSupersessionSweepStatus(status)
	if resolvedAt != nil {
		entry.ResolvedAt = *resolvedAt
	}
	return entry, err
}

func (s *Store) listDecisionSupersessionSweeps(ctx context.Context, decisionID string) ([]core.DecisionSupersessionSweepEntry, error) {
	return decisionSupersessionSweepsFrom(ctx, s.queries, decisionID)
}

// readDecisionTx reads the decision as GetDecision serves it, inside tx, so
// the answer of a write is what that write saved.
func readDecisionTx(ctx context.Context, tx pgx.Tx, q *db.Queries, id string) (core.Decision, error) {
	item, err := scanDecision(tx.QueryRow(ctx, decisionSelect+` WHERE workspace_id=$1 AND id=$2`, workspace(ctx), id), id)
	if err != nil {
		return item, err
	}
	entries, err := decisionSupersessionSweepsFrom(ctx, q, id)
	item.Sweep = decisionSupersessionSweep(entries)
	return item, err
}

func decisionSupersessionSweepsFrom(ctx context.Context, q *db.Queries, decisionID string) ([]core.DecisionSupersessionSweepEntry, error) {
	rows, err := q.ListDecisionSupersessionSweeps(ctx, db.ListDecisionSupersessionSweepsParams{WorkspaceID: workspace(ctx), DecisionID: decisionID})
	if err != nil {
		return nil, err
	}
	entries := make([]core.DecisionSupersessionSweepEntry, 0, len(rows))
	for _, row := range rows {
		entry := core.DecisionSupersessionSweepEntry{
			DecisionID: row.DecisionID, SupersededDecisionID: row.SupersededDecisionID,
			DocumentTier: row.DocumentTier, DocumentID: row.DocumentID,
			Status: core.DecisionSupersessionSweepStatus(row.Status), DetectedBy: row.DetectedBy,
			DetectedAt: row.DetectedAt.Time, ResolvedBy: row.ResolvedBy,
		}
		if row.ResolvedAt.Valid {
			entry.ResolvedAt = row.ResolvedAt.Time
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func decisionSupersessionSweep(entries []core.DecisionSupersessionSweepEntry) core.DecisionSupersessionSweep {
	clean := true
	for _, entry := range entries {
		clean = clean && entry.Status != core.DecisionSweepOpen
	}
	if entries == nil {
		entries = []core.DecisionSupersessionSweepEntry{}
	}
	return core.DecisionSupersessionSweep{Clean: clean, Entries: entries}
}

// decisionCitationSourcesSQL selects the workspace's live documents for a
// citation statement. It reads each source's current confirmed version by its
// primary key and keeps only the columns membership needs. The normalized
// content carries one separator for every character that cannot appear inside a
// decision token.
const decisionCitationSourcesSQL = `
	SELECT 'requirement' AS tier,r.id AS document_id,r.title AS title,r.current_version AS version,
		'|'||regexp_replace(v.content,'` + core.DecisionCitationTokenClass + `','|','g')||'|' AS tokens
	FROM requirements r
	JOIN requirement_versions v ON v.workspace_id=r.workspace_id AND v.requirement_id=r.id AND v.version=r.current_version
	WHERE r.workspace_id=$1 AND r.archived_at IS NULL AND v.confirmed
	UNION ALL
	SELECT 'system_design' AS tier,d.id AS document_id,d.title AS title,d.current_version AS version,
		'|'||regexp_replace(v.content,'` + core.DecisionCitationTokenClass + `','|','g')||'|'
	FROM system_designs d
	JOIN system_design_versions v ON v.workspace_id=d.workspace_id AND v.document_id=d.id AND v.version=d.current_version
	WHERE d.workspace_id=$1 AND d.archived_at IS NULL AND v.confirmed
`

// decisionCitationMembershipSQL finds a decision's whole token in normalized
// content. The four boundary spellings are plain searches that compare bytes.
const decisionCitationMembershipSQL = `strpos(doc.tokens,'|'||k.decision_id||'|')>0
	OR strpos(doc.tokens,'|'||k.decision_id||'-')>0
	OR strpos(doc.tokens,'-'||k.decision_id||'|')>0
	OR strpos(doc.tokens,'-'||k.decision_id||'-')>0`

// decisionCitationQuery is one bounded decision-citation statement. It returns
// citation metadata rather than document bodies (component-document-corpus,
// Decision citations).
const decisionCitationQuery = `
SELECT k.decision_id,doc.tier,doc.document_id,doc.title,doc.version
FROM (` + decisionCitationSourcesSQL + `) doc
CROSS JOIN unnest($2::text[]) AS k(decision_id)
WHERE ` + decisionCitationMembershipSQL

// decisionCitationPageFromSQL is the selection that a citation page and its
// count share: every decision of the workspace with every live document that
// names it, one row for each pair. $1 is the workspace, for the decisions and
// for both document tiers. Only a canonical DEC-n ID matches, as in
// core.IsDecisionID, so a stored DEC-04 takes no citation.
const decisionCitationPageFromSQL = `
FROM (` + decisionCitationSourcesSQL + `) doc
CROSS JOIN (SELECT id AS decision_id FROM decisions WHERE workspace_id=$1) k
WHERE k.decision_id COLLATE "C" ~ '^DEC-[1-9][0-9]*$'
	AND (` + decisionCitationMembershipSQL + `)`

// decisionCitationPageSQL orders the selection as core.SortDecisionCitations
// does. A longer number is a larger one, so no ID is cast to a number, and
// every text key compares bytes.
const decisionCitationPageSQL = `SELECT k.decision_id,doc.tier,doc.document_id,doc.title,doc.version` + decisionCitationPageFromSQL + `
ORDER BY octet_length(substr(k.decision_id,5)),substr(k.decision_id,5) COLLATE "C",
	CASE doc.tier WHEN 'requirement' THEN 0 ELSE 1 END,doc.title COLLATE "C",doc.document_id COLLATE "C"
LIMIT $2 OFFSET $3`

const decisionCitationCountSQL = `SELECT COUNT(*)` + decisionCitationPageFromSQL

// ListDecisionCitations issues one workspace-scoped statement for the
// workspace's decision IDs and one statement per bounded batch of them. Each
// batch selects only the current confirmed version row of each unarchived
// requirement and System Design document, matches the batch's whole decision
// tokens inside the database, and returns the citation metadata rather than
// the document bodies. A decision in any state is citable and a version
// confirmed before that column had an actor stays confirmed, so no state or
// confirmer filter is added. Order is core.SortDecisionCitations's
// (component-document-corpus, Decision citations).
func (s *Store) ListDecisionCitations(ctx context.Context) ([]core.DecisionCitation, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListDecisionCitations")
	rows, err := s.boundary.Query(ctx, `SELECT id FROM decisions WHERE workspace_id=$1`, workspace(ctx))
	if err != nil {
		return nil, err
	}
	decisionIDs := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		decisionIDs = append(decisionIDs, id)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	citations := []core.DecisionCitation{}
	for start := 0; start < len(decisionIDs); start += core.DecisionCitationChunk {
		batch := decisionIDs[start:min(start+core.DecisionCitationChunk, len(decisionIDs))]
		rows, err = s.boundary.Query(ctx, decisionCitationQuery, workspace(ctx), batch)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var citation core.DecisionCitation
			if err = rows.Scan(&citation.DecisionID, &citation.Tier, &citation.DocumentID, &citation.Title, &citation.Version); err != nil {
				rows.Close()
				return nil, err
			}
			citations = append(citations, citation)
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return nil, err
		}
	}
	core.SortDecisionCitations(citations)
	return citations, nil
}

// ListDecisionCitationPage reads one page of the workspace's citations and then
// counts all of them. Both statements match in the database, so only the page's
// metadata and one number leave it. Any failure discards both.
func (s *Store) ListDecisionCitationPage(ctx context.Context, page store.PageQuery) ([]core.DecisionCitation, int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListDecisionCitationPage")
	if err := page.Validate(); err != nil {
		return nil, 0, err
	}
	rows, err := s.boundary.Query(ctx, decisionCitationPageSQL, workspace(ctx), page.Limit, page.Offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	citations := []core.DecisionCitation{}
	for rows.Next() {
		var citation core.DecisionCitation
		if err = rows.Scan(&citation.DecisionID, &citation.Tier, &citation.DocumentID, &citation.Title, &citation.Version); err != nil {
			return nil, 0, err
		}
		citations = append(citations, citation)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, 0, err
	}
	var total int
	if err = s.boundary.QueryRow(ctx, decisionCitationCountSQL, workspace(ctx)).Scan(&total); err != nil {
		return nil, 0, err
	}
	return citations, total, nil
}

func recomputeDecisionSupersessionSweepTx(ctx context.Context, tx pgx.Tx, q *db.Queries, decision core.Decision) error {
	if decision.Supersedes == "" {
		return nil
	}
	exists, err := decisionSupersessionSweepTableExistsTx(ctx, tx)
	if err != nil || !exists {
		return err
	}
	actor, now := store.ActorFromContext(ctx), time.Now().UTC()
	const currentCorpus = `
WITH current_corpus AS (
  SELECT r.workspace_id,'requirement'::text document_tier,r.id document_id,v.content
  FROM requirements r JOIN requirement_versions v ON v.workspace_id=r.workspace_id AND v.requirement_id=r.id AND v.version=r.current_version
  WHERE r.workspace_id=$1 AND r.archived_at IS NULL AND v.confirmed
  UNION ALL
  SELECT d.workspace_id,'system_design',d.id,v.content
  FROM system_designs d JOIN system_design_versions v ON v.workspace_id=d.workspace_id AND v.document_id=d.id AND v.version=d.current_version
  WHERE d.workspace_id=$1 AND d.archived_at IS NULL AND v.confirmed
  UNION ALL
  SELECT d.workspace_id,'reference_document',d.id,v.content
  FROM reference_documents d JOIN reference_document_versions v ON v.workspace_id=d.workspace_id AND v.document_id=d.id AND v.version=d.current_version
  WHERE d.workspace_id=$1 AND d.deleted_at IS NULL
)`
	// The kind follows the row's prior state, never the final status: a
	// guarded UPDATE reopens only auto_cleared rows, then an INSERT that skips
	// every existing row opens the missing ones (component-document-corpus).
	reopened, err := tx.Query(ctx, currentCorpus+`
UPDATE decision_supersession_sweeps s
SET status='open',detected_by=$4,detected_at=$5,resolved_by='',resolved_at=NULL
FROM current_corpus c
WHERE s.workspace_id=$1 AND s.decision_id=$2 AND s.status='auto_cleared'
  AND s.document_tier=c.document_tier AND s.document_id=c.document_id
  AND c.content ~ ('\m' || $3::text || '\M')
RETURNING `+decisionSweepReturning,
		workspace(ctx), decision.ID, decision.Supersedes, actor.ID, now)
	if err != nil {
		return err
	}
	if err = appendDecisionSweepEvents(ctx, reopened, q, "decision.supersession_sweep_reopened"); err != nil {
		return err
	}
	opened, err := tx.Query(ctx, currentCorpus+`
INSERT INTO decision_supersession_sweeps AS s (workspace_id,decision_id,superseded_decision_id,document_tier,document_id,status,detected_by,detected_at)
SELECT $1,$2,$3,document_tier,document_id,'open',$4,$5
FROM current_corpus WHERE content ~ ('\m' || $3::text || '\M')
ON CONFLICT (workspace_id,decision_id,document_tier,document_id) DO NOTHING
RETURNING `+decisionSweepReturning,
		workspace(ctx), decision.ID, decision.Supersedes, actor.ID, now)
	if err != nil {
		return err
	}
	return appendDecisionSweepEvents(ctx, opened, q, "decision.supersession_sweep_opened")
}

// decisionSweepReturning lists the sweep columns in scanDecisionSupersessionSweep
// order, qualified by the statement's alias s.
const decisionSweepReturning = `s.decision_id,s.superseded_decision_id,s.document_tier,s.document_id,s.status,s.detected_by,s.detected_at,s.resolved_by,s.resolved_at`

// citedDecisionIDsTx returns the workspace decisions that confirmed content
// names as whole tokens, in numeric order, read with one keyed query inside
// the confirming transaction (component-document-corpus; DEC-90(2);
// req-260802-72fc68 AC-6.3).
func citedDecisionIDsTx(ctx context.Context, tx pgx.Tx, content string) ([]string, error) {
	tokens := core.DecisionTokens(content)
	if len(tokens) == 0 {
		return tokens, nil
	}
	rows, err := tx.Query(ctx, `SELECT id FROM decisions WHERE workspace_id=$1 AND id=ANY($2::text[])`, workspace(ctx), tokens)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	known := map[string]bool{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		known[id] = true
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	cited := make([]string, 0, len(tokens))
	for _, id := range tokens {
		if known[id] {
			cited = append(cited, id)
		}
	}
	return cited, nil
}

func recomputeDecisionSweepsForDocumentTx(ctx context.Context, tx pgx.Tx, q *db.Queries, tier, documentID, content string) error {
	exists, err := decisionSupersessionSweepTableExistsTx(ctx, tx)
	if err != nil || !exists {
		return err
	}
	actor, now := store.ActorFromContext(ctx), time.Now().UTC()
	cleared, err := tx.Query(ctx, `
UPDATE decision_supersession_sweeps s
SET status='auto_cleared',resolved_by=$4,resolved_at=$5
FROM decisions d
WHERE s.workspace_id=$1 AND s.document_tier=$2 AND s.document_id=$3 AND s.status='open'
  AND d.workspace_id=s.workspace_id AND d.id=s.decision_id
  AND NOT ($6 ~ ('\m' || d.supersedes || '\M'))
RETURNING s.decision_id,s.superseded_decision_id,s.document_tier,s.document_id,s.status,s.detected_by,s.detected_at,s.resolved_by,s.resolved_at`,
		workspace(ctx), tier, documentID, actor.ID, now, content)
	if err != nil {
		return err
	}
	if err = appendDecisionSweepEvents(ctx, cleared, q, "decision.supersession_sweep_auto_cleared"); err != nil {
		return err
	}
	reopened, err := tx.Query(ctx, `
UPDATE decision_supersession_sweeps s
SET status='open',detected_by=$4,detected_at=$5,resolved_by='',resolved_at=NULL
FROM decisions d
WHERE s.workspace_id=$1 AND s.document_tier=$2 AND s.document_id=$3 AND s.status='auto_cleared'
  AND d.workspace_id=s.workspace_id AND d.id=s.decision_id
  AND d.supersedes IS NOT NULL AND d.confirmed_at IS NOT NULL
  AND $6 ~ ('\m' || d.supersedes || '\M')
RETURNING `+decisionSweepReturning,
		workspace(ctx), tier, documentID, actor.ID, now, content)
	if err != nil {
		return err
	}
	if err = appendDecisionSweepEvents(ctx, reopened, q, "decision.supersession_sweep_reopened"); err != nil {
		return err
	}
	opened, err := tx.Query(ctx, `
INSERT INTO decision_supersession_sweeps AS s (workspace_id,decision_id,superseded_decision_id,document_tier,document_id,status,detected_by,detected_at)
SELECT d.workspace_id,d.id,d.supersedes,$2,$3,'open',$4,$5
FROM decisions d
WHERE d.workspace_id=$1 AND d.supersedes IS NOT NULL AND d.confirmed_at IS NOT NULL
  AND $6 ~ ('\m' || d.supersedes || '\M')
ON CONFLICT (workspace_id,decision_id,document_tier,document_id) DO NOTHING
RETURNING `+decisionSweepReturning,
		workspace(ctx), tier, documentID, actor.ID, now, content)
	if err != nil {
		return err
	}
	return appendDecisionSweepEvents(ctx, opened, q, "decision.supersession_sweep_opened")
}

func appendDecisionSweepEvents(ctx context.Context, rows pgx.Rows, q *db.Queries, kind string) error {
	entries := make([]core.DecisionSupersessionSweepEntry, 0)
	for rows.Next() {
		entry, err := scanDecisionSupersessionSweep(rows)
		if err != nil {
			rows.Close()
			return err
		}
		entries = append(entries, entry)
	}
	err := rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err = insertWorkspaceEvent(ctx, q, core.Event{Kind: kind, Payload: core.JSONPayload(entry)}); err != nil {
			return err
		}
	}
	return nil
}

func decisionSupersessionSweepTableExistsTx(ctx context.Context, tx pgx.Tx) (bool, error) {
	var exists bool
	err := tx.QueryRow(ctx, `SELECT to_regclass('decision_supersession_sweeps') IS NOT NULL`).Scan(&exists)
	return exists, err
}

func (s *Store) DismissDecisionSupersessionSweep(ctx context.Context, decisionID, documentTier, documentID string) (core.DecisionSupersessionSweepEntry, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "DismissDecisionSupersessionSweep")
	var entry core.DecisionSupersessionSweepEntry
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		actor, now := store.ActorFromContext(ctx), time.Now().UTC()
		current, err := scanDecisionSupersessionSweep(tx.QueryRow(ctx, decisionSupersessionSweepSelect+` WHERE workspace_id=$1 AND decision_id=$2 AND document_tier=$3 AND document_id=$4 FOR UPDATE`, workspace(ctx), decisionID, documentTier, documentID))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: decision sweep entry %s/%s/%s", store.ErrNotFound, decisionID, documentTier, documentID)
		}
		if err != nil {
			return err
		}
		if current.Status == core.DecisionSweepDismissed {
			entry = current
			return nil
		}
		if current.Status != core.DecisionSweepOpen {
			return fmt.Errorf("%w: entry is %s and cannot be dismissed", store.ErrDecisionSweepTransition, current.Status)
		}
		entry, err = scanDecisionSupersessionSweep(tx.QueryRow(ctx, `UPDATE decision_supersession_sweeps SET status='dismissed',resolved_by=$5,resolved_at=$6 WHERE workspace_id=$1 AND decision_id=$2 AND document_tier=$3 AND document_id=$4 RETURNING decision_id,superseded_decision_id,document_tier,document_id,status,detected_by,detected_at,resolved_by,resolved_at`, workspace(ctx), decisionID, documentTier, documentID, actor.ID, now))
		if err != nil {
			return err
		}
		return insertWorkspaceEvent(ctx, q, core.Event{Kind: "decision.supersession_sweep_dismissed", Payload: core.JSONPayload(entry)})
	})
	return entry, err
}

func nullString(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}
