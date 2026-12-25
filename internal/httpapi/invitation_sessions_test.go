package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/mailer"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

type invitationSessionFixture struct {
	credential core.AuthenticatedCredential
	issued     []string
	deliveries []string
	// scoped records every IssueInvitationSignInLink call as
	// "workspace|email|purpose". refuse, when set, decides whether a scoped
	// call answers store.ErrNotFound.
	scoped []string
	refuse func(workspaceID, email string) bool
}

func (f *invitationSessionFixture) IssueSignInLink(_ context.Context, email string) (core.IssuedSignInLink, error) {
	value := fmt.Sprintf("cv_signin_secret-%d", len(f.issued)+1)
	f.issued = append(f.issued, value)
	return core.IssuedSignInLink{Email: email, Value: value, ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func (f *invitationSessionFixture) IssueInvitationSignInLink(ctx context.Context, workspaceID, email string, purpose store.SignInLinkPurpose) (core.IssuedSignInLink, error) {
	f.scoped = append(f.scoped, workspaceID+"|"+email+"|"+string(purpose))
	if f.refuse != nil && f.refuse(workspaceID, email) {
		return core.IssuedSignInLink{}, store.ErrNotFound
	}
	return f.IssueSignInLink(ctx, email)
}

// IssueMemberRecoveryLink records its call in scoped as "workspace|user|recovery".
func (f *invitationSessionFixture) IssueMemberRecoveryLink(ctx context.Context, workspaceID, userID string) (core.IssuedSignInLink, error) {
	f.scoped = append(f.scoped, workspaceID+"|"+userID+"|recovery")
	return f.IssueSignInLink(ctx, "member@example.test")
}

func (f *invitationSessionFixture) RedeemSignInLink(context.Context, string) (core.DashboardSession, core.IdentityUser, error) {
	return core.DashboardSession{}, core.IdentityUser{}, nil
}

func (f *invitationSessionFixture) SignInWithPassword(context.Context, string, string) (core.DashboardSession, core.IdentityUser, error) {
	return core.DashboardSession{}, core.IdentityUser{}, core.ErrInvalidCredential
}

func (f *invitationSessionFixture) SetOwnPassword(context.Context, string, string, string, string) error {
	return nil
}

func (f *invitationSessionFixture) VerifyDashboardSession(context.Context, string) (core.AuthenticatedCredential, error) {
	return f.credential, nil
}

func (f *invitationSessionFixture) RevokeDashboardSession(context.Context, string, string) error {
	return nil
}

func (f *invitationSessionFixture) RecordInvitationDelivery(_ context.Context, _ string, outcome string) error {
	f.deliveries = append(f.deliveries, outcome)
	return nil
}

// fakeMailSender records every send and answers with err or a receipt. A
// nil err with an empty receipt answers a fixed SMTP receipt.
type fakeMailSender struct {
	mu       sync.Mutex
	messages []mailer.Message
	err      error
	receipt  mailer.Receipt
	// refuse, when set, fails the test on any send.
	refuse *testing.T
}

func (f *fakeMailSender) Send(ctx context.Context, msg mailer.Message) (mailer.Receipt, error) {
	if f.refuse != nil {
		f.refuse.Error("unexpected mail send")
	}
	if ctx == nil {
		return mailer.Receipt{}, errors.New("nil context")
	}
	f.mu.Lock()
	f.messages = append(f.messages, msg)
	f.mu.Unlock()
	if f.err != nil {
		return mailer.Receipt{}, f.err
	}
	if f.receipt != (mailer.Receipt{}) {
		return f.receipt, nil
	}
	return mailer.Receipt{Provider: mailer.ProviderSMTP, MessageID: "<fake@conveyor.example>"}, nil
}

func (f *fakeMailSender) sent() []mailer.Message {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]mailer.Message(nil), f.messages...)
}

