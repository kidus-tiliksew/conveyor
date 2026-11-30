package storetest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// runReplyLinks holds every backend to component-reply-links v1 invariants 2
// to 4 and 16: create, replace, two creates at once, revoke, a revoke with no
// link, the closed-crate refusal, the close of a crate, a close that races a
// create, workspace isolation, and both reads (feature-production-feedback-people PE-2;
// req-production-feedback AC-9.1, AC-9.6; req-security-boundaries AC-2.8).
// ReplyLinkStore is optional on store.Store and is not a Backend method set,
// so the suite reads it from the backend and fails when a backend lacks it. Each case starts from a fresh
// workspace.
func runReplyLinks(t *testing.T, factory Factory) {
	for _, c := range []struct {
		name string
		run  func(*testing.T, Fixture)
	}{
		{"Create", runReplyLinkCreate},
		{"CreateReplacesTheEarlierLink", runReplyLinkReplace},
		{"ConcurrentCreatesLeaveOneLink", runReplyLinkConcurrentCreates},
		{"Revoke", runReplyLinkRevoke},
		{"RevokeWithNoLinkRecordsNothing", runReplyLinkRevokeNone},
		{"ClosedAndMissingCrates", runReplyLinkRefusals},
		{"CloseRevokesAndReopenCreatesNone", runReplyLinkClose},
		{"CloseRacesCreate", runReplyLinkCloseRace},
		{"WorkspaceIsolation", runReplyLinkIsolation},
		{"ActorRequired", runReplyLinkActor},
	} {
		t.Run(c.name, func(t *testing.T) { c.run(t, factory.fresh(t, nil)) })
	}
}

func replyLinks(t *testing.T, x Fixture) store.ReplyLinkStore {
	t.Helper()
	links, ok := x.Backend.(store.ReplyLinkStore)
	if !ok {
		t.Fatalf("backend %T does not implement store.ReplyLinkStore", x.Backend)
	}
	return links
}

func replyLinkUser(x Fixture, name string) context.Context {
	return store.WithActor(x.Context, store.Actor{ID: "user:usr-" + name, Role: core.ActorUser})
}

func replyLinkCrate(t *testing.T, x Fixture) store.Crate {
	t.Helper()
	crate, err := x.Backend.CreateCrate(x.Context, store.CrateInput{Name: "Reply crate " + core.NewTaskID()})
	requireOK(t, err)
	return crate
}

// replyLinkEvents returns the bound workspace's reply-link events in order.
func replyLinkEvents(t *testing.T, x Fixture) []core.Event {
	t.Helper()
	events, err := x.WorkspaceEvents(x.Context, "crate.reply_link_")
	requireOK(t, err)
	return events
}

func decodeReplyLinkPayload(t *testing.T, event core.Event) (created store.ReplyLinkCreatedPayload, revoked store.ReplyLinkRevokedPayload) {
	t.Helper()
	switch event.Kind {
	case store.CrateReplyLinkCreatedEvent:
		requireOK(t, jsonUnmarshal(event.Payload, &created))
	case store.CrateReplyLinkRevokedEvent:
		requireOK(t, jsonUnmarshal(event.Payload, &revoked))
	default:
		t.Fatalf("event %s is not a reply-link event", event.Kind)
	}
	return created, revoked
}

// requireNoReplyLinkValue fails when raw holds the value, its secret, or its
// digest as bytes, base64, or hex. The secret is the part after the
// cv_reply_<link id>_ prefix, because base64url text can itself hold "_".
func requireNoReplyLinkValue(t *testing.T, what string, raw []byte, issued store.IssuedReplyLink) {
	t.Helper()
	secret := strings.TrimPrefix(issued.Value, store.ReplyLinkPrefix+issued.ID+"_")
	if secret == issued.Value || len(secret) < 40 {
		t.Fatalf("value %q has no secret after its link ID", issued.Value)
	}
	digest := store.ReplyLinkDigest(issued.Value)
	for _, needle := range [][]byte{[]byte(issued.Value), []byte(secret), digest, []byte(base64.StdEncoding.EncodeToString(digest)), []byte(hex.EncodeToString(digest))} {
		if bytes.Contains(raw, needle) {
			t.Fatalf("%s holds the link value, its secret, or its digest: %s", what, raw)
		}
	}
}

