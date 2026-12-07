package logqueue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/jobindex"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/memlog"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
)

// Key-free runtime diagnostics for a kind that sets HideKeyInLogs
// (component-email-delivery invariant 8; component-durable-queue invariant
// 11). Every test captures the runtime's own log lines and the error text that
// reaches the poll, worker, and alarm log lines. A failure message holds only
// a fixed label, a count, or a boolean: the captured text can hold the key
// when a test fails, so it is never printed.

const (
	hiddenKind  = "email_send"
	visibleKind = "dispatch_task"
	// keyMarker sits inside the synthetic key, so any quoted, escaped, or
	// partial copy of the key still shows it.
	keyMarker = "KEYMARK"
)

// hiddenKey holds quotes, the kind and generation separators, a percent
// verb, a backslash, and a slash, so unsafe quoting, formatting, or splitting
// would show. A stream ID holds no white space, so the key holds none.
var hiddenKey = keyMarker + `-"q":a@1%v\x'y/job:` + keyMarker

// labelPattern is the key-free label with a generation.
var labelPattern = regexp.MustCompile(`job/email_send:key-[0-9a-f]{12}@[0-9]+`)

// streamLabelPattern is the key-free label of a stream.
var streamLabelPattern = regexp.MustCompile(`job/email_send:key-[0-9a-f]{12}`)

// faultLog is a memory log whose calls can fail with text that holds the
// stream, as a driver error can.
type faultLog struct {
	*memlog.Store
	mu         sync.Mutex
	appendErr  func(stream eventlog.StreamID, kind string) error
	rowErr     func(stream eventlog.StreamID) error
	genErr     func(stream eventlog.StreamID) error
	genEmpty   bool
	readErr    func(stream eventlog.StreamID) error
	repairErr  error
	tailMutate func(events []eventlog.Event) []eventlog.Event
}

func newFaultLog() *faultLog { return &faultLog{Store: memlog.New()} }

func (l *faultLog) Append(ctx context.Context, workspace string, stream eventlog.StreamID, expected eventlog.Version, events []eventlog.NewEvent) (eventlog.Version, error) {
	l.mu.Lock()
	hook := l.appendErr
	l.mu.Unlock()
	if hook != nil && len(events) > 0 {
		if err := hook(stream, events[0].Kind); err != nil {
			return 0, err
		}
	}
	return l.Store.Append(ctx, workspace, stream, expected, events)
}

func (l *faultLog) Read(ctx context.Context, workspace string, stream eventlog.StreamID, after eventlog.Version, limit int) ([]eventlog.Event, error) {
	l.mu.Lock()
	hook := l.readErr
	l.mu.Unlock()
	if hook != nil {
		if err := hook(stream); err != nil {
			return nil, err
		}
	}
	return l.Store.Read(ctx, workspace, stream, after, limit)
}

func (l *faultLog) Tail(ctx context.Context, workspace string, after eventlog.Position, limit int) ([]eventlog.Event, error) {
	events, err := l.Store.Tail(ctx, workspace, after, limit)
	l.mu.Lock()
	mutate := l.tailMutate
	l.mu.Unlock()
	if err == nil && mutate != nil {
		events = mutate(events)
	}
	return events, err
}

func (l *faultLog) JobIndexRow(ctx context.Context, workspace string, stream eventlog.StreamID) (jobindex.Row, bool, error) {
	l.mu.Lock()
	hook := l.rowErr
	l.mu.Unlock()
	if hook != nil {
		if err := hook(stream); err != nil {
			return jobindex.Row{}, false, err
		}
	}
	return l.Store.JobIndexRow(ctx, workspace, stream)
}

func (l *faultLog) ReadGeneration(ctx context.Context, workspace string, stream eventlog.StreamID, version eventlog.Version) ([]eventlog.Event, error) {
	l.mu.Lock()
	hook, empty := l.genErr, l.genEmpty
	l.mu.Unlock()
	if hook != nil {
		if err := hook(stream); err != nil {
			return nil, err
		}
	}
	if empty {
		return nil, nil
	}
	return l.Store.ReadGeneration(ctx, workspace, stream, version)
}

func (l *faultLog) RepairJobIndex(ctx context.Context, workspace string) (int, error) {
	l.mu.Lock()
	err := l.repairErr
	l.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return l.Store.RepairJobIndex(ctx, workspace)
}

func (l *faultLog) set(change func(l *faultLog)) {
	l.mu.Lock()
	change(l)
	l.mu.Unlock()
}

// streamFault is a driver-like error whose text holds the stream.
func streamFault(stream eventlog.StreamID) error {
	return fmt.Errorf("driver failed for %s", stream)
}

// streamConflict is a version conflict whose text holds the stream.
func streamConflict(stream eventlog.StreamID) error {
	return &eventlog.VersionConflictError{Workspace: "ws", Stream: stream, Expected: 1, Actual: 2}
}

// capture keeps the runtime's log lines. It never prints them.
type capture struct {
	mu    sync.Mutex
	lines []string
}

func (c *capture) logf(format string, args ...any) {
	c.mu.Lock()
	c.lines = append(c.lines, fmt.Sprintf(format, args...))
	c.mu.Unlock()
}

