package singlestore

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// forumMigrationVersion is migration 0064. Its Go step seeds the default
// sub-forums of every existing workspace (component-forum invariant 2).
const forumMigrationVersion = 64

// seedForumSubforumsTx inserts each default slug workspaceID does not hold
// yet, in the caller's transaction (req-forum AC-2.1). It never changes an
// existing row, so a renamed, reconfigured, or archived default is never
// reset. A reserved ID held under another slug is an inconsistent identity
// and fails the transaction. Every Forum row of the workspace shares its
// partition, so the slug read and the inserts see one partition.
func seedForumSubforumsTx(ctx context.Context, tx *sql.Tx, workspaceID string, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, slug FROM forum_subforums WHERE workspace_id=? FOR UPDATE`, workspaceID)
	if err != nil {
		return err
	}
	slugs, ids := map[string]bool{}, map[string]string{}
	for rows.Next() {
		var id, slug string
		if err := rows.Scan(&id, &slug); err != nil {
			rows.Close()
			return err
		}
		slugs[slug], ids[id] = true, slug
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, subforum := range store.ForumDefaultSubforums(workspaceID, now) {
		if slugs[subforum.Slug] {
			continue
		}
		if holder, taken := ids[subforum.ID]; taken {
			return fmt.Errorf("forum default sub-forum %s is held by slug %q", subforum.ID, holder)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO forum_subforums (workspace_id, id, slug, name, description, humans_only, max_agent_rounds, archived_at, created_at, updated_at)
VALUES (?, ?, ?, ?, '', false, ?, NULL, ?, ?)`, workspaceID, subforum.ID, subforum.Slug, subforum.Name, subforum.MaxAgentRounds, subforum.CreatedAt, subforum.UpdatedAt); err != nil {
			return err
		}
	}
	return nil
}

// forumSeedsMissingTx counts the workspaces that still lack a default slug.
func forumSeedsMissingTx(ctx context.Context, tx *sql.Tx) (int, error) {
	var missing int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT w.id FROM workspaces w
LEFT JOIN forum_subforums f ON f.workspace_id=w.id AND f.slug IN ('product','architecture','observations','general')
GROUP BY w.id HAVING COUNT(f.id) < 4) missing`).Scan(&missing)
	return missing, err
}