// TestInvitationLinkResponsePolicyAndFragmentFormat covers the three
// delivery outcomes through the shared sender (req-outbound-email AC-3.2;
// req-invitations-and-sign-in AC-1.1, AC-1.4; component-identity-membership
// invariant 26).
func TestInvitationLinkResponsePolicyAndFragmentFormat(t *testing.T) {
	t.Run("no mail surfaces one fragment link", func(t *testing.T) {
		fixture := &invitationSessionFixture{}
		server := NewServer(nil)
		server.InvitationSessions = fixture
		if server.MailConfigured() {
			t.Fatal("a new server has mail configured")
		}
		request := httptest.NewRequest("POST", "http://conveyor.example/v1/workspaces/demo/members", nil)
		result, err := server.issueAndDeliverSignInLink(request, "demo", "invitee@example.test", store.SignInLinkResend)
		if err != nil {
			t.Fatal("issuing the invitation link failed")
		}
		if result.Delivery != "fallback" || result.SignInURL != "http://conveyor.example/sign-in#token=cv_signin_secret-1" {
			t.Fatalf("delivery %q with link present=%v, want fallback with the expected link", invitationDeliveryLabel(result.Delivery), result.SignInURL != "")
		}
		if strings.Contains(result.SignInURL, "?token=") || len(fixture.deliveries) != 1 || fixture.deliveries[0] != "fallback" {
			t.Fatalf("query-form link=%v, recorded deliveries %v", strings.Contains(result.SignInURL, "?token="), invitationDeliveryLabels(fixture.deliveries))
		}
	})

	t.Run("configured mail sends one message with exactly one link", func(t *testing.T) {
		fixture := &invitationSessionFixture{}
		sender := &fakeMailSender{}
		server := NewServer(nil)
		server.InvitationSessions = fixture
		server.InvitationDelivery = config.InvitationDelivery{PublicURL: "https://conveyor.example"}
		server.MailSender = sender
		request := httptest.NewRequest("POST", "https://conveyor.example/v1/workspaces/demo/members", nil)
		result, err := server.issueAndDeliverSignInLink(request, "demo", "invitee@example.test", store.SignInLinkInvitation)
		if err != nil {
			t.Fatal("issuing the invitation link failed")
		}
		if result.Delivery != "sent" || result.SignInURL != "" {
			t.Fatalf("delivery %q with link present=%v, want sent without a link", invitationDeliveryLabel(result.Delivery), result.SignInURL != "")
		}
		sent := sender.sent()
		link := "https://conveyor.example/sign-in#token=cv_signin_secret-1"
		if len(sent) != 1 || sent[0].To != "invitee@example.test" || sent[0].Subject != "Sign in to Conveyor" || strings.Count(sent[0].Text, link) != 1 {
			t.Fatalf("sent %d messages, want one invitation with exactly one link", len(sent))
		}
		if sent[0].HTML != "" || sent[0].ReplyTo != "" || len(sent[0].Headers) != 0 || sent[0].IdempotencyKey != "" {
			t.Fatalf("invitation message carries more than the link: html=%v reply-to=%v headers=%d idempotency key=%v",
				sent[0].HTML != "", sent[0].ReplyTo != "", len(sent[0].Headers), sent[0].IdempotencyKey != "")
		}
		if strings.Count(sent[0].Text, "cv_signin_") != 1 {
			t.Fatalf("the message text carries %d sign-in tokens, want 1", strings.Count(sent[0].Text, "cv_signin_"))
		}
		if fmt.Sprint(fixture.deliveries) != "[sent]" {
			t.Fatalf("recorded deliveries %v, want [sent]", invitationDeliveryLabels(fixture.deliveries))
		}
	})

	for _, failure := range []struct {
		name string
		err  error
	}{
		{"transient", &mailer.SendError{Provider: mailer.ProviderResend, Class: mailer.Transient, Reason: "the provider had a server error", HTTPStatus: 503}},
		{"permanent", &mailer.SendError{Provider: mailer.ProviderSMTP, Class: mailer.Permanent, Reason: "the SMTP server refused the recipient", SMTPCode: 550}},
		{"unclassified", errors.New("dial tcp: secret-bearing text cv_signin_secret")},
	} {
		t.Run("configured "+failure.name+" failure never returns link and resend rotates", func(t *testing.T) {
			fixture := &invitationSessionFixture{}
			sender := &fakeMailSender{err: failure.err}
			server := NewServer(nil)
			server.InvitationSessions = fixture
			server.InvitationDelivery = config.InvitationDelivery{PublicURL: "https://conveyor.example"}
			server.MailSender = sender
			request := httptest.NewRequest("POST", "https://conveyor.example/v1/workspaces/demo/members", nil)
			first, err := server.issueAndDeliverSignInLink(request, "demo", "invitee@example.test", store.SignInLinkResend)
			if err != nil {
				t.Fatal("issuing the first invitation link failed")
			}
			second, err := server.issueAndDeliverSignInLink(request, "demo", "invitee@example.test", store.SignInLinkResend)
			if err != nil {
				t.Fatal("issuing the second invitation link failed")
			}
			if first.Delivery != "failed" || first.SignInURL != "" || second.Delivery != "failed" || second.SignInURL != "" {
				t.Fatalf("deliveries %q and %q with links present=%v,%v, want failed without links",
					invitationDeliveryLabel(first.Delivery), invitationDeliveryLabel(second.Delivery), first.SignInURL != "", second.SignInURL != "")
			}
			if len(fixture.issued) != 2 || fixture.issued[0] == fixture.issued[1] || fmt.Sprint(fixture.deliveries) != "[failed failed]" || len(sender.sent()) != 2 {
				t.Fatalf("issued %d links (rotated=%v), recorded deliveries %v, sends=%d",
					len(fixture.issued), len(fixture.issued) == 2 && fixture.issued[0] != fixture.issued[1], invitationDeliveryLabels(fixture.deliveries), len(sender.sent()))
			}
		})
	}
}

// refreshOutputSessions delegates to a real session store and replaces the
// refresh output of each successful verification, so the HTTP boundary's
// cookie contract is driven by exactly the value a store would return.
type refreshOutputSessions struct {
	store.InvitationSessionStore
	expires time.Time
}

func (s refreshOutputSessions) VerifyDashboardSession(ctx context.Context, candidate string) (core.AuthenticatedCredential, error) {
	credential, err := s.InvitationSessionStore.VerifyDashboardSession(ctx, candidate)
	if err == nil {
		credential.SessionExpiresAt = s.expires
	}
	return credential, err
}

// volatileSessionServer signs the deployment owner in on a volatile backend
// and returns the real server over it with the session cookie value.
func volatileSessionServer(t *testing.T) (*Server, store.Backend, core.DashboardSession) {
	t.Helper()
	st := store.NewVolatileBackend()
	t.Cleanup(st.Close)
	ctx := store.WithActor(t.Context(), store.SystemActor())
	if _, err := st.BootstrapIdentity(ctx, config.FirstOperatorIdentity{OrganizationName: "Cookie Org", Email: "cookie-owner@example.test", DisplayName: "Cookie Owner"}, "cookie-bootstrap"); err != nil {
		t.Fatal("bootstrapping the cookie fixture identity failed")
	}
	link, err := st.IssueSignInLink(ctx, "cookie-owner@example.test")
	if err != nil {
		t.Fatal("issuing the cookie fixture sign-in link failed")
	}
	session, _, err := st.RedeemSignInLink(ctx, link.Value)
	if err != nil {
		t.Fatal("redeeming the cookie fixture sign-in link failed")
	}
	server := NewServer(st)
	server.InvitationDelivery.PublicURL = "https://conveyor.example"
	return server, st, session
}

func getMeWithSession(server *Server, value string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, "/v1/me", nil)
	request.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: value})
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	return response
}