func (c *capture) take() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.lines
	c.lines = nil
	return out
}

// diagHarness is a runtime whose methods a test calls directly, with no loop
// running, so each site runs once and in order.
type diagHarness struct {
	log  *faultLog
	rt   *Runtime
	ws   *workspace
	logs *capture
}

func newDiagHarness(t *testing.T, rescueAfter time.Duration, discarded func(context.Context, queue.Job, string) error) *diagHarness {
	t.Helper()
	h := &diagHarness{log: newFaultLog(), logs: &capture{}}
	h.rt = NewRuntime(h.log, Options{Workspaces: []string{"ws"}, WorkerID: "test", Logf: h.logs.logf, RescueStuckAfter: rescueAfter})
	for _, kind := range []string{hiddenKind, visibleKind} {
		h.rt.Register(queue.Registration{
			Kind: kind, Handle: func(context.Context, queue.Job) error { return nil },
			RetryDelay: func(int) time.Duration { return time.Second }, Discarded: discarded,
			HideKeyInLogs: kind == hiddenKind,
		})
	}
	h.rt.loopCtx, h.rt.runCtx = context.Background(), context.Background()
	h.ws = h.rt.spaces["ws"]
	return h
}

// seed enqueues one job and, when claimedAt is set, appends a claim by a dead
// worker; it returns the folded job.
func (h *diagHarness) seed(t *testing.T, kind, key string, maxAttempts int, claimedAt time.Time) Job {
	t.Helper()
	ctx := context.Background()
	if inserted, err := Enqueue(ctx, h.log.Store, "ws", kind, key, demoArgs{}, maxAttempts, time.Now().UTC()); err != nil || !inserted {
		t.Fatalf("seed enqueue inserted=%t failed=%t", inserted, err != nil)
	}
	stream := StreamFor(kind, key)
	if !claimedAt.IsZero() {
		payload, _ := json.Marshal(claimedPayload{Attempt: 1, Worker: "dead", ClaimedAt: claimedAt})
		if _, err := h.log.Store.Append(ctx, "ws", stream, 1, []eventlog.NewEvent{{Kind: KindClaimed, ActorID: "dead", ActorRole: "system", Payload: payload, At: claimedAt}}); err != nil {
			t.Fatal("seed claim failed")
		}
	}
	job, err := Load(ctx, h.log.Store, "ws", stream)
	if err != nil {
		t.Fatal("seed load failed")
	}
	h.rt.mu.Lock()
	copied := job
	h.ws.jobs[stream] = &copied
	h.rt.mu.Unlock()
	return job
}

// leaks reports whether text holds the key in any form, the raw stream, or
// the raw job ID.
func leaks(text string, job Job) bool {
	return strings.Contains(text, keyMarker) || strings.Contains(text, string(job.Stream)) || strings.Contains(text, job.ID())
}

// checkLines checks that exactly want lines start with prefix, that none
// leaks, and that each such line carries a label.
func checkLines(t *testing.T, label string, lines []string, job Job, prefix string, want int, pattern *regexp.Regexp) {
	t.Helper()
	got := 0
	for _, line := range lines {
		if leaks(line, job) {
			t.Fatalf("%s: a log line holds the key, stream, or job ID", label)
		}
		if strings.HasPrefix(line, prefix) {
			got++
			if !pattern.MatchString(line) {
				t.Fatalf("%s: a log line lacks the key-free label", label)
			}
		}
	}
	if got != want {
		t.Fatalf("%s: lines with the expected prefix=%d, want %d", label, got, want)
	}
}

// checkError checks a protected error: safe text with the operation and the
// label, and the cause still reachable through errors.Is.
func checkError(t *testing.T, label string, err error, job Job, operation string, pattern *regexp.Regexp, cause error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: no error", label)
	}
	text := err.Error()
	if leaks(text, job) {
		t.Fatalf("%s: the error text holds the key, stream, or job ID", label)
	}
	if !strings.Contains(text, operation) || !pattern.MatchString(text) {
		t.Fatalf("%s: the error text lacks the operation or the label", label)
	}
	if cause != nil && !errors.Is(err, cause) {
		t.Fatalf("%s: the cause is not reachable", label)
	}
	// The poll and alarm loops log rescue and tail errors with these formats.
	for _, format := range []string{"logqueue: workspace %s: tail: %v", "logqueue: workspace %s: rescue: %v", "logqueue: workspace %s: %v"} {
		if leaks(fmt.Sprintf(format, "ws", err), job) {
			t.Fatalf("%s: a loop log line holds the key", label)
		}
	}
}

