package github

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const monitoredCheckRun = `{"action":"completed","check_run":{"head_sha":"h","conclusion":"success","check_suite":{"head_branch":"main"}},"repository":{"full_name":"acme/app"}}`

// checkHalves records the calls of merge readiness and of the monitor for the
// check reports of one applier.
type checkHalves struct {
	mu                 sync.Mutex
	readiness, monitor int
	readyErr, readErr  func(call int) error
}

func (h *checkHalves) install(a *WebhookApplier) {
	half := func(calls *int, failure *func(int) error) func(context.Context, string, string, []string) error {
		return func(context.Context, string, string, []string) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			*calls++
			if *failure == nil {
				return nil
			}
			return (*failure)(*calls)
		}
	}
	a.Handlers = WebhookHandlers{Checks: half(&h.readiness, &h.readyErr), ChecksMonitor: half(&h.monitor, &h.readErr)}
}

// A check report ends once, whatever its two halves do: a delivery that failed
// for good in one half or in both writes one error line that names each
// failure, and is forgotten once. A half that succeeded is not repeated for
// the other. A delivery that an archive ended stays recorded.
func TestCheckDisposition(t *testing.T) {
	readyFailure, readFailure := errors.New("readiness unavailable"), errors.New("read unavailable")
	always := func(err error) func(int) error { return func(int) error { return err } }
	once := func(err error) func(int) error {
		return func(call int) error {
			if call == 1 {
				return err
			}
			return nil
		}
	}
	for _, test := range []struct {
		name               string
		ready, read        func(int) error
		readiness, monitor int
		named              []error
		forgotten          bool
	}{
		{name: "both succeed", readiness: 1, monitor: 1},
		{name: "readiness recovers", ready: once(readyFailure), readiness: 2, monitor: 1},
		{name: "monitor recovers", read: once(readFailure), readiness: 1, monitor: 2},
		{name: "readiness fails", ready: always(readyFailure), readiness: 3, monitor: 1, named: []error{readyFailure}, forgotten: true},
		{name: "monitor fails", read: always(readFailure), readiness: 1, monitor: 3, named: []error{readFailure}, forgotten: true},
		{name: "both fail", ready: always(readyFailure), read: always(readFailure), readiness: 3, monitor: 3, named: []error{readyFailure, readFailure}, forgotten: true},
		{name: "monitor used up its own retries", read: always(RetriesSpent(readFailure)), readiness: 1, monitor: 1, named: []error{readFailure}, forgotten: true},
		{name: "archive ends the monitor", read: always(&RequestRefusedError{}), readiness: 1, monitor: 1},
		{name: "archive ends the monitor of a failed readiness", ready: always(readyFailure), read: always(&RequestRefusedError{}), readiness: 3, monitor: 1, named: []error{readyFailure}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newApplierFixture(nil)
			halves := &checkHalves{readyErr: test.ready, readErr: test.read}
			halves.install(f.applier)
			f.applier.Submit(WebhookDelivery{Workspace: "demo", ID: "check", Event: "check_run", Body: []byte(monitoredCheckRun)})
			f.applier.Wait()
			if halves.readiness != test.readiness || halves.monitor != test.monitor {
				t.Fatalf("readiness calls=%d monitor calls=%d, want %d and %d", halves.readiness, halves.monitor, test.readiness, test.monitor)
			}
			var forgotten []string
			if test.forgotten {
				forgotten = []string{"demo/check"}
			}
			if !slices.Equal(f.forgotten, forgotten) {
				t.Fatalf("forgotten=%v want %v", f.forgotten, forgotten)
			}
			if lines := min(len(test.named), 1); len(f.lines) != lines {
				t.Fatalf("lines=%v want %d", f.lines, lines)
			}
			for _, failure := range test.named {
				if !strings.Contains(f.lines[0], failure.Error()) || !strings.Contains(f.lines[0], "delivery=check event=check_run attempts=3") {
					t.Fatalf("line=%q does not name %q", f.lines[0], failure)
				}
			}
			if !reflect.DeepEqual(f.bound, []string{"demo"}) || !reflect.DeepEqual(f.delivered, []string{"demo"}) {
				t.Fatalf("bound=%v delivered=%v, want one of each", f.bound, f.delivered)
			}
		})
	}

	t.Run("malformed", func(t *testing.T) {
		f := newApplierFixture(nil)
		halves := &checkHalves{}
		halves.install(f.applier)
		f.applier.Submit(WebhookDelivery{Workspace: "demo", ID: "bad", Event: "status", Body: []byte("{")})
		f.applier.Submit(WebhookDelivery{Workspace: "demo", ID: "started", Event: "check_run", Body: []byte(strings.Replace(monitoredCheckRun, "completed", "created", 1))})
		f.applier.Wait()
		if halves.readiness+halves.monitor != 0 || len(f.lines) != 1 || !strings.Contains(f.lines[0], "delivery=bad event=status") || len(f.forgotten) != 0 {
			t.Fatalf("calls=%d lines=%v forgotten=%v, want one line for the malformed report alone", halves.readiness+halves.monitor, f.lines, f.forgotten)
		}
	})

	t.Run("server stops", func(t *testing.T) {
		f := newApplierFixture(nil)
		ctx, cancel := context.WithCancel(t.Context())
		f.applier.ctx = ctx
		waiting := make(chan struct{})
		f.applier.Handlers = WebhookHandlers{Checks: func(context.Context, string, string, []string) error { return nil },
			ChecksMonitor: func(ctx context.Context, _, _ string, _ []string) error {
				close(waiting)
				<-ctx.Done()
				return ctx.Err()
			}}
		f.applier.Submit(WebhookDelivery{Workspace: "demo", ID: "check", Event: "check_run", Body: []byte(monitoredCheckRun)})
		<-waiting
		cancel()
		f.applier.Wait()
		if len(f.lines) != 0 || len(f.forgotten) != 0 || len(f.sleeps) != 0 {
			t.Fatalf("lines=%v forgotten=%v sleeps=%v, want a recorded delivery", f.lines, f.forgotten, f.sleeps)
		}
	})
}

