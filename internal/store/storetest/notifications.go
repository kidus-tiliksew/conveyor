package storetest

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// Every failure message in this suite holds a fixed label, a count, or a
// boolean. No message prints a stored value, a request value, or an error
// text.

// RunNotificationConformance proves the notification store on one backend
// (component-operator-notifications, Public surfaces and invariants 3, 8, 9,
// and 14; req-operator-notifications AC-1.1, AC-1.4; DEC-159(1), (2)):
//
//   - preference reads write nothing, the first save creates version 1, a
//     stale or invented version changes nothing, each write advances the
//     version by one, and one person's set is invisible to another;
//   - concurrent writers of one version, first saves included, leave exactly
//     one winner;
//   - digest entries deduplicate on the exact user and source pair, also
//     under concurrent attempts, and a reused ID for another source fails;
//   - the due read applies the cutoff, crosses workspaces, isolates users,
//     and orders by deliver_after and then ID;
//   - marking returns only this call's IDs, two racing calls receive
//     disjoint IDs, and delivered rows, other users' rows, and missing IDs
//     are never marked;
//   - the recipients read lists active members with user ID, email, and
//     role, and leaves out deactivated accounts and removed members;
//   - task subscriptions read false with no write before a save, Set
//     records and replaces either state with a normalized time, List reads
//     both states of one task only, Ensure inserts subscribed, keeps or
//     overrides an explicit unsubscribe by its flag, never changes a
//     subscribed row, and concurrent Ensure and Set calls leave one row per
//     key (req-operator-notifications AC-5.1; DEC-163(5); invariant 16);
//   - a set saved before the forum category, with five keys, is stored and
//     read back unchanged at its version, a six-key set round-trips, and a
//     forum digest entry is stored and read like any other
//     (component-operator-notifications v5 invariant 4; DEC-171(2)).
func RunNotificationConformance(t *testing.T, x Fixture) {
	t.Helper()
	t.Run("Preferences", func(t *testing.T) { runNotificationPreferences(t, x) })
	t.Run("DigestEntries", func(t *testing.T) { runNotificationDigestEntries(t, x) })
	t.Run("Recipients", func(t *testing.T) { runNotificationRecipients(t, x) })
	t.Run("TaskSubscriptions", func(t *testing.T) { runNotificationTaskSubscriptions(t, x) })
	t.Run("ForumCategory", func(t *testing.T) { runNotificationForumCategory(t, x) })
}

func runNotifications(t *testing.T, x Fixture) { RunNotificationConformance(t, x) }

func noNotificationError(t *testing.T, label string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: unexpected error (refusal=%t, conflict=%t)", label, errors.Is(err, store.ErrRefusal), errors.Is(err, store.ErrVersionConflict))
	}
}

// notificationOwner, notificationMember, notificationWorkspace, and
// deactivateNotificationUser set up the suite's people and workspaces like
// bootstrapOwner, memberWith, newForeignWorkspace, and deactivateUser, and
// report a failure with a fixed label only.
func notificationOwner(t *testing.T, x Fixture) (context.Context, core.IdentityUser) {
	t.Helper()
	_, err := x.Backend.BootstrapIdentity(x.Context, config.FirstOperatorIdentity{OrganizationName: "Conformance", Email: "owner@example.test", DisplayName: "Owner"}, "conformance-bootstrap")
	noNotificationError(t, "bootstrap the owner", err)
	owner, err := x.Backend.VerifyPersonalAccessToken(x.Context, "conformance-bootstrap")
	noNotificationError(t, "verify the owner token", err)
	ctx := store.WithCredential(x.Context, core.AuthenticatedCredential{ID: "bootstrap", OwnerUserID: owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator})
	ctx = store.WithActor(ctx, store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorUser})
	if caller, err := x.Backend.GetCallerIdentity(ctx, owner.ID, x.Workspace); err != nil || caller.Role != core.WorkspaceRoleOperator {
		_, err = x.Backend.GrantWorkspaceRole(ctx, owner.Email, x.Workspace, core.WorkspaceRoleOperator)
		noNotificationError(t, "grant the owner operator", err)
	}
	return ctx, owner
}

func notificationMember(t *testing.T, x Fixture, ctx context.Context, email, workspaceID string, role core.WorkspaceRole) core.IdentityUser {
	t.Helper()
	user, err := x.Backend.ProvisionIdentityUser(ctx, email, "Member "+string(role))
	noNotificationError(t, "provision a member", err)
	_, err = x.Backend.GrantWorkspaceRole(ctx, user.Email, workspaceID, role)
	noNotificationError(t, "grant a member role", err)
	return user
}

func notificationWorkspace(t *testing.T, x Fixture, suffix string) string {
	t.Helper()
	foreign := x.Workspace + "-" + suffix
	_, err := x.Backend.BootstrapWorkspaceConfig(store.WithWorkspace(x.Context, foreign), &config.Config{Workspace: foreign, Repos: x.Config.Repos})
	noNotificationError(t, "bootstrap a second workspace", err)
	return foreign
}

func deactivateNotificationUser(t *testing.T, x Fixture, ctx context.Context, userID string) {
	t.Helper()
	if x.DeactivateUser != nil {
		x.DeactivateUser(t, ctx, userID)
		return
	}
	deactivator, ok := x.Backend.(identityDeactivator)
	if !ok {
		t.Fatal("backend cannot deactivate identities and the fixture supplies no hook")
	}
	_, err := deactivator.DeactivateIdentityUser(ctx, userID)
	noNotificationError(t, "deactivate a member", err)
}

// notificationInspector returns the backend's exact-row reads. Every backend
// under the suite implements them.
func notificationInspector(t *testing.T, x Fixture) store.NotificationStoreInspector {
	t.Helper()
	inspector, ok := x.Backend.(store.NotificationStoreInspector)
	if !ok {
		t.Fatal("backend does not implement the notification store inspector")
	}
	return inspector
}

func notificationPreferenceSet(approvals, scope string, hour int, overrides map[string]string) store.NotificationPreferences {
	return store.NotificationPreferences{
		Categories:          map[string]string{"approvals": approvals, "failures": "immediate", "proposals": "off", "feedback": "digest", "completions": "off"},
		DefaultTaskScope:    scope,
		DigestCadence:       "daily",
		DigestUTCHour:       hour,
		WorkspaceTaskScopes: overrides,
	}
}