func TestProtectedJobClaimAndOutcomeLogs(t *testing.T) {
	t.Run("failed claim write", func(t *testing.T) {
		h := newDiagHarness(t, 0, nil)
		job := h.seed(t, hiddenKind, hiddenKey, 3, time.Time{})
		h.log.set(func(l *faultLog) {
			l.appendErr = func(stream eventlog.StreamID, kind string) error {
				if kind == KindClaimed {
					return streamFault(stream)
				}
				return nil
			}
		})
		h.rt.run(h.ws, hiddenKind, job)
		checkLines(t, "claim", h.logs.take(), job, "logqueue: claim job/email_send:key-", 1, labelPattern)
	})

	t.Run("claim conflict stays silent", func(t *testing.T) {
		h := newDiagHarness(t, 0, nil)
		job := h.seed(t, hiddenKind, hiddenKey, 3, time.Time{})
		h.log.set(func(l *faultLog) {
			l.appendErr = func(stream eventlog.StreamID, kind string) error {
				if kind == KindClaimed {
					return streamConflict(stream)
				}
				return nil
			}
		})
		h.rt.run(h.ws, hiddenKind, job)
		if lines := h.logs.take(); len(lines) != 0 {
			t.Fatalf("a claim conflict wrote %d log lines", len(lines))
		}
	})

	t.Run("failed outcome write", func(t *testing.T) {
		h := newDiagHarness(t, 0, nil)
		job := h.seed(t, hiddenKind, hiddenKey, 3, time.Time{})
		h.log.set(func(l *faultLog) {
			l.appendErr = func(stream eventlog.StreamID, kind string) error {
				if kind == KindCompleted {
					return streamConflict(stream)
				}
				return nil
			}
		})
		h.rt.run(h.ws, hiddenKind, job)
		lines := h.logs.take()
		checkLines(t, "outcome", lines, job, "logqueue: record job.completed for job/email_send:key-", 1, labelPattern)
		if !strings.HasSuffix(lines[0], ": version conflict") {
			t.Fatal("outcome: the line lacks the version conflict class")
		}
	})
}

func TestProtectedJobRefreshAndTailLogs(t *testing.T) {
	t.Run("failed refresh", func(t *testing.T) {
		h := newDiagHarness(t, 0, nil)
		job := h.seed(t, hiddenKind, hiddenKey, 3, time.Time{})
		h.log.set(func(l *faultLog) {
			l.appendErr = func(stream eventlog.StreamID, kind string) error {
				if kind == KindClaimed {
					return streamConflict(stream)
				}
				return nil
			}
			l.rowErr = streamFault
		})
		h.rt.run(h.ws, hiddenKind, job)
		checkLines(t, "refresh", h.logs.take(), job, "logqueue: refresh job/email_send:key-", 1, streamLabelPattern)
	})

	t.Run("unknown stream load failure", func(t *testing.T) {
		h := newDiagHarness(t, 0, nil)
		job := h.seed(t, hiddenKind, hiddenKey, 3, time.Time{})
		// The tail starts after the enqueue, so the catch-up must load the
		// stream it does not know.
		payload, _ := json.Marshal(claimedPayload{Attempt: 1, Worker: "w", ClaimedAt: time.Now().UTC()})
		if _, err := h.log.Store.Append(context.Background(), "ws", job.Stream, job.Head, []eventlog.NewEvent{{Kind: KindClaimed, Payload: payload}}); err != nil {
			t.Fatal("append claim failed")
		}
		h.rt.mu.Lock()
		delete(h.ws.jobs, job.Stream)
		h.ws.loaded = true
		h.ws.position = job.EnqueuedAt
		h.rt.mu.Unlock()
		cause := errors.New("row read failed")
		h.log.set(func(l *faultLog) {
			l.rowErr = func(stream eventlog.StreamID) error { return fmt.Errorf("pglog: job index %s: %w", stream, cause) }
		})
		err := h.rt.catchUp(context.Background(), h.ws)
		checkError(t, "unknown stream", err, job, "load ", streamLabelPattern, cause)
	})

	t.Run("apply failure", func(t *testing.T) {
		h := newDiagHarness(t, 0, nil)
		job := h.seed(t, hiddenKind, hiddenKey, 3, time.Time{})
		h.rt.mu.Lock()
		h.ws.loaded = true
		h.ws.position = job.EnqueuedAt
		h.rt.mu.Unlock()
		payload, _ := json.Marshal(claimedPayload{Attempt: 1, Worker: "w", ClaimedAt: time.Now().UTC()})
		if _, err := h.log.Store.Append(context.Background(), "ws", job.Stream, job.Head, []eventlog.NewEvent{{Kind: KindClaimed, Payload: payload}}); err != nil {
			t.Fatal("append claim failed")
		}
		h.log.set(func(l *faultLog) {
			l.tailMutate = func(events []eventlog.Event) []eventlog.Event {
				for i := range events {
					if events[i].Stream == job.Stream && events[i].Kind == KindClaimed {
						events[i].Payload = json.RawMessage(`{"attempt":`)
					}
				}
				return events
			}
		})
		err := h.rt.catchUp(context.Background(), h.ws)
		checkError(t, "apply", err, job, "fold ", streamLabelPattern, nil)
	})
}

