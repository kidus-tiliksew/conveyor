package storetest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// runWorkspaceArchive proves that an archive hides and freezes one workspace
// without changing what it holds, and that a restore gives everything back.
// Each access case asks the same question before the archive, during it, and
// after the restore, and asks it of a second workspace that stays live.
func runWorkspaceArchive(t *testing.T, factory Factory) {
	if !factory.Capabilities.Identity || !factory.Capabilities.Membership || !factory.Capabilities.Tokens {
		t.Skip("factory does not report this capability")
	}
	for _, c := range []struct {
		name string
		run  func(*testing.T, archiveFixture)
	}{
		{"State", runArchiveState},
		{"Event", runArchiveEvent},
		{"Notice", runArchiveNotice},
		{"Atomic", runArchiveAtomic},
		{"Repeat", runArchiveRepeat},
		{"LastOperator", runArchiveLastOperator},
		{"Preserve", runArchivePreserve},
		{"Role", runArchiveRole},
		{"Users", runArchiveUsers},
		{"Deployment", runArchiveDeployment},
		{"List", runArchiveList},
		{"Recipients", runArchiveRecipients},
		{"Key", runArchiveKey},
		{"Reply", runArchiveReply},
		{"Hook", runArchiveHook},
		{"Invite", runArchiveInvite},
		{"Preview", runArchivePreview},
		{"Names", runArchiveNames},
		{"RunStates", runArchiveRunStates},
		{"Runs", runArchiveRuns},
		{"Validate", runArchiveValidate},
		{"Bootstrap", runArchiveBootstrap},
	} {
		t.Run(c.name, func(t *testing.T) { c.run(t, newArchiveFixture(t, factory)) })
	}
	t.Run("Race", func(t *testing.T) { runArchiveRace(t, factory) })
	t.Run("Derived", func(t *testing.T) { runArchiveDerived(t, factory) })
	t.Run("Companion", func(t *testing.T) { runArchiveCompanion(t, factory) })
}

// archiveFixture is a workspace with one operator, and a second workspace of
// the same operator that no case archives.
type archiveFixture struct {
	Fixture
	ctx   context.Context
	owner core.IdentityUser
	live  string
}

func newArchiveFixture(t *testing.T, factory Factory) archiveFixture {
	t.Helper()
	x := factory.fresh(t, nil)
	ctx, owner := bootstrapOwner(t, x)
	f := archiveFixture{Fixture: x, ctx: ctx, owner: owner, live: x.Workspace + "-live"}
	f.create(t, ctx, f.live, "Live "+f.live)
	return f
}

func (f archiveFixture) create(t *testing.T, ctx context.Context, id, name string) {
	t.Helper()
	_, err := f.Backend.CreateWorkspace(ctx, id, name, &config.Config{Workspace: id, Repos: f.Config.Repos})
	requireOK(t, err)
}

func (f archiveFixture) as(user core.IdentityUser) context.Context {
	return userContext(f.Context, user.ID)
}

func (f archiveFixture) member(t *testing.T, name, workspace string, role core.WorkspaceRole) core.IdentityUser {
	t.Helper()
	return memberWith(t, f.Backend, f.ctx, name+"@example.test", workspace, role)
}

func (f archiveFixture) archive(t *testing.T) store.WorkspaceArchiveState {
	t.Helper()
	state, err := f.Backend.ArchiveWorkspace(f.ctx, f.Workspace, f.Workspace)
	requireOK(t, err)
	if !state.Changed || !state.Archived {
		t.Fatalf("archive = %+v, want a change to archived", state)
	}
	return state
}

func (f archiveFixture) restore(t *testing.T) {
	t.Helper()
	state, err := f.Backend.RestoreWorkspace(f.ctx, f.Workspace)
	requireOK(t, err)
	if !state.Changed || state.Archived || !state.ArchivedAt.IsZero() || state.ArchivedBy != "" {
		t.Fatalf("restore = %+v, want a change to live with no archive time or person", state)
	}
}

// cycle runs probe while the workspace is live, archived, and restored. Each
// probe first shows its allowed answer, so a refusal during the archive never
// comes from a probe that cannot succeed.
func (f archiveFixture) cycle(t *testing.T, probe func(t *testing.T, phase string, archived bool)) {
	t.Helper()
	probe(t, "before the archive", false)
	f.archive(t)
	probe(t, "during the archive", true)
	f.restore(t)
	probe(t, "after the restore", false)
}

func (f archiveFixture) archiveEvents(t *testing.T, workspace string) []core.Event {
	t.Helper()
	return append(workspaceEventsOf(t, f.Fixture, workspace, store.WorkspaceArchivedEvent), workspaceEventsOf(t, f.Fixture, workspace, store.WorkspaceRestoredEvent)...)
}

func requireArchiveNotFound(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("%s: err=%v, want ErrNotFound", what, err)
	}
}

func runArchiveState(t *testing.T, f archiveFixture) {
	st := f.Backend
	require := func(phase string, id string, want bool) {
		t.Helper()
		if got, err := st.WorkspaceArchived(f.ctx, id); err != nil || got != want {
			t.Fatalf("%s: archived(%s)=%t err=%v, want %t", phase, id, got, err, want)
		}
	}
	ordinary, err := st.GetWorkspace(f.ctx, f.Workspace)
	requireOK(t, err)
	all, err := st.ListWorkspaces(f.ctx)
	requireOK(t, err)
	if rows, err := st.ListArchivedWorkspaces(f.ctx); err != nil || len(rows) != 0 {
		t.Fatalf("archived list before = %+v err=%v, want none", rows, err)
	}
	require("before", f.Workspace, false)
	before := time.Now().UTC().Truncate(time.Microsecond)
	state := f.archive(t)
	after := time.Now().UTC()
	if state.ID != f.Workspace || state.ArchivedBy != f.owner.ID || state.ArchivedAt.Before(before) || state.ArchivedAt.After(after) || state.ArchivedAt.Location() != time.UTC {
		t.Fatalf("archived state = %+v, want this owner between %s and %s in UTC", state, before, after)
	}
	require("during", f.Workspace, true)
	require("during", f.live, false)
	rows, err := st.ListArchivedWorkspaces(f.ctx)
	requireOK(t, err)
	want := store.ArchivedWorkspace{ID: f.Workspace, Name: f.Workspace, ArchivedAt: state.ArchivedAt, ArchivedBy: f.owner.ID, ArchivedByName: "Owner"}
	if len(rows) != 1 || !rows[0].ArchivedAt.Equal(want.ArchivedAt) {
		t.Fatalf("archived list = %+v, want the stored time in %+v", rows, want)
	}
	if rows[0].ArchivedAt = want.ArchivedAt; rows[0] != want {
		t.Fatalf("archived row = %+v, want %+v", rows[0], want)
	}
	// The workspace registry keeps returning every workspace, and its record
	// gains no field.
	if got, err := st.GetWorkspace(f.ctx, f.Workspace); err != nil || got != ordinary {
		t.Fatalf("workspace record during = %+v err=%v, want %+v", got, err, ordinary)
	}
	if got, err := st.ListWorkspaces(f.ctx); err != nil || !reflect.DeepEqual(got, all) {
		t.Fatalf("workspace registry during = %+v err=%v, want %+v", got, err, all)
	}
	f.restore(t)
	require("after", f.Workspace, false)
	if rows, err := st.ListArchivedWorkspaces(f.ctx); err != nil || len(rows) != 0 {
		t.Fatalf("archived list after = %+v err=%v, want none", rows, err)
	}
	if _, err := st.WorkspaceArchived(f.ctx, f.Workspace+"-unknown"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown workspace: err=%v, want ErrNotFound", err)
	}
}

func runArchiveEvent(t *testing.T, f archiveFixture) {
	second := f.member(t, "second-operator", f.Workspace, core.WorkspaceRoleOperator)
	before := time.Now().UTC().Truncate(time.Microsecond)
	state, err := f.Backend.ArchiveWorkspace(f.as(second), f.Workspace, f.Workspace)
	requireOK(t, err)
	f.restore(t)
	after := time.Now().UTC()
	archived := workspaceEventsOf(t, f.Fixture, f.Workspace, store.WorkspaceArchivedEvent)
	restored := workspaceEventsOf(t, f.Fixture, f.Workspace, store.WorkspaceRestoredEvent)
	if len(archived) != 1 || len(restored) != 1 {
		t.Fatalf("events: archived=%d restored=%d, want one of each", len(archived), len(restored))
	}
	for _, check := range []struct {
		event  core.Event
		person string
	}{{archived[0], second.ID}, {restored[0], f.owner.ID}} {
		event := check.event
		if event.ActorID != store.UserActorID(check.person) || event.ActorRole != core.ActorUser || event.TaskID != "" || event.JobID != "" {
			t.Fatalf("%s actor=%s/%s task=%q, want %s and no task", event.Kind, event.ActorID, event.ActorRole, event.TaskID, store.UserActorID(check.person))
		}
		if event.At.Before(before) || event.At.After(after) {
			t.Fatalf("%s at %s, want between %s and %s", event.Kind, event.At, before, after)
		}
	}
	requirePayload(t, archived[0], map[string]any{"workspace_id": f.Workspace, "name": f.Workspace, "archived_by": second.ID, "archived_at": state.ArchivedAt.Format(time.RFC3339Nano)})
	requirePayload(t, restored[0], map[string]any{"workspace_id": f.Workspace, "name": f.Workspace, "restored_by": f.owner.ID})
	if foreign := f.archiveEvents(t, f.live); len(foreign) != 0 {
		t.Fatalf("the live workspace recorded %+v", foreign)
	}
}

// takeWorkspaceNotices drains the notices that a finished command raised. A
// command publishes after its commit and before it returns, so nothing is
// still on its way.
func takeWorkspaceNotices(s *changes.Subscription) []changes.Notice {
	var out []changes.Notice
	for {
		select {
		case notice := <-s.C():
			out = append(out, notice)
		default:
			return out
		}
	}
}

