package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

var _ store.VerificationKitProposalStore = (*Store)(nil)

const (
	kitProposalColumns   = `id, repository, source_sha, kit_id, kit_digest, scenario, expected_result, targets, proposed_by, created_at, state, decided_by, decided_at, decision_reason`
	kitProposalWorkspace = `SELECT id FROM workspaces WHERE id=$1`
	// The ID is the digest of the whole proposal, so a conflict is always an
	// identical retry.
	kitProposalInsert   = `INSERT INTO verification_kit_proposals (workspace_id, id, repository, source_sha, kit_id, kit_digest, scenario, expected_result, targets, kit, proposed_by, created_at, state) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, 'pending') ON CONFLICT (workspace_id, id) DO NOTHING`
	kitProposalSelect   = `SELECT kit, ` + kitProposalColumns + ` FROM verification_kit_proposals WHERE workspace_id=$1 AND id=$2`
	kitProposalMatch    = ` FROM verification_kit_proposals WHERE workspace_id=$1 AND ($2='' OR state=$2) AND ($3='' OR repository=$3)`
	kitProposalCount    = `SELECT COUNT(*)` + kitProposalMatch
	kitProposalPage     = `SELECT ` + kitProposalColumns + kitProposalMatch + ` ORDER BY created_at DESC, id LIMIT $4 OFFSET $5`
	kitProposalApproved = `SELECT ` + kitProposalColumns + ` FROM verification_kit_proposals WHERE workspace_id=$1 AND repository=$2 AND state='approved' AND kit_digest=ANY($3::text[])`
	kitProposalBaseline = `SELECT ` + kitProposalColumns + ` FROM verification_kit_proposals WHERE workspace_id=$1 AND repository=$2 AND state='approved'`
	kitChangesMerged    = `SELECT e.id, e.task_id, e.kind, e.actor_id, e.actor_role, e.payload_json, e.at, t.approved_head_sha, t.reviewed_head_sha FROM events e JOIN tasks t ON t.id=e.task_id WHERE t.workspace_id=$1 AND t.state='merged' AND e.kind='verification_kit.change_approved' ORDER BY e.at, e.id`
	// Both readers of the waiting change use this one query, so the next action
	// and the rejection judge the same records.
	kitChangeEvents    = `SELECT e.id, e.task_id, e.job_id, e.kind, e.actor_id, e.actor_role, e.payload_json, e.at, e.workspace_id FROM events e JOIN tasks t ON t.id=e.task_id WHERE t.workspace_id=$1 AND e.task_id=ANY($2::text[]) AND e.kind=ANY($3::text[]) ORDER BY e.task_id, e.at, e.id`
	kitChangeUnapprove = `UPDATE tasks SET approved_head_sha='', approval_stale=false, check_status_deadline=NULL WHERE workspace_id=$1 AND id=$2`
	kitProposalDecide  = `UPDATE verification_kit_proposals SET state=$3, decided_by=$4, decided_at=$5, decision_reason=$6 WHERE workspace_id=$1 AND id=$2 AND state='pending'`
)

// scanKitProposal reads the shared columns. kit is nil for a read that leaves
// the kit entry out.
func scanKitProposal(row pgx.Row, workspaceID string, kit *string) (store.VerificationKitProposal, error) {
	p := store.VerificationKitProposal{WorkspaceID: workspaceID}
	var targets string
	fields := []any{&p.ID, &p.Repository, &p.SourceSHA, &p.KitID, &p.KitDigest, &p.Scenario, &p.ExpectedResult, &targets, &p.ProposedBy, &p.CreatedAt, &p.State, &p.DecidedBy, &p.DecidedAt, &p.DecisionReason}
	if kit != nil {
		fields = append([]any{kit}, fields...)
	}
	if err := row.Scan(fields...); err != nil {
		return store.VerificationKitProposal{}, err
	}
	if kit != nil {
		p.Kit = json.RawMessage(*kit)
	}
	p.CreatedAt = p.CreatedAt.UTC()
	if p.DecidedAt != nil {
		at := p.DecidedAt.UTC()
		p.DecidedAt = &at
	}
	return p, json.Unmarshal([]byte(targets), &p.Targets)
}