// sameNotificationPreferences compares the stored fields of two sets. A nil
// and an empty map are the same set.
func sameNotificationPreferences(a, b store.NotificationPreferences) bool {
	return a.DefaultTaskScope == b.DefaultTaskScope && a.DigestCadence == b.DigestCadence && a.DigestUTCHour == b.DigestUTCHour &&
		maps.Equal(a.Categories, b.Categories) && maps.Equal(a.WorkspaceTaskScopes, b.WorkspaceTaskScopes)
}

func runNotificationPreferences(t *testing.T, x Fixture) {
	st := x.Backend
	ctx, owner := notificationOwner(t, x)
	other := notificationMember(t, x, ctx, "notifications-other@example.test", x.Workspace, core.WorkspaceRoleViewer)
	fresh := notificationMember(t, x, ctx, "notifications-fresh@example.test", x.Workspace, core.WorkspaceRoleViewer)

	read := func(label, userID string) store.NotificationPreferences {
		t.Helper()
		got, err := st.GetNotificationPreferences(ctx, userID)
		noNotificationError(t, label, err)
		return got
	}
	unsaved := func(label string, got store.NotificationPreferences) {
		t.Helper()
		if got.Version != 0 || got.UpdatedAt != nil || got.Categories != nil || got.WorkspaceTaskScopes != nil || got.DefaultTaskScope != "" || got.DigestCadence != "" || got.DigestUTCHour != 0 {
			t.Fatalf("%s: want the zero-value set (version=%d, updated=%t)", label, got.Version, got.UpdatedAt != nil)
		}
	}

	// Reads before the first save return the zero-value set and write
	// nothing, so version 1 is still refused afterwards. The exact-row read
	// proves that neither the reads nor the refused write left a row, the
	// transient version-0 row included.
	inspector := notificationInspector(t, x)
	noRow := func(label string) {
		t.Helper()
		exists, err := inspector.NotificationPreferencesRowExists(ctx, owner.ID)
		noNotificationError(t, label, err)
		if exists {
			t.Fatalf("%s: a preference row exists", label)
		}
	}
	unsaved("first read", read("first read", owner.ID))
	noRow("row after the first read")
	unsaved("second read", read("second read", owner.ID))
	noRow("row after the second read")
	if _, err := st.PutNotificationPreferences(ctx, owner.ID, 1, notificationPreferenceSet("immediate", "all", 9, nil)); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("a write at version 1 before any save: conflict=%t", errors.Is(err, store.ErrVersionConflict))
	}
	noRow("row after a refused first write")
	unsaved("read after a refused first write", read("read after a refused first write", owner.ID))

	first := notificationPreferenceSet("immediate", "subscribed", 7, map[string]string{x.Workspace: "all"})
	saved, err := st.PutNotificationPreferences(ctx, owner.ID, 0, first)
	noNotificationError(t, "first save", err)
	if saved.Version != 1 || saved.UpdatedAt == nil || !sameNotificationPreferences(saved, first) {
		t.Fatalf("first save: version=%d updated=%t same=%t", saved.Version, saved.UpdatedAt != nil, sameNotificationPreferences(saved, first))
	}
	if saved.UpdatedAt.Location() != time.UTC || saved.UpdatedAt.Nanosecond()%1000 != 0 {
		t.Fatal("first save: updated_at must be UTC at microsecond precision")
	}
	// A copy by value, so a backend that changed a shared timestamp in
	// place could not move the expected value with it.
	firstUpdatedAt := *saved.UpdatedAt
	got := read("read after first save", owner.ID)
	if got.Version != 1 || got.UpdatedAt == nil || !got.UpdatedAt.Equal(*saved.UpdatedAt) || !sameNotificationPreferences(got, first) {
		t.Fatalf("read after first save: version=%d same=%t", got.Version, sameNotificationPreferences(got, first))
	}

	// A returned set shares no map with the stored one.
	saved.Categories["approvals"] = "off"
	saved.WorkspaceTaskScopes[x.Workspace] = "subscribed"
	got.Categories["failures"] = "off"
	if again := read("read after caller edits", owner.ID); !sameNotificationPreferences(again, first) {
		t.Fatal("a caller's edit of a returned set reached the stored set")
	}

	// Stale and invented versions change nothing.
	for _, stale := range []int64{0, 2, 9} {
		if _, err := st.PutNotificationPreferences(ctx, owner.ID, stale, notificationPreferenceSet("off", "all", 1, nil)); !errors.Is(err, store.ErrVersionConflict) {
			t.Fatalf("stale version %d: conflict=%t", stale, errors.Is(err, store.ErrVersionConflict))
		}
	}
	if _, err := st.PutNotificationPreferences(ctx, owner.ID, -1, first); err == nil || errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("negative version: refused=%t conflict=%t", err != nil, errors.Is(err, store.ErrVersionConflict))
	}
	if again := read("read after stale writes", owner.ID); again.Version != 1 || !sameNotificationPreferences(again, first) || again.UpdatedAt == nil || !again.UpdatedAt.Equal(firstUpdatedAt) {
		t.Fatalf("stale writes changed the set: version=%d updated unchanged=%t", again.Version, again.UpdatedAt != nil && again.UpdatedAt.Equal(firstUpdatedAt))
	}

	// A replacement with no overrides clears them and advances by one.
	second := notificationPreferenceSet("digest", "all", 23, map[string]string{})
	second.DigestCadence = "hourly"
	replaced, err := st.PutNotificationPreferences(ctx, owner.ID, 1, second)
	noNotificationError(t, "second save", err)
	if replaced.Version != 2 || len(replaced.WorkspaceTaskScopes) != 0 || !sameNotificationPreferences(replaced, second) {
		t.Fatalf("second save: version=%d overrides=%d", replaced.Version, len(replaced.WorkspaceTaskScopes))
	}
	if again := read("read after second save", owner.ID); again.Version != 2 || again.WorkspaceTaskScopes == nil || len(again.WorkspaceTaskScopes) != 0 || !sameNotificationPreferences(again, second) {
		t.Fatalf("read after second save: version=%d overrides=%d", again.Version, len(again.WorkspaceTaskScopes))
	}

	// One person's set is invisible to and unchanged by another.
	unsaved("other person before a save", read("other person before a save", other.ID))
	otherSet := notificationPreferenceSet("off", "subscribed", 0, nil)
	if otherSaved, err := st.PutNotificationPreferences(ctx, other.ID, 0, otherSet); err != nil || otherSaved.Version != 1 {
		t.Fatalf("other person's first save: ok=%t version=%d", err == nil, otherSaved.Version)
	}
	if again := read("owner after other's save", owner.ID); again.Version != 2 || !sameNotificationPreferences(again, second) {
		t.Fatal("another person's save changed the owner's set")
	}

	// Concurrent writers of one version leave exactly one winner, for a
	// first save and for a later save.
	race := func(label, userID string, expected int64, writers int) {
		t.Helper()
		var (
			wg        sync.WaitGroup
			mu        sync.Mutex
			won       []store.NotificationPreferences
			conflicts int
			others    int
		)
		for i := range writers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				set := notificationPreferenceSet("immediate", "all", i, nil)
				result, err := st.PutNotificationPreferences(ctx, userID, expected, set)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil:
					won = append(won, result)
				case errors.Is(err, store.ErrVersionConflict):
					conflicts++
				default:
					others++
				}
			}()
		}
		wg.Wait()
		if len(won) != 1 || conflicts != writers-1 || others != 0 {
			t.Fatalf("%s: winners=%d conflicts=%d other errors=%d", label, len(won), conflicts, others)
		}
		stored := read(label+" read", userID)
		if stored.Version != expected+1 || won[0].Version != expected+1 || !sameNotificationPreferences(stored, won[0]) {
			t.Fatalf("%s: stored version=%d, winner version=%d, same=%t", label, stored.Version, won[0].Version, sameNotificationPreferences(stored, won[0]))
		}
	}
	race("concurrent first saves", fresh.ID, 0, 4)
	race("concurrent later saves", owner.ID, 2, 4)
}

