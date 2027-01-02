package singlestore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

var _ store.CrateStore = (*Store)(nil)

// crateColumns reads one crate row. The date reads back as YYYY-MM-DD text.
const crateColumns = `id,name,DATE_FORMAT(target_date,'%Y-%m-%d'),branch,state,created_by,created_at,closed_at,consolidation_task_id`

// crateStateKey names the claim row whose holder records a crate's state. A
// commit spanning partitions can release a lock row before the rows it wrote
// on other partitions are visible, so a join reads the state the closing
// transaction committed on the claim row itself, atomically with the release
// (component-persistence, SingleStore claimed records; component-crates
// invariant 6).
func crateStateKey(workspaceID, crateID string) string {
	return "crate-state:" + workspaceID + ":" + crateID
}

// crateMemberClaimKey names the claim row whose holder is the last membership
// write of this crate. The holder is taskID:in for a join or intake, or
// taskID:out for a leave or move-away. A task ID holds no colon
// (component-persistence, SingleStore claimed records).
func crateMemberClaimKey(workspaceID, crateID string) string {
	return "crate-members:" + workspaceID + ":" + crateID
}

const (
	crateMemberJoined = "in"
	crateMemberLeft   = "out"
)

// crateBranchClaimKey names the claim row that serializes every crate branch
// write of one workspace. Its holder names the crate and branch digest of the
// last branch write under the claim (component-crates invariant 43;
// DEC-164(2)).
func crateBranchClaimKey(workspaceID string) string {
	return "crate-branch:" + workspaceID
}

// crateBranchClearedDigest is the holder's digest for a write that removed a
// crate's branch.
const crateBranchClearedDigest = "none"

// crateBranchDigest is the fixed-width holder form of a branch: lowercase hex
// SHA-256, or crateBranchClearedDigest for no branch. A digest keeps every
// accepted branch inside the claim row's holder column.
func crateBranchDigest(branch *string) string {
	if branch == nil {
		return crateBranchClearedDigest
	}
	sum := sha256.Sum256([]byte(*branch))
	return hex.EncodeToString(sum[:])
}

// claimCrateBranches takes the workspace crate-branch claim and waits until
// the crate row of the last branch write under the claim shows exactly that
// write: the named branch, or no branch for a recorded clear. A commit that
// spans partitions can release the claim row before its crate row is visible
// (component-persistence, SingleStore claimed records), so a following
// collision read then sees that branch and not an older snapshot. Every
// branch write takes this claim, so an older state is never taken as proof.
func claimCrateBranches(ctx context.Context, tx *sql.Tx, ws string) error {
	holder, err := claimKey(ctx, tx, crateBranchClaimKey(ws))
	if err != nil || holder == "" {
		return err
	}
	crateID, digest, ok := strings.Cut(holder, ":")
	if !ok || crateID == "" || (digest != crateBranchClearedDigest && len(digest) != sha256.Size*2) {
		return fmt.Errorf("crate branch claim holder %q names no crate branch write", holder)
	}
	visible, err := awaitClaimedVisibility(ctx, func() (bool, error) {
		var branch sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT branch FROM crates WHERE workspace_id=? AND id=?`, ws, crateID).Scan(&branch)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		var stored *string
		if branch.Valid {
			stored = &branch.String
		}
		return crateBranchDigest(stored) == digest, nil
	})
	if err != nil {
		return err
	}
	if !visible {
		return fmt.Errorf("%w: crate %s branch write is not visible", store.ErrRetryable, crateID)
	}
	return nil
}

// recordCrateBranch names the crate and the digest of the branch this
// transaction wrote on the claim claimCrateBranches took, so the name commits
// with the release. A crate ID holds no colon.
func recordCrateBranch(ctx context.Context, tx *sql.Tx, ws, crateID string, branch *string) error {
	return setClaim(ctx, tx, crateBranchClaimKey(ws), crateID+":"+crateBranchDigest(branch))
}

// claimCrateMembers takes the crate's member claim after the crate state
// claim and waits until the last membership write under that claim is
// visible on the task row: crate_id equals this crate for in, or is null or
// another crate for out. Every membership claim writer calls this before
// overwriting the holder, so an earlier unseen write is discharged before its
// witness is replaced (component-persistence, SingleStore claimed records). An
// empty holder means no membership write.
func claimCrateMembers(ctx context.Context, tx *sql.Tx, ws, crateID string) error {
	holder, err := claimKey(ctx, tx, crateMemberClaimKey(ws, crateID))
	if err != nil || holder == "" {
		return err
	}
	taskID, direction, ok := strings.Cut(holder, ":")
	if !ok || taskID == "" || (direction != crateMemberJoined && direction != crateMemberLeft) {
		return fmt.Errorf("crate member claim holder %q names no crate member write", holder)
	}
	wantIn := direction == crateMemberJoined
	visible, err := awaitClaimedVisibility(ctx, func() (bool, error) {
		var got sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT crate_id FROM tasks WHERE workspace_id=? AND id=?`, ws, taskID).Scan(&got)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		inCrate := got.Valid && got.String == crateID
		if wantIn {
			return inCrate, nil
		}
		return !inCrate, nil
	})
	if err != nil {
		return err
	}
	if !visible {
		return fmt.Errorf("%w: crate %s member %s is not visible", store.ErrRetryable, crateID, holder)
	}
	return nil
}

// recordCrateMember names the last membership write of this crate on the
// claim claimCrateMembers took, so the name commits with the release.
func recordCrateMember(ctx context.Context, tx *sql.Tx, ws, crateID, taskID, direction string) error {
	return setClaim(ctx, tx, crateMemberClaimKey(ws, crateID), taskID+":"+direction)
}