func runArchiveNotice(t *testing.T, f archiveFixture) {
	st := f.Backend
	viewer := f.member(t, "notice-viewer", f.Workspace, core.WorkspaceRoleViewer)
	notices := st.Changes().Subscribe(f.Workspace, changes.Workspace)
	defer notices.Close()
	tasks := st.Changes().Subscribe(f.Workspace, changes.Task)
	defer tasks.Close()
	want := []changes.Notice{{Workspace: f.Workspace, Kind: changes.Workspace}}
	require := func(what string, want []changes.Notice) {
		t.Helper()
		if got := takeWorkspaceNotices(notices); !slices.Equal(got, want) {
			t.Fatalf("%s raised %+v, want %+v", what, got, want)
		}
		if got := takeWorkspaceNotices(tasks); len(got) != 0 {
			t.Fatalf("%s raised task notices %+v", what, got)
		}
	}
	_, err := st.ArchiveWorkspace(f.as(viewer), f.Workspace, f.Workspace)
	requireArchiveNotFound(t, "a viewer's archive", err)
	require("a refused archive", nil)
	f.archive(t)
	require("the archive", want)
	if _, err := st.ArchiveWorkspace(f.ctx, f.Workspace, f.Workspace); err != nil {
		t.Fatal(err)
	}
	require("a repeated archive", nil)
	f.restore(t)
	require("the restore", want)
	if _, err := st.RestoreWorkspace(f.ctx, f.Workspace); err != nil {
		t.Fatal(err)
	}
	require("a repeated restore", nil)
}

// runArchiveAtomic fails each command after it prepared every write and
// before the commit. Nothing of it may stay.
func runArchiveAtomic(t *testing.T, f archiveFixture) {
	st := f.Backend
	injected := errors.New("injected failure before the commit")
	notices := st.Changes().Subscribe(f.Workspace, changes.Workspace)
	defer notices.Close()
	fails := func(act func(context.Context) (store.WorkspaceArchiveState, error), archived bool) {
		t.Helper()
		events := len(f.archiveEvents(t, f.Workspace))
		takeWorkspaceNotices(notices)
		reached := 0
		state, err := act(store.WithIdentityTestHook(f.ctx, func(stage string) error {
			if stage != store.IdentityHookWorkspaceArchiveBeforeCommit {
				return nil
			}
			reached++
			return injected
		}))
		if !errors.Is(err, injected) || state != (store.WorkspaceArchiveState{}) || reached != 1 {
			t.Fatalf("failed command = %+v err=%v after %d stops, want the injected failure once", state, err, reached)
		}
		if got, err := st.WorkspaceArchived(f.ctx, f.Workspace); err != nil || got != archived {
			t.Fatalf("archived=%t err=%v after the injected failure, want %t", got, err, archived)
		}
		if got := len(f.archiveEvents(t, f.Workspace)); got != events {
			t.Fatalf("events=%d after the injected failure, want %d", got, events)
		}
		if got := takeWorkspaceNotices(notices); len(got) != 0 {
			t.Fatalf("the injected failure raised %+v", got)
		}
	}
	fails(func(ctx context.Context) (store.WorkspaceArchiveState, error) {
		return st.ArchiveWorkspace(ctx, f.Workspace, f.Workspace)
	}, false)
	f.archive(t)
	fails(func(ctx context.Context) (store.WorkspaceArchiveState, error) {
		return st.RestoreWorkspace(ctx, f.Workspace)
	}, true)
	f.restore(t)
}

func runArchiveRepeat(t *testing.T, f archiveFixture) {
	st := f.Backend
	second := f.member(t, "repeat-operator", f.Workspace, core.WorkspaceRoleOperator)
	maintainer := f.member(t, "repeat-maintainer", f.Workspace, core.WorkspaceRoleMaintainer)
	outsider, err := st.ProvisionIdentityUser(f.ctx, "repeat-outsider@example.test", "Outsider")
	requireOK(t, err)
	refused := func(what string) {
		t.Helper()
		events := len(f.archiveEvents(t, f.Workspace))
		archived, err := st.WorkspaceArchived(f.ctx, f.Workspace)
		requireOK(t, err)
		for _, person := range []core.IdentityUser{maintainer, outsider} {
			_, err := st.ArchiveWorkspace(f.as(person), f.Workspace, f.Workspace)
			requireArchiveNotFound(t, what+" archive by "+person.Email, err)
			_, err = st.RestoreWorkspace(f.as(person), f.Workspace)
			requireArchiveNotFound(t, what+" restore by "+person.Email, err)
			if rows, err := st.ListArchivedWorkspaces(f.as(person)); err != nil || len(rows) != 0 {
				t.Fatalf("%s list by %s = %+v err=%v, want none", what, person.Email, rows, err)
			}
		}
		_, err = st.ArchiveWorkspace(f.ctx, f.Workspace+"-unknown", f.Workspace+"-unknown")
		requireArchiveNotFound(t, what+" archive of an unknown workspace", err)
		_, err = st.RestoreWorkspace(f.ctx, f.Workspace+"-unknown")
		requireArchiveNotFound(t, what+" restore of an unknown workspace", err)
		now, err := st.WorkspaceArchived(f.ctx, f.Workspace)
		requireOK(t, err)
		if got := len(f.archiveEvents(t, f.Workspace)); got != events || now != archived {
			t.Fatalf("%s refusals changed archived=%t to %t and events=%d to %d", what, archived, now, events, got)
		}
	}
	repeated := func(what string, state store.WorkspaceArchiveState, err error, want store.WorkspaceArchiveState, events int) {
		t.Helper()
		requireOK(t, err)
		if got := len(f.archiveEvents(t, f.Workspace)); got != events {
			t.Fatalf("%s: events=%d, want %d: a second event for one change", what, got, events)
		}
		if state.Changed || state.ID != want.ID || state.Archived != want.Archived || !state.ArchivedAt.Equal(want.ArchivedAt) || state.ArchivedBy != want.ArchivedBy {
			t.Fatalf("%s = %+v, want the unchanged state %+v", what, state, want)
		}
	}
	refused("live")
	for _, name := range []string{"", strings.ToUpper(f.Workspace), " " + f.Workspace, f.Workspace + " ", f.live} {
		if _, err := st.ArchiveWorkspace(f.ctx, f.Workspace, name); !errors.Is(err, store.ErrWorkspaceNameMismatch) {
			t.Fatalf("the typed name %q: err=%v, want ErrWorkspaceNameMismatch", name, err)
		}
	}
	state, err := st.RestoreWorkspace(f.ctx, f.Workspace)
	repeated("restore of a live workspace", state, err, store.WorkspaceArchiveState{ID: f.Workspace}, 0)
	first := f.archive(t)
	refused("archived")
	state, err = st.ArchiveWorkspace(f.as(second), f.Workspace, f.Workspace)
	repeated("a second operator's archive", state, err, first, 1)
	state, err = st.RestoreWorkspace(f.as(second), f.Workspace)
	requireOK(t, err)
	if !state.Changed || state.Archived {
		t.Fatalf("a second operator's restore = %+v, want a change to live", state)
	}
	state, err = st.RestoreWorkspace(f.ctx, f.Workspace)
	repeated("a repeated restore", state, err, store.WorkspaceArchiveState{ID: f.Workspace}, 2)

	// The recorded person is the owner of the verified credential, so an actor
	// that is not that person is refused before anything is read.
	for name, ctx := range map[string]context.Context{
		"no credential":  store.WithActor(f.Context, store.Actor{ID: store.UserActorID(f.owner.ID), Role: core.ActorUser}),
		"another person": store.WithActor(f.ctx, store.Actor{ID: store.UserActorID(second.ID), Role: core.ActorUser}),
		"the system":     store.WithActor(f.ctx, store.SystemActor()),
	} {
		if _, err := st.ArchiveWorkspace(ctx, f.Workspace, f.Workspace); err == nil || errors.Is(err, store.ErrNotFound) {
			t.Fatalf("archive with %s: err=%v, want an actor refusal", name, err)
		}
		if _, err := st.ListArchivedWorkspaces(ctx); err == nil {
			t.Fatalf("list with %s succeeded", name)
		}
	}
	if archived, err := st.WorkspaceArchived(f.ctx, f.Workspace); err != nil || archived {
		t.Fatalf("archived=%t err=%v after the actor refusals", archived, err)
	}
}

// archiveRace runs two commands on one workspace so that the second asks for
// the lock while the first holds it, and returns both errors.
func archiveRace(t *testing.T, f archiveFixture, first, second func(context.Context) error) (error, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	holding, release, asking := make(chan struct{}), make(chan struct{}), make(chan struct{})
	firstDone, secondDone := make(chan error, 1), make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		firstDone <- first(store.WithIdentityTestHook(f.ctx, func(stage string) error {
			if stage == store.IdentityHookWorkspaceArchiveLocked {
				close(holding)
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		}))
	}()
	wait := func(what string, reached <-chan struct{}) {
		t.Helper()
		select {
		case <-reached:
		case <-ctx.Done():
			t.Fatalf("%s: %v", what, ctx.Err())
		}
	}
	wait("the first command never held the lock", holding)
	go func() {
		err := second(store.WithIdentityTestHook(f.ctx, func(stage string) error {
			if stage == store.IdentityHookWorkspaceArchiveLocking {
				close(asking)
			}
			return nil
		}))
		close(finished)
		secondDone <- err
	}()
	if f.AwaitWorkspaceLockWait != nil {
		f.AwaitWorkspaceLockWait(t, ctx, f.Workspace, finished)
	} else {
		wait("the second command never asked for the lock", asking)
	}
	close(release)
	return <-firstDone, <-secondDone
}