func TestProtectedJobRescueLogs(t *testing.T) {
	const threshold = time.Minute
	old := time.Now().UTC().Add(-time.Hour)
	ctx := context.Background()

	t.Run("rescue retry and terminal discard", func(t *testing.T) {
		for _, maxAttempts := range []int{3, 1} {
			h := newDiagHarness(t, threshold, nil)
			job := h.seed(t, hiddenKind, hiddenKey, maxAttempts, old)
			if err := h.rt.rescue(ctx, h.ws); err != nil {
				t.Fatalf("max=%d: rescue returned an error", maxAttempts)
			}
			checkLines(t, "rescued", h.logs.take(), job, "logqueue: rescued job/email_send:key-", 1, labelPattern)
		}
	})

	t.Run("discard handler success", func(t *testing.T) {
		h := newDiagHarness(t, threshold, func(context.Context, queue.Job, string) error { return nil })
		job := h.seed(t, hiddenKind, hiddenKey, 1, old)
		if err := h.rt.rescue(ctx, h.ws); err != nil {
			t.Fatal("rescue returned an error")
		}
		checkLines(t, "discarded", h.logs.take(), job, "logqueue: discarded job/email_send:key-", 1, labelPattern)
	})

	t.Run("moved on", func(t *testing.T) {
		h := newDiagHarness(t, threshold, func(context.Context, queue.Job, string) error { return nil })
		job := h.seed(t, hiddenKind, hiddenKey, 1, old)
		h.log.set(func(l *faultLog) {
			l.appendErr = func(stream eventlog.StreamID, kind string) error {
				if kind == KindClaimed {
					return streamConflict(stream)
				}
				return nil
			}
		})
		if err := h.rt.rescue(ctx, h.ws); err != nil {
			t.Fatal("rescue returned an error")
		}
		checkLines(t, "moved on", h.logs.take(), job, "logqueue: job/email_send:key-", 1, labelPattern)
	})

	t.Run("direct rescue append failure", func(t *testing.T) {
		for _, maxAttempts := range []int{3, 1} {
			h := newDiagHarness(t, threshold, nil)
			job := h.seed(t, hiddenKind, hiddenKey, maxAttempts, old)
			cause := errors.New("append failed")
			h.log.set(func(l *faultLog) {
				l.appendErr = func(stream eventlog.StreamID, kind string) error {
					if kind == KindRescued || kind == KindDiscarded {
						return fmt.Errorf("%s: %w", stream, cause)
					}
					return nil
				}
			})
			checkError(t, "rescue append", h.rt.rescue(ctx, h.ws), job, "rescue ", labelPattern, cause)
			checkLines(t, "rescue append", h.logs.take(), job, "logqueue: rescued", 0, labelPattern)
		}
	})

	discardCases := []struct {
		name      string
		operation string
		fail      string
		handler   bool
	}{
		{name: "discard claim failure", operation: "claim discard of ", fail: KindClaimed},
		{name: "discard handler failure", operation: "discard handler for ", handler: true},
		{name: "discard record failure", operation: "record discard of ", fail: KindDiscarded},
	}
	for _, tc := range discardCases {
		t.Run(tc.name, func(t *testing.T) {
			cause := errors.New("step failed")
			var job Job
			handler := func(_ context.Context, got queue.Job, _ string) error {
				if tc.handler {
					return fmt.Errorf("handler for %s: %w", got.ID, cause)
				}
				return nil
			}
			h := newDiagHarness(t, threshold, handler)
			job = h.seed(t, hiddenKind, hiddenKey, 1, old)
			if tc.fail != "" {
				h.log.set(func(l *faultLog) {
					l.appendErr = func(stream eventlog.StreamID, kind string) error {
						if kind == tc.fail {
							return fmt.Errorf("%s: %w", stream, cause)
						}
						return nil
					}
				})
			}
			checkError(t, tc.name, h.rt.rescue(ctx, h.ws), job, tc.operation, labelPattern, cause)
		})
	}

	t.Run("worker log after a failed last attempt", func(t *testing.T) {
		cause := errors.New("discard failed")
		h := newDiagHarness(t, threshold, func(_ context.Context, got queue.Job, _ string) error {
			return fmt.Errorf("handler for %s: %w", got.ID, cause)
		})
		h.rt.Register(queue.Registration{
			Kind: hiddenKind, HideKeyInLogs: true,
			Handle: func(_ context.Context, got queue.Job) error { return fmt.Errorf("handler for %s", got.ID) },
			Discarded: func(_ context.Context, got queue.Job, _ string) error {
				return fmt.Errorf("discard for %s: %w", got.ID, cause)
			},
		})
		job := h.seed(t, hiddenKind, hiddenKey, 1, time.Time{})
		h.rt.run(h.ws, hiddenKind, job)
		lines := h.logs.take()
		checkLines(t, "worker", lines, job, "logqueue: workspace ws: discard handler for job/email_send:key-", 1, labelPattern)
	})

	t.Run("mixed-kind joined error", func(t *testing.T) {
		h := newDiagHarness(t, threshold, nil)
		hidden := h.seed(t, hiddenKind, hiddenKey, 3, old)
		visible := h.seed(t, visibleKind, "task-1", 3, old)
		visibleErr := errors.New("visible append failed for " + string(visible.Stream))
		h.log.set(func(l *faultLog) {
			l.appendErr = func(stream eventlog.StreamID, kind string) error {
				if kind != KindRescued {
					return nil
				}
				if stream == visible.Stream {
					return visibleErr
				}
				return streamFault(stream)
			}
		})
		err := h.rt.rescue(ctx, h.ws)
		checkError(t, "joined", err, hidden, "rescue ", labelPattern, nil)
		if !strings.Contains(err.Error(), visibleErr.Error()) || !errors.Is(err, visibleErr) {
			t.Fatal("joined: the visible kind's cause text changed")
		}
	})
}