// TestDashboardSessionCookieRefreshContract proves that the authentication
// boundary re-sets the session cookie only for nonzero refresh output, with
// the existing attributes and the exact stored expiry, and never on refusal
// (component-identity-membership).
func TestDashboardSessionCookieRefreshContract(t *testing.T) {
	t.Run("zero refresh output sends no cookie", func(t *testing.T) {
		server, st, session := volatileSessionServer(t)
		server.InvitationSessions = refreshOutputSessions{InvitationSessionStore: st}
		response := getMeWithSession(server, session.Value)
		if response.Code != http.StatusOK || response.Header().Values("Set-Cookie") != nil {
			t.Fatalf("status=%d set-cookie headers=%d", response.Code, len(response.Header().Values("Set-Cookie")))
		}
	})
	t.Run("winning refresh sends the stored expiry", func(t *testing.T) {
		server, st, session := volatileSessionServer(t)
		expires := time.Now().UTC().Add(7 * 24 * time.Hour).Truncate(time.Second)
		server.InvitationSessions = refreshOutputSessions{InvitationSessionStore: st, expires: expires}
		response := getMeWithSession(server, session.Value)
		cookies := response.Result().Cookies()
		if response.Code != http.StatusOK || len(cookies) != 1 {
			t.Fatalf("status=%d cookies=%d", response.Code, len(cookies))
		}
		cookie := cookies[0]
		if cookie.Name != dashboardSessionCookie || cookie.Value != session.Value || cookie.Path != "/v1" || !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode || !cookie.Expires.Equal(expires) || cookie.MaxAge <= 0 {
			t.Fatalf("refreshed cookie differs: name=%v value=%v path=%v http-only=%v secure=%v same-site=%v expiry=%v max-age set=%v",
				cookie.Name == dashboardSessionCookie, cookie.Value == session.Value, cookie.Path == "/v1", cookie.HttpOnly, cookie.Secure,
				cookie.SameSite == http.SameSiteStrictMode, cookie.Expires.Equal(expires), cookie.MaxAge > 0)
		}
	})
	t.Run("refusal sends no cookie", func(t *testing.T) {
		server, st, session := volatileSessionServer(t)
		server.InvitationSessions = refreshOutputSessions{InvitationSessionStore: st, expires: time.Now().UTC().Add(time.Hour)}
		auth, err := st.VerifyDashboardSession(t.Context(), session.Value)
		if err != nil {
			t.Fatal("verifying the fixture session failed")
		}
		if err = st.RevokeDashboardSession(store.WithActor(t.Context(), store.SystemActor()), auth.OwnerUserID, session.ID); err != nil {
			t.Fatal("revoking the fixture session failed")
		}
		response := getMeWithSession(server, session.Value)
		if response.Code != http.StatusUnauthorized || response.Header().Values("Set-Cookie") != nil {
			t.Fatalf("status=%d set-cookie headers=%d", response.Code, len(response.Header().Values("Set-Cookie")))
		}
	})
}

// TestDashboardSessionFreshVerificationSetsNoCookie proves through the real
// volatile store that requests inside the refresh interval send no cookie.
func TestDashboardSessionFreshVerificationSetsNoCookie(t *testing.T) {
	server, _, session := volatileSessionServer(t)
	for call := 1; call <= 2; call++ {
		response := getMeWithSession(server, session.Value)
		if response.Code != http.StatusOK || response.Header().Values("Set-Cookie") != nil {
			t.Fatalf("request %d status=%d set-cookie headers=%d", call, response.Code, len(response.Header().Values("Set-Cookie")))
		}
	}
}

// TestRevokedInvitationMatchesUsedLink proves over the real server and store
// that the link of a revoked invitation gets the same answer as a used link,
// byte for byte, and opens no session. No failure message prints a link.
func TestRevokedInvitationMatchesUsedLink(t *testing.T) {
	h := newScopedInvitationHarness(t)
	issue := func(email string) string {
		t.Helper()
		h.grant(email, "alpha", core.WorkspaceRoleViewer)
		link, err := h.st.IssueInvitationSignInLink(h.ownerCtx, "alpha", email, store.SignInLinkInvitation)
		if err != nil {
			t.Fatal("issuing the fixture sign-in link failed")
		}
		return link.Value
	}
	redeem := func(value string) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(map[string]string{"token": value})
		if err != nil {
			t.Fatal("encoding the redemption request failed")
		}
		request := httptest.NewRequest(http.MethodPost, "/v1/sign-in/redeem", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		h.server.Handler().ServeHTTP(response, request)
		return response
	}

	used := issue("used-link@example.test")
	first := redeem(used)
	cookies := first.Result().Cookies()
	if first.Code != http.StatusOK || len(cookies) != 1 || cookies[0].Name != dashboardSessionCookie || cookies[0].Value == "" {
		t.Fatalf("first redemption status=%d cookies=%d, want 200 with one session cookie", first.Code, len(cookies))
	}
	replay := redeem(used)

	revoked := issue("revoked-link@example.test")
	if response := h.call(http.MethodDelete, "/v1/workspaces/alpha/invitations/revoked-link@example.test", "", nil); response.Code != http.StatusNoContent {
		t.Fatalf("revocation status=%d, want 204", response.Code)
	}
	refused := redeem(revoked)

	const answer = "invalid or expired sign-in link\n"
	for _, response := range []struct {
		name string
		got  *httptest.ResponseRecorder
	}{{"used", replay}, {"revoked", refused}} {
		if response.got.Code != http.StatusUnauthorized || response.got.Body.String() != answer || response.got.Header().Values("Set-Cookie") != nil {
			t.Fatalf("%s link status=%d usual body=%v set-cookie headers=%d, want 401 with the usual body and no cookie",
				response.name, response.got.Code, response.got.Body.String() == answer, len(response.got.Header().Values("Set-Cookie")))
		}
	}
	if !bytes.Equal(replay.Body.Bytes(), refused.Body.Bytes()) {
		t.Fatal("the revoked link's answer differs from the used link's")
	}
}

// invitationDeliveryLabel names a delivery outcome from its closed set and labels
// any other value unknown, so a failure message never prints a value the
// code under test produced.
func invitationDeliveryLabel(value string) string {
	switch value {
	case "fallback", "sent", "failed", "":
		return value
	}
	return "unknown"
}

// invitationDeliveryLabels applies invitationDeliveryLabel to each recorded outcome.
func invitationDeliveryLabels(values []string) []string {
	labels := make([]string, len(values))
	for index, value := range values {
		labels[index] = invitationDeliveryLabel(value)
	}
	return labels
}

// memberLinkCanary is a credential inside the injected store errors. No answer
// and no log line may hold it.
const memberLinkCanary = "cv_pat_canaryid_Ab3dE6gH9jK2mN5pQ8sT1vW4y"

// memberLinkProbe sits between the server and the real store. It notes the
// order of the steps, and it can fail the store's own issue step or the record
// step. A failed step names the sign-in link in its error, as a careless
// driver could.
type memberLinkProbe struct {
	store.InvitationSessionStore
	store.MembershipStore
	mail        *fakeMailSender
	trace       []string
	issued      []core.IssuedSignInLink
	records     []string
	beforeIssue func()
	failIssue   bool
	failLookup  bool
	failRecord  bool
}