func runArchiveRace(t *testing.T, factory Factory) {
	for _, archiving := range []bool{true, false} {
		t.Run(fmt.Sprintf("archive=%t", archiving), func(t *testing.T) {
			f := newArchiveFixture(t, factory)
			rival := f.member(t, "race-operator", f.Workspace, core.WorkspaceRoleOperator)
			kind := store.WorkspaceArchivedEvent
			if !archiving {
				kind = store.WorkspaceRestoredEvent
				f.archive(t)
			}
			var states [2]store.WorkspaceArchiveState
			act := func(i int, person string) func(context.Context) error {
				return func(ctx context.Context) (err error) {
					ctx = userContext(ctx, person)
					if archiving {
						states[i], err = f.Backend.ArchiveWorkspace(ctx, f.Workspace, f.Workspace)
					} else {
						states[i], err = f.Backend.RestoreWorkspace(ctx, f.Workspace)
					}
					return err
				}
			}
			firstErr, secondErr := archiveRace(t, f, act(0, rival.ID), act(1, f.owner.ID))
			requireOK(t, firstErr)
			requireOK(t, secondErr)
			if !states[0].Changed || states[1].Changed {
				t.Fatalf("two winners or none: first=%+v second=%+v, want only the first to change the state", states[0], states[1])
			}
			events := workspaceEventsOf(t, f.Fixture, f.Workspace, kind)
			if len(events) != 1 || events[0].ActorID != store.UserActorID(rival.ID) {
				t.Fatalf("events = %+v, want one by the winner %s", events, rival.ID)
			}
			if archiving && (states[1].ArchivedBy != rival.ID || !states[1].ArchivedAt.Equal(states[0].ArchivedAt)) {
				t.Fatalf("the losing command reports %+v, want the winner's %+v", states[1], states[0])
			}
			if got, err := f.Backend.WorkspaceArchived(f.ctx, f.Workspace); err != nil || got != archiving {
				t.Fatalf("archived=%t err=%v, want %t", got, err, archiving)
			}
		})
	}
	// A role change that waits for an archive meets the archived workspace, so
	// it cannot take away the operator who can restore it.
	t.Run("demotion", func(t *testing.T) {
		f := newArchiveFixture(t, factory)
		rival := f.member(t, "race-demoter", f.Workspace, core.WorkspaceRoleOperator)
		asked := make(chan struct{})
		archive := func(ctx context.Context) error {
			_, err := f.Backend.ArchiveWorkspace(ctx, f.Workspace, f.Workspace)
			return err
		}
		demote := func(ctx context.Context) error {
			// A role change has no locking step of its own to report.
			requireOK(t, store.RunIdentityTestHook(ctx, store.IdentityHookWorkspaceArchiveLocking))
			close(asked)
			_, err := f.Backend.GrantWorkspaceRole(userContext(ctx, rival.ID), f.owner.Email, f.Workspace, core.WorkspaceRoleViewer)
			return err
		}
		archiveErr, demoteErr := archiveRace(t, f, archive, demote)
		<-asked
		requireOK(t, archiveErr)
		requireArchiveNotFound(t, "the demotion that waited for the archive", demoteErr)
		f.restore(t)
		if role := roleIn(t, f.Backend, f.ctx, f.owner.ID, f.Workspace); role != core.WorkspaceRoleOperator {
			t.Fatalf("the owner's role is %q after the race, want operator", role)
		}
		// The same demotion passes once the workspace is live, and the demoted
		// person can then archive no more.
		requireOK(t, demoteAgain(f, rival))
		_, err := f.Backend.ArchiveWorkspace(f.ctx, f.Workspace, f.Workspace)
		requireArchiveNotFound(t, "an archive by a demoted operator", err)
	})
}

func demoteAgain(f archiveFixture, by core.IdentityUser) error {
	_, err := f.Backend.GrantWorkspaceRole(f.as(by), f.owner.Email, f.Workspace, core.WorkspaceRoleViewer)
	return err
}

// runArchiveLastOperator proves that no order of role changes and archives
// leaves an archived workspace that nobody can restore.
func runArchiveLastOperator(t *testing.T, f archiveFixture) {
	st := f.Backend
	member := f.member(t, "last-maintainer", f.Workspace, core.WorkspaceRoleMaintainer)
	leave := func(what string, want error) {
		t.Helper()
		if _, err := st.GrantWorkspaceRole(f.ctx, f.owner.Email, f.Workspace, core.WorkspaceRoleViewer); !errors.Is(err, want) {
			t.Fatalf("%s: demotion err=%v, want %v: nobody could restore the workspace", what, err, want)
		}
		if err := st.RevokeWorkspaceRole(f.ctx, f.owner.ID, f.Workspace); !errors.Is(err, want) {
			t.Fatalf("%s: removal err=%v, want %v: nobody could restore the workspace", what, err, want)
		}
	}
	leave("live with one operator", store.ErrLastWorkspaceOperator)
	f.archive(t)
	leave("archived with one operator", store.ErrNotFound)
	if err := st.RevokeWorkspaceRole(f.ctx, member.ID, f.Workspace); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("removal of a maintainer while archived: err=%v, want ErrNotFound", err)
	}
	if _, err := st.GrantWorkspaceRole(f.ctx, member.Email, f.Workspace, core.WorkspaceRoleOperator); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("promotion while archived: err=%v, want ErrNotFound", err)
	}
	f.restore(t)
	if role := roleIn(t, st, f.ctx, member.ID, f.Workspace); role != core.WorkspaceRoleMaintainer {
		t.Fatalf("the maintainer's role after the restore is %q", role)
	}
	// With a second operator the first can leave, and the second can then
	// archive and restore alone.
	_, err := st.GrantWorkspaceRole(f.ctx, member.Email, f.Workspace, core.WorkspaceRoleOperator)
	requireOK(t, err)
	requireOK(t, st.RevokeWorkspaceRole(f.as(member), f.owner.ID, f.Workspace))
	state, err := st.ArchiveWorkspace(f.as(member), f.Workspace, f.Workspace)
	if err != nil || !state.Changed {
		t.Fatalf("archive by the remaining operator = %+v err=%v", state, err)
	}
	_, err = st.RestoreWorkspace(f.ctx, f.Workspace)
	requireArchiveNotFound(t, "restore by the removed operator", err)
	state, err = st.RestoreWorkspace(f.as(member), f.Workspace)
	if err != nil || !state.Changed {
		t.Fatalf("restore by the remaining operator = %+v err=%v", state, err)
	}
}

func runArchivePreserve(t *testing.T, f archiveFixture) {
	st := f.Backend
	executor := f.member(t, "preserve-executor", f.Workspace, core.WorkspaceRoleExecutor)
	claimed := newAggregateOrder(t, f.Fixture)
	_, err := ClaimWorkOrder(f.Context, st, claimed.ID, core.WorkOrderClaim{ClaimantID: "worker", SessionID: "preserve", ClientToken: "preserve-token", Lease: time.Hour, ExecutionTimeout: time.Hour, OwnerUserID: executor.ID})
	requireOK(t, err)
	assigned := newAggregateTask(t, f.Fixture)
	_, err = taskops.New(st).SetAssignee(f.ctx, assigned.ID, executor.ID, "")
	requireOK(t, err)
	requirement, _, err := st.CreateRequirement(f.ctx, core.Requirement{ID: "req-archive-kept", Title: "Kept"}, core.RequirementVersion{Content: "# Kept", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "The document stays."}}})
	requireOK(t, err)
	crate := replyLinkCrate(t, f.Fixture)
	_, err = st.CreateReplyLink(f.ctx, crate.ID)
	requireOK(t, err)
	environment := newFeedbackEnvironment(t, f.Fixture, "Preserve", "deploy")

	snapshot := func() string {
		t.Helper()
		var parts []any
		add := func(value any, err error) {
			t.Helper()
			requireOK(t, err)
			parts = append(parts, value)
		}
		add(st.GetWorkspace(f.ctx, f.Workspace))
		parts = append(parts, f.WorkspaceConfigYAML(t, f.Context))
		for _, email := range []string{f.owner.Email, executor.Email} {
			parts = append(parts, f.RevocationSnapshot(t, f.Context, email))
		}
		for _, id := range []string{claimed.TaskID, assigned.ID} {
			add(st.GetTask(f.Context, id))
			add(st.ListTaskWorkOrdersStored(f.Context, id))
			add(st.ListEvents(f.Context, id))
			add(f.ClaimIdentities(f.Context, id))
		}
		add(st.GetRequirement(f.Context, requirement.ID))
		add(st.ListRequirementVersions(f.Context, requirement.ID))
		add(st.ActiveReplyLink(f.Context, crate.ID))
		add(st.GetCrate(f.Context, crate.ID))
		parts = append(parts, f.StoredEnvironmentKey(t, f.Context, environment.key.ID))
		raw, err := json.Marshal(parts)
		requireOK(t, err)
		return string(raw)
	}
	before := snapshot()
	for _, needle := range []string{`"state":"claimed"`, executor.ID, requirement.ID, crate.ID, environment.key.ID} {
		if !strings.Contains(before, needle) {
			t.Fatalf("the snapshot misses %s, so it proves nothing about it", needle)
		}
	}
	f.archive(t)
	if during := snapshot(); during != before {
		t.Fatalf("the archive changed stored rows:\nbefore %s\nduring %s", before, during)
	}
	f.restore(t)
	if after := snapshot(); after != before {
		t.Fatalf("the restore changed stored rows:\nbefore %s\nafter  %s", before, after)
	}
}

