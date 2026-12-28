package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

// archiveDismissedDocumentTx archives a document whose only proposal was
// dismissed and applies the archive effects. The document stays locked from the
// dismissal, so no drift outcome that checks the document runs in between.
func archiveDismissedDocumentTx(ctx context.Context, tx pgx.Tx, q *db.Queries, kind, id string, now time.Time) (bool, error) {
	archived, err := markDismissedDocumentArchivedTx(ctx, tx, q, kind, id, now)
	if err != nil || !archived {
		return false, err
	}
	if err = applyArchiveEffectsTx(ctx, tx, q, kind, id, now); err != nil {
		return false, err
	}
	return true, nil
}

// markDismissedDocumentArchivedTx shares the document lock with proposal and
// confirmation writes. The archive record and its audit event commit together.
// The historical migration calls this step alone, because its schema can
// predate the flag and drift columns. The start-up repair covers those rows.
func markDismissedDocumentArchivedTx(ctx context.Context, tx pgx.Tx, q *db.Queries, kind, id string, now time.Time) (bool, error) {
	table, versions, idKey, flag := "requirements", "requirement_versions", "requirement_id", "retired"
	switch kind {
	case "requirement":
	case "system_design":
		table, versions, idKey, flag = "system_designs", "system_design_versions", "document_id", "dismissed"
	default:
		return false, fmt.Errorf("unsupported dismissal archive kind %q", kind)
	}
	var current int
	var archivedAt *time.Time
	if err := tx.QueryRow(ctx, "SELECT COALESCE(current_version,0),archived_at FROM "+table+" WHERE workspace_id=$1 AND id=$2 FOR UPDATE", workspace(ctx), id).Scan(&current, &archivedAt); err != nil {
		return false, err
	}
	if current != 0 || archivedAt != nil {
		return false, nil
	}
	var pending bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM "+versions+" WHERE workspace_id=$1 AND "+idKey+"=$2 AND NOT confirmed AND NOT "+flag+")", workspace(ctx), id).Scan(&pending); err != nil {
		return false, err
	}
	if pending {
		return false, nil
	}
	actor := store.ActorFromContext(ctx)
	if _, err := tx.Exec(ctx, "UPDATE "+table+" SET archived_at=$3,archived_by=$4,archive_reason=$5,archive_note=$6,superseded_by='{}',updated_at=$3 WHERE workspace_id=$1 AND id=$2", workspace(ctx), id, now, actor.ID, core.ArchiveReasonOnlyProposalDismissed, store.DocumentDismissalNote(ctx)); err != nil {
		return false, err
	}
	err := insertWorkspaceEvent(ctx, q, core.Event{Kind: kind + ".archived", Payload: core.JSONPayload(store.DismissalArchiveEventPayload(ctx, workspace(ctx), idKey, id, actor.ID, now))})
	return err == nil, err
}

// draftIdentity is what a proposal needs to know about a document row that can
// be a dismissed draft.
type draftIdentity struct {
	id, title, slug string
	createdAt       time.Time
	dismissed       bool
}

// lockDraftIdentityTx locks the document whose id or slug equals value and
// reads its identity. It reports false when no document matches. The archive
// columns are read through the row's JSON form, because historical migration
// tests seed a schema that predates them.
func lockDraftIdentityTx(ctx context.Context, tx pgx.Tx, table, column, value string) (draftIdentity, bool, error) {
	if (table != "requirements" && table != "system_designs") || (column != "id" && column != "slug") {
		return draftIdentity{}, false, fmt.Errorf("unsupported draft lookup %q by %q", table, column)
	}
	var draft draftIdentity
	var current int
	var archived bool
	var reason string
	err := tx.QueryRow(ctx, `SELECT d.id,d.title,d.slug,d.created_at,COALESCE(d.current_version,0),
		(to_jsonb(d)->>'archived_at') IS NOT NULL,COALESCE(to_jsonb(d)->>'archive_reason','')
		FROM `+table+` d WHERE d.workspace_id=$1 AND d.`+column+`=$2 FOR UPDATE`, workspace(ctx), value).
		Scan(&draft.id, &draft.title, &draft.slug, &draft.createdAt, &current, &archived, &reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return draftIdentity{}, false, nil
	}
	if err != nil {
		return draftIdentity{}, false, err
	}
	draft.dismissed = core.DismissedDraft(current, archived, reason)
	return draft, true, nil
}

// releaseDraftSlugTx moves a dismissed draft off slug, so the document id can
// take it in the same transaction. Any other holder keeps the slug, and the
// unique constraint then reports the conflict.
func releaseDraftSlugTx(ctx context.Context, tx pgx.Tx, table, slug, id string) error {
	holder, found, err := lockDraftIdentityTx(ctx, tx, table, "slug", slug)
	if err != nil || !found || !holder.dismissed || holder.id == id {
		return err
	}
	for ordinal := 1; ; ordinal++ {
		released, taken := core.ReleasedDraftSlug(slug, holder.id, ordinal), false
		if err = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM "+table+" WHERE workspace_id=$1 AND slug=$2)", workspace(ctx), released).Scan(&taken); err != nil {
			return err
		}
		if !taken {
			_, err = tx.Exec(ctx, "UPDATE "+table+" SET slug=$3 WHERE workspace_id=$1 AND id=$2", workspace(ctx), holder.id, released)
			return err
		}
	}
}

// reopenDraftTx returns a dismissed draft to the active lists under the given
// title and slug. The caller has locked it and appends its next version in the
// same transaction. The dismissed versions stay in history.
func reopenDraftTx(ctx context.Context, tx pgx.Tx, table, id, title, slug string, now time.Time) error {
	if err := releaseDraftSlugTx(ctx, tx, table, slug, id); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, "UPDATE "+table+" SET title=$3,slug=$4,archived_at=NULL,archived_by='',archive_reason='',archive_note='',superseded_by='{}',updated_at=$5 WHERE workspace_id=$1 AND id=$2", workspace(ctx), id, title, slug, now)
	return err
}
