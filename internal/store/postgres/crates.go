package postgres

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

var _ store.CrateStore = (*Store)(nil)

// crateColumns reads one crate row. The date reads back as YYYY-MM-DD text.
const crateColumns = `id, name, to_char(target_date, 'YYYY-MM-DD'), branch, state, created_by, created_at, closed_at, consolidation_task_id`

func scanCrate(row pgx.Row, workspaceID string) (store.Crate, error) {
	var crate store.Crate
	var targetDate pgtype.Text
	var branch, consolidationTaskID pgtype.Text
	var state string
	var createdAt time.Time
	var closedAt pgtype.Timestamptz
	if err := row.Scan(&crate.ID, &crate.Name, &targetDate, &branch, &state, &crate.CreatedBy, &createdAt, &closedAt, &consolidationTaskID); err != nil {
		return store.Crate{}, err
	}
	crate.Workspace = workspaceID
	crate.State = store.CrateState(state)
	crate.CreatedAt = createdAt.UTC()
	if targetDate.Valid {
		date := targetDate.String
		crate.TargetDate = &date
	}
	if branch.Valid {
		value := branch.String
		crate.Branch = &value
	}
	if consolidationTaskID.Valid {
		value := consolidationTaskID.String
		crate.ConsolidationTaskID = &value
	}
	if closedAt.Valid {
		at := closedAt.Time.UTC()
		crate.ClosedAt = &at
	}
	crate.RequirementIDs = []string{}
	return crate, nil
}

// CreateCrate implements store.CrateStore. The requirement validation, the
// record, its declared list, and its crate.created event share one
// transaction, so a refusal records nothing (component-crates invariants 4,
// 5, and 8; req-crates AC-1.1, AC-1.3).
func (s *Store) CreateCrate(ctx context.Context, input store.CrateInput) (store.Crate, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateCrate")
	actor, err := store.RequireActor(ctx)
	if err != nil {
		return store.Crate{}, err
	}
	if input, err = store.NormalizeCrateInput(input); err != nil {
		return store.Crate{}, err
	}
	workspaceID := workspace(ctx)
	crate := newCrate(actor, workspaceID, input)
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error { return createCrateTx(ctx, tx, q, actor, input, &crate) })
	if err != nil {
		return store.Crate{}, err
	}
	store.ApplyCrateCounts(&crate, nil)
	return crate, nil
}

func newCrate(actor store.Actor, workspaceID string, input store.CrateInput) store.Crate {
	return store.Crate{
		ID: store.NewCrateID(), Workspace: workspaceID, Name: input.Name, TargetDate: input.TargetDate, Branch: input.Branch, State: store.CrateOpen,
		CreatedBy: actor.ID, CreatedAt: store.CrateTime(time.Now()), RequirementIDs: append([]string{}, input.RequirementIDs...),
	}
}

// createCrateTx stores a crate from newCrate and sets its branch.
func createCrateTx(ctx context.Context, tx pgx.Tx, q *db.Queries, actor store.Actor, input store.CrateInput, crate *store.Crate) error {
	workspaceID := crate.Workspace
	if _, err := validateTaskContextTx(ctx, tx, workspaceID, store.TaskContextInput{RequirementIDs: input.RequirementIDs}); err != nil {
		return err
	}
	crate.Branch = input.Branch
	if input.Branch != nil || input.AutoBranch {
		if err := lockCrateBranches(ctx, tx, workspaceID); err != nil {
			return err
		}
	}
	if input.AutoBranch && input.Branch == nil {
		// The collision read runs after the lock as a new READ
		// COMMITTED statement, so it sees every branch a competitor
		// committed.
		taken, err := crateBranchesTx(ctx, tx, workspaceID)
		if err != nil {
			return err
		}
		if crate.Branch, err = store.ResolveAutoCrateBranch(crate.Name, crate.ID, taken, input.BaseBranches); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO crates (workspace_id, id, name, target_date, state, created_by, created_at, branch)
VALUES ($1, $2, $3, $4::text::date, 'open', $5, $6, $7)`, workspaceID, crate.ID, crate.Name, crate.TargetDate, crate.CreatedBy, crate.CreatedAt, crate.Branch); err != nil {
		return err
	}
	if err := replaceCrateRequirementsTx(ctx, tx, workspaceID, crate.ID, crate.RequirementIDs); err != nil {
		return err
	}
	_, err := insertWorkspaceEventRow(ctx, q, db.InsertWorkspaceEventParams{
		WorkspaceID: workspaceID, Kind: store.CrateCreatedEvent, ActorID: actor.ID, ActorRole: string(actor.Role),
		PayloadJson: store.CrateCreatedPayload(*crate), At: timestamp(crate.CreatedAt),
	})
	return err
}

// lockCrateBranches takes the transaction advisory lock that serializes
// every crate branch allocation of one workspace (component-crates invariant
// 43; DEC-164(2)).
func lockCrateBranches(ctx context.Context, tx pgx.Tx, workspaceID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('conveyor:crate-branch:' || $1, 0))`, workspaceID)
	return err
}

