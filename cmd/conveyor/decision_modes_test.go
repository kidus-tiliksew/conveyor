package main

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// runDecisionMode runs the command of one level against server, as a client
// whose default workspace is alpha.
func runDecisionMode(server *crateTestServer, level string, args ...string) (string, error) {
	connect := func() *client { return &client{base: server.URL, token: "mode-token", workspace: "alpha"} }
	command := decisionModeCmd(level, level+"s", connect, nil)
	command.SilenceErrors = true
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetErr(io.Discard)
	command.SetArgs(args)
	err := command.Execute()
	return out.String(), err
}

func clearClaimEnvironment(t *testing.T) {
	for _, name := range []string{"CONVEYOR_WORK_ORDER_ID", "CONVEYOR_SESSION_ID", "CONVEYOR_CLIENT_TOKEN"} {
		t.Setenv(name, "")
	}
}

func TestDecisionModeCommands(t *testing.T) {
	clearClaimEnvironment(t)
	for _, tc := range []struct {
		name, level string
		args        []string
		reply       string
		method      string
		path        string
		workspace   string
		body        string
		out         string
	}{
		{"read a workspace", "workspace", []string{"beta"}, `{"mode":null,"effective_mode":"ask","source":"default"}`, http.MethodGet, "/v1/workspaces/beta/decision-mode", "beta", "", "Decision mode of workspace beta\nSet here: none\nIn effect: ask\nSource: default\n"},
		{"set a workspace", "workspace", []string{"beta", "product-only"}, `{"mode":"product_only","effective_mode":"product_only","source":"workspace"}`, http.MethodPut, "/v1/workspaces/beta/decision-mode", "beta", `{"mode":"product_only"}`, "Decision mode of workspace beta\nSet here: product-only\nIn effect: product-only\nSource: workspace\n"},
		{"read a crate", "crate", []string{"crate-1"}, `{"mode":"ask","effective_mode":"ask","source":"crate"}`, http.MethodGet, "/v1/crates/crate-1/decision-mode", "alpha", "", "Decision mode of crate crate-1\nSet here: ask\nIn effect: ask\nSource: crate\n"},
		{"set a crate", "crate", []string{"crate-1", "auto"}, `{"mode":"auto","effective_mode":"auto","source":"crate"}`, http.MethodPut, "/v1/crates/crate-1/decision-mode", "alpha", `{"mode":"auto"}`, "Decision mode of crate crate-1\nSet here: auto\nIn effect: auto\nSource: crate\n"},
		{"clear a task", "task", []string{"261229-aaaaaa", "inherit"}, `{"mode":null,"effective_mode":"auto","source":"crate"}`, http.MethodPut, "/v1/tasks/261229-aaaaaa/decision-mode", "alpha", `{"mode":null}`, "Decision mode of task 261229-aaaaaa\nSet here: none\nIn effect: auto\nSource: crate\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newCrateTestServer(t)
			server.reply = tc.reply
			out, err := runDecisionMode(server, tc.level, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			call := server.only(t)
			if call.method != tc.method || call.path != tc.path || call.query != "" || call.workspace != tc.workspace || call.auth != "Bearer mode-token" || call.rawBody != tc.body {
				t.Errorf("call = %+v", call)
			}
			if out != tc.out {
				t.Errorf("out = %q, want %q", out, tc.out)
			}
		})
	}
}

// A refusal before the request sends nothing, and no failure prints a result.
func TestDecisionModeCommandFailures(t *testing.T) {
	for _, tc := range []struct {
		name, level string
		args        []string
		claim       string
		status      int
		reply       string
		calls       int
		want        string
	}{
		{name: "unknown mode", level: "task", args: []string{"t", "product_only"}, want: "The mode must be ask, auto, product-only or inherit."},
		{name: "a workspace cannot inherit", level: "workspace", args: []string{"alpha", "inherit"}, want: "The mode must be ask, auto or product-only."},
		{name: "no ID", level: "crate", want: "Run conveyor crate decision-mode --help."},
		{name: "unsafe ID", level: "crate", args: []string{".."}, want: workspaceArgumentText},
		{name: "work order", level: "task", args: []string{"t", "auto"}, claim: "CONVEYOR_WORK_ORDER_ID", want: decisionModeClaimText},
		{name: "session", level: "workspace", args: []string{"alpha", "ask"}, claim: "CONVEYOR_SESSION_ID", want: decisionModeClaimText},
		{name: "claim token", level: "crate", args: []string{"c", "inherit"}, claim: "CONVEYOR_CLIENT_TOKEN", want: decisionModeClaimText},
		{name: "server refusal", level: "task", args: []string{"t", "auto"}, status: http.StatusNotFound, reply: `{"error":"workspace_not_found"}`, calls: 1, want: workspaceRefusedText},
		{name: "server error", level: "task", args: []string{"t", "auto"}, status: http.StatusInternalServerError, reply: `secret detail`, calls: 1, want: decisionModeUncertainText},
		{name: "answer with another mode", level: "task", args: []string{"t", "auto"}, reply: `{"mode":"ask","effective_mode":"ask","source":"task"}`, calls: 1, want: decisionModeUncertainText},
		{name: "answer without a mode", level: "task", args: []string{"t", "inherit"}, reply: `{"effective_mode":"ask","source":"default"}`, calls: 1, want: decisionModeUncertainText},
		{name: "read of an unknown mode", level: "task", args: []string{"t"}, reply: `{"mode":"free","effective_mode":"ask","source":"task"}`, calls: 1, want: decisionModeReadText},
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
			out, err := runDecisionMode(server, tc.level, tc.args...)
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "mode-token") {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if out != "" || len(server.calls) != tc.calls {
				t.Errorf("out = %q after %d calls, want no output and %d", out, len(server.calls), tc.calls)
			}
		})
	}
}

// An agent that holds a claim can still read the mode of its task.
func TestDecisionModeReadUnderClaim(t *testing.T) {
	t.Setenv("CONVEYOR_WORK_ORDER_ID", "held")
	server := newCrateTestServer(t)
	server.reply = `{"mode":null,"effective_mode":"ask","source":"default"}`
	if _, err := runDecisionMode(server, "task", "t"); err != nil {
		t.Fatal(err)
	}
	server.only(t)
}

func TestDecisionModeCommandsAreRegistered(t *testing.T) {
	for _, path := range [][]string{{"workspace", "decision-mode"}, {"crate", "decision-mode"}, {"task", "decision-mode"}} {
		var command *cobra.Command
		command, _, err := newRootCmd().Find(path)
		if err != nil || command.Name() != "decision-mode" {
			t.Errorf("%v: %v, %v", path, command, err)
		}
	}
}
