package store

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// SeedEventsForTest appends test-only events with controlled IDs, mapping
// each relative rank onto a base far above the allocator. The allocator is
// not advanced, so later ordinary appends receive lower IDs, as SingleStore's
// per-aggregator ranges can produce.
func SeedEventsForTest(t *testing.T, st Backend, ctx context.Context, base int64, events []core.Event) []core.Event {
	t.Helper()
	m := st.(*volatileMemory).memory
	m.mu.Lock()
	defer m.mu.Unlock()
	if base == 0 {
		base = m.nextEventID + 1<<40
		for _, items := range m.events {
			for _, e := range items {
				base = max(base, e.ID+1<<40)
			}
		}
	}
	out := make([]core.Event, 0, len(events))
	for _, e := range events {
		if _, ok := m.tasks[e.TaskID]; (!ok && e.TaskID != "") || e.ID <= 0 || e.At.IsZero() {
			t.Fatalf("seed event needs an existing or empty task, a positive rank and a time: %+v", e)
		}
		e.ID = base + e.ID
		if e.Payload == nil {
			e.Payload = core.JSONPayload(struct{}{})
		}
		if e.ActorRole == "" {
			e.ActorID, e.ActorRole = "system", core.ActorSystem
		}
		m.events[e.TaskID] = append(m.events[e.TaskID], e)
		m.refreshMemoryTaskActivityLocked(e.TaskID)
		// The seed leaves the allocator alone, so this is the only sign of it.
		m.lifecycleAuditSeeds++
		out = append(out, e)
	}
	return out
}

// SeedArtifactMetadataForTest models a historical row, bypassing intake only
// inside test binaries. Ownership links remain unchanged.
func SeedArtifactMetadataForTest(t *testing.T, st Backend, ctx context.Context, a core.Artifact, content []byte) {
	t.Helper()
	m := st.(*volatileMemory).memory
	m.mu.Lock()
	defer m.mu.Unlock()
	ws, _ := WorkspaceFromContext(ctx)
	key := memoryArtifactKey{workspace: ws, id: a.ID}
	existing, ok := m.artifacts[key]
	if !ok {
		t.Fatal("seed requires an existing artifact")
	}
	existing.meta = a
	existing.content = append([]byte(nil), content...)
	for i := range existing.links {
		existing.links[i].ContentType = a.ContentType
		existing.links[i].SizeBytes = a.SizeBytes
	}
	m.artifacts[key] = existing
}

// ArtifactRowCountsForTest counts the stored files and the stored links of one
// file ID in one workspace.
func ArtifactRowCountsForTest(t *testing.T, st Backend, workspace, id string) (artifacts, links int) {
	t.Helper()
	m := st.(*volatileMemory).memory
	m.mu.RLock()
	defer m.mu.RUnlock()
	stored, ok := m.artifacts[memoryArtifactKey{workspace: workspace, id: id}]
	if ok {
		artifacts = 1
	}
	return artifacts, len(stored.links)
}

// SeedLineageLinkForTest inserts one retained link row as historical
// migrations left it; no public writer accepts a link (component-lineage).
func SeedLineageLinkForTest(t *testing.T, st Backend, link core.LineageLink) {
	t.Helper()
	m := st.(*volatileMemory).memory
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lineage.put(link)
}

// SeedStoredTaskHoldForTest sets one task's stored historical hold to true,
// as a row written before the hold retirement would read; no public writer
// can (DEC-125(3); component-persistence).
func SeedStoredTaskHoldForTest(t *testing.T, st Backend, taskID string) {
	t.Helper()
	m := st.(*volatileMemory).memory
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[taskID]
	if !ok {
		t.Fatal("seed requires an existing task")
	}
	task.Hold = true
	m.tasks[taskID] = task
}

// SeedLegacySpecGateForTest marks one plan version as a legacy materializing
// version, which only a migration recorded.
func SeedLegacySpecGateForTest(t *testing.T, st Backend, taskID string, version int) {
	t.Helper()
	m := st.(*volatileMemory).memory
	m.mu.Lock()
	defer m.mu.Unlock()
	for index := range m.specs[taskID] {
		if m.specs[taskID][index].Version == version {
			m.specs[taskID][index].LegacyGate = true
			return
		}
	}
	t.Fatal("seed requires an existing plan version")
}

