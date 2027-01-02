package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

// staleContextMigrationVersion creates the saved-version tables. Go then
// replays each open task's recorded events into them.
const staleContextMigrationVersion = 226

func staleDecisionLookup(ctx context.Context, q db.DBTX, workspaceID string) store.StaleDecisionLookup {
	return func(ids []string) (map[string]core.StaleDecisionState, error) {
		rows, err := q.Query(ctx, `SELECT id,status,COALESCE(superseded_by,'') FROM decisions WHERE workspace_id=$1 AND id=ANY($2::text[])`, workspaceID, ids)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[string]core.StaleDecisionState{}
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

func staleDocumentStatesTx(ctx context.Context, q db.DBTX, table, workspaceID string, ids []string) (map[string]core.StaleDocumentState, error) {
	out := map[string]core.StaleDocumentState{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT id,COALESCE(current_version,0),archived_at IS NOT NULL FROM `+table+` WHERE workspace_id=$1 AND id=ANY($2::text[])`, workspaceID, ids)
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

func staleAuthorityTx(ctx context.Context, q db.DBTX, workspaceID string, pins []core.StaleContextPin) (core.StaleContextAuthority, error) {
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

func stalePinsTx(ctx context.Context, q db.DBTX, workspaceID string, taskIDs []string) (map[string][]core.StaleContextPin, error) {
	out := map[string][]core.StaleContextPin{}
	if len(taskIDs) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT task_id,kind,subject_id,version,retired,resolved_id,sources FROM task_stale_context_pins
		WHERE workspace_id=$1 AND task_id=ANY($2::text[]) ORDER BY task_id,kind,subject_id`, workspaceID, taskIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var taskID, sources string
		var pin core.StaleContextPin
		if err := rows.Scan(&taskID, &pin.Kind, &pin.ID, &pin.Version, &pin.Retired, &pin.ResolvedID, &sources); err != nil {
			return nil, err
		}
		pin.Sources = store.SplitStaleSources(sources)
		out[taskID] = append(out[taskID], pin)
	}
	return out, rows.Err()
}

func stalePolicyTx(ctx context.Context, q db.DBTX, workspaceID string) (core.StaleContextPolicySetting, error) {
	var setting core.StaleContextPolicySetting
	var policy string
	err := q.QueryRow(ctx, `SELECT policy,updated_by,updated_at FROM workspace_stale_context_policies WHERE workspace_id=$1`, workspaceID).Scan(&policy, &setting.UpdatedBy, &setting.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return core.StaleContextPolicySetting{Policy: core.StaleContextWarn}, nil
	}
	if err != nil {
		return setting, err
	}
	setting.Policy = core.EffectiveStaleContextPolicy(policy)
	setting.UpdatedAt = setting.UpdatedAt.UTC()
	return setting, nil
}

// staleChangesTx compares each listed task that detection still covers: open
// and never claimed for implementation, verification, or review.
func staleChangesTx(ctx context.Context, q db.DBTX, workspaceID string, taskIDs []string) (map[string][]core.StaleContextChange, error) {
	out := map[string][]core.StaleContextChange{}
	if len(taskIDs) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT t.id FROM tasks t WHERE t.workspace_id=$1 AND t.id=ANY($2::text[]) AND t.state NOT IN ('merged','closed')
		AND NOT EXISTS (SELECT 1 FROM task_stale_context m WHERE m.workspace_id=t.workspace_id AND m.task_id=t.id)`, workspaceID, taskIDs)
	if err != nil {
		return nil, err
	}
	eligible := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		eligible = append(eligible, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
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

func insertStalePinTx(ctx context.Context, q db.DBTX, workspaceID, taskID string, pin core.StaleContextPin, at time.Time, replace bool) error {
	statement := `INSERT INTO task_stale_context_pins(workspace_id,task_id,kind,subject_id,version,retired,resolved_id,sources,pinned_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT (workspace_id,task_id,kind,subject_id) DO NOTHING`
	if replace {
		statement = `INSERT INTO task_stale_context_pins(workspace_id,task_id,kind,subject_id,version,retired,resolved_id,sources,pinned_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT (workspace_id,task_id,kind,subject_id)
		DO UPDATE SET version=EXCLUDED.version,retired=EXCLUDED.retired,resolved_id=EXCLUDED.resolved_id,sources=EXCLUDED.sources,pinned_at=EXCLUDED.pinned_at`
	}
	_, err := q.Exec(ctx, statement, workspaceID, taskID, string(pin.Kind), pin.ID, pin.Version, pin.Retired, pin.ResolvedID, store.JoinStaleSources(pin.Sources), at)
	return err
}

// applyStaleContextEventTx saves the versions that one recorded task event
// brings, in the transaction that records it. backfill marks a replay of old
// events: a replayed claim ends detection and saves no difference, because
// the authority it saw is not known.
func applyStaleContextEventTx(ctx context.Context, q db.DBTX, event core.Event, backfill bool) error {
	effect, ok := store.StaleContextEffectOf(event)
	if !ok {
		return nil
	}
	// A schema from before the stale-context migration has no tables to
	// write, so an older fixture or a start before the upgrade saves nothing.
	// The check rides on the task read, because a failed statement would end
	// the caller's transaction.
	var workspaceID string
	var present bool
	err := q.QueryRow(ctx, `SELECT workspace_id,to_regclass('task_stale_context_pins') IS NOT NULL FROM tasks WHERE id=$1`, event.TaskID).Scan(&workspaceID, &present)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !present) {
		return nil
	}
	if err != nil {
		return err
	}
	var delivered bool
	if err = q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM task_stale_context WHERE workspace_id=$1 AND task_id=$2)`, workspaceID, event.TaskID).Scan(&delivered); err != nil || delivered {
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
				record = core.JSONPayload(saved)
			}
		}
		_, err = q.Exec(ctx, `INSERT INTO task_stale_context(workspace_id,task_id,delivery_claimed_at,claim_json) VALUES ($1,$2,$3,$4)
			ON CONFLICT (workspace_id,task_id) DO NOTHING`, workspaceID, event.TaskID, at, record)
		return err
	}
	if effect.Remove != nil {
		if _, err = q.Exec(ctx, `DELETE FROM task_stale_context_pins WHERE workspace_id=$1 AND task_id=$2 AND kind=$3 AND subject_id=$4`,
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
func syncStaleDecisionPinsTx(ctx context.Context, q db.DBTX, workspaceID, taskID string, at time.Time) error {
	in := store.StaleDecisionInputs{Designs: map[string]string{}}
	var title, body string
	if err := q.QueryRow(ctx, `SELECT repo_name,title,body FROM tasks WHERE workspace_id=$1 AND id=$2`, workspaceID, taskID).Scan(&in.Repository, &title, &body); err != nil {
		return err
	}
	in.Text = title + "\n" + body
	err := q.QueryRow(ctx, `SELECT content FROM task_specs WHERE task_id=$1 ORDER BY version DESC LIMIT 1`, taskID).Scan(&in.Plan)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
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
			err := q.QueryRow(ctx, `SELECT content FROM system_design_versions WHERE workspace_id=$1 AND document_id=$2 AND version=$3`, workspaceID, pin.ID, pin.Version).Scan(&content)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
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
	pinnedIDs := make([]string, 0, len(pinned))
	for id := range pinned {
		pinnedIDs = append(pinnedIDs, id)
	}
	rows, err := q.Query(ctx, `SELECT id,status,COALESCE(superseded_by,''),requirement_ids,governs FROM decisions
		WHERE workspace_id=$1 AND ((status='confirmed' AND superseded_by IS NULL) OR id=ANY($2::text[]))`, workspaceID, pinnedIDs)
	if err != nil {
		return err
	}
	for rows.Next() {
		var decision core.Decision
		var status string
		var requirements, governs []byte
		if err := rows.Scan(&decision.ID, &status, &decision.SupersededBy, &requirements, &governs); err != nil {
			rows.Close()
			return err
		}
		decision.Status = core.DecisionStatus(status)
		if err := json.Unmarshal(requirements, &decision.RequirementIDs); err != nil {
			rows.Close()
			return fmt.Errorf("decision %s requirement_ids: %w", decision.ID, err)
		}
		if err := json.Unmarshal(governs, &decision.Governs); err != nil {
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
		if _, err := q.Exec(ctx, `DELETE FROM task_stale_context_pins WHERE workspace_id=$1 AND task_id=$2 AND kind='decision' AND subject_id=ANY($3::text[])`, workspaceID, taskID, deletes); err != nil {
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

// staleClaimComparisonTx makes the one comparison a claim uses. It takes the
// shared form of the lock that a policy change takes, so a claim never reads
// a policy that a change is replacing.
func staleClaimComparisonTx(ctx context.Context, q db.DBTX, workspaceID, taskID string) (*store.StaleClaimComparison, error) {
	if _, err := q.Exec(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext($1))", staleContextPolicyLockKey(workspaceID)); err != nil {
		return nil, err
	}
	setting, err := stalePolicyTx(ctx, q, workspaceID)
	if err != nil {
		return nil, err
	}
	changes, err := staleChangesTx(ctx, q, workspaceID, []string{taskID})
	if err != nil {
		return nil, err
	}
	return &store.StaleClaimComparison{Changes: changes[taskID], Policy: setting.Policy}, nil
}

func staleContextPolicyLockKey(workspaceID string) string {
	return "conveyor:stale-context-policy:" + workspaceID
}

// refreshStalePinsTx moves every saved version of a task to the committed
// authority and returns the acknowledgement it made.
func refreshStalePinsTx(ctx context.Context, q db.DBTX, workspaceID, taskID string, at time.Time) error {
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
func staleContextClaimRefusalTx(ctx context.Context, q db.DBTX, workspaceID string, order core.WorkOrder) error {
	if !core.StaleContextDeliveryStage(order.Stage) {
		return nil
	}
	if present, err := staleTablesPresentTx(ctx, q); err != nil || !present {
		return err
	}
	result, err := staleClaimComparisonTx(ctx, q, workspaceID, order.TaskID)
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

// staleClaimAdmittedHook is a test seam that runs after the claim's early
// stale-context check, so a test can commit a confirmation before the claim
// moves its design versions. Production code never sets it.
var staleClaimAdmittedHook func(context.Context, core.WorkOrder)

// staleTablesPresentTx reports whether the stale-context migration has run on
// this schema. A claim or a plan attach on an older schema checks nothing.
func staleTablesPresentTx(ctx context.Context, q db.DBTX) (bool, error) {
	var present bool
	err := q.QueryRow(ctx, `SELECT to_regclass('task_stale_context_pins') IS NOT NULL`).Scan(&present)
	return present, err
}

// backfillStaleContext replays the events of every open task into the new
// tables. A document keeps the version its attachment recorded, and a cited
// decision the one in effect now, so no change is invented.
func backfillStaleContext(ctx context.Context, tx pgx.Tx) error {
	rows, err := tx.Query(ctx, `SELECT e.task_id,e.kind,e.payload_json,e.at FROM events e JOIN tasks t ON t.id=e.task_id
		WHERE e.task_id IS NOT NULL AND t.state NOT IN ('merged','closed')
		  AND e.kind IN ('task.created','spec.version_created','work_order.claimed',
		    'task.context_requirement_added','task.context_requirement_activated','task.context_requirement_removed',
		    'task.context_design_added','task.context_design_activated','task.context_design_removed')
		ORDER BY e.task_id,e.at,e.id`)
	if err != nil {
		return err
	}
	var events []core.Event
	for rows.Next() {
		var event core.Event
		if err := rows.Scan(&event.TaskID, &event.Kind, &event.Payload, &event.At); err != nil {
			rows.Close()
			return err
		}
		events = append(events, event)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, event := range events {
		if err := applyStaleContextEventTx(ctx, tx, event, true); err != nil {
			return fmt.Errorf("task %s event %s: %w", event.TaskID, event.Kind, err)
		}
	}
	return nil
}

func (s *Store) StaleContextForTasks(ctx context.Context, taskIDs []string) (map[string]core.StaleContext, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "StaleContextForTasks")
	workspaceID, ok := store.WorkspaceFromContext(ctx)
	if !ok {
		return nil, store.ErrWorkspaceRequired
	}
	out := map[string]core.StaleContext{}
	if len(taskIDs) == 0 {
		return out, nil
	}
	tx, err := s.beginWith(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly, IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	setting, err := stalePolicyTx(ctx, tx, workspaceID)
	if err != nil {
		return nil, err
	}
	changes, err := staleChangesTx(ctx, tx, workspaceID, taskIDs)
	if err != nil {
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
	workspaceID, ok := store.WorkspaceFromContext(ctx)
	if !ok {
		return core.StaleContextClaim{}, false, store.ErrWorkspaceRequired
	}
	var raw []byte
	err := s.boundary.QueryRow(ctx, `SELECT claim_json FROM task_stale_context WHERE workspace_id=$1 AND task_id=$2`, workspaceID, taskID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && len(raw) == 0) {
		return core.StaleContextClaim{}, false, nil
	}
	if err != nil {
		return core.StaleContextClaim{}, false, err
	}
	var record core.StaleContextClaim
	if err := json.Unmarshal(raw, &record); err != nil {
		return core.StaleContextClaim{}, false, err
	}
	return record, true, nil
}

func (s *Store) StaleContextPins(ctx context.Context, taskID string) ([]core.StaleContextPin, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "StaleContextPins")
	workspaceID, ok := store.WorkspaceFromContext(ctx)
	if !ok {
		return nil, store.ErrWorkspaceRequired
	}
	var exists bool
	if err := s.boundary.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM tasks WHERE workspace_id=$1 AND id=$2)`, workspaceID, taskID).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("%w: task %s", store.ErrNotFound, taskID)
	}
	pins, err := stalePinsTx(ctx, s.boundary, workspaceID, []string{taskID})
	if err != nil {
		return nil, err
	}
	out := append([]core.StaleContextPin{}, pins[taskID]...)
	core.SortStaleContextPins(out)
	return out, nil
}

func (s *Store) GetStaleContextPolicy(ctx context.Context) (core.StaleContextPolicySetting, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetStaleContextPolicy")
	workspaceID, ok := store.WorkspaceFromContext(ctx)
	if !ok {
		return core.StaleContextPolicySetting{}, store.ErrWorkspaceRequired
	}
	return stalePolicyTx(ctx, s.boundary, workspaceID)
}

func (s *Store) SetStaleContextPolicy(ctx context.Context, policy core.StaleContextPolicy) (core.StaleContextPolicySetting, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "SetStaleContextPolicy")
	actor, err := store.RequireActor(ctx)
	if err != nil {
		return core.StaleContextPolicySetting{}, err
	}
	workspaceID, ok := store.WorkspaceFromContext(ctx)
	if !ok {
		return core.StaleContextPolicySetting{}, store.ErrWorkspaceRequired
	}
	parsed, valid := core.ParseStaleContextPolicy(string(policy))
	if !valid {
		return core.StaleContextPolicySetting{}, store.Refusef("stale context policy must be warn or block")
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return core.StaleContextPolicySetting{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", staleContextPolicyLockKey(workspaceID)); err != nil {
		return core.StaleContextPolicySetting{}, err
	}
	previous, err := stalePolicyTx(ctx, tx, workspaceID)
	if err != nil {
		return core.StaleContextPolicySetting{}, err
	}
	if previous.Policy == parsed && previous.UpdatedBy != "" {
		return previous, tx.Commit(ctx)
	}
	setting := core.StaleContextPolicySetting{Policy: parsed, UpdatedBy: actor.ID, UpdatedAt: time.Now().UTC().Truncate(time.Microsecond)}
	if _, err = tx.Exec(ctx, `INSERT INTO workspace_stale_context_policies(workspace_id,policy,updated_by,updated_at) VALUES ($1,$2,$3,$4)
		ON CONFLICT (workspace_id) DO UPDATE SET policy=EXCLUDED.policy,updated_by=EXCLUDED.updated_by,updated_at=EXCLUDED.updated_at`,
		workspaceID, string(parsed), setting.UpdatedBy, setting.UpdatedAt); err != nil {
		return core.StaleContextPolicySetting{}, err
	}
	if err = insertWorkspaceEvent(ctx, db.New(tx), core.Event{Kind: store.StaleContextPolicyChangedEvent, At: setting.UpdatedAt, Payload: core.JSONPayload(map[string]any{
		"workspace_id": workspaceID, "from": previous.Policy, "to": parsed,
	})}); err != nil {
		return core.StaleContextPolicySetting{}, err
	}
	return setting, tx.Commit(ctx)
}

func (s *Store) AcknowledgeStaleContext(ctx context.Context, taskID, revision string) (core.StaleContextAcknowledgement, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AcknowledgeStaleContext")
	if _, err := store.RequireActor(ctx); err != nil {
		return core.StaleContextAcknowledgement{}, err
	}
	workspaceID, ok := store.WorkspaceFromContext(ctx)
	if !ok {
		return core.StaleContextAcknowledgement{}, store.ErrWorkspaceRequired
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return core.StaleContextAcknowledgement{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// The claim takes this lock too, so a claim and an acknowledgement of one
	// task never interleave.
	if err = lockWorkOrderTaskTx(ctx, tx, workspaceID, taskID); err != nil {
		return core.StaleContextAcknowledgement{}, err
	}
	var state string
	err = tx.QueryRow(ctx, `SELECT state FROM tasks WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspaceID, taskID).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return core.StaleContextAcknowledgement{}, fmt.Errorf("%w: task %s", store.ErrNotFound, taskID)
	}
	if err != nil {
		return core.StaleContextAcknowledgement{}, err
	}
	var delivered bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM task_stale_context WHERE workspace_id=$1 AND task_id=$2)`, workspaceID, taskID).Scan(&delivered); err != nil {
		return core.StaleContextAcknowledgement{}, err
	}
	if core.TaskTerminal(core.TaskState(state)) || delivered {
		return core.StaleContextAcknowledgement{}, store.StaleContextNotEligibleRefusal(taskID)
	}
	pins, err := stalePinsTx(ctx, tx, workspaceID, []string{taskID})
	if err != nil {
		return core.StaleContextAcknowledgement{}, err
	}
	authority, err := staleAuthorityTx(ctx, tx, workspaceID, pins[taskID])
	if err != nil {
		return core.StaleContextAcknowledgement{}, err
	}
	result, err := store.PlanStaleContextAcknowledgement(taskID, pins[taskID], authority, revision)
	if err != nil || !result.Changed {
		return result, err
	}
	now := time.Now().UTC()
	for _, pin := range result.After {
		if err = insertStalePinTx(ctx, tx, workspaceID, taskID, pin, now, true); err != nil {
			return core.StaleContextAcknowledgement{}, err
		}
	}
	// The accepted design versions can cite other decisions, so the
	// decision sources follow them, and the audit names the result.
	if err = syncStaleDecisionPinsTx(ctx, tx, workspaceID, taskID, now); err != nil {
		return core.StaleContextAcknowledgement{}, err
	}
	after, err := stalePinsTx(ctx, tx, workspaceID, []string{taskID})
	if err != nil {
		return core.StaleContextAcknowledgement{}, err
	}
	result.After = append([]core.StaleContextPin{}, after[taskID]...)
	core.SortStaleContextPins(result.After)
	if err = insertEvent(ctx, db.New(tx), core.Event{TaskID: taskID, Kind: store.StaleContextAcknowledgedEvent, At: now,
		Payload: store.StaleContextAcknowledgedPayload(result, core.StaleContextRevision(result.Cleared))}); err != nil {
		return core.StaleContextAcknowledgement{}, err
	}
	return result, tx.Commit(ctx)
}
