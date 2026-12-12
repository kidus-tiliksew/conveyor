package storetest

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func companionAgent(handle string) store.CompanionAgentInput {
	return store.CompanionAgentInput{Handle: handle, DisplayName: "Agent " + handle, RoleSummary: "Reviews " + handle}
}

func companionAgentHandles(agents []store.CompanionAgent) []string {
	handles := make([]string, 0, len(agents))
	for _, agent := range agents {
		handles = append(handles, agent.Handle)
	}
	return handles
}

func (f *companionFixture) requireRoster(t *testing.T, companionID string, want ...string) {
	t.Helper()
	got, err := f.Backend.GetCompanionConnection(f.Context, f.Workspace, companionID)
	requireOK(t, err)
	if want == nil {
		want = []string{}
	}
	if !slices.Equal(got.RosterHandles, want) {
		t.Fatalf("roster handles of %s = %v, want %v", companionID, got.RosterHandles, want)
	}
}

func runCompanionHandleConflictKeepsRoster(t *testing.T, f companionFixture) {
	st := f.Backend
	first := f.create(t, "First", store.CompanionConnectionInput{})
	second := f.create(t, "Second", store.CompanionConnectionInput{})
	agents, err := st.ReplaceCompanionRoster(f.ctx, f.Workspace, first.ID, []store.CompanionAgentInput{companionAgent("zeta"), {Handle: "alpha", DisplayName: "Alpha", RoleSummary: "", IsAdmin: true}})
	requireOK(t, err)
	if !slices.Equal(companionAgentHandles(agents), []string{"alpha", "zeta"}) || !agents[0].IsAdmin || agents[0].CompanionName != "First" || agents[0].CompanionID != first.ID {
		t.Fatalf("replaced roster = %+v", agents)
	}
	_, err = st.ReplaceCompanionRoster(f.ctx, f.Workspace, second.ID, []store.CompanionAgentInput{companionAgent("beta")})
	requireOK(t, err)
	before := companionAuditKinds(f.audits(t, second.ID))
	// The whole sync is refused when one handle is another connection's.
	if _, err := st.ReplaceCompanionRoster(f.ctx, f.Workspace, second.ID, []store.CompanionAgentInput{companionAgent("gamma"), companionAgent("zeta")}); !errors.Is(err, store.ErrCompanionHandleConflict) {
		t.Fatalf("a taken handle err=%v, want ErrCompanionHandleConflict", err)
	}
	f.requireRoster(t, second.ID, "beta")
	f.requireRoster(t, first.ID, "alpha", "zeta")
	if after := companionAuditKinds(f.audits(t, second.ID)); !slices.Equal(after, before) {
		t.Fatalf("a refused sync appended audit: %v", after)
	}
	// An invalid roster changes nothing either.
	for _, invalid := range []store.CompanionAgentInput{companionAgent("Bad Handle"), {Handle: "nul-name", DisplayName: "A\x00B"}, {Handle: "nul-role", DisplayName: "A", RoleSummary: "A\x00B"}} {
		if _, err := st.ReplaceCompanionRoster(f.ctx, f.Workspace, second.ID, []store.CompanionAgentInput{invalid}); !errors.Is(err, store.ErrCompanionValidation) {
			t.Fatalf("an invalid roster entry %q err=%v", invalid.Handle, err)
		}
	}
	f.requireRoster(t, second.ID, "beta")
	// A connection may replace its own handles, and an empty roster clears it.
	_, err = st.ReplaceCompanionRoster(f.ctx, f.Workspace, first.ID, []store.CompanionAgentInput{companionAgent("zeta"), companionAgent("eta")})
	requireOK(t, err)
	f.requireRoster(t, first.ID, "eta", "zeta")
	listed, err := st.ListCompanionAgents(f.Context, f.Workspace)
	requireOK(t, err)
	if !slices.Equal(companionAgentHandles(listed), []string{"beta", "eta", "zeta"}) {
		t.Fatalf("listed agents = %v", companionAgentHandles(listed))
	}
	agent, err := st.GetCompanionAgent(f.Context, f.Workspace, first.ID, "zeta")
	requireOK(t, err)
	if agent != (store.CompanionAgent{CompanionID: first.ID, CompanionName: "First", Handle: "zeta", DisplayName: "Agent zeta", RoleSummary: "Reviews zeta"}) {
		t.Fatalf("agent = %+v", agent)
	}
	for _, handle := range []string{"beta", "alpha", "missing"} {
		if _, err := st.GetCompanionAgent(f.Context, f.Workspace, first.ID, handle); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("handle %q of another or no roster err=%v", handle, err)
		}
	}
	_, err = st.ReplaceCompanionRoster(f.ctx, f.Workspace, first.ID, nil)
	requireOK(t, err)
	f.requireRoster(t, first.ID)
	// The freed handle is now available to the other connection.
	_, err = st.ReplaceCompanionRoster(f.ctx, f.Workspace, second.ID, []store.CompanionAgentInput{companionAgent("zeta")})
	requireOK(t, err)
	f.requireRoster(t, second.ID, "zeta")
	synced := f.audits(t, first.ID)
	if kinds := companionAuditKinds(synced); !slices.Equal(kinds, []string{store.CompanionCreatedEvent, store.CompanionRosterSyncedEvent, store.CompanionRosterSyncedEvent, store.CompanionRosterSyncedEvent}) {
		t.Fatalf("roster audit = %v", kinds)
	}
	// The roster bound: 200 agents are stored, 201 are refused whole.
	full := make([]store.CompanionAgentInput, store.CompanionRosterMaxAgents)
	for i := range full {
		full[i] = companionAgent(fmt.Sprintf("bulk-%03d", i))
	}
	_, err = st.ReplaceCompanionRoster(f.ctx, f.Workspace, first.ID, full)
	requireOK(t, err)
	if got, err := st.GetCompanionConnection(f.Context, f.Workspace, first.ID); err != nil || len(got.RosterHandles) != store.CompanionRosterMaxAgents {
		t.Fatalf("a 200-agent roster holds %d handles err=%v", len(got.RosterHandles), err)
	}
	if _, err := st.ReplaceCompanionRoster(f.ctx, f.Workspace, first.ID, append(full, companionAgent("bulk-extra"))); !errors.Is(err, store.ErrCompanionValidation) {
		t.Fatalf("a 201-agent roster err=%v", err)
	}
	if got, err := st.GetCompanionConnection(f.Context, f.Workspace, first.ID); err != nil || len(got.RosterHandles) != store.CompanionRosterMaxAgents {
		t.Fatalf("a refused roster changed the stored one: %d handles err=%v", len(got.RosterHandles), err)
	}
	if _, err := st.ReplaceCompanionRoster(f.ctx, f.Workspace, "cmp_ffffffffffffffffffffffff", nil); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an unknown connection err=%v", err)
	}
}

