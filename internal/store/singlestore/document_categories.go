package singlestore

import (
	"context"
	"database/sql"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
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
	err = s.documentTx(ctx, func(tx *sql.Tx) error {
		var err error
		changed = false
		document, err = scanRequirement(documentRow(ctx, tx, requirementSelect+` WHERE workspace_id=? AND id=? FOR UPDATE`, documentWorkspace(ctx), id), id)
		if err != nil || document.Category == category {
			return err
		}
		if _, err = documentExec(ctx, tx, `UPDATE requirements SET category=? WHERE workspace_id=? AND id=?`, category, documentWorkspace(ctx), id); err != nil {
			return err
		}
		previous := document.Category
		document.Category, changed = category, true
		return insertRequirementEvent(ctx, tx, store.RequirementCategoryChangedEvent, store.RequirementCategoryChangedPayload(documentWorkspace(ctx), id, previous, category, actor))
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
	err = s.documentTx(ctx, func(tx *sql.Tx) error {
		var err error
		changed = false
		document, err = scanSystemDesign(documentRow(ctx, tx, systemDesignSelect+` WHERE workspace_id=? AND id=? FOR UPDATE`, documentWorkspace(ctx), id), id)
		if err != nil || document.Category == category {
			return err
		}
		if _, err = documentExec(ctx, tx, `UPDATE system_designs SET category=? WHERE workspace_id=? AND id=?`, category, documentWorkspace(ctx), id); err != nil {
			return err
		}
		previous := document.Category
		document.Category, changed = category, true
		return insertWorkspaceEvent(ctx, tx, core.Event{Kind: store.SystemDesignCategoryChangedEvent, Payload: core.JSONPayload(store.SystemDesignCategoryChangedPayload(documentWorkspace(ctx), id, previous, category, actor))})
	})
	if err != nil {
		return core.SystemDesign{}, false, err
	}
	return document, changed, nil
}