func runNotificationDigestEntries(t *testing.T, x Fixture) {
	st := x.Backend
	ctx, owner := notificationOwner(t, x)
	other := notificationMember(t, x, ctx, "notifications-digest-other@example.test", x.Workspace, core.WorkspaceRoleViewer)
	foreign := notificationWorkspace(t, x, "digest")
	base := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	entry := func(userID, workspace, source string, deliverAfter time.Time) store.NotificationDigestEntry {
		return store.NotificationDigestEntry{
			UserID: userID, WorkspaceID: workspace, Category: "approvals", SourceEventKey: source,
			SubjectType: "task", SubjectID: "task-" + source, Title: "Title " + source, Summary: "Summary " + source,
			TargetPath: "/w/" + workspace + "/tasks/" + source, CreatedAt: deliverAfter.Add(-time.Hour), DeliverAfter: deliverAfter,
		}
	}
	insert := func(label string, e store.NotificationDigestEntry) bool {
		t.Helper()
		inserted, err := st.InsertNotificationDigestEntry(ctx, e)
		noNotificationError(t, label, err)
		return inserted
	}
	due := func(label, userID string, now time.Time) []store.NotificationDigestEntry {
		t.Helper()
		entries, err := st.ListDueNotificationDigestEntries(ctx, userID, now)
		noNotificationError(t, label, err)
		return entries
	}
	ids := func(entries []store.NotificationDigestEntry) []string {
		out := make([]string, 0, len(entries))
		for _, e := range entries {
			out = append(out, e.ID)
		}
		return out
	}

	// A first entry receives a generated ID; the same user and source again
	// records nothing, whatever ID it names.
	early := entry(owner.ID, x.Workspace, "task-1:approval:plan-1", base.Add(-2*time.Hour))
	if !insert("first entry", early) {
		t.Fatal("first entry: inserted=false")
	}
	if insert("same source again", early) {
		t.Fatal("same source again: inserted=true")
	}
	withID := early
	withID.ID = "ndg_same_source_other_id"
	if insert("same source with another ID", withID) {
		t.Fatal("same source with another ID: inserted=true")
	}
	stored := due("due after first entry", owner.ID, base)
	if len(stored) != 1 || stored[0].ID == "" || stored[0].ID == withID.ID {
		t.Fatalf("due after first entry: count=%d generated=%t", len(stored), len(stored) == 1 && stored[0].ID != "")
	}
	got := stored[0]
	if got.UserID != early.UserID || got.WorkspaceID != early.WorkspaceID || got.Category != early.Category || got.SourceEventKey != early.SourceEventKey ||
		got.SubjectType != early.SubjectType || got.SubjectID != early.SubjectID || got.Title != early.Title || got.Summary != early.Summary ||
		got.TargetPath != early.TargetPath || !got.CreatedAt.Equal(early.CreatedAt) || !got.DeliverAfter.Equal(early.DeliverAfter) || got.DeliveredAt != nil {
		t.Fatal("first entry: stored fields differ from the inserted entry")
	}
	firstID := got.ID

	// A source key that differs only in letter case is another source.
	caseVariant := entry(owner.ID, x.Workspace, "TASK-1:approval:plan-1", base.Add(-90*time.Minute))
	if !insert("case variant source", caseVariant) {
		t.Fatal("case variant source: inserted=false")
	}

	// The same source for another user is that user's own entry.
	otherEntry := entry(other.ID, x.Workspace, early.SourceEventKey, base.Add(-2*time.Hour))
	if !insert("other user's entry", otherEntry) {
		t.Fatal("other user's entry: inserted=false")
	}

	// A retry of a person's own source answers false with no write on
	// every backend, even when it names an ID that another person's entry
	// holds. Only a primary-key collision for a different source fails.
	inspector := notificationInspector(t, x)
	otherRetry := otherEntry
	otherRetry.ID = firstID
	if inserted := insert("own source again with another person's ID", otherRetry); inserted {
		t.Fatal("own source again with another person's ID: inserted=true")
	}
	if _, held, err := inspector.NotificationDigestEntry(ctx, other.ID, firstID); err != nil || held {
		t.Fatalf("own source again with another person's ID: read ok=%t other person holds the ID=%t", err == nil, held)
	}
	if ownerEntry, held, err := inspector.NotificationDigestEntry(ctx, owner.ID, firstID); err != nil || !held || ownerEntry.SourceEventKey != early.SourceEventKey {
		t.Fatalf("own source again with another person's ID: read ok=%t owner keeps the entry=%t", err == nil, held)
	}

	// The same holds when the retry names an ID that another source of the
	// same person holds: the duplicate source answers false with no write,
	// and both stored entries keep their sources. The extra entry falls due
	// after every later due read.
	ownOther := entry(owner.ID, x.Workspace, "task-10:failure:order-2", base.Add(2*time.Hour))
	ownOther.ID = "ndg_own_other_source"
	if !insert("own entry for another source", ownOther) {
		t.Fatal("own entry for another source: inserted=false")
	}
	ownRetry := early
	ownRetry.ID = ownOther.ID
	if inserted := insert("own source again with the ID of another own source", ownRetry); inserted {
		t.Fatal("own source again with the ID of another own source: inserted=true")
	}
	for _, kept := range []store.NotificationDigestEntry{ownOther, {ID: firstID, SourceEventKey: early.SourceEventKey}} {
		stored, held, err := inspector.NotificationDigestEntry(ctx, owner.ID, kept.ID)
		if err != nil || !held || stored.SourceEventKey != kept.SourceEventKey {
			t.Fatalf("own source again with the ID of another own source: read ok=%t entry keeps its source=%t", err == nil, held && stored.SourceEventKey == kept.SourceEventKey)
		}
	}

	// A reused ID for another source of the same user fails and records
	// nothing.
	collision := entry(owner.ID, x.Workspace, "task-2:failure:order-1", base.Add(-time.Hour))
	collision.ID = firstID
	if inserted, err := st.InsertNotificationDigestEntry(ctx, collision); err == nil || inserted {
		t.Fatalf("reused ID for another source: inserted=%t failed=%t", inserted, err != nil)
	}

	// An ID with a NUL character, which PostgreSQL text cannot hold, is
	// refused before any write on every backend.
	nulID := entry(owner.ID, x.Workspace, "task-2:failure:order-2", base.Add(-time.Hour))
	nulID.ID = "ndg_nul\x00id"
	if inserted, err := st.InsertNotificationDigestEntry(ctx, nulID); inserted || !errors.Is(err, store.ErrRefusal) {
		t.Fatalf("ID with a NUL character: inserted=%t refused=%t", inserted, errors.Is(err, store.ErrRefusal))
	}

	// An ID that one person's entry holds is refused for another person, on
	// every backend: PostgreSQL and the volatile backend key entries by id,
	// and SingleStore claims the ID's lock row (component-persistence
	// invariant 9). The other person gains no entry.
	otherReuse := entry(other.ID, x.Workspace, "task-8:approval:plan-6", base.Add(-time.Hour))
	otherReuse.ID = firstID
	if inserted, err := st.InsertNotificationDigestEntry(ctx, otherReuse); err == nil || inserted {
		t.Fatalf("another person's entry with a held ID: inserted=%t failed=%t", inserted, err != nil)
	}
	if n := len(due("other user due after a held ID", other.ID, base)); n != 1 {
		t.Fatalf("other user due after a held ID: count=%d", n)
	}

	// Two people who insert one new ID at the same time leave exactly one
	// entry with it. The entries fall due after every later due read.
	var (
		raceWG     sync.WaitGroup
		raceMu     sync.Mutex
		raceWins   int
		raceErrors int
		raceWinner string
	)
	for i, userID := range []string{owner.ID, other.ID} {
		raceWG.Add(1)
		go func() {
			defer raceWG.Done()
			contested := entry(userID, x.Workspace, "task-9:approval:race-"+string(rune('a'+i)), base.Add(2*time.Hour))
			contested.ID = "ndg_contested_id"
			ok, err := st.InsertNotificationDigestEntry(ctx, contested)
			raceMu.Lock()
			defer raceMu.Unlock()
			if err != nil {
				raceErrors++
			} else if ok {
				raceWins++
				raceWinner = userID
			}
		}()
	}
	raceWG.Wait()
	if raceWins != 1 || raceErrors != 1 {
		t.Fatalf("two people inserting one new ID: inserted=%d failed=%d", raceWins, raceErrors)
	}
	// Exactly one row holds the contested ID, and it is the winner's.
	contestedRows := 0
	for _, userID := range []string{owner.ID, other.ID} {
		_, held, err := inspector.NotificationDigestEntry(ctx, userID, "ndg_contested_id")
		noNotificationError(t, "read the contested ID", err)
		if held {
			contestedRows++
			if userID != raceWinner {
				t.Fatal("two people inserting one new ID: the stored row is not the winner's")
			}
		}
	}
	if contestedRows != 1 {
		t.Fatalf("two people inserting one new ID: stored rows=%d", contestedRows)
	}

	// Concurrent attempts for one new source record exactly one entry.
	concurrent := entry(owner.ID, foreign, "task-3:completion:merge-1", base.Add(-time.Hour))
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		inserted int
		failed   int
	)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := st.InsertNotificationDigestEntry(ctx, concurrent)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failed++
			} else if ok {
				inserted++
			}
		}()
	}
	wg.Wait()
	if inserted != 1 || failed != 0 {
		t.Fatalf("concurrent inserts of one source: inserted=%d failed=%d", inserted, failed)
	}

	// Two entries due at the cutoff with fixed IDs order by bytes, so an
	// upper-case letter sorts before a lower-case one.
	atCutoffLower := entry(owner.ID, x.Workspace, "task-4:approval:plan-2", base)
	atCutoffLower.ID = "ndg_a_cutoff"
	atCutoffUpper := entry(owner.ID, foreign, "task-5:approval:plan-3", base)
	atCutoffUpper.ID = "ndg_B_cutoff"
	later := entry(owner.ID, x.Workspace, "task-6:approval:plan-4", base.Add(time.Microsecond))
	for label, e := range map[string]store.NotificationDigestEntry{"cutoff lower": atCutoffLower, "cutoff upper": atCutoffUpper, "after cutoff": later} {
		if !insert(label, e) {
			t.Fatalf("%s: inserted=false", label)
		}
	}

	// The due read applies the cutoff, crosses workspaces, isolates users,
	// and orders by deliver_after and then ID.
	ownerDue := due("owner due at cutoff", owner.ID, base)
	wantSources := []string{early.SourceEventKey, caseVariant.SourceEventKey, concurrent.SourceEventKey, atCutoffUpper.SourceEventKey, atCutoffLower.SourceEventKey}
	var gotSources []string
	workspaces := map[string]bool{}
	for _, e := range ownerDue {
		gotSources = append(gotSources, e.SourceEventKey)
		workspaces[e.WorkspaceID] = true
		if e.UserID != owner.ID {
			t.Fatal("owner due read returned another user's entry")
		}
	}
	if !slices.Equal(gotSources, wantSources) || len(workspaces) != 2 {
		t.Fatalf("owner due at cutoff: count=%d ordered=%t workspaces=%d", len(ownerDue), slices.Equal(gotSources, wantSources), len(workspaces))
	}
	if n := len(due("owner due before every entry", owner.ID, base.Add(-3*time.Hour))); n != 0 {
		t.Fatalf("owner due before every entry: count=%d", n)
	}
	if n := len(due("owner due after the later entry", owner.ID, base.Add(time.Microsecond))); n != 6 {
		t.Fatalf("owner due after the later entry: count=%d", n)
	}
	otherDue := due("other user due", other.ID, base)
	if len(otherDue) != 1 || otherDue[0].UserID != other.ID {
		t.Fatalf("other user due: count=%d", len(otherDue))
	}

	// An empty request marks nothing.
	marked, err := st.MarkNotificationDigestEntriesDelivered(ctx, owner.ID, nil, base)
	noNotificationError(t, "empty mark", err)
	if len(marked) != 0 {
		t.Fatalf("empty mark: count=%d", len(marked))
	}

	// An ID with surrounding space matches no stored ID, on every backend,
	// and marks nothing.
	marked, err = st.MarkNotificationDigestEntriesDelivered(ctx, owner.ID, []string{atCutoffLower.ID + " ", " " + atCutoffLower.ID}, base)
	noNotificationError(t, "padded mark", err)
	if pending, held, readErr := inspector.NotificationDigestEntry(ctx, owner.ID, atCutoffLower.ID); len(marked) != 0 || readErr != nil || !held || pending.DeliveredAt != nil {
		t.Fatalf("padded mark: count=%d entry still pending=%t", len(marked), readErr == nil && held && pending.DeliveredAt == nil)
	}

	// One entry delivered earlier keeps its delivery time. The same call
	// names an ID with a NUL character, which no entry can hold: it marks
	// nothing and does not fail the call on any backend.
	earlier := base.Add(-30 * time.Minute)
	marked, err = st.MarkNotificationDigestEntriesDelivered(ctx, owner.ID, []string{atCutoffLower.ID, atCutoffLower.ID + "\x00"}, earlier)
	noNotificationError(t, "earlier mark", err)
	if !slices.Equal(marked, []string{atCutoffLower.ID}) {
		t.Fatalf("earlier mark: count=%d", len(marked))
	}

	// Another user's call never marks the owner's entries.
	if marked, err := st.MarkNotificationDigestEntriesDelivered(ctx, other.ID, ids(ownerDue), base); err != nil || len(marked) != 0 {
		t.Fatalf("other user's mark of the owner's entries: ok=%t count=%d", err == nil, len(marked))
	}

	// Two racing calls for the same IDs receive disjoint IDs whose union is
	// every eligible ID. The request also names a delivered entry, another
	// user's entry, a missing ID, and a repeated ID.
	request := append(ids(ownerDue), otherDue[0].ID, "ndg_missing_entry", ownerDue[0].ID)
	eligible := []string{}
	for _, e := range ownerDue {
		if e.ID != atCutoffLower.ID {
			eligible = append(eligible, e.ID)
		}
	}
	slices.Sort(eligible)
	var (
		results [2][]string
		errs    [2]error
	)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = st.MarkNotificationDigestEntriesDelivered(ctx, owner.ID, request, base)
		}()
	}
	wg.Wait()
	noNotificationError(t, "racing mark one", errs[0])
	noNotificationError(t, "racing mark two", errs[1])
	union := append(slices.Clone(results[0]), results[1]...)
	slices.Sort(union)
	if !slices.Equal(union, eligible) {
		t.Fatalf("racing marks: first=%d second=%d union=%d eligible=%d", len(results[0]), len(results[1]), len(union), len(eligible))
	}
	if !slices.IsSorted(results[0]) || !slices.IsSorted(results[1]) {
		t.Fatal("racing marks: returned IDs are not sorted")
	}

	// Nothing marked stays due, a repeat marks nothing, the earlier delivery
	// time stays, and the other user's entry stays pending.
	if n := len(due("owner due after marks", owner.ID, base)); n != 0 {
		t.Fatalf("owner due after marks: count=%d", n)
	}
	if marked, err := st.MarkNotificationDigestEntriesDelivered(ctx, owner.ID, request, base.Add(time.Hour)); err != nil || len(marked) != 0 {
		t.Fatalf("repeat mark: ok=%t count=%d", err == nil, len(marked))
	}
	delivered, held, err := inspector.NotificationDigestEntry(ctx, owner.ID, atCutoffLower.ID)
	noNotificationError(t, "read the earlier delivered entry", err)
	if !held || delivered.DeliveredAt == nil || !delivered.DeliveredAt.Equal(store.NotificationTime(earlier)) {
		t.Fatalf("earlier delivery time after racing and repeated marks: held=%t unchanged=%t", held, held && delivered.DeliveredAt != nil && delivered.DeliveredAt.Equal(store.NotificationTime(earlier)))
	}
	if n := len(due("other user due after the owner's marks", other.ID, base)); n != 1 {
		t.Fatalf("other user due after the owner's marks: count=%d", n)
	}
	// A delivered entry still holds its source, so the hook cannot record it
	// again.
	if inserted := insert("delivered source again", atCutoffLower); inserted {
		t.Fatal("delivered source again: inserted=true")
	}
	remaining := due("owner due after the later entry falls due", owner.ID, base.Add(time.Microsecond))
	if len(remaining) != 1 || remaining[0].SourceEventKey != later.SourceEventKey {
		t.Fatalf("owner due after the later entry falls due: count=%d", len(remaining))
	}
}

