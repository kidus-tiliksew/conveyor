package github

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The three stored states of a workspace that a delivery can read.
const (
	webhookLive int32 = iota
	webhookArchived
	webhookUnreadable
)

func webhookState(state *atomic.Int32) func(context.Context, string) (bool, error) {
	return func(_ context.Context, workspace string) (bool, error) {
		if workspace != "demo" {
			return true, nil
		}
		switch state.Load() {
		case webhookLive:
			return true, nil
		case webhookArchived:
			return false, nil
		}
		return false, errors.New("state unavailable")
	}
}

// A delivery that was accepted before an archive reaches no handler after it:
// not when it waited for a free slot, and not when it waited for its retry. It
// stays recorded. A delivery of another workspace still applies.
func TestArchivePendingWebhook(t *testing.T) {
	bodies := map[string]string{
		"pull_request":      `{"action":"closed","pull_request":{"number":7,"merged":true,"merge_commit_sha":"m","head":{"ref":"branch","sha":"h"},"base":{"ref":"main"}},"repository":{"full_name":"acme/app"}}`,
		"check_run":         `{"action":"completed","check_run":{"head_sha":"h","check_suite":{"head_branch":"main"}},"repository":{"full_name":"acme/app"}}`,
		"push":              `{"ref":"refs/heads/main","repository":{"full_name":"acme/app"}}`,
		"issues":            `{"action":"labeled","label":{"name":"` + ReadyLabel + `"},"issue":{"number":3,"title":"t","state":"open","labels":[{"name":"` + ReadyLabel + `"}]},"repository":{"full_name":"acme/app"}}`,
		"deployment_status": `{"deployment_status":{"state":"success","environment":"prod","created_at":"2026-12-24T10:00:00Z"},"deployment":{"sha":"5f3c2ab5f3c2ab5f3c2ab5f3c2ab5f3c2ab5f3c2"},"repository":{"full_name":"acme/app"}}`,
	}
	for event, body := range bodies {
		t.Run(event, func(t *testing.T) {
			var state atomic.Int32
			f := newApplierFixture(nil)
			f.applier.MaxConcurrent = 1
			f.applier.Open = webhookState(&state)
			delivery := WebhookDelivery{Workspace: "demo", ID: "kept", Event: event, Body: []byte(body)}

			// The control: the same delivery reaches its handler while live.
			f.applier.Submit(delivery)
			f.applier.Wait()
			if len(f.recorder.calls) != 1 || !slices.Equal(f.delivered, []string{"demo"}) {
				t.Fatalf("live: calls=%v delivered=%v, want one of each", f.recorder.calls, f.delivered)
			}

			// The only slot is taken, so the next delivery waits for it.
			f.applier.slots <- struct{}{}
			f.applier.Submit(delivery)
			state.Store(webhookArchived)
			f.applier.Submit(delivery)
			<-f.applier.slots
			f.applier.Wait()
			if len(f.recorder.calls) != 1 {
				t.Fatalf("the blocked %s delivery reached its handler after the archive: %v", event, f.recorder.calls)
			}
			if len(f.delivered) != 2 || len(f.forgotten) != 0 || len(f.sleeps) != 0 || len(f.lines) != 0 {
				t.Fatalf("delivered=%v forgotten=%v sleeps=%v lines=%v, want one more signal from before the archive and nothing else", f.delivered, f.forgotten, f.sleeps, f.lines)
			}

			other := delivery
			other.Workspace = "other"
			f.applier.Submit(other)
			f.applier.Wait()
			state.Store(webhookLive)
			f.applier.Submit(delivery)
			f.applier.Wait()
			if len(f.recorder.calls) != 3 {
				t.Fatalf("calls=%v, want one more from the other workspace and one after the restore", f.recorder.calls)
			}
		})
	}

	t.Run("retry", func(t *testing.T) {
		var state atomic.Int32
		f := newApplierFixture(nil)
		f.applier.Open = webhookState(&state)
		f.recorder.err = []error{errors.New("first attempt"), nil}
		f.applier.Sleep = func(context.Context, time.Duration) error {
			state.Store(webhookArchived)
			return nil
		}
		f.applier.Submit(pushDelivery)
		f.applier.Wait()
		if len(f.recorder.calls) != 1 || len(f.forgotten) != 0 || len(f.lines) != 0 {
			t.Fatalf("calls=%v forgotten=%v lines=%v, want the one attempt from before the archive", f.recorder.calls, f.forgotten, f.lines)
		}
	})

	t.Run("unreadable state", func(t *testing.T) {
		var state atomic.Int32
		state.Store(webhookUnreadable)
		f := newApplierFixture(nil)
		f.applier.Open = webhookState(&state)
		f.applier.Submit(pushDelivery)
		f.applier.Wait()
		if len(f.recorder.calls) != 0 || len(f.sleeps) != 2 || !slices.Equal(f.forgotten, []string{"demo/delivery-7"}) {
			t.Fatalf("calls=%v sleeps=%v forgotten=%v, want no handler, two retries, and a delivery that GitHub can send again", f.recorder.calls, f.sleeps, f.forgotten)
		}
		if len(f.lines) != 1 || !strings.Contains(f.lines[0], "read the workspace state") {
			t.Fatalf("lines=%v, want one that names the state read", f.lines)
		}
		// The state becomes readable before the last attempt.
		g := newApplierFixture(nil)
		state.Store(webhookUnreadable)
		g.applier.Open = webhookState(&state)
		g.applier.Sleep = func(context.Context, time.Duration) error {
			state.Store(webhookLive)
			return nil
		}
		g.applier.Submit(pushDelivery)
		g.applier.Wait()
		if len(g.recorder.calls) != 1 || len(g.lines) != 0 || len(g.forgotten) != 0 {
			t.Fatalf("calls=%s lines=%v forgotten=%v, want the delivery applied once", fmt.Sprint(g.recorder.calls), g.lines, g.forgotten)
		}
	})
}