// sameCrateBranch reports whether two optional branches are equal.
func sameCrateBranch(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// crateBranchesTx reads the non-null branch of every open and closed crate
// of the workspace. A query, scan, or iteration failure fails the read, so a
// failed read never counts as no collision.
func crateBranchesTx(ctx context.Context, tx *sql.Tx, ws string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT branch FROM crates WHERE workspace_id=? AND branch IS NOT NULL`, ws)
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

func scanCrate(row interface{ Scan(...any) error }, workspaceID string) (store.Crate, error) {
	var crate store.Crate
	var targetDate sql.NullString
	var branch, consolidationTaskID sql.NullString
	var state string
	var createdAt time.Time
	var closedAt sql.NullTime
	if err := row.Scan(&crate.ID, &crate.Name, &targetDate, &branch, &state, &crate.CreatedBy, &createdAt, &closedAt, &consolidationTaskID); err != nil {
		return store.Crate{}, err
	}
	crate.Workspace = workspaceID
	crate.State = store.CrateState(state)
	crate.CreatedAt = store.CrateTime(createdAt)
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
		at := store.CrateTime(closedAt.Time)
		crate.ClosedAt = &at
	}
	crate.RequirementIDs = []string{}
	return crate, nil
}

// CreateCrate implements store.CrateStore. The requirement validation, the
// record, its declared list, its state claim, and its crate.created event
// share one transaction, so a refusal records nothing (component-crates
// invariants 4, 5, and 8).
func (s *Store) CreateCrate(ctx context.Context, input store.CrateInput) (store.Crate, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateCrate")
	actor, err := store.RequireActor(ctx)
	if err != nil {
		return store.Crate{}, err
	}
	if input, err = store.NormalizeCrateInput(input); err != nil {
		return store.Crate{}, err
	}
	ws, err := workspace(ctx)
	if err != nil {
		return store.Crate{}, err
	}
	crate := newCrate(actor, ws, input)
	err = s.withTx(ctx, func(tx *sql.Tx) error { return createCrateTx(ctx, tx, input, &crate) })
	if err != nil {
		return store.Crate{}, err
	}
	store.ApplyCrateCounts(&crate, nil)
	return crate, nil
}

func newCrate(actor store.Actor, ws string, input store.CrateInput) store.Crate {
	return store.Crate{
		ID: store.NewCrateID(), Workspace: ws, Name: input.Name, TargetDate: input.TargetDate, Branch: input.Branch, State: store.CrateOpen,
		CreatedBy: actor.ID, CreatedAt: store.CrateTime(time.Now()), RequirementIDs: append([]string{}, input.RequirementIDs...),
	}
}

// createCrateTx stores a crate from newCrate and sets its branch.
func createCrateTx(ctx context.Context, tx *sql.Tx, input store.CrateInput, crate *store.Crate) error {
	ws := crate.Workspace
	crate.Branch = input.Branch
	if input.Branch != nil || input.AutoBranch {
		// The branch claim comes before requirement row locks (matching
		// UpdateCrate) and before the new crate's own state claim,
		// which no other transaction can hold yet, so the order makes
		// no cycle.
		if err := claimCrateBranches(ctx, tx, ws); err != nil {
			return err
		}
	}
	if _, err := validateTaskContextTx(ctx, tx, ws, store.TaskContextInput{RequirementIDs: input.RequirementIDs}); err != nil {
		return err
	}
	if input.AutoBranch && input.Branch == nil {
		taken, err := crateBranchesTx(ctx, tx, ws)
		if err != nil {
			return err
		}
		if crate.Branch, err = store.ResolveAutoCrateBranch(crate.Name, crate.ID, taken, input.BaseBranches); err != nil {
			return err
		}
	}
	key := crateStateKey(ws, crate.ID)
	if _, err := claimKey(ctx, tx, key); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO crates (workspace_id,id,name,target_date,state,created_by,created_at,branch) VALUES (?,?,?,?,?,?,?,?)`,
		ws, crate.ID, crate.Name, nullableDate(crate.TargetDate), string(crate.State), crate.CreatedBy, crate.CreatedAt, nullableDate(crate.Branch)); err != nil {
		return err
	}
	if err := replaceCrateRequirementsTx(ctx, tx, ws, crate.ID, crate.RequirementIDs); err != nil {
		return err
	}
	if err := setClaim(ctx, tx, key, string(store.CrateOpen)); err != nil {
		return err
	}
	if crate.Branch != nil {
		if err := recordCrateBranch(ctx, tx, ws, crate.ID, crate.Branch); err != nil {
			return err
		}
	}
	return insertWorkspaceEvent(ctx, tx, core.Event{Kind: store.CrateCreatedEvent, At: crate.CreatedAt, Payload: store.CrateCreatedPayload(*crate)})
}

