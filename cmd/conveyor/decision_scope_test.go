package main

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// runDecisionScope runs the command against server, as a client whose
// workspace is alpha.
func runDecisionScope(server *crateTestServer, args ...string) (string, error) {
	connect := func() *client { return &client{base: server.URL, token: "scope-token", workspace: "alpha"} }
	command := decisionSetScopeCmd(connect)
	command.SilenceErrors = true
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetErr(io.Discard)
	command.SetArgs(args)
	err := command.Execute()
	return out.String(), err
}

func writeScopeFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "scope.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const savedScope = `{"id":"DEC-7","statement":"S.","status":"confirmed","requirement_ids":["req-a","req-b"],"governs":[{"repository":"app","paths":["cmd/**","src/**"]}]}`

func TestDecisionSetScopeCommand(t *testing.T) {
	clearClaimEnvironment(t)
	file := writeScopeFile(t, `{"requirement_ids":["req-b","req-a"],
		"governs":[{"repository":"app","paths":["src/**","cmd/**"]}]}`)
	for _, tc := range []struct {
		name, id, reply, path, out string
		args                       []string
	}{
		{name: "links", id: "DEC-7", reply: savedScope, path: "/v1/decisions/DEC-7/scope",
			out: "Decision DEC-7 now governs:\nRequirements: req-a, req-b\nCode paths:\n  app: cmd/**, src/**\n"},
		{name: "cleared paths", id: "DEC-7", reply: `{"id":"DEC-7","requirement_ids":["req-a"]}`, path: "/v1/decisions/DEC-7/scope",
			out: "Decision DEC-7 now governs:\nRequirements: req-a\nCode paths: none\n"},
		{name: "escaped ID", id: "DEC-7?x", reply: `{"id":"DEC-7?x","governs":[{"repository":"app","paths":["**"]}]}`, path: "/v1/decisions/DEC-7?x/scope",
			out: "Decision \"DEC-7?x\" now governs:\nRequirements: none\nCode paths:\n  app: **\n"},
		{name: "JSON", id: "DEC-7", reply: savedScope, path: "/v1/decisions/DEC-7/scope", args: []string{"--json"}, out: savedScope + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newCrateTestServer(t)
			server.reply = tc.reply
			out, err := runDecisionScope(server, append([]string{tc.id, "--file", file}, tc.args...)...)
			if err != nil {
				t.Fatal(err)
			}
			call := server.only(t)
			if call.method != http.MethodPost || call.path != tc.path || call.query != "" || call.workspace != "alpha" || call.auth != "Bearer scope-token" ||
				call.rawBody != `{"requirement_ids":["req-b","req-a"],"governs":[{"repository":"app","paths":["src/**","cmd/**"]}]}` {
				t.Errorf("call = %+v", call)
			}
			if out != tc.out {
				t.Errorf("out = %q, want %q", out, tc.out)
			}
		})
	}
	// An empty list travels as one, so it clears that kind of link.
	server := newCrateTestServer(t)
	server.reply = `{"id":"DEC-7","requirement_ids":["req-a"]}`
	if _, err := runDecisionScope(server, "DEC-7", "--file", writeScopeFile(t, `{"requirement_ids":["req-a"],"governs":[]}`)); err != nil {
		t.Fatal(err)
	}
	if call := server.only(t); call.rawBody != `{"requirement_ids":["req-a"],"governs":[]}` {
		t.Errorf("clearing body = %s", call.rawBody)
	}
}

// A refusal before the request sends nothing, a server refusal keeps its
// reason, and an unknown outcome says to run the command again.
func TestDecisionSetScopeCommandFailures(t *testing.T) {
	valid := writeScopeFile(t, `{"requirement_ids":["req-a"],"governs":[]}`)
	for _, tc := range []struct {
		name   string
		args   []string
		claim  string
		status int
		reply  string
		calls  int
		want   string
	}{
		{name: "no ID", args: []string{"--file", valid}, want: decisionScopeArgumentText},
		{name: "no file", args: []string{"DEC-1"}, want: decisionScopeArgumentText},
		{name: "missing file", args: []string{"DEC-1", "--file", filepath.Join(t.TempDir(), "none.json")}, want: decisionScopeReadFileText},
		{name: "not JSON", args: []string{"DEC-1", "--file", writeScopeFile(t, `links`)}, want: decisionScopeFileText},
		{name: "missing list", args: []string{"DEC-1", "--file", writeScopeFile(t, `{"requirement_ids":["req-a"]}`)}, want: decisionScopeFileText},
		{name: "null list", args: []string{"DEC-1", "--file", writeScopeFile(t, `{"requirement_ids":["req-a"],"governs":null}`)}, want: decisionScopeFileText},
		{name: "unknown field", args: []string{"DEC-1", "--file", writeScopeFile(t, `{"requirement_ids":[],"governs":[],"summary":"x"}`)}, want: decisionScopeFileText},
		{name: "unknown nested field", args: []string{"DEC-1", "--file", writeScopeFile(t, `{"requirement_ids":[],"governs":[{"repository":"app","paths":["**"],"except":[]}]}`)}, want: decisionScopeFileText},
		{name: "two values", args: []string{"DEC-1", "--file", writeScopeFile(t, `{"requirement_ids":[],"governs":[]}{}`)}, want: decisionScopeFileText},
		{name: "work order", args: []string{"DEC-1", "--file", valid}, claim: "CONVEYOR_WORK_ORDER_ID", want: decisionScopeClaimText},
		{name: "session", args: []string{"DEC-1", "--file", valid}, claim: "CONVEYOR_SESSION_ID", want: decisionScopeClaimText},
		{name: "claim token", args: []string{"DEC-1", "--file", valid}, claim: "CONVEYOR_CLIENT_TOKEN", want: decisionScopeClaimText},
		{name: "invalid links", args: []string{"DEC-1", "--file", valid}, status: http.StatusBadRequest, reply: "set decision scope: invalid decision: requirement req-a is not confirmed\n", calls: 1,
			want: "Conveyor changed nothing. set decision scope: invalid decision: requirement req-a is not confirmed"},
		{name: "not in effect", args: []string{"DEC-1", "--file", valid}, status: http.StatusConflict, reply: "set decision scope: the decision is not in effect\n", calls: 1,
			want: "Conveyor changed nothing. set decision scope: the decision is not in effect"},
		{name: "typed refusal", args: []string{"DEC-1", "--file", valid}, status: http.StatusNotFound, reply: `{"error":"workspace_not_found"}`, calls: 1, want: workspaceRefusedText},
		{name: "sign-in", args: []string{"DEC-1", "--file", valid}, status: http.StatusUnauthorized, reply: "unauthorized", calls: 1, want: "Conveyor rejected your sign-in."},
		{name: "server error", args: []string{"DEC-1", "--file", valid}, status: http.StatusInternalServerError, reply: "secret detail", calls: 1, want: decisionScopeUncertainText},
		{name: "answer for another decision", args: []string{"DEC-1", "--file", valid}, reply: `{"id":"DEC-2"}`, calls: 1, want: decisionScopeUncertainText},
		{name: "broken answer", args: []string{"DEC-1", "--file", valid}, reply: `{"id":`, calls: 1, want: decisionScopeUncertainText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearClaimEnvironment(t)
			if tc.claim != "" {
				t.Setenv(tc.claim, "held")
			}
			server := newCrateTestServer(t)
			server.reply = tc.reply
			if tc.status != 0 {
				server.status = tc.status
			}
			out, err := runDecisionScope(server, tc.args...)
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "scope-token") {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if out != "" || len(server.calls) != tc.calls {
				t.Errorf("out = %q after %d calls, want no output and %d", out, len(server.calls), tc.calls)
			}
		})
	}
	// A lost connection leaves the outcome unknown.
	if _, err := sendDecisionScope(&client{base: "http://127.0.0.1:1", token: "scope-token"}, "DEC-1", []byte(`{}`)); err == nil || err.Error() != decisionScopeUncertainText {
		t.Errorf("lost connection err = %v", err)
	}
}

func TestDecisionSetScopeCommandIsRegistered(t *testing.T) {
	command, _, err := newRootCmd().Find([]string{"decision", "set-scope"})
	if err != nil || command.Name() != "set-scope" {
		t.Fatalf("decision set-scope: %v, %v", command, err)
	}
}
