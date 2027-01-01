package singlestore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/s2log"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

var _ store.VerificationKitProposalStore = (*Store)(nil)

const (
	kitProposalColumns   = `id, repository, source_sha, kit_id, kit_digest, scenario, expected_result, targets, proposed_by, created_at, state, decided_by, decided_at, decision_reason`
	kitProposalWorkspace = `SELECT id FROM workspaces WHERE id=?`
	// The ID is the digest of the whole proposal, so a conflict is always an
	// identical retry.
	kitProposalInsert   = `INSERT INTO verification_kit_proposals (workspace_id, id, repository, source_sha, kit_id, kit_digest, scenario, expected_result, targets, kit, proposed_by, created_at, state, decision_reason) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', '')`
	kitProposalSelect   = `SELECT kit, ` + kitProposalColumns + ` FROM verification_kit_proposals WHERE workspace_id=? AND id=?`
	kitProposalMatch    = ` FROM verification_kit_proposals WHERE workspace_id=? AND (?='' OR state=?) AND (?='' OR repository=?)`
	kitProposalCount    = `SELECT COUNT(*)` + kitProposalMatch
	kitProposalPage     = `SELECT ` + kitProposalColumns + kitProposalMatch + ` ORDER BY created_at DESC, id LIMIT ? OFFSET ?`
	kitProposalApproved = `SELECT ` + kitProposalColumns + ` FROM verification_kit_proposals WHERE workspace_id=? AND repository=? AND state='approved' AND kit_digest IN (`
	kitProposalBaseline = `SELECT ` + kitProposalColumns + ` FROM verification_kit_proposals WHERE workspace_id=? AND repository=? AND state='approved'`
	kitChangesMerged    = `SELECT e.id, e.task_id, e.kind, e.actor_id, e.actor_role, e.payload_json, e.at, t.approved_head_sha, t.reviewed_head_sha FROM events_columnstore e JOIN tasks t ON t.workspace_id=e.workspace_id AND t.id=e.task_id WHERE t.workspace_id=? AND t.state='merged' AND e.event_shard_key=e.task_id AND e.kind='verification_kit.change_approved' ORDER BY e.at, e.id`
	kitProposalDecide   = `UPDATE verification_kit_proposals SET state=?, decided_by=?, decided_at=?, decision_reason=? WHERE workspace_id=? AND id=? AND state='pending'`
)

// scanKitProposal reads the shared columns. kit is nil for a read that leaves
// the kit entry out.
func scanKitProposal(row interface{ Scan(...any) error }, workspaceID string, kit *string) (store.VerificationKitProposal, error) {
	p := store.VerificationKitProposal{WorkspaceID: workspaceID}
	var targets string
	var decidedAt sql.NullTime
	fields := []any{&p.ID, &p.Repository, &p.SourceSHA, &p.KitID, &p.KitDigest, &p.Scenario, &p.ExpectedResult, &targets, &p.ProposedBy, &p.CreatedAt, &p.State, &p.DecidedBy, &decidedAt, &p.DecisionReason}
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
	if decidedAt.Valid {
		at := decidedAt.Time.UTC()
		p.DecidedAt = &at
	}
	return p, json.Unmarshal([]byte(targets), &p.Targets)
}

func scanKitProposals(rows *documentResultSet, workspaceID string) ([]store.VerificationKitProposal, error) {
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
	ws, err := workspace(ctx)
	if err != nil {
		return store.VerificationKitProposal{}, false, err
	}
	p, err := store.PrepareVerificationKitProposal(ctx, ws, in)
	if err != nil {
		return store.VerificationKitProposal{}, false, err
	}
	created := false
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		var found string
		if err := tx.QueryRowContext(ctx, kitProposalWorkspace, p.WorkspaceID).Scan(&found); err != nil {
			return notFound(err, "workspace %s", p.WorkspaceID)
		}
		_, err := tx.ExecContext(ctx, kitProposalInsert, p.WorkspaceID, p.ID, p.Repository, p.SourceSHA, p.KitID, p.KitDigest, p.Scenario, p.ExpectedResult, string(core.JSONPayload(p.Targets)), string(p.Kit), p.ProposedBy, p.CreatedAt)
		if created = err == nil; isDuplicateKey(err, "PRIMARY") {
			var kit string
			p, err = scanKitProposal(tx.QueryRowContext(ctx, kitProposalSelect, p.WorkspaceID, p.ID), p.WorkspaceID, &kit)
			return err
		}
		if err != nil {
			return err
		}
		return insertWorkspaceEvent(ctx, tx, store.VerificationKitProposalEvent(p))
	})
	if err != nil {
		return store.VerificationKitProposal{}, false, err
	}
	return p, created, nil
}