func (p *memberLinkProbe) GrantWorkspaceRole(ctx context.Context, email, workspaceID string, role core.WorkspaceRole) (core.MembershipGrant, error) {
	granted, err := p.MembershipStore.GrantWorkspaceRole(ctx, email, workspaceID, role)
	p.trace = append(p.trace, "grant")
	return granted, err
}

func (p *memberLinkProbe) issue(ctx context.Context, act func(context.Context) (core.IssuedSignInLink, error)) (core.IssuedSignInLink, error) {
	p.trace = append(p.trace, "issue")
	if p.beforeIssue != nil {
		p.beforeIssue()
	}
	if p.failLookup {
		return core.IssuedSignInLink{}, errors.New("issue step broke with " + memberLinkCanary)
	}
	if p.failIssue {
		ctx = store.WithIdentityTestHook(ctx, func(stage string) error {
			if stage == store.IdentityHookSignInLinkStored {
				return errors.New("issue step broke with " + memberLinkCanary + " at https://conveyor.example/sign-in#token=cv_signin_canaryid_Ab3dE6gH9jK2mN5pQ8sT1vW4y")
			}
			return nil
		})
	}
	issued, err := act(ctx)
	if err == nil {
		p.issued = append(p.issued, issued)
	}
	return issued, err
}

func (p *memberLinkProbe) IssueInvitationSignInLink(ctx context.Context, workspaceID, email string, purpose store.SignInLinkPurpose) (core.IssuedSignInLink, error) {
	return p.issue(ctx, func(ctx context.Context) (core.IssuedSignInLink, error) {
		return p.InvitationSessionStore.IssueInvitationSignInLink(ctx, workspaceID, email, purpose)
	})
}

func (p *memberLinkProbe) IssueMemberRecoveryLink(ctx context.Context, workspaceID, userID string) (core.IssuedSignInLink, error) {
	return p.issue(ctx, func(ctx context.Context) (core.IssuedSignInLink, error) {
		return p.InvitationSessionStore.IssueMemberRecoveryLink(ctx, workspaceID, userID)
	})
}

func (p *memberLinkProbe) Send(ctx context.Context, message mailer.Message) (mailer.Receipt, error) {
	p.trace = append(p.trace, "send")
	return p.mail.Send(ctx, message)
}

func (p *memberLinkProbe) RecordInvitationDelivery(ctx context.Context, email, outcome string) error {
	p.trace = append(p.trace, "record")
	p.records = append(p.records, email+"|"+outcome)
	if p.failRecord {
		link := "no link"
		if len(p.issued) > 0 {
			link = "https://conveyor.example/sign-in#token=" + p.issued[len(p.issued)-1].Value
		}
		// A missing row here is a failure and must not read as a refusal.
		return fmt.Errorf("record step broke with %s at %s: %w", memberLinkCanary, link, store.ErrNotFound)
	}
	return p.InvitationSessionStore.RecordInvitationDelivery(ctx, email, outcome)
}

// memberLinkAct is one of the three routes that issue and deliver a link.
type memberLinkAct struct {
	name, email, path, body, kind string
	success                       int
	// role is the role that the answer names. Only a grant names one.
	role string
}

