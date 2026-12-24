package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// webhookState is the stored state of the workspace "demo", which the request
// gate of a delivery asks.
type webhookState struct {
	mu         sync.Mutex
	archived   bool
	restores   int
	unreadable bool
}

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

// accept makes the delivery carry the run that the receiver reads for it now.
func (s *webhookState) accept(delivery WebhookDelivery) WebhookDelivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.restores
	delivery.Carry = func(ctx context.Context) context.Context {
		return WithRequestGate(ctx, func(context.Context) error {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.unreadable || s.archived || s.restores != run {
				return &RequestRefusedError{Unread: s.unreadable}
			}
			return nil
		})
	}
	return delivery
}

// A delivery that was accepted before an archive reaches no handler after it:
// not when it waited for a free slot, not when it waited for its retry, and not
// after a restore that came before the wait ended. It stays recorded. A
// delivery of another workspace still applies, and so does a delivery that the
// receiver takes after the restore.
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
			delivery := WebhookDelivery{Workspace: "demo", ID: "kept", Event: event, Body: []byte(body)}

			// The control: the same delivery reaches its handler while live.
			f.applier.Submit(state.accept(delivery))
			f.applier.Wait()
			if len(f.recorder.calls) != 1 || !slices.Equal(f.delivered, []string{"demo"}) {
				t.Fatalf("live: calls=%v delivered=%v, want one of each", f.recorder.calls, f.delivered)
			}

			// The only slot is taken, so the next delivery waits for it.
			f.applier.slots <- struct{}{}
			f.applier.Submit(state.accept(delivery))
			state.archive()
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
			f.applier.Submit(state.accept(delivery))
			f.applier.Wait()
			if len(f.recorder.calls) != 3 {
				t.Fatalf("calls=%v, want one more from the other workspace and one after the restore", f.recorder.calls)
			}

			// The whole archive and restore pass while the delivery waits.
			f.applier.slots <- struct{}{}
			f.applier.Submit(state.accept(delivery))
			state.archive()
			state.restore()
			<-f.applier.slots
			f.applier.Wait()
			if len(f.recorder.calls) != 3 || len(f.forgotten) != 0 || len(f.sleeps) != 0 || len(f.lines) != 0 {
				t.Fatalf("a %s delivery from before the archive reached its handler after the restore: calls=%v forgotten=%v sleeps=%v lines=%v", event, f.recorder.calls, f.forgotten, f.sleeps, f.lines)
			}
			f.applier.Submit(state.accept(delivery))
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
			f.recorder.err = []error{errors.New("first attempt"), nil}
			f.applier.Sleep = func(context.Context, time.Duration) error {
				during(&state)
				return nil
			}
			f.applier.Submit(state.accept(pushDelivery))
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
		f.applier.Submit(state.accept(pushDelivery))
		f.applier.Wait()
		if len(f.recorder.calls) != 0 || len(f.sleeps) != 2 || !slices.Equal(f.forgotten, []string{"demo/delivery-7"}) {
			t.Fatalf("calls=%v sleeps=%v forgotten=%v, want no handler, two retries, and a delivery that GitHub can send again", f.recorder.calls, f.sleeps, f.forgotten)
		}
		if len(f.lines) != 1 || !strings.Contains(f.lines[0], "the state of the workspace could not be read") {
			t.Fatalf("lines=%v, want one that names the state read", f.lines)
		}
		// The state becomes readable before the last attempt.
		g := newApplierFixture(nil)
		g.applier.Sleep = func(context.Context, time.Duration) error {
			state.unread(false)
			return nil
		}
		g.applier.Submit(state.accept(pushDelivery))
		g.applier.Wait()
		if len(g.recorder.calls) != 1 || len(g.lines) != 0 || len(g.forgotten) != 0 {
			t.Fatalf("calls=%s lines=%v forgotten=%v, want the delivery applied once", fmt.Sprint(g.recorder.calls), g.lines, g.forgotten)
		}
	})
}

// A redirect is a request of its own, so it asks the gate, too. Without a gate
// the client follows it as before.
func TestRequestGateRedirect(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.Path)
		if r.URL.Path == "/repos/old/name" {
			http.Redirect(w, r, "/repositories/7", http.StatusMovedPermanently)
			return
		}
		fmt.Fprint(w, `{}`)
	}))
	defer server.Close()
	run := newRESTRunner(server.Client(), server.URL, "token", "test")
	refusal := &RequestRefusedError{}
	for _, c := range []struct {
		name    string
		allowed int
		want    []string
	}{{"no gate", -1, []string{"/repos/old/name", "/repositories/7"}}, {"open", 2, []string{"/repos/old/name", "/repositories/7"}}, {"closed after the first request", 1, []string{"/repos/old/name"}}, {"closed", 0, nil}} {
		requests = nil
		ctx, asked := context.Background(), 0
		if c.allowed >= 0 {
			ctx = WithRequestGate(ctx, func(context.Context) error {
				if asked++; asked > c.allowed {
					return refusal
				}
				return nil
			})
		}
		_, err := run(ctx, "api", "repos/old/name")
		if refused := c.allowed == 0 || c.allowed == 1; !slices.Equal(requests, c.want) || (err != nil) != refused || refused && (RequestRefused(err) != refusal || ErrorCategory(err) != "") {
			t.Fatalf("%s: requests=%v err=%v, want %v and the refusal itself without a category", c.name, requests, err, c.want)
		}
	}
}

// A refused token or repository request is no failure of the App, so the
// refusal comes through the App client unchanged.
func TestRequestGateAppClient(t *testing.T) {
	refusal := &RequestRefusedError{Unread: true}
	client := &AppClient{HTTP: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("a refused request went out")
		return nil, errors.New("no request")
	})}}
	client.Runner = func(token, identity string) AppRunner {
		return newRESTRunner(client.HTTP, githubAPIBaseURL, token, identity)
	}
	ctx := WithRequestGate(context.Background(), func(context.Context) error { return refusal })
	if _, err := client.Repositories(ctx, "demo", "token"); err != error(refusal) {
		t.Fatalf("a refused repository list = %v, want the refusal", err)
	}
	if err := client.RequireRepository(ctx, "demo", "token", "acme/app"); err != error(refusal) {
		t.Fatalf("a refused repository check = %v, want the refusal", err)
	}
}
