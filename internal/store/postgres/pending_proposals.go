package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// pendingProposalColumns lists what each pending-proposal read selects.
const pendingProposalColumns = `proposal_id,title,tier,version,origin_type,origin_id,target_kind,justification,proposed_at`

// pendingDocumentProposals unites the pending System Design versions,
// requirement versions, and decisions of one workspace. Each arm filters on the
// workspace itself.
const pendingDocumentProposals = `
			SELECT v.document_id AS proposal_id,d.title,'system_design' AS tier,v.version,
				CASE WHEN v.origin_task_id IS NOT NULL THEN 'task' WHEN v.origin_session_id IS NOT NULL THEN 'session' ELSE 'operator' END AS origin_type,
				coalesce(v.origin_task_id,v.origin_session_id,'') AS origin_id,'' AS target_kind,'' AS justification,v.created_at AS proposed_at
			FROM system_design_versions v
			JOIN system_designs d ON d.workspace_id=v.workspace_id AND d.id=v.document_id
			WHERE v.workspace_id=$1 AND d.archived_at IS NULL AND NOT v.confirmed AND NOT v.dismissed
			UNION ALL
			SELECT v.requirement_id,r.title,'requirement' AS tier,v.version,
				CASE WHEN v.origin_task_id <> '' THEN 'task' WHEN v.origin_session_id <> '' THEN 'session' WHEN v.origin_drift_id <> '' THEN 'drift' ELSE v.origin END AS origin_type,
				coalesce(nullif(v.origin_task_id,''),nullif(v.origin_session_id,''),nullif(v.origin_drift_id,''),'') AS origin_id,'' AS target_kind,'' AS justification,v.created_at AS proposed_at
			FROM requirement_versions v
			JOIN requirements r ON r.workspace_id=v.workspace_id AND r.id=v.requirement_id
			WHERE v.workspace_id=$1 AND r.archived_at IS NULL AND NOT v.confirmed AND NOT v.retired
			  AND v.version > coalesce(r.current_version,0)
			UNION ALL
			SELECT d.id,d.statement,'decision' AS tier,NULL::integer AS version,
				CASE WHEN d.origin_task_id IS NOT NULL THEN 'task' WHEN d.origin_session_id IS NOT NULL THEN 'session' ELSE 'operator' END AS origin_type,
				coalesce(d.origin_task_id,d.origin_session_id,'') AS origin_id,'' AS target_kind,'' AS justification,d.created_at AS proposed_at
			FROM decisions d
			WHERE d.workspace_id=$1 AND d.status='proposed' AND d.author_kind='human'
`

// pendingProposalsSelect is the workspace queue's pending-proposal selection:
// the document proposals and the proposed task context of open tasks. The outer
// query keeps the deterministic order the queue serves.
const pendingProposalsSelect = `
		SELECT ` + pendingProposalColumns + `
		FROM (` + pendingDocumentProposals + `			UNION ALL
			SELECT p.target_id,p.target_title,'task_context',NULL::integer,'task',p.task_id,p.target_kind,p.justification,p.created_at
			FROM task_context_proposals p
			JOIN tasks t ON t.workspace_id=p.workspace_id AND t.id=p.task_id
			WHERE p.workspace_id=$1 AND p.state='proposed' AND t.state NOT IN ('merged','closed')
		) pending`

// ListPendingProposals is one workspace-scoped read over the three durable
// authority tiers. Confirmation/dismissal changes the source rows, so the
// projection clears without stored attention state (REQ-1, REQ-3).
func (s *Store) ListPendingProposals(ctx context.Context) ([]core.PendingProposal, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListPendingProposals")
	rows, err := s.boundary.Query(ctx, pendingProposalsSelect+`
		ORDER BY proposed_at,tier,proposal_id,version NULLS FIRST`, workspace(ctx))
	if err != nil {
		return nil, err
	}
	rows = pgBatchFailureRows(ctx, "ListPendingProposals", "proposals", rows)
	defer rows.Close()
	return scanPendingProposals(rows)
}

