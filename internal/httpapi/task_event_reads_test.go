package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

type countingEventPages struct {
	store.Store
	listEventPage atomic.Int32
}

func (c *countingEventPages) ListEventPage(ctx context.Context, taskID string, page store.PageQuery) (store.EventPage, error) {
	c.listEventPage.Add(1)
	return c.Store.ListEventPage(ctx, taskID, page)
}

func (c *countingEventPages) EventPageRevision(ctx context.Context, taskID string) (store.EventPageRevision, error) {
	return c.Store.(store.EventPageReviser).EventPageRevision(ctx, taskID)
}

type loadCountingMemberships struct {
	membershipFixture
	loads atomic.Int32
}

func (m *loadCountingMemberships) load(userID, workspaceID string) (core.WorkspaceRole, bool, error) {
	m.loads.Add(1)
	role := m.roles[userID][workspaceID]
	return role, role != "", nil
}

func (m *loadCountingMemberships) AuthorizeWorkspace(ctx context.Context, userID, workspaceID string, capability core.Capability) (bool, error) {
	role, bound, err := store.MemoizeWorkspaceRole(ctx, userID, workspaceID, func() (core.WorkspaceRole, bool, error) {
		return m.load(userID, workspaceID)
	})
	if err != nil {
		return false, err
	}
	return bound && core.RoleAllows(role, capability), nil
}

func (m *loadCountingMemberships) AuthorizeWorkspaceCapabilities(ctx context.Context, userID, workspaceID string, capabilities []core.Capability) (map[core.Capability]bool, error) {
	out := make(map[core.Capability]bool, len(capabilities))
	if len(capabilities) == 0 {
		return out, nil
	}
	role, bound, err := store.MemoizeWorkspaceRole(ctx, userID, workspaceID, func() (core.WorkspaceRole, bool, error) {
		return m.load(userID, workspaceID)
	})
	if err != nil {
		return nil, err
	}
	for _, capability := range capabilities {
		out[capability] = bound && core.RoleAllows(role, capability)
	}
	return out, nil
}

type failingSecrets struct {
	err error
}

func (s *failingSecrets) ListGitHubAppKeysForRedaction(context.Context) ([]string, error) {
	return nil, s.err
}
func seedSnapshotTask(t *testing.T, st store.Store, taskID string) core.Event {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), historyWorkspace)
	if err := st.CreateTask(ctx, core.Task{ID: taskID, Workspace: historyWorkspace, State: core.TaskRunning, Title: taskID}); err != nil {
		t.Fatal(err)
	}
	event := core.Event{
		TaskID:    taskID,
		Kind:      "work_order.claimed",
		ActorID:   "system:dispatcher",
		ActorRole: core.ActorSystem,
		At:        historyEpoch,
		Payload:   json.RawMessage(`{"id":"wo-1","governance_snapshot":{"notes":["secret"]},"served_requirement_snapshot":[{"id":"req-1"}]}`),
	}
	if err := st.AppendEvent(ctx, event); err != nil {
		t.Fatal(err)
	}
	events, err := st.ListEvents(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	for _, stored := range events {
		if stored.Kind == "work_order.claimed" {
			return stored
		}
	}
	t.Fatal("work_order.claimed was not stored")
	return core.Event{}
}

func TestEventsPageETag304SkipsEventScan(t *testing.T) {
	// case: EVT-004
	base := store.NewMemory()
	seedSnapshotTask(t, base, "etag-task")
	counted := &countingEventPages{Store: base}
	h := newHistoryHarness(t, counted)
	first := h.get(historyTokenA, "/v1/tasks/etag-task/events")
	tag := first.Header().Get("ETag")
	if first.Code != http.StatusOK || tag == "" || counted.listEventPage.Load() != 1 {
		t.Fatalf("first GET status=%d tag=%q scans=%d body=%s", first.Code, tag, counted.listEventPage.Load(), first.Body.String())
	}
	request := httptest.NewRequest(http.MethodGet, "/v1/tasks/etag-task/events?workspace_id="+historyWorkspace, nil)
	request.Header.Set("Authorization", "Bearer "+historyTokenA)
	request.Header.Set("If-None-Match", tag)
	second := httptest.NewRecorder()
	h.handler.ServeHTTP(second, request)
	if second.Code != http.StatusNotModified || counted.listEventPage.Load() != 1 {
		t.Fatalf("matching If-None-Match status=%d scans=%d", second.Code, counted.listEventPage.Load())
	}
}

