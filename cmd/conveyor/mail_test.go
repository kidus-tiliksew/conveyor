package main

// conveyor mail test against a fake server (req-outbound-email AC-4.2;
// component-email-delivery Verification). The fake server records the exact
// request and answers each documented status.

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const mailCLIToken = "mail-cli-owner-token"

type mailCLIRequest struct {
	method, path, auth, contentType, body string
}

func runMailCLI(t *testing.T, status int, response string, args ...string) (string, error, []mailCLIRequest) {
	t.Helper()
	isolateLocalAuthTest(t)
	var mu sync.Mutex
	var requests []mailCLIRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, mailCLIRequest{method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization"), contentType: r.Header.Get("Content-Type"), body: string(body)})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, response)
	}))
	t.Cleanup(server.Close)
	t.Setenv("CONVEYOR_ADDR", server.URL)
	t.Setenv("CONVEYOR_API_TOKEN", mailCLIToken)
	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(io.Discard)
	root.SetArgs(append([]string{"mail"}, args...))
	err := root.Execute()
	mu.Lock()
	defer mu.Unlock()
	return out.String(), err, append([]mailCLIRequest(nil), requests...)
}

func TestMailTestCommandSendsOneAuthenticatedRequest(t *testing.T) {
	out, err, requests := runMailCLI(t, http.StatusOK, `{"provider":"resend","message_id":"re_cli_7"}`, "test", "owner@example.test")
	if err != nil {
		t.Fatal("the mail test command failed")
	}
	if len(requests) != 1 {
		t.Fatalf("the command sent %d requests, want 1", len(requests))
	}
	request := requests[0]
	if request.method != http.MethodPost || request.path != "/v1/mail/test" || request.auth != "Bearer "+mailCLIToken || request.contentType != "application/json" || request.body != `{"to":"owner@example.test"}` {
		t.Fatalf("request fields differ: method=%v path=%v auth=%v content-type=%v body=%v",
			request.method == http.MethodPost, request.path == "/v1/mail/test", request.auth == "Bearer "+mailCLIToken,
			request.contentType == "application/json", request.body == `{"to":"owner@example.test"}`)
	}
	if out != "Sent a test email through resend. Message ID: re_cli_7\n" {
		t.Fatal("the output is not the expected success line")
	}
}

func TestMailTestCommandReportsSafeFailures(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		response string
		want     string
	}{
		{"transient delivery failure", http.StatusBadGateway, `{"error":"mail_delivery_failed","classification":"transient","message":"smtp mail delivery failed, transient: the SMTP server refused a command (SMTP 451)"}`,
			"the test email failed with a transient error: smtp mail delivery failed, transient: the SMTP server refused a command (SMTP 451)"},
		{"permanent delivery failure", http.StatusBadGateway, `{"error":"mail_delivery_failed","classification":"permanent","message":"resend mail delivery failed, permanent: the provider refused the credentials (HTTP 401)"}`,
			"the test email failed with a permanent error: resend mail delivery failed, permanent: the provider refused the credentials (HTTP 401)"},
		{"mail disabled", http.StatusBadRequest, `{"error":"mail_not_configured","message":"Outbound email is not configured."}`,
			"outbound email is not configured on the server. Set the mail settings in the conveyord environment and restart conveyord"},
		{"not the owner", http.StatusNotFound, `{"error":"workspace_not_found","message":"Conveyor cannot open this workspace.","unchanged":"This request changed nothing.","next_step":{"actor":"operator","text":"Choose a workspace from your workspace list."}}`,
			"the mail test is not available. Only the deployment owner can send a test email"},
		{"invalid address", http.StatusUnprocessableEntity, `{"error":"validation_failed","fields":[{"field":"to","message":"must be one valid email address"}]}`,
			"must be one valid email address"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err, requests := runMailCLI(t, tc.status, tc.response, "test", "owner@example.test")
			if err == nil || out != "" || len(requests) != 1 {
				t.Fatalf("output bytes=%d, error returned=%v, requests=%d", len(out), err != nil, len(requests))
			}
			if !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), mailCLIToken) {
				t.Fatalf("the command error lacks the expected text %q or carries the token", tc.want)
			}
		})
	}
}

func TestMailTestCommandNeedsOneAddress(t *testing.T) {
	for _, args := range [][]string{{"test"}, {"test", "a@example.test", "b@example.test"}} {
		_, err, requests := runMailCLI(t, http.StatusOK, `{}`, args...)
		if err == nil || len(requests) != 0 {
			t.Fatalf("argument count %d: error returned=%v, requests=%d", len(args), err != nil, len(requests))
		}
	}
}