func requireReplyLinkRecord(t *testing.T, x Fixture, issued store.IssuedReplyLink, crateID string) store.ReplyLinkRecord {
	t.Helper()
	record, err := replyLinks(t, x).ReplyLinkByDigest(x.Context, store.ReplyLinkDigest(issued.Value))
	requireOK(t, err)
	if record.ID != issued.ID || record.Workspace != x.Workspace || record.CrateID != crateID || record.CreatedBy != issued.CreatedBy || !record.CreatedAt.Equal(issued.CreatedAt) {
		t.Fatalf("record by digest = %+v, issued %+v", record, issued)
	}
	return record
}

func runReplyLinkCreate(t *testing.T, x Fixture) {
	links := replyLinks(t, x)
	crate := replyLinkCrate(t, x)
	alice := replyLinkUser(x, "alice")
	if active, err := links.ActiveReplyLink(x.Context, crate.ID); err != nil || active != nil {
		t.Fatalf("a new crate's link = %+v err=%v, want none", active, err)
	}
	notices := x.Backend.Changes().Subscribe(x.Workspace, changes.Workspace)
	defer notices.Close()
	settle(notices)
	before := time.Now().Add(-time.Second)
	issued, err := links.CreateReplyLink(alice, "  "+crate.ID+"  ")
	requireOK(t, err)
	// reply_<16 characters>, and cv_reply_<link id>_<secret> with a secret of
	// 32 random bytes (component-reply-links Public surfaces, invariant 3).
	suffix := strings.TrimPrefix(issued.ID, "reply_")
	if suffix == issued.ID || len(suffix) != 16 {
		t.Fatalf("link ID %q is not reply_<16 characters>", issued.ID)
	}
	secret, ok := strings.CutPrefix(issued.Value, store.ReplyLinkPrefix+issued.ID+"_")
	if !ok {
		t.Fatalf("value %q is not cv_reply_<link id>_<secret>", issued.Value)
	}
	if raw, err := base64.RawURLEncoding.DecodeString(secret); err != nil || len(raw) != 32 {
		t.Fatalf("secret is %d bytes err=%v, want 32", len(raw), err)
	}
	if issued.CrateID != crate.ID || issued.CreatedBy != "user:usr-alice" || issued.CreatedAt.Before(before) || issued.Revoked != "" {
		t.Fatalf("issued link = %+v", issued)
	}
	select {
	case n := <-notices.C():
		if n.Kind != changes.Workspace || n.Workspace != x.Workspace {
			t.Fatalf("notice = %+v, want one workspace notice", n)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("creating a reply link raised no workspace notice")
	}
	active, err := links.ActiveReplyLink(x.Context, crate.ID)
	requireOK(t, err)
	if active == nil || *active != issued.ReplyLink {
		t.Fatalf("active link = %+v, want %+v", active, issued.ReplyLink)
	}
	// The read by digest finds the link, and the store holds the SHA-256 of
	// the value, never the value (invariant 3; req-security-boundaries
	// AC-2.8).
	record := requireReplyLinkRecord(t, x, issued, crate.ID)
	sum := sha256.Sum256([]byte(issued.Value))
	if !record.Active() || record.RevokedBy != "" || !bytes.Equal(record.Digest, sum[:]) {
		t.Fatalf("record = %+v, want an unrevoked link holding the SHA-256 of its value", record)
	}
	for _, unknown := range [][]byte{store.ReplyLinkDigest(issued.Value + "x"), nil, []byte(issued.Value)} {
		if _, err := links.ReplyLinkByDigest(x.Context, unknown); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("an unknown digest answered %v, want ErrNotFound", err)
		}
	}
	events := replyLinkEvents(t, x)
	if len(events) != 1 || events[0].Kind != store.CrateReplyLinkCreatedEvent || events[0].TaskID != "" || events[0].ActorID != "user:usr-alice" {
		t.Fatalf("events = %+v, want one crate.reply_link_created by alice", events)
	}
	created, _ := decodeReplyLinkPayload(t, events[0])
	if created != (store.ReplyLinkCreatedPayload{CrateID: crate.ID, LinkID: issued.ID}) {
		t.Fatalf("created payload = %+v", created)
	}
	requireNoReplyLinkValue(t, "the create event", events[0].Payload, issued)
}