// TestMemberLinkDeliveryMatrix proves, for a grant, a resend and a recovery
// link, the answer, the email, the recorded outcome, the kept state and the
// log for each way that a delivery can end.
func TestMemberLinkDeliveryMatrix(t *testing.T) {
	const memberEmail, senderEmail = "matrix-member@example.test", "owner@example.test"
	acts := []memberLinkAct{
		{name: "grant", email: "matrix-new@example.test", path: "/v1/workspaces/alpha/members", body: `{"email":"  Matrix-New@Example.test ","role":"executor"}`, success: http.StatusCreated, role: "executor"},
		{name: "resend", email: "matrix-invited@example.test", path: "/v1/workspaces/alpha/invitations/Matrix-Invited@example.TEST/resend", kind: "workspace.invitation_resent", success: http.StatusOK},
		{name: "recovery", email: memberEmail, path: "", kind: store.EventMemberRecoveryLinkSent, success: http.StatusOK},
	}
	refusedMail := &mailer.SendError{Provider: mailer.ProviderSMTP, Class: mailer.Permanent, Reason: "the SMTP server refused the recipient", SMTPCode: 550}
	cells := []struct {
		name                  string
		mailOn                bool
		mailErr               error
		failIssue, failRecord bool
		failLookup            bool
		// outcome is the one delivery outcome that Conveyor tries to record.
		outcome string
		// logs names the failure lines in order.
		logs []string
	}{
		{name: "off", outcome: "fallback"},
		{name: "sent", mailOn: true, outcome: "sent"},
		{name: "sendError", mailOn: true, mailErr: refusedMail, outcome: "failed", logs: []string{"mail"}},
		{name: "issue", mailOn: true, failIssue: true, outcome: "failed", logs: []string{"issue"}},
		{name: "issueOff", failIssue: true, outcome: "failed", logs: []string{"issue"}},
		{name: "recordOff", failRecord: true, outcome: "fallback", logs: []string{"record"}},
		{name: "recordSent", mailOn: true, failRecord: true, outcome: "sent", logs: []string{"record"}},
		{name: "recordSendError", mailOn: true, mailErr: refusedMail, failRecord: true, outcome: "failed", logs: []string{"mail", "record"}},
		{name: "both", mailOn: true, failIssue: true, failRecord: true, outcome: "failed", logs: []string{"issue", "record"}},
		// The store failed before it found the member, so there is no address
		// to record an outcome for.
		{name: "lookup", mailOn: true, failLookup: true, logs: []string{"issue"}},
	}
	for _, act := range acts {
		for _, cell := range cells {
			if cell.failLookup && act.name != "recovery" {
				continue
			}
			t.Run(act.name+"/"+cell.name, func(t *testing.T) {
				h := newScopedInvitationHarness(t)
				member := h.person(memberEmail, map[string]core.WorkspaceRole{"alpha": core.WorkspaceRoleMaintainer, "beta": core.WorkspaceRoleViewer})
				h.grant("matrix-invited@example.test", "alpha", core.WorkspaceRoleViewer)
				path := act.path
				if act.name == "recovery" {
					path = "/v1/workspaces/alpha/members/" + member.ID + "/recovery-link"
				}
				var earlier core.IssuedSignInLink
				if act.name != "grant" {
					system := store.WithActor(t.Context(), store.SystemActor())
					issue := func() (core.IssuedSignInLink, error) { return h.st.IssueSignInLink(system, act.email) }
					if act.name == "resend" {
						// A host link to an invited address records a resend of its
						// own, and this case counts the operator's resend alone.
						issue = func() (core.IssuedSignInLink, error) {
							return h.st.IssueInvitationSignInLink(system, "alpha", act.email, store.SignInLinkInvitation)
						}
					}
					var err error
					if earlier, err = issue(); err != nil {
						t.Fatal("issuing the earlier link failed")
					}
				}
				probe := &memberLinkProbe{InvitationSessionStore: h.st, MembershipStore: h.st, mail: &fakeMailSender{err: cell.mailErr},
					failIssue: cell.failIssue, failLookup: cell.failLookup, failRecord: cell.failRecord}
				h.server.InvitationSessions, h.server.Memberships = probe, probe
				h.server.InvitationDelivery = config.InvitationDelivery{PublicURL: "https://conveyor.example"}
				if cell.mailOn {
					h.server.MailSender = probe
				}
				type kept struct {
					invitations []core.WorkspaceInvitation
					alpha, beta []core.WorkspaceMembership
				}
				state := func() kept {
					t.Helper()
					var got kept
					var err error
					if got.invitations, err = h.st.ListWorkspaceInvitations(h.ownerCtx, "alpha"); err != nil {
						t.Fatal("listing the invitations failed")
					}
					if got.alpha, err = h.st.ListWorkspaceMembers(h.ownerCtx, h.owner.ID, "alpha"); err != nil {
						t.Fatal("listing the members of alpha failed")
					}
					if got.beta, err = h.st.ListWorkspaceMembers(h.ownerCtx, h.owner.ID, "beta"); err != nil {
						t.Fatal("listing the members of beta failed")
					}
					if len(got.invitations) == 0 || len(got.alpha) != 2 || len(got.beta) != 2 {
						t.Fatalf("the fixture shows %d invitations and %d and %d members", len(got.invitations), len(got.alpha), len(got.beta))
					}
					return got
				}
				before := state()
				// A grant is stored before the link is issued, so a later
				// failure cannot take it back.
				probe.beforeIssue = func() {
					if act.name == "grant" {
						before = state()
						if !slices.ContainsFunc(before.invitations, func(item core.WorkspaceInvitation) bool {
							return item.Email == act.email && item.Role == core.WorkspaceRoleExecutor && item.InvitedBy == h.owner.ID
						}) {
							t.Error("the invitation was not stored before the link was issued")
						}
					}
				}
				captured := captureStandardLog(t)
				requestID := "member-link-" + act.name + "-" + cell.name
				response := h.call(http.MethodPost, path, act.body, map[string]string{"X-Request-Id": requestID})

				// Answer.
				stored := !cell.failIssue && !cell.failLookup
				answered := stored && !cell.failRecord
				body := response.Body.String()
				if answered {
					if response.Code != act.success {
						t.Fatalf("the answer has status %d, want %d", response.Code, act.success)
					}
					var answer map[string]any
					if err := json.Unmarshal(response.Body.Bytes(), &answer); err != nil {
						t.Fatal("the answer is not JSON")
					}
					want := map[string]any{"email": act.email, "role": act.role, "delivery": cell.outcome}
					if got, _ := answer["delivery"].(string); got != cell.outcome {
						t.Fatalf("the answer's delivery is %q, want %q", invitationDeliveryLabel(got), cell.outcome)
					}
					if !cell.mailOn {
						want["sign_in_url"] = "https://conveyor.example/sign-in#token=" + probe.issued[0].Value
					}
					if _, shown := answer["sign_in_url"]; shown == cell.mailOn {
						t.Fatalf("the answer shows a sign_in_url=%v with mail on=%v", shown, cell.mailOn)
					}
					if !reflect.DeepEqual(answer, want) {
						t.Fatalf("the answer has %d fields or other values than the %d expected", len(answer), len(want))
					}
				} else if response.Code != http.StatusInternalServerError || body != "internal server error\n" {
					t.Fatalf("the answer has status %d and the generic text=%v, want a generic 500", response.Code, body == "internal server error\n")
				}
				if shown := strings.Contains(body, "cv_signin_"); shown != (answered && !cell.mailOn) || strings.Contains(body, memberLinkCanary) {
					t.Fatalf("the answer holds a link=%v and the store's error text=%v", shown, strings.Contains(body, memberLinkCanary))
				}

				// Email.
				sent := probe.mail.sent()
				if stored && cell.mailOn {
					if len(sent) != 1 || sent[0].To != act.email {
						t.Fatalf("%d messages were sent and the first went to the person=%v (to the sender=%v), want one to the person", len(sent), len(sent) > 0 && sent[0].To == act.email, len(sent) > 0 && sent[0].To == senderEmail)
					}
					if strings.Count(sent[0].Text, "https://conveyor.example/sign-in#token="+probe.issued[0].Value) != 1 {
						t.Fatal("the message does not hold the issued link exactly once")
					}
				} else if len(sent) != 0 {
					t.Fatalf("%d messages were sent, want none", len(sent))
				}

				// Recorded outcome, and the order of the steps.
				var records []string
				steps := []string{"issue"}
				if act.name == "grant" {
					steps = []string{"grant", "issue"}
				}
				if stored && cell.mailOn {
					steps = append(steps, "send")
				}
				if cell.outcome != "" {
					records = []string{act.email + "|" + cell.outcome}
					steps = append(steps, "record")
				}
				if !slices.Equal(probe.records, records) {
					t.Fatalf("%d outcomes were given to the store, want %d: %q", len(probe.records), len(records), records)
				}
				if !slices.Equal(probe.trace, steps) {
					t.Fatalf("the steps ran as %v, want %v", probe.trace, steps)
				}

				// Kept state.
				if after := state(); !reflect.DeepEqual(after, before) {
					t.Fatalf("the delivery changed the stored invitations or roles: %d and %d invitations", len(before.invitations), len(after.invitations))
				}
				if act.kind != "" {
					want := 0
					if stored {
						want = 1
					}
					if events := h.workspaceEvents("alpha", act.kind); len(events) != want {
						t.Fatalf("the workspace records %d %s events, want %d", len(events), act.kind, want)
					}
				}
				redeems := func(link core.IssuedSignInLink) bool {
					_, user, err := h.st.RedeemSignInLink(t.Context(), link.Value)
					return err == nil && user.Email == act.email
				}
				if stored {
					if earlier.Value != "" && redeems(earlier) {
						t.Fatal("the earlier link still signs in after a new one was issued")
					}
					if len(probe.issued) != 1 || !redeems(probe.issued[0]) {
						t.Fatalf("%d links were issued, or the new one does not sign in", len(probe.issued))
					}
				} else if len(probe.issued) != 0 || earlier.Value != "" && !redeems(earlier) {
					t.Fatalf("%d links were issued, or the earlier link ended with a link that was never stored", len(probe.issued))
				}

				// Log.
				logged := captured.String()
				var lines []string
				for _, line := range strings.Split(strings.TrimSpace(logged), "\n") {
					switch {
					case strings.Contains(line, "store failure") && strings.Contains(line, "issue step broke"):
						lines = append(lines, "issue")
					case strings.Contains(line, "store failure") && strings.Contains(line, "record step broke"):
						lines = append(lines, "record")
					case strings.Contains(line, "invitation email:") && strings.Contains(line, refusedMail.Reason):
						lines = append(lines, "mail")
						continue
					case strings.Contains(line, "store failure") || strings.Contains(line, "step broke"):
						t.Fatal("a failure line names no known cause")
					default:
						continue
					}
					if !strings.Contains(line, `request_id="`+requestID+`"`) {
						t.Fatal("a store failure line does not name the request")
					}
				}
				if !slices.Equal(lines, cell.logs) {
					t.Fatalf("the log names the failures %v, want %v", lines, cell.logs)
				}
				if strings.Contains(logged, memberLinkCanary) || strings.Contains(logged, "cv_signin_") {
					t.Fatalf("the log holds the credential=%v or a link=%v", strings.Contains(logged, memberLinkCanary), strings.Contains(logged, "cv_signin_"))
				}
			})
		}
	}
}