// crateBranchesTx reads the non-null branch of every open and closed crate
// of the workspace. A query, scan, or iteration failure fails the read, so a
// failed read never counts as no collision.
func crateBranchesTx(ctx context.Context, tx pgx.Tx, workspaceID string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT branch FROM crates WHERE workspace_id=$1 AND branch IS NOT NULL`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var branches []string
	for rows.Next() {
		var branch string
		if err := rows.Scan(&branch); err != nil {
			return nil, err
		}
		branches = append(branches, branch)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return branches, nil
}

// UpdateCrate implements store.CrateStore. The crate row lock serializes the
// edit with a join and with intake, which lock the crate FOR NO KEY UPDATE,
// so a closed crate never gains a task (component-crates invariant 6), and a
// crate never takes a branch while a task from a second repository joins.
func (s *Store) UpdateCrate(ctx context.Context, id string, patch store.CratePatch) (store.Crate, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "UpdateCrate")
	actor, err := store.RequireActor(ctx)
	if err != nil {
		return store.Crate{}, err
	}
	if patch, err = store.NormalizeCratePatch(patch); err != nil {
		return store.Crate{}, err
	}
	workspaceID := workspace(ctx)
	id = strings.TrimSpace(id)
	var result store.Crate
	// Member FOR NO KEY UPDATE NOWAIT reports lock_not_available, already
	// translated to store.ErrRetryable. retargetCrateMembersTx wraps that
	// as errCrateLockUnavailable. Retry the whole transaction a bounded
	// number of times, then store.ErrRetryable.
	for attempt := 1; attempt <= crateUpdateAttempts; attempt++ {
		err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
			current, err := scanCrate(tx.QueryRow(ctx, `SELECT `+crateColumns+` FROM crates WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspaceID, id), workspaceID)
			if errors.Is(err, pgx.ErrNoRows) {
				return &store.CrateNotFoundError{ID: id}
			}
			if err != nil {
				return err
			}
			if current.RequirementIDs, err = crateRequirementIDsTx(ctx, tx, workspaceID, id); err != nil {
				return err
			}
			if patch.RequirementIDs != nil {
				if _, err := validateTaskContextTx(ctx, tx, workspaceID, store.TaskContextInput{RequirementIDs: *patch.RequirementIDs}); err != nil {
					return err
				}
			}
			if patch.BranchSet && patch.Branch != nil && (current.Branch == nil || *current.Branch != *patch.Branch) {
				// An edit that sets a new branch takes the workspace branch
				// lock after the crate row lock, the same order every edit
				// uses, so it serializes with generated branch allocation
				// (component-crates invariant 43).
				if err := lockCrateBranches(ctx, tx, workspaceID); err != nil {
					return err
				}
			}
			now := time.Now()
			next, kind, payload := store.ApplyCratePatch(current, patch, now)
			if next.Branch != nil && (current.Branch == nil || *current.Branch != *next.Branch) {
				// Every join holds the crate row lock that this edit holds,
				// so this read sees each committed member and no new one
				// arrives before the commit.
				repos, err := crateRepositoriesTx(ctx, tx, workspaceID, id)
				if err != nil {
					return err
				}
				if err := store.CheckCrateBranchRepositories(id, next.Branch, repos); err != nil {
					return err
				}
			}
			if patch.ConsolidationTaskID != nil {
				memberOf, err := lockTaskMembershipTx(ctx, tx, workspaceID, *patch.ConsolidationTaskID)
				if err != nil {
					return err
				}
				if err := store.CheckCrateConsolidationTask(next, *patch.ConsolidationTaskID, memberOf); err != nil {
					return err
				}
			}
			if kind != "" {
				if next.Branch != nil && (current.Branch == nil || *current.Branch != *next.Branch) {
					retargets, err := retargetCrateMembersTx(ctx, tx, workspaceID, id, current.Branch, *next.Branch, patch.RepoBases)
					if err != nil {
						return err
					}
					payload = store.AttachCrateRetargetedTasks(payload, retargets)
				}
				if _, err := tx.Exec(ctx, `UPDATE crates SET name=$3, target_date=$4::text::date, state=$5, closed_at=$6, branch=$7, consolidation_task_id=$8
WHERE workspace_id=$1 AND id=$2`, workspaceID, id, next.Name, next.TargetDate, string(next.State), next.ClosedAt, next.Branch, next.ConsolidationTaskID); err != nil {
					return err
				}
				if patch.RequirementIDs != nil {
					if err := replaceCrateRequirementsTx(ctx, tx, workspaceID, id, next.RequirementIDs); err != nil {
						return err
					}
				}
				if _, err := insertWorkspaceEventRow(ctx, q, db.InsertWorkspaceEventParams{
					WorkspaceID: workspaceID, Kind: kind, ActorID: actor.ID, ActorRole: string(actor.Role),
					PayloadJson: payload, At: timestamp(store.CrateTime(now)),
				}); err != nil {
					return err
				}
				if kind == store.CrateClosedEvent {
					// Closing the crate revokes its reply link in this
					// transaction, after the close event. Every lock above
					// keeps its order, and the reply-link row lock comes last
					// (component-reply-links invariant 4; req-production-feedback
					// AC-9.6).
					if _, err := revokeReplyLinkTx(ctx, tx, q, workspaceID, id, actor, store.CrateTime(now), true); err != nil {
						return err
					}
				}
			}
			members, err := crateMembersTx(ctx, tx, workspaceID, id)
			if err != nil {
				return err
			}
			store.ApplyCrateCounts(&next, members)
			result = next
			return nil
		})
		if !errors.Is(err, errCrateLockUnavailable) {
			break
		}
		if attempt == crateUpdateAttempts {
			return store.Crate{}, store.ErrRetryable
		}
		if err = waitCrateLockRetry(ctx); err != nil {
			return store.Crate{}, err
		}
	}
	if err != nil {
		return store.Crate{}, err
	}
	return result, nil
}

