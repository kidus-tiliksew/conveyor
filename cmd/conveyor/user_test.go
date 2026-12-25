package main

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// hostLinkCall is one call of the host command to its store, with the identity
// that this call alone carried.
type hostLinkCall struct {
	operation, email, outcome string
	actor                     store.Actor
	hasCredential             bool
}

func newHostLinkCall(ctx context.Context, operation, email, outcome string) hostLinkCall {
	_, hasCredential := store.CredentialFromContext(ctx)
	return hostLinkCall{operation, email, outcome, store.ActorFromContext(ctx), hasCredential}
}

type fakeSignInLinkStore struct {
	issued      core.IssuedSignInLink
	issueErr    error
	deliveryErr error
	email       string
	outcome     string
	actor       store.Actor
	closed      bool
	calls       []string
	hostCalls   []hostLinkCall

	reactivated   string
	reactivateErr error
	status        store.AccountStatusResult
	hasCredential bool
}

func (f *fakeSignInLinkStore) IssueSignInLink(ctx context.Context, email string) (core.IssuedSignInLink, error) {
	f.calls = append(f.calls, "issue "+email)
	f.hostCalls = append(f.hostCalls, newHostLinkCall(ctx, "issue", email, ""))
	f.email = email
	f.actor = store.ActorFromContext(ctx)
	return f.issued, f.issueErr
}

func (f *fakeSignInLinkStore) RecordInvitationDelivery(ctx context.Context, email string, outcome string) error {
	f.calls = append(f.calls, "deliver "+email+" "+outcome)
	f.hostCalls = append(f.hostCalls, newHostLinkCall(ctx, "deliver", email, outcome))
	f.actor = store.ActorFromContext(ctx)
	f.outcome = outcome
	return f.deliveryErr
}

func (f *fakeSignInLinkStore) Close() { f.closed = true }

func (f *fakeSignInLinkStore) ReactivateAccount(ctx context.Context, email string) (store.AccountStatusResult, error) {
	f.reactivated = email
	f.actor = store.ActorFromContext(ctx)
	_, f.hasCredential = store.CredentialFromContext(ctx)
	return f.status, f.reactivateErr
}

func TestUserIssueLinkPrintsConfiguredURLAndAuditsManualDelivery(t *testing.T) {
	t.Setenv("CONVEYOR_DATABASE_URL", "postgres://deployment")
	t.Setenv(config.PublicURLEnv, "https://conveyor.example/")
	fake := &fakeSignInLinkStore{issued: core.IssuedSignInLink{Email: "owner@example.test", Value: "cv_signin_secret", ExpiresAt: time.Now()}}
	command := newUserCmd(func(context.Context, string) (signInLinkStore, error) { return fake, nil })
	var output strings.Builder
	command.SetOut(&output)
	command.SetArgs([]string{"issue-link", " OWNER@example.test "})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	host := store.Actor{ID: "conveyor-cli", Role: core.ActorSystem}
	if want := []hostLinkCall{
		{operation: "issue", email: " OWNER@example.test ", actor: host},
		{operation: "deliver", email: "owner@example.test", outcome: "fallback", actor: host},
	}; !reflect.DeepEqual(fake.hostCalls, want) {
		t.Fatalf("store calls=%+v, want %+v", fake.hostCalls, want)
	}
	if !fake.closed {
		t.Fatal("the command left the store open")
	}
	if got := output.String(); !strings.Contains(got, "https://conveyor.example/sign-in#token=cv_signin_secret") {
		t.Fatalf("output=%q", got)
	}
}