func RestoreSupersededDeliveriesForTest(t *testing.T, st Backend, taskID string) {
	t.Helper()
	m := st.(*volatileMemory).memory
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, d := range m.verificationDeliveries {
		if d.TaskID == taskID && d.State == "superseded" {
			d.State = "pending"
			m.verificationDeliveries[key] = d
		}
	}
}

// RestoreHistoricalDeliveryForTest sets one superseded delivery generation of
// a task back to an older state, as releases before the supersede rule left
// older generations.
func RestoreHistoricalDeliveryForTest(t *testing.T, st Backend, taskID string, generation int, state, errorClass string, nextAttemptAt *time.Time) {
	t.Helper()
	m := st.(*volatileMemory).memory
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, d := range m.verificationDeliveries {
		if d.TaskID == taskID && d.Generation == generation && d.State == "superseded" {
			d.State, d.ErrorClass, d.NextAttemptAt = state, errorClass, nextAttemptAt
			m.verificationDeliveries[key] = d
			return
		}
	}
	t.Fatalf("task %s has no superseded delivery generation %d", taskID, generation)
}

// SeedForeignVerificationOperationForTest stores a copy of one of the task's
// operation rows whose payload does not decode.
func SeedForeignVerificationOperationForTest(t *testing.T, st Backend, taskID string) {
	t.Helper()
	m := st.(*volatileMemory).memory
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, row := range m.verificationRows {
		if row.TaskID == taskID && row.Table == "verification_operations" {
			row.ID += "-malformed"
			row.LogicalKey += "-malformed"
			row.State = "completed"
			row.Body = []byte(`{"ID":7,"StepID":7}`)
			m.verificationRows[taskWorkspace(m, taskID)+"\x00"+row.Table+"\x00"+row.ID] = row
			return
		}
	}
	t.Fatalf("task %s has no operation row", taskID)
}

func taskWorkspace(m *memory, taskID string) string { return m.tasks[taskID].Workspace }

// SeedStoredStaleWorkOrderForTest sets one stored order to the retired stale
// value, as a row the retired queue clock left would read; no command writes
// it any more (component-work-orders invariant 5). With exhausted it stores
// the automatic-recovery exhaustion that clock could leave, and a non-zero
// scheduledAt stores that next automatic recovery time.
func SeedStoredStaleWorkOrderForTest(t *testing.T, st Backend, orderID string, exhausted bool, scheduledAt time.Time) {
	t.Helper()
	m := st.(*volatileMemory).memory
	m.mu.Lock()
	defer m.mu.Unlock()
	order, ok := m.workOrders[orderID]
	if !ok {
		t.Fatal("seed requires an existing work order")
	}
	order.State, order.Claimable = core.WorkOrderStale, false
	if exhausted {
		order.RetrySuppressed, order.RetrySuppressionReason = true, core.AutomaticRecoveryExhaustedReason
		order.AutomaticRecoveryCount, order.AutomaticRecoveryWindowStartedAt = 2, time.Now().UTC().Add(-time.Hour)
		order.NextAutomaticRecoveryAt = time.Time{}
	}
	if !scheduledAt.IsZero() {
		order.NextAutomaticRecoveryAt = scheduledAt
	}
	m.workOrders[orderID] = order
}

