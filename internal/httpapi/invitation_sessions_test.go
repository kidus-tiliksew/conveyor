package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
