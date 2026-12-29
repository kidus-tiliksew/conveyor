package planning

// Planning tools notify each new pending proposal after its write returns
// (component-operator-notifications, Category mapping, invariants 8, 13, and
// 14). A tool call that returns an existing version notifies nobody again.

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/notifications"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// proposalRouting serves one person, "reviewer", who holds
// confirm_documents and saved immediate mail for every category.
type proposalRouting struct{}

func (proposalRouting) GetNotificationPreferences(context.Context, string) (store.NotificationPreferences, error) {
	return store.NotificationPreferences{Version: 1, Categories: map[string]string{"approvals": "off", "failures": "off", "proposals": "immediate", "feedback": "off", "completions": "off"}, DefaultTaskScope: "all", DigestCadence: "daily", DigestUTCHour: 9}, nil
}
func (proposalRouting) PutNotificationPreferences(context.Context, string, int64, store.NotificationPreferences) (store.NotificationPreferences, error) {
	return store.NotificationPreferences{}, nil
}
func (proposalRouting) InsertNotificationDigestEntry(context.Context, store.NotificationDigestEntry) (bool, error) {
	return true, nil
}
func (proposalRouting) ListDueNotificationDigestEntries(context.Context, string, time.Time) ([]store.NotificationDigestEntry, error) {
	return nil, nil
}
func (proposalRouting) MarkNotificationDigestEntriesDelivered(context.Context, string, []string, time.Time) ([]string, error) {
	return nil, nil
}
func (proposalRouting) ListNotificationRecipients(context.Context, string) ([]store.NotificationRecipient, error) {
	return []store.NotificationRecipient{{UserID: "reviewer", Email: "reviewer@example.test", Role: core.WorkspaceRoleMaintainer}}, nil
}

// The four task subscription methods complete NotificationStore. Routing
// reads none of them until the routing task 261210-9663d9 lands.
func (proposalRouting) GetTaskSubscription(context.Context, string, string, string) (store.TaskSubscription, bool, error) {
	return store.TaskSubscription{}, false, nil
}
func (proposalRouting) ListTaskSubscriptions(context.Context, string, string) ([]store.TaskSubscription, error) {
	return nil, nil
}
func (proposalRouting) SetTaskSubscription(_ context.Context, workspaceID, taskID, userID, state string, at time.Time) (store.TaskSubscription, error) {
	return store.TaskSubscription{WorkspaceID: workspaceID, TaskID: taskID, UserID: userID, State: state, UpdatedAt: at}, nil
}
func (proposalRouting) EnsureTaskSubscription(context.Context, string, string, string, bool, time.Time) error {
	return nil
}
func (proposalRouting) GetCallerIdentity(context.Context, string, string) (core.CallerIdentity, error) {
	return core.CallerIdentity{ID: "reviewer", Role: core.WorkspaceRoleMaintainer}, nil
}
func (proposalRouting) GetWorkspace(_ context.Context, id string) (core.Workspace, error) {
	return core.Workspace{ID: id, Name: id}, nil
}

type proposalJobs struct {
	mu   sync.Mutex
	keys []string
}

func (p *proposalJobs) enqueue(_ context.Context, _, _, key string, _ any, _ int, _, _ time.Time) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.keys = append(p.keys, key)
	return true, nil
}

func TestNotificationHookPlanningProposals(t *testing.T) {
	ctx, st, session := planningFixture(t, "session-261208-notify")
	jobs := &proposalJobs{}
	service := &Service{Store: st, Notifier: &notifications.Router{
		Store: proposalRouting{}, Identities: proposalRouting{}, MailEnabled: true, Enqueue: jobs.enqueue,
		Logf: func(string, ...any) {},
	}}
	decision, err := service.decisionTool(ctx, session, toolCall{ID: "d1", Name: "propose_decision", ArgumentsJSON: jsonString(t, decisionArgs{
		Statement: "Use one queue.", Context: "Two queues drift.", AlternativesRejected: "Two queues.",
	})})
	if err != nil || decision.Output == nil {
		t.Fatal("decision tool failed")
	}
	requirement := requirementArgs{Title: "Notified planning", Prose: "# Proposals notify.", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "A proposal notifies."}}}
	for range 2 {
		// The second call returns the pending version the first call stored.
		if _, err = service.requirementTool(ctx, session, toolCall{ID: "r1", Name: "finalize_requirement", ArgumentsJSON: jsonString(t, requirement)}); err != nil {
			t.Fatal("requirement tool failed")
		}
	}
	if _, _, err = st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-notified", Title: "Notified design", Category: "Architecture"}, core.SystemDesignVersion{Content: designContentForNotification(), Origin: core.SystemDesignOriginOperator}); err != nil {
		t.Fatal(err)
	}
	if _, err = service.systemDesignTool(ctx, session, toolCall{ID: "s1", Name: "finalize_system_design", ArgumentsJSON: jsonString(t, map[string]any{
		"document_id": "design-notified", "content": designContentForNotification(),
	})}); err != nil {
		t.Fatalf("system design tool failed: %v", err)
	}
	decisions, requirements, designs := 0, 0, 0
	for _, key := range jobs.keys {
		switch {
		case strings.Contains(key, ":decision:DEC-"):
			decisions++
		case strings.Contains(key, ":requirement:") && strings.HasSuffix(key, ":v1:reviewer"):
			requirements++
		case strings.Contains(key, ":system_design:") && strings.HasSuffix(key, ":v2:reviewer"):
			designs++
		}
	}
	// The repeated requirement call returns the version the first call
	// stored, commits no new pending version, and notifies nobody.
	if decisions != 1 || designs != 1 || requirements != 1 || len(jobs.keys) != 3 {
		t.Fatalf("proposal emails: decisions=%d designs=%d requirements=%d total=%d, want 1, 1, 1, and 3", decisions, designs, requirements, len(jobs.keys))
	}
}

func designContentForNotification() string {
	return "# Notified design\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/notifications/**\n```"
}

func TestNotificationHookPlanningWithoutNotifier(t *testing.T) {
	ctx, st, session := planningFixture(t, "session-261208-quiet")
	service := &Service{Store: st}
	if _, err := service.decisionTool(ctx, session, toolCall{ID: "d1", Name: "propose_decision", ArgumentsJSON: jsonString(t, decisionArgs{
		Statement: "Use one queue.", Context: "Two queues drift.", AlternativesRejected: "Two queues.",
	})}); err != nil {
		t.Fatal("a nil notifier changed the tool result")
	}
}