// SeedStoredArchiveForTest marks one live document archived and nothing else, as
// a release before the archive effects left it.
func SeedStoredArchiveForTest(t *testing.T, st Backend, ctx context.Context, tier, documentID string) {
	t.Helper()
	m := st.(*volatileMemory).memory
	m.mu.Lock()
	defer m.mu.Unlock()
	workspace, _ := WorkspaceFromContext(ctx)
	key, now := memoryScopedKey{workspace: workspace, id: documentID}, time.Now().UTC()
	switch tier {
	case core.DecisionSweepTierRequirement:
		document, ok := m.requirements[key]
		if !ok || document.Archived {
			t.Fatalf("seed requires the live requirement %s", documentID)
		}
		document.Archived, document.ArchivedBy, document.ArchivedAt, document.UpdatedAt = true, "earlier-release", now, now
		m.requirements[key] = document
	case core.DecisionSweepTierSystemDesign:
		document, ok := m.systemDesigns[key]
		if !ok || document.Archived {
			t.Fatalf("seed requires the live system design %s", documentID)
		}
		document.Archived, document.ArchivedBy, document.ArchivedAt, document.UpdatedAt = true, "earlier-release", now, now
		m.systemDesigns[key] = document
	default:
		t.Fatalf("seed cannot archive tier %q", tier)
	}
}

// WorkspaceEventsForTest returns the bound workspace's events without a task.
// The volatile ledger keeps those events of every workspace in one list. An
// event whose payload names another workspace belongs to that workspace.
func (m *memory) WorkspaceEventsForTest(ctx context.Context, kindPrefix string) ([]core.Event, error) {
	workspace, _ := WorkspaceFromContext(ctx)
	events, err := m.ListEvents(ctx, "")
	var out []core.Event
	for _, event := range events {
		var scope struct {
			WorkspaceID string `json:"workspace_id"`
		}
		if json.Unmarshal(event.Payload, &scope) == nil && scope.WorkspaceID != "" && scope.WorkspaceID != workspace {
			continue
		}
		if strings.HasPrefix(event.Kind, kindPrefix) {
			out = append(out, event)
		}
	}
	return out, err
}

// SelectArchiveRepairForTest runs the start-up repair's read and returns its
// write step.
func (m *memory) SelectArchiveRepairForTest(ctx context.Context) (func(context.Context) error, error) {
	refs := m.archivedDocumentsToRepair(ctx)
	return func(ctx context.Context) error { return m.repairArchivedDocuments(ctx, refs) }, nil
}

// ClaimIdentitiesForTest returns a copy of one task's rows in the
// claim-identity ledger of the context's workspace.
func ClaimIdentitiesForTest(st Backend, ctx context.Context, taskID string) []ClaimIdentity {
	m := st.(*volatileMemory).memory
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace, _ := WorkspaceFromContext(ctx)
	return slices.Clone(m.claimIdentities[memoryScopedKey{workspace: workspace, id: taskID}])
}

// SeedClaimRulePinsForTest writes the four stored execution pins of one order
// and changes nothing else.
func SeedClaimRulePinsForTest(t *testing.T, st Backend, orderID, model, harness, effort string, harnessConfig *core.HarnessSnapshot) {
	t.Helper()
	m := st.(*volatileMemory).memory
	m.mu.Lock()
	defer m.mu.Unlock()
	order, ok := m.workOrders[orderID]
	if !ok {
		t.Fatal("seed requires an existing work order")
	}
	order.RequiredModel, order.RequiredHarness, order.RequiredEffort = model, harness, effort
	order.RequiredHarnessConfig = detachedHarnessForTest(t, harnessConfig)
	m.workOrders[orderID] = order
}

// StoredClaimRulePinsForTest returns the four stored execution pins of one
// order, with a copy of the harness configuration.
func StoredClaimRulePinsForTest(t *testing.T, st Backend, orderID string) (model, harness, effort string, harnessConfig *core.HarnessSnapshot) {
	t.Helper()
	m := st.(*volatileMemory).memory
	m.mu.RLock()
	defer m.mu.RUnlock()
	order, ok := m.workOrders[orderID]
	if !ok {
		t.Fatal("read requires an existing work order")
	}
	return order.RequiredModel, order.RequiredHarness, order.RequiredEffort, detachedHarnessForTest(t, order.RequiredHarnessConfig)
}

func detachedHarnessForTest(t *testing.T, harness *core.HarnessSnapshot) *core.HarnessSnapshot {
	t.Helper()
	if harness == nil {
		return nil
	}
	raw, err := json.Marshal(harness)
	if err != nil {
		t.Fatal(err)
	}
	var detached core.HarnessSnapshot
	if err = json.Unmarshal(raw, &detached); err != nil {
		t.Fatal(err)
	}
	return &detached
}