// IsCrateBranch implements store.CrateStore (component-crates invariant 41;
// DEC-155(7)).
func (s *Store) IsCrateBranch(ctx context.Context, branch string) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "IsCrateBranch")
	if branch == "" {
		return false, nil
	}
	var exists bool
	err := s.boundary.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM crates WHERE workspace_id=$1 AND branch=$2)`, workspace(ctx), branch).Scan(&exists)
	return exists, err
}

// GetCrate implements store.CrateStore.
func (s *Store) GetCrate(ctx context.Context, id string) (store.CrateRecord, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetCrate")
	workspaceID := workspace(ctx)
	id = strings.TrimSpace(id)
	crate, err := scanCrate(s.boundary.QueryRow(ctx, `SELECT `+crateColumns+` FROM crates WHERE workspace_id=$1 AND id=$2`, workspaceID, id), workspaceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.CrateRecord{}, &store.CrateNotFoundError{ID: id}
	}
	if err != nil {
		return store.CrateRecord{}, err
	}
	if crate.RequirementIDs, err = crateRequirementIDsTx(ctx, s.boundary, workspaceID, id); err != nil {
		return store.CrateRecord{}, err
	}
	rows, err := s.boundary.Query(ctx, `SELECT id, state FROM tasks WHERE workspace_id=$1 AND crate_id=$2 ORDER BY created_at, id`, workspaceID, id)
	if err != nil {
		return store.CrateRecord{}, err
	}
	defer rows.Close()
	record := store.CrateRecord{TaskIDs: []string{}}
	var members []store.CrateMember
	for rows.Next() {
		var taskID, state string
		if err := rows.Scan(&taskID, &state); err != nil {
			return store.CrateRecord{}, err
		}
		record.TaskIDs = append(record.TaskIDs, taskID)
		members = append(members, store.CrateMember{CrateID: id, TaskID: taskID, State: core.TaskState(state)})
	}
	if err := rows.Err(); err != nil {
		return store.CrateRecord{}, err
	}
	store.ApplyCrateCounts(&crate, members)
	record.Crate = crate
	return record, nil
}

// ListCrates implements store.CrateStore in three set-based queries: the
// crates, their declared lists, and the member states.
func (s *Store) ListCrates(ctx context.Context, query store.CrateListQuery) ([]store.Crate, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListCrates")
	workspaceID := workspace(ctx)
	rows, err := s.boundary.Query(ctx, `SELECT `+crateColumns+` FROM crates WHERE workspace_id=$1 AND ($2::text = '' OR state = $2::text)`, workspaceID, string(query.State))
	if err != nil {
		return nil, err
	}
	crates := []store.Crate{}
	for rows.Next() {
		crate, err := scanCrate(rows, workspaceID)
		if err != nil {
			rows.Close()
			return nil, err
		}
		crates = append(crates, crate)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	requirementRows, err := s.boundary.Query(ctx, `SELECT crate_id, requirement_id FROM crate_requirements WHERE workspace_id=$1 ORDER BY crate_id, requirement_id`, workspaceID)
	if err != nil {
		return nil, err
	}
	requirements := map[string][]string{}
	for requirementRows.Next() {
		var crateID, requirementID string
		if err := requirementRows.Scan(&crateID, &requirementID); err != nil {
			requirementRows.Close()
			return nil, err
		}
		requirements[crateID] = append(requirements[crateID], requirementID)
	}
	requirementRows.Close()
	if err := requirementRows.Err(); err != nil {
		return nil, err
	}
	memberRows, err := s.boundary.Query(ctx, `SELECT crate_id, id, state FROM tasks WHERE workspace_id=$1 AND crate_id IS NOT NULL`, workspaceID)
	if err != nil {
		return nil, err
	}
	var members []store.CrateMember
	for memberRows.Next() {
		var member store.CrateMember
		var state string
		if err := memberRows.Scan(&member.CrateID, &member.TaskID, &state); err != nil {
			memberRows.Close()
			return nil, err
		}
		member.State = core.TaskState(state)
		members = append(members, member)
	}
	memberRows.Close()
	if err := memberRows.Err(); err != nil {
		return nil, err
	}
	for i := range crates {
		crates[i].RequirementIDs = append([]string{}, requirements[crates[i].ID]...)
	}
	store.ApplyCrateMemberCounts(crates, members)
	store.SortCrates(crates)
	return crates, nil
}

// ListCratesWithBriefings implements store.CrateStore in four set-based
// statements whatever the number of crates: the three of ListCrates, which
// run under this read label, and one briefing summary statement that joins
// on workspace and crate ID with the same state filter.
func (s *Store) ListCratesWithBriefings(ctx context.Context, query store.CrateListQuery) ([]store.CrateListRow, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListCratesWithBriefings")
	crates, err := s.ListCrates(ctx, query)
	if err != nil {
		return nil, err
	}
	rows, err := s.queries.ListCrateBriefingSummaries(ctx, db.ListCrateBriefingSummariesParams{WorkspaceID: workspace(ctx), State: string(query.State)})
	if err != nil {
		return nil, err
	}
	summaries := make(map[string]store.CrateBriefingSummary, len(rows))
	for _, row := range rows {
		summaries[row.CrateID] = store.CrateBriefingSummary{Headline: row.Headline, GeneratedAt: row.GeneratedAt.Time}
	}
	return store.CrateListRows(crates, summaries), nil
}

// ListCrateWithBriefingsPage implements store.CrateStore in five set-based
// statements for a nonempty page: the count, the page, and the declared lists,
// member states, and briefing summaries of the page's crates.
func (s *Store) ListCrateWithBriefingsPage(ctx context.Context, query store.CrateListQuery, page store.PageQuery) ([]store.CrateListRow, int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListCrateWithBriefingsPage")
	workspaceID := workspace(ctx)
	crates, total, err := readDocumentWindow(ctx, s, page, documentWindow{
		selection: `SELECT ` + crateColumns + ` FROM crates`, table: `crates`,
		where: ` WHERE workspace_id=$1 AND ($2::text = '' OR state = $2::text)`,
		// store.SortCrates orders text bytewise.
		order: `target_date IS NULL,target_date,name COLLATE "C",id COLLATE "C"`,
		args:  []any{workspaceID, string(query.State)},
	}, func(rows pgx.Rows) (store.Crate, error) { return scanCrate(rows, workspaceID) })
	if err != nil {
		return nil, 0, err
	}
	if len(crates) == 0 {
		return []store.CrateListRow{}, total, nil
	}
	ids := make([]string, len(crates))
	for i := range crates {
		ids[i] = crates[i].ID
	}
	declared := map[string][]string{}
	if err = eachHistoryLinksRow(ctx, s, func(rows pgx.Rows) error {
		var crateID, requirementID string
		if scanErr := rows.Scan(&crateID, &requirementID); scanErr != nil {
			return scanErr
		}
		declared[crateID] = append(declared[crateID], requirementID)
		return nil
	}, `SELECT crate_id, requirement_id FROM crate_requirements WHERE workspace_id=$1 AND crate_id=ANY($2::text[]) ORDER BY crate_id, requirement_id`, workspaceID, ids); err != nil {
		return nil, 0, err
	}
	var members []store.CrateMember
	if err = eachHistoryLinksRow(ctx, s, func(rows pgx.Rows) error {
		var member store.CrateMember
		if scanErr := rows.Scan(&member.CrateID, &member.TaskID, &member.State); scanErr != nil {
			return scanErr
		}
		members = append(members, member)
		return nil
	}, `SELECT crate_id, id, state FROM tasks WHERE workspace_id=$1 AND crate_id=ANY($2::text[])`, workspaceID, ids); err != nil {
		return nil, 0, err
	}
	summaries := make(map[string]store.CrateBriefingSummary, len(crates))
	if err = eachHistoryLinksRow(ctx, s, func(rows pgx.Rows) error {
		var crateID string
		var summary store.CrateBriefingSummary
		if scanErr := rows.Scan(&crateID, &summary.Headline, &summary.GeneratedAt); scanErr != nil {
			return scanErr
		}
		summaries[crateID] = summary
		return nil
	}, `SELECT crate_id, headline, generated_at FROM crate_briefings WHERE workspace_id=$1 AND crate_id=ANY($2::text[])`, workspaceID, ids); err != nil {
		return nil, 0, err
	}
	for i := range crates {
		crates[i].RequirementIDs = append([]string{}, declared[crates[i].ID]...)
	}
	store.ApplyCrateMemberCounts(crates, members)
	return store.CrateListRows(crates, summaries), total, nil
}

// CrateNames implements store.CrateStore.
func (s *Store) CrateNames(ctx context.Context, ids []string) (map[string]string, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CrateNames")
	out := make(map[string]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.boundary.Query(ctx, `SELECT id, name FROM crates WHERE workspace_id=$1 AND id=ANY($2::text[])`, workspace(ctx), ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[id] = name
	}
	return out, rows.Err()
}

// ListCrateMembers implements store.CrateStore in one query over the
// member tasks of the listed crates.
func (s *Store) ListCrateMembers(ctx context.Context, ids []string) (map[string][]store.CrateMemberTask, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListCrateMembers")
	out := make(map[string][]store.CrateMemberTask, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.boundary.Query(ctx, `SELECT crate_id, id, title, state FROM tasks WHERE workspace_id=$1 AND crate_id=ANY($2::text[]) ORDER BY crate_id, created_at, id`, workspace(ctx), ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var crateID, state string
		var member store.CrateMemberTask
		if err := rows.Scan(&crateID, &member.ID, &member.Title, &state); err != nil {
			return nil, err
		}
		member.State = core.TaskState(state)
		out[crateID] = append(out[crateID], member)
	}
	return out, rows.Err()
}

// ListCrateMembersLimited implements store.CrateStore in one query that
// returns at most limit plus one rows. Migration 174's index on (workspace_id,
// crate_id, created_at, id) gives the query an ordered path, and the LIMIT
// bounds the rows whichever plan the engine picks (component-crates invariant
// 20; DEC-105(4)).
func (s *Store) ListCrateMembersLimited(ctx context.Context, crateID, excludeTaskID string, limit int) ([]store.CrateMemberTask, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListCrateMembersLimited")
	if err := store.CheckCrateMemberLimit(limit); err != nil {
		return nil, false, err
	}
	rows, err := s.boundary.Query(ctx, `SELECT id, title, state FROM tasks WHERE workspace_id=$1 AND crate_id=$2 AND id<>$3 ORDER BY created_at, id LIMIT $4`, workspace(ctx), crateID, excludeTaskID, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	members := []store.CrateMemberTask{}
	for rows.Next() {
		var state string
		var member store.CrateMemberTask
		if err := rows.Scan(&member.ID, &member.Title, &state); err != nil {
			return nil, false, err
		}
		member.State = core.TaskState(state)
		members = append(members, member)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(members) > limit {
		return members[:limit], true, nil
	}
	return members, false, nil
}

// ListCrateActivity implements store.CrateStore: the listed event kinds of
// the crate's current members, newest first by (at, id) (component-crates
// invariant 13).
func (s *Store) ListCrateActivity(ctx context.Context, id string, query store.CrateActivityQuery) (store.CrateActivityPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListCrateActivity")
	limit, cursor, err := store.NormalizeCrateActivityQuery(query)
	if err != nil {
		return store.CrateActivityPage{}, err
	}
	workspaceID := workspace(ctx)
	id = strings.TrimSpace(id)
	var exists bool
	if err := s.boundary.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM crates WHERE workspace_id=$1 AND id=$2)`, workspaceID, id).Scan(&exists); err != nil {
		return store.CrateActivityPage{}, err
	}
	if !exists {
		return store.CrateActivityPage{}, &store.CrateNotFoundError{ID: id}
	}
	var cursorAt pgtype.Timestamptz
	var cursorID int64
	if cursor != nil {
		cursorAt, cursorID = timestamp(cursor.At), cursor.ID
	}
	rows, err := s.boundary.Query(ctx, `SELECT e.id, e.task_id, e.job_id, e.kind, e.actor_id, e.actor_role, e.payload_json, e.at, e.workspace_id, t.title
FROM tasks t
JOIN events e ON e.workspace_id = t.workspace_id AND e.task_id = t.id
WHERE t.workspace_id = $1 AND t.crate_id = $2 AND e.kind = ANY($3::text[])
  AND ($4::timestamptz IS NULL OR e.at < $4 OR (e.at = $4 AND e.id < $5))
ORDER BY e.at DESC, e.id DESC
LIMIT $6`, workspaceID, id, store.CrateActivityKinds, cursorAt, cursorID, limit+1)
	if err != nil {
		return store.CrateActivityPage{}, err
	}
	defer rows.Close()
	var entries []store.CrateActivityEntry
	for rows.Next() {
		var event db.Event
		var title string
		if err := rows.Scan(&event.ID, &event.TaskID, &event.JobID, &event.Kind, &event.ActorID, &event.ActorRole, &event.PayloadJson, &event.At, &event.WorkspaceID, &title); err != nil {
			return store.CrateActivityPage{}, err
		}
		entries = append(entries, store.CrateActivityEntry{Event: eventFromDB(event), TaskTitle: title})
	}
	if err := rows.Err(); err != nil {
		return store.CrateActivityPage{}, err
	}
	return store.PageCrateActivity(entries, limit), nil
}

