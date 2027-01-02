package singlestore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// staleContextMigrationVersion creates the saved-version tables. Go then
// replays each open task's recorded events into them.
const staleContextMigrationVersion = 89

type staleQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// staleTablesMissing reports a read of a table that the stale-context
// migration creates on a schema from before it. A statement error does not
// end a SingleStore transaction, so the caller reads it as nothing saved.
func staleTablesMissing(err error) bool {
	var driver *mysql.MySQLError
	return errors.As(err, &driver) && driver.Number == 1146
}

func staleInList(values []string) (string, []any) {
	marks := make([]string, len(values))
	args := make([]any, len(values))
	for i, value := range values {
		marks[i], args[i] = "?", value
	}
	return strings.Join(marks, ","), args
}

func staleDecisionLookup(ctx context.Context, q staleQueryer, workspaceID string) store.StaleDecisionLookup {
	return func(ids []string) (map[string]core.StaleDecisionState, error) {
		out := map[string]core.StaleDecisionState{}
		if len(ids) == 0 {
			return out, nil
		}
		marks, args := staleInList(ids)
		rows, err := q.QueryContext(ctx, `SELECT id,status,COALESCE(superseded_by,'') FROM decisions WHERE workspace_id=? AND id IN (`+marks+`)`, append([]any{workspaceID}, args...)...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var id, status, successor string
			if err := rows.Scan(&id, &status, &successor); err != nil {
				return nil, err
			}
			out[id] = core.StaleDecisionState{Found: true, Status: core.DecisionStatus(status), SupersededBy: successor}
		}
		return out, rows.Err()
	}
}

