package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The two converted refusals as REST answers them
// (feature-refusal-next-step change 1).
const (
	cliClaimRefusal = `{"error":"work_order_already_claimed","message":"Work order t-1-implement-1 already has a live claim.","unchanged":"The current agent keeps the lease.",` +
		`"next_step":{"actor":"this_agent","text":"Read the task status.","tool":"get_task_status({\"task_id\":\"t-1\"})","command":"conveyor task status t-1"}}`
	cliMergeRefusal = `{"error":"pull_request_not_mergeable","message":"The forge reports BLOCKED for pull request acme/app#12.","unchanged":"Conveyor did not merge the pull request.",` +
		`"next_step":{"actor":"this_agent","text":"Read the task status.","tool":"get_task_status({\"task_id\":\"t-1\"})","command":"conveyor task status t-1"}}`
)

// cliRefusalReaders are the three readers of a failed response.
var cliRefusalReaders = map[string]func(*client) error{
	"send": func(c *client) error {
		_, err := c.send(http.MethodPost, "/v1/x", nil, nil)
		return err
	},
	"workerDoContext": func(c *client) error {
		return c.workerDoContext(context.Background(), http.MethodPost, "/v1/x", nil, nil, c.token)
	},
	"workerObserveContext": func(c *client) error {
		_, _, err := c.workerObserveContext(context.Background(), "/v1/x", "", nil, c.token)
		return err
	},
}

func refusalServer(t *testing.T, status int, body, header string) *client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if header != "" {
			w.Header().Set("X-Conveyor-Error-Code", header)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return &client{base: server.URL, token: "cli-token", workspace: "demo"}
}

// errorCode reads the code each reader keeps on its error.
func errorCode(err error) (string, int) {
	var api *apiStatusError
	if errors.As(err, &api) {
		return api.Code, api.Status
	}
	var worker *workerHTTPError
	if errors.As(err, &worker) {
		return worker.Code, worker.StatusCode
	}
	return "", 0
}

// Each reader prints a typed refusal as "error: <message> <unchanged> Next:
// <step> (<command>)" in place of the status line and raw body, and keeps the
// code and status on the error (DEC-184(2); feature-refusal-next-step
// change 1).
func TestCLIPrintsTypedRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, body, code, line string
	}{
		{"claim", cliClaimRefusal, "work_order_already_claimed", "error: Work order t-1-implement-1 already has a live claim. The current agent keeps the lease. Next: You: Read the task status. (conveyor task status t-1)"},
		{"merge", cliMergeRefusal, "pull_request_not_mergeable", "error: The forge reports BLOCKED for pull request acme/app#12. Conveyor did not merge the pull request. Next: You: Read the task status. (conveyor task status t-1)"},
		{"tool only", `{"error":"c","message":"M.","unchanged":"U.","next_step":{"actor":"operator","text":"Approve it.","tool":"approve({})"}}`, "c", "error: M. U. Next: The operator: Approve it. (approve({}))"},
		{"no invocation", `{"error":"c","message":"M.","unchanged":"U.","next_step":{"actor":"factory","text":"Wait.","after":"2026-12-18T11:00:00Z"}}`, "c", "error: M. U. Next: Conveyor: Wait. Not before 2026-12-18T11:00:00Z."},
		{"no step", `{"error":"c","message":"M.","unchanged":"U. There is no next step. Read the task status with conveyor task status t-1.","next_step":null}`, "c", "error: M. U. There is no next step. Read the task status with conveyor task status t-1."},
	} {
		for name, read := range cliRefusalReaders {
			err := read(refusalServer(t, http.StatusConflict, tc.body+"\n", ""))
			code, status := errorCode(err)
			if err == nil || "error: "+err.Error() != tc.line || code != tc.code || status != http.StatusConflict {
				t.Fatalf("%s %s: %v (code %q status %d)\nwant %s", tc.name, name, err, code, status, tc.line)
			}
		}
	}
}

// Any other body reads exactly as before: plain text, an older
// {error, message} body, malformed or partial JSON, and a 401 with its
// credential diagnostic. A worker reader keeps the header code that an older
// server may send (req-refusal-next-step AC-1.3).
func TestCLIReadsOtherBodiesAsBefore(t *testing.T) {
	for _, body := range []string{
		"work order t-1-implement-1 is already claimed",
		`{"error":"not_found","message":"task not found"}`,
		`{"error":"c","message":"M.","unchanged":"U.","next_step":`,
		`{"error":"c","message":"M.","unchanged":"U."}`,
		`{"error":"c","message":"M.","unchanged":"U.","next_step":{"actor":"nobody","text":"T."}}`,
	} {
		for name, read := range cliRefusalReaders {
			err := read(refusalServer(t, http.StatusConflict, body+"\n", "legacy_code"))
			want := "409 Conflict: " + body
			code, _ := errorCode(err)
			wantCode := "legacy_code"
			if name == "send" {
				wantCode = ""
			}
			if err == nil || err.Error() != want || code != wantCode {
				t.Fatalf("%s %q: %v code %q, want %q code %q", name, body, err, code, want, wantCode)
			}
			var api *apiStatusError
			if errors.As(err, &api) && string(api.Body) != body+"\n" {
				t.Fatalf("send kept body %q", api.Body)
			}
		}
	}
	unauthorized := refusalServer(t, http.StatusUnauthorized, cliClaimRefusal, "")
	err := cliRefusalReaders["send"](unauthorized)
	if err == nil || !strings.HasPrefix(err.Error(), "401 Unauthorized: "+cliClaimRefusal+" (") {
		t.Fatalf("401 diagnostic changed: %v", err)
	}
	for _, name := range []string{"workerDoContext", "workerObserveContext"} {
		err := cliRefusalReaders[name](refusalServer(t, http.StatusServiceUnavailable, "busy", ""))
		if err == nil || err.Error() != "503 Service Unavailable: busy" || !transientWorkerError(err) {
			t.Fatalf("%s retry classification changed: %v", name, err)
		}
	}
	if err := cliRefusalReaders["workerDoContext"](refusalServer(t, http.StatusServiceUnavailable, cliClaimRefusal, "")); !transientWorkerError(err) {
		t.Fatalf("a typed 503 lost its retry classification: %v", err)
	}
}