func runReplyLinkReplace(t *testing.T, x Fixture) {
	links := replyLinks(t, x)
	crate := replyLinkCrate(t, x)
	first, err := links.CreateReplyLink(replyLinkUser(x, "alice"), crate.ID)
	requireOK(t, err)
	second, err := links.CreateReplyLink(replyLinkUser(x, "bob"), crate.ID)
	requireOK(t, err)
	if second.ID == first.ID || second.Value == first.Value || second.Revoked != first.ID {
		t.Fatalf("second link = %+v, first %+v", second, first)
	}
	old := requireReplyLinkRecord(t, x, first, crate.ID)
	if old.Active() || old.RevokedBy != "user:usr-bob" || old.RevokedAt == nil || !old.RevokedAt.Equal(second.CreatedAt) {
		t.Fatalf("replaced link = %+v, want revoked by bob at %v", old, second.CreatedAt)
	}
	if current := requireReplyLinkRecord(t, x, second, crate.ID); !current.Active() {
		t.Fatalf("new link = %+v, want unrevoked", current)
	}
	if active, err := links.ActiveReplyLink(x.Context, crate.ID); err != nil || active == nil || active.ID != second.ID {
		t.Fatalf("active link = %+v err=%v, want %s", active, err, second.ID)
	}
	events := replyLinkEvents(t, x)
	if len(events) != 2 || events[1].Kind != store.CrateReplyLinkCreatedEvent || events[1].ActorID != "user:usr-bob" {
		t.Fatalf("events = %+v, want two creates", events)
	}
	created, _ := decodeReplyLinkPayload(t, events[1])
	if created != (store.ReplyLinkCreatedPayload{CrateID: crate.ID, LinkID: second.ID, RevokedLink: first.ID}) {
		t.Fatalf("replacing payload = %+v", created)
	}
	for _, event := range events {
		requireNoReplyLinkValue(t, "a create event", event.Payload, first)
		requireNoReplyLinkValue(t, "a create event", event.Payload, second)
	}
}

func runReplyLinkConcurrentCreates(t *testing.T, x Fixture) {
	links := replyLinks(t, x)
	crate := replyLinkCrate(t, x)
	const writers = 2
	issued := make([]store.IssuedReplyLink, writers)
	errs := make([]error, writers)
	var wg sync.WaitGroup
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			issued[i], errs[i] = links.CreateReplyLink(x.Context, crate.ID)
		}()
	}
	wg.Wait()
	active := 0
	revoked := map[string]bool{}
	for i := range writers {
		// A SingleStore writer may ask the caller to send again when its
		// predecessor's row is not visible in time. That writer stores
		// nothing.
		if errors.Is(errs[i], store.ErrRetryable) {
			continue
		}
		requireOK(t, errs[i])
		if requireReplyLinkRecord(t, x, issued[i], crate.ID).Active() {
			active++
		}
		if issued[i].Revoked != "" {
			revoked[issued[i].Revoked] = true
		}
	}
	if active != 1 {
		t.Fatalf("%d unrevoked links after concurrent creates, want 1", active)
	}
	events := replyLinkEvents(t, x)
	if len(events) == 0 || len(revoked) != len(events)-1 {
		t.Fatalf("%d create events revoked %d links, want one revoke for each create after the first", len(events), len(revoked))
	}
}