func staleDocumentStatesTx(ctx context.Context, q staleQueryer, table, workspaceID string, ids []string) (map[string]core.StaleDocumentState, error) {
	out := map[string]core.StaleDocumentState{}
	if len(ids) == 0 {
		return out, nil
	}
	marks, args := staleInList(ids)
	rows, err := q.QueryContext(ctx, `SELECT id,COALESCE(current_version,0),archived_at IS NOT NULL FROM `+table+` WHERE workspace_id=? AND id IN (`+marks+`)`, append([]any{workspaceID}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var state core.StaleDocumentState
		if err := rows.Scan(&id, &state.CurrentVersion, &state.Retired); err != nil {
			return nil, err
		}
		state.Found = true
		out[id] = state
	}
	return out, rows.Err()
}

func staleAuthorityTx(ctx context.Context, q staleQueryer, workspaceID string, pins []core.StaleContextPin) (core.StaleContextAuthority, error) {
	requirements, designs, decisions := store.StaleContextAuthorityKeys(pins)
	var authority core.StaleContextAuthority
	var err error
	if authority.Requirements, err = staleDocumentStatesTx(ctx, q, "requirements", workspaceID, requirements); err != nil {
		return authority, err
	}
	if authority.Designs, err = staleDocumentStatesTx(ctx, q, "system_designs", workspaceID, designs); err != nil {
		return authority, err
	}
	authority.Decisions, err = store.LoadStaleDecisionChains(decisions, staleDecisionLookup(ctx, q, workspaceID))
	return authority, err
}

func stalePinsTx(ctx context.Context, q staleQueryer, workspaceID string, taskIDs []string) (map[string][]core.StaleContextPin, error) {
	out := map[string][]core.StaleContextPin{}
	if len(taskIDs) == 0 {
		return out, nil
	}
	marks, args := staleInList(taskIDs)
	rows, err := q.QueryContext(ctx, `SELECT task_id,kind,subject_id,version,retired,resolved_id,sources FROM task_stale_context_pins
		WHERE workspace_id=? AND task_id IN (`+marks+`) ORDER BY task_id,kind,subject_id`, append([]any{workspaceID}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var taskID, kind, sources string
		var pin core.StaleContextPin
		if err := rows.Scan(&taskID, &kind, &pin.ID, &pin.Version, &pin.Retired, &pin.ResolvedID, &sources); err != nil {
			return nil, err
		}
		pin.Sources = store.SplitStaleSources(sources)
		pin.Kind = core.StaleContextKind(kind)
		out[taskID] = append(out[taskID], pin)
	}
	return out, rows.Err()
}

func stalePolicyTx(ctx context.Context, q staleQueryer, workspaceID string) (core.StaleContextPolicySetting, error) {
	var setting core.StaleContextPolicySetting
	var policy string
	err := q.QueryRowContext(ctx, `SELECT policy,updated_by,updated_at FROM workspace_stale_context_policies WHERE workspace_id=?`, workspaceID).Scan(&policy, &setting.UpdatedBy, &setting.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return core.StaleContextPolicySetting{Policy: core.StaleContextWarn}, nil
	}
	if err != nil {
		return setting, err
	}
	setting.Policy = core.EffectiveStaleContextPolicy(policy)
	setting.UpdatedAt = setting.UpdatedAt.UTC()
	return setting, nil
}

// staleEligibleTasksTx returns the listed tasks that detection still covers,
// or every such task of the workspace when taskIDs is nil: open and never
// claimed for implementation, verification, or review.
func staleEligibleTasksTx(ctx context.Context, q staleQueryer, workspaceID string, taskIDs []string) ([]string, error) {
	query := `SELECT t.id FROM tasks t LEFT JOIN task_stale_context m ON m.workspace_id=t.workspace_id AND m.task_id=t.id
		WHERE t.workspace_id=? AND t.state NOT IN ('merged','closed') AND m.task_id IS NULL`
	args := []any{workspaceID}
	if taskIDs != nil {
		if len(taskIDs) == 0 {
			return nil, nil
		}
		marks, ids := staleInList(taskIDs)
		query += ` AND t.id IN (` + marks + `)`
		args = append(args, ids...)
	} else {
		query += ` AND EXISTS (SELECT 1 FROM task_stale_context_pins p WHERE p.workspace_id=t.workspace_id AND p.task_id=t.id)`
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	eligible := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		eligible = append(eligible, id)
	}
	return eligible, rows.Err()
}

func staleChangesTx(ctx context.Context, q staleQueryer, workspaceID string, taskIDs []string) (map[string][]core.StaleContextChange, error) {
	out := map[string][]core.StaleContextChange{}
	eligible, err := staleEligibleTasksTx(ctx, q, workspaceID, taskIDs)
	if err != nil || len(eligible) == 0 {
		return out, err
	}
	pins, err := stalePinsTx(ctx, q, workspaceID, eligible)
	if err != nil {
		return nil, err
	}
	all := []core.StaleContextPin{}
	for _, taskPins := range pins {
		all = append(all, taskPins...)
	}
	authority, err := staleAuthorityTx(ctx, q, workspaceID, all)
	if err != nil {
		return nil, err
	}
	for _, id := range eligible {
		out[id] = core.CompareStaleContext(pins[id], authority)
	}
	return out, nil
}

// staleTaskIDs lists every stale task of the workspace. The task filter
// narrows with it before paging and totals. It reads every open pin of the
// workspace, which is the first limit as open work grows.
func (s *Store) staleTaskIDs(ctx context.Context, workspaceID string) ([]string, error) {
	var changes map[string][]core.StaleContextChange
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var err error
		changes, err = staleChangesTx(ctx, tx, workspaceID, nil)
		return err
	})
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for id, taskChanges := range changes {
		if len(taskChanges) > 0 {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func insertStalePinTx(ctx context.Context, q staleQueryer, workspaceID, taskID string, pin core.StaleContextPin, at time.Time, replace bool) error {
	statement := `INSERT IGNORE INTO task_stale_context_pins(workspace_id,task_id,kind,subject_id,version,retired,resolved_id,sources,pinned_at) VALUES (?,?,?,?,?,?,?,?,?)`
	if replace {
		statement = `INSERT INTO task_stale_context_pins(workspace_id,task_id,kind,subject_id,version,retired,resolved_id,sources,pinned_at) VALUES (?,?,?,?,?,?,?,?,?)
			ON DUPLICATE KEY UPDATE version=VALUES(version),retired=VALUES(retired),resolved_id=VALUES(resolved_id),sources=VALUES(sources),pinned_at=VALUES(pinned_at)`
	}
	_, err := q.ExecContext(ctx, statement, workspaceID, taskID, string(pin.Kind), pin.ID, pin.Version, pin.Retired, pin.ResolvedID, store.JoinStaleSources(pin.Sources), at)
	return err
}

// applyStaleContextEventTx saves the versions that one recorded task event
// brings, in the transaction that records it. backfill marks a replay of old
// events: a replayed claim ends detection and saves no difference, because
// the authority it saw is not known.
func applyStaleContextEventTx(ctx context.Context, q staleQueryer, workspaceID string, event core.Event, backfill bool) error {
	effect, ok := store.StaleContextEffectOf(event)
	if !ok {
		return nil
	}
	var exists int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE workspace_id=? AND id=?`, workspaceID, event.TaskID).Scan(&exists)
	if err != nil || exists == 0 {
		return err
	}
	var delivered int
	err = q.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_stale_context WHERE workspace_id=? AND task_id=?`, workspaceID, event.TaskID).Scan(&delivered)
	if staleTablesMissing(err) {
		return nil
	}
	if err != nil || delivered > 0 {
		return err
	}
	at := event.At
	if at.IsZero() {
		at = time.Now().UTC()
	}
	if effect.Claim != nil {
		var record any
		if !backfill {
			// The claim compares again after it moved its design versions.
			// Under block a task stale at this point refuses the claim and
			// rolls it back; under warn the claim saves what it saw.
			result, err := staleClaimComparisonTx(ctx, q, workspaceID, event.TaskID)
			if err != nil {
				return err
			}
			claim := *effect.Claim
			claim.UpdatedAt = at
			saved, err := store.StaleClaimOutcome(claim, *result)
			if err != nil {
				return err
			}
			if saved != nil {
				record = string(core.JSONPayload(saved))
			}
		}
		_, err = q.ExecContext(ctx, `INSERT IGNORE INTO task_stale_context(workspace_id,task_id,delivery_claimed_at,claim_json) VALUES (?,?,?,?)`, workspaceID, event.TaskID, at, record)
		return err
	}
	if effect.Remove != nil {
		if _, err = q.ExecContext(ctx, `DELETE FROM task_stale_context_pins WHERE workspace_id=? AND task_id=? AND kind=? AND subject_id=?`,
			workspaceID, event.TaskID, string(effect.Remove.Kind), effect.Remove.ID); err != nil {
			return err
		}
	}
	// A replayed plan attach keeps the recorded versions: the authority of
	// that time is not known, and today's would accept later changes.
	if effect.RefreshAll && !backfill {
		if err = refreshStalePinsTx(ctx, q, workspaceID, event.TaskID, at); err != nil {
			return err
		}
	}
	if effect.Add != nil {
		if err = insertStalePinTx(ctx, q, workspaceID, event.TaskID, *effect.Add, at, false); err != nil {
			return err
		}
	}
	if effect.SyncDecisions {
		return syncStaleDecisionPinsTx(ctx, q, workspaceID, event.TaskID, at)
	}
	return nil
}

// syncStaleDecisionPinsTx recomputes the decisions the task relies on and
// their sources, and adds, updates, or drops decision pins to match.
func syncStaleDecisionPinsTx(ctx context.Context, q staleQueryer, workspaceID, taskID string, at time.Time) error {
	in := store.StaleDecisionInputs{Designs: map[string]string{}}
	var title, body string
	if err := q.QueryRowContext(ctx, `SELECT repo_name,title,body FROM tasks WHERE workspace_id=? AND id=?`, workspaceID, taskID).Scan(&in.Repository, &title, &body); err != nil {
		return err
	}
	in.Text = title + "\n" + body
	err := q.QueryRowContext(ctx, `SELECT content FROM task_specs WHERE workspace_id=? AND task_id=? ORDER BY version DESC LIMIT 1`, workspaceID, taskID).Scan(&in.Plan)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	pins, err := stalePinsTx(ctx, q, workspaceID, []string{taskID})
	if err != nil {
		return err
	}
	for _, pin := range pins[taskID] {
		switch pin.Kind {
		case core.StaleContextRequirement:
			in.RequirementIDs = append(in.RequirementIDs, pin.ID)
		case core.StaleContextSystemDesign:
			var content string
			err := q.QueryRowContext(ctx, `SELECT content FROM system_design_versions WHERE workspace_id=? AND document_id=? AND version=?`, workspaceID, pin.ID, pin.Version).Scan(&content)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			in.Designs[pin.ID] = content
		}
	}
	pinned := map[string]bool{}
	for _, pin := range pins[taskID] {
		if pin.Kind == core.StaleContextDecision {
			pinned[pin.ID] = true
		}
	}
	query := `SELECT id,status,COALESCE(superseded_by,''),requirement_ids,governs FROM decisions WHERE workspace_id=? AND ((status='confirmed' AND COALESCE(superseded_by,'')='')`
	args := []any{workspaceID}
	if len(pinned) > 0 {
		ids := make([]string, 0, len(pinned))
		for id := range pinned {
			ids = append(ids, id)
		}
		marks, values := staleInList(ids)
		query += ` OR id IN (` + marks + `)`
		args = append(args, values...)
	}
	rows, err := q.QueryContext(ctx, query+`)`, args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var decision core.Decision
		var status, requirements, governs string
		if err := rows.Scan(&decision.ID, &status, &decision.SupersededBy, &requirements, &governs); err != nil {
			rows.Close()
			return err
		}
		decision.Status = core.DecisionStatus(status)
		if err := json.Unmarshal([]byte(requirements), &decision.RequirementIDs); err != nil {
			rows.Close()
			return fmt.Errorf("decision %s requirement_ids: %w", decision.ID, err)
		}
		if err := json.Unmarshal([]byte(governs), &decision.Governs); err != nil {
			rows.Close()
			return fmt.Errorf("decision %s governs: %w", decision.ID, err)
		}
		if decision.IsActive() {
			in.Active = append(in.Active, decision)
		}
		if pinned[decision.ID] {
			in.Pinned = append(in.Pinned, decision)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	upserts, deletes, err := store.SyncStaleDecisionPins(pins[taskID], store.StaleDecisionSources(in), staleDecisionLookup(ctx, q, workspaceID))
	if err != nil {
		return err
	}
	if len(deletes) > 0 {
		marks, ids := staleInList(deletes)
		if _, err := q.ExecContext(ctx, `DELETE FROM task_stale_context_pins WHERE workspace_id=? AND task_id=? AND kind='decision' AND subject_id IN (`+marks+`)`, append([]any{workspaceID, taskID}, ids...)...); err != nil {
			return err
		}
	}
	for _, pin := range upserts {
		if err := insertStalePinTx(ctx, q, workspaceID, taskID, pin, at, true); err != nil {
			return err
		}
	}
	return nil
}

// staleClaimComparisonTx makes the one comparison a claim uses. It reads the
// policy row FOR UPDATE, so a policy change that holds the row waits for the
// claim or the claim waits for it.
func staleClaimComparisonTx(ctx context.Context, q staleQueryer, workspaceID, taskID string) (*store.StaleClaimComparison, error) {
	var policy string
	err := q.QueryRowContext(ctx, `SELECT policy FROM workspace_stale_context_policies WHERE workspace_id=? FOR UPDATE`, workspaceID).Scan(&policy)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	changes, err := staleChangesTx(ctx, q, workspaceID, []string{taskID})
	if err != nil {
		return nil, err
	}
	return &store.StaleClaimComparison{Changes: changes[taskID], Policy: core.EffectiveStaleContextPolicy(policy)}, nil
}

// refreshStalePinsTx moves every saved version of a task to the committed
// authority.
func refreshStalePinsTx(ctx context.Context, q staleQueryer, workspaceID, taskID string, at time.Time) error {
	pins, err := stalePinsTx(ctx, q, workspaceID, []string{taskID})
	if err != nil {
		return err
	}
	authority, err := staleAuthorityTx(ctx, q, workspaceID, pins[taskID])
	if err != nil {
		return err
	}
	for _, pin := range core.AcknowledgeStaleContextPins(pins[taskID], authority) {
		if err = insertStalePinTx(ctx, q, workspaceID, taskID, pin, at, true); err != nil {
			return err
		}
	}
	return nil
}

// staleContextClaimRefusalTx refuses a first delivery claim of a stale task
// under the block policy. The claim calls it before it writes anything.
// staleClaimAdmittedHook is a test seam that runs after the claim's early
// stale-context check, so a test can commit a confirmation before the claim
// moves its design versions. Production code never sets it.
var staleClaimAdmittedHook func(context.Context, core.WorkOrder)

func staleContextClaimRefusalTx(ctx context.Context, q staleQueryer, workspaceID string, order core.WorkOrder) error {
	if !core.StaleContextDeliveryStage(order.Stage) {
		return nil
	}
	result, err := staleClaimComparisonTx(ctx, q, workspaceID, order.TaskID)
	if staleTablesMissing(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if staleClaimAdmittedHook != nil {
		staleClaimAdmittedHook(ctx, order)
	}
	if result.Policy != core.StaleContextBlock {
		return nil
	}
	if stale := core.NewStaleContext(result.Changes, core.StaleContextBlock); stale != nil {
		return store.StaleContextBlockedRefusal(order, *stale)
	}
	return nil
}

// migrateStaleContext replays the events of every open task into the new
// tables. A document keeps the version its attachment recorded, and a cited
// decision the one in effect now, so no change is invented. A replay that
// stops part way runs again: every write ignores a row that exists.
func (s *Store) migrateStaleContext(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT e.workspace_id,e.task_id,e.kind,e.payload_json,e.at FROM events_columnstore e
		JOIN tasks t ON t.workspace_id=e.workspace_id AND t.id=e.task_id
		WHERE e.task_id IS NOT NULL AND t.state NOT IN ('merged','closed')
		  AND e.kind IN ('task.created','spec.version_created','work_order.claimed',
		    'task.context_requirement_added','task.context_requirement_activated','task.context_requirement_removed',
		    'task.context_design_added','task.context_design_activated','task.context_design_removed')
		ORDER BY e.workspace_id,e.task_id,e.at,e.id`)
	if err != nil {
		return err
	}
	type replayed struct {
		workspace string
		event     core.Event
	}
	var events []replayed
	for rows.Next() {
		var item replayed
		var payload string
		if err := rows.Scan(&item.workspace, &item.event.TaskID, &item.event.Kind, &payload, &item.event.At); err != nil {
			rows.Close()
			return err
		}
		item.event.Payload = json.RawMessage(payload)
		events = append(events, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, item := range events {
		if err := applyStaleContextEventTx(ctx, s.db, item.workspace, item.event, true); err != nil {
			return fmt.Errorf("task %s event %s: %w", item.event.TaskID, item.event.Kind, err)
		}
	}
	return nil
}

func (s *Store) StaleContextForTasks(ctx context.Context, taskIDs []string) (map[string]core.StaleContext, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "StaleContextForTasks")
	workspaceID, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]core.StaleContext{}
	if len(taskIDs) == 0 {
		return out, nil
	}
	var setting core.StaleContextPolicySetting
	var changes map[string][]core.StaleContextChange
	// The read runs in one transaction, whose path translates driver errors.
	if err = s.withTx(ctx, func(tx *sql.Tx) error {
		if setting, err = stalePolicyTx(ctx, tx, workspaceID); err != nil {
			return err
		}
		changes, err = staleChangesTx(ctx, tx, workspaceID, taskIDs)
		return err
	}); err != nil {
		return nil, err
	}
	for id, taskChanges := range changes {
		if stale := core.NewStaleContext(taskChanges, setting.Policy); stale != nil {
			out[id] = *stale
		}
	}
	return out, nil
}

func (s *Store) StaleContextClaim(ctx context.Context, taskID string) (core.StaleContextClaim, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "StaleContextClaim")
	workspaceID, err := workspace(ctx)
	if err != nil {
		return core.StaleContextClaim{}, false, err
	}
	var raw sql.NullString
	err = documentRow(ctx, s.db, `SELECT claim_json FROM task_stale_context WHERE workspace_id=? AND task_id=?`, workspaceID, taskID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (!raw.Valid || raw.String == "")) {
		return core.StaleContextClaim{}, false, nil
	}
	if err != nil {
		return core.StaleContextClaim{}, false, err
	}
	var record core.StaleContextClaim
	if err := json.Unmarshal([]byte(raw.String), &record); err != nil {
		return core.StaleContextClaim{}, false, err
	}
	return record, true, nil
}

func (s *Store) StaleContextPins(ctx context.Context, taskID string) ([]core.StaleContextPin, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "StaleContextPins")
	workspaceID, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	var exists int
	if err := documentRow(ctx, s.db, `SELECT COUNT(*) FROM tasks WHERE workspace_id=? AND id=?`, workspaceID, taskID).Scan(&exists); err != nil {
		return nil, err
	}
	if exists == 0 {
		return nil, fmt.Errorf("%w: task %s", store.ErrNotFound, taskID)
	}
	var pins map[string][]core.StaleContextPin
	if err = s.withTx(ctx, func(tx *sql.Tx) error {
		pins, err = stalePinsTx(ctx, tx, workspaceID, []string{taskID})
		return err
	}); err != nil {
		return nil, err
	}
	out := append([]core.StaleContextPin{}, pins[taskID]...)
	core.SortStaleContextPins(out)
	return out, nil
}

func (s *Store) GetStaleContextPolicy(ctx context.Context) (core.StaleContextPolicySetting, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetStaleContextPolicy")
	workspaceID, err := workspace(ctx)
	if err != nil {
		return core.StaleContextPolicySetting{}, err
	}
	var setting core.StaleContextPolicySetting
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		setting, err = stalePolicyTx(ctx, tx, workspaceID)
		return err
	})
	return setting, err
}

func (s *Store) SetStaleContextPolicy(ctx context.Context, policy core.StaleContextPolicy) (core.StaleContextPolicySetting, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "SetStaleContextPolicy")
	actor, err := store.RequireActor(ctx)
	if err != nil {
		return core.StaleContextPolicySetting{}, err
	}
	workspaceID, err := workspace(ctx)
	if err != nil {
		return core.StaleContextPolicySetting{}, err
	}
	parsed, valid := core.ParseStaleContextPolicy(string(policy))
	if !valid {
		return core.StaleContextPolicySetting{}, store.Refusef("stale context policy must be warn or block")
	}
	var setting core.StaleContextPolicySetting
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		previous, err := stalePolicyTx(ctx, tx, workspaceID)
		if err != nil {
			return err
		}
		if previous.Policy == parsed && previous.UpdatedBy != "" {
			setting = previous
			return nil
		}
		setting = core.StaleContextPolicySetting{Policy: parsed, UpdatedBy: actor.ID, UpdatedAt: time.Now().UTC().Truncate(time.Microsecond)}
		if _, err = tx.ExecContext(ctx, `INSERT INTO workspace_stale_context_policies(workspace_id,policy,updated_by,updated_at) VALUES (?,?,?,?)
			ON DUPLICATE KEY UPDATE policy=VALUES(policy),updated_by=VALUES(updated_by),updated_at=VALUES(updated_at)`,
			workspaceID, string(parsed), setting.UpdatedBy, setting.UpdatedAt); err != nil {
			return err
		}
		return insertWorkspaceEvent(ctx, tx, core.Event{Kind: store.StaleContextPolicyChangedEvent, At: setting.UpdatedAt, Payload: core.JSONPayload(map[string]any{
			"workspace_id": workspaceID, "from": previous.Policy, "to": parsed,
		})})
	})
	return setting, err
}

func (s *Store) AcknowledgeStaleContext(ctx context.Context, taskID, revision string) (core.StaleContextAcknowledgement, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AcknowledgeStaleContext")
	if _, err := store.RequireActor(ctx); err != nil {
		return core.StaleContextAcknowledgement{}, err
	}
	workspaceID, err := workspace(ctx)
	if err != nil {
		return core.StaleContextAcknowledgement{}, err
	}
	var result core.StaleContextAcknowledgement
	// The claim takes the same task lock, so a claim and an acknowledgement of
	// one task never interleave.
	err = s.taskTx(ctx, taskID, func(tx *sql.Tx) error {
		var state string
		err := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE workspace_id=? AND id=?`, workspaceID, taskID).Scan(&state)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: task %s", store.ErrNotFound, taskID)
		}
		if err != nil {
			return err
		}
		var delivered int
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_stale_context WHERE workspace_id=? AND task_id=?`, workspaceID, taskID).Scan(&delivered); err != nil {
			return err
		}
		if core.TaskTerminal(core.TaskState(state)) || delivered > 0 {
			return store.StaleContextNotEligibleRefusal(taskID)
		}
		pins, err := stalePinsTx(ctx, tx, workspaceID, []string{taskID})
		if err != nil {
			return err
		}
		authority, err := staleAuthorityTx(ctx, tx, workspaceID, pins[taskID])
		if err != nil {
			return err
		}
		result, err = store.PlanStaleContextAcknowledgement(taskID, pins[taskID], authority, revision)
		if err != nil || !result.Changed {
			return err
		}
		now := time.Now().UTC()
		for _, pin := range result.After {
			if err = insertStalePinTx(ctx, tx, workspaceID, taskID, pin, now, true); err != nil {
				return err
			}
		}
		// The accepted design versions can cite other decisions, so the
		// decision sources follow them, and the audit names the result.
		if err = syncStaleDecisionPinsTx(ctx, tx, workspaceID, taskID, now); err != nil {
			return err
		}
		after, err := stalePinsTx(ctx, tx, workspaceID, []string{taskID})
		if err != nil {
			return err
		}
		result.After = append([]core.StaleContextPin{}, after[taskID]...)
		core.SortStaleContextPins(result.After)
		return insertEvent(ctx, tx, core.Event{TaskID: taskID, Kind: store.StaleContextAcknowledgedEvent, At: now,
			Payload: store.StaleContextAcknowledgedPayload(result, core.StaleContextRevision(result.Cleared))})
	})
	if err != nil {
		return core.StaleContextAcknowledgement{}, err
	}
	return result, nil
}