func runArchiveRole(t *testing.T, f archiveFixture) {
	st := f.Backend
	roles := map[core.WorkspaceRole]core.IdentityUser{core.WorkspaceRoleOperator: f.owner}
	for _, role := range []core.WorkspaceRole{core.WorkspaceRoleViewer, core.WorkspaceRoleExecutor, core.WorkspaceRoleContributor, core.WorkspaceRoleMaintainer} {
		roles[role] = f.member(t, "role-"+string(role), f.Workspace, role)
		_, err := st.GrantWorkspaceRole(f.ctx, roles[role].Email, f.live, role)
		requireOK(t, err)
	}
	capabilities := []core.Capability{core.CapabilityViewWorkspace, core.CapabilityClaimWork, core.CapabilityOperateGates, core.CapabilityManageWorkspace, core.CapabilityManageMembership}
	bindings := func() string {
		t.Helper()
		var out []string
		for _, role := range []core.WorkspaceRole{core.WorkspaceRoleViewer, core.WorkspaceRoleExecutor, core.WorkspaceRoleContributor, core.WorkspaceRoleMaintainer, core.WorkspaceRoleOperator} {
			for _, row := range f.RevocationSnapshot(t, f.Context, roles[role].Email) {
				if row.Table == RevocationBindings {
					out = append(out, row.ID+"="+row.Value+" "+row.Record)
				}
			}
		}
		if len(out) != 2*len(roles) {
			t.Fatalf("stored role rows = %d, want %d", len(out), 2*len(roles))
		}
		return strings.Join(out, "\n")
	}
	stored := bindings()
	f.cycle(t, func(t *testing.T, phase string, archived bool) {
		t.Helper()
		if got := bindings(); got != stored {
			t.Fatalf("%s: the role rows changed:\n%s\nwant\n%s", phase, got, stored)
		}
		for role, user := range roles {
			for _, workspace := range []string{f.Workspace, f.live} {
				hidden := archived && workspace == f.Workspace
				// A request memo is part of the read, so each question runs once
				// with a fresh memo and once with none.
				for _, ctx := range []context.Context{f.ctx, store.WithWorkspaceRoleMemo(f.ctx)} {
					batch, err := st.AuthorizeWorkspaceCapabilities(ctx, user.ID, workspace, capabilities)
					requireOK(t, err)
					for _, capability := range capabilities {
						want := !hidden && core.RoleAllows(role, capability)
						if got, err := st.AuthorizeWorkspace(ctx, user.ID, workspace, capability); err != nil || got != want {
							t.Fatalf("%s: %s may %s in %s = %t err=%v, want %t", phase, role, capability, workspace, got, err, want)
						}
						if got, asked := batch[capability]; !asked || got != want {
							t.Fatalf("%s: batch: %s may %s in %s = %t asked=%t, want %t", phase, role, capability, workspace, got, asked, want)
						}
					}
				}
				want := role
				if hidden {
					want = ""
				}
				if got := roleIn(t, st, f.ctx, user.ID, workspace); got != want {
					t.Fatalf("%s: the scoped identity of %s in %s has the role %q, want %q", phase, role, workspace, got, want)
				}
			}
			if caller, err := st.GetCallerIdentity(f.ctx, user.ID, ""); err != nil || caller.ID != user.ID {
				t.Fatalf("%s: the account read of %s = %+v err=%v", phase, role, caller, err)
			}
		}
		members, err := st.ListWorkspaceMembers(f.ctx, f.owner.ID, f.Workspace)
		if want := len(roles); err != nil || archived && len(members) != 0 || !archived && len(members) != want {
			t.Fatalf("%s: listed members=%d err=%v", phase, len(members), err)
		}
	})
}

func runArchiveUsers(t *testing.T, f archiveFixture) {
	executor := f.member(t, "users-executor", f.Workspace, core.WorkspaceRoleExecutor)
	viewer := f.member(t, "users-viewer", f.Workspace, core.WorkspaceRoleViewer)
	_, err := f.Backend.GrantWorkspaceRole(f.ctx, executor.Email, f.live, core.WorkspaceRoleExecutor)
	requireOK(t, err)
	ids := []string{f.owner.ID, executor.ID, viewer.ID, "usr_absent"}
	f.cycle(t, func(t *testing.T, phase string, archived bool) {
		t.Helper()
		for workspace, want := range map[string]map[string]bool{
			f.Workspace: {f.owner.ID: !archived, executor.ID: !archived, viewer.ID: false, "usr_absent": false},
			f.live:      {f.owner.ID: true, executor.ID: true, viewer.ID: false, "usr_absent": false},
		} {
			got, err := f.Backend.AuthorizeWorkspaceUsers(f.ctx, ids, workspace, core.CapabilityClaimWork)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("%s: claim rights in %s = %v err=%v, want %v", phase, workspace, got, err, want)
			}
		}
	})
}

func (f archiveFixture) session(t *testing.T, user core.IdentityUser) core.DashboardSession {
	t.Helper()
	link, err := f.Backend.IssueSignInLink(f.ctx, user.Email)
	requireOK(t, err)
	session, _, err := f.Backend.RedeemSignInLink(f.Context, link.Value)
	requireOK(t, err)
	return session
}

func runArchiveDeployment(t *testing.T, f archiveFixture) {
	st := f.Backend
	only := f.member(t, "deployment-operator", f.Workspace, core.WorkspaceRoleOperator)
	both := f.member(t, "deployment-both", f.Workspace, core.WorkspaceRoleOperator)
	_, err := st.GrantWorkspaceRole(f.ctx, both.Email, f.live, core.WorkspaceRoleOperator)
	requireOK(t, err)
	sessions := map[string]core.DashboardSession{only.ID: f.session(t, only), both.ID: f.session(t, both)}
	old, err := st.IssueOwnPersonalAccessToken(f.as(only), only.ID, "before")
	requireOK(t, err)
	f.cycle(t, func(t *testing.T, phase string, archived bool) {
		t.Helper()
		for _, user := range []core.IdentityUser{only, both} {
			operates := !archived || user.ID == both.ID
			if got, err := st.AuthorizeDeployment(f.ctx, user.ID, core.CapabilityManageWorkspace); err != nil || got != operates {
				t.Fatalf("%s: %s may create a workspace = %t err=%v, want %t", phase, user.Email, got, err, operates)
			}
			scope := core.CredentialScopeUser
			if operates {
				scope = core.CredentialScopeOperator
			}
			// The account stays signed in, with the scope its live roles give.
			if auth, err := st.VerifyDashboardSession(f.Context, sessions[user.ID].Value); err != nil || auth.OwnerUserID != user.ID || auth.Scope != scope {
				t.Fatalf("%s: session of %s = %+v err=%v, want scope %s", phase, user.Email, auth, err, scope)
			}
			issued, err := st.IssueOwnPersonalAccessToken(f.as(user), user.ID, phase)
			requireOK(t, err)
			if auth, err := st.VerifyCredential(f.Context, issued.Value); err != nil || auth.Scope != scope {
				t.Fatalf("%s: a new token of %s = %+v err=%v, want scope %s", phase, user.Email, auth, err, scope)
			}
		}
		if auth, err := st.VerifyCredential(f.Context, old.Value); err != nil || auth.OwnerUserID != only.ID {
			t.Fatalf("%s: the older token = %+v err=%v, want its owner", phase, auth, err)
		}
	})
	// A token revoked while the workspace is archived stays refused after the
	// restore, beside one that works again.
	kept, err := st.IssueOwnPersonalAccessToken(f.as(only), only.ID, "kept")
	requireOK(t, err)
	f.archive(t)
	_, err = st.RevokeOwnPersonalAccessToken(f.as(only), only.ID, old.ID)
	requireOK(t, err)
	f.restore(t)
	if _, err := st.VerifyCredential(f.Context, old.Value); !errors.Is(err, core.ErrInvalidCredential) {
		t.Fatalf("a revoked token after the restore: err=%v, want ErrInvalidCredential", err)
	}
	if _, err := st.VerifyCredential(f.Context, kept.Value); err != nil {
		t.Fatalf("an untouched token after the restore: %v", err)
	}
}

func runArchiveList(t *testing.T, f archiveFixture) {
	st := f.Backend
	member := f.member(t, "list-member", f.Workspace, core.WorkspaceRoleMaintainer)
	_, err := st.GrantWorkspaceRole(f.ctx, member.Email, f.live, core.WorkspaceRoleViewer)
	requireOK(t, err)
	f.cycle(t, func(t *testing.T, phase string, archived bool) {
		t.Helper()
		for _, user := range []core.IdentityUser{f.owner, member} {
			items, err := st.ListWorkspacesForUser(f.ctx, user.ID)
			requireOK(t, err)
			var got []string
			for _, item := range items {
				got = append(got, item.ID)
			}
			want := []string{f.Workspace, f.live}
			if archived {
				want = []string{f.live}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("%s: %s sees %v, want %v: a hidden workspace is listed or a live one is missing", phase, user.Email, got, want)
			}
		}
	})
	// The archived list sorts by folded name, holds only rows the person
	// operates, and names the person who archived each one.
	names := map[string]string{f.Workspace + "-b": "beta", f.Workspace + "-a": "Alpha", f.Workspace + "-c": "gamma"}
	for id, name := range names {
		f.create(t, f.ctx, id, name)
		_, err := st.GrantWorkspaceRole(f.ctx, member.Email, id, core.WorkspaceRoleMaintainer)
		requireOK(t, err)
	}
	nameless, err := st.ProvisionIdentityUser(f.ctx, "list-nameless@example.test", "Nameless")
	requireOK(t, err)
	_, err = st.GrantWorkspaceRole(f.ctx, nameless.Email, f.Workspace+"-b", core.WorkspaceRoleOperator)
	requireOK(t, err)
	session := f.session(t, nameless)
	_, err = st.SetOwnDisplayName(f.as(nameless), nameless.ID, session.ID, "")
	requireOK(t, err)
	for id, name := range names {
		by := f.ctx
		if id == f.Workspace+"-b" {
			by = f.as(nameless)
		}
		if id != f.Workspace+"-c" {
			if state, err := st.ArchiveWorkspace(by, id, name); err != nil || !state.Changed {
				t.Fatalf("archive of %s = %+v err=%v", id, state, err)
			}
		}
	}
	list := func(user core.IdentityUser) []string {
		t.Helper()
		rows, err := st.ListArchivedWorkspaces(f.as(user))
		requireOK(t, err)
		var out []string
		for _, row := range rows {
			if row.ArchivedAt.IsZero() || row.ArchivedAt.Location() != time.UTC {
				t.Fatalf("archived row %+v has no UTC time", row)
			}
			out = append(out, fmt.Sprintf("%s|%s|%s|%s", row.ID, row.Name, row.ArchivedBy, row.ArchivedByName))
		}
		return out
	}
	alpha := fmt.Sprintf("%s-a|Alpha|%s|Owner", f.Workspace, f.owner.ID)
	beta := fmt.Sprintf("%s-b|beta|%s|", f.Workspace, nameless.ID)
	if got := list(f.owner); !slices.Equal(got, []string{alpha, beta}) {
		t.Fatalf("the owner's archived list = %q, want %q", got, []string{alpha, beta})
	}
	if got := list(nameless); !slices.Equal(got, []string{beta}) {
		t.Fatalf("the second operator's archived list = %q, want %q", got, []string{beta})
	}
	if got := list(member); len(got) != 0 {
		t.Fatalf("a maintainer's archived list = %q, want none", got)
	}
}

