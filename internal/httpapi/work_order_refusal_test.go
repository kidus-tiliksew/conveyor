package httpapi

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// TestWorkOrderRefusalsOverMCP sends claim, renew, and release refusals
// through the real MCP handler. A coded refusal answers isError with one
// text item that holds every part by itself and the same object as
// structured content. A hidden or unknown order, and every other tool, keep
// their earlier answer (req-refusal-next-step AC-1.1 to AC-1.6;
// feature-refusal-next-step change 2).
func TestWorkOrderRefusalsOverMCP(t *testing.T) {
	server, ctx, order := refusalClaimFixture(t)
	st := server.Store
	storeCtx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	expire := func(t *testing.T) {
		t.Helper()
		stored, err := st.GetWorkOrder(storeCtx, order.ID)
		if err != nil {
			t.Fatal(err)
		}
		stored.LeaseExpiresAt = time.Now().Add(-time.Second)
		if err = storetest.For(st).UpdateWorkOrder(storeCtx, stored); err != nil {
			t.Fatal(err)
		}
	}
	args := func(session string, extra map[string]any) map[string]any {
		out := map[string]any{"workspace_id": "demo", "work_order_id": order.ID, "session_id": session}
		for key, value := range extra {
			out[key] = value
		}
		return out
	}
	stop := `This agent must stop. There is no next step for this agent. Read get_task_status({"task_id":"` + order.TaskID + `"}) to see what the task awaits.`
	take := `claim_work_order({"work_order_id":"` + order.ID + `"}) then get_work_order({"work_order_id":"` + order.ID + `"})`
	type call struct {
		name   string
		before func(*testing.T)
		tool   string
		args   map[string]any
		code   string
		text   string
	}
	calls := []call{
		{name: "claim without session", tool: "claim_work_order", args: refusalClaimArgs(order.ID, " ", "token"), code: store.RefusalSessionRequired,
			text: `session_required: The call has no session_id. This call did not grant a claim. Next: You: Send a new non-empty session_id with the claim. (tool claim_work_order({"work_order_id":"` + order.ID + `"}))`},
		{name: "release from a session that never held it", tool: "release_work_order", args: args("stranger", map[string]any{"reason": "done"}), code: store.RefusalClaimReassigned,
			text: "claim_reassigned: Another session now holds the claim on work order " + order.ID + ". This call did not release the order. " + stop},
		{name: "invalid checkpoint", tool: "release_work_order", args: args("holder-session", map[string]any{"reason": "done", "checkpoint": "not an object"}), code: store.RefusalCheckpointInvalid,
			text: `checkpoint_invalid: The checkpoint is not a valid object. This call did not release the order. Next: You: Send checkpoint as an object with decision_request, and with class and citations when they apply. Then release work order ` + order.ID + ` again with the session_id that claimed it. (tool release_work_order({"work_order_id":"` + order.ID + `"}))`},
		{name: "renewal after the lease lapsed", before: expire, tool: "renew_work_order", args: args("holder-session", map[string]any{"lease_seconds": 300}), code: store.RefusalLeaseExpired,
			text: "lease_expired: The lease on work order " + order.ID + " expired, and Conveyor returned the order to the queue. No other session holds it. This call did not extend a lease. Next: You: Claim work order " + order.ID + " again now with a new session. After the claim succeeds, read the order again. (tool " + take + ")"},
		{name: "release after the lease lapsed", tool: "release_work_order", args: args("holder-session", map[string]any{"reason": "done"}), code: store.RefusalLeaseExpired,
			text: "lease_expired: The lease on work order " + order.ID + " expired, and Conveyor returned the order to the queue. No other session holds it. This call did not release the order. Next: You: Claim work order " + order.ID + " again now with a new session. After the claim succeeds, read the order again. (tool " + take + ")"},
	}
	for _, c := range calls {
		if c.before != nil {
			c.before(t)
		}
		result := refusalMCPCall(t, server, ctx, c.tool, c.args)
		if !result.IsError || len(result.Content) != 1 || result.Content[0].Type != "text" || result.Content[0].Text != c.text {
			t.Fatalf("%s: result=%+v\nwant text %s", c.name, result, c.text)
		}
		var body core.RefusalBody
		if err := json.Unmarshal(result.StructuredContent, &body); err != nil || body.Error != c.code || body.ToolText("") != c.text {
			t.Fatalf("%s: structured content %s does not match the text (err %v)", c.name, result.StructuredContent, err)
		}
		if strings.Contains(c.text+string(result.StructuredContent), "holder-token") || strings.Contains(c.text, "usr-owner") {
			t.Fatalf("%s: the refusal disclosed an identity or a token", c.name)
		}
	}

	// The caller can take the expired order again at once.
	if result := refusalMCPCall(t, server, ctx, "claim_work_order", refusalClaimArgs(order.ID, "fresh-session", "fresh-token")); result.IsError {
		t.Fatalf("reclaim after the lapse = %+v", result)
	}

	// Answers that stay as they were: an unknown or hidden order, another
	// tool's lost claim, and a store that keeps the order in another
	// workspace.
	for _, c := range []struct {
		name string
		tool string
		args map[string]any
		text string
	}{
		{"unknown order", "release_work_order", map[string]any{"workspace_id": "demo", "work_order_id": "absent-order", "session_id": "nobody", "reason": "done"}, store.ErrWorkOrderClaimLost.Error()},
		{"other tool", "request_plan_revision", map[string]any{"workspace_id": "demo", "work_order_id": order.ID, "session_id": "holder-session", "rationale": "x"}, store.ErrWorkOrderClaimLost.Error()},
	} {
		result := refusalMCPCall(t, server, ctx, c.tool, c.args)
		if !result.IsError || len(result.Content) != 1 || result.Content[0].Text != c.text || len(result.StructuredContent) != 0 {
			t.Fatalf("%s: result=%+v, want the earlier text %q and no structured content", c.name, result, c.text)
		}
	}
}
