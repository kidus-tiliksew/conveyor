package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/s2log"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

func (s *Store) ProposeDecision(ctx context.Context, decision core.Decision) (core.Decision, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ProposeDecision")
	decision, err := store.PrepareProposedDecision(decision)
	if err != nil {
		return decision, err
	}
	if err = store.CheckDecisionRepositories(ctx, s, decision); err != nil {
		return decision, err
	}
	err = s.documentTx(ctx, func(tx *sql.Tx) error {
		if decision.ID == "" {
			id, err := nextDecisionIDTx(ctx, tx)
			if err != nil {
				return err
			}
			decision.ID = id
		} else {
			n, _ := strconv.Atoi(strings.TrimPrefix(decision.ID, "DEC-"))
			if _, err := documentExec(ctx, tx, `INSERT INTO decision_sequences(workspace_id,high_water_mark) VALUES(?,?) ON DUPLICATE KEY UPDATE high_water_mark=GREATEST(high_water_mark,VALUES(high_water_mark))`, documentWorkspace(ctx), n); err != nil {
				return err
			}
		}

		var idCount int
		if err := documentRow(ctx, tx, `SELECT COUNT(*) FROM decisions WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), decision.ID).Scan(&idCount); err != nil {
			return err
		}
		if idCount > 0 {
			return store.ErrDecisionIDConflict
		}
		if decision.Supersedes != "" {
			var status string
			if err := documentRow(ctx, tx, `SELECT status FROM decisions WHERE workspace_id=? AND id=? FOR UPDATE`, documentWorkspace(ctx), decision.Supersedes).Scan(&status); err != nil {
				return notFound(err, "decision %s", decision.Supersedes)
			}
			if status != string(core.DecisionConfirmed) {
				return fmt.Errorf("%w: decision %s can supersede only a confirmed decision", store.ErrDecisionSupersessionConflict, decision.ID)
			}
		}
		if err := store.CheckDecisionRequirements(&decisionRows{ctx: ctx, tx: tx}, decision); err != nil {
			return err
		}
		decision.Workspace, decision.CreatedAt = documentWorkspace(ctx), time.Now().UTC()
		if err := insertDecisionTx(ctx, tx, decision); err != nil {
			return err
		}
		return insertWorkspaceEvent(ctx, tx, core.Event{Kind: "decision.proposed", Payload: core.JSONPayload(store.DecisionProposedPayload(documentWorkspace(ctx), decision))})
	})
	return decision.WithDefaults(), decisionProposalConflict(err, decision)
}

// decisionProposalConflict maps a duplicate of the decision's primary key or
// supersession key to its domain conflict and returns every other error
// unchanged.
func decisionProposalConflict(err error, decision core.Decision) error {
	if isDuplicateKey(err, "PRIMARY") {
		return fmt.Errorf("%w: %s", store.ErrDecisionIDConflict, decision.ID)
	}
	return decisionSupersessionConflict(err, decision)
}

// decisionSupersessionConflict maps a duplicate of the decision's supersession
// key to its domain conflict and returns every other error unchanged.
func decisionSupersessionConflict(err error, decision core.Decision) error {
	if isDuplicateKey(err, "decisions_confirmed_supersedes_key") {
		return fmt.Errorf("%w: %s", store.ErrDecisionSupersessionConflict, decision.Supersedes)
	}
	return err
}

func (s *Store) ConfirmDecision(ctx context.Context, id string) (core.Decision, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ConfirmDecision")
	var replaced string
	err := documentRow(ctx, s.db, `SELECT COALESCE(supersedes,'') FROM decisions WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), id).Scan(&replaced)
	if err != nil {
		return core.Decision{}, notFound(err, "decision %s", id)
	}
	var decision core.Decision
	err = s.replacementTx(ctx, replaced, func(tx *sql.Tx) error {
		var err error
		decision, err = scanDecision(documentRow(ctx, tx, decisionSelect+` WHERE workspace_id=? AND id=? FOR UPDATE`, documentWorkspace(ctx), id), id)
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
			if err = documentRow(ctx, tx, `SELECT status FROM decisions WHERE workspace_id=? AND id=? FOR UPDATE`, documentWorkspace(ctx), decision.Supersedes).Scan(&predecessorStatus); err != nil {
				return notFound(err, "decision %s", decision.Supersedes)
			}
			if predecessorStatus != string(core.DecisionConfirmed) {
				return fmt.Errorf("%w: %s is no longer confirmed", store.ErrDecisionSupersessionConflict, decision.Supersedes)
			}
			if _, err = documentExec(ctx, tx, `UPDATE decisions SET status='superseded',superseded_by=? WHERE workspace_id=? AND id=? AND status='confirmed'`, id, documentWorkspace(ctx), decision.Supersedes); err != nil {
				return err
			}
		}
		if _, err = documentExec(ctx, tx, `UPDATE decisions SET status='confirmed',confirmed_by=?,confirmed_at=? WHERE workspace_id=? AND id=?`, actor.ID, now, documentWorkspace(ctx), id); err != nil {
			return err
		}
		decision.Status, decision.ConfirmedBy, decision.ConfirmedAt = core.DecisionConfirmed, actor.ID, now
		if err = insertWorkspaceEvent(ctx, tx, core.Event{Kind: "decision.confirmed", Payload: core.JSONPayload(map[string]any{"workspace_id": documentWorkspace(ctx), "decision_id": id, "confirmed_by": actor.ID, "supersedes": decision.Supersedes})}); err != nil {
			return err
		}
		return recomputeDecisionSupersessionSweepTx(ctx, tx, decision)
	})
	if err != nil {
		return decision, decisionSupersessionConflict(err, decision)
	}
	decision, err = s.GetDecision(ctx, id)
	return decision, err
}