// A report tells its handlers that its own check failed, for a check run and a
// check suite alike. No other conclusion and no status does.
func TestFailedCheckReported(t *testing.T) {
	for _, event := range []string{"check_run", "check_suite", "status"} {
		for _, conclusion := range []string{"failure", "timed_out", "success", "cancelled", "action_required", ""} {
			body := `{"action":"completed","conclusion":"` + conclusion + `","state":"` + conclusion + `","sha":"h","branches":[{"name":"main"}],"` + event + `":{"head_sha":"h","head_branch":"main","conclusion":"` + conclusion + `","check_suite":{"head_branch":"main"}},"repository":{"full_name":"acme/app"}}`
			action, err := parseWebhook(event, []byte(body))
			if err != nil || action == nil {
				t.Fatalf("%s %s: action=%t err=%v", event, conclusion, action != nil, err)
			}
			calls, failed := 0, false
			if err = action(t.Context(), WebhookHandlers{Checks: func(ctx context.Context, _, sha string, branches []string) error {
				calls++
				failed = FailedCheckReported(ctx)
				if sha != "h" || !slices.Equal(branches, []string{"main"}) {
					t.Errorf("%s: sha=%s branches=%v", event, sha, branches)
				}
				return nil
			}}); err != nil || calls != 1 {
				t.Fatalf("%s %s: calls=%d err=%v", event, conclusion, calls, err)
			}
			if want := event != "status" && (conclusion == "failure" || conclusion == "timed_out"); failed != want {
				t.Errorf("%s %q reported failed=%t want %t", event, conclusion, failed, want)
			}
		}
	}
	if FailedCheckReported(t.Context()) {
		t.Error("a context of no report says that a check failed")
	}
}

// A report for the monitor waits without a slot, so any number of them leaves
// every slot to the other deliveries.
func TestCheckMonitorHoldsNoSlot(t *testing.T) {
	f := newApplierFixture(nil)
	f.applier.slots = make(chan struct{}, 1)
	release, entered := make(chan struct{}), make(chan struct{}, 3)
	pushed := make(chan struct{})
	f.applier.Handlers = WebhookHandlers{
		Checks: func(context.Context, string, string, []string) error { return nil },
		ChecksMonitor: func(context.Context, string, string, []string) error {
			entered <- struct{}{}
			<-release
			return nil
		},
		Push: func(context.Context, string, string) error { close(pushed); return nil },
	}
	for _, id := range []string{"one", "two", "three"} {
		f.applier.Submit(WebhookDelivery{Workspace: "demo", ID: id, Event: "check_run", Body: []byte(monitoredCheckRun)})
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatalf("report %s did not reach the monitor while the earlier reports wait", id)
		}
	}
	f.applier.Submit(pushDelivery)
	select {
	case <-pushed:
	case <-time.After(5 * time.Second):
		t.Error("a push waited for a slot behind reports that wait for the monitor")
	}
	close(release)
	f.applier.Wait()
}