// TestMemberLinkEmailAddress sends each request to a foreign host with a
// forwarded protocol, as an operator could to receive a member's link. A
// recovery email starts with the configured public address or is not sent. A
// grant and a resend keep the address they used before, in every mail setting.
func TestMemberLinkEmailAddress(t *testing.T) {
	const (
		public, foreign = "https://conveyor.example", "https://foreign.example"
		memberEmail     = "address-member@example.test"
		notSent         = "recovery email: not sent because CONVEYOR_PUBLIC_URL is not set"
	)
	refusedMail := &mailer.SendError{Provider: mailer.ProviderSMTP, Class: mailer.Permanent, Reason: "the SMTP server refused the recipient", SMTPCode: 550}
	acts := []memberLinkAct{
		{name: "grant", email: "address-new@example.test", path: "/v1/workspaces/alpha/members", body: `{"email":"address-new@example.test","role":"viewer"}`, success: http.StatusCreated, role: "viewer"},
		{name: "resend", email: "address-invited@example.test", path: "/v1/workspaces/alpha/invitations/address-invited@example.test/resend", success: http.StatusOK},
		{name: "recovery", email: memberEmail, success: http.StatusOK},
	}
	cells := []struct {
		name    string
		mailOn  bool
		mailErr error
		outcome string
	}{
		{"off", false, nil, "fallback"},
		{"sent", true, nil, "sent"},
		{"sendError", true, refusedMail, "failed"},
	}
	// start serves a fresh deployment with one member and one invitation.
	start := func(t *testing.T, address string, mailOn bool, mailErr error) (*scopedInvitationHarness, *memberLinkProbe, core.IdentityUser) {
		t.Helper()
		h := newScopedInvitationHarness(t)
		member := h.person(memberEmail, map[string]core.WorkspaceRole{"alpha": core.WorkspaceRoleContributor})
		h.grant("address-invited@example.test", "alpha", core.WorkspaceRoleViewer)
		probe := &memberLinkProbe{InvitationSessionStore: h.st, MembershipStore: h.st, mail: &fakeMailSender{err: mailErr}}
		h.server.InvitationSessions, h.server.Memberships = probe, probe
		h.server.InvitationDelivery = config.InvitationDelivery{PublicURL: address}
		if mailOn {
			h.server.MailSender = probe
		}
		return h, probe, member
	}
	send := func(h *scopedInvitationHarness, path, body string) *httptest.ResponseRecorder {
		return h.call(http.MethodPost, "http://foreign.example"+path, body, map[string]string{"X-Forwarded-Proto": "https"})
	}
	recovery := func(userID string) string { return "/v1/workspaces/alpha/members/" + userID + "/recovery-link" }
	members := func(t *testing.T, h *scopedInvitationHarness) []core.WorkspaceMembership {
		t.Helper()
		items, err := h.st.ListWorkspaceMembers(h.ownerCtx, h.owner.ID, "alpha")
		if err != nil || len(items) != 2 {
			t.Fatalf("alpha lists %d members, read failed=%v", len(items), err != nil)
		}
		return items
	}
	// stored counts the recorded outcomes of one kind and fails when any
	// recorded event holds a link or the foreign host. The in-memory reader
	// returns the deployment's events too.
	stored := func(t *testing.T, h *scopedInvitationHarness, outcome string) int {
		t.Helper()
		events, err := h.st.ListEvents(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "alpha"), "")
		if err != nil || len(events) == 0 {
			t.Fatalf("the ledger shows %d events, read failed=%v", len(events), err != nil)
		}
		count := 0
		for _, event := range events {
			if payload := string(event.Payload); strings.Contains(payload, "cv_signin_") || strings.Contains(payload, "foreign.example") {
				t.Fatalf("event %s holds a link or the foreign host", event.Kind)
			}
			if event.Kind == "identity.invitation_delivery_"+outcome {
				count++
			}
		}
		return count
	}

	for _, act := range acts {
		for _, address := range []struct{ name, value string }{{"address unset", ""}, {"address set", public}} {
			for _, cell := range cells {
				t.Run(act.name+"/"+address.name+"/"+cell.name, func(t *testing.T) {
					h, probe, member := start(t, address.value, cell.mailOn, cell.mailErr)
					path := act.path
					if act.name == "recovery" {
						path = recovery(member.ID)
					}
					held := members(t, h)
					// Only a recovery email without the public address is held back.
					withheld := act.name == "recovery" && cell.mailOn && address.value == ""
					base, outcome := foreign, cell.outcome
					if address.value != "" {
						base = public
					}
					if withheld {
						outcome = "failed"
					}
					captured := captureStandardLog(t)
					response := send(h, path, act.body)
					if len(probe.issued) != 1 {
						t.Fatalf("status %d after %d issued links, want one", response.Code, len(probe.issued))
					}
					link := base + "/sign-in#token=" + probe.issued[0].Value

					sent := probe.mail.sent()
					if !cell.mailOn || withheld {
						if len(sent) != 0 {
							t.Fatalf("%d messages were sent and the first names the foreign host=%v, want none", len(sent), strings.Contains(sent[0].Text, "foreign.example"))
						}
					} else if len(sent) != 1 || sent[0].To != act.email || !strings.Contains(sent[0].Text, "\n"+link+"\r\n") {
						t.Fatalf("%d messages were sent, want one to the person whose link starts with %s", len(sent), base)
					}
					want := map[string]any{"email": act.email, "role": act.role, "delivery": outcome}
					if !cell.mailOn {
						want["sign_in_url"] = link
					}
					var answer map[string]any
					if err := json.Unmarshal(response.Body.Bytes(), &answer); err != nil || response.Code != act.success || !reflect.DeepEqual(answer, want) {
						got, _ := answer["delivery"].(string)
						t.Fatalf("the answer has status %d, delivery %q and a link=%v, want %d, %q and a link=%v", response.Code, invitationDeliveryLabel(got), answer["sign_in_url"] != nil, act.success, outcome, !cell.mailOn)
					}
					if cell.mailOn && (strings.Contains(response.Body.String(), "foreign.example") || strings.Contains(response.Body.String(), "cv_signin_")) {
						t.Fatal("the answer holds a link or the foreign host")
					}
					if !slices.Equal(probe.records, []string{act.email + "|" + outcome}) || stored(t, h, outcome) != 1 {
						t.Fatalf("%d outcomes were given to the store, want one %s record", len(probe.records), outcome)
					}

					var lines []string
					for _, line := range strings.Split(captured.String(), "\n") {
						if line != "" {
							lines = append(lines, line)
						}
					}
					var wantLines []string
					if withheld {
						wantLines = []string{notSent}
					} else if cell.mailErr != nil {
						wantLines = []string{"invitation email: " + refusedMail.Error()}
					}
					if !slices.Equal(lines, wantLines) {
						t.Fatalf("the log has %d lines and names the missing setting=%v, want %d lines and %v", len(lines), slices.Contains(lines, notSent), len(wantLines), withheld)
					}
					if after := members(t, h); !reflect.DeepEqual(after, held) {
						t.Fatal("the delivery changed a role")
					}
					if act.name == "recovery" {
						if got := len(h.workspaceEvents("alpha", store.EventMemberRecoveryLinkSent)); got != 1 {
							t.Fatalf("the workspace records %d recovery links, want 1", got)
						}
					}
					if _, user, err := h.st.RedeemSignInLink(t.Context(), probe.issued[0].Value); err != nil || user.Email != act.email {
						t.Fatal("the stored link does not sign the person in")
					}
				})
			}
		}
	}

	t.Run("refusals do not name the setting", func(t *testing.T) {
		var answers []*httptest.ResponseRecorder
		for _, address := range []string{"", public} {
			h, probe, member := start(t, address, true, nil)
			if _, err := h.st.DeactivateAccount(h.ownerCtx, member.Email); err != nil {
				t.Fatal("deactivating the member failed")
			}
			captured := captureStandardLog(t)
			answers = append(answers, send(h, "/v1/workspaces/alpha/invitations/missing@example.test/resend", ""), send(h, recovery("usr_nobody"), ""), send(h, recovery(member.ID), ""))
			if len(probe.trace) != 3 || len(probe.issued) != 0 || len(probe.records) != 0 || len(probe.mail.sent()) != 0 || captured.String() != "" {
				t.Fatalf("the refusals ran %v, issued %d links, recorded %d outcomes and logged=%v", probe.trace, len(probe.issued), len(probe.records), captured.String() != "")
			}
			// The same member gets an outcome once the account is active.
			if _, err := h.st.ReactivateAccount(h.ownerCtx, member.Email); err != nil {
				t.Fatal("reactivating the member failed")
			}
			if response := send(h, recovery(member.ID), ""); response.Code != http.StatusOK || len(probe.records) != 1 {
				t.Fatalf("the active member's link answered %d with %d records", response.Code, len(probe.records))
			}
		}
		for _, answer := range answers {
			if answer.Code != http.StatusNotFound || answer.Body.String() != canonicalWorkspaceNotFoundBody() || !reflect.DeepEqual(answer.Header(), answers[0].Header()) {
				t.Fatalf("a refusal answered %d or differs from the missing resend", answer.Code)
			}
		}
	})

	t.Run("store failures keep their answer", func(t *testing.T) {
		for _, failure := range []struct {
			name   string
			set    func(*memberLinkProbe)
			causes []string
		}{
			{"issue", func(p *memberLinkProbe) { p.failIssue = true }, []string{"issue step broke"}},
			{"record", func(p *memberLinkProbe) { p.failRecord = true }, []string{notSent, "record step broke"}},
		} {
			h, probe, member := start(t, "", true, nil)
			failure.set(probe)
			captured := captureStandardLog(t)
			response := send(h, recovery(member.ID), "")
			if response.Code != http.StatusInternalServerError || response.Body.String() != "internal server error\n" {
				t.Fatalf("%s: status %d, want the generic 500", failure.name, response.Code)
			}
			if !slices.Equal(probe.trace, []string{"issue", "record"}) || !slices.Equal(probe.records, []string{memberEmail + "|failed"}) {
				t.Fatalf("%s: the steps ran as %v with %d records, want one failed record and no send", failure.name, probe.trace, len(probe.records))
			}
			lines := strings.Split(strings.TrimSpace(captured.String()), "\n")
			if len(lines) != len(failure.causes) {
				t.Fatalf("%s: the log has %d lines, want %d", failure.name, len(lines), len(failure.causes))
			}
			for index, cause := range failure.causes {
				if !strings.Contains(lines[index], cause) || strings.Contains(lines[index], "cv_signin_") || strings.Contains(lines[index], "foreign.example") {
					t.Fatalf("%s: log line %d does not name its cause, or holds a link or the foreign host", failure.name, index+1)
				}
			}
		}
	})
}