// UpdateCrate implements store.CrateStore. It holds the crate's state claim,
// and a changed state commits on that claim row, so a join or an intake that
// takes the claim next reads the new state (component-crates invariant 6).
func (s *Store) UpdateCrate(ctx context.Context, id string, patch store.CratePatch) (store.Crate, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "UpdateCrate")
	actor, err := store.RequireActor(ctx)
	if err != nil {
		return store.Crate{}, err
	}
	patch, err = store.NormalizeCratePatch(patch)
	if err != nil {
		return store.Crate{}, err
	}
	ws, err := workspace(ctx)
	if err != nil {
		return store.Crate{}, err
	}
	id = strings.TrimSpace(id)
	var result store.Crate
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		key := crateStateKey(ws, id)
		holder, err := claimKey(ctx, tx, key)
		if err != nil {
			return err
		}
		current, err := scanCrate(tx.QueryRowContext(ctx, `SELECT `+crateColumns+` FROM crates WHERE workspace_id=? AND id=? FOR UPDATE`, ws, id), ws)
		if errors.Is(err, sql.ErrNoRows) {
			return &store.CrateNotFoundError{ID: id}
		}
		if err != nil {
			return err
		}
		if holder == string(store.CrateOpen) || holder == string(store.CrateClosed) {
			current.State = store.CrateState(holder)
		}
		if current.RequirementIDs, err = crateRequirementIDsTx(ctx, tx, ws, id); err != nil {
			return err
		}
		changesBranch := patch.BranchSet && !sameCrateBranch(current.Branch, patch.Branch)
		if changesBranch {
			// Every edit that changes the branch, a clear included, takes
			// the workspace branch claim after the crate's state claim and
			// row lock, the order every edit uses, and records its write on
			// the holder (component-crates invariant 43).
			if err := claimCrateBranches(ctx, tx, ws); err != nil {
				return err
			}
		}
		now := time.Now()
		next, kind, payload := store.ApplyCratePatch(current, patch, now)
		if patch.ConsolidationTaskID != nil {
			// The member claim comes after the crate's state and branch
			// claims, as a branch change takes it. It waits until the last
			// membership write is visible and keeps every later one out until
			// this edit commits (component-persistence, SingleStore claimed
			// records; req-crates AC-7.8).
			if err := claimCrateMembers(ctx, tx, ws, id); err != nil {
				return err
			}
			memberOf, err := taskMembershipTx(ctx, tx, ws, *patch.ConsolidationTaskID)
			if err != nil {
				return err
			}
			if err := store.CheckCrateConsolidationTask(next, *patch.ConsolidationTaskID, memberOf); err != nil {
				return err
			}
		}
		if changesBranch && next.Branch != nil {
			// The member claim waits until the last membership write is
			// visible and keeps every later join out until this edit
			// commits, so the repository read below is complete.
			if err := claimCrateMembers(ctx, tx, ws, id); err != nil {
				return err
			}
			repos, err := crateRepositoriesTx(ctx, tx, ws, id)
			if err != nil {
				return err
			}
			if err := store.CheckCrateBranchRepositories(id, next.Branch, repos); err != nil {
				return err
			}
			// Lock member tasks before requirement rows, as UpdateTaskContext
			// does (component-persistence invariant 7).
			retargets, err := s.retargetCrateMembersTx(ctx, tx, ws, id, current.Branch, *next.Branch, patch.RepoBases)
			if err != nil {
				return err
			}
			payload = store.AttachCrateRetargetedTasks(payload, retargets)
		}
		if patch.RequirementIDs != nil {
			if _, err := validateTaskContextTx(ctx, tx, ws, store.TaskContextInput{RequirementIDs: *patch.RequirementIDs}); err != nil {
				return err
			}
		}
		if kind != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE crates SET name=?, target_date=?, state=?, closed_at=?, branch=?, consolidation_task_id=? WHERE workspace_id=? AND id=?`,
				next.Name, nullableDate(next.TargetDate), string(next.State), nullableTime(next.ClosedAt), nullableDate(next.Branch), nullableDate(next.ConsolidationTaskID), ws, id); err != nil {
				return err
			}
			if patch.RequirementIDs != nil {
				if err := replaceCrateRequirementsTx(ctx, tx, ws, id, next.RequirementIDs); err != nil {
					return err
				}
			}
			if err := setClaim(ctx, tx, key, string(next.State)); err != nil {
				return err
			}
			if changesBranch {
				if err := recordCrateBranch(ctx, tx, ws, id, next.Branch); err != nil {
					return err
				}
			}
			if err := insertWorkspaceEvent(ctx, tx, core.Event{Kind: kind, At: store.CrateTime(now), Payload: payload}); err != nil {
				return err
			}
			if kind == store.CrateClosedEvent {
				// Closing the crate revokes its reply link in this
				// transaction, after the close event. Every lock above
				// keeps its order, and the reply-link claim and row come
				// last (component-reply-links invariant 4;
				// req-production-feedback AC-9.6).
				if _, err := revokeReplyLinkTx(ctx, tx, ws, id, actor.ID, store.CrateTime(now), true); err != nil {
					return err
				}
			}
		} else if holder == "" {
			if err := setClaim(ctx, tx, key, string(current.State)); err != nil {
				return err
			}
		}
		members, err := crateMembersTx(ctx, tx, ws, id)
		if err != nil {
			return err
		}
		store.ApplyCrateCounts(&next, members)
		result = next
		return nil
	})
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
	ws, err := workspace(ctx)
	if err != nil {
		return false, err
	}
	var exists bool
	err = documentRow(ctx, s.db, `SELECT EXISTS (SELECT 1 FROM crates WHERE workspace_id=? AND branch=?)`, ws, branch).Scan(&exists)
	return exists, err
}

// GetCrate implements store.CrateStore.
func (s *Store) GetCrate(ctx context.Context, id string) (store.CrateRecord, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetCrate")
	ws, err := workspace(ctx)
	if err != nil {
		return store.CrateRecord{}, err
	}
	id = strings.TrimSpace(id)
	crate, err := scanCrate(documentRow(ctx, s.db, `SELECT `+crateColumns+` FROM crates WHERE workspace_id=? AND id=?`, ws, id), ws)
	if errors.Is(err, sql.ErrNoRows) {
		return store.CrateRecord{}, &store.CrateNotFoundError{ID: id}
	}
	if err != nil {
		return store.CrateRecord{}, err
	}
	requirementRows, err := documentRows(ctx, s.db, `SELECT requirement_id FROM crate_requirements WHERE workspace_id=? AND crate_id=? ORDER BY requirement_id`, ws, id)
	if err != nil {
		return store.CrateRecord{}, err
	}
	for requirementRows.Next() {
		var requirementID string
		if err := requirementRows.Scan(&requirementID); err != nil {
			requirementRows.Close()
			return store.CrateRecord{}, err
		}
		crate.RequirementIDs = append(crate.RequirementIDs, requirementID)
	}
	requirementRows.Close()
	if err := requirementRows.Err(); err != nil {
		return store.CrateRecord{}, err
	}
	rows, err := documentRows(ctx, s.db, `SELECT id,state FROM tasks WHERE workspace_id=? AND crate_id=? ORDER BY created_at,id`, ws, id)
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
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := documentRows(ctx, s.db, `SELECT `+crateColumns+` FROM crates WHERE workspace_id=? AND (?='' OR state=?)`, ws, string(query.State), string(query.State))
	if err != nil {
		return nil, err
	}
	crates := []store.Crate{}
	for rows.Next() {
		crate, err := scanCrate(rows, ws)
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
	requirementRows, err := documentRows(ctx, s.db, `SELECT crate_id,requirement_id FROM crate_requirements WHERE workspace_id=? ORDER BY crate_id,requirement_id`, ws)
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
	memberRows, err := documentRows(ctx, s.db, `SELECT crate_id,id,state FROM tasks WHERE workspace_id=? AND crate_id IS NOT NULL`, ws)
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
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	crates, err := s.ListCrates(ctx, query)
	if err != nil {
		return nil, err
	}
	rows, err := documentRows(ctx, s.db, `SELECT b.crate_id,b.headline,b.generated_at FROM crate_briefings b JOIN crates c ON c.workspace_id=b.workspace_id AND c.id=b.crate_id WHERE b.workspace_id=? AND (?='' OR c.state=?)`, ws, string(query.State), string(query.State))
	if err != nil {
		return nil, err
	}
	summaries := map[string]store.CrateBriefingSummary{}
	for rows.Next() {
		var crateID string
		var summary store.CrateBriefingSummary
		if err := rows.Scan(&crateID, &summary.Headline, &summary.GeneratedAt); err != nil {
			rows.Close()
			return nil, err
		}
		summaries[crateID] = summary
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return store.CrateListRows(crates, summaries), nil
}

// ListCrateWithBriefingsPage implements store.CrateStore in five set-based
// statements for a nonempty page: the count, the page, and the declared lists,
// member states, and briefing summaries of the page's crates.
func (s *Store) ListCrateWithBriefingsPage(ctx context.Context, query store.CrateListQuery, page store.PageQuery) ([]store.CrateListRow, int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListCrateWithBriefingsPage")
	ws, err := workspace(ctx)
	if err != nil {
		return nil, 0, err
	}
	crates, total, err := readDocumentWindow(ctx, s, page, documentWindow{
		selection: `SELECT ` + crateColumns + ` FROM crates`, table: `crates`,
		where: ` WHERE workspace_id=? AND (?='' OR state=?)`,
		// store.SortCrates orders text bytewise.
		order: `target_date IS NULL,target_date,BINARY name,BINARY id`,
		args:  []any{ws, string(query.State), string(query.State)},
	}, func(rows *documentResultSet) (store.Crate, error) { return scanCrate(rows, ws) })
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
	if err = eachHistoryLinksRow(ctx, s, func(rows *documentResultSet) error {
		var crateID, requirementID string
		if scanErr := rows.Scan(&crateID, &requirementID); scanErr != nil {
			return scanErr
		}
		declared[crateID] = append(declared[crateID], requirementID)
		return nil
	}, ids, func(marks string) string {
		return `SELECT crate_id,requirement_id FROM crate_requirements WHERE workspace_id=? AND crate_id IN (` + marks + `) ORDER BY crate_id,requirement_id`
	}, ws); err != nil {
		return nil, 0, err
	}
	var members []store.CrateMember
	if err = eachHistoryLinksRow(ctx, s, func(rows *documentResultSet) error {
		var member store.CrateMember
		if scanErr := rows.Scan(&member.CrateID, &member.TaskID, &member.State); scanErr != nil {
			return scanErr
		}
		members = append(members, member)
		return nil
	}, ids, func(marks string) string {
		return `SELECT crate_id,id,state FROM tasks WHERE workspace_id=? AND crate_id IN (` + marks + `)`
	}, ws); err != nil {
		return nil, 0, err
	}
	summaries := make(map[string]store.CrateBriefingSummary, len(crates))
	if err = eachHistoryLinksRow(ctx, s, func(rows *documentResultSet) error {
		var crateID string
		var summary store.CrateBriefingSummary
		if scanErr := rows.Scan(&crateID, &summary.Headline, &summary.GeneratedAt); scanErr != nil {
			return scanErr
		}
		summaries[crateID] = summary
		return nil
	}, ids, func(marks string) string {
		return `SELECT crate_id,headline,generated_at FROM crate_briefings WHERE workspace_id=? AND crate_id IN (` + marks + `)`
	}, ws); err != nil {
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
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := documentRows(ctx, s.db, `SELECT id,name FROM crates WHERE workspace_id=? AND id IN (`+taskMapMarks(len(ids))+`)`, append([]any{ws}, taskMapArgs(ids)...)...)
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
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := documentRows(ctx, s.db, `SELECT crate_id,id,title,state FROM tasks WHERE workspace_id=? AND crate_id IN (`+taskMapMarks(len(ids))+`) ORDER BY crate_id,created_at,id`, append([]any{ws}, taskMapArgs(ids)...)...)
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
// returns at most limit plus one rows. Migration 0047's key on (workspace_id,
// crate_id, created_at, id) gives the query an ordered path, and the LIMIT
// bounds the rows whichever plan the engine picks (component-crates invariant
// 20; DEC-105(4)).
func (s *Store) ListCrateMembersLimited(ctx context.Context, crateID, excludeTaskID string, limit int) ([]store.CrateMemberTask, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListCrateMembersLimited")
	if err := store.CheckCrateMemberLimit(limit); err != nil {
		return nil, false, err
	}
	ws, err := workspace(ctx)
	if err != nil {
		return nil, false, err
	}
	rows, err := documentRows(ctx, s.db, `SELECT id,title,state FROM tasks WHERE workspace_id=? AND crate_id=? AND id<>? ORDER BY created_at,id LIMIT ?`, ws, crateID, excludeTaskID, limit+1)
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
	ws, err := workspace(ctx)
	if err != nil {
		return store.CrateActivityPage{}, err
	}
	id = strings.TrimSpace(id)
	var count int
	if err := documentRow(ctx, s.db, `SELECT COUNT(*) FROM crates WHERE workspace_id=? AND id=?`, ws, id).Scan(&count); err != nil {
		return store.CrateActivityPage{}, err
	}
	if count == 0 {
		return store.CrateActivityPage{}, &store.CrateNotFoundError{ID: id}
	}
	args := append([]any{ws, id}, taskMapArgs(store.CrateActivityKinds)...)
	position := ""
	if cursor != nil {
		position = ` AND (e.at<? OR (e.at=? AND e.id<?))`
		args = append(args, cursor.At, cursor.At, cursor.ID)
	}
	args = append(args, limit+1)
	rows, err := documentRows(ctx, s.db, `SELECT e.id,COALESCE(e.task_id,''),COALESCE(e.job_id,''),e.kind,e.actor_id,e.actor_role,e.payload_json,e.at,t.title