func runArchiveRecipients(t *testing.T, f archiveFixture) {
	f.member(t, "recipient", f.Workspace, core.WorkspaceRoleMaintainer)
	f.cycle(t, func(t *testing.T, phase string, archived bool) {
		t.Helper()
		for workspace, want := range map[string]int{f.Workspace: 2, f.live: 1} {
			if archived && workspace == f.Workspace {
				want = 0
			}
			recipients, err := f.Backend.ListNotificationRecipients(store.WithWorkspace(f.Context, workspace), workspace)
			if err != nil || len(recipients) != want {
				t.Fatalf("%s: recipients in %s = %+v err=%v, want %d", phase, workspace, recipients, err, want)
			}
		}
	})
}

func runArchiveKey(t *testing.T, f archiveFixture) {
	st := f.Backend
	environment := newFeedbackEnvironment(t, f.Fixture, "Production", "kept")
	key := func(label string) store.IssuedEnvironmentKey {
		t.Helper()
		issued, err := st.IssueEnvironmentKey(f.Context, environment.id, label)
		requireOK(t, err)
		return issued
	}
	early, late := key("revoked before"), key("revoked during")
	liveFixture := f.Fixture
	liveFixture.Workspace, liveFixture.Context = f.live, store.WithWorkspace(f.Context, f.live)
	other := newFeedbackEnvironment(t, liveFixture, "Production", "other")
	refused := func(what, value string) {
		t.Helper()
		got, err := st.CheckEnvironmentKey(context.Background(), value)
		unknown, unknownErr := st.CheckEnvironmentKey(context.Background(), early.Value+"x")
		if !errors.Is(err, store.ErrInvalidEnvironmentKey) || got != unknown || err.Error() != unknownErr.Error() {
			t.Fatalf("%s = %+v err=%v, want the answer of an unknown key (%v)", what, got, err, unknownErr)
		}
	}
	works := func(what string, e feedbackEnvironment, workspace string) {
		t.Helper()
		got, err := st.CheckEnvironmentKey(context.Background(), e.key.Value)
		if want := (store.VerifiedEnvironmentKey{Workspace: workspace, EnvironmentID: e.id, KeyID: e.key.ID, Label: e.key.Label}); err != nil || got != want {
			t.Fatalf("%s = %+v err=%v, want %+v", what, got, err, want)
		}
	}
	works("a live key", environment, f.Workspace)
	requireOK(t, st.RevokeEnvironmentKey(f.Context, environment.id, early.ID))
	stored := f.StoredEnvironmentKey(t, f.Context, environment.key.ID)
	f.archive(t)
	refused("a key of an archived workspace", environment.key.Value)
	works("a key of another workspace", other, f.live)
	requireOK(t, st.RevokeEnvironmentKey(f.Context, environment.id, late.ID))
	if got := f.StoredEnvironmentKey(t, f.Context, environment.key.ID); !reflect.DeepEqual(got, stored) {
		t.Fatalf("a refused check changed the stored key: %+v, want %+v", got, stored)
	}
	f.restore(t)
	works("the untouched key after the restore", environment, f.Workspace)
	refused("a key revoked before the archive", early.Value)
	refused("a key revoked during the archive", late.Value)
}

func runArchiveReply(t *testing.T, f archiveFixture) {
	st := f.Backend
	link := func() (string, store.IssuedReplyLink) {
		t.Helper()
		crate := replyLinkCrate(t, f.Fixture)
		issued, err := st.CreateReplyLink(f.ctx, crate.ID)
		requireOK(t, err)
		return crate.ID, issued
	}
	keptCrate, kept := link()
	earlyCrate, early := link()
	lateCrate, late := link()
	read := func(issued store.IssuedReplyLink) (store.ReplyLinkRecord, error) {
		return st.ReplyLinkByDigest(context.Background(), store.ReplyLinkDigest(issued.Value))
	}
	refused := func(what string, issued store.IssuedReplyLink) {
		t.Helper()
		got, err := read(issued)
		unknown, unknownErr := st.ReplyLinkByDigest(context.Background(), store.ReplyLinkDigest(issued.Value+"x"))
		if !errors.Is(err, store.ErrNotFound) || !reflect.DeepEqual(got, unknown) || err.Error() != unknownErr.Error() {
			t.Fatalf("%s = %+v err=%v, want the answer of an unknown link (%v)", what, got, err, unknownErr)
		}
	}
	active := func(what string, issued store.IssuedReplyLink, crateID string, want bool) {
		t.Helper()
		got, err := read(issued)
		if err != nil || got.ID != issued.ID || got.Workspace != f.Workspace || got.CrateID != crateID || got.Active() != want {
			t.Fatalf("%s = %+v err=%v, want link %s of %s active=%t", what, got, err, issued.ID, crateID, want)
		}
	}
	active("a live link", kept, keptCrate, true)
	_, err := st.RevokeReplyLink(f.ctx, earlyCrate)
	requireOK(t, err)
	f.archive(t)
	for _, issued := range []store.IssuedReplyLink{kept, early, late} {
		refused("a link of an archived workspace", issued)
	}
	_, err = st.RevokeReplyLink(f.ctx, lateCrate)
	requireOK(t, err)
	f.restore(t)
	active("the untouched link after the restore", kept, keptCrate, true)
	// A revoked link keeps its stored record, and the record says that it is
	// not active, which is what the public routes refuse.
	active("a link revoked before the archive", early, earlyCrate, false)
	active("a link revoked during the archive", late, lateCrate, false)
}

func runArchiveHook(t *testing.T, f archiveFixture) {
	st := f.Backend
	st.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{47}, 32))
	const first, second, foreign = "archive-first-webhook-secret", "archive-second-webhook-secret", "archive-live-webhook-secret"
	for workspace, secret := range map[string]string{f.Workspace: first, f.live: foreign} {
		_, err := st.StoreWorkspaceGitHubApp(store.WithWorkspace(f.ctx, workspace), workspace, core.WorkspaceGitHubAppCredential{
			WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 71, AppSlug: "archive-fixture", ClientID: "client"}, PrivateKey: "archive-private-key-" + secret, WebhookSecret: secret})
		requireOK(t, err)
	}
	require := func(phase, workspace, want string) {
		t.Helper()
		got, connectedAt, err := st.GetWorkspaceGitHubWebhookSecretForUse(store.WithWorkspace(f.Context, workspace), workspace)
		if want == "" {
			unknown := f.Workspace + "-unknown"
			_, _, unknownErr := st.GetWorkspaceGitHubWebhookSecretForUse(store.WithWorkspace(f.Context, unknown), unknown)
			if got != "" || !connectedAt.IsZero() || !errors.Is(err, store.ErrNotFound) || err.Error() != unknownErr.Error() {
				t.Fatalf("%s: a secret was returned=%t with connection %s err=%v, want the answer of an unknown workspace (%v)", phase, got != "", connectedAt, err, unknownErr)
			}
			return
		}
		if err != nil || got != want {
			t.Fatalf("%s: the secret of %s matches=%t err=%v", phase, workspace, got == want, err)
		}
		app, err := st.GetWorkspaceGitHubAppStatus(store.WithWorkspace(f.Context, workspace), workspace)
		requireOK(t, err)
		if connectedAt.IsZero() || !connectedAt.Equal(app.ConnectedAt) {
			t.Fatalf("%s: the secret of %s came with connection %s, want %s", phase, workspace, connectedAt, app.ConnectedAt)
		}
	}
	require("before the archive", f.Workspace, first)
	f.archive(t)
	require("during the archive", f.Workspace, "")
	require("during the archive", f.live, foreign)
	_, err := st.SetWorkspaceGitHubWebhookSecret(f.ctx, f.Workspace, second)
	requireOK(t, err)
	require("after a rotation during the archive", f.Workspace, "")
	f.restore(t)
	require("after the restore", f.Workspace, second)
	require("after the restore", f.live, foreign)
}

// runArchiveInvite proves that a sign-in turns every pending invitation into a
// role, also one to an archived workspace. That role grants nothing until the
// restore, except that an invited operator can list and restore the workspace.
func runArchiveInvite(t *testing.T, f archiveFixture) {
	st := f.Backend
	invite := func(email string, role core.WorkspaceRole) {
		t.Helper()
		for workspace, granted := range map[string]core.WorkspaceRole{f.Workspace: role, f.live: core.WorkspaceRoleViewer} {
			grant, err := st.GrantWorkspaceRole(f.ctx, email, workspace, granted)
			requireOK(t, err)
			if !grant.Invitation {
				t.Fatalf("the grant to %s in %s is no invitation", email, workspace)
			}
		}
	}
	const memberEmail, operatorEmail = "invited-member@example.test", "invited-operator@example.test"
	invite(memberEmail, core.WorkspaceRoleExecutor)
	invite(operatorEmail, core.WorkspaceRoleOperator)
	f.archive(t)
	if _, err := st.GrantWorkspaceRole(f.ctx, "invited-late@example.test", f.Workspace, core.WorkspaceRoleOperator); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a new invitation to an archived workspace: err=%v, want ErrNotFound", err)
	}
	signIn := func(email string) core.IdentityUser {
		t.Helper()
		link, err := st.IssueSignInLink(f.ctx, email)
		requireOK(t, err)
		session, user, err := st.RedeemSignInLink(f.Context, link.Value)
		requireOK(t, err)
		if auth, err := st.VerifyDashboardSession(f.Context, session.Value); err != nil || auth.OwnerUserID != user.ID {
			t.Fatalf("the session of %s = %+v err=%v", email, auth, err)
		}
		return user
	}
	member, operator := signIn(memberEmail), signIn(operatorEmail)
	may := func(phase string, user core.IdentityUser, workspace string, capability core.Capability, want bool) {
		t.Helper()
		if got, err := st.AuthorizeWorkspace(f.ctx, user.ID, workspace, capability); err != nil || got != want {
			t.Fatalf("%s: %s may %s in %s = %t err=%v, want %t: the new member's role counts wrongly", phase, user.Email, capability, workspace, got, err, want)
		}
	}
	for _, user := range []core.IdentityUser{member, operator} {
		may("after the sign-in", user, f.live, core.CapabilityViewWorkspace, true)
		may("after the sign-in", user, f.Workspace, core.CapabilityViewWorkspace, false)
		items, err := st.ListWorkspacesForUser(f.ctx, user.ID)
		if err != nil || len(items) != 1 || items[0].ID != f.live {
			t.Fatalf("%s sees %+v err=%v, want only the live workspace", user.Email, items, err)
		}
	}
	for _, workspace := range []string{f.Workspace, f.live} {
		if left, err := st.ListWorkspaceInvitations(f.ctx, workspace); err != nil || len(left) != 0 {
			t.Fatalf("invitations left in %s = %+v err=%v, want none kept back", workspace, left, err)
		}
	}
	if rows, err := st.ListArchivedWorkspaces(f.as(member)); err != nil || len(rows) != 0 {
		t.Fatalf("an invited member's archived list = %+v err=%v, want none", rows, err)
	}
	_, err := st.RestoreWorkspace(f.as(member), f.Workspace)
	requireArchiveNotFound(t, "restore by an invited member", err)
	if rows, err := st.ListArchivedWorkspaces(f.as(operator)); err != nil || len(rows) != 1 || rows[0].ID != f.Workspace {
		t.Fatalf("an invited operator's archived list = %+v err=%v, want the workspace", rows, err)
	}
	state, err := st.RestoreWorkspace(f.as(operator), f.Workspace)
	if err != nil || !state.Changed {
		t.Fatalf("restore by the invited operator = %+v err=%v", state, err)
	}
	may("after the restore", member, f.Workspace, core.CapabilityClaimWork, true)
	may("after the restore", member, f.Workspace, core.CapabilityManageWorkspace, false)
	may("after the restore", operator, f.Workspace, core.CapabilityManageWorkspace, true)
}