// SeedRiskRatingForTest stores one numbered risk rating and its risk.rated
// event as a review verdict recorded a reviewer rating before verdicts
// stopped stating a tier; no public writer accepts that source
// (req-risk-based-review AC-5.6; component-risk-review invariant 17).
func SeedRiskRatingForTest(t *testing.T, st Backend, ctx context.Context, rating core.RiskRating) {
	t.Helper()
	m := st.(*volatileMemory).memory
	m.mu.Lock()
	defer m.mu.Unlock()
	task, key, err := m.riskTaskLocked(ctx, rating.TaskID)
	if err != nil || task.ID == "" {
		t.Fatalf("seed requires an existing task: %v", err)
	}
	m.insertRiskRatingLocked(ctx, key, rating)
}

// SeedWorkspaceConfigYAMLForTest replaces one workspace's stored
// configuration document with raw YAML without changing its version, as a
// row an earlier release wrote; no public writer accepts a raw document.
func SeedWorkspaceConfigYAMLForTest(t *testing.T, st Backend, workspace, raw string) {
	t.Helper()
	m := st.(*volatileMemory)
	m.mu.Lock()
	defer m.mu.Unlock()
	record, ok := m.workspaces[workspace]
	if !ok {
		t.Fatal("seed requires an existing workspace")
	}
	record.ConfigYAML = raw
	m.workspaces[workspace] = record
}

// WorkspaceConfigYAMLForTest returns one workspace's stored configuration
// document; no public read exposes the raw bytes.
func WorkspaceConfigYAMLForTest(t *testing.T, st Backend, workspace string) string {
	t.Helper()
	m := st.(*volatileMemory)
	m.mu.RLock()
	defer m.mu.RUnlock()
	record, ok := m.workspaces[workspace]
	if !ok {
		t.Fatal("read requires an existing workspace")
	}
	return record.ConfigYAML
}

// SeedSetupContractForTest replaces one task's setup contract with the
// decoding of raw, as the durable backends read a row an earlier encoding
// wrote; no public writer accepts a raw contract.
func SeedSetupContractForTest(t *testing.T, st Backend, taskID, raw string) {
	t.Helper()
	var setup config.PolicyContract
	if err := json.Unmarshal([]byte(raw), &setup); err != nil {
		t.Fatal(err)
	}
	m := st.(*volatileMemory).memory
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[taskID]
	if !ok {
		t.Fatal("seed requires an existing task")
	}
	task.SetupContract = setup
	m.tasks[taskID] = task
}

// SeedTaskIntakeKeyForTest stores key as one task's intake key without the
// CreateTask uniqueness check, so a conformance case can hold the duplicate
// key a SingleStore row can carry.
func SeedTaskIntakeKeyForTest(t *testing.T, st Backend, taskID, key string) bool {
	t.Helper()
	m := st.(*volatileMemory).memory
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[taskID]
	if !ok {
		t.Fatal("seed requires an existing task")
	}
	task.IntakeKey = key
	m.tasks[taskID] = task
	return true
}

