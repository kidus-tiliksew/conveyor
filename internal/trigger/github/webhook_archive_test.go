package github

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// webhookState is the stored state of the workspace "demo". Every other one is
// live.
type webhookState struct {
	mu         sync.Mutex
	archived   bool
	restores   int
	unreadable bool
}

type webhookRunKey struct{}

func (s *webhookState) archive() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.archived = true
}

func (s *webhookState) restore() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.archived = false
	s.restores++
}

func (s *webhookState) none() {}

func (s *webhookState) unread(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unreadable = on
}

func (s *webhookState) read(workspace string) (restores int, open bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case workspace != "demo":
		return 0, true, nil
	case s.unreadable:
		return s.restores, false, errors.New("state unavailable")
	}
	return s.restores, !s.archived, nil
}

func (s *webhookState) accept(ctx context.Context, workspace string) (context.Context, bool, error) {
	restores, open, err := s.read(workspace)
	return context.WithValue(ctx, webhookRunKey{}, restores), open, err
}

func (s *webhookState) open(ctx context.Context, workspace string) (bool, error) {
	restores, open, err := s.read(workspace)
	return open && ctx.Value(webhookRunKey{}) == restores, err
}

func (f *applierFixture) archives(state *webhookState) {
	f.applier.Accept, f.applier.Open = state.accept, state.open
}

// A delivery that was accepted before an archive reaches no handler after it:
// not when it waited for a free slot, not when it waited for its retry, and not
// after a restore that came before the wait ended. It stays recorded. A
// delivery of another workspace still applies, and so does a new submission of
// the same delivery after the restore.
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
			var state webhookState
			f := newApplierFixture(nil)
			// The fixture has started the applier, so its one slot is set here.
			f.applier.slots = make(chan struct{}, 1)
			f.archives(&state)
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
			state.archive()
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
			state.restore()
			f.applier.Submit(delivery)
			f.applier.Wait()
			if len(f.recorder.calls) != 3 {
				t.Fatalf("calls=%v, want one more from the other workspace and one after the restore", f.recorder.calls)
			}

			// The whole archive and restore pass while the delivery waits.
			f.applier.slots <- struct{}{}
			f.applier.Submit(delivery)
			state.archive()
			state.restore()
			<-f.applier.slots
			f.applier.Wait()
			if len(f.recorder.calls) != 3 || len(f.forgotten) != 0 || len(f.sleeps) != 0 || len(f.lines) != 0 {
				t.Fatalf("a %s delivery from before the archive reached its handler after the restore: calls=%v forgotten=%v sleeps=%v lines=%v", event, f.recorder.calls, f.forgotten, f.sleeps, f.lines)
			}
			f.applier.Submit(delivery)
			f.applier.Wait()
			if len(f.recorder.calls) != 4 {
				t.Fatalf("calls=%v, want the delivery that came again after the restore", f.recorder.calls)
			}
		})
	}

	t.Run("retry", func(t *testing.T) {
		for name, during := range map[string]func(*webhookState){
			"live":                (*webhookState).none,
			"archive":             (*webhookState).archive,
			"archive and restore": func(state *webhookState) { state.archive(); state.restore() },
		} {
			var state webhookState
			f := newApplierFixture(nil)
			f.archives(&state)
			f.recorder.err = []error{errors.New("first attempt"), nil}
			f.applier.Sleep = func(context.Context, time.Duration) error {
				during(&state)
				return nil
			}
			f.applier.Submit(pushDelivery)
			f.applier.Wait()
			want := 1
			if name == "live" {
				want = 2
			}
			if len(f.recorder.calls) != want || len(f.forgotten) != 0 || len(f.lines) != 0 {
				t.Fatalf("%s during the wait: calls=%v forgotten=%v lines=%v, want %d attempts", name, f.recorder.calls, f.forgotten, f.lines, want)
			}
		}
	})

	t.Run("unreadable state", func(t *testing.T) {
		var state webhookState
		state.unread(true)
		f := newApplierFixture(nil)
		f.archives(&state)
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
		g.archives(&state)
		g.applier.Sleep = func(context.Context, time.Duration) error {
			state.unread(false)
			return nil
		}
		g.applier.Submit(pushDelivery)
		g.applier.Wait()
		if len(g.recorder.calls) != 1 || len(g.lines) != 0 || len(g.forgotten) != 0 {
			t.Fatalf("calls=%s lines=%v forgotten=%v, want the delivery applied once", fmt.Sprint(g.recorder.calls), g.lines, g.forgotten)
		}
	})
}
