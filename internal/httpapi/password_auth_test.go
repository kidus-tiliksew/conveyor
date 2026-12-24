package httpapi

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func TestPasswordSignInRefusalsAndRateLimit(t *testing.T) {
	server := NewServer(nil)
	server.InvitationSessions = &invitationSessionFixture{}
	server.InvitationDelivery.PublicURL = "https://conveyor.example"
	handler := server.Handler()
	call := func(email, source string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/v1/sign-in/password", strings.NewReader(`{"email":"`+email+`","password":"not-the-password"}`))
		request.RemoteAddr = source + ":4321"
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Conveyor-CSRF", "1")
		request.Header.Set("Origin", "https://conveyor.example")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}

	unknown := call("unknown@example.test", "192.0.2.1")
	passwordless := call("passwordless@example.test", "192.0.2.2")
	wrong := call("known@example.test", "192.0.2.3")
	if unknown.Code != http.StatusUnauthorized || passwordless.Code != unknown.Code || wrong.Code != unknown.Code || unknown.Body.String() != passwordless.Body.String() || unknown.Body.String() != wrong.Body.String() {
		t.Fatalf("refusals differ: unknown=(%d,%q) passwordless=(%d,%q) wrong=(%d,%q)", unknown.Code, unknown.Body.String(), passwordless.Code, passwordless.Body.String(), wrong.Code, wrong.Body.String())
	}
	for attempt := 1; attempt <= passwordAttemptBudget; attempt++ {
		response := call("limited@example.test", "198.51.100."+string(rune('0'+attempt)))
		if response.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status=%d", attempt, response.Code)
		}
	}
	if response := call("limited@example.test", "198.51.100.99"); response.Code != http.StatusTooManyRequests || response.Body.String() != passwordSignInRefusal+"\n" {
		t.Fatalf("limited status=%d body=%q", response.Code, response.Body.String())
	}
}

// TestPasswordSourceProxyBudget spends one source's attempts and then signs in
// from an independent source. Every attempt uses its own email, so only the
// source limit can refuse one.
func TestPasswordSourceProxyBudget(t *testing.T) {
	proxies := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	// FORGED stands for an address that differs on every attempt.
	for _, tc := range []struct {
		name                                   string
		trusted                                []netip.Prefix
		peer, forwarded, source                string
		otherPeer, otherForwarded, otherSource string
	}{
		{"Pair", proxies, "10.0.0.1", "203.0.113.10", "source:203.0.113.10", "10.0.0.1", "203.0.113.20", "source:203.0.113.20"},
		{"Forged", proxies, "203.0.113.10", "FORGED", "source:203.0.113.10", "203.0.113.20", "FORGED", "source:203.0.113.20"},
		{"Chain", proxies, "10.0.0.1", "FORGED, 203.0.113.10, 10.0.0.2", "source:203.0.113.10", "10.0.0.1", "FORGED, 203.0.113.20, 10.0.0.2", "source:203.0.113.20"},
		{"Malformed", proxies, "10.0.0.1", "bad, FORGED", "source:10.0.0.1", "10.0.0.2", "bad, FORGED", "source:10.0.0.2"},
		{"Default", nil, "10.0.0.1", "FORGED", "source:10.0.0.1", "10.0.0.2", "FORGED", "source:10.0.0.2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := NewServer(nil)
			server.InvitationSessions = &invitationSessionFixture{}
			server.InvitationDelivery.PublicURL = "https://conveyor.example"
			// The test sets the proxies itself, so the environment of the
			// test run cannot change a case.
			server.TrustedProxies = tc.trusted
			handler := server.Handler()
			email := func(attempt int) string { return fmt.Sprintf("person-%d@example.test", attempt) }
			call := func(attempt int, peer, forwarded string) *httptest.ResponseRecorder {
				request := httptest.NewRequest(http.MethodPost, "/v1/sign-in/password", strings.NewReader(`{"email":"`+email(attempt)+`","password":"not-the-password"}`))
				request.RemoteAddr = peer + ":4321"
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("X-Conveyor-CSRF", "1")
				request.Header.Set("Origin", "https://conveyor.example")
				request.Header.Set("X-Forwarded-For", strings.ReplaceAll(forwarded, "FORGED", fmt.Sprintf("198.51.100.%d", attempt)))
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, request)
				return response
			}
			counts := func() map[string]int {
				counted := make(map[string]int)
				for key, state := range server.passwordAttempts().windows {
					counted[key] = state.count
				}
				return counted
			}

			want := map[string]int{tc.source: 6}
			var refusal string
			for attempt := 1; attempt <= 5; attempt++ {
				response := call(attempt, tc.peer, tc.forwarded)
				if response.Code != http.StatusUnauthorized {
					t.Errorf("attempt %d status = %d, want 401", attempt, response.Code)
				}
				if attempt == 1 {
					refusal = response.Body.String()
				}
				want[passwordAccountLimitKey(email(attempt))] = 1
			}
			sixth := call(6, tc.peer, tc.forwarded)
			want[passwordAccountLimitKey(email(6))] = 1
			if sixth.Code != http.StatusTooManyRequests {
				t.Errorf("sixth attempt status = %d, want 429", sixth.Code)
			}
			if body := sixth.Body.String(); body != refusal || body != "invalid email or password\n" {
				t.Errorf("sixth attempt body = %q, want the first refusal %q", body, refusal)
			}
			if got := counts(); !maps.Equal(got, want) {
				t.Errorf("counts after six attempts = %v, want %v", got, want)
			}

			other := call(7, tc.otherPeer, tc.otherForwarded)
			if other.Code != http.StatusUnauthorized {
				t.Errorf("independent source status = %d, want 401", other.Code)
			}
			want[tc.otherSource] = 1
			want[passwordAccountLimitKey(email(7))] = 1
			if got := counts(); !maps.Equal(got, want) {
				t.Errorf("counts after the independent source = %v, want %v", got, want)
			}
			if passwordAttemptWindow != 15*time.Minute {
				t.Errorf("attempt window = %v, want 15m", passwordAttemptWindow)
			}
		})
	}
}