// ListVerificationKitProposals implements store.VerificationKitProposalStore.
func (s *Store) ListVerificationKitProposals(ctx context.Context, query store.VerificationKitProposalQuery) (store.VerificationKitProposalPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListVerificationKitProposals")
	workspaceID, err := workspace(ctx)
	if err != nil {
		return store.VerificationKitProposalPage{}, err
	}
	query = query.Normalized()
	var page store.VerificationKitProposalPage
	if err := backendRow(ctx, s.db, kitProposalCount, workspaceID, string(query.State), string(query.State), query.Repository, query.Repository).Scan(&page.Total); err != nil {
		return store.VerificationKitProposalPage{}, err
	}
	rows, err := backendRows(ctx, s.db, kitProposalPage, workspaceID, string(query.State), string(query.State), query.Repository, query.Repository, query.Limit, query.Offset)
	if err != nil {
		return store.VerificationKitProposalPage{}, err
	}
	page.Items, err = scanKitProposals(rows, workspaceID)
	return page, err
}

// GetVerificationKitProposal implements store.VerificationKitProposalStore.
func (s *Store) GetVerificationKitProposal(ctx context.Context, id string) (store.VerificationKitProposal, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetVerificationKitProposal")
	workspaceID, err := workspace(ctx)
	if err != nil {
		return store.VerificationKitProposal{}, err
	}
	var kit string
	p, err := scanKitProposal(backendRow(ctx, s.db, kitProposalSelect, workspaceID, id), workspaceID, &kit)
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
	workspaceID, err := workspace(ctx)
	if err != nil {
		return store.VerificationKitProposal{}, err
	}
	var decided store.VerificationKitProposal
	// Every document write takes the corpus lock, and an approval reads documents.
	transaction := s.withTx
	if decision.State == store.VerificationKitApproved {
		transaction = s.documentTx
	}
	err = transaction(ctx, func(tx *sql.Tx) error {
		var documents []store.VerificationKitDocument
		if decision.State == store.VerificationKitApproved {
			var err error
			if documents, err = lockKitTargets(ctx, tx, workspaceID, decision.ProposalID); err != nil {
				return err
			}
		}
		var kit string
		stored, err := scanKitProposal(tx.QueryRowContext(ctx, kitProposalSelect+` FOR UPDATE`, workspaceID, decision.ProposalID), workspaceID, &kit)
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
		updated, err := tx.ExecContext(ctx, kitProposalDecide, string(decided.State), decided.DecidedBy, *decided.DecidedAt, decided.DecisionReason, workspaceID, decided.ID)
		if err != nil {
			return err
		}
		if changed, err := updated.RowsAffected(); err != nil {
			return err
		} else if changed != 1 {
			return store.ErrVerificationKitProposalDecided
		}
		return insertWorkspaceEvent(ctx, tx, store.VerificationKitProposalEvent(decided))
	})
	if err != nil {
		return store.VerificationKitProposal{}, err
	}
	return decided, nil
}