// SetTaskCrate implements store.CrateStore.
func (s *Store) SetTaskCrate(ctx context.Context, taskID, crateID string, repoBases map[string]string) (core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "SetTaskCrate")
	crateID, err := store.NormalizeJoinCrateID(crateID)
	if err != nil {
		return core.Task{}, err
	}
	task, _, err := s.moveTaskCrate(ctx, taskID, crateID, repoBases)
	return task, err
}

// JoinTaskCrate implements store.CrateStore. changed is true only when the
// committed transaction wrote the task's crate.
func (s *Store) JoinTaskCrate(ctx context.Context, taskID, crateID string, repoBases map[string]string) (core.Task, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "JoinTaskCrate")
	crateID, err := store.NormalizeJoinCrateID(crateID)
	if err != nil {
		return core.Task{}, false, err
	}
	return s.moveTaskCrate(ctx, taskID, crateID, repoBases)
}

// ClearTaskCrate implements store.CrateStore.
func (s *Store) ClearTaskCrate(ctx context.Context, taskID string) (core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ClearTaskCrate")
	task, changed, err := s.moveTaskCrate(ctx, taskID, "", nil)
	if err != nil && changed {
		// The removal is committed and only the response read failed
		// (component-operator-notifications invariant 17).
		return task, &store.CrateMoveCommittedError{Err: err}
	}
	return task, err
}

