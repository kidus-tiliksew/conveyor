package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// TestCompanionInputBounds holds the shared validation to component-companions
// v2 invariant 9 at the lower and upper bound of every user value, counting
// Unicode code points with multibyte and supplementary-plane characters, and
// refusing invalid UTF-8 rather than counting replacement characters.
func TestCompanionInputBounds(t *testing.T) {
	const supplementary = "\U0001F600" // 4 UTF-8 bytes, one code point
	const multibyte = "é"              // 2 UTF-8 bytes, one code point
	for _, c := range []struct {
		name  string
		input string
		want  string
		ok    bool
	}{
		{"one character", "a", "a", true},
		{"trimmed", "  name  ", "name", true},
		{"120 supplementary characters", strings.Repeat(supplementary, 120), strings.Repeat(supplementary, 120), true},
		{"120 multibyte characters", strings.Repeat(multibyte, 120), strings.Repeat(multibyte, 120), true},
		{"121 characters", strings.Repeat("a", 121), "", false},
		{"121 supplementary characters", strings.Repeat(supplementary, 121), "", false},
		{"blank", "   ", "", false},
		{"empty", "", "", false},
		{"invalid UTF-8", "a\xffb", "", false},
		{"NUL", "Review\x00bot", "", false},
		{"case kept", "Name", "Name", true},
	} {
		got, err := NormalizeCompanionName(c.input)
		if c.ok != (err == nil) || got != c.want {
			t.Fatalf("%s: name = %q err=%v, want %q ok=%v", c.name, got, err, c.want, c.ok)
		}
		if err != nil && !errors.Is(err, ErrCompanionValidation) {
			t.Fatalf("%s: name error %v is not ErrCompanionValidation", c.name, err)
		}
	}

	base := "https://hooks.example.test/"
	for _, c := range []struct {
		name string
		url  string
		ok   bool
	}{
		{"absent", "", true},
		{"https", base + "a", true},
		{"2048 characters", base + strings.Repeat(multibyte, 2048-len(base)), true},
		{"2049 characters", base + strings.Repeat("a", 2049-len(base)), false},
		{"http", "http://hooks.example.test/a", false},
		{"no host", "https:///a", false},
		{"user information", "https://user:pass@hooks.example.test/a", false},
		{"relative", "/hooks", false},
		{"surrounding space", " " + base, false},
		{"invalid UTF-8", base + "\xff", false},
	} {
		if _, err := NormalizeCompanionWebhookURL(c.url); c.ok != (err == nil) {
			t.Fatalf("%s: webhook_url err=%v, want ok=%v", c.name, err, c.ok)
		}
	}

	agent := func(handle, display, summary string) CompanionAgentInput {
		return CompanionAgentInput{Handle: handle, DisplayName: display, RoleSummary: summary}
	}
	full := make([]CompanionAgentInput, CompanionRosterMaxAgents)
	for i := range full {
		full[i] = agent(fmt.Sprintf("agent-%03d", i), "Agent", "")
	}
	if _, err := NormalizeCompanionRoster(full); err != nil {
		t.Fatalf("a 200-agent roster is refused: %v", err)
	}
	over := append(slices.Clone(full), agent("one-more", "Agent", ""))
	if _, err := NormalizeCompanionRoster(over); !errors.Is(err, ErrCompanionValidation) {
		t.Fatalf("a 201-agent roster err=%v, want ErrCompanionValidation", err)
	}
	for _, c := range []struct {
		name  string
		agent CompanionAgentInput
		ok    bool
	}{
		{"shortest", agent("a", "A", ""), true},
		{"40-byte handle", agent("a"+strings.Repeat("b", 39), "A", ""), true},
		{"41-byte handle", agent("a"+strings.Repeat("b", 40), "A", ""), false},
		{"upper case", agent("Agent", "A", ""), false},
		{"leading hyphen", agent("-agent", "A", ""), false},
		{"underscore", agent("an_agent", "A", ""), false},
		{"display 120 supplementary", agent("a", strings.Repeat(supplementary, 120), ""), true},
		{"display 121", agent("a", strings.Repeat("d", 121), ""), false},
		{"display blank", agent("a", " ", ""), false},
		{"summary 1000 multibyte", agent("a", "A", strings.Repeat(multibyte, 1000)), true},
		{"summary 1001", agent("a", "A", strings.Repeat("s", 1001)), false},
		{"summary invalid UTF-8", agent("a", "A", "\xff"), false},
		{"display NUL", agent("a", "A\x00B", ""), false},
		{"summary NUL", agent("a", "A", "A\x00B"), false},
	} {
		if _, err := NormalizeCompanionRoster([]CompanionAgentInput{c.agent}); c.ok != (err == nil) {
			t.Fatalf("%s: roster err=%v, want ok=%v", c.name, err, c.ok)
		}
	}
	if _, err := NormalizeCompanionRoster([]CompanionAgentInput{agent("same", "A", ""), agent("same", "B", "")}); !errors.Is(err, ErrCompanionHandleConflict) {
		t.Fatalf("a repeated handle err=%v, want ErrCompanionHandleConflict", err)
	}
	sorted, err := NormalizeCompanionRoster([]CompanionAgentInput{agent("zeta", "Z", ""), agent("alpha", "A", "")})
	if err != nil || sorted[0].Handle != "alpha" {
		t.Fatalf("roster order = %+v err=%v", sorted, err)
	}
}