func TestPasswordLimiterRecoversAndStaysBounded(t *testing.T) {
	limiter := newPasswordAttemptLimiter()
	now := time.Date(2026, 8, 21, 0, 0, 0, 0, time.UTC)
	limiter.now = func() time.Time { return now }
	for attempt := 0; attempt < passwordAttemptBudget; attempt++ {
		if !limiter.allow("account") {
			t.Fatalf("attempt %d refused early", attempt+1)
		}
	}
	if limiter.allow("account") {
		t.Fatal("budget did not trip")
	}
	now = now.Add(passwordAttemptWindow)
	if !limiter.allow("account") {
		t.Fatal("budget did not recover")
	}
	for index := 0; index < passwordLimiterMaxKeys+20; index++ {
		limiter.allow(string(rune(index + 1)))
	}
	if len(limiter.windows) > passwordLimiterMaxKeys {
		t.Fatalf("limiter keys=%d", len(limiter.windows))
	}
}

func TestSessionVerificationRefreshesCookie(t *testing.T) {
	expires := time.Now().Add(7 * 24 * time.Hour).UTC()
	server := NewServer(nil)
	server.InvitationSessions = &invitationSessionFixture{credential: core.AuthenticatedCredential{ID: "ses_1", OwnerUserID: "usr_1", Kind: core.CredentialUser, Scope: core.CredentialScopeUser, Method: core.CredentialMethodSession, SessionExpiresAt: expires}}
	request := httptest.NewRequest(http.MethodGet, "/v1/tokens", nil)
	request.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: "cv_session_secret"})
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	cookies := response.Result().Cookies()
	if len(cookies) == 0 || cookies[0].Name != dashboardSessionCookie || cookies[0].Value != "cv_session_secret" || cookies[0].Expires.Sub(expires).Abs() >= time.Second {
		t.Fatalf("refreshed cookies=%+v", cookies)
	}
}
