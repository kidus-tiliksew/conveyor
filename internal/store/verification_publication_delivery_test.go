package store

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func TestConvergeVerificationDelivery(t *testing.T) {
	now := time.Now().UTC()
	past := now.Add(-time.Minute)
	future := now.Add(time.Minute)
	allowed := VerificationDeliveryRule{Policy: config.DefaultRecoveryPolicy(), TaskState: core.TaskRunning}

	t.Run("stalePendingSupersedes", func(t *testing.T) {
		d := core.VerificationDelivery{ID: "old", Generation: 1, State: "pending"}
		next, enqueue, err := ConvergeVerificationDelivery(d, 2, allowed, now)
		if err != nil || enqueue || next.State != "superseded" {
			t.Fatalf("next=%+v enqueue=%t err=%v", next, enqueue, err)
		}
	})

	t.Run("staleRetryingSupersedes", func(t *testing.T) {
		d := core.VerificationDelivery{ID: "old", Generation: 1, State: "retrying"}
		next, enqueue, err := ConvergeVerificationDelivery(d, 3, allowed, now)
		if err != nil || enqueue || next.State != "superseded" {
			t.Fatalf("next=%+v enqueue=%t err=%v", next, enqueue, err)
		}
	})

	t.Run("latestPendingEnqueues", func(t *testing.T) {
		d := core.VerificationDelivery{ID: "cur", Generation: 2, State: "pending"}
		next, enqueue, err := ConvergeVerificationDelivery(d, 2, allowed, now)
		if err != nil || !enqueue || next.State != "pending" {
			t.Fatalf("next=%+v enqueue=%t err=%v", next, enqueue, err)
		}
	})

	t.Run("headMismatchClearsRetry", func(t *testing.T) {
		d := core.VerificationDelivery{ID: "mis", Generation: 1, State: "failed", ErrorClass: "head_mismatch", NextAttemptAt: &past}
		next, enqueue, err := ConvergeVerificationDelivery(d, 1, allowed, now)
		if err != nil || enqueue || next.NextAttemptAt != nil || next.State != "failed" {
			t.Fatalf("next=%+v enqueue=%t err=%v", next, enqueue, err)
		}
		next, enqueue, err = ConvergeVerificationDelivery(d, 2, allowed, now)
		if err != nil || enqueue || next.NextAttemptAt != nil {
			t.Fatalf("stale mismatch next=%+v enqueue=%t err=%v", next, enqueue, err)
		}
	})

	t.Run("forgeFailedRetriesWhenDue", func(t *testing.T) {
		d := core.VerificationDelivery{ID: "forge", Generation: 1, State: "failed", ErrorClass: "forge", NextAttemptAt: &past}
		next, enqueue, err := ConvergeVerificationDelivery(d, 1, allowed, now)
		if err != nil || !enqueue || next.State != "pending" {
			t.Fatalf("next=%+v enqueue=%t err=%v", next, enqueue, err)
		}
		d.NextAttemptAt = &future
		next, enqueue, err = ConvergeVerificationDelivery(d, 1, allowed, now)
		if err != nil || enqueue || next.State != "failed" {
			t.Fatalf("future retry next=%+v enqueue=%t err=%v", next, enqueue, err)
		}
	})
}

func TestFailDiscardedVerificationDelivery(t *testing.T) {
	now := time.Now().UTC()
	next, err := FailDiscardedVerificationDelivery(core.VerificationDelivery{ID: "p", State: "pending"}, now)
	if err != nil || next.State != "failed" || next.ErrorClass != "forge" || next.NextAttemptAt != nil {
		t.Fatalf("pending discarded=%+v err=%v", next, err)
	}
	if next.ErrorMessage == "exhausted" || next.ErrorMessage == "" {
		t.Fatalf("copied discard reason: %q", next.ErrorMessage)
	}
	next, err = FailDiscardedVerificationDelivery(core.VerificationDelivery{ID: "r", State: "retrying"}, now)
	if err != nil || next.State != "failed" || next.ErrorClass != "forge" {
		t.Fatalf("retrying discarded=%+v err=%v", next, err)
	}
	kept, err := FailDiscardedVerificationDelivery(core.VerificationDelivery{ID: "f", State: "failed", ErrorClass: "head_mismatch"}, now)
	if err != nil || kept.State != "failed" || kept.ErrorClass != "head_mismatch" {
		t.Fatalf("already failed=%+v err=%v", kept, err)
	}
}