func (s *Store) DismissDecision(ctx context.Context, id string) (core.Decision, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "DismissDecision")
	var decision core.Decision
	err := s.documentTx(ctx, func(tx *sql.Tx) error {
		var err error
		decision, err = scanDecision(documentRow(ctx, tx, decisionSelect+` WHERE workspace_id=? AND id=? FOR UPDATE`, documentWorkspace(ctx), id), id)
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
		if _, err = documentExec(ctx, tx, `UPDATE decisions SET status='dismissed',dismissed_by=?,dismissed_at=? WHERE workspace_id=? AND id=?`, actor.ID, now, documentWorkspace(ctx), id); err != nil {
			return err
		}
		decision.Status, decision.DismissedBy, decision.DismissedAt = core.DecisionDismissed, actor.ID, now
		return insertWorkspaceEvent(ctx, tx, core.Event{Kind: "decision.dismissed", Payload: core.JSONPayload(map[string]any{"workspace_id": documentWorkspace(ctx), "decision_id": id, "dismissed_by": actor.ID, "supersedes": decision.Supersedes})})
	})
	if err == nil {
		decision, err = s.GetDecision(ctx, id)
	}
	return decision, err
}

const decisionSelect = `SELECT workspace_id,id,statement,context,alternatives_rejected,status,origin,coalesce(origin_session_id,''),coalesce(origin_task_id,''),coalesce(supersedes,''),coalesce(confirmed_by,''),confirmed_at,coalesce(dismissed_by,''),dismissed_at,coalesce(superseded_by,''),created_at,kind,summary,requirement_ids,governs,target_state,transition_rules,rollback_plan,author_kind,owner_kind,coalesce(adopted_by,''),adopted_at FROM decisions`