func runArchivePreview(t *testing.T, f archiveFixture) {
	st := f.Backend
	require := func(what string, at time.Time, unfinished, claims int) {
		t.Helper()
		if got, err := st.WorkspaceArchivePreview(store.WithWorkspaceArchiveClockForTest(f.ctx, at), f.Workspace); err != nil || got != (store.WorkspaceArchivePreview{UnfinishedTasks: unfinished, LiveClaims: claims}) {
			t.Fatalf("%s: preview = %+v err=%v, want %d unfinished tasks and %d live claims", what, got, err, unfinished, claims)
		}
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	require("an empty workspace", now, 0, 0)
	for _, state := range []core.TaskState{core.TaskRunning, core.TaskQueued, core.TaskAwaiting, core.TaskApproved, core.TaskParked, core.TaskMerged, core.TaskClosed} {
		createTask(t, st, f.Context, f.Workspace, state, "")
	}
	createTask(t, st, store.WithWorkspace(f.Context, f.live), f.live, core.TaskRunning, "")
	require("tasks in every state", now, 5, 0)
	claim := func(name string, lease, execution time.Duration) core.WorkOrder {
		t.Helper()
		order, err := ClaimWorkOrder(f.Context, st, newAggregateOrder(t, f.Fixture).ID, core.WorkOrderClaim{ClaimantID: "run:" + f.owner.ID, OwnerUserID: f.owner.ID,
			SessionID: name, ClientToken: name + "-token", Lease: lease, ExecutionTimeout: execution})
		requireOK(t, err)
		return order
	}
	tick := time.Microsecond
	leased := claim("lease-first", 10*time.Minute, 2*time.Hour)
	if !leased.LeaseExpiresAt.Before(leased.ExecutionDeadline) {
		t.Fatalf("the claim %+v does not end by its lease", leased)
	}
	require("a claim one step before its lease ends", leased.LeaseExpiresAt.Add(-tick), 6, 1)
	require("a claim whose lease ends now", leased.LeaseExpiresAt, 6, 0)
	require("a claim whose expired lease is still stored", leased.LeaseExpiresAt.Add(time.Minute), 6, 0)
	if stored, err := st.ListTaskWorkOrdersStored(f.Context, leased.TaskID); err != nil || len(stored) != 1 || stored[0].State != core.WorkOrderClaimed {
		t.Fatalf("the stored order = %+v err=%v, want one that is still claimed", stored, err)
	}
	timed := claim("execution-first", time.Hour, 30*time.Minute)
	if timed.ExecutionDeadline.After(timed.LeaseExpiresAt) || !timed.ExecutionDeadline.After(leased.LeaseExpiresAt) {
		t.Fatalf("the claim %+v does not end by its execution deadline", timed)
	}
	require("two live claims", leased.LeaseExpiresAt.Add(-tick), 7, 2)
	require("a claim one step before its execution deadline", timed.ExecutionDeadline.Add(-tick), 7, 1)
	require("a claim whose execution deadline is now", timed.ExecutionDeadline, 7, 0)
	newAggregateOrder(t, f.Fixture)
	require("a queued order", leased.LeaseExpiresAt.Add(-tick), 8, 2)

	// The reads change nothing, and an archived or unknown workspace has no
	// preview.
	f.archive(t)
	_, err := st.WorkspaceArchivePreview(f.ctx, f.Workspace)
	requireArchiveNotFound(t, "the preview of an archived workspace", err)
	_, err = st.WorkspaceArchivePreview(f.ctx, f.Workspace+"-unknown")
	requireArchiveNotFound(t, "the preview of an unknown workspace", err)
	f.restore(t)
	require("after the restore", leased.LeaseExpiresAt.Add(-tick), 8, 2)
}

func runArchiveNames(t *testing.T, f archiveFixture) {
	st := f.Backend
	id, name := f.Workspace+"-named", "Quiet Harbor"
	f.create(t, f.ctx, id, name)
	taken := func(phase string) {
		t.Helper()
		for what, c := range map[string][2]string{
			"the same ID":     {id, "Another name"},
			"the same name":   {id + "-2", name},
			"the folded name": {id + "-3", "  qUIET hARBOR "},
		} {
			if _, err := st.CreateWorkspace(f.ctx, c[0], c[1], &config.Config{Workspace: c[0]}); !errors.Is(err, store.ErrWorkspaceConflict) {
				t.Fatalf("%s: a workspace with %s was created: err=%v, want ErrWorkspaceConflict", phase, what, err)
			}
		}
	}
	taken("before the archive")
	state, err := st.ArchiveWorkspace(f.ctx, id, name)
	if err != nil || !state.Changed {
		t.Fatalf("archive = %+v err=%v", state, err)
	}
	taken("during the archive")
	f.create(t, f.ctx, id+"-fresh", "Fresh Harbor")
	if state, err = st.RestoreWorkspace(f.ctx, id); err != nil || !state.Changed {
		t.Fatalf("restore = %+v err=%v", state, err)
	}
	if got, err := st.GetWorkspace(f.ctx, id); err != nil || got.Name != name {
		t.Fatalf("workspace after the restore = %+v err=%v", got, err)
	}
}

// runArchiveDerived covers the reads that turn a role into access without the
// ordinary role read: assignment, a recovery that waits, verification rows,
// and the trust in a task's author.
func runArchiveDerived(t *testing.T, factory Factory) {
	t.Run("Assignment", func(t *testing.T) {
		f := newArchiveFixture(t, factory)
		executor := f.member(t, "derived-executor", f.Workspace, core.WorkspaceRoleExecutor)
		kept := newAggregateTask(t, f.Fixture)
		_, err := taskops.New(f.Backend).SetAssignee(f.ctx, kept.ID, executor.ID, "")
		requireOK(t, err)
		f.cycle(t, func(t *testing.T, phase string, archived bool) {
			t.Helper()
			task := newAggregateTask(t, f.Fixture)
			got, err := taskops.New(f.Backend).SetAssignee(f.ctx, task.ID, executor.ID, "")
			if archived {
				if !errors.Is(err, store.ErrAssigneeNotMember) {
					t.Fatalf("%s: assignment succeeded: err=%v, want ErrAssigneeNotMember", phase, err)
				}
			} else if err != nil || got.Assignee == nil || got.Assignee.UserID != executor.ID {
				t.Fatalf("%s: assignment = %+v err=%v", phase, got.Assignee, err)
			}
			// The archive keeps the stored assignment.
			if stored, err := f.Backend.GetTask(f.Context, kept.ID); err != nil || stored.Assignee == nil || stored.Assignee.UserID != executor.ID {
				t.Fatalf("%s: the stored assignee = %+v err=%v, want %s", phase, stored.Assignee, err, executor.ID)
			}
		})
	})
	t.Run("Recovery", func(t *testing.T) {
		f := newArchiveFixture(t, factory)
		w := waitFixture{Fixture: f.Fixture, person: f.ctx, owner: f.owner}
		f.cycle(t, func(t *testing.T, phase string, archived bool) {
			t.Helper()
			order, target := w.stoppedAt(t, core.StageImplement), newAggregateTask(t, f.Fixture)
			before := w.state(t, order.TaskID, target.ID)
			_, err := w.wait(f.ctx, order, target.ID, "archive-"+order.ID, "Needs the fix.")
			if !archived {
				if err != nil {
					t.Fatalf("%s: recovery: %v", phase, err)
				}
				return
			}
			requireWaitRefusal(t, phase, err, store.RecoveryWaitForbiddenCode, "You need recover_work and operate_gates to make a task wait for another task.")
			if after := w.state(t, order.TaskID, target.ID); !reflect.DeepEqual(before, after) {
				t.Fatalf("%s: the refused recovery changed the tasks", phase)
			}
		})
	})
	t.Run("Verification", func(t *testing.T) {
		f := newArchiveFixture(t, factory)
		v := newVerificationFixture(t, f.Fixture)
		reader, ok := f.Backend.(store.VerificationReader)
		if !ok {
			t.Fatal("backend lacks bounded verification reader")
		}
		access := store.VerificationAccess{TaskID: v.access.TaskID, UserID: f.owner.ID}
		f.cycle(t, func(t *testing.T, phase string, archived bool) {
			t.Helper()
			page, err := reader.ReadVerificationPage(f.ctx, access, store.VerificationPageRequest{Kind: "contexts", Limit: 1})
			if archived {
				if !errors.Is(err, store.ErrVerificationAccess) || len(page.Items) != 0 {
					t.Fatalf("%s: verification read = %+v err=%v, want ErrVerificationAccess", phase, page, err)
				}
			} else if err != nil || len(page.Items) != 1 {
				t.Fatalf("%s: verification read = %+v err=%v, want one context", phase, page, err)
			}
		})
	})
	t.Run("Trust", func(t *testing.T) {
		f := newArchiveFixture(t, factory)
		// The repository names no trusted author, so the author's own gate right
		// is what lets the round pass without a person.
		author := f.member(t, "derived-author", f.Workspace, core.WorkspaceRoleOperator)
		f.cycle(t, func(t *testing.T, phase string, archived bool) {
			t.Helper()
			want := core.TaskApproved
			if archived {
				want = core.TaskAwaiting
			}
			if got := f.acceptedRound(t, author); got != want {
				t.Fatalf("%s: a round of an operator's task settled as %s, want %s", phase, got, want)
			}
		})
	})
}

// acceptedRound approves a review round of a task that author implemented, and
// returns the state it settles in.
func (f archiveFixture) acceptedRound(t *testing.T, author core.IdentityUser) core.TaskState {
	t.Helper()
	x, st := f.Fixture, f.Backend
	task := lifecycleRulesTask(t, x, func(task *core.Task) {
		task.PolicyVersion, task.MergeApproval = 1, false
		task.SetupContract = config.PolicyContract{MaxBounces: 3, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)},
			Risk: &riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()}}
	})
	implement := lifecycleRulesOrder(t, x, task, core.StageImplement, 1)
	claimed, err := ClaimWorkOrder(f.ctx, st, implement.ID, lifecycleRulesClaim(author.ID))
	requireOK(t, err)
	_, err = submitImplementation(x, core.WorkOrderCmdSubmitForReview, claimed, lifecycleRulesHead)
	requireOK(t, err)
	lifecycleRulesPerform(t, x, task.ID, taskops.Command{Kind: core.TaskStageAdvance, NextStage: core.StageReview, ProjectStages: true})
	lifecycleRulesPerform(t, x, task.ID, taskops.Command{Kind: core.TaskDispatchStart})
	jobs, seats := riskReviewRound(task.ID, 1)
	seats[0].HeadSHA = lifecycleRulesHead
	requireOK(t, CreateReviewRound(f.ctx, st, task.ID, jobs, seats))
	requireOK(t, taskops.New(st).AcceptReviewDecision(f.ctx, core.ReviewDecision{TaskID: task.ID, JobID: seats[0].JobID, ReviewWorkOrderID: seats[0].ID, ReviewRound: 1, ReviewSeat: 1,
		Verdict: "approve", ReasonCode: "verified", Summary: "The change is correct.", HeadSHA: lifecycleRulesHead, ReviewedCommitSHA: lifecycleRulesHead,
		PolicyVersion: 1, MaxBounces: 3}))
	return lifecycleRulesRead(t, x, task.ID).State
}

