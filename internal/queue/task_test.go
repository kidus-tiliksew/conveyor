package queue

import (
	"encoding/json"
	"reflect"
	"testing"
)

// TestEmailSendArgsContract: email_send is keyed by its idempotency key,
// its arguments survive the job stream's JSON with and without the optional
// fields, and Identity decodes the workspace and a nonempty key and refuses
// malformed JSON and an empty key (component-email-delivery invariant 8;
// feature-email-and-operator-notifications, Change). Failure messages name
// only case labels and booleans: the arguments hold email content.
func TestEmailSendArgsContract(t *testing.T) {
	full := EmailSendArgs{
		WorkspaceID:           "ws",
		IdempotencyKey:        "notify/ws/event-1",
		To:                    "person@example.test",
		Subject:               "subject",
		Text:                  "text body",
		HTML:                  "<p>html body</p>",
		ReplyTo:               "reply@example.test",
		Headers:               map[string]string{"In-Reply-To": "<a@example.test>"},
		RecipientUserID:       "user-1",
		RecipientWorkspaceIDs: []string{"ws", "ws-2"},
	}
	if full.Kind() != "email_send" {
		t.Fatal("email_send kind changed")
	}
	if full.UniqueKey() != full.IdempotencyKey {
		t.Fatal("the unique key is not the idempotency key")
	}
	if EmailSendMaxAttempts != 6 {
		t.Fatalf("max attempts=%d, want 6", EmailSendMaxAttempts)
	}

	roundTrips := []struct {
		name string
		args EmailSendArgs
		// absent lists JSON fields an omitted optional value leaves out.
		absent []string
	}{
		{name: "every field", args: full},
		{name: "recipient only", args: EmailSendArgs{WorkspaceID: "ws", IdempotencyKey: "k", To: "a@example.test", Subject: "s", Text: "t", RecipientUserID: "user-1"}, absent: []string{"html", "reply_to", "headers", "recipient_workspace_ids"}},
		{name: "workspaces only", args: EmailSendArgs{WorkspaceID: "ws", IdempotencyKey: "k", To: "a@example.test", Subject: "s", Text: "t", RecipientWorkspaceIDs: []string{"ws"}}, absent: []string{"recipient_user_id"}},
		{name: "address only", args: EmailSendArgs{WorkspaceID: "ws", IdempotencyKey: "k", To: "a@example.test", Subject: "s", Text: "t"}, absent: []string{"html", "reply_to", "headers", "recipient_user_id", "recipient_workspace_ids"}},
	}
	for _, tc := range roundTrips {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := json.Marshal(tc.args)
			if err != nil {
				t.Fatal("encode failed")
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(encoded, &fields); err != nil {
				t.Fatal("encoded arguments are not an object")
			}
			for _, name := range []string{"workspace_id", "idempotency_key", "to", "subject", "text"} {
				if _, ok := fields[name]; !ok {
					t.Fatalf("field %s missing", name)
				}
			}
			for _, name := range tc.absent {
				if _, ok := fields[name]; ok {
					t.Fatalf("empty field %s was written", name)
				}
			}
			decoded, err := DecodeArgs[EmailSendArgs](Job{Kind: "email_send", Args: encoded})
			if err != nil {
				t.Fatal("decode failed")
			}
			if !reflect.DeepEqual(decoded, tc.args) {
				t.Fatal("arguments changed across the round trip")
			}
			workspace, key, ok := Identity(tc.args.Kind(), encoded)
			if !ok || workspace != tc.args.WorkspaceID || key != tc.args.IdempotencyKey {
				t.Fatalf("identity ok=%t workspace_match=%t key_match=%t", ok, workspace == tc.args.WorkspaceID, key == tc.args.IdempotencyKey)
			}
		})
	}

	refused := []struct {
		name string
		args string
	}{
		{name: "malformed JSON", args: `{"workspace_id":"ws","idempotency_key":`},
		{name: "not an object", args: `["k"]`},
		{name: "key of the wrong type", args: `{"workspace_id":"ws","idempotency_key":7}`},
		{name: "missing key", args: `{"workspace_id":"ws","to":"a@example.test"}`},
		{name: "empty key", args: `{"workspace_id":"ws","idempotency_key":""}`},
		{name: "empty input", args: ``},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			if _, key, ok := Identity("email_send", []byte(tc.args)); ok || key != "" {
				t.Fatalf("identity ok=%t key_empty=%t, want refused", ok, key == "")
			}
		})
	}

	// The key is the email's own: a task or review field never stands in.
	other, _ := json.Marshal(map[string]string{"workspace_id": "ws", "task_id": "task", "review_work_order_id": "order"})
	if _, _, ok := Identity("email_send", other); ok {
		t.Fatal("identity took a key from another kind's field")
	}
}