func TestPrepareVerificationDeliverySupersedesAllPending(t *testing.T) {
	now := time.Now().UTC()
	head := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	vc := VerificationContext{ID: "ctx"}
	pub := VerificationPublication{ID: "src", ContextID: "ctx", Generation: 2, PullRequestNumber: 9, HeadSHA: head}
	rows := []VerificationRow{
		{Table: "verification_contexts", ID: "ctx", TaskID: "task", Body: verificationJSON(vc)},
		{Table: "verification_publications", ID: "src", TaskID: "task", ContextID: "ctx", Body: verificationJSON(pub)},
	}
	retryAt := now.Add(time.Minute)
	prior := []core.VerificationDelivery{
		{ID: "failed", WorkspaceID: "ws", TaskID: "task", ContextID: "ctx", SourcePublicationID: "failed", SourceGeneration: 1, Repository: "o/r", PullRequestNumber: 9, Generation: 1, State: "failed", ErrorClass: "forge", NextAttemptAt: &retryAt},
		{ID: "g0", WorkspaceID: "ws", TaskID: "task", ContextID: "ctx", SourcePublicationID: "older", SourceGeneration: 0, Repository: "o/r", PullRequestNumber: 9, Generation: 0, State: "pending"},
		{ID: "g1", WorkspaceID: "ws", TaskID: "task", ContextID: "ctx", SourcePublicationID: "mid", SourceGeneration: 1, Repository: "o/r", PullRequestNumber: 9, Generation: 1, State: "retrying"},
	}
	_, updates, err := PrepareVerificationDelivery("ws", "task", VerificationPR{Repository: "o/r", Number: 9, Head: head}, rows, prior, "src", now)
	if err != nil {
		t.Fatal(err)
	}
	var pending, superseded int
	for _, d := range updates {
		switch d.State {
		case "pending":
			pending++
			if d.Generation <= 1 {
				t.Fatalf("old generation left pending: %+v", d)
			}
		case "superseded":
			superseded++
			if d.NextAttemptAt != nil {
				t.Fatalf("superseded generation kept its retry time: %+v", d)
			}
		}
	}
	if pending != 1 || superseded < 3 {
		t.Fatalf("pending=%d superseded=%d updates=%d", pending, superseded, len(updates))
	}
}