// TestMemberLinkPassword proves that a member who forgot the password gets back
// in with the newest recovery link, sets a new password without the old one,
// and keeps every role.
func TestMemberLinkPassword(t *testing.T) {
	const email, old, next = "locked-out@example.test", "the forgotten password", "the password set again"
	h := newScopedInvitationHarness(t)
	h.server.InvitationDelivery.PublicURL = "https://conveyor.example"
	member := h.person(email, map[string]core.WorkspaceRole{"alpha": core.WorkspaceRoleContributor, "beta": core.WorkspaceRoleViewer})
	proof := map[string]string{"X-Conveyor-CSRF": "1", "Origin": "https://conveyor.example"}
	call := func(path, body, session string, header map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		for key, value := range header {
			request.Header.Set(key, value)
		}
		if session != "" {
			request.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: session})
		}
		response := httptest.NewRecorder()
		h.server.Handler().ServeHTTP(response, request)
		return response
	}
	signIn := func(password string) int {
		t.Helper()
		return call("/v1/sign-in/password", `{"email":"`+email+`","password":"`+password+`"}`, "", proof).Code
	}
	link, err := h.st.IssueSignInLink(store.WithActor(t.Context(), store.SystemActor()), email)
	if err != nil {
		t.Fatal("issuing the first link failed")
	}
	first, _, err := h.st.RedeemSignInLink(t.Context(), link.Value)
	if err != nil {
		t.Fatal("redeeming the first link failed")
	}
	if err := h.st.SetOwnPassword(t.Context(), member.ID, first.ID, "", old); err != nil {
		t.Fatal("setting the first password failed")
	}
	if code := signIn(old); code != http.StatusOK {
		t.Fatalf("the first password signs in with status %d, want 200", code)
	}
	roles := func() [2][]core.WorkspaceMembership {
		t.Helper()
		var out [2][]core.WorkspaceMembership
		for index, workspace := range []string{"alpha", "beta"} {
			members, err := h.st.ListWorkspaceMembers(h.ownerCtx, h.owner.ID, workspace)
			if err != nil || len(members) != 2 {
				t.Fatalf("%s lists %d members, read failed=%v", workspace, len(members), err != nil)
			}
			out[index] = members
		}
		return out
	}
	before := roles()

	send := func() string {
		t.Helper()
		response := h.call(http.MethodPost, "/v1/workspaces/alpha/members/"+member.ID+"/recovery-link", "", nil)
		var answer core.MembershipGrant
		if err := json.Unmarshal(response.Body.Bytes(), &answer); err != nil || response.Code != http.StatusOK || answer.Delivery != "fallback" {
			t.Fatalf("the recovery link answered %d with delivery %q", response.Code, invitationDeliveryLabel(answer.Delivery))
		}
		_, token, found := strings.Cut(answer.SignInURL, "https://conveyor.example/sign-in#token=")
		if !found || token == "" {
			t.Fatal("the answer shows no sign-in link")
		}
		return token
	}
	replaced, newest := send(), send()
	if response := call("/v1/sign-in/redeem", `{"token":"`+replaced+`"}`, "", nil); response.Code != http.StatusUnauthorized || len(response.Result().Cookies()) != 0 {
		t.Fatalf("the replaced link answered %d with %d cookies, want 401 without one", response.Code, len(response.Result().Cookies()))
	}
	redeemed := call("/v1/sign-in/redeem", `{"token":"`+newest+`"}`, "", nil)
	cookies := redeemed.Result().Cookies()
	if redeemed.Code != http.StatusOK || len(cookies) != 1 || cookies[0].Name != dashboardSessionCookie || cookies[0].Value == "" {
		t.Fatalf("the newest link answered %d with %d cookies, want 200 with one session", redeemed.Code, len(cookies))
	}
	session := cookies[0].Value
	me := getMeWithSession(h.server, session)
	var caller struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
		ID string `json:"id"`
	}
	if err := json.Unmarshal(me.Body.Bytes(), &caller); err != nil || me.Code != http.StatusOK || caller.User.ID != member.ID && caller.ID != member.ID {
		t.Fatalf("the session reads its own account with status %d as the member=%v", me.Code, caller.User.ID == member.ID || caller.ID == member.ID)
	}

	set := `{"new_password":"` + next + `"}`
	if response := call("/v1/password", set, session, map[string]string{"Origin": "https://conveyor.example"}); response.Code != http.StatusForbidden {
		t.Fatalf("a password change without the session proof answered %d, want 403", response.Code)
	}
	if response := call("/v1/password", set, session, map[string]string{"X-Conveyor-CSRF": "1", "Origin": "https://other.example"}); response.Code != http.StatusForbidden {
		t.Fatalf("a password change from another origin answered %d, want 403", response.Code)
	}
	if code := signIn(old); code != http.StatusOK {
		t.Fatalf("a refused change ended the first password: status %d", code)
	}
	if response := call("/v1/password", set, session, proof); response.Code != http.StatusNoContent {
		t.Fatalf("the new password without the old one answered %d, want 204", response.Code)
	}
	if code := signIn(next); code != http.StatusOK {
		t.Fatalf("the new password signs in with status %d, want 200", code)
	}
	if code := signIn(old); code != http.StatusUnauthorized {
		t.Fatalf("the forgotten password answers %d after the change, want 401", code)
	}
	if after := roles(); !reflect.DeepEqual(after, before) {
		t.Fatal("the recovery changed a stored role")
	}
}