func runNotificationRecipients(t *testing.T, x Fixture) {
	st := x.Backend
	ctx, owner := notificationOwner(t, x)
	maintainer := notificationMember(t, x, ctx, "notifications-maintainer@example.test", x.Workspace, core.WorkspaceRoleMaintainer)
	deactivated := notificationMember(t, x, ctx, "notifications-deactivated@example.test", x.Workspace, core.WorkspaceRoleViewer)
	removed := notificationMember(t, x, ctx, "notifications-removed@example.test", x.Workspace, core.WorkspaceRoleContributor)
	foreign := notificationWorkspace(t, x, "recipients")
	outsider := notificationMember(t, x, ctx, "notifications-outsider@example.test", foreign, core.WorkspaceRoleOperator)
	deactivateNotificationUser(t, x, ctx, deactivated.ID)
	noNotificationError(t, "revoke removed member", st.RevokeWorkspaceRole(ctx, removed.ID, x.Workspace))

	// The fixture can bind members of its own, so the check names the
	// members this case made: each active one is listed once with its email
	// and role, and the deactivated, removed, and foreign ones are not.
	recipients, err := st.ListNotificationRecipients(ctx, x.Workspace)
	noNotificationError(t, "recipients", err)
	want := map[string]store.NotificationRecipient{
		owner.ID:      {UserID: owner.ID, Email: owner.Email, Role: core.WorkspaceRoleOperator},
		maintainer.ID: {UserID: maintainer.ID, Email: maintainer.Email, Role: core.WorkspaceRoleMaintainer},
	}
	listed := 0
	for i, recipient := range recipients {
		if i > 0 && recipients[i-1].UserID >= recipient.UserID {
			t.Fatal("recipients: not in strictly ascending user ID order")
		}
		switch recipient.UserID {
		case deactivated.ID, removed.ID, outsider.ID:
			t.Fatalf("recipients: deactivated=%t removed=%t outsider=%t listed", recipient.UserID == deactivated.ID, recipient.UserID == removed.ID, recipient.UserID == outsider.ID)
		}
		if expected, ok := want[recipient.UserID]; ok {
			if recipient != expected {
				t.Fatalf("recipients: owner=%t has a wrong email or role", recipient.UserID == owner.ID)
			}
			listed++
		}
	}
	if listed != len(want) {
		t.Fatalf("recipients: listed %d of the %d active members", listed, len(want))
	}

	// The read takes no requesting person, so a context without a
	// credential reads the same list, and the foreign workspace lists only
	// its own active members.
	// The read takes no requesting person: a context with no actor and no
	// credential lists the same recipients.
	unattended, err := st.ListNotificationRecipients(context.Background(), x.Workspace)
	noNotificationError(t, "recipients with no actor", err)
	if !slices.Equal(unattended, recipients) {
		t.Fatalf("recipients with no actor: count=%d, want the %d of the first read", len(unattended), len(recipients))
	}

	foreignRecipients, err := st.ListNotificationRecipients(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), foreign), foreign)
	noNotificationError(t, "foreign recipients", err)
	found := false
	for _, recipient := range foreignRecipients {
		if recipient.UserID == outsider.ID && recipient.Role == core.WorkspaceRoleOperator && recipient.Email == outsider.Email {
			found = true
		}
		if recipient.UserID == maintainer.ID || recipient.UserID == deactivated.ID || recipient.UserID == removed.ID {
			t.Fatal("foreign recipients: a member of another workspace is listed")
		}
	}
	if !found {
		t.Fatalf("foreign recipients: count=%d, outsider listed=%t", len(foreignRecipients), found)
	}
	if _, err := st.ListNotificationRecipients(ctx, ""); err == nil {
		t.Fatal("recipients of a blank workspace: refused=false")
	}
}