func runReplyLinkRevoke(t *testing.T, x Fixture) {
	links := replyLinks(t, x)
	crate := replyLinkCrate(t, x)
	issued, err := links.CreateReplyLink(replyLinkUser(x, "alice"), crate.ID)
	requireOK(t, err)
	before := time.Now().Add(-time.Second)
	revoked, err := links.RevokeReplyLink(replyLinkUser(x, "bob"), crate.ID)
	if err != nil || revoked != issued.ID {
		t.Fatalf("revoke = %q err=%v, want %s", revoked, err, issued.ID)
	}
	record := requireReplyLinkRecord(t, x, issued, crate.ID)
	if record.Active() || record.RevokedBy != "user:usr-bob" || record.RevokedAt == nil || record.RevokedAt.Before(before) {
		t.Fatalf("revoked record = %+v, want revoked by bob", record)
	}
	if active, err := links.ActiveReplyLink(x.Context, crate.ID); err != nil || active != nil {
		t.Fatalf("active link after revoke = %+v err=%v, want none", active, err)
	}
	events := replyLinkEvents(t, x)
	if len(events) != 2 || events[1].Kind != store.CrateReplyLinkRevokedEvent || events[1].ActorID != "user:usr-bob" || events[1].TaskID != "" {
		t.Fatalf("events = %+v, want create then revoke by bob", events)
	}
	_, payload := decodeReplyLinkPayload(t, events[1])
	if payload != (store.ReplyLinkRevokedPayload{CrateID: crate.ID, LinkID: issued.ID}) {
		t.Fatalf("revoked payload = %+v", payload)
	}
	requireNoReplyLinkValue(t, "the revoke event", events[1].Payload, issued)
	// A revoked link stays revoked, and a later create stores a new one.
	again, err := links.CreateReplyLink(x.Context, crate.ID)
	requireOK(t, err)
	if again.Revoked != "" || requireReplyLinkRecord(t, x, issued, crate.ID).Active() {
		t.Fatalf("a create after a revoke = %+v revived or revoked the old link", again)
	}
}

func runReplyLinkRevokeNone(t *testing.T, x Fixture) {
	links := replyLinks(t, x)
	crate := replyLinkCrate(t, x)
	notices := x.Backend.Changes().Subscribe(x.Workspace, changes.Workspace)
	defer notices.Close()
	settle(notices)
	if revoked, err := links.RevokeReplyLink(x.Context, crate.ID); err != nil || revoked != "" {
		t.Fatalf("revoke with no link = %q err=%v, want nothing", revoked, err)
	}
	issued, err := links.CreateReplyLink(x.Context, crate.ID)
	requireOK(t, err)
	if revoked, err := links.RevokeReplyLink(x.Context, crate.ID); err != nil || revoked != issued.ID {
		t.Fatalf("revoke = %q err=%v", revoked, err)
	}
	settle(notices)
	if revoked, err := links.RevokeReplyLink(x.Context, crate.ID); err != nil || revoked != "" {
		t.Fatalf("a second revoke = %q err=%v, want nothing", revoked, err)
	}
	select {
	case n := <-notices.C():
		t.Fatalf("a revoke with no link raised %+v", n)
	case <-time.After(300 * time.Millisecond):
	}
	if events := replyLinkEvents(t, x); len(events) != 2 {
		t.Fatalf("events = %+v, want only the create and the one revoke", events)
	}
	if record := requireReplyLinkRecord(t, x, issued, crate.ID); record.Active() {
		t.Fatalf("record = %+v", record)
	}
}