// The host command needs the address before it opens the store, and prints one
// full link under it. The value holds characters that a link must escape.
func TestUserIssueLinkPublicMatrix(t *testing.T) {
	const value, encoded = "cv_signin_a+b/c=d&e#f %", "cv_signin_a%2Bb%2Fc%3Dd%26e%23f+%25"
	const email = "invitee@example.test"
	valid, other := "https://flag.example/team/", "https://variable.example/"
	for _, tc := range publicAddressCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CONVEYOR_DATABASE_URL", "postgres://deployment")
			fake := &fakeSignInLinkStore{issued: core.IssuedSignInLink{Email: email, Value: value}}
			run := func(tc publicAddressCase) (string, string, error) {
				command := newUserCmd(func(context.Context, string) (signInLinkStore, error) {
					fake.calls = append(fake.calls, "open")
					return fake, nil
				})
				var stdout, stderr strings.Builder
				command.SetOut(&stdout)
				command.SetErr(&stderr)
				command.SetArgs(append([]string{"issue-link", email}, setPublicAddress(t, tc)...))
				err := command.Execute()
				return stdout.String(), stderr.String(), err
			}
			base := tc.base
			stdout, stderr, err := run(tc)
			if base == "" {
				requireAddressRefusal(t, err, stdout, stderr)
				if len(fake.calls) != 0 {
					t.Fatalf("the refusal reached the store: %q", fake.calls)
				}
				base = "https://flag.example/team"
				stdout, stderr, err = run(publicAddressCase{flag: &valid, variable: &other})
			}
			if err != nil {
				t.Fatal(err)
			}
			if want := []string{"open", "issue " + email, "deliver " + email + " fallback"}; !reflect.DeepEqual(fake.calls, want) || !fake.closed {
				t.Fatalf("calls = %q closed=%t, want %q", fake.calls, fake.closed, want)
			}
			if want := "Sign-in link for " + email + ":\n" + base + "/sign-in#token=" + encoded + "\n"; stdout != want {
				t.Fatalf("standard output is not the one full link under %s (%d bytes, want %d)", base, len(stdout), len(want))
			}
			requireOnlyFullLink(t, stdout, stderr, email, base, value)
		})
	}
}

func TestUserIssueLinkRefusesUnknownEmailAndMissingDatabase(t *testing.T) {
	t.Setenv("CONVEYOR_DATABASE_URL", "postgres://deployment")
	t.Setenv(config.PublicURLEnv, "https://conveyor.example")
	fake := &fakeSignInLinkStore{issueErr: store.ErrNotFound}
	command := newUserCmd(func(context.Context, string) (signInLinkStore, error) { return fake, nil })
	command.SetArgs([]string{"issue-link", "unknown@example.test"})
	if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "no active account or pending invitation") {
		t.Fatalf("unknown email error=%v", err)
	}

	t.Setenv("CONVEYOR_DATABASE_URL", "")
	command = newUserCmd(func(context.Context, string) (signInLinkStore, error) { return nil, errors.New("must not open") })
	command.SetArgs([]string{"issue-link", "owner@example.test"})
	if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "CONVEYOR_DATABASE_URL is required") {
		t.Fatalf("missing database error=%v", err)
	}
}

func TestIssueAndPrintSignInLinkDoesNotPrintWhenAuditFails(t *testing.T) {
	fake := &fakeSignInLinkStore{issued: core.IssuedSignInLink{Email: "owner@example.test", Value: "cv_signin_never_print"}, deliveryErr: errors.New("audit unavailable")}
	var output strings.Builder
	err := issueAndPrintSignInLink(t.Context(), &output, fake, "owner@example.test", "https://conveyor.example")
	if err == nil || !strings.Contains(err.Error(), "record manual sign-in-link delivery") || output.Len() != 0 || strings.Contains(err.Error(), fake.issued.Value) {
		t.Fatalf("error=%v output bytes=%d", err, output.Len())
	}
	// The same store prints the link once it can record the delivery.
	fake.deliveryErr = nil
	if err = issueAndPrintSignInLink(t.Context(), &output, fake, "owner@example.test", "https://conveyor.example"); err != nil {
		t.Fatal(err)
	}
	requireOnlyFullLink(t, output.String(), "", "owner@example.test", "https://conveyor.example", fake.issued.Value)
}

// backendSignInLinkStore runs the command against a real in-memory store and
// notes that the command closed it.
type backendSignInLinkStore struct {
	store.Backend
	closed int
}

func (s *backendSignInLinkStore) Close() { s.closed++ }