// TestCompanionVocabularies proves the canonical subsets of capabilities,
// stages, and event types, and that any value outside them is refused
// (req-companion-connections AC-2.1, AC-2.3; component-companions invariants 1,
// 2, and 7).
func TestCompanionVocabularies(t *testing.T) {
	capabilities, err := NormalizeCompanionCapabilities([]core.Capability{core.CapabilityRequestChanges, core.CapabilityForumParticipate, core.CapabilityRequestChanges})
	if err != nil || !slices.Equal(capabilities, []core.Capability{core.CapabilityForumParticipate, core.CapabilityRequestChanges}) {
		t.Fatalf("capabilities = %v err=%v", capabilities, err)
	}
	for _, refused := range []core.Capability{core.CapabilityManageWorkspace, core.CapabilityOperateGates, core.CapabilityCreateTasks, core.CapabilityProposeDocuments, core.CapabilityConfirmDocuments, core.CapabilityManageMembership, core.CapabilityForumModerate, "unknown"} {
		if _, err := NormalizeCompanionCapabilities([]core.Capability{core.CapabilityClaimWork, refused}); !errors.Is(err, ErrCompanionValidation) {
			t.Fatalf("capability %q err=%v, want ErrCompanionValidation", refused, err)
		}
	}
	for _, empty := range [][]string{nil, {}} {
		stages, err := NormalizeCompanionStages(empty)
		if err != nil || stages == nil || len(stages) != 0 {
			t.Fatalf("absent stages = %#v err=%v, want an empty list", stages, err)
		}
	}
	stages, err := NormalizeCompanionStages([]string{"risk", "plan", "plan"})
	if err != nil || !slices.Equal(stages, []string{"plan", "risk"}) {
		t.Fatalf("stages = %v err=%v", stages, err)
	}
	for _, refused := range []string{"spec", "merge", "Plan", ""} {
		if _, err := NormalizeCompanionStages([]string{refused}); !errors.Is(err, ErrCompanionValidation) {
			t.Fatalf("stage %q err=%v", refused, err)
		}
	}
	types, err := NormalizeCompanionEventTypes([]string{CompanionEventGateResolved, CompanionEventForumThreadCreated})
	if err != nil || !slices.Equal(types, []string{CompanionEventForumThreadCreated, CompanionEventGateResolved}) {
		t.Fatalf("event types = %v err=%v", types, err)
	}
	if _, err := NormalizeCompanionEventTypes([]string{"task.created"}); !errors.Is(err, ErrCompanionValidation) {
		t.Fatalf("unknown event type err=%v", err)
	}
	decoded, err := DecodeCompanionList([]byte(`["claim_work","manage_workspace","claim_work"]`), CompanionCapabilityAdmitted)
	if err != nil || !slices.Equal(decoded, []core.Capability{core.CapabilityClaimWork}) {
		t.Fatalf("a stored capability outside the ceiling widened authority: %v err=%v", decoded, err)
	}
}