FROM tasks t JOIN events_columnstore e ON e.workspace_id=t.workspace_id AND e.event_shard_key=t.id AND e.task_id=t.id
WHERE t.workspace_id=? AND t.crate_id=? AND e.kind IN (`+taskMapMarks(len(store.CrateActivityKinds))+`)`+position+`
ORDER BY e.at DESC, e.id DESC
LIMIT ?`, args...)
	if err != nil {
		return store.CrateActivityPage{}, err
	}
	defer rows.Close()
	var entries []store.CrateActivityEntry
	for rows.Next() {
		var entry store.CrateActivityEntry
		e := &entry.Event
		if err := rows.Scan(&e.ID, &e.TaskID, &e.JobID, &e.Kind, &e.ActorID, &e.ActorRole, &e.Payload, &e.At, &entry.TaskTitle); err != nil {
			return store.CrateActivityPage{}, err
		}
		e.At = e.At.UTC()
		entries = append(entries, entry)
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
// Lock order is destination crate state claim, then source and destination
// member claims in crate-ID order when they differ, then the task
// operation lock, so crossing moves cannot deadlock and a concurrent crate
// edit that claims the crate then members cannot deadlock with a join
// (component-persistence, SingleStore claimed records).
// changed is set inside the transaction function and read only after the
// transaction commits, so a retried or rolled-back attempt never reports it.
func (s *Store) moveTaskCrate(ctx context.Context, taskID, crateID string, repoBases map[string]string) (core.Task, bool, error) {
	if _, err := store.RequireActor(ctx); err != nil {
		return core.Task{}, false, err
	}
	ws, err := workspace(ctx)
	if err != nil {
		return core.Task{}, false, err
	}
	changed := false
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		changed = false
		var peeked sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT crate_id FROM tasks WHERE workspace_id=? AND id=?`, ws, taskID).Scan(&peeked); err != nil {
			return notFound(err, "task %s", taskID)
		}
		var crateBranch *string
		if crateID != "" {
			branch, err := lockJoinableCrateTx(ctx, tx, ws, crateID)
			if err != nil {
				return err
			}
			crateBranch = branch
		}
		var memberCrates []string
		if crateID != "" {
			memberCrates = append(memberCrates, crateID)
		}
		if peeked.String != "" && peeked.String != crateID {
			memberCrates = append(memberCrates, peeked.String)
		}
		slices.Sort(memberCrates)
		for _, id := range memberCrates {
			if err := claimCrateMembers(ctx, tx, ws, id); err != nil {
				return err
			}
		}
		if err := s.lockTaskOperation(ctx, tx, ws, taskID); err != nil {
			return err
		}
		// The new crate can narrow the task's decision mode, so the move waits
		// for a merge that relies on the present one.
		if err := s.lockDecisionPolicyChangeTx(ctx, tx); err != nil {
			return err
		}
		var current sql.NullString
		var repo, state, baseBranch string
		if err := tx.QueryRowContext(ctx, `SELECT crate_id, repo_name, state, base_branch FROM tasks WHERE workspace_id=? AND id=? FOR UPDATE`, ws, taskID).Scan(&current, &repo, &state, &baseBranch); err != nil {
			return notFound(err, "task %s", taskID)
		}
		if current.String != peeked.String {
			return fmt.Errorf("%w: task %s crate membership changed", store.ErrRetryable, taskID)
		}
		if current.String == crateID {
			return nil
		}
		if crateID != "" && crateBranch != nil {
			// The destination member claim above makes every earlier
			// membership write visible, so this read is complete.
			repos, err := crateRepositoriesTx(ctx, tx, ws, crateID)
			if err != nil {
				return err
			}
			if err := store.CheckCrateJoinRepository(crateID, crateBranch, repos, repo); err != nil {
				return err
			}
		}
		payload := store.TaskCrateMovePayload{TaskID: taskID, CrateID: crateID, LeftCrateID: current.String}
		values := map[string]any{"crate_id": nullString(crateID)}
		if crateID != "" && crateBranch != nil {
			if next, ok := store.CrateBaseRetarget(core.Task{ID: taskID, Repo: repo, State: core.TaskState(state), BaseBranch: baseBranch}, nil, *crateBranch, repoBases, true); ok {
				payload.PreviousBaseBranch = baseBranch
				payload.BaseBranch = next
				values["base_branch"] = next
			}
		}
		if err := taskWrite(ctx, tx, taskID, values); err != nil {
			return err
		}
		if err := taskEvent(ctx, tx, store.TaskCrateMoveEventPayload(payload, store.CrateTime(time.Now()))); err != nil {
			return err
		}
		if crateID != "" {
			if err := recordCrateMember(ctx, tx, ws, crateID, taskID, crateMemberJoined); err != nil {
				return err
			}
		}
		if peeked.String != "" && peeked.String != crateID {
			if err := recordCrateMember(ctx, tx, ws, peeked.String, taskID, crateMemberLeft); err != nil {
				return err
			}
		}
		if err := store.RequireNarrowedConfirmations(ctx, &decisionRows{ctx: ctx, tx: tx}, taskID); err != nil {
			return err
		}
		changed = true
		return nil
	})
	if err != nil {
		return core.Task{}, false, err
	}
	noteTaskTxCommit(ctx)
	// The commit result stays apart from the response read: a failed read
	// still reports a committed change, so the caller can start the briefing
	// for the crate this write set (component-crates invariant 36).
	task, err := s.GetTask(ctx, taskID)
	if err != nil {
		return core.Task{}, changed, err
	}
	return task, changed, nil
}