func scanKitProposals(rows pgx.Rows, workspaceID string) ([]store.VerificationKitProposal, error) {
	defer rows.Close()
	out := []store.VerificationKitProposal{}
	for rows.Next() {
		p, err := scanKitProposal(rows, workspaceID, nil)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// CreateVerificationKitProposal implements store.VerificationKitProposalStore.
func (s *Store) CreateVerificationKitProposal(ctx context.Context, in store.VerificationKitProposalInput) (store.VerificationKitProposal, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateVerificationKitProposal")
	p, err := store.PrepareVerificationKitProposal(ctx, workspace(ctx), in)
	if err != nil {
		return store.VerificationKitProposal{}, false, err
	}
	created := false
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var found string
		if err := tx.QueryRow(ctx, kitProposalWorkspace, p.WorkspaceID).Scan(&found); err != nil {
			return notFound(err, "workspace %s", p.WorkspaceID)
		}
		inserted, err := tx.Exec(ctx, kitProposalInsert, p.WorkspaceID, p.ID, p.Repository, p.SourceSHA, p.KitID, p.KitDigest, p.Scenario, p.ExpectedResult, string(core.JSONPayload(p.Targets)), string(p.Kit), p.ProposedBy, p.CreatedAt)
		if err != nil {
			return err
		}
		if created = inserted.RowsAffected() == 1; !created {
			var kit string
			p, err = scanKitProposal(tx.QueryRow(ctx, kitProposalSelect, p.WorkspaceID, p.ID), p.WorkspaceID, &kit)
			return err
		}
		return insertWorkspaceEvent(ctx, q, store.VerificationKitProposalEvent(p))
	})
	if err != nil {
		return store.VerificationKitProposal{}, false, err
	}
	return p, created, nil
}

// ListVerificationKitProposals implements store.VerificationKitProposalStore.
func (s *Store) ListVerificationKitProposals(ctx context.Context, query store.VerificationKitProposalQuery) (store.VerificationKitProposalPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListVerificationKitProposals")
	workspaceID := workspace(ctx)
	if workspaceID == "" {
		return store.VerificationKitProposalPage{}, store.ErrWorkspaceRequired
	}
	query = query.Normalized()
	var page store.VerificationKitProposalPage
	if err := s.boundary.QueryRow(ctx, kitProposalCount, workspaceID, string(query.State), query.Repository).Scan(&page.Total); err != nil {
		return store.VerificationKitProposalPage{}, err
	}
	rows, err := s.boundary.Query(ctx, kitProposalPage, workspaceID, string(query.State), query.Repository, query.Limit, query.Offset)
	if err != nil {
		return store.VerificationKitProposalPage{}, err
	}
	page.Items, err = scanKitProposals(rows, workspaceID)
	return page, err
}

// GetVerificationKitProposal implements store.VerificationKitProposalStore.
func (s *Store) GetVerificationKitProposal(ctx context.Context, id string) (store.VerificationKitProposal, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetVerificationKitProposal")
	workspaceID := workspace(ctx)
	if workspaceID == "" {
		return store.VerificationKitProposal{}, store.ErrWorkspaceRequired
	}
	var kit string
	p, err := scanKitProposal(s.boundary.QueryRow(ctx, kitProposalSelect, workspaceID, id), workspaceID, &kit)
	if err != nil {
		return store.VerificationKitProposal{}, notFound(err, "verification kit proposal %s", id)
	}
	return p, nil
}

// DecideVerificationKitProposal implements store.VerificationKitProposalStore.
// The row lock orders two decisions, so the second one reads the first. An
// approval takes the document locks before it, in the order of every document
// write, and holds them until it commits.
func (s *Store) DecideVerificationKitProposal(ctx context.Context, decision store.VerificationKitDecision) (store.VerificationKitProposal, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "DecideVerificationKitProposal")
	actor, err := store.PrepareVerificationKitDecision(ctx, decision)
	if err != nil {
		return store.VerificationKitProposal{}, err
	}
	workspaceID := workspace(ctx)
	if workspaceID == "" {
		return store.VerificationKitProposal{}, store.ErrWorkspaceRequired
	}
	var decided store.VerificationKitProposal
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var documents []store.VerificationKitDocument
		if decision.State == store.VerificationKitApproved {
			var err error
			if documents, err = lockKitTargets(ctx, tx, workspaceID, decision.ProposalID); err != nil {
				return err
			}
		}
		var kit string
		stored, err := scanKitProposal(tx.QueryRow(ctx, kitProposalSelect+` FOR UPDATE`, workspaceID, decision.ProposalID), workspaceID, &kit)
		if err != nil {
			return notFound(err, "verification kit proposal %s", decision.ProposalID)
		}
		var changed bool
		if decided, changed, err = stored.Decide(actor, decision); err != nil || !changed {
			return err
		}
		if decided.State == store.VerificationKitApproved {
			if err := decided.CheckVerificationKitTargets(documents); err != nil {
				return err
			}
		}
		updated, err := tx.Exec(ctx, kitProposalDecide, workspaceID, decided.ID, string(decided.State), decided.DecidedBy, *decided.DecidedAt, decided.DecisionReason)
		if err != nil {
			return err
		}
		if updated.RowsAffected() != 1 {
			return store.ErrVerificationKitProposalDecided
		}
		return insertWorkspaceEvent(ctx, q, store.VerificationKitProposalEvent(decided))
	})
	if err != nil {
		return store.VerificationKitProposal{}, err
	}
	return decided, nil
}