func TestProtectedJobStartupLogs(t *testing.T) {
	ctx := context.Background()
	t.Run("current generation load failure", func(t *testing.T) {
		h := newDiagHarness(t, 0, nil)
		job := h.seed(t, hiddenKind, hiddenKey, 3, time.Time{})
		h.rt.mu.Lock()
		delete(h.ws.jobs, job.Stream)
		h.rt.mu.Unlock()
		cause := errors.New("generation read failed")
		h.log.set(func(l *faultLog) {
			l.genErr = func(stream eventlog.StreamID) error { return fmt.Errorf("%s: %w", stream, cause) }
		})
		checkError(t, "generation", h.rt.catchUp(ctx, h.ws), job, "load ", streamLabelPattern, cause)
	})

	t.Run("row disagreement and whole-stream fallback", func(t *testing.T) {
		for _, fallbackFails := range []bool{false, true} {
			h := newDiagHarness(t, 0, nil)
			job := h.seed(t, hiddenKind, hiddenKey, 3, time.Time{})
			h.rt.mu.Lock()
			delete(h.ws.jobs, job.Stream)
			h.rt.mu.Unlock()
			cause := errors.New("stream read failed")
			h.log.set(func(l *faultLog) {
				l.genEmpty = true
				if fallbackFails {
					l.readErr = func(stream eventlog.StreamID) error { return fmt.Errorf("%s: %w", stream, cause) }
				}
			})
			err := h.rt.catchUp(ctx, h.ws)
			checkLines(t, "disagreement", h.logs.take(), job, "logqueue: workspace ws: job index row for job/email_send:key-", 1, streamLabelPattern)
			if fallbackFails {
				checkError(t, "fallback", err, job, "load ", streamLabelPattern, cause)
			} else if err != nil {
				t.Fatal("disagreement: the fallback load returned an error")
			}
		}
	})

	t.Run("per-stream repair failure", func(t *testing.T) {
		for _, kind := range []string{hiddenKind, visibleKind} {
			h := newDiagHarness(t, 0, nil)
			key := hiddenKey
			if kind == visibleKind {
				key = "task-1"
			}
			job := h.seed(t, kind, key, 3, time.Time{})
			h.rt.mu.Lock()
			delete(h.ws.jobs, job.Stream)
			h.rt.mu.Unlock()
			cause := errors.New("fold failed")
			original := fmt.Errorf("pglog: repair job index %s: %w", job.Stream, cause)
			h.log.set(func(l *faultLog) { l.repairErr = jobindex.WithRepairStream(job.Stream, original) })
			err := h.rt.catchUp(ctx, h.ws)
			if kind == hiddenKind {
				checkError(t, "repair", err, job, "repair job index: ", streamLabelPattern, cause)
				continue
			}
			var repair *jobindex.StreamRepairError
			if err == nil || err.Error() != "load job index: repair job index: "+original.Error() || !errors.Is(err, cause) || !errors.As(err, &repair) || repair.Stream != job.Stream {
				t.Fatal("repair: the visible kind's cause and text changed")
			}
		}
	})

	t.Run("repair context keeps the text", func(t *testing.T) {
		cause := errors.New("fold failed")
		err := jobindex.WithRepairStream("job/x:y", cause)
		if err.Error() != cause.Error() || !errors.Is(err, cause) || jobindex.WithRepairStream("job/x:y", nil) != nil {
			t.Fatal("repair context changed the error")
		}
	})
}