func TestEventsPageETagMovesOnEventKeyAndRegistry(t *testing.T) {
	// case: EVT-005
	base := store.NewMemory()
	seedSnapshotTask(t, base, "etag-move-task")
	h := newHistoryHarness(t, base)
	first := h.get(historyTokenA, "/v1/tasks/etag-move-task/events")
	tag := first.Header().Get("ETag")
	if first.Code != http.StatusOK || tag == "" {
		t.Fatalf("first GET status=%d tag=%q", first.Code, tag)
	}
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), historyWorkspace)
	if err := base.AppendEvent(ctx, core.Event{TaskID: "etag-move-task", Kind: "work_order.updated", ActorID: "system:dispatcher", ActorRole: core.ActorSystem, At: historyEpoch.Add(time.Second), Payload: json.RawMessage(`{"id":"wo-1"}`)}); err != nil {
		t.Fatal(err)
	}
	afterEvent := h.get(historyTokenA, "/v1/tasks/etag-move-task/events")
	if afterEvent.Code != http.StatusOK || afterEvent.Header().Get("ETag") == tag {
		t.Fatalf("new event tag=%q want changed from %q", afterEvent.Header().Get("ETag"), tag)
	}
	tag = afterEvent.Header().Get("ETag")
	redact.BumpGitHubAppKeyGeneration()
	afterKey := h.get(historyTokenA, "/v1/tasks/etag-move-task/events")
	if afterKey.Header().Get("ETag") == tag {
		t.Fatal("key-cache generation did not change the tag")
	}
	tag = afterKey.Header().Get("ETag")
	redact.RegisterSecret(fmt.Sprintf("webhook-secret-for-etag-%d", time.Now().UnixNano()), time.Time{})
	afterRegistry := h.get(historyTokenA, "/v1/tasks/etag-move-task/events")
	if afterRegistry.Header().Get("ETag") == tag {
		t.Fatal("registry revision did not change the tag")
	}
	tag = afterRegistry.Header().Get("ETag")
	h.srv.WorkOrders = &workorder.Service{Store: base, RedactionSecrets: &failingSecrets{err: errors.New("refresh failed")}}
	request := httptest.NewRequest(http.MethodGet, "/v1/tasks/etag-move-task/events?workspace_id="+historyWorkspace, nil)
	request.Header.Set("Authorization", "Bearer "+historyTokenA)
	request.Header.Set("If-None-Match", tag)
	failed := httptest.NewRecorder()
	h.handler.ServeHTTP(failed, request)
	if failed.Code != http.StatusInternalServerError {
		t.Fatalf("redactor refresh status=%d, want 500 not 304", failed.Code)
	}
}

type staticKeySource struct {
	keys []string
}

func (s *staticKeySource) ListGitHubAppKeysForRedaction(context.Context) ([]string, error) {
	return s.keys, nil
}

type storeWithoutRevision struct{ store.Store }

// EventPageRevision shadows the embedded method so this store does not
// implement EventPageReviser.
func (storeWithoutRevision) EventPageRevision() {}

