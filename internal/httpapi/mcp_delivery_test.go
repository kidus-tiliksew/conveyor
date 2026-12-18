package httpapi

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func TestSubmitWorkOrderVerdictRejectsTrailingJSON(t *testing.T) {
	st := store.NewMemory()
	server := NewServer(st)
	server.Workspace = "demo"
	// Leave server.WorkOrders nil: if callMCPTool were reached it would return 503,
	// so 400 proves trailing JSON is rejected before calling callMCPTool.
	handler := authenticatedMemoryHandler(server)

	req := httptest.NewRequest(http.MethodPost, "/v1/work-orders/wo-1/verdict?workspace_id=demo", bytes.NewBufferString(`{"verdict":"approve"} {}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want 400 body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "expected one JSON value") {
		t.Fatalf("expected trailing JSON error, got %q", rec.Body.String())
	}
}