// TestUnprotectedJobLogsUnchanged: a kind without HideKeyInLogs keeps its
// original IDs, format strings, and error text byte for byte.
func TestUnprotectedJobLogsUnchanged(t *testing.T) {
	ctx := context.Background()
	old := time.Now().UTC().Add(-time.Hour)
	const key = "task-1"

	type result struct {
		lines []string
		err   error
	}
	cases := []struct {
		name string
		run  func(t *testing.T) (Job, result)
		want func(job Job, cause error) result
	}{
		{
			name: "failed claim write",
			run: func(t *testing.T) (Job, result) {
				h := newDiagHarness(t, 0, nil)
				job := h.seed(t, visibleKind, key, 3, time.Time{})
				h.log.set(func(l *faultLog) {
					l.appendErr = func(stream eventlog.StreamID, kind string) error {
						if kind == KindClaimed {
							return streamFault(stream)
						}
						return nil
					}
				})
				h.rt.run(h.ws, visibleKind, job)
				return job, result{lines: h.logs.take()}
			},
			want: func(job Job, _ error) result {
				return result{lines: []string{fmt.Sprintf("logqueue: claim %s: %v", job.ID(), streamFault(job.Stream))}}
			},
		},
		{
			name: "failed outcome write and failed refresh",
			run: func(t *testing.T) (Job, result) {
				h := newDiagHarness(t, 0, nil)
				job := h.seed(t, visibleKind, key, 3, time.Time{})
				h.log.set(func(l *faultLog) {
					l.appendErr = func(stream eventlog.StreamID, kind string) error {
						if kind == KindCompleted {
							return streamConflict(stream)
						}
						return nil
					}
				})
				h.rt.run(h.ws, visibleKind, job)
				h.log.set(func(l *faultLog) { l.rowErr = streamFault })
				h.rt.refresh(h.ws, job.Stream)
				return job, result{lines: h.logs.take()}
			},
			want: func(job Job, _ error) result {
				return result{lines: []string{
					fmt.Sprintf("logqueue: record %s for %s: %v", KindCompleted, job.ID(), streamConflict(job.Stream)),
					fmt.Sprintf("logqueue: refresh %s: %v", job.Stream, streamFault(job.Stream)),
				}}
			},
		},
		{
			name: "rescue lines",
			run: func(t *testing.T) (Job, result) {
				h := newDiagHarness(t, time.Minute, nil)
				job := h.seed(t, visibleKind, key, 3, old)
				if err := h.rt.rescue(ctx, h.ws); err != nil {
					t.Fatal("rescue returned an error")
				}
				return job, result{lines: h.logs.take()}
			},
			want: func(job Job, _ error) result {
				return result{lines: []string{fmt.Sprintf("logqueue: rescued %s attempt %d/%d as %s", job.ID(), 1, 3, KindRescued)}}
			},
		},
		{
			name: "discard record failure",
			run: func(t *testing.T) (Job, result) {
				h := newDiagHarness(t, time.Minute, func(context.Context, queue.Job, string) error { return nil })
				job := h.seed(t, visibleKind, key, 1, old)
				h.log.set(func(l *faultLog) {
					l.appendErr = func(stream eventlog.StreamID, kind string) error {
						if kind == KindDiscarded {
							return streamFault(stream)
						}
						return nil
					}
				})
				return job, result{err: h.rt.rescue(ctx, h.ws), lines: h.logs.take()}
			},
			want: func(job Job, _ error) result {
				claimed := job
				claimed.Attempt, claimed.Head = 2, job.Head+1
				return result{err: fmt.Errorf("record discard of %s: %w", claimed.ID(), streamFault(job.Stream))}
			},
		},
		{
			name: "moved on",
			run: func(t *testing.T) (Job, result) {
				h := newDiagHarness(t, time.Minute, func(context.Context, queue.Job, string) error { return nil })
				job := h.seed(t, visibleKind, key, 1, old)
				h.log.set(func(l *faultLog) {
					l.appendErr = func(stream eventlog.StreamID, kind string) error {
						if kind == KindClaimed {
							return streamConflict(stream)
						}
						return nil
					}
				})
				return job, result{err: h.rt.rescue(ctx, h.ws), lines: h.logs.take()}
			},
			want: func(job Job, _ error) result {
				return result{lines: []string{fmt.Sprintf("logqueue: %s moved on; another owner finishes its discard", job.ID())}}
			},
		},
		{
			name: "direct rescue append failure",
			run: func(t *testing.T) (Job, result) {
				h := newDiagHarness(t, time.Minute, nil)
				job := h.seed(t, visibleKind, key, 3, old)
				h.log.set(func(l *faultLog) {
					l.appendErr = func(stream eventlog.StreamID, kind string) error {
						if kind == KindRescued {
							return streamFault(stream)
						}
						return nil
					}
				})
				return job, result{err: h.rt.rescue(ctx, h.ws), lines: h.logs.take()}
			},
			want: func(job Job, _ error) result {
				return result{err: errors.Join(streamFault(job.Stream))}
			},
		},
		{
			name: "discard claim failure",
			run: func(t *testing.T) (Job, result) {
				h := newDiagHarness(t, time.Minute, func(context.Context, queue.Job, string) error { return nil })
				job := h.seed(t, visibleKind, key, 1, old)
				h.log.set(func(l *faultLog) {
					l.appendErr = func(stream eventlog.StreamID, kind string) error {
						if kind == KindClaimed {
							return streamFault(stream)
						}
						return nil
					}
				})
				return job, result{err: h.rt.rescue(ctx, h.ws), lines: h.logs.take()}
			},
			want: func(job Job, _ error) result {
				return result{err: fmt.Errorf("claim discard of %s: %w", job.ID(), streamFault(job.Stream))}
			},
		},
		{
			name: "discard handler failure",
			run: func(t *testing.T) (Job, result) {
				h := newDiagHarness(t, time.Minute, func(_ context.Context, got queue.Job, _ string) error {
					return fmt.Errorf("handler for %s", got.ID)
				})
				job := h.seed(t, visibleKind, key, 1, old)
				return job, result{err: h.rt.rescue(ctx, h.ws), lines: h.logs.take()}
			},
			want: func(job Job, _ error) result {
				claimed := job
				claimed.Attempt, claimed.Head = 2, job.Head+1
				return result{err: fmt.Errorf("discard handler for %s: %w", claimed.ID(), fmt.Errorf("handler for %s", claimed.ID()))}
			},
		},
		{
			name: "discarded line",
			run: func(t *testing.T) (Job, result) {
				h := newDiagHarness(t, time.Minute, func(context.Context, queue.Job, string) error { return nil })
				job := h.seed(t, visibleKind, key, 1, old)
				return job, result{err: h.rt.rescue(ctx, h.ws), lines: h.logs.take()}
			},
			want: func(job Job, _ error) result {
				claimed := job
				claimed.Attempt, claimed.Head = 2, job.Head+1
				return result{lines: []string{fmt.Sprintf("logqueue: discarded %s attempt %d/%d", claimed.ID(), 2, 1)}}
			},
		},
		{
			name: "fold failure",
			run: func(t *testing.T) (Job, result) {
				h := newDiagHarness(t, 0, nil)
				job := h.seed(t, visibleKind, key, 3, time.Time{})
				h.rt.mu.Lock()
				h.ws.loaded = true
				h.ws.position = job.EnqueuedAt
				h.rt.mu.Unlock()
				payload, _ := json.Marshal(claimedPayload{Attempt: 1, Worker: "w", ClaimedAt: time.Now().UTC()})
				if _, err := h.log.Store.Append(ctx, "ws", job.Stream, job.Head, []eventlog.NewEvent{{Kind: KindClaimed, Payload: payload}}); err != nil {
					t.Fatal("append claim failed")
				}
				h.log.set(func(l *faultLog) {
					l.tailMutate = func(events []eventlog.Event) []eventlog.Event {
						for i := range events {
							if events[i].Kind == KindClaimed {
								events[i].Payload = json.RawMessage(`{"attempt":`)
							}
						}
						return events
					}
				})
				return job, result{err: h.rt.catchUp(ctx, h.ws), lines: h.logs.take()}
			},
			want: func(job Job, _ error) result {
				fresh := NewJob("ws", job.Stream)
				err := fresh.Apply(eventlog.Event{Stream: job.Stream, Version: job.Head + 1, Kind: KindClaimed, Payload: json.RawMessage(`{"attempt":`)})
				return result{err: err}
			},
		},
		{
			name: "load failure",
			run: func(t *testing.T) (Job, result) {
				h := newDiagHarness(t, 0, nil)
				job := h.seed(t, visibleKind, key, 3, time.Time{})
				h.rt.mu.Lock()
				delete(h.ws.jobs, job.Stream)
				h.rt.mu.Unlock()
				h.log.set(func(l *faultLog) { l.genErr = streamFault })
				return job, result{err: h.rt.catchUp(ctx, h.ws), lines: h.logs.take()}
			},
			want: func(job Job, _ error) result {
				return result{err: fmt.Errorf("load job index: %w", fmt.Errorf("load %s: %w", job.Stream, streamFault(job.Stream)))}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job, got := tc.run(t)
			want := tc.want(job, nil)
			if len(got.lines) != len(want.lines) {
				t.Fatalf("lines=%d, want %d", len(got.lines), len(want.lines))
			}
			for i := range want.lines {
				if got.lines[i] != want.lines[i] {
					t.Fatalf("line %d differs from the original text", i)
				}
			}
			if (got.err == nil) != (want.err == nil) || (got.err != nil && got.err.Error() != want.err.Error()) {
				t.Fatal("the error text differs from the original text")
			}
		})
	}
}

