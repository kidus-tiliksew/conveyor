package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func runTaskPolicySubcommand(t *testing.T, cmd *cobra.Command, args []string, respond http.HandlerFunc) (string, error, []distinctModelsCall) {
	t.Helper()
	isolateLocalAuthTest(t)
	var calls []distinctModelsCall
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		call := distinctModelsCall{method: r.Method, path: r.URL.EscapedPath(), authorization: r.Header.Get("Authorization"), workspace: r.Header.Get("X-Workspace-ID")}
		if err := json.Unmarshal(raw, &call.body); err != nil {
			t.Errorf("body %q: %v", raw, err)
		}
		calls = append(calls, call)
		respond(w, r)
	}))
	t.Cleanup(server.Close)
	t.Setenv("CONVEYOR_ADDR", server.URL)
	t.Setenv("CONVEYOR_API_TOKEN", "user-secret-token")
	t.Setenv("CONVEYOR_WORKSPACE", "demo")
	var output bytes.Buffer
	cmd.SetArgs(args)
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	err := cmd.Execute()
	server.Close()
	return output.String(), err, calls
}

func TestTaskPolicySubcommands(t *testing.T) {
	respond := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"request_id":"echo"}`))
	}

	t.Run("set-max-bounces", func(t *testing.T) {
		out, err, calls := runTaskPolicySubcommand(t, taskSetMaxBouncesCmd(), []string{"task-1", "--max-bounces", "5", "--reason", "more rounds"}, respond)
		if err != nil || len(calls) != 1 || calls[0].body["max_bounces"] != float64(5) || !strings.Contains(out, "max_bounces to 5") {
			t.Fatalf("out=%q err=%v calls=%+v", out, err, calls)
		}
	})

	t.Run("set-refresh-review", func(t *testing.T) {
		out, err, calls := runTaskPolicySubcommand(t, taskSetRefreshReviewCmd(), []string{"task-1", "--full", "--reason", "full refresh"}, respond)
		if err != nil || len(calls) != 1 || calls[0].body["refresh_review"] != "full" || !strings.Contains(out, "refresh_review to full") {
			t.Fatalf("out=%q err=%v calls=%+v", out, err, calls)
		}
	})

	t.Run("set-review-min-seats", func(t *testing.T) {
		out, err, calls := runTaskPolicySubcommand(t, taskSetReviewMinSeatsCmd(), []string{"task-1", "--seats", "4", "--reason", "higher bar"}, respond)
		if err != nil || len(calls) != 1 || calls[0].body["review_min_seats"] != float64(4) || !strings.Contains(out, "review_min_seats to 4") {
			t.Fatalf("out=%q err=%v calls=%+v", out, err, calls)
		}
	})

	t.Run("set-advisory-polish", func(t *testing.T) {
		out, err, calls := runTaskPolicySubcommand(t, taskSetAdvisoryPolishCmd(), []string{"task-1", "--skip-review", "on", "--max-lines", "120", "--reason", "allow polish"}, respond)
		if err != nil || len(calls) != 1 || calls[0].body["advisory_polish_skip_review"] != true || calls[0].body["advisory_polish_max_lines"] != float64(120) || !strings.Contains(out, "advisory_polish_skip_review=true") {
			t.Fatalf("out=%q err=%v calls=%+v", out, err, calls)
		}
	})

	t.Run("local validation refusals", func(t *testing.T) {
		for _, tc := range []struct {
			cmd  *cobra.Command
			args []string
		}{
			{taskSetMaxBouncesCmd(), []string{"task-1", "--max-bounces", "0", "--reason", "x"}},
			{taskSetRefreshReviewCmd(), []string{"task-1", "--reason", "x"}},
			{taskSetRefreshReviewCmd(), []string{"task-1", "--delta", "--full", "--reason", "x"}},
			{taskSetReviewMinSeatsCmd(), []string{"task-1", "--seats", "0", "--reason", "x"}},
			{taskSetMaxBouncesCmd(), []string{"task-1", "--max-bounces", "3", "--reason", " "}},
			{taskSetAdvisoryPolishCmd(), []string{"task-1", "--reason", "x"}},
			{taskSetAdvisoryPolishCmd(), []string{"task-1", "--skip-review", "maybe", "--reason", "x"}},
			{taskSetAdvisoryPolishCmd(), []string{"task-1", "--max-lines", "0", "--reason", "x"}},
		} {
			_, err, calls := runTaskPolicySubcommand(t, tc.cmd, tc.args, respond)
			if err == nil || len(calls) != 0 {
				t.Fatalf("args=%v: err=%v calls=%+v", tc.args, err, calls)
			}
		}
	})
}