func TestUserReactivateAccount(t *testing.T) {
	const active = "{\"status\":\"active\",\"workspaces_without_active_operator\":[],\"other_workspaces_without_active_operator\":0}\n"
	run := func(open openSignInLinkStore, email string) (string, error) {
		command := newUserCmd(open)
		var output strings.Builder
		command.SetOut(&output)
		command.SetErr(io.Discard)
		command.SetArgs([]string{"reactivate", email})
		err := command.Execute()
		return output.String(), err
	}

	t.Run("Database", func(t *testing.T) {
		opened := 0
		fake := &fakeSignInLinkStore{status: store.NewAccountStatusResult(store.AccountActive, nil)}
		open := func(_ context.Context, databaseURL string) (signInLinkStore, error) {
			opened++
			if databaseURL != "postgres://deployment" {
				t.Errorf("opened %q", databaseURL)
			}
			return fake, nil
		}
		for _, missing := range []string{"", "  "} {
			t.Setenv("CONVEYOR_DATABASE_URL", missing)
			output, err := run(open, "owner@example.test")
			if err == nil || !strings.Contains(err.Error(), "CONVEYOR_DATABASE_URL is required") || strings.HasPrefix(output, "{") {
				t.Fatalf("missing database %q: error=%v output=%q", missing, err, output)
			}
			if opened != 0 || fake.reactivated != "" {
				t.Fatalf("missing database %q: opened=%d reactivated=%q", missing, opened, fake.reactivated)
			}
		}
		t.Setenv("CONVEYOR_DATABASE_URL", " postgres://deployment ")
		if output, err := run(open, " OWNER@example.test "); err != nil || output != active {
			t.Fatalf("configured database: error=%v output=%q", err, output)
		}
		if opened != 1 || fake.reactivated != " OWNER@example.test " || !fake.closed || fake.email != "" || fake.outcome != "" {
			t.Fatalf("opened=%d reactivated=%q closed=%v link=%q delivery=%q", opened, fake.reactivated, fake.closed, fake.email, fake.outcome)
		}
		if fake.actor != (store.Actor{ID: "conveyor-cli", Role: core.ActorSystem}) || fake.hasCredential {
			t.Fatalf("actor=%+v credential=%v, want the host's own actor alone", fake.actor, fake.hasCredential)
		}
		failed := &fakeSignInLinkStore{reactivateErr: errors.New("store unavailable")}
		output, err := run(func(context.Context, string) (signInLinkStore, error) { return failed, nil }, "owner@example.test")
		if err == nil || !strings.Contains(err.Error(), "store unavailable") || strings.HasPrefix(output, "{") || !failed.closed {
			t.Fatalf("failed act: error=%v output=%q closed=%v", err, output, failed.closed)
		}
	})

	t.Run("Recover", func(t *testing.T) {
		t.Setenv("CONVEYOR_DATABASE_URL", "postgres://deployment")
		st := &backendSignInLinkStore{Backend: store.NewVolatileBackend()}
		open := func(context.Context, string) (signInLinkStore, error) { return st, nil }
		ctx := store.WithActor(t.Context(), store.SystemActor())
		if _, err := st.BootstrapIdentity(ctx, config.FirstOperatorIdentity{OrganizationName: "Host", Email: "owner@example.test", DisplayName: "Owner"}, "host-token"); err != nil {
			t.Fatal(err)
		}
		owner, err := st.VerifyPersonalAccessToken(ctx, "host-token")
		if err != nil {
			t.Fatal(err)
		}
		ledger := func() []core.Event {
			t.Helper()
			events, err := st.ListEvents(store.WithWorkspace(ctx, "host"), "")
			if err != nil {
				t.Fatal(err)
			}
			return events
		}
		if _, err := st.Backend.(interface {
			DeactivateIdentityUser(context.Context, string) (core.IdentityUser, error)
		}).DeactivateIdentityUser(ctx, owner.ID); err != nil {
			t.Fatal(err)
		}
		if admin, err := st.AuthorizeInstanceAdministration(ctx, owner.ID); err != nil || admin {
			t.Fatalf("the deactivated owner administers=%v err=%v", admin, err)
		}

		before := ledger()
		output, err := run(open, "unknown@example.test")
		if err == nil || err.Error() != "cannot reactivate the account: no account has that email" || strings.HasPrefix(output, "{") {
			t.Fatalf("unknown email: error=%v output=%q", err, output)
		}
		if after := ledger(); len(after) != len(before) || st.closed != 1 {
			t.Fatalf("unknown email: events %d->%d closed=%d", len(before), len(after), st.closed)
		}

		// The repeat answers the same and records nothing.
		for attempt := range 2 {
			output, err := run(open, " OWNER@example.test ")
			if err != nil || output != active {
				t.Fatalf("run %d: error=%v output=%q", attempt, err, output)
			}
			after := ledger()
			if len(after) != len(before)+1 {
				t.Fatalf("run %d: events %d->%d, want one event in all", attempt, len(before), len(after))
			}
			event := after[len(before)]
			if event.Kind != "identity.account_reactivated" || event.ActorID != "conveyor-cli" || event.ActorRole != core.ActorSystem {
				t.Fatalf("run %d: event kind=%s actor=%s role=%s", attempt, event.Kind, event.ActorID, event.ActorRole)
			}
		}
		if admin, err := st.AuthorizeInstanceAdministration(ctx, owner.ID); err != nil || !admin || st.closed != 3 {
			t.Fatalf("after the recovery the owner administers=%v err=%v closed=%d", admin, err, st.closed)
		}
	})
}