func TestEventsPageETagFollowsReloadedKeys(t *testing.T) {
	redact.BumpGitHubAppKeyGeneration()
	t.Cleanup(redact.BumpGitHubAppKeyGeneration)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	redact.SetClockForTest(t, func() time.Time { return now })
	source := &staticKeySource{keys: []string{"ttl-key-a"}}
	base := store.NewMemory()
	seedSnapshotTask(t, base, "etag-ttl-task")
	h := newHistoryHarness(t, base)
	h.srv.WorkOrders = &workorder.Service{Store: base, RedactionSecrets: source}
	h.handler = h.srv.Handler()
	first := h.get(historyTokenA, "/v1/tasks/etag-ttl-task/events")
	tag := first.Header().Get("ETag")
	if first.Code != http.StatusOK || tag == "" {
		t.Fatalf("first GET status=%d tag=%q", first.Code, tag)
	}
	now = now.Add(61 * time.Second)
	source.keys = []string{"ttl-key-b"}
	request := httptest.NewRequest(http.MethodGet, "/v1/tasks/etag-ttl-task/events?workspace_id="+historyWorkspace, nil)
	request.Header.Set("Authorization", "Bearer "+historyTokenA)
	request.Header.Set("If-None-Match", tag)
	second := httptest.NewRecorder()
	h.handler.ServeHTTP(second, request)
	if second.Code != http.StatusOK || second.Header().Get("ETag") == tag {
		t.Fatalf("reloaded keys status=%d tag=%q old=%q", second.Code, second.Header().Get("ETag"), tag)
	}
}

func TestEventsPageETagKeepsCapturedSnapshot(t *testing.T) {
	redact.BumpGitHubAppKeyGeneration()
	t.Cleanup(func() {
		eventsETagProbe = nil
		redact.BumpGitHubAppKeyGeneration()
	})
	base := store.NewMemory()
	seedSnapshotTask(t, base, "etag-race-task")
	h := newHistoryHarness(t, base)
	first := h.get(historyTokenA, "/v1/tasks/etag-race-task/events")
	tag := first.Header().Get("ETag")
	eventsETagProbe = func() { redact.BumpGitHubAppKeyGeneration() }
	request := httptest.NewRequest(http.MethodGet, "/v1/tasks/etag-race-task/events?workspace_id="+historyWorkspace, nil)
	request.Header.Set("Authorization", "Bearer "+historyTokenA)
	request.Header.Set("If-None-Match", tag)
	raced := httptest.NewRecorder()
	h.handler.ServeHTTP(raced, request)
	if raced.Code != http.StatusOK || raced.Header().Get("ETag") != "" {
		t.Fatalf("raced status=%d tag=%q captured=%q", raced.Code, raced.Header().Get("ETag"), tag)
	}
	eventsETagProbe = nil
	after := h.get(historyTokenA, "/v1/tasks/etag-race-task/events")
	if after.Header().Get("ETag") == tag {
		t.Fatal("post-bump tag matched the captured snapshot")
	}
}

func TestEventsPageSkipsConditionalWithoutRevision(t *testing.T) {
	base := store.NewMemory()
	seedSnapshotTask(t, base, "etag-norev-task")
	h := newHistoryHarness(t, &storeWithoutRevision{Store: base})
	first := h.get(historyTokenA, "/v1/tasks/etag-norev-task/events")
	if first.Code != http.StatusOK || first.Header().Get("ETag") != "" || first.Body.Len() == 0 {
		t.Fatalf("first GET status=%d tag=%q body=%d", first.Code, first.Header().Get("ETag"), first.Body.Len())
	}
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), historyWorkspace)
	if err := base.AppendEvent(ctx, core.Event{TaskID: "etag-norev-task", Kind: "work_order.updated", ActorID: "system:dispatcher", ActorRole: core.ActorSystem, At: historyEpoch.Add(time.Second), Payload: json.RawMessage(`{"id":"wo-appended"}`)}); err != nil {
		t.Fatal(err)
	}
	second := h.get(historyTokenA, "/v1/tasks/etag-norev-task/events")
	if second.Code != http.StatusOK || second.Header().Get("ETag") != "" || second.Body.String() == first.Body.String() || !strings.Contains(second.Body.String(), "wo-appended") {
		t.Fatalf("appended status=%d tag=%q same=%t body=%s", second.Code, second.Header().Get("ETag"), second.Body.String() == first.Body.String(), second.Body.String())
	}
}