func runReplyLinkRefusals(t *testing.T, x Fixture) {
	links := replyLinks(t, x)
	crate := replyLinkCrate(t, x)
	closed := store.CrateClosed
	_, err := x.Backend.UpdateCrate(x.Context, crate.ID, store.CratePatch{State: &closed})
	requireOK(t, err)
	_, err = links.CreateReplyLink(x.Context, crate.ID)
	var closedErr *store.CrateClosedError
	if !errors.As(err, &closedErr) || closedErr.ID != crate.ID {
		t.Fatalf("create on a closed crate = %v, want CrateClosedError", err)
	}
	if revoked, err := links.RevokeReplyLink(x.Context, crate.ID); err != nil || revoked != "" {
		t.Fatalf("revoke on a closed crate with no link = %q err=%v", revoked, err)
	}
	if active, err := links.ActiveReplyLink(x.Context, crate.ID); err != nil || active != nil {
		t.Fatalf("closed crate's link = %+v err=%v", active, err)
	}
	missing := "crate-000000-000000"
	_, err = links.CreateReplyLink(x.Context, missing)
	requireCrateNotFound(t, err, missing)
	_, err = links.RevokeReplyLink(x.Context, missing)
	requireCrateNotFound(t, err, missing)
	_, err = links.ActiveReplyLink(x.Context, missing)
	requireCrateNotFound(t, err, missing)
	if events := replyLinkEvents(t, x); len(events) != 0 {
		t.Fatalf("refused acts recorded %+v", events)
	}
}

func requireCrateNotFound(t *testing.T, err error, id string) {
	t.Helper()
	var notFound *store.CrateNotFoundError
	if !errors.As(err, &notFound) || notFound.ID != id {
		t.Fatalf("err = %v, want CrateNotFoundError for %s", err, id)
	}
}

func runReplyLinkClose(t *testing.T, x Fixture) {
	links := replyLinks(t, x)
	crate := replyLinkCrate(t, x)
	issued, err := links.CreateReplyLink(replyLinkUser(x, "alice"), crate.ID)
	requireOK(t, err)
	closed, open := store.CrateClosed, store.CrateOpen
	closedCrate, err := x.Backend.UpdateCrate(replyLinkUser(x, "carol"), crate.ID, store.CratePatch{State: &closed})
	requireOK(t, err)
	record := requireReplyLinkRecord(t, x, issued, crate.ID)
	if record.Active() || record.RevokedBy != "user:usr-carol" || record.RevokedAt == nil || closedCrate.ClosedAt == nil || !record.RevokedAt.Equal(*closedCrate.ClosedAt) {
		t.Fatalf("link after close = %+v, want revoked by carol at %v", record, closedCrate.ClosedAt)
	}
	// The revoke event follows the close event (component-reply-links
	// invariant 16; req-production-feedback AC-9.6).
	events := crateEvents(t, x)
	kinds := make([]string, len(events))
	for i, event := range events {
		kinds[i] = event.Kind
	}
	want := []string{store.CrateCreatedEvent, store.CrateReplyLinkCreatedEvent, store.CrateClosedEvent, store.CrateReplyLinkRevokedEvent}
	if strings.Join(kinds, " ") != strings.Join(want, " ") {
		t.Fatalf("crate events = %v, want %v", kinds, want)
	}
	if last := events[len(events)-1]; last.ActorID != "user:usr-carol" {
		t.Fatalf("revoke event actor = %s, want the closing user", last.ActorID)
	}
	// Reopening creates no link, and a later create stores a new one.
	_, err = x.Backend.UpdateCrate(x.Context, crate.ID, store.CratePatch{State: &open})
	requireOK(t, err)
	if active, err := links.ActiveReplyLink(x.Context, crate.ID); err != nil || active != nil {
		t.Fatalf("reopened crate's link = %+v err=%v, want none", active, err)
	}
	if requireReplyLinkRecord(t, x, issued, crate.ID).Active() {
		t.Fatal("reopening revived the revoked link")
	}
	again, err := links.CreateReplyLink(x.Context, crate.ID)
	requireOK(t, err)
	if again.Revoked != "" {
		t.Fatalf("a create after reopening revoked %s", again.Revoked)
	}
	// Closing a crate that has no link records only the close.
	other := replyLinkCrate(t, x)
	_, err = x.Backend.UpdateCrate(x.Context, other.ID, store.CratePatch{State: &closed})
	requireOK(t, err)
	count := 0
	for _, event := range replyLinkEvents(t, x) {
		created, revoked := decodeReplyLinkPayload(t, event)
		if created.CrateID == other.ID || revoked.CrateID == other.ID {
			count++
		}
	}
	if count != 0 {
		t.Fatalf("closing a crate with no link recorded %d reply-link events", count)
	}
}