// lockJoinableCrateTx takes the crate's state claim and then reads the crate
// row FOR UPDATE so the branch is the value a just-committed edit wrote on
// that partition. The claim's holder is the committed state. Intake ignores
// the returned branch (component-persistence; component-crates invariants
// 3, 6, and 7).
func lockJoinableCrateTx(ctx context.Context, tx *sql.Tx, ws, crateID string) (*string, error) {
	holder, err := claimKey(ctx, tx, crateStateKey(ws, crateID))
	if err != nil {
		return nil, err
	}
	var state string
	var branch sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT state, branch FROM crates WHERE workspace_id=? AND id=? FOR UPDATE`, ws, crateID).Scan(&state, &branch)
	if errors.Is(err, sql.ErrNoRows) {
		if holder == "" {
			return nil, &store.CrateNotFoundError{ID: crateID}
		}
		state = holder
	} else if err != nil {
		return nil, err
	}
	if holder == string(store.CrateOpen) || holder == string(store.CrateClosed) {
		state = holder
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

// retargetCrateMembersTx claims the member key, waits for the last join to
// be visible, then takes member operation locks child-before-parent and
// writes adopted bases through taskWrite (req-crates AC-7.2;
// component-crates invariants 1 and 40; DEC-155(7); component-persistence,
// SingleStore claimed records).
func (s *Store) retargetCrateMembersTx(ctx context.Context, tx *sql.Tx, ws, crateID string, previous *string, newBranch string, repoBases map[string]string) ([]store.CrateRetargetedTask, error) {
	if err := claimCrateMembers(ctx, tx, ws, crateID); err != nil {
		return nil, err
	}
	ids, parentOf, err := crateMemberParentsTx(ctx, tx, ws, crateID)
	if err != nil {
		return nil, err
	}
	order := store.ChildFirstOrder(ids, parentOf)
	for _, id := range order {
		if err := s.lockTaskOperation(ctx, tx, ws, id); err != nil {
			return nil, err
		}
	}
	var retargets []store.CrateRetargetedTask
	for _, id := range order {
		var member core.Task
		var state string
		var memberCrate sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT id, repo_name, state, base_branch, crate_id FROM tasks WHERE workspace_id=? AND id=? FOR UPDATE`, ws, id).Scan(&member.ID, &member.Repo, &state, &member.BaseBranch, &memberCrate); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return nil, err
		}
		if !memberCrate.Valid || memberCrate.String != crateID || state == string(core.TaskMerged) || state == string(core.TaskClosed) {
			continue
		}
		member.State = core.TaskState(state)
		next, ok := store.CrateBaseRetarget(member, previous, newBranch, repoBases, false)
		if !ok {
			continue
		}
		if err := taskWrite(ctx, tx, id, map[string]any{"base_branch": next}); err != nil {
			return nil, err
		}
		retargets = append(retargets, store.CrateRetargetedTask{TaskID: member.ID, PreviousBaseBranch: member.BaseBranch, BaseBranch: next})
	}
	slices.SortFunc(retargets, func(a, b store.CrateRetargetedTask) int {
		return strings.Compare(a.TaskID, b.TaskID)
	})
	return retargets, nil
}