func TestEventsPageETagFollowsRegistryMoveDuringRead(t *testing.T) {
	redact.BumpGitHubAppKeyGeneration()
	t.Cleanup(func() {
		eventsETagProbe = nil
		redact.BumpGitHubAppKeyGeneration()
	})
	base := store.NewMemory()
	seedSnapshotTask(t, base, "etag-live-registry")
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), historyWorkspace)
	marker := fmt.Sprintf("events-etag-live-marker-%d", time.Now().UnixNano())
	if err := base.AppendEvent(ctx, core.Event{TaskID: "etag-live-registry", Kind: "work_order.updated", ActorID: "system:dispatcher", ActorRole: core.ActorSystem, At: historyEpoch.Add(time.Second), Payload: json.RawMessage(`{"note":"` + marker + `"}`)}); err != nil {
		t.Fatal(err)
	}
	h := newHistoryHarness(t, base)
	first := h.get(historyTokenA, "/v1/tasks/etag-live-registry/events")
	tag := first.Header().Get("ETag")
	if first.Code != http.StatusOK || tag == "" || !strings.Contains(first.Body.String(), marker) {
		t.Fatalf("first GET status=%d tag=%q body=%s", first.Code, tag, first.Body.String())
	}
	eventsETagProbe = func() { redact.RegisterSecret(marker, time.Time{}) }
	request := httptest.NewRequest(http.MethodGet, "/v1/tasks/etag-live-registry/events?workspace_id="+historyWorkspace, nil)
	request.Header.Set("Authorization", "Bearer "+historyTokenA)
	request.Header.Set("If-None-Match", tag)
	raced := httptest.NewRecorder()
	h.handler.ServeHTTP(raced, request)
	if raced.Code != http.StatusOK || raced.Header().Get("ETag") != "" || strings.Contains(raced.Body.String(), marker) || !strings.Contains(raced.Body.String(), "[REDACTED:exact]") {
		t.Fatalf("raced status=%d tag=%q body=%s", raced.Code, raced.Header().Get("ETag"), raced.Body.String())
	}
}

func TestEventsPageOmitsETagWhenSecretRegistersAfterRender(t *testing.T) {
	// case: EVT-005
	redact.BumpGitHubAppKeyGeneration()
	t.Cleanup(func() {
		eventsPageRenderedProbe = nil
		redact.BumpGitHubAppKeyGeneration()
	})
	base := store.NewMemory()
	seedSnapshotTask(t, base, "etag-after-render")
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), historyWorkspace)
	marker := fmt.Sprintf("events-etag-after-render-%d", time.Now().UnixNano())
	if err := base.AppendEvent(ctx, core.Event{TaskID: "etag-after-render", Kind: "work_order.updated", ActorID: "system:dispatcher", ActorRole: core.ActorSystem, At: historyEpoch.Add(time.Second), Payload: json.RawMessage(`{"note":"` + marker + `"}`)}); err != nil {
		t.Fatal(err)
	}
	h := newHistoryHarness(t, base)
	eventsPageRenderedProbe = func() { redact.RegisterSecret(marker, time.Time{}) }
	raced := h.get(historyTokenA, "/v1/tasks/etag-after-render/events")
	if raced.Code != http.StatusOK || raced.Header().Get("ETag") != "" || !strings.Contains(raced.Body.String(), marker) {
		t.Fatalf("after render status=%d tag=%q body=%s", raced.Code, raced.Header().Get("ETag"), raced.Body.String())
	}
	eventsPageRenderedProbe = nil
	fresh := h.get(historyTokenA, "/v1/tasks/etag-after-render/events")
	freshTag := fresh.Header().Get("ETag")
	if fresh.Code != http.StatusOK || freshTag == "" || strings.Contains(fresh.Body.String(), marker) || !strings.Contains(fresh.Body.String(), "[REDACTED:exact]") {
		t.Fatalf("fresh status=%d tag=%q body=%s", fresh.Code, freshTag, fresh.Body.String())
	}
	request := httptest.NewRequest(http.MethodGet, "/v1/tasks/etag-after-render/events?workspace_id="+historyWorkspace, nil)
	request.Header.Set("Authorization", "Bearer "+historyTokenA)
	request.Header.Set("If-None-Match", freshTag)
	cached := httptest.NewRecorder()
	h.handler.ServeHTTP(cached, request)
	if cached.Code != http.StatusNotModified || strings.Contains(cached.Body.String(), marker) {
		t.Fatalf("conditional status=%d body=%s", cached.Code, cached.Body.String())
	}
}