// TestCompanionCursorAndEventBounds proves the cursor rules (decimal, at most
// the high-water mark, malformed refused), the default and capped page size,
// and that an event payload holds identifiers only and is refused whole when
// it is too large (component-companions invariant 7, State and failure).
func TestCompanionCursorAndEventBounds(t *testing.T) {
	for _, c := range []struct {
		after string
		want  int64
		ok    bool
	}{
		{"", 0, true}, {"0", 0, true}, {"7", 7, true}, {"10", 10, true},
		{"11", 0, false}, {"-1", 0, false}, {"+1", 0, false}, {"01", 0, false}, {"1.0", 0, false}, {"abc", 0, false}, {" 1", 0, false}, {"99999999999999999999", 0, false},
	} {
		got, err := ParseCompanionCursor(c.after, 10)
		if c.ok != (err == nil) || got != c.want || (err != nil && !errors.Is(err, ErrCompanionInvalidCursor)) {
			t.Fatalf("cursor %q = %d err=%v, want %d ok=%v", c.after, got, err, c.want, c.ok)
		}
	}
	for limit, want := range map[int]int{-1: 50, 0: 50, 1: 1, 200: 200, 201: 200} {
		if got := CompanionEventLimit(limit); got != want {
			t.Fatalf("limit %d = %d, want %d", limit, got, want)
		}
	}
	if page := CompanionEventPageOf(nil, 4); page.NextCursor != "4" || page.Events == nil {
		t.Fatalf("empty page = %+v", page)
	}
	now := time.Now()
	event, payload, err := NormalizeCompanionEvent(CompanionEventInput{EventType: CompanionEventWorkOrderClaimable, Payload: CompanionEventPayload{TaskID: "task-1", WorkOrderID: "task-1-implement-1", Stage: "implement", MentionedHandles: []string{"reviewer"}, ActorType: "system"}}, now)
	if err != nil || !strings.HasPrefix(event.EventID, "evt_") || event.OccurredAt.IsZero() {
		t.Fatalf("event = %+v err=%v", event, err)
	}
	var keys map[string]any
	if err := json.Unmarshal(payload, &keys); err != nil {
		t.Fatal(err)
	}
	for key := range keys {
		if !slices.Contains([]string{"subforum_id", "thread_id", "comment_id", "task_id", "work_order_id", "stage", "mentioned_handles", "actor_type"}, key) {
			t.Fatalf("payload key %q is outside the identifier allowlist", key)
		}
	}
	for name, input := range map[string]CompanionEventInput{
		"unknown type":   {EventType: "task.created"},
		"long event ID":  {EventID: strings.Repeat("e", 129), EventType: CompanionEventGateResolved},
		"long ID":        {EventType: CompanionEventGateResolved, Payload: CompanionEventPayload{TaskID: strings.Repeat("t", 129)}},
		"spaced ID":      {EventType: CompanionEventGateResolved, Payload: CompanionEventPayload{TaskID: "a body sentence"}},
		"unknown stage":  {EventType: CompanionEventGateResolved, Payload: CompanionEventPayload{Stage: "merge"}},
		"bad handle":     {EventType: CompanionEventForumCommentCreated, Payload: CompanionEventPayload{MentionedHandles: []string{"Bad Handle"}}},
		"oversized body": {EventType: CompanionEventForumCommentCreated, Payload: CompanionEventPayload{MentionedHandles: slices.Repeat([]string{strings.Repeat("h", 40)}, 400)}},
	} {
		if _, _, err := NormalizeCompanionEvent(input, now); !errors.Is(err, ErrCompanionValidation) {
			t.Fatalf("%s: err=%v, want ErrCompanionValidation", name, err)
		}
	}
	for name, status := range map[string]CompanionDeliveryStatus{
		"status":   {HTTPStatus: 600, DeliveryID: "dlv_1", At: now},
		"class":    {ErrorClass: "dial tcp 10.0.0.1:443: connection refused", DeliveryID: "dlv_1", At: now},
		"long ID":  {DeliveryID: strings.Repeat("d", 129), At: now},
		"no time":  {DeliveryID: "dlv_1"},
		"no ID":    {At: now},
		"class 65": {ErrorClass: strings.Repeat("e", 65), DeliveryID: "dlv_1", At: now},
	} {
		if _, err := NormalizeCompanionDelivery(status); !errors.Is(err, ErrCompanionValidation) {
			t.Fatalf("delivery %s err=%v", name, err)
		}
	}
	if _, err := NormalizeCompanionDelivery(CompanionDeliveryStatus{HTTPStatus: 503, ErrorClass: "http_status", DeliveryID: "dlv_1", At: now}); err != nil {
		t.Fatalf("a valid delivery is refused: %v", err)
	}
}

