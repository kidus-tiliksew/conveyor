package main

import (
	"bytes"
	"io"
	"strings"
	"sync"
)

// daemonInfoPrefixes lists plain-text log prefixes that report routine daemon
// progress, configuration, telemetry, or caller refusals rather than server
// faults. Container log collectors such as GKE Cloud Logging assign severity
// by stream for plain-text lines (stdout -> INFO, stderr -> ERROR), so
// unclassified lines stay on stderr while known non-error lines route to stdout.
var daemonInfoPrefixes = []string{
	"level=info ",
	"level=warn ",
	"INFO ",
	"WARN ",
	"mail delivery: ",
	"control-plane model override active: ",
	"deprecated LLM environment configuration: ",
	"GitHub App key encryption unavailable until configured: ",
	"config: ",
	"using durable ",
	"database pool ",
	"database read stats (",
	"SingleStore protocol compression ",
	"no bootstrap workspace configured;",
	"queue stuck-job rescue threshold ",
	"runtime peers: ",
	"durable pipeline worker active;",
	"conveyord debug listener serving ",
	"conveyord listening on ",
	"polling GitHub for ",
	"mcp: tool call failed: ",
	"work_order_context_assembly ",
	"registered queue scheduling for workspace ",
	"automatically re-enqueued ",
	"automatically recovered ",
	"reconciled ",
	"expired ",
	"forum post redacted: ",
	"postgres: change listener closed; it reconnects on the next request",
}

type daemonLogRouter struct {
	stdout io.Writer
	stderr io.Writer
	mu     sync.Mutex
	buf    bytes.Buffer
}

func newDaemonLogRouter(stdout, stderr io.Writer) io.Writer {
	return &daemonLogRouter{stdout: stdout, stderr: stderr}
}

func (r *daemonLogRouter) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	total := len(p)
	for len(p) > 0 {
		nl := bytes.IndexByte(p, '\n')
		if nl < 0 {
			_, _ = r.buf.Write(p)
			break
		}
		var line []byte
		if r.buf.Len() == 0 {
			line = p[:nl+1]
		} else {
			_, _ = r.buf.Write(p[:nl+1])
			line = r.buf.Bytes()
		}
		dst := r.stderr
		if isDaemonInfoLine(string(line)) {
			dst = r.stdout
		}
		_, err := dst.Write(line)
		r.buf.Reset()
		if err != nil {
			return 0, err
		}
		p = p[nl+1:]
	}
	return total, nil
}

func isDaemonInfoLine(line string) bool {
	msg := stripStdLogTimestamp(strings.TrimRight(line, "\r\n"))
	if strings.HasPrefix(msg, "level=error ") || strings.HasPrefix(msg, "ERROR ") {
		return false
	}
	for _, prefix := range daemonInfoPrefixes {
		if strings.HasPrefix(msg, prefix) {
			return true
		}
	}
	switch {
	case strings.Contains(msg, " is deprecated; rename it to "):
		return true
	case strings.HasPrefix(msg, "workspace ") && strings.Contains(msg, " already exists; ignoring workspace sections from "):
		return true
	case strings.HasPrefix(msg, "shutdown phase="):
		return !strings.Contains(msg, " error=")
	case strings.HasPrefix(msg, "GitHub webhook: "):
		return strings.HasSuffix(msg, " accepted") || strings.HasSuffix(msg, " duplicate")
	case strings.HasPrefix(msg, "logqueue: "):
		return strings.Contains(msg, ": loaded ") ||
			strings.Contains(msg, ": rebuilt ") ||
			strings.Contains(msg, " disagrees with its current generation; folding ") ||
			strings.HasPrefix(msg, "logqueue: rescued ") ||
			strings.Contains(msg, " moved on; another owner finishes its discard")
	case strings.HasPrefix(msg, "[task "):
		return (strings.Contains(msg, "] queue job ") && strings.Contains(msg, " interrupted by daemon shutdown; preserving attempt ")) ||
			strings.HasSuffix(msg, "] memory queue is full; the check-status read waits for another wake")
	case strings.HasPrefix(msg, "feedback_"), strings.HasPrefix(msg, "httpapi: reply link: "):
		return !strings.Contains(msg, "outcome=failed") &&
			!strings.Contains(msg, "outcome=store_failed") &&
			!strings.Contains(msg, "outcome=store_failure") &&
			!strings.Contains(msg, " error=") &&
			!strings.Contains(msg, " failure=")
	default:
		return false
	}
}

// stripStdLogTimestamp removes Go's standard "YYYY/MM/DD HH:MM:SS[.ffffff] "
// prefix when present so classification sees the message body.
func stripStdLogTimestamp(line string) string {
	if len(line) < 20 ||
		line[4] != '/' || line[7] != '/' || line[10] != ' ' ||
		line[13] != ':' || line[16] != ':' {
		return line
	}
	rest := line[19:]
	if len(rest) > 0 && rest[0] == '.' {
		i := 1
		for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
			i++
		}
		rest = rest[i:]
	}
	if len(rest) == 0 || rest[0] != ' ' {
		return line
	}
	return rest[1:]
}
