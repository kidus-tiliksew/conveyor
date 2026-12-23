package main

import (
	"bytes"
	"log"
	"log/slog"
	"strings"
	"testing"
)

func TestDaemonLogRouterSplitsInfoAndErrorStreams(t *testing.T) {
	var stdout, stderr bytes.Buffer
	router := newDaemonLogRouter(&stdout, &stderr)
	logger := log.New(router, "", log.LstdFlags)

	infoLines := []string{
		"mail delivery: disabled",
		"database pool max_conns=12 (effective)",
		"database pool stats (periodic): acquired_conns=0 idle_conns=4 max_conns=12 empty_acquire_count=0 acquire_duration_ms=0.000",
		"database read stats (periodic): bytes=0 rows=0 queries=0 labels=0 top=[]",
		"SingleStore protocol compression requested=true negotiation=negotiated",
		`workspace "conveyor" already exists; ignoring workspace sections from /etc/conveyor/conveyor.yaml`,
		"GitHub webhook: workspace=conveyor delivery=abc event=push accepted",
		"GitHub webhook: workspace=conveyor delivery=abc event=push duplicate",
		`mcp: tool call failed: request_id="req-1" tool="get_task" error="task not found"`,
		"feedback_compare repository=org/repo outcome=pending category=forge_rate_limited",
		"feedback_work workspace=funnelflux-pro outcome=deferred step=compare category=forge_rate_limited",
		`level=warn msg="GitHub webhook deliveries silent; timed GitHub checks started" workspace=demo`,
		"shutdown phase=admission-stopped elapsed=1ms",
		"conveyord listening on 0.0.0.0:8080 from PORT (workspace conveyor, 1 repo(s)); shutdown timeout 25s from default",
	}
	errorLines := []string{
		`level=error msg="start-up check failed" workspace=funnelflux-pro pass=github_lifecycles attempt=1 retry_in=1s err=boom`,
		`level=error msg="start-up check repaired drift" workspace=demo task=task-1 pass=review_rounds mismatch="a" repair="b"`,
		`level=error mcp: tool call failed: request_id="req-2" tool="claim_work_order" error="PostgreSQL database operation failed"`,
		`postgres: database operation failed: operation=GetTask sqlstate=57P01 message="terminating connection due to administrator command"`,
		`singlestore: database operation failed: operation=GetTask error=1062 sqlstate=23000 message="server message omitted"`,
		"GitHub webhook: workspace=conveyor read webhook secret: connection refused",
		"GitHub webhook: workspace=conveyor delivery=abc event=push record: write failed",
		"feedback_work workspace=funnelflux-pro outcome=failed step=signal error=boom",
		"shutdown phase=http-stopped elapsed=5s error=boom",
		"open store: connection refused",
	}

	for _, line := range infoLines {
		logger.Print(line)
	}
	for _, line := range errorLines {
		logger.Print(line)
	}

	gotOut := stdout.String()
	gotErr := stderr.String()
	for _, line := range infoLines {
		if !strings.Contains(gotOut, line) {
			t.Errorf("stdout missing info line %q\nstdout:\n%s", line, gotOut)
		}
		if strings.Contains(gotErr, line) {
			t.Errorf("stderr unexpectedly received info line %q", line)
		}
	}
	for _, line := range errorLines {
		if !strings.Contains(gotErr, line) {
			t.Errorf("stderr missing error line %q\nstderr:\n%s", line, gotErr)
		}
		if strings.Contains(gotOut, line) {
			t.Errorf("stdout unexpectedly received error line %q", line)
		}
	}
}

func TestDaemonLogRouterHandlesSlogDefaultBridgeAndChunkedWrites(t *testing.T) {
	var stdout, stderr bytes.Buffer
	prev := log.Writer()
	log.SetOutput(newDaemonLogRouter(&stdout, &stderr))
	t.Cleanup(func() { log.SetOutput(prev) })

	slog.Info("dismissal archive migration", "workspace", "conveyor", "documents", 3)
	slog.Error("unexpected fault", "workspace", "conveyor")

	// Partial writes across a newline still route the assembled line intact.
	w := log.Writer()
	_, _ = w.Write([]byte("2026/12/23 07:00:00 database pool "))
	_, _ = w.Write([]byte("max_conns=8 (effective)\n"))

	if !strings.Contains(stdout.String(), "dismissal archive migration") || !strings.Contains(stdout.String(), "database pool max_conns=8") {
		t.Fatalf("stdout=%q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "unexpected fault") {
		t.Fatalf("stderr=%q", stderr.String())
	}
}