// moveTaskCrate changes tasks.crate_id and, when invariant 40 applies,
// base_branch, then appends one task event (component-crates invariants 1, 2,
// 8, and 40; req-crates AC-2.2, AC-2.3, AC-4.1, AC-7.2; DEC-155(7)).
// The crate is locked FOR NO KEY UPDATE before the task row FOR UPDATE so a
// concurrent crate edit that locks the crate then members cannot deadlock
// with a join.
// changed is set inside the transaction function and read only after the
// transaction commits, so a retried or rolled-back attempt never reports it.
func (s *Store) moveTaskCrate(ctx context.Context, taskID, crateID string, repoBases map[string]string) (core.Task, bool, error) {
	if _, err := store.RequireActor(ctx); err != nil {
		return core.Task{}, false, err
	}
	workspaceID := workspace(ctx)
	changed := false
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		changed = false
		// The new crate can narrow the task's decision mode, so the move waits
		// for a merge that relies on the present one. The task's own lock comes
		// first, as in every task command: one that holds the task row also asks
		// for the policy row.
		if err := lockTaskOperationTx(ctx, tx, workspaceID, taskID); err != nil {
			return err
		}
		if err := lockDecisionPolicyChangeTx(ctx, tx); err != nil {
			return err
		}
		var crateBranch *string
		if crateID != "" {
			branch, err := lockJoinableCrateTx(ctx, tx, workspaceID, crateID)
			if err != nil {
				return err
			}
			crateBranch = branch
		}
		var current pgtype.Text
		var repo, state, baseBranch string
		if err := tx.QueryRow(ctx, `SELECT crate_id, repo_name, state, base_branch FROM tasks WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspaceID, taskID).Scan(&current, &repo, &state, &baseBranch); err != nil {
			return notFound(err, "task %s", taskID)
		}
		if current.String == crateID {
			return nil
		}
		if crateID != "" && crateBranch != nil {
			repos, err := crateRepositoriesTx(ctx, tx, workspaceID, crateID)
			if err != nil {
				return err
			}
			if err := store.CheckCrateJoinRepository(crateID, crateBranch, repos, repo); err != nil {
				return err
			}
		}
		payload := store.TaskCrateMovePayload{TaskID: taskID, CrateID: crateID, LeftCrateID: current.String}
		if crateID != "" && crateBranch != nil {
			if next, ok := store.CrateBaseRetarget(core.Task{ID: taskID, Repo: repo, State: core.TaskState(state), BaseBranch: baseBranch}, nil, *crateBranch, repoBases, true); ok {
				payload.PreviousBaseBranch = baseBranch
				payload.BaseBranch = next
				if _, err := tx.Exec(ctx, `UPDATE tasks SET crate_id=$3, base_branch=$4, updated_at=now() WHERE workspace_id=$1 AND id=$2`, workspaceID, taskID, nullableText(crateID), next); err != nil {
					return err
				}
			} else if _, err := tx.Exec(ctx, `UPDATE tasks SET crate_id=$3, updated_at=now() WHERE workspace_id=$1 AND id=$2`, workspaceID, taskID, nullableText(crateID)); err != nil {
				return err
			}
		} else if _, err := tx.Exec(ctx, `UPDATE tasks SET crate_id=$3, updated_at=now() WHERE workspace_id=$1 AND id=$2`, workspaceID, taskID, nullableText(crateID)); err != nil {
			return err
		}
		if err := insertEvent(ctx, q, store.TaskCrateMoveEventPayload(payload, store.CrateTime(time.Now()))); err != nil {
			return err
		}
		if err := store.RequireNarrowedConfirmations(ctx, &decisionRows{s: s, ctx: ctx, tx: tx, q: q}, taskID); err != nil {
			return err
		}
		changed = true
		return nil
	})
	if err != nil {
		return core.Task{}, false, err
	}
	// The commit result stays apart from the response read: a failed read
	// still reports a committed change, so the caller can start the briefing
	// for the crate this write set (component-crates invariant 36).
	task, err := s.GetTask(ctx, taskID)
	if err != nil {
		return core.Task{}, changed, err
	}
	return task, changed, nil
}

// lockJoinableCrateTx locks the crate FOR NO KEY UPDATE, which waits for a
// close or another join that holds the row and then reads its committed
// state, and refuses a crate that is missing, in another workspace, or closed
// (component-crates invariants 3, 6, and 7). It returns the crate's branch
// for join retargets and for the single repository check. The lock is
// exclusive so two first joins from different repositories cannot both read
// an empty crate and both commit. It is taken at once and never upgraded from
// a shared lock, which could deadlock two joins. It still allows the FOR KEY
// SHARE lock that a task row's crate reference takes.
func lockJoinableCrateTx(ctx context.Context, tx pgx.Tx, workspaceID, crateID string) (*string, error) {
	var state string
	var branch pgtype.Text
	err := tx.QueryRow(ctx, `SELECT state, branch FROM crates WHERE workspace_id=$1 AND id=$2 FOR NO KEY UPDATE`, workspaceID, crateID).Scan(&state, &branch)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, &store.CrateNotFoundError{ID: crateID}
	}
	if err != nil {
		return nil, err
	}
	if store.CrateState(state) != store.CrateOpen {
		return nil, &store.CrateClosedError{ID: crateID}
	}
	if !branch.Valid {
		return nil, nil
	}
	value := branch.String
	return &value, nil
}

// retargetCrateMembersTx locks members child-before-parent after the crate
// row lock with FOR NO KEY UPDATE NOWAIT (base_branch is not a key column;
// the same lock as refreshTaskActivityColumns). It re-checks crate_id and
// state under each row lock and adopts the crate branch on members
// invariant 40 selects (req-crates AC-7.2; component-crates invariants 1
// and 40; DEC-155(7)). NOWAIT plus UpdateCrate's bounded retry keep the
// retarget from waiting on a member while holding others: dependency
// cancellation and terminal parent close lock rows in orders the retarget
// cannot match.
func retargetCrateMembersTx(ctx context.Context, tx pgx.Tx, workspaceID, crateID string, previous *string, newBranch string, repoBases map[string]string) ([]store.CrateRetargetedTask, error) {
	ids, parentOf, err := crateMemberParentsTx(ctx, tx, workspaceID, crateID)
	if err != nil {
		return nil, err
	}
	var retargets []store.CrateRetargetedTask
	for _, id := range store.ChildFirstOrder(ids, parentOf) {
		var member core.Task
		var state string
		var memberCrate pgtype.Text
		err := tx.QueryRow(ctx, `SELECT id, repo_name, state, base_branch, crate_id FROM tasks WHERE workspace_id=$1 AND id=$2 FOR NO KEY UPDATE NOWAIT`, workspaceID, id).Scan(&member.ID, &member.Repo, &state, &member.BaseBranch, &memberCrate)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if errors.Is(err, store.ErrRetryable) {
			return nil, errCrateLockUnavailable
		}
		if err != nil {
			return nil, err
		}
		if memberCrate.String != crateID || state == string(core.TaskMerged) || state == string(core.TaskClosed) {
			continue
		}
		member.State = core.TaskState(state)
		next, ok := store.CrateBaseRetarget(member, previous, newBranch, repoBases, false)
		if !ok {
			continue
		}
		if _, err := tx.Exec(ctx, `UPDATE tasks SET base_branch=$3, updated_at=now() WHERE workspace_id=$1 AND id=$2`, workspaceID, member.ID, next); err != nil {
			return nil, err
		}
		retargets = append(retargets, store.CrateRetargetedTask{TaskID: member.ID, PreviousBaseBranch: member.BaseBranch, BaseBranch: next})
	}
	slices.SortFunc(retargets, func(a, b store.CrateRetargetedTask) int {
		return strings.Compare(a.TaskID, b.TaskID)
	})
	return retargets, nil
}

const (
	crateUpdateAttempts = 5
	crateLockRetryMin   = 10 * time.Millisecond
	crateLockRetryMax   = 80 * time.Millisecond
)

var errCrateLockUnavailable = fmt.Errorf("crate member lock unavailable: %w", store.ErrRetryable)

func waitCrateLockRetry(ctx context.Context) error {
	delay := crateLockRetryMin + time.Duration(rand.IntN(int((crateLockRetryMax-crateLockRetryMin)/time.Millisecond)+1))*time.Millisecond
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func crateMemberParentsTx(ctx context.Context, tx pgx.Tx, workspaceID, crateID string) ([]string, map[string]string, error) {
	rows, err := tx.Query(ctx, `SELECT id, COALESCE(parent_task_id, '') FROM tasks WHERE workspace_id=$1 AND crate_id=$2 AND state NOT IN ('merged','closed')`, workspaceID, crateID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var ids []string
	parentOf := map[string]string{}
	for rows.Next() {
		var id, parent string
		if err := rows.Scan(&id, &parent); err != nil {
			return nil, nil, err
		}
		ids = append(ids, id)
		parentOf[id] = parent
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows.Close()
	if err := loadTaskAncestorsTx(ctx, tx, workspaceID, parentOf); err != nil {
		return nil, nil, err
	}
	return ids, parentOf, nil
}

func loadTaskAncestorsTx(ctx context.Context, tx pgx.Tx, workspaceID string, parentOf map[string]string) error {
	for {
		var missing []string
		seen := map[string]struct{}{}
		for _, parent := range parentOf {
			if parent == "" {
				continue
			}
			if _, ok := parentOf[parent]; ok {
				continue
			}
			if _, dup := seen[parent]; dup {
				continue
			}
			seen[parent] = struct{}{}
			missing = append(missing, parent)
		}
		if len(missing) == 0 {
			return nil
		}
		rows, err := tx.Query(ctx, `SELECT id, COALESCE(parent_task_id, '') FROM tasks WHERE workspace_id=$1 AND id = ANY($2::text[])`, workspaceID, missing)
		if err != nil {
			return err
		}
		found := map[string]struct{}{}
		for rows.Next() {
			var id, parent string
			if err := rows.Scan(&id, &parent); err != nil {
				rows.Close()
				return err
			}
			parentOf[id] = parent
			found[id] = struct{}{}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, id := range missing {
			if _, ok := found[id]; !ok {
				parentOf[id] = ""
			}
		}
	}
}

type crateQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func crateRequirementIDsTx(ctx context.Context, q crateQuerier, workspaceID, crateID string) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT requirement_id FROM crate_requirements WHERE workspace_id=$1 AND crate_id=$2 ORDER BY requirement_id`, workspaceID, crateID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// crateRepositoriesTx reads at most store.CrateRepositoryLimit distinct
// repository names of the crate's tasks in every state. The caller holds the
// crate row lock that every join takes, and the statement starts after that
// lock, so it reads every committed member.
func crateRepositoriesTx(ctx context.Context, tx pgx.Tx, workspaceID, crateID string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT repo_name FROM tasks WHERE workspace_id=$1 AND crate_id=$2 ORDER BY repo_name LIMIT $3`, workspaceID, crateID, store.CrateRepositoryLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var repos []string
	for rows.Next() {
		var repo string
		if err := rows.Scan(&repo); err != nil {
			return nil, err
		}
		repos = append(repos, repo)
	}
	return repos, rows.Err()
}

func crateMembersTx(ctx context.Context, tx pgx.Tx, workspaceID, crateID string) ([]store.CrateMember, error) {
	rows, err := tx.Query(ctx, `SELECT id, state FROM tasks WHERE workspace_id=$1 AND crate_id=$2`, workspaceID, crateID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var members []store.CrateMember
	for rows.Next() {
		member := store.CrateMember{CrateID: crateID}
		var state string
		if err := rows.Scan(&member.TaskID, &state); err != nil {
			return nil, err
		}
		member.State = core.TaskState(state)
		members = append(members, member)
	}
	return members, rows.Err()
}

// lockTaskMembershipTx returns the crate of one task of the workspace, or ""
// when the workspace has no such task or the task is in no crate. A membership
// move holds the task row FOR UPDATE, which conflicts with FOR KEY SHARE, so
// the membership read here stays true until the crate edit commits. NOWAIT
// reports such a holder as errCrateLockUnavailable, and UpdateCrate retries
// instead of waiting on a task while it holds the crate (req-crates AC-7.8).
func lockTaskMembershipTx(ctx context.Context, tx pgx.Tx, workspaceID, taskID string) (string, error) {
	var crateID pgtype.Text
	err := tx.QueryRow(ctx, `SELECT crate_id FROM tasks WHERE workspace_id=$1 AND id=$2 FOR KEY SHARE NOWAIT`, workspaceID, taskID).Scan(&crateID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if errors.Is(err, store.ErrRetryable) {
		return "", errCrateLockUnavailable
	}
	if err != nil {
		return "", err
	}
	return crateID.String, nil
}

// lockIntakeCrateTx takes the crate locks of one creation and checks its
// repository and branch choice under them. An ordinary join locks the crate
// FOR NO KEY UPDATE. A
// consolidation task writes the crate's link later in this transaction, so it
// reads the crate FOR UPDATE at once: upgrading a shared lock could deadlock
// with another creation. A stated branch then takes the workspace
// crate-branch lock, in the order UpdateCrate uses, so no crate takes the
// branch before this creation commits. The returned crate is nil unless the
// task is a consolidation task (component-crates invariants 6, 7, and 43;
// req-crates AC-7.8; req-task-branch-assignment AC-2.13).
func lockIntakeCrateTx(ctx context.Context, tx pgx.Tx, task core.Task) (*store.Crate, error) {
	crateID := task.TaskCrateID()
	intake := store.TaskIntakeBranchFromContext(ctx)
	var consolidated *store.Crate
	switch {
	case crateID != "" && intake.Consolidation:
		crate, err := scanCrate(tx.QueryRow(ctx, `SELECT `+crateColumns+` FROM crates WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, task.Workspace, crateID), task.Workspace)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, &store.CrateNotFoundError{ID: crateID}
		}
		if err != nil {
			return nil, err
		}
		if crate.State != store.CrateOpen {
			return nil, &store.CrateClosedError{ID: crateID}
		}
		consolidated = &crate
		if err := checkIntakeCrateRepositoryTx(ctx, tx, task, crate.Branch); err != nil {
			return nil, err
		}
	case crateID != "":
		branch, err := lockJoinableCrateTx(ctx, tx, task.Workspace, crateID)
		if err != nil {
			return nil, err
		}
		if err := checkIntakeCrateRepositoryTx(ctx, tx, task, branch); err != nil {
			return nil, err
		}
	}
	if !intake.Stated() {
		return nil, nil
	}
	if err := lockCrateBranches(ctx, tx, task.Workspace); err != nil {
		return nil, err
	}
	// This statement starts after the lock, so it sees every crate branch a
	// competitor committed. It leaves out only the crate a consolidation task
	// consolidates. No crate has an empty ID, so an ordinary task matches
	// every crate (req-task-branch-assignment AC-2.13).
	var held bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM crates WHERE workspace_id=$1 AND branch=$2 AND id<>$3)`, task.Workspace, task.Branch, intake.ConsolidatedCrateID(task)).Scan(&held); err != nil {
		return nil, err
	}
	if err := store.CheckTaskIntakeCrateBranch(intake, task, consolidated, held); err != nil {
		return nil, err
	}
	return consolidated, nil
}

// checkIntakeCrateRepositoryTx refuses a new task from a second repository
// in a crate with a branch. The caller holds the crate row lock.
func checkIntakeCrateRepositoryTx(ctx context.Context, tx pgx.Tx, task core.Task, branch *string) error {
	if branch == nil {
		return nil
	}
	crateID := task.TaskCrateID()
	repos, err := crateRepositoriesTx(ctx, tx, task.Workspace, crateID)
	if err != nil {
		return err
	}
	return store.CheckCrateJoinRepository(crateID, branch, repos, task.Repo)
}

// linkCrateConsolidationTx writes the new task as the crate's consolidation
// task and appends the crate.updated event, in the creating transaction. The
// update names only a vacant link and must change one row, so it never
// replaces another consolidation task (req-crates AC-7.8).
func linkCrateConsolidationTx(ctx context.Context, tx pgx.Tx, q *db.Queries, crate store.Crate, taskID string) error {
	actor, err := store.RequireActor(ctx)
	if err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE crates SET consolidation_task_id=$3 WHERE workspace_id=$1 AND id=$2 AND state='open' AND consolidation_task_id IS NULL`, crate.Workspace, crate.ID, taskID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("%w: crate %s changed while its consolidation task was created", store.ErrRetryable, crate.ID)
	}
	now := time.Now()
	_, kind, payload := store.LinkCrateConsolidationTask(crate, taskID, now)
	_, err = insertWorkspaceEventRow(ctx, q, db.InsertWorkspaceEventParams{
		WorkspaceID: crate.Workspace, Kind: kind, ActorID: actor.ID, ActorRole: string(actor.Role),
		PayloadJson: payload, At: timestamp(store.CrateTime(now)),
	})
	if err != nil {
		return err
	}
	return store.CrateConsolidationFault(ctx)
}