func runCompanionDuplicateHandleWithinRoster(t *testing.T, f companionFixture) {
	st := f.Backend
	issued := f.create(t, "Duplicates", store.CompanionConnectionInput{})
	_, err := st.ReplaceCompanionRoster(f.ctx, f.Workspace, issued.ID, []store.CompanionAgentInput{companionAgent("kept")})
	requireOK(t, err)
	if _, err := st.ReplaceCompanionRoster(f.ctx, f.Workspace, issued.ID, []store.CompanionAgentInput{companionAgent("twice"), companionAgent("twice")}); !errors.Is(err, store.ErrCompanionHandleConflict) {
		t.Fatalf("a repeated handle err=%v, want ErrCompanionHandleConflict", err)
	}
	f.requireRoster(t, issued.ID, "kept")
	if kinds := companionAuditKinds(f.audits(t, issued.ID)); len(kinds) != 2 {
		t.Fatalf("a refused sync appended audit: %v", kinds)
	}
}

func runCompanionConcurrentRosterConflict(t *testing.T, f companionFixture) {
	st := f.Backend
	left := f.create(t, "Left", store.CompanionConnectionInput{})
	right := f.create(t, "Right", store.CompanionConnectionInput{})
	_, err := st.ReplaceCompanionRoster(f.ctx, f.Workspace, left.ID, []store.CompanionAgentInput{companionAgent("left-old")})
	requireOK(t, err)
	_, err = st.ReplaceCompanionRoster(f.ctx, f.Workspace, right.ID, []store.CompanionAgentInput{companionAgent("right-old")})
	requireOK(t, err)
	for round := range 4 {
		contested := fmt.Sprintf("contested-%d", round)
		var wg sync.WaitGroup
		results := map[string]error{}
		var mu sync.Mutex
		for _, c := range []struct{ id, own string }{{left.ID, "left-old"}, {right.ID, "right-old"}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := st.ReplaceCompanionRoster(f.ctx, f.Workspace, c.id, []store.CompanionAgentInput{companionAgent(c.own), companionAgent(contested)})
				mu.Lock()
				results[c.id] = err
				mu.Unlock()
			}()
		}
		wg.Wait()
		winners := 0
		for id, err := range results {
			switch {
			case err == nil:
				winners++
			case errors.Is(err, store.ErrCompanionHandleConflict):
				// The loser keeps its previous roster: its own handle and
				// never the contested one.
				own := "left-old"
				if id == right.ID {
					own = "right-old"
				}
				got, err := st.GetCompanionConnection(f.Context, f.Workspace, id)
				requireOK(t, err)
				if !slices.Contains(got.RosterHandles, own) || slices.Contains(got.RosterHandles, contested) {
					t.Fatalf("round %d: the loser's roster = %v", round, got.RosterHandles)
				}
			default:
				t.Fatalf("round %d: a racing sync failed with %v", round, err)
			}
		}
		if winners != 1 {
			t.Fatalf("round %d: winners=%d, want exactly one", round, winners)
		}
		agents, err := st.ListCompanionAgents(f.Context, f.Workspace)
		requireOK(t, err)
		holders := 0
		for _, agent := range agents {
			if agent.Handle == contested {
				holders++
			}
		}
		if holders != 1 || !slices.Contains(companionAgentHandles(agents), "left-old") || !slices.Contains(companionAgentHandles(agents), "right-old") {
			t.Fatalf("round %d: agents = %v", round, companionAgentHandles(agents))
		}
	}
}