// lockKitTargets locks every document that the proposal pins and reads it as
// committed. The pins of a stored proposal never change, so they need no lock.
func lockKitTargets(ctx context.Context, tx pgx.Tx, workspaceID, proposalID string) ([]store.VerificationKitDocument, error) {
	// Each confirmation that can lock several documents takes this lock first,
	// so no such write waits for this one while this one waits for it.
	if err := lockArchiveAndDecisionsTx(ctx, tx); err != nil {
		return nil, err
	}
	proposal, err := scanKitProposal(tx.QueryRow(ctx, kitProposalSelect, workspaceID, proposalID), workspaceID, new(string))
	if err != nil {
		return nil, notFound(err, "verification kit proposal %s", proposalID)
	}
	documents := []store.VerificationKitDocument{}
	for _, ref := range store.VerificationKitDocumentRefs(proposal.Targets) {
		document, err := lockKitDocument(ctx, tx, workspaceID, ref)
		if err != nil {
			return nil, err
		}
		documents = append(documents, document)
	}
	return documents, nil
}

func lockKitDocument(ctx context.Context, tx pgx.Tx, workspaceID string, ref store.VerificationKitDocumentRef) (store.VerificationKitDocument, error) {
	table := "requirements"
	if ref.Kind == verification.PinSystemDesign {
		table = "system_designs"
	}
	var locked string
	if err := tx.QueryRow(ctx, `SELECT id FROM `+table+` WHERE workspace_id=$1 AND id=$2 FOR SHARE`, workspaceID, ref.ID).Scan(&locked); errors.Is(err, pgx.ErrNoRows) {
		return store.VerificationKitDocument{}, nil
	} else if err != nil {
		return store.VerificationKitDocument{}, err
	}
	if ref.Kind == verification.PinSystemDesign {
		doc, err := scanSystemDesign(tx.QueryRow(ctx, systemDesignSelect+` WHERE workspace_id=$1 AND id=$2`, workspaceID, ref.ID), ref.ID)
		if err != nil {
			return store.VerificationKitDocument{}, err
		}
		versions := []core.SystemDesignVersion{}
		for _, number := range ref.WithCurrent(doc.CurrentVersion) {
			version, err := scanSystemDesignVersion(tx.QueryRow(ctx, systemDesignVersionSelect+` WHERE workspace_id=$1 AND document_id=$2 AND version=$3`, workspaceID, ref.ID, number), ref.ID, number)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return store.VerificationKitDocument{}, err
			}
			versions = append(versions, version)
		}
		return store.SystemDesignKitDocument(doc, versions), nil
	}
	doc, err := getRequirementTx(ctx, tx, ref.ID)
	if err != nil {
		return store.VerificationKitDocument{}, err
	}
	versions := []core.RequirementVersion{}
	for _, number := range ref.WithCurrent(doc.CurrentVersion) {
		version, err := scanRequirementVersion(tx.QueryRow(ctx, requirementVersionSelect+` WHERE workspace_id=$1 AND requirement_id=$2 AND version=$3`, workspaceID, ref.ID, number), ref.ID, number)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return store.VerificationKitDocument{}, err
		}
		versions = append(versions, version)
	}
	return store.RequirementKitDocument(doc, versions), nil
}

// ApprovedVerificationKits implements store.VerificationKitProposalStore.
func (s *Store) ApprovedVerificationKits(ctx context.Context, repository string, kits []store.VerificationKitRef) (map[store.VerificationKitRef]store.VerificationKitProposal, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ApprovedVerificationKits")
	workspaceID := workspace(ctx)
	if workspaceID == "" {
		return nil, store.ErrWorkspaceRequired
	}
	digests := store.VerificationKitDigests(kits)
	if len(digests) == 0 {
		return map[store.VerificationKitRef]store.VerificationKitProposal{}, nil
	}
	rows, err := s.boundary.Query(ctx, kitProposalApproved, workspaceID, repository, digests)
	if err != nil {
		return nil, err
	}
	approved, err := scanKitProposals(rows, workspaceID)
	if err != nil {
		return nil, err
	}
	return store.LatestVerificationKitApprovals(kits, approved), nil
}

// ApprovedVerificationKitBaseline implements store.VerificationKitProposalStore.
func (s *Store) ApprovedVerificationKitBaseline(ctx context.Context, repository string) ([]store.VerificationKitProposal, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ApprovedVerificationKitBaseline")
	workspaceID := workspace(ctx)
	if workspaceID == "" {
		return nil, store.ErrWorkspaceRequired
	}
	rows, err := s.boundary.Query(ctx, kitProposalBaseline, workspaceID, repository)
	if err != nil {
		return nil, err
	}
	approved, err := scanKitProposals(rows, workspaceID)
	if err != nil {
		return nil, err
	}
	return store.SortVerificationKitBaseline(approved), nil
}