// ListPendingProposalsForDocuments selects the pending requirement and System
// Design versions of the named documents from any origin, applying the ID
// filter inside each tier's own selection so no other document's rows are
// read. Empty IDs select nothing, never the workspace queue.
func (s *Store) ListPendingProposalsForDocuments(ctx context.Context, documentIDs []string) ([]core.PendingProposal, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListPendingProposalsForDocuments")
	if len(documentIDs) == 0 {
		return []core.PendingProposal{}, nil
	}
	rows, err := s.boundary.Query(ctx, `
		SELECT proposal_id,title,tier,version,origin_type,origin_id,target_kind,justification,proposed_at
		FROM (
			SELECT v.document_id AS proposal_id,d.title,'system_design' AS tier,v.version,
				CASE WHEN v.origin_task_id IS NOT NULL THEN 'task' WHEN v.origin_session_id IS NOT NULL THEN 'session' ELSE 'operator' END AS origin_type,
				coalesce(v.origin_task_id,v.origin_session_id,'') AS origin_id,'' AS target_kind,'' AS justification,v.created_at AS proposed_at
			FROM system_design_versions v
			JOIN system_designs d ON d.workspace_id=v.workspace_id AND d.id=v.document_id
			WHERE v.workspace_id=$1 AND v.document_id = ANY($2::text[]) AND d.archived_at IS NULL AND NOT v.confirmed AND NOT v.dismissed
			UNION ALL
			SELECT v.requirement_id,r.title,'requirement' AS tier,v.version,
				CASE WHEN v.origin_task_id <> '' THEN 'task' WHEN v.origin_session_id <> '' THEN 'session' WHEN v.origin_drift_id <> '' THEN 'drift' ELSE v.origin END AS origin_type,
				coalesce(nullif(v.origin_task_id,''),nullif(v.origin_session_id,''),nullif(v.origin_drift_id,''),'') AS origin_id,'' AS target_kind,'' AS justification,v.created_at AS proposed_at
			FROM requirement_versions v
			JOIN requirements r ON r.workspace_id=v.workspace_id AND r.id=v.requirement_id
			WHERE v.workspace_id=$1 AND v.requirement_id = ANY($2::text[]) AND r.archived_at IS NULL AND NOT v.confirmed AND NOT v.retired
			  AND v.version > coalesce(r.current_version,0)
		) pending
		ORDER BY proposed_at,tier,proposal_id,version NULLS FIRST`, workspace(ctx), documentIDs)
	if err != nil {
		return nil, err
	}
	rows = pgBatchFailureRows(ctx, "ListPendingProposalsForDocuments", "proposals", rows)
	defer rows.Close()
	return scanPendingProposals(rows)
}

func scanPendingProposals(rows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
}) ([]core.PendingProposal, error) {
	out := make([]core.PendingProposal, 0)
	for rows.Next() {
		item, err := scanPendingProposal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func scanPendingProposal(row interface{ Scan(dest ...any) error }) (core.PendingProposal, error) {
	var item core.PendingProposal
	var version *int
	if err := row.Scan(&item.ID, &item.Title, &item.Tier, &version, &item.OriginType, &item.OriginID, &item.TargetKind, &item.Justification, &item.ProposedAt); err != nil {
		return core.PendingProposal{}, err
	}
	if version != nil {
		item.Version = *version
	}
	return item, nil
}

func (s *Store) PendingProposalsProjection(ctx context.Context) (store.PendingProposalsProjection, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "PendingProposalsProjection")
	items, err := s.ListPendingProposals(ctx)
	if err != nil {
		return store.PendingProposalsProjection{}, err
	}
	return store.PendingProposalsProjection{Items: items}, nil
}

// PendingProposalsProjectionPage reads one page of the pending document
// proposals. The count and the page select from the same three arms, so
// neither holds a task_context proposal.
func (s *Store) PendingProposalsProjectionPage(ctx context.Context, page store.PageQuery) ([]core.PendingProposal, int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "PendingProposalsProjectionPage")
	const source = `(` + pendingDocumentProposals + `) pending`
	return readDocumentWindow(ctx, s, page, documentWindow{
		selection: `SELECT ` + pendingProposalColumns + ` FROM ` + source, table: source,
		order: `proposed_at,tier,proposal_id,version NULLS FIRST`,
		args:  []any{workspace(ctx)},
	}, func(rows pgx.Rows) (core.PendingProposal, error) { return scanPendingProposal(rows) })
}

func (s *Store) CountOperatorAttention(ctx context.Context) (int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CountOperatorAttention")
	return store.CountOperatorAttention(ctx, s)
}