// taskSubscriptionTime is a time with nanoseconds outside UTC, so a backend
// that stored it without normalizing would read back another value.
func taskSubscriptionTime(offset time.Duration) time.Time {
	return time.Date(2026, 12, 10, 12, 30, 15, 123456789, time.FixedZone("east", 3*60*60)).Add(offset)
}

func runNotificationTaskSubscriptions(t *testing.T, x Fixture) {
	st := x.Backend
	ctx, owner := notificationOwner(t, x)
	member := notificationMember(t, x, ctx, "subscriptions-member@example.test", x.Workspace, core.WorkspaceRoleViewer)
	foreign := notificationWorkspace(t, x, "subscriptions")
	foreignCtx := store.WithWorkspace(store.WithActor(context.WithoutCancel(x.Context), store.SystemActor()), foreign)

	get := func(label, workspaceID, taskID, userID string) (store.TaskSubscription, bool) {
		t.Helper()
		got, ok, err := st.GetTaskSubscription(ctx, workspaceID, taskID, userID)
		noNotificationError(t, label, err)
		return got, ok
	}
	list := func(label, workspaceID, taskID string) []store.TaskSubscription {
		t.Helper()
		got, err := st.ListTaskSubscriptions(ctx, workspaceID, taskID)
		noNotificationError(t, label, err)
		for i := 1; i < len(got); i++ {
			if got[i-1].UserID >= got[i].UserID {
				t.Fatalf("%s: rows not in strictly ascending user ID order", label)
			}
		}
		return got
	}
	set := func(label, taskID, userID, state string, at time.Time) store.TaskSubscription {
		t.Helper()
		got, err := st.SetTaskSubscription(ctx, x.Workspace, taskID, userID, state, at)
		noNotificationError(t, label, err)
		return got
	}
	ensure := func(label, taskID, userID string, override bool, at time.Time) {
		t.Helper()
		noNotificationError(t, label, st.EnsureTaskSubscription(ctx, x.Workspace, taskID, userID, override, at))
	}
	want := func(label string, got store.TaskSubscription, ok bool, taskID, userID, state string, at time.Time) {
		t.Helper()
		if !ok || got.WorkspaceID != x.Workspace || got.TaskID != taskID || got.UserID != userID || got.State != state ||
			!got.UpdatedAt.Equal(store.NotificationTime(at)) || got.UpdatedAt.Location() != time.UTC || got.UpdatedAt.Nanosecond()%1000 != 0 {
			t.Fatalf("%s: held=%t keys match=%t state match=%t time match=%t", label, ok,
				got.WorkspaceID == x.Workspace && got.TaskID == taskID && got.UserID == userID, got.State == state, got.UpdatedAt.Equal(store.NotificationTime(at)))
		}
	}
	newTask := func() string {
		t.Helper()
		return createTask(t, st, x.Context, x.Workspace, core.TaskRunning, "")
	}

	t.Run("GetMissing", func(t *testing.T) {
		taskID := newTask()
		for range 2 {
			if _, ok := get("missing row", x.Workspace, taskID, owner.ID); ok {
				t.Fatal("missing row: held=true")
			}
		}
		if rows := list("rows after reads", x.Workspace, taskID); len(rows) != 0 {
			t.Fatalf("rows after reads: count=%d, want 0", len(rows))
		}
	})

	t.Run("SetAndGet", func(t *testing.T) {
		taskID := newTask()
		first := taskSubscriptionTime(0)
		saved := set("first set", taskID, owner.ID, store.TaskSubscriptionUnsubscribed, first)
		want("first set reply", saved, true, taskID, owner.ID, store.TaskSubscriptionUnsubscribed, first)
		got, ok := get("read after first set", x.Workspace, taskID, owner.ID)
		want("read after first set", got, ok, taskID, owner.ID, store.TaskSubscriptionUnsubscribed, first)

		second := taskSubscriptionTime(time.Minute)
		saved = set("replacement", taskID, owner.ID, store.TaskSubscriptionSubscribed, second)
		want("replacement reply", saved, true, taskID, owner.ID, store.TaskSubscriptionSubscribed, second)
		got, ok = get("read after replacement", x.Workspace, taskID, owner.ID)
		want("read after replacement", got, ok, taskID, owner.ID, store.TaskSubscriptionSubscribed, second)

		// A refused write changes nothing.
		for _, refused := range []struct{ label, workspaceID, taskID, userID, state string }{
			{"unknown state", x.Workspace, taskID, owner.ID, "assigned_to_me"},
			{"empty state", x.Workspace, taskID, owner.ID, ""},
			{"blank workspace", "", taskID, owner.ID, store.TaskSubscriptionUnsubscribed},
			{"blank task", x.Workspace, " ", owner.ID, store.TaskSubscriptionUnsubscribed},
			{"padded user", x.Workspace, taskID, owner.ID + " ", store.TaskSubscriptionUnsubscribed},
		} {
			if _, err := st.SetTaskSubscription(ctx, refused.workspaceID, refused.taskID, refused.userID, refused.state, second.Add(time.Hour)); !errors.Is(err, store.ErrRefusal) {
				t.Fatalf("%s: refused=%t", refused.label, errors.Is(err, store.ErrRefusal))
			}
		}
		if _, err := st.SetTaskSubscription(ctx, x.Workspace, taskID, owner.ID, store.TaskSubscriptionUnsubscribed, time.Time{}); !errors.Is(err, store.ErrRefusal) {
			t.Fatalf("zero time: refused=%t", errors.Is(err, store.ErrRefusal))
		}
		if err := st.EnsureTaskSubscription(ctx, x.Workspace, taskID, "", true, second); !errors.Is(err, store.ErrRefusal) {
			t.Fatalf("ensure with a blank user: refused=%t", errors.Is(err, store.ErrRefusal))
		}
		if _, _, err := st.GetTaskSubscription(ctx, x.Workspace, taskID, ""); !errors.Is(err, store.ErrRefusal) {
			t.Fatalf("read with a blank user: refused=%t", errors.Is(err, store.ErrRefusal))
		}
		if _, err := st.ListTaskSubscriptions(ctx, x.Workspace, ""); !errors.Is(err, store.ErrRefusal) {
			t.Fatalf("list with a blank task: refused=%t", errors.Is(err, store.ErrRefusal))
		}
		got, ok = get("read after refused writes", x.Workspace, taskID, owner.ID)
		want("read after refused writes", got, ok, taskID, owner.ID, store.TaskSubscriptionSubscribed, second)
		if rows := list("rows after refused writes", x.Workspace, taskID); len(rows) != 1 {
			t.Fatalf("rows after refused writes: count=%d, want 1", len(rows))
		}
	})

	t.Run("ListTask", func(t *testing.T) {
		taskID := newTask()
		otherTask := newTask()
		foreignTask := core.NewTaskID()
		if err := st.CreateTask(foreignCtx, core.Task{ID: foreignTask, Workspace: foreign, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + foreignTask, State: core.TaskRunning, CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal("create the foreign task: unexpected error")
		}
		if rows := list("empty task", x.Workspace, taskID); len(rows) != 0 {
			t.Fatalf("empty task: count=%d", len(rows))
		}
		at := taskSubscriptionTime(0)
		set("owner unsubscribed", taskID, owner.ID, store.TaskSubscriptionUnsubscribed, at)
		set("member subscribed", taskID, member.ID, store.TaskSubscriptionSubscribed, at)
		set("other task", otherTask, owner.ID, store.TaskSubscriptionSubscribed, at)
		if _, err := st.SetTaskSubscription(foreignCtx, foreign, foreignTask, owner.ID, store.TaskSubscriptionSubscribed, at); err != nil {
			t.Fatal("foreign set: unexpected error")
		}

		rows := list("task rows", x.Workspace, taskID)
		if len(rows) != 2 {
			t.Fatalf("task rows: count=%d, want 2", len(rows))
		}
		states := map[string]string{}
		for _, row := range rows {
			if row.WorkspaceID != x.Workspace || row.TaskID != taskID {
				t.Fatal("task rows: a row of another workspace or task is listed")
			}
			states[row.UserID] = row.State
		}
		if states[owner.ID] != store.TaskSubscriptionUnsubscribed || states[member.ID] != store.TaskSubscriptionSubscribed {
			t.Fatalf("task rows: owner unsubscribed=%t member subscribed=%t", states[owner.ID] == store.TaskSubscriptionUnsubscribed, states[member.ID] == store.TaskSubscriptionSubscribed)
		}
		if other := list("other task rows", x.Workspace, otherTask); len(other) != 1 || other[0].UserID != owner.ID || other[0].State != store.TaskSubscriptionSubscribed {
			t.Fatalf("other task rows: count=%d", len(other))
		}
		// The same task ID under another workspace, and a foreign task under
		// this workspace, read nothing.
		if crossed := list("task under the foreign workspace", foreign, taskID); len(crossed) != 0 {
			t.Fatalf("task under the foreign workspace: count=%d", len(crossed))
		}
		if crossed := list("foreign task under this workspace", x.Workspace, foreignTask); len(crossed) != 0 {
			t.Fatalf("foreign task under this workspace: count=%d", len(crossed))
		}
		if _, ok := get("owner on the foreign workspace key", foreign, taskID, owner.ID); ok {
			t.Fatal("owner on the foreign workspace key: held=true")
		}
		foreignRows, err := st.ListTaskSubscriptions(foreignCtx, foreign, foreignTask)
		noNotificationError(t, "foreign rows", err)
		if len(foreignRows) != 1 || foreignRows[0].WorkspaceID != foreign || foreignRows[0].UserID != owner.ID {
			t.Fatalf("foreign rows: count=%d", len(foreignRows))
		}
		// One person's row is not another's.
		if got, ok := get("member row", x.Workspace, taskID, member.ID); !ok || got.State != store.TaskSubscriptionSubscribed {
			t.Fatalf("member row: held=%t", ok)
		}
		if _, ok := get("member on the other task", x.Workspace, otherTask, member.ID); ok {
			t.Fatal("member on the other task: held=true")
		}
	})

	t.Run("EnsureAbsent", func(t *testing.T) {
		for _, override := range []bool{false, true} {
			taskID := newTask()
			at := taskSubscriptionTime(0)
			ensure("ensure on an absent row", taskID, owner.ID, override, at)
			got, ok := get("read after ensure", x.Workspace, taskID, owner.ID)
			want(fmt.Sprintf("ensure on an absent row (override=%t)", override), got, ok, taskID, owner.ID, store.TaskSubscriptionSubscribed, at)
			if rows := list("rows after ensure", x.Workspace, taskID); len(rows) != 1 {
				t.Fatalf("rows after ensure (override=%t): count=%d", override, len(rows))
			}
		}
	})

	t.Run("EnsurePreservesUnsubscribe", func(t *testing.T) {
		taskID := newTask()
		at := taskSubscriptionTime(0)
		set("explicit unsubscribe", taskID, owner.ID, store.TaskSubscriptionUnsubscribed, at)
		ensure("ensure without override", taskID, owner.ID, false, at.Add(time.Hour))
		got, ok := get("read after ensure without override", x.Workspace, taskID, owner.ID)
		want("ensure without override", got, ok, taskID, owner.ID, store.TaskSubscriptionUnsubscribed, at)
	})

	t.Run("EnsureOverridesUnsubscribe", func(t *testing.T) {
		taskID := newTask()
		at := taskSubscriptionTime(0)
		set("explicit unsubscribe", taskID, owner.ID, store.TaskSubscriptionUnsubscribed, at)
		later := at.Add(time.Hour)
		ensure("ensure with override", taskID, owner.ID, true, later)
		got, ok := get("read after ensure with override", x.Workspace, taskID, owner.ID)
		want("ensure with override", got, ok, taskID, owner.ID, store.TaskSubscriptionSubscribed, later)
	})

	t.Run("EnsureSubscribedNoop", func(t *testing.T) {
		taskID := newTask()
		at := taskSubscriptionTime(0)
		set("explicit subscribe", taskID, owner.ID, store.TaskSubscriptionSubscribed, at)
		for _, override := range []bool{false, true} {
			ensure("ensure on a subscribed row", taskID, owner.ID, override, at.Add(time.Hour))
			got, ok := get("read after ensure on a subscribed row", x.Workspace, taskID, owner.ID)
			want(fmt.Sprintf("ensure on a subscribed row (override=%t)", override), got, ok, taskID, owner.ID, store.TaskSubscriptionSubscribed, at)
		}
		if rows := list("rows after ensures", x.Workspace, taskID); len(rows) != 1 {
			t.Fatalf("rows after ensures: count=%d", len(rows))
		}
	})

	t.Run("ConcurrentEnsureAndSet", func(t *testing.T) {
		taskID := newTask()
		const writers = 8
		var (
			wg     sync.WaitGroup
			mu     sync.Mutex
			failed int
		)
		for i := range writers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				at := taskSubscriptionTime(time.Duration(i) * time.Second)
				var err error
				switch i % 3 {
				case 0:
					err = st.EnsureTaskSubscription(ctx, x.Workspace, taskID, owner.ID, false, at)
				case 1:
					err = st.EnsureTaskSubscription(ctx, x.Workspace, taskID, owner.ID, true, at)
				default:
					_, err = st.SetTaskSubscription(ctx, x.Workspace, taskID, owner.ID, store.TaskSubscriptionUnsubscribed, at)
				}
				if err != nil {
					mu.Lock()
					failed++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if failed != 0 {
			t.Fatalf("concurrent writers: %d of %d failed", failed, writers)
		}
		rows := list("rows after concurrent writers", x.Workspace, taskID)
		if len(rows) != 1 || rows[0].UserID != owner.ID {
			t.Fatalf("rows after concurrent writers: count=%d, want 1", len(rows))
		}
		if rows[0].State != store.TaskSubscriptionSubscribed && rows[0].State != store.TaskSubscriptionUnsubscribed {
			t.Fatal("rows after concurrent writers: the state is outside the closed set")
		}
	})
}

// runNotificationForumCategory proves the store side of the forum category:
// the store keeps a five-key set exactly as saved, so the Go read decides
// the legacy forum default, and it keeps a six-key set and a forum digest
// entry like any other (component-operator-notifications v5 invariant 4,
// State and failure; DEC-171(2)).
func runNotificationForumCategory(t *testing.T, x Fixture) {
	st := x.Backend
	ctx, _ := notificationOwner(t, x)
	owner := notificationMember(t, x, ctx, "notifications-forum@example.test", x.Workspace, core.WorkspaceRoleViewer)
	legacy := notificationPreferenceSet("immediate", "all", 9, nil)
	if len(legacy.Categories) != 5 {
		t.Fatalf("legacy set: count=%d, want 5", len(legacy.Categories))
	}
	saved, err := st.PutNotificationPreferences(ctx, owner.ID, 0, legacy)
	noNotificationError(t, "save a five-key set", err)
	for range 2 {
		got, err := st.GetNotificationPreferences(ctx, owner.ID)
		noNotificationError(t, "read a five-key set", err)
		if _, held := got.Categories["forum"]; held || got.Version != saved.Version || !sameNotificationPreferences(got, legacy) {
			t.Fatalf("read a five-key set: forum key=%t version=%d same=%t", held, got.Version, sameNotificationPreferences(got, legacy))
		}
	}
	six := notificationPreferenceSet("immediate", "all", 9, nil)
	six.Categories["forum"] = "off"
	saved, err = st.PutNotificationPreferences(ctx, owner.ID, saved.Version, six)
	noNotificationError(t, "save a six-key set", err)
	got, err := st.GetNotificationPreferences(ctx, owner.ID)
	noNotificationError(t, "read a six-key set", err)
	if got.Version != 2 || saved.Version != 2 || got.Categories["forum"] != "off" || !sameNotificationPreferences(got, six) {
		t.Fatalf("read a six-key set: version=%d forum off=%t same=%t", got.Version, got.Categories["forum"] == "off", sameNotificationPreferences(got, six))
	}

	at := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	entry := store.NotificationDigestEntry{
		UserID: owner.ID, WorkspaceID: x.Workspace, Category: "forum", SourceEventKey: x.Workspace + ":forum.comment_created:fcm_1",
		SubjectType: "forum_thread", SubjectID: "fth_1", Title: "Release plan", Summary: "New reply from Owner.",
		TargetPath: "/w/" + x.Workspace + "/forum/fth_1", CreatedAt: at.Add(-time.Hour), DeliverAfter: at,
	}
	inserted, err := st.InsertNotificationDigestEntry(ctx, entry)
	noNotificationError(t, "insert a forum entry", err)
	if !inserted {
		t.Fatal("insert a forum entry: inserted=false")
	}
	inserted, err = st.InsertNotificationDigestEntry(ctx, entry)
	noNotificationError(t, "insert the forum entry again", err)
	if inserted {
		t.Fatal("insert the forum entry again: inserted=true")
	}
	due, err := st.ListDueNotificationDigestEntries(ctx, owner.ID, at)
	noNotificationError(t, "list the forum entry", err)
	if len(due) != 1 || due[0].Category != "forum" || due[0].SubjectType != "forum_thread" || due[0].SubjectID != "fth_1" || due[0].TargetPath != entry.TargetPath {
		t.Fatalf("list the forum entry: count=%d", len(due))
	}
	unknown := entry
	unknown.Category = "forums"
	unknown.SourceEventKey += ":unknown"
	if _, err := st.InsertNotificationDigestEntry(ctx, unknown); !errors.Is(err, store.ErrRefusal) {
		t.Fatalf("insert an unknown category: refused=%t", errors.Is(err, store.ErrRefusal))
	}
}
