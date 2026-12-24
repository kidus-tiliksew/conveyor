package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5/middleware"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func storeFailureRequest(requestID string) *http.Request {
	request := httptest.NewRequest(http.MethodGet, "/v1/example", nil)
	return request.WithContext(context.WithValue(request.Context(), middleware.RequestIDKey, requestID))
}

// requireGenericStoreFailure requires the one answer of every store failure: the
// plain 500, which asks for no retry.
func requireGenericStoreFailure(t *testing.T, name string, response *httptest.ResponseRecorder) {
	t.Helper()
	if response.Code != http.StatusInternalServerError || response.Body.String() != "internal server error\n" || len(response.Header().Values("Retry-After")) != 0 {
		t.Fatalf("%s: status=%d Retry-After=%q body=%q, want the generic 500", name, response.Code, response.Header().Values("Retry-After"), response.Body)
	}
}

// TestWriteStoreFailureLogsRedactedCauseWithRequestID proves the DEC-105(1)
// writer: a generic 500, no error text in the response, and one log line with
// the request ID and the redacted cause.
func TestWriteStoreFailureLogsRedactedCauseWithRequestID(t *testing.T) {
	captured := captureStandardLog(t)
	response := httptest.NewRecorder()
	writeStoreFailure(response, storeFailureRequest("host/abc-000042"), errors.New(failingStoreDriverText))
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", response.Code)
	}
	if body := strings.TrimSpace(response.Body.String()); body != "internal server error" {
		t.Fatalf("body = %q", body)
	}
	logged := captured.String()
	if !strings.Contains(logged, `request_id="host/abc-000042"`) || !strings.Contains(logged, `relation \"tasks\" does not exist`) {
		t.Fatalf("log lacks the request ID or cause: %q", logged)
	}
	if strings.Contains(logged, failingStoreCredential) {
		t.Fatalf("log carries the credential: %q", logged)
	}
}

// TestLoggedRequestID: an ordinary ID stays as it is, so an operator can match it
// with the caller's, and any other ID becomes a value that shows nothing of it
// and stays the same for the same ID.
func TestLoggedRequestID(t *testing.T) {
	fromServer := ""
	middleware.RequestID(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { fromServer = middleware.GetReqID(r.Context()) })).
		ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/example", nil))
	if fromServer == "" {
		t.Fatal("the middleware made no ID")
	}
	for _, tc := range []struct {
		name, id string
		kept     bool
	}{
		{"made by this server", fromServer, true},
		{"made by the command line", "0123456789abcdef0123456789abcdef", true},
		{"every allowed character", "Az09._-/:", true},
		{"128 characters", strings.Repeat("a", 128), true},
		{"129 characters", strings.Repeat("a", 129), false},
		{"with a space", "request 1", false},
		{"shaped like a credential", unsafeRequestID, false},
		{"none", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := loggedRequestID(storeFailureRequest(tc.id))
			if tc.kept {
				if got != tc.id {
					t.Fatalf("ID %q became %q", tc.id, got)
				}
				return
			}
			if !replacedRequestID.MatchString(got) || got != loggedRequestID(storeFailureRequest(tc.id)) || got == loggedRequestID(storeFailureRequest(tc.id+"x")) {
				t.Fatalf("ID %q became %q, want one replacement of its own", tc.id, got)
			}
		})
	}
}

// TestWriteStoreFailureCutsLongCause keeps one failure from writing an
// unbounded log line.
func TestWriteStoreFailureCutsLongCause(t *testing.T) {
	captured := captureStandardLog(t)
	writeStoreFailure(httptest.NewRecorder(), storeFailureRequest("id"), errors.New(strings.Repeat("é", errorLogLimit)))
	if logged := captured.String(); len(logged) > 2*errorLogLimit || strings.ContainsRune(logged, '�') {
		t.Fatalf("log length %d is not cut on a rune boundary", len(logged))
	}
}

type typedStoreRefusal struct{ name string }

func (e *typedStoreRefusal) Error() string { return "typed refusal " + e.name }

// TestWriteClassifiedStoreError pins the classifying rule: a sentinel or typed
// error answers its 4xx with the fixed message, and an unnamed error, including
// a wrapped backend failure or an untranslated driver error, falls to the
// logged generic 500 (DEC-105(1), (2)).
func TestWriteClassifiedStoreError(t *testing.T) {
	typed := func(err error) (int, string, bool) {
		var refused *typedStoreRefusal
		if errors.As(err, &refused) {
			return http.StatusConflict, "conflict named by " + refused.name, true
		}
		return 0, "", false
	}
	refusals := []storeRefusal{refuseSentinel(store.ErrNotFound, http.StatusNotFound, "task not found"), typed}
	for _, tc := range []struct {
		name   string
		err    error
		status int
		body   string
		logged bool
	}{
		{"sentinel", fmt.Errorf("%w: task secret-id", store.ErrNotFound), http.StatusNotFound, "task not found", false},
		{"typed", fmt.Errorf("wrapped: %w", &typedStoreRefusal{name: "branch"}), http.StatusConflict, "conflict named by branch", false},
		{"backend operation", fmt.Errorf("SingleStore %w", store.ErrBackendOperation), http.StatusInternalServerError, "internal server error", true},
		{"untranslated driver", errors.New(failingStoreDriverText), http.StatusInternalServerError, "internal server error", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captured := captureStandardLog(t)
			response := httptest.NewRecorder()
			writeClassifiedStoreError(response, storeFailureRequest("req-1"), tc.err, refusals...)
			if response.Code != tc.status || strings.TrimSpace(response.Body.String()) != tc.body {
				t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
			}
			if got := strings.Contains(captured.String(), `request_id="req-1"`); got != tc.logged {
				t.Fatalf("logged=%v, want %v: %q", got, tc.logged, captured.String())
			}
		})
	}
}

// TestRequestIDMiddlewareReachesStoreFailureLog proves the writer reads the ID
// that middleware.RequestID assigns. TestOwnedListRoutesAnswerStoreFailureGenerically
// proves the same through the server's router.
func TestRequestIDMiddlewareReachesStoreFailureLog(t *testing.T) {
	captured := captureStandardLog(t)
	handler := middleware.RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeStoreFailure(w, r, errors.New("boom"))
	}))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/example", nil))
	if logged := captured.String(); strings.Contains(logged, `request_id=""`) || !strings.Contains(logged, "request_id=") {
		t.Fatalf("log has no request ID: %q", logged)
	}
}

// TestStoreFailurePermissionMatrix covers one path of each class of permission
// check, the self-service credential check and the identity reads behind them. A
// failed check answers 500, stops before the handler that the control reaches,
// and logs its cause once, without the credential in it.
func TestStoreFailurePermissionMatrix(t *testing.T) {
	runFailureSites(t, failurePermissionSites())
}