func replaceCrateRequirementsTx(ctx context.Context, tx pgx.Tx, workspaceID, crateID string, ids []string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM crate_requirements WHERE workspace_id=$1 AND crate_id=$2`, workspaceID, crateID); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO crate_requirements (workspace_id, crate_id, requirement_id)
SELECT $1, $2, requirement_id FROM unnest($3::text[]) AS wanted(requirement_id)`, workspaceID, crateID, ids)
	if err != nil {
		return fmt.Errorf("record crate requirements: %w", err)
	}
	return nil
}

// crateInsightTaskColumns is db.Task's column set for the insight read's
// member rows, the scanner the requirement insight read uses. The body is
// read as empty text: no part of the insight view or the next-action
// projection reads it.
var crateInsightTaskColumns = strings.Replace(requirementInsightTaskColumns, "t.body,", "''::text AS body,", 1)

// ReadCrateInsightInputs implements store.CrateStore in five set-based
// statements whatever the member count: the crate row, the current member
// rows, and then the assignees, the dependency edges with each target's ID,
// title, and state, and the events of the listed kinds for the member IDs
// those rows hold. Each claim's
// stage comes from the order the claim records, or from the order row the
// claim names when the recorded payload carries no stage (component-crates
// invariant 22).
func (s *Store) ReadCrateInsightInputs(ctx context.Context, id string) (store.CrateInsightInputs, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReadCrateInsightInputs")
	workspaceID := workspace(ctx)
	id = strings.TrimSpace(id)
	crate, err := scanCrate(s.boundary.QueryRow(ctx, `SELECT `+crateColumns+` FROM crates WHERE workspace_id=$1 AND id=$2`, workspaceID, id), workspaceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.CrateInsightInputs{}, &store.CrateNotFoundError{ID: id}
	}
	if err != nil {
		return store.CrateInsightInputs{}, err
	}
	taskRows, err := s.boundary.Query(ctx, `SELECT `+crateInsightTaskColumns+`
FROM tasks t WHERE t.workspace_id=$1 AND t.crate_id=$2 ORDER BY t.created_at, t.id`, workspaceID, id)
	if err != nil {
		return store.CrateInsightInputs{}, err
	}
	persisted, err := pgx.CollectRows(taskRows, pgx.RowToStructByName[db.Task])
	if err != nil {
		return store.CrateInsightInputs{}, err
	}
	if len(persisted) == 0 {
		return store.AssembleCrateInsightInputs(crate, nil, nil, nil), nil
	}
	tasks := make([]core.Task, len(persisted))
	ids := make([]string, len(persisted))
	for i := range persisted {
		tasks[i] = taskFromDB(persisted[i])
		ids[i] = tasks[i].ID
	}
	store.RunCrateInsightMembersReadHook()
	// Every later statement reads the member IDs the member-row statement
	// returned, scoped by workspace, so a member that leaves the crate
	// meanwhile keeps its assignee, its dependencies, and its events
	// (invariant 22). Events match by task ID, whatever crate an older
	// membership event names.
	if err = s.hydrateTaskAssignees(ctx, tasks); err != nil {
		return store.CrateInsightInputs{}, err
	}
	// Every dependency is read whatever its target's state or crate: the
	// insight view keeps merged and closed targets and targets outside the
	// crate (invariants 22 and 38).
	dependencyRows, err := s.boundary.Query(ctx, `SELECT d.task_id, t.id, t.title, t.state
FROM task_dependencies d
JOIN tasks t ON t.workspace_id = d.workspace_id AND t.id = d.depends_on_task_id
WHERE d.workspace_id = $1 AND d.task_id = ANY($2::text[])
ORDER BY d.task_id, t.id`, workspaceID, ids)
	if err != nil {
		return store.CrateInsightInputs{}, err
	}
	defer dependencyRows.Close()
	var dependencies []store.CrateInsightDependencyRow
	for dependencyRows.Next() {
		var row store.CrateInsightDependencyRow
		var state string
		if err = dependencyRows.Scan(&row.TaskID, &row.Dependency.ID, &row.Dependency.Title, &state); err != nil {
			return store.CrateInsightInputs{}, err
		}
		row.Dependency.State = core.TaskState(state)
		dependencies = append(dependencies, row)
	}
	if err = dependencyRows.Err(); err != nil {
		return store.CrateInsightInputs{}, err
	}
	dependencyRows.Close()
	eventRows, err := s.boundary.Query(ctx, `SELECT e.task_id, e.id, e.kind, e.at,
	CASE WHEN e.kind = 'work_order.claimed' THEN NULL ELSE e.payload_json END,
	CASE WHEN e.kind = 'work_order.claimed' THEN COALESCE(NULLIF(e.payload_json->>'stage', ''), w.stage, '') ELSE '' END
FROM events e
LEFT JOIN work_orders w ON e.kind = 'work_order.claimed' AND w.workspace_id = e.workspace_id AND w.id = e.payload_json->>'id'
WHERE e.workspace_id = $1 AND e.task_id = ANY($2::text[]) AND e.kind = ANY($3::text[])
ORDER BY e.task_id, e.at, e.id`, workspaceID, ids, store.CrateInsightEventKinds)
	if err != nil {
		return store.CrateInsightInputs{}, err
	}
	defer eventRows.Close()
	var events []store.CrateInsightEventRow
	for eventRows.Next() {
		var row store.CrateInsightEventRow
		var payload []byte
		var stage string
		if err = eventRows.Scan(&row.TaskID, &row.Event.ID, &row.Event.Kind, &row.Event.At, &payload, &stage); err != nil {
			return store.CrateInsightInputs{}, err
		}
		row.Event.Payload, row.Event.Stage = payload, core.Stage(stage)
		events = append(events, row)
	}
	if err = eventRows.Err(); err != nil {
		return store.CrateInsightInputs{}, err
	}
	return store.AssembleCrateInsightInputs(crate, tasks, dependencies, events), nil
}