func TestJobDiagnosticID(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	other := []byte("fedcba9876543210fedcba9876543210")
	stream := StreamFor(hiddenKind, hiddenKey)
	label := diagnosticStreamLabel(secret, nil, "ws", stream)
	if !streamLabelPattern.MatchString(label) || label != diagnosticStreamLabel(secret, nil, "ws", stream) {
		t.Fatal("the same process does not repeat the tag")
	}
	if strings.Contains(label, keyMarker) {
		t.Fatal("the label holds the key")
	}
	differs := []struct {
		name  string
		label string
	}{
		{"secret", diagnosticStreamLabel(other, nil, "ws", stream)},
		{"workspace", diagnosticStreamLabel(secret, nil, "ws2", stream)},
		{"key", diagnosticStreamLabel(secret, nil, "ws", StreamFor(hiddenKind, hiddenKey+"x"))},
	}
	for _, d := range differs {
		if d.label == label {
			t.Fatalf("a different %s gave the same tag", d.name)
		}
	}
	// Framing keeps workspace, kind, and key apart.
	if diagnosticTag(secret, nil, "ab", "c", "d") == diagnosticTag(secret, nil, "a", "bc", "d") {
		t.Fatal("the inputs are not framed")
	}
	if got := diagnosticStreamLabel(secret, errors.New("no entropy"), "ws", stream); got != "job/email_send:key-redacted" {
		t.Fatal("the fallback is not the fixed marker")
	}
	if got := diagnosticStreamLabel(nil, nil, "ws", stream); got != "job/email_send:key-redacted" {
		t.Fatal("an empty secret is not the fixed marker")
	}
	// The stream splits at the first separator; the key stays whole.
	if kind, key := streamKindKey(StreamFor(hiddenKind, "a:b:c")); kind != hiddenKind || key != "a:b:c" {
		t.Fatal("the stream split is wrong")
	}

	h := newDiagHarness(t, 0, nil)
	job := Job{Workspace: "ws", Stream: stream, Generation: 4}
	got := h.rt.logJobID(job)
	if !labelPattern.MatchString(got) || !strings.HasSuffix(got, "@4") || leaks(got, job) {
		t.Fatal("the job label lacks the generation or leaks")
	}
	if h.rt.logJobID(job) != got || !strings.HasPrefix(got, h.rt.logStreamID("ws", stream)) {
		t.Fatal("the process tag is not stable across lines")
	}
	visible := Job{Workspace: "ws", Stream: StreamFor(visibleKind, "task-1"), Generation: 2}
	if h.rt.logJobID(visible) != visible.ID() || h.rt.logStreamID("ws", visible.Stream) != string(visible.Stream) {
		t.Fatal("a visible kind's ID changed")
	}
	// A stream of an unregistered kind, or a non-job stream, keeps its text.
	if h.rt.logStreamID("ws", "task/x") != "task/x" || h.rt.logStreamID("ws", StreamFor("other", "k")) != string(StreamFor("other", "k")) {
		t.Fatal("an unregistered stream's ID changed")
	}
}