func crateMemberParentsTx(ctx context.Context, tx *sql.Tx, ws, crateID string) ([]string, map[string]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, COALESCE(parent_task_id, '') FROM tasks WHERE workspace_id=? AND crate_id=? AND state NOT IN ('merged','closed')`, ws, crateID)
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
	if err := loadTaskAncestorsTx(ctx, tx, ws, parentOf); err != nil {
		return nil, nil, err
	}
	return ids, parentOf, nil
}

func loadTaskAncestorsTx(ctx context.Context, tx *sql.Tx, ws string, parentOf map[string]string) error {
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
		rows, err := tx.QueryContext(ctx, `SELECT id, COALESCE(parent_task_id, '') FROM tasks WHERE workspace_id=? AND id IN (`+taskMapMarks(len(missing))+`)`, append([]any{ws}, taskMapArgs(missing)...)...)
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

func crateRequirementIDsTx(ctx context.Context, tx *sql.Tx, ws, crateID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT requirement_id FROM crate_requirements WHERE workspace_id=? AND crate_id=? ORDER BY requirement_id`, ws, crateID)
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
// crate's member claim, so the read sees every committed member.
func crateRepositoriesTx(ctx context.Context, tx *sql.Tx, ws, crateID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT repo_name FROM tasks WHERE workspace_id=? AND crate_id=? ORDER BY repo_name LIMIT ?`, ws, crateID, store.CrateRepositoryLimit)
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

func crateMembersTx(ctx context.Context, tx *sql.Tx, ws, crateID string) ([]store.CrateMember, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,state FROM tasks WHERE workspace_id=? AND crate_id=?`, ws, crateID)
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