// runReplyLinkCloseRace runs a crate close and a link create at the same time
// on fresh crates (component-reply-links invariants 2 and 4;
// req-production-feedback AC-9.6). Whatever order the backend gives them, a
// close that succeeds leaves no unrevoked link. A create ordered after the
// close is CrateClosedError and records nothing. A create ordered before the
// close is revoked by the closing user, and its revoke event follows the
// close event. On SingleStore a write may ask the caller to send it again
// when its predecessor is not visible in time. It then wrote nothing, so the
// close is sent again and the create counts as not stored.
func runReplyLinkCloseRace(t *testing.T, x Fixture) {
	links := replyLinks(t, x)
	closing := replyLinkUser(x, "carol")
	closed := store.CrateClosed
	const rounds = 6
	outcomes := map[string]int{}
	for round := range rounds {
		crate := replyLinkCrate(t, x)
		var issued store.IssuedReplyLink
		var createErr, closeErr error
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		// Alternate which side starts 2ms later. A backend whose write takes
		// longer than that still runs the two at the same time, and a backend
		// that finishes sooner meets both orders.
		createDelay, closeDelay := time.Duration(0), 2*time.Millisecond
		if round%2 == 1 {
			createDelay, closeDelay = closeDelay, createDelay
		}
		go func() {
			defer wg.Done()
			<-start
			time.Sleep(createDelay)
			issued, createErr = links.CreateReplyLink(replyLinkUser(x, "alice"), crate.ID)
		}()
		go func() {
			defer wg.Done()
			<-start
			time.Sleep(closeDelay)
			_, closeErr = x.Backend.UpdateCrate(closing, crate.ID, store.CratePatch{State: &closed})
		}()
		close(start)
		wg.Wait()
		for attempt := 0; errors.Is(closeErr, store.ErrRetryable) && attempt < 5; attempt++ {
			_, closeErr = x.Backend.UpdateCrate(closing, crate.ID, store.CratePatch{State: &closed})
		}
		requireOK(t, closeErr)
		if active, err := links.ActiveReplyLink(x.Context, crate.ID); err != nil || active != nil {
			t.Fatalf("round %d: link after a successful close = %+v err=%v, want none", round, active, err)
		}
		kinds, linkEvents := replyLinkCrateEvents(t, x, crate.ID)
		var closedErr *store.CrateClosedError
		switch {
		case createErr == nil:
			// The create was ordered before the close: the close revoked it.
			outcomes["create first"]++
			record := requireReplyLinkRecord(t, x, issued, crate.ID)
			if record.Active() || record.RevokedBy != "user:usr-carol" {
				t.Fatalf("round %d: link created before the close = %+v, want revoked by the closing user", round, record)
			}
			want := []string{store.CrateCreatedEvent, store.CrateReplyLinkCreatedEvent, store.CrateClosedEvent, store.CrateReplyLinkRevokedEvent}
			if strings.Join(kinds, " ") != strings.Join(want, " ") {
				t.Fatalf("round %d: crate events = %v, want %v", round, kinds, want)
			}
			if revoked := linkEvents[len(linkEvents)-1]; revoked.ActorID != "user:usr-carol" || !strings.Contains(string(revoked.Payload), issued.ID) {
				t.Fatalf("round %d: revoke event = %+v, want carol revoking %s", round, revoked, issued.ID)
			}
		case errors.As(createErr, &closedErr) && closedErr.ID == crate.ID:
			// The create was ordered after the close: it stored nothing.
			outcomes["close first"]++
			want := []string{store.CrateCreatedEvent, store.CrateClosedEvent}
			if strings.Join(kinds, " ") != strings.Join(want, " ") || len(linkEvents) != 0 {
				t.Fatalf("round %d: crate events = %v, want %v and no reply-link event", round, kinds, want)
			}
		case errors.Is(createErr, store.ErrRetryable):
			outcomes["create retryable"]++
			if len(linkEvents) != 0 {
				t.Fatalf("round %d: a create asked to send again recorded %v", round, kinds)
			}
		default:
			t.Fatalf("round %d: create = %v, want success or CrateClosedError", round, createErr)
		}
	}
	t.Logf("close and create outcomes over %d rounds: %v", rounds, outcomes)
}