func scanDecision(row documentScanner, id string) (core.Decision, error) {
	var item core.Decision
	var status, origin string
	var confirmedAt, dismissedAt, adoptedAt *time.Time
	var requirementIDs, governs []byte
	err := row.Scan(&item.Workspace, &item.ID, &item.Statement, &item.Context, &item.AlternativesRejected, &status, &origin, &item.OriginSessionID, &item.OriginTaskID, &item.Supersedes, &item.ConfirmedBy, &confirmedAt, &item.DismissedBy, &dismissedAt, &item.SupersededBy, &item.CreatedAt,
		&item.Kind, &item.Summary, &requirementIDs, &governs, &item.TargetState, &item.TransitionRules, &item.RollbackPlan, &item.AuthorKind, &item.OwnerKind, &item.AdoptedBy, &adoptedAt)
	if errors.Is(err, sql.ErrNoRows) {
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
	item, err := scanDecision(documentRow(ctx, s.db, decisionSelect+` WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), id), id)
	if err != nil {
		return item, err
	}
	entries, err := s.listDecisionSupersessionSweeps(ctx, id)
	item.Sweep = decisionSupersessionSweep(entries)
	return item, err
}
func (s *Store) ListDecisions(ctx context.Context) ([]core.Decision, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListDecisions")
	rows, err := documentRows(ctx, s.db, decisionSelect+` WHERE workspace_id=? ORDER BY CAST(SUBSTRING(id,5) AS SIGNED)`, documentWorkspace(ctx))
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

// decisionCitationSourcesSQL selects the current confirmed version row of
// each unarchived requirement and System Design document by its primary key
// and tokenizes its content: DecisionCitationTokenClass becomes the
// separator "|", and the result is padded with the same separator so a whole
// token can only be found between separators. Only the columns membership
// needs are selected, and no document body leaves the database.
const decisionCitationSourcesSQL = `SELECT 'requirement' AS tier,r.id AS document_id,r.title AS title,r.current_version AS version,
	CONCAT('|',REGEXP_REPLACE(v.content,'` + core.DecisionCitationTokenClass + `','|','g'),'|') AS tokens
FROM requirements r
JOIN requirement_versions v ON v.workspace_id=r.workspace_id AND v.requirement_id=r.id AND v.version=r.current_version
WHERE r.workspace_id=? AND r.archived_at IS NULL AND v.confirmed
UNION ALL
SELECT 'system_design' AS tier,d.id AS document_id,d.title AS title,d.current_version AS version,
	CONCAT('|',REGEXP_REPLACE(v.content,'` + core.DecisionCitationTokenClass + `','|','g'),'|') AS tokens
FROM system_designs d
JOIN system_design_versions v ON v.workspace_id=d.workspace_id AND v.document_id=d.id AND v.version=d.current_version
WHERE d.workspace_id=? AND d.archived_at IS NULL AND v.confirmed`

// decisionCitationMembershipSQL finds a batch's whole token in tokenized
// content. A token may be bounded by a separator or by a hyphen, so the four
// prefix/suffix spellings are compared. BINARY makes both operands byte
// strings, so ASCII case is exact whatever the column's collation.
const decisionCitationMembershipSQL = `(LOCATE(BINARY(CONCAT('|',k.decision_id,'|')),BINARY(doc.tokens))>0
	OR LOCATE(BINARY(CONCAT('|',k.decision_id,'-')),BINARY(doc.tokens))>0
	OR LOCATE(BINARY(CONCAT('-',k.decision_id,'|')),BINARY(doc.tokens))>0
	OR LOCATE(BINARY(CONCAT('-',k.decision_id,'-')),BINARY(doc.tokens))>0)`

// decisionCitationChunkSQL renders one decision-citation statement for a
// bounded batch of decision IDs. Membership is a LOCATE test, not a regular
// expression, so each ID is a bound argument in a derived table joined to the
// tokenized sources. Arguments follow placeholder order: the workspace once
// for each source tier, then the batch's IDs (decisionCitationChunkArgs).
func decisionCitationChunkSQL(batch []string) string {
	var query strings.Builder
	query.WriteString(`SELECT k.decision_id,doc.tier,doc.document_id,doc.title,doc.version
FROM (`)
	query.WriteString(decisionCitationSourcesSQL)
	query.WriteString(`
) doc
JOIN (`)
	for i := range batch {
		if i > 0 {
			query.WriteString(" UNION ALL ")
		}
		query.WriteString(`SELECT ? AS decision_id`)
	}
	query.WriteString(`
) k ON `)
	query.WriteString(decisionCitationMembershipSQL)
	return query.String()
}

// decisionCitationChunkArgs returns decisionCitationChunkSQL's arguments in
// placeholder order.
func decisionCitationChunkArgs(workspace string, batch []string) []any {
	args := make([]any, 0, len(batch)+2)
	args = append(args, workspace, workspace)
	for _, id := range batch {
		args = append(args, id)
	}
	return args
}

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
	rows, err := documentRows(ctx, s.db, `SELECT id FROM decisions WHERE workspace_id=?`, documentWorkspace(ctx))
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
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	citations := []core.DecisionCitation{}
	for start := 0; start < len(decisionIDs); start += core.DecisionCitationChunk {
		batch := decisionIDs[start:min(start+core.DecisionCitationChunk, len(decisionIDs))]
		rows, err = documentRows(ctx, s.db, decisionCitationChunkSQL(batch), decisionCitationChunkArgs(documentWorkspace(ctx), batch)...)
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
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	core.SortDecisionCitations(citations)
	return citations, nil
}

// decisionCitationPageFromSQL is the selection that a citation page and its
// count share: every decision of the workspace with every live document that
// names it, one row for each pair. The workspace binds three times, for the
// requirements, the System Designs and the decisions. Only a canonical DEC-n ID
// matches, as in core.IsDecisionID, so a stored DEC-04 takes no citation: after
// "DEC-" come digits alone, at least one, and the first is not 0. BINARY makes
// each comparison one of bytes.
const decisionCitationPageFromSQL = `
FROM (` + decisionCitationSourcesSQL + `) doc
JOIN (SELECT id AS decision_id FROM decisions WHERE workspace_id=?) k ON ` + decisionCitationMembershipSQL + `
WHERE BINARY(LEFT(k.decision_id,4))=BINARY('DEC-')
	AND LENGTH(SUBSTRING(k.decision_id,5))>0 AND BINARY(SUBSTRING(k.decision_id,5,1))<>BINARY('0')
	AND BINARY(REGEXP_REPLACE(SUBSTRING(k.decision_id,5),'[^0-9]','','g'))=BINARY(SUBSTRING(k.decision_id,5))`

// decisionCitationPageSQL orders the selection as core.SortDecisionCitations
// does. A longer number is a larger one, so no ID is cast to a number, and
// every text key compares bytes.
const decisionCitationPageSQL = `SELECT k.decision_id,doc.tier,doc.document_id,doc.title,doc.version` + decisionCitationPageFromSQL + `
ORDER BY LENGTH(SUBSTRING(k.decision_id,5)),BINARY SUBSTRING(k.decision_id,5),
	CASE doc.tier WHEN 'requirement' THEN 0 ELSE 1 END,BINARY doc.title,BINARY doc.document_id
LIMIT ? OFFSET ?`

const decisionCitationCountSQL = `SELECT COUNT(*)` + decisionCitationPageFromSQL

// ListDecisionCitationPage reads one page of the workspace's citations and then
// counts all of them. Both statements match in the database, so only the page's
// metadata and one number leave it. Any failure discards both.
func (s *Store) ListDecisionCitationPage(ctx context.Context, page store.PageQuery) ([]core.DecisionCitation, int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListDecisionCitationPage")
	if err := page.Validate(); err != nil {
		return nil, 0, err
	}
	scope := documentWorkspace(ctx)
	rows, err := documentRows(ctx, s.db, decisionCitationPageSQL, scope, scope, scope, page.Limit, page.Offset)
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
	if err = rows.Err(); err != nil {
		return nil, 0, err
	}
	if err = rows.Close(); err != nil {
		return nil, 0, err
	}
	var total int
	if err = documentRow(ctx, s.db, decisionCitationCountSQL, scope, scope, scope).Scan(&total); err != nil {
		return nil, 0, err
	}
	return citations, total, nil
}

// ListDecisionPage reads one page of ListDecisions, then the supersession
// records of that page's decisions in one statement. The unpaged read loads no
// supersession record. An origin task filter narrows the count and the page
// alike, so the total stays exact.
func (s *Store) ListDecisionPage(ctx context.Context, page store.PageQuery, filter store.DecisionPageFilter) ([]core.Decision, int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListDecisionPage")
	where, args := ` WHERE workspace_id=?`, []any{documentWorkspace(ctx)}
	if filter.OriginTaskID != "" {
		where, args = where+` AND origin_task_id=?`, append(args, filter.OriginTaskID)
	}
	decisions, total, err := readDocumentWindow(ctx, s, page, documentWindow{
		selection: decisionSelect, table: `decisions`,
		where: where, order: `CAST(SUBSTRING(id,5) AS SIGNED),id`,
		args: args,
	}, func(rows *documentResultSet) (core.Decision, error) { return scanDecision(rows, "") })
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
// decisions, grouped by decision. No ID runs no statement. A page holds at
// most store.MaxTaskOperationsLimit IDs, so one statement binds them all.
func (s *Store) listPageDecisionSweeps(ctx context.Context, decisionIDs []string) (map[string][]core.DecisionSupersessionSweepEntry, error) {
	entries := map[string][]core.DecisionSupersessionSweepEntry{}
	if len(decisionIDs) == 0 {
		return entries, nil
	}
	args := []any{documentWorkspace(ctx)}
	for _, id := range padStrings(decisionIDs) {
		args = append(args, id)
	}
	rows, err := documentRows(ctx, s.db, decisionSupersessionSweepSelect+
		` WHERE workspace_id=? AND decision_id IN (`+paddedPlaceholders(len(decisionIDs))+`) ORDER BY decision_id,document_tier,document_id`, args...)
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
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if err = rows.Close(); err != nil {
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
	return decisionSupersessionSweepsFrom(ctx, s.db, decisionID)
}

// readDecisionTx reads the decision as GetDecision serves it, inside tx, so
// the answer of a write is what that write saved.
func readDecisionTx(ctx context.Context, tx *sql.Tx, id string) (core.Decision, error) {
	item, err := scanDecision(documentRow(ctx, tx, decisionSelect+` WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), id), id)
	if err != nil {
		return item, err
	}
	entries, err := decisionSupersessionSweepsFrom(ctx, tx, id)
	item.Sweep = decisionSupersessionSweep(entries)
	return item, err
}