// runArchiveCompanion proves that a Companion connection keeps its record and
// loses its token, its assignment, and its claim while the workspace is
// archived.
func runArchiveCompanion(t *testing.T, factory Factory) {
	c := newCascadeFixture(t, factory)
	st := c.Backend
	owner := userContext(c.Context, c.operator)
	other := c.otherWorkspace(t, "live")
	kept, early, late, rotated := c.connection(t, "Kept"), c.connection(t, "Revoked early"), c.connection(t, "Revoked late"), c.connection(t, "Rotated")
	foreign, err := st.CreateCompanionConnection(c.ctx, other, store.CompanionConnectionInput{Name: "Foreign", OwnerUserID: c.operator, Capabilities: []core.Capability{core.CapabilityClaimWork}})
	requireOK(t, err)
	requireToken := func(what, token string, want *store.IssuedCompanionConnection) {
		t.Helper()
		got, err := st.VerifyCompanionToken(context.Background(), token)
		if want == nil {
			_, unknownErr := st.VerifyCompanionToken(context.Background(), token+"0")
			if !errors.Is(err, store.ErrCompanionUnauthorized) || err.Error() != unknownErr.Error() || !reflect.DeepEqual(got, store.CompanionConnection{}) {
				t.Fatalf("%s = %+v err=%v, want the answer of an unknown token (%v)", what, got, err, unknownErr)
			}
			return
		}
		if err != nil || got.ID != want.ID || got.OwnerUserID != c.operator {
			t.Fatalf("%s = %+v err=%v, want connection %s", what, got, err, want.ID)
		}
	}
	claimed, waiting := c.queuedOrder(t, core.StageImplement), c.queuedOrder(t, core.StageImplement)
	c.assign(t, claimed.TaskID, "", kept.ID)
	c.assign(t, waiting.TaskID, "", kept.ID)
	claim := c.companionClaim(kept, "")
	_, err = ClaimWorkOrder(c.Context, st, claimed.ID, claim)
	requireOK(t, err)
	_, err = st.RevokeCompanionConnection(c.ctx, c.Workspace, early.ID)
	requireOK(t, err)
	requireToken("a live token", kept.BearerToken, &kept)
	hooked, err := st.CreateCompanionConnection(c.ctx, c.Workspace, store.CompanionConnectionInput{Name: "Hooked", OwnerUserID: c.operator, WebhookURL: "https://hooks.example.test/archive", SubscribedEventTypes: []string{store.CompanionEventGateResolved}})
	requireOK(t, err)
	// A webhook delivery reads its target right before each request.
	requireTarget := func(phase string, want bool) {
		t.Helper()
		targets, err := st.ListCompanionWebhookTargets(c.Context, c.Workspace, store.CompanionEventGateResolved)
		if err != nil || len(targets) != 0 != want || want && targets[0].ID != hooked.ID {
			t.Fatalf("%s: webhook targets = %+v err=%v, want the connection: %t", phase, targets, err, want)
		}
	}
	requireTarget("before the archive", true)

	state, err := st.ArchiveWorkspace(owner, c.Workspace, c.Workspace)
	if err != nil || !state.Changed {
		t.Fatalf("archive = %+v err=%v", state, err)
	}
	for _, token := range []string{kept.BearerToken, early.BearerToken, late.BearerToken, rotated.BearerToken} {
		requireToken("a token of an archived workspace", token, nil)
	}
	requireToken("a token of another workspace", foreign.BearerToken, &foreign)
	requireTarget("during the archive", false)
	_, err = ClaimWorkOrder(c.Context, st, waiting.ID, c.companionClaim(kept, ""))
	c.requireClaimRefused(t, "a claim during the archive", err)
	if _, err := st.GetCompanionConnection(c.Context, c.Workspace, kept.ID); err != nil {
		t.Fatalf("the stored connection during the archive: %v", err)
	}
	_, err = st.RevokeCompanionConnection(c.ctx, c.Workspace, late.ID)
	requireOK(t, err)
	next, err := st.RotateCompanionToken(c.ctx, c.Workspace, rotated.ID)
	requireOK(t, err)

	state, err = st.RestoreWorkspace(owner, c.Workspace)
	if err != nil || !state.Changed {
		t.Fatalf("restore = %+v err=%v", state, err)
	}
	requireToken("the untouched token after the restore", kept.BearerToken, &kept)
	requireTarget("after the restore", true)
	requireToken("the new token after the restore", next.BearerToken, &rotated)
	requireToken("a token revoked before the archive", early.BearerToken, nil)
	requireToken("a token revoked during the archive", late.BearerToken, nil)
	requireToken("a token rotated during the archive", rotated.BearerToken, nil)
	if got := c.assigneeID(t, claimed.TaskID); got != kept.ID {
		t.Fatalf("the assignment after the restore is %q, want %s", got, kept.ID)
	}
	if _, err := ClaimWorkOrder(c.Context, st, waiting.ID, c.companionClaim(kept, "")); err != nil {
		t.Fatalf("a claim after the restore: %v", err)
	}
}

// runArchiveRunStates proves the read a server starts and stops work on: every
// workspace is in it, the state follows each command, and only a committed
// restore of the same workspace raises that workspace's count.
func runArchiveRunStates(t *testing.T, f archiveFixture) {
	require := func(phase string, want store.WorkspaceRunState) {
		t.Helper()
		states, err := f.Backend.WorkspaceRunStates(f.ctx)
		requireOK(t, err)
		if got, ok := states[f.Workspace]; !ok || got != want {
			t.Fatalf("%s: run state = %+v (present=%t), want %+v", phase, got, ok, want)
		}
		if got, ok := states[f.live]; !ok || got != (store.WorkspaceRunState{}) {
			t.Fatalf("%s: run state of the other workspace = %+v (present=%t), want live with no restore", phase, got, ok)
		}
	}
	require("before the archive", store.WorkspaceRunState{})
	f.archive(t)
	require("during the archive", store.WorkspaceRunState{Archived: true})
	f.restore(t)
	require("after the restore", store.WorkspaceRunState{Restores: 1})
	if state, err := f.Backend.RestoreWorkspace(f.ctx, f.Workspace); err != nil || state.Changed {
		t.Fatalf("restore of a live workspace = %+v err=%v, want no change", state, err)
	}
	require("after a repeated restore", store.WorkspaceRunState{Restores: 1})
	f.archive(t)
	stop := errors.New("stop before the commit")
	if _, err := f.Backend.RestoreWorkspace(store.WithIdentityTestHook(f.ctx, func(stage string) error {
		if stage == store.IdentityHookWorkspaceArchiveBeforeCommit {
			return stop
		}
		return nil
	}), f.Workspace); !errors.Is(err, stop) {
		t.Fatalf("restore that stops before the commit: err=%v, want the injected error", err)
	}
	require("after a restore that did not commit", store.WorkspaceRunState{Archived: true, Restores: 1})
	f.restore(t)
	require("after the second cycle", store.WorkspaceRunState{Restores: 2})

	// A read of named workspaces holds those and no other, in the same terms.
	named, err := f.Backend.WorkspaceRunStates(f.ctx, f.live, f.Workspace+"-unknown", f.live)
	if err != nil || !reflect.DeepEqual(named, map[string]store.WorkspaceRunState{f.live: {}}) {
		t.Fatalf("the state of one live workspace and one unknown one = %+v err=%v, want only the live one", named, err)
	}
	named, err = f.Backend.WorkspaceRunStates(f.ctx, f.Workspace, f.live)
	if err != nil || !reflect.DeepEqual(named, map[string]store.WorkspaceRunState{f.live: {}, f.Workspace: {Restores: 2}}) {
		t.Fatalf("the states of both workspaces = %+v err=%v", named, err)
	}

	cancelled, cancel := context.WithCancel(f.ctx)
	cancel()
	if f.Backend.IsDurable() {
		if states, err := f.Backend.WorkspaceRunStates(cancelled); err == nil || states != nil {
			t.Fatalf("a failed read = %v err=%v, want an error and no states", states, err)
		}
	}
}

