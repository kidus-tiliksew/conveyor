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
// order of the steps, and it can fail the grant, the store's own issue step or
// the record step. A failed issue or record step names the sign-in link in its
// error, as a careless driver could.
type memberLinkProbe struct {
	store.InvitationSessionStore
	store.MembershipStore
	mail        *fakeMailSender
	trace       []string
	issued      []core.IssuedSignInLink
	records     []string
	beforeIssue func()
	// beforeRecord, when set, runs before the store records an outcome.
	beforeRecord func()
	failGrant    bool
	failIssue    bool
	failLookup   bool
	failRecord   bool
}

func (p *memberLinkProbe) GrantWorkspaceRole(ctx context.Context, email, workspaceID string, role core.WorkspaceRole) (core.MembershipGrant, error) {
	p.trace = append(p.trace, "grant")
	if p.failGrant {
		return core.MembershipGrant{}, errors.New("grant step broke with " + memberLinkCanary)
	}
	return p.MembershipStore.GrantWorkspaceRole(ctx, email, workspaceID, role)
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
	if p.beforeRecord != nil {
		p.beforeRecord()
	}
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
// forwarded protocol, as a caller could to receive another person's link. Every
// emailed link starts with the configured public address, and without that
// address Conveyor sends no email. With email off, the answer keeps the
// address that it used before.
func TestMemberLinkEmailAddress(t *testing.T) {
	const (
		public, foreign = "https://conveyor.example", "https://foreign.example"
		memberEmail     = "address-member@example.test"
		invitedEmail    = "address-invited@example.test"
		notSent         = "sign-in email: not sent because CONVEYOR_PUBLIC_URL is not set"
		generic         = "internal server error\n"
	)
	refusedMail := &mailer.SendError{Provider: mailer.ProviderSMTP, Class: mailer.Permanent, Reason: "the SMTP server refused the recipient", SMTPCode: 550}
	// kind is the workspace event of the act.
	acts := []memberLinkAct{
		{name: "grant", email: "address-new@example.test", path: "/v1/workspaces/alpha/members", body: `{"email":"address-new@example.test","role":"viewer"}`, kind: "workspace.membership_granted", success: http.StatusCreated, role: "viewer"},
		{name: "resend", email: invitedEmail, path: "/v1/workspaces/alpha/invitations/" + invitedEmail + "/resend", kind: "workspace.invitation_resent", success: http.StatusOK},
		{name: "recovery", email: memberEmail, kind: store.EventMemberRecoveryLinkSent, success: http.StatusOK},
	}

	type deployment struct {
		*scopedInvitationHarness
		probe  *memberLinkProbe
		member core.IdentityUser
		log    *lockedLogBuffer
		// atIssue and atRecord run at the start of the store's own step.
		atIssue, atRecord func()
	}
	// start serves a fresh deployment with one member and one invitation.
	start := func(t *testing.T, address string, mailOn bool, mailErr error) *deployment {
		t.Helper()
		h := newScopedInvitationHarness(t)
		member := h.person(memberEmail, map[string]core.WorkspaceRole{"alpha": core.WorkspaceRoleContributor, "beta": core.WorkspaceRoleViewer})
		h.grant(invitedEmail, "alpha", core.WorkspaceRoleViewer)
		probe := &memberLinkProbe{InvitationSessionStore: h.st, MembershipStore: h.st, mail: &fakeMailSender{err: mailErr}}
		h.server.InvitationSessions, h.server.Memberships = probe, probe
		h.server.InvitationDelivery = config.InvitationDelivery{PublicURL: address}
		if mailOn {
			h.server.MailSender = probe
		}
		return &deployment{scopedInvitationHarness: h, probe: probe, member: member, log: captureStandardLog(t)}
	}
	recovery := func(userID string) string { return "/v1/workspaces/alpha/members/" + userID + "/recovery-link" }
	send := func(d *deployment, act memberLinkAct, token string) *httptest.ResponseRecorder {
		path := act.path
		if path == "" {
			path = recovery(d.member.ID)
		}
		return d.call(http.MethodPost, "http://foreign.example"+path, act.body, map[string]string{"X-Forwarded-Proto": "https", "Authorization": "Bearer " + token})
	}
	logged := func(d *deployment) []string {
		return strings.FieldsFunc(d.log.String(), func(r rune) bool { return r == '\n' })
	}

	type kept struct {
		invitations, betaInvitations []core.WorkspaceInvitation
		members, betaMembers         []core.WorkspaceMembership
	}
	state := func(t *testing.T, d *deployment) kept {
		t.Helper()
		var got kept
		var errs [4]error
		got.invitations, errs[0] = d.st.ListWorkspaceInvitations(d.ownerCtx, "alpha")
		got.betaInvitations, errs[1] = d.st.ListWorkspaceInvitations(d.ownerCtx, "beta")
		got.members, errs[2] = d.st.ListWorkspaceMembers(d.ownerCtx, d.owner.ID, "alpha")
		got.betaMembers, errs[3] = d.st.ListWorkspaceMembers(d.ownerCtx, d.owner.ID, "beta")
		if err := errors.Join(errs[:]...); err != nil || len(got.members) < 2 || len(got.betaMembers) != 2 {
			t.Fatalf("the fixture shows %d and %d members, read failed=%v", len(got.members), len(got.betaMembers), err != nil)
		}
		return got
	}
	pending := func(got kept, email string, role core.WorkspaceRole, invitedBy string) bool {
		return slices.ContainsFunc(got.invitations, func(item core.WorkspaceInvitation) bool {
			return item.Email == email && item.Role == role && item.InvitedBy == invitedBy
		})
	}
	// events reads the ledger and fails when any event holds a link or the
	// foreign host. The in-memory reader returns the deployment's events too.
	events := func(t *testing.T, d *deployment) []core.Event {
		t.Helper()
		items, err := d.st.ListEvents(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "alpha"), "")
		if err != nil || len(items) == 0 {
			t.Fatalf("the ledger shows %d events, read failed=%v", len(items), err != nil)
		}
		for _, item := range items {
			if payload := string(item.Payload); strings.Contains(payload, "cv_signin_") || strings.Contains(payload, "foreign.example") || strings.Contains(payload, memberLinkCanary) {
				t.Errorf("event %s holds a secret or the foreign host", item.Kind)
			}
		}
		return items
	}
	// added returns the sorted kinds of the events that before does not hold,
	// and fails unless each delivery event names exactly the recipient.
	added := func(t *testing.T, d *deployment, before []core.Event, email string) []string {
		t.Helper()
		var kinds []string
		for _, item := range events(t, d) {
			if slices.ContainsFunc(before, func(old core.Event) bool { return old.ID == item.ID }) {
				continue
			}
			kinds = append(kinds, item.Kind)
			if strings.HasPrefix(item.Kind, "identity.invitation_delivery_") {
				var payload map[string]any
				if err := json.Unmarshal(item.Payload, &payload); err != nil || !reflect.DeepEqual(payload, map[string]any{"email": email}) {
					t.Errorf("event %s does not name exactly the recipient", item.Kind)
				}
			}
		}
		slices.Sort(kinds)
		return kinds
	}
	sorted := func(kinds ...string) []string { slices.Sort(kinds); return kinds }

	type outcome struct {
		// delivery is what the answer and the record say.
		delivery string
		// link is the address of the link in the one message or in the answer.
		link string
		// mailed is true when one message goes out.
		mailed bool
		logs   []string
	}
	withheldOutcome := outcome{delivery: "failed", logs: []string{notSent}}
	sentOutcome := outcome{delivery: "sent", link: public, mailed: true}

	// deliver runs one admitted request and checks, in order, the email, the
	// answer, the record, the log and the kept state. It returns the issued link.
	deliver := func(t *testing.T, d *deployment, act memberLinkAct, want outcome) core.IssuedSignInLink {
		t.Helper()
		p := d.probe
		p.trace, p.records, p.issued, p.mail.messages = nil, nil, nil, nil
		seen := len(logged(d))
		before, held := events(t, d), state(t, d)
		p.beforeIssue = func() {
			if act.name == "grant" {
				held = state(t, d)
				if !pending(held, act.email, core.WorkspaceRole(act.role), d.owner.ID) {
					t.Error("the invitation was not stored before the link was issued")
				}
			}
			if d.atIssue != nil {
				d.atIssue()
			}
		}
		p.beforeRecord = d.atRecord
		response := send(d, act, scopedOwnerToken)
		if len(p.issued) != 1 {
			t.Fatalf("status %d after %d issued links, want one", response.Code, len(p.issued))
		}
		issued := p.issued[0]

		// Email. The whole message is compared, so no other field can carry an
		// address from the request.
		var messages []mailer.Message
		if want.mailed {
			messages = []mailer.Message{{To: act.email, Subject: "Sign in to Conveyor", Text: "Use this one-time sign-in link:\r\n" + want.link + "/sign-in#token=" + issued.Value + "\r\n"}}
		}
		if sent := p.mail.sent(); !reflect.DeepEqual(sent, messages) {
			t.Errorf("%d messages were sent and the first names the foreign host=%v, want %d and only the public address", len(sent), len(sent) > 0 && strings.Contains(sent[0].Text, "foreign.example"), len(messages))
		}

		// Answer.
		body := map[string]any{"email": act.email, "role": act.role, "delivery": want.delivery}
		if want.delivery == "fallback" {
			body["sign_in_url"] = want.link + "/sign-in#token=" + issued.Value
		}
		var answer map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &answer); err != nil || response.Code != act.success || !reflect.DeepEqual(answer, body) {
			got, _ := answer["delivery"].(string)
			t.Errorf("the answer has status %d, delivery %q and a link=%v, want %d, %q and a link=%v", response.Code, invitationDeliveryLabel(got), answer["sign_in_url"] != nil, act.success, want.delivery, body["sign_in_url"] != nil)
		}
		if want.delivery != "fallback" && (strings.Contains(response.Body.String(), "foreign.example") || strings.Contains(response.Body.String(), "cv_signin_")) {
			t.Error("the answer holds a link or the foreign host")
		}

		// Record.
		if !slices.Equal(p.records, []string{act.email + "|" + want.delivery}) {
			t.Errorf("%d outcomes were given to the store, want one that says %s", len(p.records), want.delivery)
		}
		if got, kinds := added(t, d, before, act.email), sorted(act.kind, "identity.signin_link_issued", "identity.invitation_delivery_"+want.delivery); !slices.Equal(got, kinds) {
			t.Errorf("the ledger gained %v, want %v", got, kinds)
		}
		steps := []string{"issue", "record"}
		if want.mailed {
			steps = []string{"issue", "send", "record"}
		}
		if act.name == "grant" {
			steps = append([]string{"grant"}, steps...)
		}
		if !slices.Equal(p.trace, steps) {
			t.Errorf("the steps ran as %v, want %v", p.trace, steps)
		}

		// Log.
		if lines := logged(d)[seen:]; !slices.Equal(lines, want.logs) {
			t.Errorf("the log has %d lines and exactly the missing-setting line=%v, want %d lines", len(lines), slices.Equal(lines, []string{notSent}), len(want.logs))
		}

		// Kept state.
		if !reflect.DeepEqual(state(t, d), held) {
			t.Error("the delivery changed an invitation or a role")
		}
		return issued
	}
	redeem := func(t *testing.T, d *deployment, link core.IssuedSignInLink, email string) {
		t.Helper()
		if _, user, err := d.st.RedeemSignInLink(t.Context(), link.Value); err != nil || user.Email != email {
			t.Error("the test's first redemption of the stored link failed")
		}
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
	for _, act := range acts {
		for _, address := range []struct{ name, value string }{{"address unset", ""}, {"address set", public}} {
			for _, cell := range cells {
				t.Run(act.name+"/"+address.name+"/"+cell.name, func(t *testing.T) {
					d := start(t, address.value, cell.mailOn, cell.mailErr)
					// Every email without the public address is held back.
					withheld := cell.mailOn && address.value == ""
					want := outcome{delivery: cell.outcome, link: public, mailed: cell.mailOn}
					if address.value == "" {
						want.link = foreign
					}
					if cell.mailErr != nil {
						want.logs = []string{"invitation email: " + refusedMail.Error()}
					}
					if withheld {
						want = withheldOutcome
					}
					redeem(t, d, deliver(t, d, act, want), act.email)
				})
			}
		}
		t.Run(act.name+"/order", func(t *testing.T) {
			// The store finds the recipient first, then the log names the
			// setting, and then the store records the failure.
			d := start(t, "", true, nil)
			var atIssue, atRecord []string
			issues, records := 0, 0
			d.atIssue = func() { issues++; atIssue = logged(d) }
			d.atRecord = func() { records++; atRecord = logged(d) }
			deliver(t, d, act, withheldOutcome)
			if issues != 1 || records != 1 || len(atIssue) != 0 || !slices.Equal(atRecord, []string{notSent}) {
				t.Errorf("%d issue steps saw %d log lines and %d record steps saw the setting line=%v, want one step each, no line and then the line", issues, len(atIssue), records, slices.Equal(atRecord, []string{notSent}))
			}

			// The setting that counts is the one after the issue.
			d = start(t, public, true, nil)
			d.atIssue = func() { d.server.InvitationDelivery.PublicURL = "" }
			deliver(t, d, act, withheldOutcome)
			// The same request goes out while the setting stays.
			d = start(t, public, true, nil)
			deliver(t, d, act, sentOutcome)
		})
	}

	t.Run("retry", func(t *testing.T) {
		const email = "address-retry@example.test"
		d := start(t, "", true, nil)
		grant := memberLinkAct{name: "grant", email: email, path: "/v1/workspaces/alpha/members", body: `{"email":"` + email + `","role":"executor"}`, kind: "workspace.membership_granted", success: http.StatusCreated, role: "executor"}
		resend := memberLinkAct{name: "resend", email: email, path: "/v1/workspaces/alpha/invitations/" + email + "/resend", kind: "workspace.invitation_resent", success: http.StatusOK}
		first := deliver(t, d, grant, withheldOutcome)
		held := state(t, d)
		second := deliver(t, d, resend, withheldOutcome)
		d.server.InvitationDelivery.PublicURL = public
		third := deliver(t, d, resend, sentOutcome)
		if after := state(t, d); !pending(after, email, core.WorkspaceRoleExecutor, d.owner.ID) || !reflect.DeepEqual(after, held) {
			t.Error("the invitation did not stay pending as it was granted")
		}
		if first.Value == second.Value || second.Value == third.Value || first.Value == third.Value {
			t.Error("a resend reused an earlier link")
		}
		for _, old := range []core.IssuedSignInLink{first, second} {
			if _, _, err := d.st.RedeemSignInLink(t.Context(), old.Value); !errors.Is(err, core.ErrInvalidCredential) {
				t.Error("an earlier link still signs in after the resend")
			}
		}
		redeem(t, d, third, email)
		after := state(t, d)
		if pending(after, email, core.WorkspaceRoleExecutor, d.owner.ID) || !slices.ContainsFunc(after.members, func(item core.WorkspaceMembership) bool {
			return item.Email == email && item.Role == core.WorkspaceRoleExecutor
		}) {
			t.Error("the redeemed invitation did not become the granted role")
		}
	})

	t.Run("refusals", func(t *testing.T) {
		var answers []*httptest.ResponseRecorder
		for _, address := range []string{"", public} {
			d := start(t, address, true, nil)
			inactive := d.person("address-inactive@example.test", map[string]core.WorkspaceRole{"alpha": core.WorkspaceRoleViewer})
			if _, err := d.st.DeactivateAccount(d.ownerCtx, inactive.Email); err != nil {
				t.Fatal("deactivating the member failed")
			}
			maintainer := d.personToken(d.person("address-maintainer@example.test", map[string]core.WorkspaceRole{"alpha": core.WorkspaceRoleMaintainer}))
			missing := func(act memberLinkAct) memberLinkAct {
				if act.path == "" {
					act.path = recovery(d.member.ID)
				}
				act.path = strings.Replace(act.path, "/alpha/", "/missing/", 1)
				return act
			}
			type refusal struct {
				name, token string
				act         memberLinkAct
				// steps names the store steps that the request reaches.
				steps []string
			}
			refusals := []refusal{
				{"resend without an invitation", scopedOwnerToken, memberLinkAct{path: "/v1/workspaces/alpha/invitations/missing@example.test/resend"}, []string{"issue"}},
				{"recovery of an unknown member", scopedOwnerToken, memberLinkAct{path: recovery("usr_nobody")}, []string{"issue"}},
				{"recovery of a deactivated member", scopedOwnerToken, memberLinkAct{path: recovery(inactive.ID)}, []string{"issue"}},
			}
			for _, act := range acts {
				refusals = append(refusals, refusal{act.name + " in a missing workspace", scopedOwnerToken, missing(act), nil}, refusal{act.name + " by a maintainer", maintainer, act, nil})
			}
			for _, test := range refusals {
				d.probe.trace, d.probe.beforeIssue, d.probe.beforeRecord = nil, nil, nil
				before, held := events(t, d), state(t, d)
				answer := send(d, test.act, test.token)
				answers = append(answers, answer)
				if answer.Code != http.StatusNotFound || answer.Body.String() != canonicalWorkspaceNotFoundBody() || !reflect.DeepEqual(answer.Header(), answers[0].Header()) {
					t.Errorf("%s with the address set=%v answered %d, or differs from the first refusal, want the uniform 404", test.name, address != "", answer.Code)
				}
				if !slices.Equal(d.probe.trace, test.steps) || len(d.probe.issued) != 0 || len(d.probe.records) != 0 || len(d.probe.mail.sent()) != 0 {
					t.Errorf("%s ran %v, issued %d links, recorded %d outcomes and sent %d messages, want only the steps %v", test.name, d.probe.trace, len(d.probe.issued), len(d.probe.records), len(d.probe.mail.sent()), test.steps)
				}
				if lines := logged(d); len(lines) != 0 {
					t.Errorf("%s logged %d lines, want none", test.name, len(lines))
				}
				if !reflect.DeepEqual(events(t, d), before) || !reflect.DeepEqual(state(t, d), held) {
					t.Errorf("%s changed the ledger, an invitation or a role", test.name)
				}
			}
			// The same observers see an admitted request of each route.
			want := sentOutcome
			if address == "" {
				want = withheldOutcome
			}
			for _, act := range acts {
				deliver(t, d, act, want)
			}
		}
	})

	t.Run("store failures", func(t *testing.T) {
		for _, failure := range []struct {
			name string
			// only names the one route that can fail this way.
			only                         string
			grant, lookup, issue, record bool
			causes                       []string
		}{
			{name: "grant", only: "grant", grant: true, causes: []string{"grant step broke"}},
			{name: "lookup", only: "recovery", lookup: true, causes: []string{"issue step broke"}},
			{name: "issue", issue: true, causes: []string{"issue step broke"}},
			{name: "record", record: true, causes: []string{notSent, "record step broke"}},
			{name: "issue and record", issue: true, record: true, causes: []string{"issue step broke", "record step broke"}},
		} {
			for _, act := range acts {
				if failure.only != "" && failure.only != act.name {
					continue
				}
				t.Run(act.name+"/"+failure.name, func(t *testing.T) {
					d := start(t, "", true, nil)
					p := d.probe
					before, held := events(t, d), state(t, d)
					p.failGrant, p.failLookup, p.failIssue, p.failRecord = failure.grant, failure.lookup, failure.issue, failure.record
					p.beforeIssue = func() {
						if act.name == "grant" {
							held = state(t, d)
							if !pending(held, act.email, core.WorkspaceRole(act.role), d.owner.ID) {
								t.Error("the invitation was not stored before the link was issued")
							}
						}
					}
					response := send(d, act, scopedOwnerToken)
					if response.Code != http.StatusInternalServerError || response.Body.String() != generic {
						t.Errorf("the answer has status %d and the generic text=%v, want a generic 500", response.Code, response.Body.String() == generic)
					}

					var steps, records, kinds []string
					if act.name == "grant" {
						steps = []string{"grant"}
						if !failure.grant {
							kinds = append(kinds, act.kind)
						}
					}
					if !failure.grant {
						steps = append(steps, "issue")
					}
					if !failure.grant && !failure.lookup {
						steps, records = append(steps, "record"), []string{act.email + "|failed"}
						if !failure.issue {
							kinds = append(kinds, "identity.signin_link_issued")
							if act.name != "grant" {
								kinds = append(kinds, act.kind)
							}
						}
						if !failure.record {
							kinds = append(kinds, "identity.invitation_delivery_failed")
						}
					}
					if sent := p.mail.sent(); len(sent) != 0 {
						t.Errorf("%d messages were sent, want none", len(sent))
					}
					if !slices.Equal(p.trace, steps) || !slices.Equal(p.records, records) {
						t.Errorf("the steps ran as %v with %d record attempts, want %v with %d that say failed", p.trace, len(p.records), steps, len(records))
					}
					if got := added(t, d, before, act.email); !slices.Equal(got, sorted(kinds...)) {
						t.Errorf("the ledger gained %v, want %v", got, kinds)
					}
					if !reflect.DeepEqual(state(t, d), held) {
						t.Error("the failure changed a stored invitation or a role")
					}
					lines := logged(d)
					if len(lines) != len(failure.causes) {
						t.Errorf("the log has %d lines, want %d: a cause is missing or repeated", len(lines), len(failure.causes))
					}
					for index, line := range lines {
						if index < len(failure.causes) && strings.Count(line, failure.causes[index]) != 1 {
							t.Errorf("log line %d does not name its cause %q once", index+1, failure.causes[index])
						}
						if strings.Contains(line, memberLinkCanary) || strings.Contains(line, "cv_signin_") || strings.Contains(line, "foreign.example") {
							t.Errorf("log line %d holds a secret or the foreign host", index+1)
						}
					}

					// The same request succeeds once the store works again.
					p.failGrant, p.failLookup, p.failIssue, p.failRecord = false, false, false, false
					deliver(t, d, act, withheldOutcome)
				})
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