// taskMembershipTx returns the crate of one task of the workspace, or "" when
// the workspace has no such task or the task is in no crate. The caller holds
// the member claim of the crate it compares with, so the answer stays true
// for that crate until the transaction ends.
func taskMembershipTx(ctx context.Context, tx *sql.Tx, ws, taskID string) (string, error) {
	var crateID sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT crate_id FROM tasks WHERE workspace_id=? AND id=?`, ws, taskID).Scan(&crateID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return crateID.String, nil
}

// lockIntakeCrateTx takes the crate claims of one creation and checks its
// branch choice under them. A joined crate's state claim and row lock come
// first. A stated branch then takes the workspace crate-branch claim, which
// waits until the last crate branch write is visible, so no crate takes the
// branch before this creation commits. The member claim comes last. UpdateCrate
// uses the same order. The returned crate is nil unless the task is a
// consolidation task (component-crates invariants 6, 7, and 43;
// component-persistence, SingleStore claimed records; req-crates AC-7.8;
// req-task-branch-assignment AC-2.13).
func lockIntakeCrateTx(ctx context.Context, tx *sql.Tx, ws string, t core.Task) (*store.Crate, error) {
	crateID := t.TaskCrateID()
	intake := store.TaskIntakeBranchFromContext(ctx)
	var consolidated *store.Crate
	var crateBranch *string
	if crateID != "" {
		branch, err := lockJoinableCrateTx(ctx, tx, ws, crateID)
		if err != nil {
			return nil, err
		}
		crateBranch = branch
	}
	if intake.Stated() {
		if crateID != "" && intake.Consolidation {
			// The state claim proved the crate open, and its row is locked,
			// so this read is the row the link update changes.
			crate, err := scanCrate(tx.QueryRowContext(ctx, `SELECT `+crateColumns+` FROM crates WHERE workspace_id=? AND id=? FOR UPDATE`, ws, crateID), ws)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("%w: crate %s is not visible", store.ErrRetryable, crateID)
			}
			if err != nil {
				return nil, err
			}
			crate.State = store.CrateOpen
			consolidated = &crate
		}
		if err := claimCrateBranches(ctx, tx, ws); err != nil {
			return nil, err
		}
		// The read leaves out only the crate a consolidation task
		// consolidates. No crate has an empty ID, so an ordinary task matches
		// every crate (req-task-branch-assignment AC-2.13).
		var held bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM crates WHERE workspace_id=? AND branch=? AND id<>?)`, ws, t.Branch, intake.ConsolidatedCrateID(t)).Scan(&held); err != nil {
			return nil, err
		}
		if err := store.CheckTaskIntakeCrateBranch(intake, t, consolidated, held); err != nil {
			return nil, err
		}
	}
	if crateID != "" {
		if err := claimCrateMembers(ctx, tx, ws, crateID); err != nil {
			return nil, err
		}
		if crateBranch != nil {
			// The member claim makes every earlier membership write
			// visible, so this read is complete.
			repos, err := crateRepositoriesTx(ctx, tx, ws, crateID)
			if err != nil {
				return nil, err
			}
			if err := store.CheckCrateJoinRepository(crateID, crateBranch, repos, t.Repo); err != nil {
				return nil, err
			}
		}
	}
	return consolidated, nil
}

// linkCrateConsolidationTx writes the new task as the crate's consolidation
// task and appends the crate.updated event, in the creating transaction. The
// update names only a vacant link and must change one row, so it never
// replaces another consolidation task (req-crates AC-7.8).
func linkCrateConsolidationTx(ctx context.Context, tx *sql.Tx, ws string, crate store.Crate, taskID string) error {
	written, err := tx.ExecContext(ctx, `UPDATE crates SET consolidation_task_id=? WHERE workspace_id=? AND id=? AND consolidation_task_id IS NULL`, taskID, ws, crate.ID)
	if err != nil {
		return err
	}
	changed, err := written.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return fmt.Errorf("%w: crate %s changed while its consolidation task was created", store.ErrRetryable, crate.ID)
	}
	now := time.Now()
	_, kind, payload := store.LinkCrateConsolidationTask(crate, taskID, now)
	if err := insertWorkspaceEvent(ctx, tx, core.Event{Kind: kind, At: store.CrateTime(now), Payload: payload}); err != nil {
		return err
	}
	return store.CrateConsolidationFault(ctx)
}