func TestEventsRouteStaysFullWithoutCompactFlag(t *testing.T) {
	// case: EVT-006
	st := store.NewMemory()
	seedSnapshotTask(t, st, "full-events-task")
	h := newHistoryHarness(t, st)
	response := h.get(historyTokenA, "/v1/tasks/full-events-task/events?compact=true")
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	body := response.Body.String()
	if !strings.Contains(body, "governance_snapshot") || !strings.Contains(body, "served_requirement_snapshot") {
		t.Fatalf("events route compacted: %s", body)
	}
}

func TestCompactHistoryOmitsSnapshotsAndAuditReturnsThem(t *testing.T) {
	// case: EVT-007
	// case: EVT-008
	st := store.NewMemory()
	stored := seedSnapshotTask(t, st, "compact-history-task")
	h := newHistoryHarness(t, st)
	if err := st.AppendEvent(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), historyWorkspace), core.Event{
		TaskID: "compact-history-task", Kind: "work_order.updated", ActorID: "system:dispatcher", ActorRole: core.ActorSystem,
		At: historyEpoch.Add(time.Second), Payload: json.RawMessage(`{"governance_snapshot":{"only":true},"served_requirement_snapshot":{"only":true}}`),
	}); err != nil {
		t.Fatal(err)
	}
	full, response := h.history(historyTokenA, "compact-history-task", "")
	if response.Code != http.StatusOK {
		t.Fatalf("full history: %d %s", response.Code, response.Body.String())
	}
	_ = full
	compact, response := h.history(historyTokenA, "compact-history-task", "?compact=true")
	if response.Code != http.StatusOK {
		t.Fatalf("compact history: %d %s", response.Code, response.Body.String())
	}
	foundClaimed, foundEmpty := false, false
	for _, event := range compact.Events {
		if !strings.HasPrefix(event.Kind, "work_order.") {
			continue
		}
		if strings.Contains(string(event.Payload), "governance_snapshot") || strings.Contains(string(event.Payload), "served_requirement_snapshot") {
			t.Fatalf("compact payload=%s", event.Payload)
		}
		if !event.AuditAvailable {
			t.Fatalf("audit_available missing on %s", event.ID)
		}
		if event.Kind == "work_order.claimed" {
			foundClaimed = true
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(event.Payload, &fields) == nil && len(fields) == 0 {
			foundEmpty = true
		}
	}
	if !foundClaimed || !foundEmpty {
		t.Fatalf("compact work_order views claimed=%t empty=%t body=%s", foundClaimed, foundEmpty, response.Body.String())
	}
	audit := h.get(historyTokenA, "/v1/tasks/compact-history-task/audit/event/"+formatTaskEventID(stored.ID))
	if audit.Code != http.StatusOK || !strings.Contains(audit.Body.String(), "governance_snapshot") || !strings.Contains(audit.Body.String(), "served_requirement_snapshot") {
		t.Fatalf("audit route: %d %s", audit.Code, audit.Body.String())
	}
}

func TestWorkspaceRoleMemoOneBindingReadPerRequest(t *testing.T) {
	// case: EVT-009
	// case: EVT-010
	st := store.NewMemory()
	seedSnapshotTask(t, st, "role-memo-task")
	h := newHistoryHarness(t, st)
	counter := &loadCountingMemberships{membershipFixture: *h.members}
	h.srv.Memberships = counter
	first := h.get(historyTokenA, "/v1/tasks/role-memo-task")
	if first.Code != http.StatusOK {
		t.Fatalf("first detail status=%d body=%s", first.Code, first.Body.String())
	}
	if got := counter.loads.Load(); got != 1 {
		t.Fatalf("binding loads=%d, want 1", got)
	}
	second := h.get(historyTokenA, "/v1/tasks/role-memo-task")
	if second.Code != http.StatusOK {
		t.Fatalf("second detail status=%d", second.Code)
	}
	if got := counter.loads.Load(); got != 2 {
		t.Fatalf("next request loads=%d, want 2", got)
	}
}

