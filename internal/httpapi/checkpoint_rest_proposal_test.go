package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// The task read states each cited design as it is now: a version proposed over
// REST is pending on the citation, and it reads as newer once an operator
// confirms it (req-260820-394cac REQ-2, REQ-4; component-http-api).
func TestB9GovRESTCitation(t *testing.T) {
	t.Parallel()
	const section = "Governance"
	f := newGovernanceAuthFixture(t)
	if _, _, err := f.store.ConfirmRequirementVersion(f.ctx, governanceReqID, 1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.store.ConfirmSystemDesignVersion(f.ctx, governanceDesignID, 1); err != nil {
		t.Fatal(err)
	}
	executor := f.user("usr_b9_executor", core.WorkspaceRoleExecutor)
	contributor := f.user("usr_b9_contributor", core.WorkspaceRoleContributor)
	operator := f.user("usr_b9_operator", core.WorkspaceRoleOperator)
	orderID := f.order("b9-citation", core.StageImplement)
	f.claimRun(orderID, "usr_b9_executor", "b9-session")
	if text, isErr := f.call(executor, "release_work_order", map[string]any{
		"workspace_id": governanceWorkspace, "work_order_id": orderID, "session_id": "b9-session",
		"reason": core.WorkOrderReleaseReasonOperatorCheckpointReached,
		"checkpoint": map[string]any{
			"decision_request": "The work would change the cited section. Decide whether to revise it.",
			"class":            core.WorkOrderCheckpointClassAuthorityConflict,
			"citations":        []any{map[string]any{"document_id": governanceDesignID, "cited_version": 1, "statement_or_section_id": section}},
		},
	}); isErr {
		t.Fatalf("checkpoint release refused: %s", text)
	}
	order, err := f.store.GetWorkOrder(f.ctx, orderID)
	if err != nil {
		t.Fatal(err)
	}

	send := func(token, method, path string, body any, status int) []byte {
		t.Helper()
		payload, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(method, path, strings.NewReader(string(payload)))
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("X-Workspace-ID", governanceWorkspace)
		response := httptest.NewRecorder()
		f.handler.ServeHTTP(response, request)
		if response.Code != status {
			t.Fatalf("%s %s status=%d, want %d: %s", method, path, response.Code, status, response.Body.String())
		}
		return response.Body.Bytes()
	}
	type proposal struct {
		ID      string `json:"id"`
		Tier    string `json:"tier"`
		Version int    `json:"version"`
	}
	type state struct {
		Cited   int        `json:"cited_version"`
		Current int        `json:"current_confirmed_version"`
		Pending []proposal `json:"pending_proposals"`
		Newer   bool       `json:"newer_confirmed"`
	}
	// citation reads the one citation of the released order from the activity
	// read. The order keeps it, also after a recovery put the order back in
	// the queue.
	citation := func(when string) state {
		t.Helper()
		var item struct {
			WorkOrders []struct {
				ID         string `json:"id"`
				Checkpoint *struct {
					Citations []struct {
						DocumentID string `json:"document_id"`
						Section    string `json:"statement_or_section_id"`
						state
					} `json:"citations"`
				} `json:"checkpoint"`
			} `json:"work_orders"`
		}
		body := send(contributor, http.MethodGet, "/v1/tasks/"+order.TaskID+"/activity", nil, http.StatusOK)
		if err := json.Unmarshal(body, &item); err != nil {
			t.Fatal(err)
		}
		for _, view := range item.WorkOrders {
			if view.ID != orderID {
				continue
			}
			if view.Checkpoint == nil || len(view.Checkpoint.Citations) != 1 {
				t.Fatalf("%s: checkpoint=%+v, want one citation", when, view.Checkpoint)
			}
			cited := view.Checkpoint.Citations[0]
			if cited.DocumentID != governanceDesignID || cited.Section != section {
				t.Fatalf("%s: citation=%+v, want %s section %s", when, cited, governanceDesignID, section)
			}
			return cited.state
		}
		t.Fatalf("%s: the activity read has no order %s: %s", when, orderID, body)
		return state{}
	}

	if got, want := citation("before the proposal"), (state{Cited: 1, Current: 1, Pending: []proposal{}}); !reflect.DeepEqual(got, want) {
		t.Fatalf("v1 wants zero proposals: citation=%+v, want %+v", got, want)
	}
	path := "/v1/system-designs/" + governanceDesignID + "/versions"
	send(contributor, http.MethodPost, path, map[string]any{"content": "# Governance\n\nRevised.\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/httpapi/**\n```"}, http.StatusCreated)
	if got, want := citation("after the proposal"), (state{Cited: 1, Current: 1, Pending: []proposal{{governanceDesignID, "system_design", 2}}}); !reflect.DeepEqual(got, want) {
		t.Fatalf("activity missing pending design v2: citation=%+v, want %+v", got, want)
	}
	send(operator, http.MethodPost, fmt.Sprintf("%s/%d/confirm", path, 2), map[string]any{}, http.StatusOK)
	if got, want := citation("after the confirmation"), (state{Cited: 1, Current: 2, Pending: []proposal{}, Newer: true}); !reflect.DeepEqual(got, want) {
		t.Fatalf("confirmed v2 not newer than v1: citation=%+v, want %+v", got, want)
	}
}