// SeedHistoricalVerificationForTest replaces one stored verification row's
// body and, when orderID is set, that work order's checkpoint, as an earlier
// release wrote them while server grants existed; no public writer can
// (DEC-175(4)). The rows are keyed by workspace, and the order is the stored
// copy that every read returns.
func SeedHistoricalVerificationForTest(t *testing.T, st Backend, ctx context.Context, table, id string, paths [][]string, values []json.RawMessage, orderID string, checkpoint json.RawMessage) {
	t.Helper()
	ws, ok := WorkspaceFromContext(ctx)
	if !ok {
		t.Fatal("seed requires a workspace context")
	}
	if table != "verification_attempts" && table != "verification_contexts" && table != "verification_operations" {
		t.Fatalf("seed table %q is not a historical verification table", table)
	}
	m := st.(*volatileMemory).memory
	m.mu.Lock()
	defer m.mu.Unlock()
	if id != "" {
		key := ws + "\x00" + table + "\x00" + id
		row, ok := m.verificationRows[key]
		if !ok {
			t.Fatal("seed requires an existing verification row")
		}
		var body any
		if err := json.Unmarshal(row.Body, &body); err != nil {
			t.Fatal(err)
		}
		for i, path := range paths {
			var value any
			if err := json.Unmarshal(values[i], &value); err != nil {
				t.Fatal(err)
			}
			node, ok := body.(map[string]any)
			for _, k := range path[:len(path)-1] {
				if !ok {
					break
				}
				node, ok = node[k].(map[string]any)
			}
			if !ok {
				t.Fatalf("seed path %v is absent", path)
			}
			node[path[len(path)-1]] = value
		}
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		row.Body = encoded
		m.verificationRows[key] = row
	}
	if orderID != "" {
		order, ok := m.workOrders[orderID]
		if !ok {
			t.Fatal("seed requires an existing work order")
		}
		var stored core.WorkOrderCheckpoint
		if err := json.Unmarshal(checkpoint, &stored); err != nil {
			t.Fatal(err)
		}
		order.Checkpoint = &stored
		m.workOrders[orderID] = order
	}
}

func VerificationOperationBodyForTest(t *testing.T, st Backend, ctx context.Context, id string) json.RawMessage {
	t.Helper()
	ws, ok := WorkspaceFromContext(ctx)
	if !ok {
		t.Fatal("read requires a workspace context")
	}
	m := st.(*volatileMemory).memory
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.verificationRows[ws+"\x00verification_operations\x00"+id]
	if !ok {
		t.Fatal("operation not found")
	}
	return append(json.RawMessage(nil), row.Body...)
}

// SeedVerificationAttemptAuthorizationForTest sets one stored attempt's
// ReplayAuthorizationID, as an ungated start wrote it before ungated starts
// stopped recording the caller's ID; no public writer can
// (component-verification-service invariant 19).
func SeedVerificationAttemptAuthorizationForTest(t *testing.T, st Backend, ctx context.Context, attemptID, authorizationID string) {
	t.Helper()
	ws, ok := WorkspaceFromContext(ctx)
	if !ok {
		t.Fatal("seed requires a workspace context")
	}
	m := st.(*volatileMemory).memory
	m.mu.Lock()
	defer m.mu.Unlock()
	key := ws + "\x00verification_attempts\x00" + attemptID
	row, ok := m.verificationRows[key]
	if !ok {
		t.Fatal("seed requires an existing attempt")
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(row.Body, &body); err != nil {
		t.Fatal(err)
	}
	id, err := json.Marshal(authorizationID)
	if err != nil {
		t.Fatal(err)
	}
	body["ReplayAuthorizationID"] = id
	if row.Body, err = json.Marshal(body); err != nil {
		t.Fatal(err)
	}
	m.verificationRows[key] = row
}

// ImplementerEvidenceRowsForTest returns every evidence staging row, stored
// file, and link of one workspace, repeats included.
func ImplementerEvidenceRowsForTest(t *testing.T, st Backend, workspace string) (staging, blobs, links []string) {
	t.Helper()
	m := st.(*volatileMemory).memory
	staging = ImplementerUploadStagingForTest(st, workspace)
	m.mu.RLock()
	defer m.mu.RUnlock()
	for key, artifact := range m.artifacts {
		if key.workspace != workspace {
			continue
		}
		blobs = append(blobs, key.id)
		for _, link := range artifact.links {
			links = append(links, link.ID+"|"+link.TaskID+"|"+string(link.Role))
		}
	}
	return staging, blobs, links
}

// SeedMergeJudgmentHistory appends one task-less workspace event through the
// normal writer, so a shared case can start from the judgment an earlier
// release stored. AppendEvent takes only task events.
func (m *memory) SeedMergeJudgmentHistory(ctx context.Context, event core.Event) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.appendEventLocked(ctx, event)
	return nil
}