func TestEventsPageETagRejectsAnotherProcessRegistry(t *testing.T) {
	base := store.NewMemory()
	seedSnapshotTask(t, base, "etag-process-task")
	h := newHistoryHarness(t, base)
	first := h.get(historyTokenA, "/v1/tasks/etag-process-task/events")
	tag := first.Header().Get("ETag")
	if first.Code != http.StatusOK || tag == "" {
		t.Fatalf("first GET status=%d tag=%q", first.Code, tag)
	}
	redact.SetProcessIdentityForTest(t, "other-daemon-registry")
	request := httptest.NewRequest(http.MethodGet, "/v1/tasks/etag-process-task/events?workspace_id="+historyWorkspace, nil)
	request.Header.Set("Authorization", "Bearer "+historyTokenA)
	request.Header.Set("If-None-Match", tag)
	second := httptest.NewRecorder()
	h.handler.ServeHTTP(second, request)
	if second.Code != http.StatusOK || second.Header().Get("ETag") == tag || second.Body.Len() == 0 {
		t.Fatalf("other process status=%d tag=%q body=%d", second.Code, second.Header().Get("ETag"), second.Body.Len())
	}
}

type compactWindowProbe struct {
	store.Store
	queries []store.TaskEventWindowQuery
}

func (p *compactWindowProbe) ReadTaskEventWindow(ctx context.Context, q store.TaskEventWindowQuery) (store.TaskEventWindow, error) {
	p.queries = append(p.queries, q)
	return p.Store.ReadTaskEventWindow(ctx, q)
}

func TestHistoryIndexRereadKeepsCompactProjection(t *testing.T) {
	base := store.NewMemory()
	seedSnapshotTask(t, base, "compact-reread-task")
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), historyWorkspace)
	marker := strings.Repeat("S", 20000)
	if err := base.AppendEvent(ctx, core.Event{
		TaskID: "compact-reread-task", Kind: "work_order.claimed", ActorRole: core.ActorSystem,
		At: time.Now().UTC(), Payload: json.RawMessage(`{"kept":true,"governance_snapshot":"` + marker + `"}`),
	}); err != nil {
		t.Fatal(err)
	}
	probe := &compactWindowProbe{Store: base}
	h := newHistoryHarness(t, probe)
	page, response := h.history(historyTokenA, "compact-reread-task", "")
	if response.Code != http.StatusOK {
		t.Fatalf("history status=%d body=%s", response.Code, response.Body.String())
	}
	if len(probe.queries) < 2 {
		t.Fatalf("history queries=%d, want a page read and an index reread", len(probe.queries))
	}
	for i, query := range probe.queries {
		if !query.Compact {
			t.Fatalf("query %d Compact=false", i)
		}
	}
	var found bool
	for _, event := range page.Events {
		if event.Kind != "work_order.claimed" || !event.PayloadOmitted {
			continue
		}
		found = true
		if event.PayloadIndex["kept"] == nil || event.PayloadIndex["governance_snapshot"] != nil || !event.AuditAvailable {
			t.Fatalf("index=%v audit=%t", event.PayloadIndex, event.AuditAvailable)
		}
	}
	if !found {
		t.Fatalf("large snapshot was not omitted: %s", response.Body.String())
	}
}

func TestHistoryCompactFalseStillProjects(t *testing.T) {
	base := store.NewMemory()
	seedSnapshotTask(t, base, "compact-false-task")
	probe := &compactWindowProbe{Store: base}
	h := newHistoryHarness(t, probe)
	_, response := h.history(historyTokenA, "compact-false-task", "?compact=false")
	if response.Code != http.StatusOK {
		t.Fatalf("history status=%d body=%s", response.Code, response.Body.String())
	}
	if len(probe.queries) == 0 || !probe.queries[0].Compact {
		t.Fatalf("compact=false query=%+v", probe.queries)
	}
}

