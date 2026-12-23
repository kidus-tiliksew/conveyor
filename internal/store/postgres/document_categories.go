package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

// A category change locks the document row, so two concurrent writers record
// the old value each one actually replaced. Only the category column changes:
// updated_at stays, and no version, proposal, or drift is written.

func (s *Store) SetRequirementCategory(ctx context.Context, id, category, actor string) (core.Requirement, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "SetRequirementCategory")
	if _, err := store.RequireActor(ctx); err != nil {
		return core.Requirement{}, false, err
	}
	category, err := core.NormalizeDocumentCategory(category, false)
	if err != nil {
		return core.Requirement{}, false, err
	}
	var document core.Requirement
	var changed bool
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var err error
		changed = false
		document, err = scanRequirement(tx.QueryRow(ctx, requirementSelect+` WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), id), id)
		if err != nil || document.Category == category {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE requirements SET category=$1 WHERE workspace_id=$2 AND id=$3`, category, workspace(ctx), id); err != nil {
			return err
		}
		previous := document.Category
		document.Category, changed = category, true
		return insertRequirementEvent(ctx, q, store.RequirementCategoryChangedEvent, store.RequirementCategoryChangedPayload(workspace(ctx), id, previous, category, actor))
	})
	if err != nil {
		return core.Requirement{}, false, err
	}
	return document, changed, nil
}

func (s *Store) SetSystemDesignCategory(ctx context.Context, id, category, actor string) (core.SystemDesign, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "SetSystemDesignCategory")
	if _, err := store.RequireActor(ctx); err != nil {
		return core.SystemDesign{}, false, err
	}
	category, err := core.NormalizeDocumentCategory(category, true)
	if err != nil {
		return core.SystemDesign{}, false, err
	}
	var document core.SystemDesign
	var changed bool
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var err error
		changed = false
		document, err = scanSystemDesign(tx.QueryRow(ctx, systemDesignSelect+` WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), id), id)
		if err != nil || document.Category == category {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE system_designs SET category=$1 WHERE workspace_id=$2 AND id=$3`, category, workspace(ctx), id); err != nil {
			return err
		}
		previous := document.Category
		document.Category, changed = category, true
		return insertWorkspaceEvent(ctx, q, core.Event{Kind: store.SystemDesignCategoryChangedEvent, Payload: core.JSONPayload(store.SystemDesignCategoryChangedPayload(workspace(ctx), id, previous, category, actor))})
	})
	if err != nil {
		return core.SystemDesign{}, false, err
	}
	return document, changed, nil
}