// TestCompanionRecordSerialization proves no credential field of a stored
// record serializes, and that an issued secret appears only on the issued
// view (req-security-boundaries AC-2.9).
func TestCompanionRecordSerialization(t *testing.T) {
	key := companionTestKey(t)
	record, issued, err := PrepareCompanionConnection("ws", CompanionConnectionInput{Name: "Bot", OwnerUserID: "usr_op", WebhookURL: "https://hooks.example.test/a", Capabilities: []core.Capability{core.CapabilityClaimWork}}, key, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if issued.BearerToken == "" || issued.WebhookSecret == "" || len(record.TokenSalt) != 32 || len(record.WebhookSecretCiphertext) == 0 {
		t.Fatalf("prepare built no credential material: issued=%v", issued.BearerToken != "")
	}
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{issued.BearerToken, issued.WebhookSecret, "token_salt", "token_hash", "webhook_secret", "ciphertext", "bearer_token", "TokenSalt"} {
		if strings.Contains(string(raw), leaked) {
			t.Fatalf("the stored record serializes a credential field (%d bytes)", len(raw))
		}
	}
	if _, _, err := PrepareCompanionConnection("ws", CompanionConnectionInput{Name: "Bot", OwnerUserID: "usr_op", WebhookURL: "https://hooks.example.test/a"}, nil, time.Now()); !errors.Is(err, ErrCompanionSigningKeyUnavailable) {
		t.Fatalf("a webhook URL without the key err=%v", err)
	}
	if _, issued, err := PrepareCompanionConnection("ws", CompanionConnectionInput{Name: "Bot", OwnerUserID: "usr_op"}, nil, time.Now()); err != nil || issued.WebhookSecret != "" {
		t.Fatalf("a connection without a webhook needs no key: err=%v", err)
	}
}

// TestCompanionClaimAttribution proves only a Companion claim sets the three
// work-order values, and that a work order claimed by a person serializes
// without any of the three keys (component-companions).
func TestCompanionClaimAttribution(t *testing.T) {
	order := core.WorkOrder{ID: "o", CompanionID: "stale", OwnerUserID: "stale", AgentHandle: "stale"}
	ApplyCompanionClaimAttribution(&order, core.WorkOrderClaim{OwnerUserID: "usr_person", AgentHandle: "ignored"})
	if order.CompanionID != "" || order.OwnerUserID != "" || order.AgentHandle != "" {
		t.Fatalf("a claim by a person left attribution %+v", order)
	}
	raw, err := json.Marshal(order)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"companion_id"`, `"owner_user_id"`, `"agent_handle"`} {
		if strings.Contains(string(raw), key) {
			t.Fatalf("a person's order serializes %s", key)
		}
	}
	ApplyCompanionClaimAttribution(&order, core.WorkOrderClaim{CompanionID: "cmp_000000000000000000000001", OwnerUserID: "usr_op", AgentHandle: "reviewer"})
	if order.CompanionID != "cmp_000000000000000000000001" || order.OwnerUserID != "usr_op" || order.AgentHandle != "reviewer" {
		t.Fatalf("a Companion claim stored %+v", order)
	}
}