func TestEventsPageETagBindsAppendBetweenRevisionAndPage(t *testing.T) {
	base := store.NewMemory()
	seedSnapshotTask(t, base, "etag-bind-task")
	h := newHistoryHarness(t, base)
	first := h.get(historyTokenA, "/v1/tasks/etag-bind-task/events")
	before := first.Header().Get("ETag")
	if first.Code != http.StatusOK || before == "" {
		t.Fatalf("first GET status=%d tag=%q", first.Code, before)
	}
	t.Cleanup(func() { eventsPageBoundProbe = nil })
	var appended atomic.Bool
	eventsPageBoundProbe = func() {
		if !appended.CompareAndSwap(false, true) {
			return
		}
		ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), historyWorkspace)
		if err := base.AppendEvent(ctx, core.Event{TaskID: "etag-bind-task", Kind: "work_order.updated", ActorID: "system:dispatcher", ActorRole: core.ActorSystem, At: historyEpoch.Add(time.Second), Payload: json.RawMessage(`{"id":"wo-bind"}`)}); err != nil {
			t.Errorf("append between revision and page: %v", err)
		}
	}
	raced := h.get(historyTokenA, "/v1/tasks/etag-bind-task/events")
	tag := raced.Header().Get("ETag")
	if raced.Code != http.StatusOK || tag == "" || tag == before || !strings.Contains(raced.Body.String(), "work_order.updated") {
		t.Fatalf("bound GET status=%d tag=%q before=%q body=%s", raced.Code, tag, before, raced.Body.String())
	}
	eventsPageBoundProbe = nil
	settled := h.get(historyTokenA, "/v1/tasks/etag-bind-task/events")
	if settled.Header().Get("ETag") != tag {
		t.Fatalf("served tag %q, settled tag %q", tag, settled.Header().Get("ETag"))
	}
	request := httptest.NewRequest(http.MethodGet, "/v1/tasks/etag-bind-task/events?workspace_id="+historyWorkspace, nil)
	request.Header.Set("Authorization", "Bearer "+historyTokenA)
	request.Header.Set("If-None-Match", tag)
	cached := httptest.NewRecorder()
	h.handler.ServeHTTP(cached, request)
	if cached.Code != http.StatusNotModified {
		t.Fatalf("matching tag status=%d, want 304", cached.Code)
	}
	request.Header.Set("If-None-Match", before)
	stale := httptest.NewRecorder()
	h.handler.ServeHTTP(stale, request)
	if stale.Code != http.StatusOK || stale.Header().Get("ETag") == before {
		t.Fatalf("old tag status=%d tag=%q", stale.Code, stale.Header().Get("ETag"))
	}
}

type failOnceEventPage struct {
	store.Store
	failed atomic.Bool
}

func (f *failOnceEventPage) ListEventPage(ctx context.Context, taskID string, page store.PageQuery) (store.EventPage, error) {
	if f.failed.CompareAndSwap(false, true) {
		return store.EventPage{}, errors.New("page read failed")
	}
	return f.Store.ListEventPage(ctx, taskID, page)
}

func (f *failOnceEventPage) EventPageRevision(ctx context.Context, taskID string) (store.EventPageRevision, error) {
	return f.Store.(store.EventPageReviser).EventPageRevision(ctx, taskID)
}

func TestEventsPageReadFailureSendsNoETag(t *testing.T) {
	base := store.NewMemory()
	seedSnapshotTask(t, base, "etag-fail-task")
	failing := &failOnceEventPage{Store: base}
	h := newHistoryHarness(t, failing)
	failed := h.get(historyTokenA, "/v1/tasks/etag-fail-task/events")
	if failed.Code != http.StatusInternalServerError || failed.Header().Get("ETag") != "" {
		t.Fatalf("failed page read status=%d tag=%q", failed.Code, failed.Header().Get("ETag"))
	}
	retried := h.get(historyTokenA, "/v1/tasks/etag-fail-task/events")
	if retried.Code != http.StatusOK || retried.Header().Get("ETag") == "" || !strings.Contains(retried.Body.String(), "work_order.claimed") {
		t.Fatalf("retry status=%d tag=%q body=%s", retried.Code, retried.Header().Get("ETag"), retried.Body.String())
	}
}