func replaceCrateRequirementsTx(ctx context.Context, tx *sql.Tx, ws, crateID string, ids []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM crate_requirements WHERE workspace_id=? AND crate_id=?`, ws, crateID); err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `INSERT INTO crate_requirements (workspace_id,crate_id,requirement_id) VALUES (?,?,?)`, ws, crateID, id); err != nil {
			return err
		}
	}
	return nil
}

func nullableDate(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

func nullableTime(value *time.Time) any {
	if value == nil {
		return nil
	}
	return *value
}

// crateInsightTaskColumns is the task scanner's column set for the insight
// read's member rows. The body is read as empty text: no part of the
// insight view or the next-action projection reads it.
var crateInsightTaskColumns = strings.Replace(taskColumns, ",body,", ",'' AS body,", 1)

// ReadCrateInsightInputs implements store.CrateStore in four set-based
// statements without correlated subqueries, whatever the member count: the
// crate row, the current member rows, and then the dependency edges with
// each target's ID, title, and state, and the events of the listed kinds,
// for the member IDs those rows hold.
// Each claim's stage comes from the order the claim records, or from the
// order row the claim names when the recorded payload carries no stage
// (component-crates invariant 22).
func (s *Store) ReadCrateInsightInputs(ctx context.Context, id string) (store.CrateInsightInputs, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReadCrateInsightInputs")
	ws, err := workspace(ctx)
	if err != nil {
		return store.CrateInsightInputs{}, err
	}
	id = strings.TrimSpace(id)
	crate, err := scanCrate(documentRow(ctx, s.db, `SELECT `+crateColumns+` FROM crates WHERE workspace_id=? AND id=?`, ws, id), ws)
	if errors.Is(err, sql.ErrNoRows) {
		return store.CrateInsightInputs{}, &store.CrateNotFoundError{ID: id}
	}
	if err != nil {
		return store.CrateInsightInputs{}, err
	}
	tasks, err := s.scanTaskMapRows(ctx, `SELECT `+crateInsightTaskColumns+` FROM tasks WHERE workspace_id=? AND crate_id=? ORDER BY created_at,id`, ws, id)
	if err != nil {
		return store.CrateInsightInputs{}, err
	}
	if len(tasks) == 0 {
		return store.AssembleCrateInsightInputs(crate, nil, nil, nil), nil
	}
	store.RunCrateInsightMembersReadHook()
	// The dependency and event statements read the member IDs the
	// member-row statement returned, scoped by workspace, so a member that
	// leaves the crate meanwhile keeps its dependencies and its events
	// (invariant 22). Events match by task ID, whatever crate an older
	// membership event names.
	ids := make([]string, len(tasks))
	for i, task := range tasks {
		ids[i] = task.ID
	}
	dependencies, err := s.readCrateInsightDependencies(ctx, ws, ids)
	if err != nil {
		return store.CrateInsightInputs{}, err
	}
	args := append(append([]any{ws}, taskMapArgs(ids)...), taskMapArgs(store.CrateInsightEventKinds)...)
	rows, err := documentRows(ctx, s.db, `SELECT e.task_id,e.id,e.kind,e.at,
	CASE WHEN e.kind='work_order.claimed' THEN NULL ELSE e.payload_json END,
	CASE WHEN e.kind='work_order.claimed' THEN COALESCE(NULLIF(JSON_EXTRACT_STRING(e.payload_json,'stage'),''),w.stage,'') ELSE '' END
FROM events_columnstore e
LEFT JOIN work_orders w ON e.kind='work_order.claimed' AND w.workspace_id=e.workspace_id AND w.id=JSON_EXTRACT_STRING(e.payload_json,'id')
WHERE e.workspace_id=? AND e.event_shard_key=e.task_id AND e.task_id IN (`+taskMapMarks(len(ids))+`) AND e.kind IN (`+taskMapMarks(len(store.CrateInsightEventKinds))+`)
ORDER BY e.task_id,e.at,e.id`, args...)
	if err != nil {
		return store.CrateInsightInputs{}, err
	}
	defer rows.Close()
	var events []store.CrateInsightEventRow
	for rows.Next() {
		var row store.CrateInsightEventRow
		var payload []byte
		var stage string
		if err := rows.Scan(&row.TaskID, &row.Event.ID, &row.Event.Kind, &row.Event.At, &payload, &stage); err != nil {
			return store.CrateInsightInputs{}, err
		}
		row.Event.Payload, row.Event.Stage = payload, core.Stage(stage)
		events = append(events, row)
	}
	if err := rows.Err(); err != nil {
		return store.CrateInsightInputs{}, err
	}
	return store.AssembleCrateInsightInputs(crate, tasks, dependencies, events), nil
}

// readCrateInsightDependencies reads, in one statement, every dependency
// edge of the listed members with the target's ID, title, and state. Every
// edge is read whatever its target's state or crate: the insight view keeps
// merged and closed targets and targets outside the crate (component-crates
// invariants 22 and 38).
func (s *Store) readCrateInsightDependencies(ctx context.Context, ws string, ids []string) ([]store.CrateInsightDependencyRow, error) {
	rows, err := documentRows(ctx, s.db, `SELECT d.task_id,t.id,t.title,t.state
FROM task_dependencies d
JOIN tasks t ON t.workspace_id=d.workspace_id AND t.id=d.depends_on_task_id
WHERE d.workspace_id=? AND d.task_id IN (`+taskMapMarks(len(ids))+`)
ORDER BY d.task_id,t.id`, append([]any{ws}, taskMapArgs(ids)...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var dependencies []store.CrateInsightDependencyRow
	for rows.Next() {
		var row store.CrateInsightDependencyRow
		var state string
		if err := rows.Scan(&row.TaskID, &row.Dependency.ID, &row.Dependency.Title, &state); err != nil {
			return nil, err
		}
		row.Dependency.State = core.TaskState(state)
		dependencies = append(dependencies, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return dependencies, nil
}
