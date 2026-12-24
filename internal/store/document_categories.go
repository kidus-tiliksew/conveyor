package store

import "github.com/kidus-tiliksew/conveyor/internal/core"

// Category changes on requirements and System Designs. Every backend records
// a change with these event kinds and payloads, so memory, PostgreSQL, and
// SingleStore write identical history. A category is a label: a change
// writes no version, no proposal, and no drift, and leaves updated_at alone
// so a bulk assignment does not reorder the last-updated sort.

const (
	// RequirementCategoryChangedEvent records a requirement category change.
	// Its payload names the document with requirement_id.
	RequirementCategoryChangedEvent = "requirement.category_changed"
	// SystemDesignCategoryChangedEvent records a System Design category
	// change. Its payload names the document with document_id.
	SystemDesignCategoryChangedEvent = "system_design.category_changed"
)

// ErrInvalidCategory is the store's name for core.ErrInvalidCategory.
var ErrInvalidCategory = core.ErrInvalidCategory

// RequirementCategoryChangedPayload is the requirement.category_changed payload.
func RequirementCategoryChangedPayload(workspace, requirementID, oldCategory, newCategory, changedBy string) map[string]any {
	return documentCategoryChangedPayload(workspace, "requirement_id", requirementID, oldCategory, newCategory, changedBy)
}

// SystemDesignCategoryChangedPayload is the system_design.category_changed payload.
func SystemDesignCategoryChangedPayload(workspace, documentID, oldCategory, newCategory, changedBy string) map[string]any {
	return documentCategoryChangedPayload(workspace, "document_id", documentID, oldCategory, newCategory, changedBy)
}

func documentCategoryChangedPayload(workspace, idKey, id, oldCategory, newCategory, changedBy string) map[string]any {
	return map[string]any{
		"workspace_id": workspace, idKey: id,
		"old_category": oldCategory, "new_category": newCategory,
		"changed_by": changedBy,
	}
}