// TestDeliveryAppAccess: a failed delivery whose App had no access names the
// workspace and the repository of its own row. The caller's text never counts,
// the mark follows only the auth class, and a refused save changes nothing.
func TestDeliveryAppAccess(t *testing.T) {
	const (
		named    = "workspace demo GitHub App is missing, revoked, suspended, or lacks access to repository acme/rocket; connect the GitHub App in workspace settings"
		plain    = "Workspace GitHub App access is unavailable."
		injected = "injected-provider-body ghs_injected-token"
	)
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	retryAt := now.Add(time.Minute)
	row := core.VerificationDelivery{WorkspaceID: "demo", Repository: "acme/rocket", TaskID: "task", ContextID: "context", SourcePublicationID: "source", ID: "delivery", IdempotencyKey: "delivery", Generation: 1, SourceGeneration: 1, PullRequestNumber: 7, State: "pending", TargetHead: "head", TargetDigest: "digest", CreatedAt: now, UpdatedAt: now}
	save := func(d core.VerificationDelivery, command string, change func(*core.VerificationDelivery)) core.VerificationDelivery {
		t.Helper()
		next := d
		if change != nil {
			change(&next)
		}
		got, err := AdvanceVerificationDelivery(d, command, next, now)
		if err != nil {
			t.Fatalf("%s: %v", command, err)
		}
		return got
	}
	failure := func(class string, permission bool) func(*core.VerificationDelivery) {
		return func(d *core.VerificationDelivery) {
			d.ErrorClass, d.AppPermission, d.ErrorMessage, d.NextAttemptAt = class, permission, injected, &retryAt
		}
	}
	require := func(label string, d core.VerificationDelivery, state, class string, permission bool, message string) {
		t.Helper()
		if d.State != state || d.ErrorClass != class || d.AppPermission != permission || d.ErrorMessage != message {
			t.Fatalf("%s: state=%s class=%q permission=%t message=%q, want %s %q %t %q", label, d.State, d.ErrorClass, d.AppPermission, d.ErrorMessage, state, class, permission, message)
		}
	}

	d := save(row, "attempt", nil)
	d = save(d, "retry_error", failure("auth", true))
	require("missing access", d, "retrying", "auth", true, named)
	// The failure stands while the next attempt runs.
	d = save(d, "attempt", func(d *core.VerificationDelivery) { d.ErrorMessage = injected })
	require("the next attempt", d, "retrying", "auth", true, named)

	// A refused save leaves the whole row, and the same row then takes a valid
	// one.
	for name, tc := range map[string]struct {
		change func(*core.VerificationDelivery)
		want   error
	}{
		"an unknown class":   {failure("forge_permission", true), ErrVerificationInvalid},
		"another repository": {func(d *core.VerificationDelivery) { failure("auth", true)(d); d.Repository = "acme/other" }, ErrVerificationConflict},
		"another workspace":  {func(d *core.VerificationDelivery) { failure("auth", true)(d); d.WorkspaceID = "other" }, ErrVerificationConflict},
	} {
		next := d
		tc.change(&next)
		got, err := AdvanceVerificationDelivery(d, "fail", next, now.Add(time.Hour))
		if !errors.Is(err, tc.want) || !reflect.DeepEqual(got, d) {
			t.Fatalf("%s: err=%v\n got %+v\nwant %+v", name, err, got, d)
		}
		require("after "+name, save(d, "fail", failure("auth", true)), "failed", "auth", true, named)
	}

	// Another failure to get a credential replaces the first and is told apart
	// by the mark alone.
	stopped := save(d, "fail", failure("auth", false))
	require("another auth failure", stopped, "failed", "auth", false, plain)
	for class, message := range map[string]string{
		"forge":             "GitHub publication could not be verified.",
		"head_mismatch":     "Pull request head differs from the publication target.",
		"readback_mismatch": "The managed verification region did not match on readback.",
	} {
		require(class+" with a mark", save(d, "fail", failure(class, true)), "failed", class, false, message)
	}
	published := save(d, "publish", func(d *core.VerificationDelivery) {
		d.ErrorClass, d.ObservedHead, d.ObservedDigest, d.NextAttemptAt = "", d.TargetHead, d.TargetDigest, nil
	})
	require("success", published, "published", "", false, "")
	discarded, err := FailDiscardedVerificationDelivery(d, now)
	if err != nil {
		t.Fatal(err)
	}
	require("a discarded job", discarded, "failed", "forge", false, "GitHub publication could not be verified.")

	// The failed event of a round carries what a reader needs to state the
	// failure as the row does, and only for missing App access.
	rule := func() (VerificationDeliveryRule, error) {
		return VerificationDeliveryRule{Policy: config.DefaultRecoveryPolicy(), TaskState: core.TaskParked}, nil
	}
	for name, tc := range map[string]struct {
		permission bool
		want       string
	}{"missing access": {true, named}, "another auth failure": {false, plain}} {
		next := d
		failure("auth", tc.permission)(&next)
		updated, event, err := SaveVerificationDelivery(d, "fail", next, rule, now)
		if err != nil || event == nil || updated.ErrorMessage != tc.want {
			t.Fatalf("%s: row %+v event %v err %v", name, updated, event, err)
		}
		var payload map[string]any
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		_, marked := payload["app_permission"]
		_, workspace := payload["workspace_id"]
		if payload["error_class"] != "auth" || payload["repository"] != "acme/rocket" || marked != tc.permission || workspace != tc.permission || tc.permission && (payload["app_permission"] != true || payload["workspace_id"] != "demo") || strings.Contains(string(event.Payload), "injected") {
			t.Fatalf("%s: payload %s", name, event.Payload)
		}
		if got := LatestForgeFailure([]core.Event{*event}); got == nil || got.Detail != updated.ErrorMessage {
			t.Fatalf("%s: the ledger states %+v, the row %q", name, got, updated.ErrorMessage)
		}
	}
}
