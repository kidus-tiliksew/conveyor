package main

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

type fakeSignInLinkStore struct {
	issued      core.IssuedSignInLink
	issueErr    error
	deliveryErr error
	email       string
	outcome     string
	actor       store.Actor
	closed      bool
	calls       []string
}

func (f *fakeSignInLinkStore) IssueSignInLink(ctx context.Context, email string) (core.IssuedSignInLink, error) {
	f.calls = append(f.calls, "issue "+email)
	f.email = email
	f.actor = store.ActorFromContext(ctx)
	return f.issued, f.issueErr
}

func (f *fakeSignInLinkStore) RecordInvitationDelivery(ctx context.Context, email string, outcome string) error {
	f.calls = append(f.calls, "deliver "+email+" "+outcome)
	f.actor = store.ActorFromContext(ctx)
	f.outcome = outcome
	return f.deliveryErr
}

func (f *fakeSignInLinkStore) Close() { f.closed = true }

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
	if fake.email != " OWNER@example.test " || fake.outcome != "fallback" || fake.actor.ID != hostLocalSignInLinkActorID || fake.actor.Role != core.ActorSystem || !fake.closed {
		t.Fatalf("store call email=%q outcome=%q actor=%+v closed=%v", fake.email, fake.outcome, fake.actor, fake.closed)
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