// MergedVerificationKitChanges implements store.VerificationKitProposalStore.
func (s *Store) MergedVerificationKitChanges(ctx context.Context, repository string) ([]store.VerificationKitChangeApproval, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "MergedVerificationKitChanges")
	workspaceID := workspace(ctx)
	if workspaceID == "" {
		return nil, store.ErrWorkspaceRequired
	}
	rows, err := s.boundary.Query(ctx, kitChangesMerged, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	merged := []store.MergedKitChange{}
	for rows.Next() {
		var row store.MergedKitChange
		if err := rows.Scan(&row.Event.ID, &row.Event.TaskID, &row.Event.Kind, &row.Event.ActorID, &row.Event.ActorRole, &row.Event.Payload, &row.Event.At, &row.ApprovedHead, &row.ReviewedHead); err != nil {
			return nil, err
		}
		merged = append(merged, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return store.MergedKitChangeApprovals(repository, merged), nil
}

// ListVerificationKitChangeEvents implements store.NextActionInputStore.
func (s *Store) ListVerificationKitChangeEvents(ctx context.Context, taskIDs []string) (map[string][]core.Event, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListVerificationKitChangeEvents")
	if len(taskIDs) == 0 {
		return map[string][]core.Event{}, nil
	}
	return collectKitChangeEvents(s.boundary.Query(ctx, kitChangeEvents, workspace(ctx), taskIDs, store.VerificationKitChangeEventKinds))
}

func collectKitChangeEvents(rows pgx.Rows, err error) (map[string][]core.Event, error) {
	if err != nil {
		return nil, err
	}
	events, err := pgx.CollectRows(rows, pgx.RowToStructByName[db.Event])
	if err != nil {
		return nil, err
	}
	out := map[string][]core.Event{}
	for _, row := range events {
		event := eventFromDB(row)
		out[event.TaskID] = append(out[event.TaskID], event)
	}
	return out, nil
}

// RejectKitChangeCommand sends an approved task back with a person's reason.
// The task's advisory lock covers the read of the decision and every write, so
// one of two competing decisions wins and the other changes nothing.
func (s *Store) RejectKitChangeCommand(ctx context.Context, lease taskops.TaskLease, request taskops.KitChangeRejection) (core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RejectKitChangeCommand")
	actor, err := store.PrepareVerificationKitRejection(ctx, request)
	if err != nil {
		return core.Task{}, err
	}
	if !lease.ValidForCommand(request.TaskID, taskops.RejectKitChangeCommand) {
		return core.Task{}, errors.New("kit change rejection requires a valid taskops lease")
	}
	var result core.Task
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockTaskOperationTx(ctx, tx, workspace(ctx), request.TaskID); err != nil {
			return err
		}
		row, err := q.GetTask(ctx, db.GetTaskParams{ID: request.TaskID, WorkspaceID: workspace(ctx)})
		if err != nil {
			return notFound(err, "task %s", request.TaskID)
		}
		before := taskFromDB(row)
		if request.JobID != "" {
			job, err := q.GetJob(ctx, db.GetJobParams{ID: request.JobID, WorkspaceID: workspace(ctx)})
			if err != nil || job.TaskID != request.TaskID || core.Stage(job.Stage) != core.StageReview {
				return fmt.Errorf("review job %s does not belong to task %s", request.JobID, request.TaskID)
			}
		}
		events, err := collectKitChangeEvents(tx.Query(ctx, kitChangeEvents, workspace(ctx), []string{request.TaskID}, store.VerificationKitChangeEventKinds))
		if err != nil {
			return err
		}
		count, err := q.CountEvents(ctx, db.CountEventsParams{TaskID: nullableText(request.TaskID), Kind: "pipeline.bounced", WorkspaceID: workspace(ctx)})
		if err != nil {
			return err
		}
		window, err := q.CountEventsSinceHumanIntervention(ctx, db.CountEventsSinceHumanInterventionParams{TaskID: nullableText(request.TaskID), Kind: "pipeline.bounced", WorkspaceID: workspace(ctx)})
		if err != nil {
			return err
		}
		plan, err := store.PlanVerificationKitRejection(before, events[request.TaskID], actor, request, int(count), int(window))
		if err != nil {
			return err
		}
		// The approval belongs to content that a person refused, so nothing can
		// merge on it later.
		if _, err = tx.Exec(ctx, kitChangeUnapprove, workspace(ctx), request.TaskID); err != nil {
			return err
		}
		result, err = s.applyChangesRequestedTx(ctx, tx, q, before, actor, plan)
		return err
	})
	return result, err
}