// lockKitTargets locks every document that the proposal pins and reads it as
// committed. The pins of a stored proposal never change, so they need no lock.
func lockKitTargets(ctx context.Context, tx *sql.Tx, workspaceID, proposalID string) ([]store.VerificationKitDocument, error) {
	// Each confirmation that can lock several documents takes this lock first,
	// so no such write waits for this one while this one waits for it.
	if err := lockArchiveAndDecisionsTx(ctx, tx); err != nil {
		return nil, err
	}
	proposal, err := scanKitProposal(tx.QueryRowContext(ctx, kitProposalSelect, workspaceID, proposalID), workspaceID, new(string))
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

func lockKitDocument(ctx context.Context, tx *sql.Tx, workspaceID string, ref store.VerificationKitDocumentRef) (store.VerificationKitDocument, error) {
	table := "requirements"
	if ref.Kind == verification.PinSystemDesign {
		table = "system_designs"
	}
	var locked string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM `+table+` WHERE workspace_id=? AND id=? FOR UPDATE`, workspaceID, ref.ID).Scan(&locked); errors.Is(err, sql.ErrNoRows) {
		return store.VerificationKitDocument{}, nil
	} else if err != nil {
		return store.VerificationKitDocument{}, err
	}
	if ref.Kind == verification.PinSystemDesign {
		doc, err := scanSystemDesign(documentRow(ctx, tx, systemDesignSelect+` WHERE workspace_id=? AND id=?`, workspaceID, ref.ID), ref.ID)
		if err != nil {
			return store.VerificationKitDocument{}, err
		}
		versions := []core.SystemDesignVersion{}
		for _, number := range ref.WithCurrent(doc.CurrentVersion) {
			version, err := scanSystemDesignVersion(documentRow(ctx, tx, systemDesignVersionSelect+` WHERE workspace_id=? AND document_id=? AND version=?`, workspaceID, ref.ID, number), ref.ID, number)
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
		version, err := scanRequirementVersion(documentRow(ctx, tx, requirementVersionSelect+` WHERE workspace_id=? AND requirement_id=? AND version=?`, workspaceID, ref.ID, number), ref.ID, number)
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
	workspaceID, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	digests := store.VerificationKitDigests(kits)
	if len(digests) == 0 {
		return map[store.VerificationKitRef]store.VerificationKitProposal{}, nil
	}
	placeholders, listed := feedbackList(digests)
	rows, err := backendRows(ctx, s.db, kitProposalApproved+placeholders+`)`, append([]any{workspaceID, repository}, listed...)...)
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
	workspaceID, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := backendRows(ctx, s.db, kitProposalBaseline, workspaceID, repository)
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
	workspaceID, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := backendRows(ctx, s.db, kitChangesMerged, workspaceID)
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
	return kitChangeEvents(ctx, s.db, taskIDs)
}

// kitChangeEvents serves the next action and the rejection, so both judge the
// same records.
func kitChangeEvents(ctx context.Context, from s2log.Executor, taskIDs []string) (map[string][]core.Event, error) {
	out := map[string][]core.Event{}
	if len(taskIDs) == 0 {
		return out, nil
	}
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	args := append([]any{ws}, taskMapArgs(taskIDs)...)
	args = append(args, taskMapArgs(store.VerificationKitChangeEventKinds)...)
	rows, err := documentRows(ctx, from, `SELECT id,COALESCE(task_id,''),COALESCE(job_id,''),kind,actor_id,actor_role,payload_json,at FROM events_columnstore
WHERE workspace_id=? AND event_shard_key=task_id AND task_id IN (`+taskMapMarks(len(taskIDs))+`) AND kind IN (`+taskMapMarks(len(store.VerificationKitChangeEventKinds))+`)
ORDER BY task_id,at,id`, args...)
	if err != nil {
		return nil, err
	}
	events, err := scanDocumentEvents(rows)
	if err != nil {
		return nil, err
	}
	for _, event := range events {
		out[event.TaskID] = append(out[event.TaskID], event)
	}
	return out, nil
}

// RejectKitChangeCommand sends an approved task back with a person's reason.
// It decides from the locked task row, so one of two competing decisions wins
// and the other changes nothing.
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
	err = s.taskTx(ctx, request.TaskID, func(tx *sql.Tx) error {
		before, err := lockedTaskRow(ctx, tx, request.TaskID)
		if err != nil {
			return err
		}
		if request.JobID != "" {
			job, err := scanJob(documentRow(ctx, tx, `SELECT `+jobColumns+` FROM jobs WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), request.JobID))
			if err != nil || job.TaskID != request.TaskID || job.Stage != core.StageReview {
				return fmt.Errorf("review job %s does not belong to task %s", request.JobID, request.TaskID)
			}
		}
		events, err := kitChangeEvents(ctx, tx, []string{request.TaskID})
		if err != nil {
			return err
		}
		count, window, err := bounceCountsTx(ctx, tx, request.TaskID)
		if err != nil {
			return err
		}
		plan, err := store.PlanVerificationKitRejection(before, events[request.TaskID], actor, request, count, window)
		if err != nil {
			return err
		}
		// The approval belongs to content that a person refused, so nothing can
		// merge on it later.
		if err = taskWrite(ctx, tx, request.TaskID, map[string]any{"approved_head_sha": "", "approval_stale": false, "check_status_deadline": nil}); err != nil {
			return err
		}
		before.ApprovedHeadSHA, before.ApprovalStale, before.CheckStatusDeadline = "", false, nil
		result, err = s.applyChangesRequestedTx(ctx, tx, before, actor, plan)
		return err
	})
	return result, err
}