// runArchiveValidate proves that a restore tests the stored settings after it
// knows the caller and before it writes, and that a refusal changes nothing.
func runArchiveValidate(t *testing.T, f archiveFixture) {
	operator := f.member(t, "restore-operator", f.Workspace, core.WorkspaceRoleOperator)
	member := f.member(t, "restore-member", f.Workspace, core.WorkspaceRoleMaintainer)
	calls := 0
	var refusal error
	checked := func(ctx context.Context) context.Context {
		return store.WithWorkspaceRestoreCheck(ctx, func(id string, configYAML []byte) error {
			calls++
			if id != f.Workspace || len(configYAML) == 0 {
				t.Errorf("the check got workspace %q and %d bytes, want %q and its settings", id, len(configYAML), f.Workspace)
			}
			return refusal
		})
	}
	if state, err := f.Backend.RestoreWorkspace(checked(f.ctx), f.Workspace); err != nil || state.Changed || calls != 0 {
		t.Fatalf("restore of a live workspace = %+v err=%v after %d checks, want no change and no check", state, err, calls)
	}
	f.archive(t)
	_, err := f.Backend.RestoreWorkspace(checked(f.as(member)), f.Workspace)
	requireArchiveNotFound(t, "restore by a member who is no operator", err)
	if calls != 0 {
		t.Fatalf("the settings were checked %d times for a person who may not restore", calls)
	}
	notices := f.Backend.Changes().Subscribe(f.Workspace, changes.Workspace)
	defer notices.Close()
	before := len(f.archiveEvents(t, f.Workspace))
	archived, err := f.Backend.ListArchivedWorkspaces(f.ctx)
	requireOK(t, err)
	refusal = errors.New("the settings name a limit that this server does not allow")
	state, err := f.Backend.RestoreWorkspace(checked(f.as(operator)), f.Workspace)
	if !errors.Is(err, store.ErrWorkspaceSettingsNotLoaded) || !errors.Is(err, refusal) || state != (store.WorkspaceArchiveState{}) || calls != 1 {
		t.Fatalf("refused restore = %+v err=%v after %d checks, want the settings refusal after one", state, err, calls)
	}
	if still, err := f.Backend.WorkspaceArchived(f.ctx, f.Workspace); err != nil || !still {
		t.Fatalf("after the refusal archived=%t err=%v, want still archived", still, err)
	}
	if after := len(f.archiveEvents(t, f.Workspace)); after != before {
		t.Fatalf("the refused restore left %d archive events, want %d", after, before)
	}
	if raised := takeWorkspaceNotices(notices); len(raised) != 0 {
		t.Fatalf("the refused restore raised %v, want no notice", raised)
	}
	if rows, err := f.Backend.ListArchivedWorkspaces(f.ctx); err != nil || !reflect.DeepEqual(rows, archived) {
		t.Fatalf("after the refusal the archived list = %+v err=%v, want %+v", rows, err, archived)
	}
	refusal = nil
	if state, err = f.Backend.RestoreWorkspace(checked(f.as(operator)), f.Workspace); err != nil || !state.Changed || calls != 2 {
		t.Fatalf("restore after the correction = %+v err=%v after %d checks, want a change after two", state, err, calls)
	}
	if after := len(f.archiveEvents(t, f.Workspace)); after != before+1 {
		t.Fatalf("the restore left %d archive events, want %d", after, before+1)
	}
	if raised := takeWorkspaceNotices(notices); len(raised) == 0 {
		t.Fatal("the restore raised no notice")
	}
}

// runArchiveBootstrap proves that a server start never parses the settings of
// an archived default workspace. The same unreadable settings stop the start
// while the workspace is live.
func runArchiveBootstrap(t *testing.T, f archiveFixture) {
	if f.SeedWorkspaceConfigYAML == nil || f.WorkspaceConfigYAML == nil {
		t.Fatal("conformance fixture must provide SeedWorkspaceConfigYAML and WorkspaceConfigYAML for the archived start")
	}
	const unreadable = "schema_version: [unreadable"
	deployment := *f.Config
	deployment.Workspace = f.Workspace
	f.SeedWorkspaceConfigYAML(t, f.ctx, unreadable)
	if seeded, err := f.Backend.BootstrapWorkspaceConfig(f.ctx, &deployment); err == nil || seeded {
		t.Fatalf("a start with unreadable live settings: seeded=%t err=%v, want an error", seeded, err)
	}
	f.archive(t)
	events := len(f.archiveEvents(t, f.Workspace))
	if seeded, err := f.Backend.BootstrapWorkspaceConfig(f.ctx, &deployment); err != nil || seeded {
		t.Fatalf("a start with unreadable archived settings: seeded=%t err=%v, want neither", seeded, err)
	}
	if stored := f.WorkspaceConfigYAML(t, f.ctx); stored != unreadable {
		t.Fatalf("the start changed the archived settings to %q", stored)
	}
	if after := len(f.archiveEvents(t, f.Workspace)); after != events {
		t.Fatalf("the start left %d archive events, want %d", after, events)
	}
	if archived, err := f.Backend.WorkspaceArchived(f.ctx, f.Workspace); err != nil || !archived {
		t.Fatalf("after the start archived=%t err=%v, want archived", archived, err)
	}
}

// runArchiveRuns proves what ties work to the run that accepted it. The work may
// act only in that run, so an archive ends it and a restore does not bring it
// back. The first refusal ends the whole piece of work. Work without a run is
// never asked.
func runArchiveRuns(t *testing.T, f archiveFixture) {
	accept := func(phase string, want bool) store.WorkspaceRun {
		t.Helper()
		run, open, err := store.AcceptWorkspaceRun(f.ctx, f.Backend, f.Workspace)
		if err != nil || open != want {
			t.Fatalf("%s: accepted=%t err=%v, want %t", phase, open, err, want)
		}
		return run
	}
	may := func(phase string, run store.WorkspaceRun, want bool) {
		t.Helper()
		carried := store.WithWorkspaceRun(f.ctx, run)
		if open, err := store.WorkspaceOpen(carried, f.Backend, run.ID); err != nil || open != want {
			t.Fatalf("%s: work of run %d may act=%t err=%v, want %t", phase, run.Restores, open, err, want)
		}
		if err := store.CheckWorkspaceRun(carried); err == nil != want || err != nil && !store.WorkspaceWorkOver(err) {
			t.Fatalf("%s: check of run %d = %v, want allowed=%t and otherwise the end of the work", phase, run.Restores, err, want)
		}
	}
	plain := func(phase string, want bool) {
		t.Helper()
		if open, err := store.WorkspaceOpen(f.ctx, f.Backend, f.Workspace); err != nil || open != want {
			t.Fatalf("%s: work without a run may act=%t err=%v, want %t", phase, open, err, want)
		}
		if err := store.CheckWorkspaceRun(f.ctx); err != nil {
			t.Fatalf("%s: the check of work that carries no run = %v, want none", phase, err)
		}
	}
	first := accept("before the archive", true)
	may("before the archive", first, true)
	plain("before the archive", true)
	f.archive(t)
	accept("during the archive", false)
	may("during the archive", first, false)
	plain("during the archive", false)
	f.restore(t)
	second := accept("after the restore", true)
	may("after the restore", first, false)
	may("after the restore", second, true)
	plain("after the restore", true)

	// The first refusal ends the piece of work. The work around it goes on, and
	// a save that outlives the work can still see why it ended.
	err := store.RunWorkspaceWork(store.WithWorkspaceRun(f.ctx, second), func(outer context.Context) error {
		refused := store.RunWorkspaceWork(store.WithWorkspaceRun(outer, first), func(ctx context.Context) error {
			if err := store.WorkspaceWorkRefusal(ctx); err != nil || ctx.Err() != nil {
				t.Fatalf("before the check: refusal=%v ctx=%v", err, ctx.Err())
			}
			if err := store.CheckWorkspaceRun(ctx); !store.WorkspaceWorkOver(err) {
				t.Fatalf("the check of an ended run = %v", err)
			}
			if err := store.WorkspaceWorkRefusal(context.WithoutCancel(ctx)); ctx.Err() == nil || !store.WorkspaceWorkOver(err) {
				t.Fatalf("after the check: ctx=%v refusal=%v, want both ended", ctx.Err(), err)
			}
			return nil
		})
		if !store.WorkspaceWorkOver(refused) || outer.Err() != nil {
			t.Fatalf("the inner work = %v with the outer context %v, want only the inner one refused", refused, outer.Err())
		}
		return store.CheckWorkspaceRun(outer)
	})
	if err != nil {
		t.Fatalf("the outer work = %v, want no error", err)
	}

	other := first
	other.ID = f.live
	if open, err := store.WorkspaceOpen(store.WithWorkspaceRun(f.ctx, other), f.Backend, f.Workspace); err != nil || !open {
		t.Fatalf("the run of another workspace decides: open=%t err=%v", open, err)
	}
	unknown := f.Workspace + "-unknown"
	if _, _, err := store.AcceptWorkspaceRun(f.ctx, f.Backend, unknown); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("accepting for an unknown workspace: err=%v, want ErrNotFound", err)
	}
	if name, err := store.ArchivedWorkspaceOf(f.ctx, f.Backend, f.live, f.Workspace); err != nil || name != "" {
		t.Fatalf("archived workspace of two live ones = %q err=%v", name, err)
	}
	if _, err := store.ArchivedWorkspaceOf(f.ctx, f.Backend, f.live, unknown); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("with an unknown workspace: err=%v, want ErrNotFound", err)
	}
	f.archive(t)
	if name, err := store.ArchivedWorkspaceOf(f.ctx, f.Backend, f.live, f.Workspace); err != nil || name != f.Workspace {
		t.Fatalf("archived workspace = %q err=%v, want %s", name, err, f.Workspace)
	}
}