func runCompanionRevokeReleasesHandle(t *testing.T, f companionFixture) {
	st := f.Backend
	gone := f.create(t, "Gone", store.CompanionConnectionInput{})
	heir := f.create(t, "Heir", store.CompanionConnectionInput{})
	_, err := st.ReplaceCompanionRoster(f.ctx, f.Workspace, gone.ID, []store.CompanionAgentInput{companionAgent("shared"), companionAgent("solo")})
	requireOK(t, err)
	if _, err := st.ReplaceCompanionRoster(f.ctx, f.Workspace, heir.ID, []store.CompanionAgentInput{companionAgent("shared")}); !errors.Is(err, store.ErrCompanionHandleConflict) {
		t.Fatalf("a held handle err=%v", err)
	}
	revoked, err := st.RevokeCompanionConnection(f.ctx, f.Workspace, gone.ID)
	requireOK(t, err)
	if len(revoked.RosterHandles) != 0 {
		t.Fatalf("a revoked connection shows handles %v", revoked.RosterHandles)
	}
	agents, err := st.ListCompanionAgents(f.Context, f.Workspace)
	requireOK(t, err)
	if len(agents) != 0 {
		t.Fatalf("active reads list a revoked roster: %v", companionAgentHandles(agents))
	}
	if _, err := st.GetCompanionAgent(f.Context, f.Workspace, gone.ID, "solo"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a revoked connection's agent err=%v", err)
	}
	// A revoked connection takes no roster sync and reads no events.
	if _, err := st.ReplaceCompanionRoster(f.ctx, f.Workspace, gone.ID, []store.CompanionAgentInput{companionAgent("solo")}); !errors.Is(err, store.ErrCompanionUnauthorized) {
		t.Fatalf("a revoked sync err=%v", err)
	}
	if _, err := st.ListCompanionEvents(f.Context, f.Workspace, gone.ID, "", 0); !errors.Is(err, store.ErrCompanionUnauthorized) {
		t.Fatalf("a revoked feed read err=%v", err)
	}
	// Another connection can now claim the released handle.
	_, err = st.ReplaceCompanionRoster(f.ctx, f.Workspace, heir.ID, []store.CompanionAgentInput{companionAgent("shared")})
	requireOK(t, err)
	agents, err = st.ListCompanionAgents(f.Context, f.Workspace)
	requireOK(t, err)
	if len(agents) != 1 || agents[0].CompanionID != heir.ID || agents[0].Handle != "shared" {
		t.Fatalf("agents after the heir's sync = %+v", agents)
	}
	// History stays readable: the record, its revocation, and its audit.
	got, err := st.GetCompanionConnection(f.Context, f.Workspace, gone.ID)
	requireOK(t, err)
	if got.Active() || got.Name != "Gone" {
		t.Fatalf("the revoked record = %+v", got)
	}
	list, err := st.ListCompanionConnections(f.Context, f.Workspace)
	requireOK(t, err)
	if len(list) != 2 {
		t.Fatalf("the list holds %d connections, want the revoked one too", len(list))
	}
	if kinds := companionAuditKinds(f.audits(t, gone.ID)); !slices.Equal(kinds, []string{store.CompanionCreatedEvent, store.CompanionRosterSyncedEvent, store.CompanionRevokedEvent}) {
		t.Fatalf("audit = %v", kinds)
	}
}