func decisionSupersessionSweepsFrom(ctx context.Context, db s2log.Executor, decisionID string) ([]core.DecisionSupersessionSweepEntry, error) {
	rows, err := documentRows(ctx, db, decisionSupersessionSweepSelect+` WHERE workspace_id=? AND decision_id=? ORDER BY document_tier,document_id`, documentWorkspace(ctx), decisionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries := []core.DecisionSupersessionSweepEntry{}
	for rows.Next() {
		entry, e := scanDecisionSupersessionSweep(rows)
		if e != nil {
			return nil, e
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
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

func recomputeDecisionSupersessionSweepTx(ctx context.Context, tx *sql.Tx, decision core.Decision) error {
	if decision.Supersedes == "" {
		return nil
	}
	rows, err := documentRows(ctx, tx, `SELECT 'requirement',r.id,v.content FROM requirements r JOIN requirement_versions v ON v.workspace_id=r.workspace_id AND v.requirement_id=r.id AND v.version=r.current_version WHERE r.workspace_id=? AND r.archived_at IS NULL AND v.confirmed
 UNION ALL SELECT 'system_design',d.id,v.content FROM system_designs d JOIN system_design_versions v ON v.workspace_id=d.workspace_id AND v.document_id=d.id AND v.version=d.current_version WHERE d.workspace_id=? AND d.archived_at IS NULL AND v.confirmed
 UNION ALL SELECT 'reference_document',d.id,v.content FROM reference_documents d JOIN reference_document_versions v ON v.workspace_id=d.workspace_id AND v.document_id=d.id AND v.version=d.current_version WHERE d.workspace_id=? AND d.deleted_at IS NULL`, documentWorkspace(ctx), documentWorkspace(ctx), documentWorkspace(ctx))
	if err != nil {
		return err
	}
	type doc struct{ tier, id, content string }
	var docs []doc
	for rows.Next() {
		var d doc
		if err = rows.Scan(&d.tier, &d.id, &d.content); err != nil {
			rows.Close()
			return err
		}
		docs = append(docs, d)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, d := range docs {
		if err = recomputeDecisionSweepsForDocumentTx(ctx, tx, d.tier, d.id, d.content); err != nil {
			return err
		}
	}
	return nil
}

// citedDecisionIDsTx returns the workspace decisions that confirmed content
// names as whole tokens, in numeric order, read with one keyed query inside
// the confirming transaction (component-document-corpus; DEC-90(2);
// req-260802-72fc68 AC-6.3).
func citedDecisionIDsTx(ctx context.Context, tx *sql.Tx, content string) ([]string, error) {
	tokens := core.DecisionTokens(content)
	if len(tokens) == 0 {
		return tokens, nil
	}
	rows, err := documentBatchRows(ctx, tx, `SELECT id FROM decisions WHERE workspace_id=? AND id IN (%s)`, documentWorkspace(ctx), tokens)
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

func recomputeDecisionSweepsForDocumentTx(ctx context.Context, tx *sql.Tx, tier, documentID, content string) error {
	rows, err := documentRows(ctx, tx, `SELECT id,supersedes FROM decisions WHERE workspace_id=? AND supersedes IS NOT NULL AND confirmed_at IS NOT NULL`, documentWorkspace(ctx))
	if err != nil {
		return err
	}
	type pair struct{ id, supersedes string }
	var decisions []pair
	for rows.Next() {
		var d pair
		if err = rows.Scan(&d.id, &d.supersedes); err != nil {
			rows.Close()
			return err
		}
		decisions = append(decisions, d)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	actor, now := store.ActorFromContext(ctx), time.Now().UTC()
	for _, d := range decisions {
		current, e := scanDecisionSupersessionSweep(documentRow(ctx, tx, decisionSupersessionSweepSelect+` WHERE workspace_id=? AND decision_id=? AND document_tier=? AND document_id=? FOR UPDATE`, documentWorkspace(ctx), d.id, tier, documentID))
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		cited := regexp.MustCompile(`\b` + regexp.QuoteMeta(d.supersedes) + `\b`).MatchString(content)
		kind := ""
		if cited && (errors.Is(e, sql.ErrNoRows) || current.Status == core.DecisionSweepAutoCleared) {
			// The locked row's prior state names the transition: a first
			// insert opens, an auto_cleared row reopens
			// (component-document-corpus).
			kind = "decision.supersession_sweep_opened"
			if e == nil {
				kind = "decision.supersession_sweep_reopened"
			}
			current = core.DecisionSupersessionSweepEntry{DecisionID: d.id, SupersededDecisionID: d.supersedes, DocumentTier: tier, DocumentID: documentID, Status: core.DecisionSweepOpen, DetectedBy: actor.ID, DetectedAt: now}
			_, err = documentExec(ctx, tx, `INSERT INTO decision_supersession_sweeps(workspace_id,decision_id,superseded_decision_id,document_tier,document_id,status,detected_by,detected_at) VALUES(?,?,?,?,?,'open',?,?) ON DUPLICATE KEY UPDATE status='open',detected_by=VALUES(detected_by),detected_at=VALUES(detected_at),resolved_by='',resolved_at=NULL`, documentWorkspace(ctx), d.id, d.supersedes, tier, documentID, actor.ID, now)
		} else if !cited && e == nil && current.Status == core.DecisionSweepOpen {
			current.Status, current.ResolvedBy, current.ResolvedAt = core.DecisionSweepAutoCleared, actor.ID, now
			_, err = documentExec(ctx, tx, `UPDATE decision_supersession_sweeps SET status='auto_cleared',resolved_by=?,resolved_at=? WHERE workspace_id=? AND decision_id=? AND document_tier=? AND document_id=?`, actor.ID, now, documentWorkspace(ctx), d.id, tier, documentID)
			kind = "decision.supersession_sweep_auto_cleared"
		}
		if err != nil {
			return err
		}
		if kind != "" {
			if err = insertWorkspaceEvent(ctx, tx, core.Event{Kind: kind, Payload: core.JSONPayload(current)}); err != nil {
				return err
			}
		}
	}
	return nil
}

// clearArchivedDecisionSweepsTx clears the open flags of one archived document.
// An archived document governs nothing, so nobody has to answer them. Dismissed
// and cleared flags keep their recorded state.
func clearArchivedDecisionSweepsTx(ctx context.Context, tx *sql.Tx, tier, documentID string, resolvedAt time.Time) error {
	rows, err := documentRows(ctx, tx, decisionSupersessionSweepSelect+` WHERE workspace_id=? AND document_tier=? AND document_id=? AND status='open' FOR UPDATE`, documentWorkspace(ctx), tier, documentID)
	if err != nil {
		return err
	}
	var open []core.DecisionSupersessionSweepEntry
	for rows.Next() {
		entry, scanErr := scanDecisionSupersessionSweep(rows)
		if scanErr != nil {
			rows.Close()
			return scanErr
		}
		open = append(open, entry)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	actor := store.ActorFromContext(ctx)
	for _, entry := range open {
		result, err := documentExec(ctx, tx, `UPDATE decision_supersession_sweeps SET status='auto_cleared',resolved_by=?,resolved_at=? WHERE workspace_id=? AND decision_id=? AND document_tier=? AND document_id=? AND status='open'`, actor.ID, resolvedAt, documentWorkspace(ctx), entry.DecisionID, tier, documentID)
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
		entry.Status, entry.ResolvedBy, entry.ResolvedAt = core.DecisionSweepAutoCleared, actor.ID, resolvedAt
		if err = insertWorkspaceEvent(ctx, tx, core.Event{Kind: "decision.supersession_sweep_auto_cleared", Payload: core.JSONPayload(entry)}); err != nil {
			return err
		}
	}
	return nil
}

// recheckRestoredDocumentSweepsTx checks a restored document's confirmed text
// against every confirmed replacing decision. That includes a decision
// confirmed during the archive, whose own scan skipped the document. A document
// with no confirmed version has no text that counts, so it gets no flag.
func recheckRestoredDocumentSweepsTx(ctx context.Context, tx *sql.Tx, tier, documentID string, version int) error {
	if version <= 0 {
		return nil
	}
	query := `SELECT content FROM requirement_versions WHERE workspace_id=? AND requirement_id=? AND version=? AND confirmed`
	if tier == core.DecisionSweepTierSystemDesign {
		query = `SELECT content FROM system_design_versions WHERE workspace_id=? AND document_id=? AND version=? AND confirmed`
	}
	var content string
	if err := documentRow(ctx, tx, query, documentWorkspace(ctx), documentID, version).Scan(&content); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%s %s current version %d is not confirmed", tier, documentID, version)
		}
		return err
	}
	return recomputeDecisionSweepsForDocumentTx(ctx, tx, tier, documentID, content)
}

// lockArchiveAndDecisionsTx puts a person's archive or restore, the start-up
// repair and a decision's confirmation in one order for the workspace. Without
// it, a decision confirmed beside a restore could miss the document while the
// restore misses the decision, and no flag would open. The document lock that
// documentTx takes is not enough here: its row can sit on another partition and
// be released before the earlier holder's rows are visible. The workspace row
// shares the partition of the decisions, documents, flags and drift, so holding
// it proves that they are visible.
func lockArchiveAndDecisionsTx(ctx context.Context, tx *sql.Tx) error {
	var locked string
	if err := documentRow(ctx, tx, `SELECT id FROM workspaces WHERE id=? FOR UPDATE`, documentWorkspace(ctx)).Scan(&locked); err != nil {
		return notFound(err, "workspace %s", documentWorkspace(ctx))
	}
	return nil
}

func (s *Store) DismissDecisionSupersessionSweep(ctx context.Context, decisionID, documentTier, documentID string) (core.DecisionSupersessionSweepEntry, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "DismissDecisionSupersessionSweep")
	var entry core.DecisionSupersessionSweepEntry
	err := s.documentTx(ctx, func(tx *sql.Tx) error {
		actor, now := store.ActorFromContext(ctx), time.Now().UTC()
		current, err := scanDecisionSupersessionSweep(documentRow(ctx, tx, decisionSupersessionSweepSelect+` WHERE workspace_id=? AND decision_id=? AND document_tier=? AND document_id=? FOR UPDATE`, documentWorkspace(ctx), decisionID, documentTier, documentID))
		if errors.Is(err, sql.ErrNoRows) {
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
		_, err = documentExec(ctx, tx, `UPDATE decision_supersession_sweeps SET status='dismissed',resolved_by=?,resolved_at=? WHERE workspace_id=? AND decision_id=? AND document_tier=? AND document_id=?`, actor.ID, now, documentWorkspace(ctx), decisionID, documentTier, documentID)
		entry = current
		entry.Status, entry.ResolvedBy, entry.ResolvedAt = core.DecisionSweepDismissed, actor.ID, now
		if err != nil {
			return err
		}
		return insertWorkspaceEvent(ctx, tx, core.Event{Kind: "decision.supersession_sweep_dismissed", Payload: core.JSONPayload(entry)})
	})
	return entry, err
}

func nullString(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}