// replyLinkCrateEvents returns the kinds of the crate events of one crate in
// order, and its reply-link events.
func replyLinkCrateEvents(t *testing.T, x Fixture, crateID string) ([]string, []core.Event) {
	t.Helper()
	kinds := []string{}
	linkEvents := []core.Event{}
	for _, event := range crateEvents(t, x) {
		var payload struct {
			CrateID string `json:"crate_id"`
		}
		requireOK(t, jsonUnmarshal(event.Payload, &payload))
		if payload.CrateID != crateID {
			continue
		}
		kinds = append(kinds, event.Kind)
		if strings.HasPrefix(event.Kind, "crate.reply_link_") {
			linkEvents = append(linkEvents, event)
		}
	}
	return kinds, linkEvents
}

func runReplyLinkIsolation(t *testing.T, x Fixture) {
	links := replyLinks(t, x)
	other := x.Workspace + "-other"
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), other)
	if _, err := x.Backend.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: other, Repos: []config.Repo{{Name: "elsewhere", URL: "https://example.test/elsewhere", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	y := x
	y.Workspace, y.Context = other, ctx
	mine := replyLinkCrate(t, x)
	issued, err := links.CreateReplyLink(x.Context, mine.ID)
	requireOK(t, err)
	// The other workspace cannot see, create, or revoke the crate's link.
	_, err = links.CreateReplyLink(y.Context, mine.ID)
	requireCrateNotFound(t, err, mine.ID)
	_, err = links.RevokeReplyLink(y.Context, mine.ID)
	requireCrateNotFound(t, err, mine.ID)
	_, err = links.ActiveReplyLink(y.Context, mine.ID)
	requireCrateNotFound(t, err, mine.ID)
	if events := replyLinkEvents(t, x); len(events) != 1 {
		t.Fatalf("events after foreign acts = %+v, want only the create", events)
	}
	if !requireReplyLinkRecord(t, x, issued, mine.ID).Active() {
		t.Fatal("a foreign act revoked the link")
	}
	// The read by digest names the link's own workspace from any context.
	record, err := links.ReplyLinkByDigest(y.Context, store.ReplyLinkDigest(issued.Value))
	requireOK(t, err)
	if record.Workspace != x.Workspace || record.CrateID != mine.ID {
		t.Fatalf("record read from another workspace = %+v", record)
	}
	theirs := replyLinkCrate(t, y)
	foreign, err := links.CreateReplyLink(y.Context, theirs.ID)
	requireOK(t, err)
	if active, err := links.ActiveReplyLink(x.Context, mine.ID); err != nil || active == nil || active.ID != issued.ID {
		t.Fatalf("my link after a foreign create = %+v err=%v", active, err)
	}
	if record := requireReplyLinkRecord(t, y, foreign, theirs.ID); record.Workspace != other {
		t.Fatalf("foreign record = %+v", record)
	}
}

func runReplyLinkActor(t *testing.T, x Fixture) {
	links := replyLinks(t, x)
	crate := replyLinkCrate(t, x)
	bare := store.WithWorkspace(t.Context(), x.Workspace)
	if _, err := links.CreateReplyLink(bare, crate.ID); err == nil {
		t.Fatal("a create without an actor was accepted")
	}
	if _, err := links.RevokeReplyLink(bare, crate.ID); err == nil {
		t.Fatal("a revoke without an actor was accepted")
	}
	if events := replyLinkEvents(t, x); len(events) != 0 {
		t.Fatalf("acts without an actor recorded %+v", events)
	}
}
