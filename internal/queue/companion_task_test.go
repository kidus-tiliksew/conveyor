package queue

import (
	"encoding/json"
	"testing"
)

// TestCompanionWebhookDeliveryArgsContract pins the job kind, its key, its
// five-attempt bound, and the round trip of its saved body, timestamp, and
// signature (req-companion-connections AC-4.2; component-companions, State
// and failure).
func TestCompanionWebhookDeliveryArgsContract(t *testing.T) {
	args := CompanionWebhookDeliveryArgs{
		WorkspaceID: "ws", CompanionID: "cmp_0123456789abcdef01234567", DeliveryID: "dlv_1", EventID: "evt_1",
		EventType: "gate.resolved", Timestamp: "2026-12-12T10:00:00Z", Signature: "sha256=00ff", Body: json.RawMessage(`{"event_id":"evt_1"}`),
	}
	if args.Kind() != "companion_webhook_delivery" || args.UniqueKey() != "dlv_1" || CompanionWebhookMaxAttempts != 5 {
		t.Fatalf("contract = %s %s %d", args.Kind(), args.UniqueKey(), CompanionWebhookMaxAttempts)
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeArgs[CompanionWebhookDeliveryArgs](Job{Kind: args.Kind(), Args: encoded})
	if err != nil {
		t.Fatal(err)
	}
	if string(decoded.Body) != string(args.Body) || decoded.Signature != args.Signature || decoded.Timestamp != args.Timestamp {
		t.Fatalf("decoded = %+v", decoded)
	}
	workspace, key, ok := Identity(args.Kind(), encoded)
	if !ok || workspace != "ws" || key != "dlv_1" {
		t.Fatalf("identity = %q %q %v", workspace, key, ok)
	}
	if _, _, ok := Identity(args.Kind(), []byte(`{"workspace_id":"ws"}`)); ok {
		t.Fatal("a delivery without a key has an identity")
	}
}