// entropyMarker sits in every injected entropy failure, so any copy of the
// failure text in a log line or an error shows.
const entropyMarker = "ENTROPYFAIL"

// failingEntropy reads n bytes, then fails with err.
type failingEntropy struct {
	n   int
	err error
}

func (f *failingEntropy) Read(b []byte) (int, error) {
	if f.n <= 0 {
		return 0, f.err
	}
	n := min(f.n, len(b))
	for i := range n {
		b[i] = 7
	}
	f.n -= n
	return n, nil
}

func (f *failingEntropy) Close() error { return nil }

// TestJobDiagnosticSecretFailureUsesRedactedTag: when the runtime's own
// secret setup fails (the source does not open, a read fails, or a read comes
// up short), every protected line and error carries the fixed redacted tag.
// The setup runs once, the process keeps going, and neither the key nor the
// failure text reaches a diagnostic (approved plan version 3). The real
// source returns a full secret.
func TestJobDiagnosticSecretFailureUsesRedactedTag(t *testing.T) {
	failure := errors.New(entropyMarker + " " + hiddenKey)
	cases := []struct {
		name string
		open func() (io.ReadCloser, error)
	}{
		{name: "open fails", open: func() (io.ReadCloser, error) { return nil, failure }},
		{name: "read fails", open: func() (io.ReadCloser, error) { return &failingEntropy{n: 0, err: failure}, nil }},
		{name: "short read", open: func() (io.ReadCloser, error) { return &failingEntropy{n: 5, err: io.EOF}, nil }},
	}
	redacted := regexp.MustCompile(`job/email_send:key-redacted@[0-9]+`)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opens := 0
			h := newDiagHarness(t, time.Minute, nil)
			h.rt.diagnostics = &diagnosticSecrets{open: func() (io.ReadCloser, error) {
				opens++
				return tc.open()
			}}
			clean := func(text string) bool { return !strings.Contains(text, entropyMarker) }

			// A failed claim write logs through the runtime's claim line.
			job := h.seed(t, hiddenKind, hiddenKey, 3, time.Time{})
			h.log.set(func(l *faultLog) {
				l.appendErr = func(stream eventlog.StreamID, kind string) error {
					if kind == KindClaimed {
						return streamFault(stream)
					}
					return nil
				}
			})
			h.rt.run(h.ws, hiddenKind, job)
			lines := h.logs.take()
			checkLines(t, "claim", lines, job, "logqueue: claim job/email_send:key-redacted@", 1, redacted)
			for _, line := range lines {
				if !clean(line) {
					t.Fatal("claim: a log line holds the setup failure")
				}
			}

			// A failed rescue append returns a protected error with the tag.
			stuck := h.seed(t, hiddenKind, hiddenKey+"2", 3, time.Now().UTC().Add(-time.Hour))
			h.log.set(func(l *faultLog) {
				l.appendErr = func(stream eventlog.StreamID, kind string) error {
					if kind == KindRescued {
						return streamFault(stream)
					}
					return nil
				}
			})
			err := h.rt.rescue(context.Background(), h.ws)
			checkError(t, "rescue", err, stuck, "rescue ", redacted, nil)
			if !clean(err.Error()) {
				t.Fatal("rescue: the error holds the setup failure")
			}
			if got := h.rt.logStreamID("ws", job.Stream); got != "job/email_send:key-redacted" || !clean(got) {
				t.Fatal("stream label: not the fixed redacted marker")
			}
			if opens != 1 {
				t.Fatalf("secret setup ran %d times, want 1", opens)
			}
			// A kind without the flag keeps its original ID.
			visible := Job{Workspace: "ws", Stream: StreamFor(visibleKind, "task-1"), Generation: 1}
			if h.rt.logJobID(visible) != visible.ID() {
				t.Fatal("a visible kind's ID changed")
			}
		})
	}

	t.Run("process source", func(t *testing.T) {
		secret, err := processDiagnosticSecrets.get()
		if err != nil || len(secret) != diagnosticSecretSize {
			t.Fatalf("process secret ok=%t length=%d", err == nil, len(secret))
		}
		h := newDiagHarness(t, 0, nil)
		if h.rt.diagnostics != processDiagnosticSecrets {
			t.Fatal("a runtime does not use the process secret")
		}
		job := Job{Workspace: "ws", Stream: StreamFor(hiddenKind, hiddenKey), Generation: 1}
		if got := h.rt.logJobID(job); strings.Contains(got, redactedTag) || !labelPattern.MatchString(got) {
			t.Fatal("the process source did not make a tag")
		}
	})
}
