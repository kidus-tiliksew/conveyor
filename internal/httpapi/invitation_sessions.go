package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/mailer"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const dashboardSessionCookie = "conveyor_session"

func (s *Server) redeemSignInLink(w http.ResponseWriter, r *http.Request) {
	if s.InvitationSessions == nil {
		http.Error(w, "sign-in unavailable", http.StatusNotFound)
		return
	}
	var request struct {
		Token string `json:"token"`
	}
	reader, err := boundedJSONReader(w, r, accountRouteBodyLimit)
	if err != nil {
		writeBodyTooLarge(w)
		return
	}
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || strings.TrimSpace(request.Token) == "" {
		writeValidationError(w, "token", errors.New("token is required"))
		return
	}
	session, user, err := s.InvitationSessions.RedeemSignInLink(r.Context(), request.Token)
	if errors.Is(err, store.ErrLastWorkspaceOperator) {
		// The link still works once another operator exists, so the answer names
		// that step and does not call the link invalid.
		writeMembershipError(w, r, err)
		return
	}
	if err != nil {
		// Only an unusable link is refused. A failure of the store left the link
		// as it was, so the answer must not tell the person to ask for another.
		writeClassifiedStoreError(w, r, err, refuseSentinel(core.ErrInvalidCredential, http.StatusUnauthorized, "invalid or expired sign-in link"))
		return
	}
	setDashboardSessionCookie(w, r, s.InvitationDelivery.PublicURL, session.Value, session.ExpiresAt)
	writeJSON(w, http.StatusOK, map[string]any{"user": user, "expires_at": session.ExpiresAt, "onboarding_required": true})
}

func setDashboardSessionCookie(w http.ResponseWriter, r *http.Request, publicURL, value string, expires time.Time) {
	secure := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") || strings.HasPrefix(strings.ToLower(publicURL), "https://")
	maxAge := int(time.Until(expires).Seconds())
	if maxAge < 1 {
		maxAge = 1
	}
	http.SetCookie(w, &http.Cookie{Name: dashboardSessionCookie, Value: value, Path: "/v1", HttpOnly: true, Secure: secure, SameSite: http.SameSiteStrictMode, Expires: expires, MaxAge: maxAge})
}

type sessionRefreshCookieHeldKey struct{}

// withoutSessionRefreshCookie keeps the cookie of a session refresh out of the
// answer. A sign-out clears the cookie itself, and one that failed must leave
// the browser's cookie exactly as it was.
func withoutSessionRefreshCookie(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), sessionRefreshCookieHeldKey{}, true)))
	})
}

func holdsSessionRefreshCookie(r *http.Request) bool {
	held, _ := r.Context().Value(sessionRefreshCookieHeldKey{}).(bool)
	return held
}

func (s *Server) signOutDashboardSession(w http.ResponseWriter, r *http.Request) {
	credential, _ := store.CredentialFromContext(r.Context())
	if credential.Method != core.CredentialMethodSession {
		http.Error(w, "session required", http.StatusBadRequest)
		return
	}
	if err := s.InvitationSessions.RevokeDashboardSession(r.Context(), credential.OwnerUserID, credential.ID); err != nil {
		// After a failed revocation the session still works, so the browser
		// keeps its cookie.
		writeClassifiedStoreError(w, r, err, refuseSentinel(store.ErrNotFound, http.StatusUnauthorized, "session unavailable"))
		return
	}
	http.SetCookie(w, &http.Cookie{Name: dashboardSessionCookie, Value: "", Path: "/v1", HttpOnly: true, Secure: r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") || strings.HasPrefix(strings.ToLower(s.InvitationDelivery.PublicURL), "https://"), SameSite: http.SameSiteStrictMode, MaxAge: -1})
	w.WriteHeader(http.StatusNoContent)
}

// errNoSignInLinkRecipient reports that the workspace holds nobody that the
// request could send a link to, so nothing was issued, sent or recorded.
var errNoSignInLinkRecipient = errors.New("the workspace has no recipient for a sign-in link")

// signInLinkFailure holds the store failures of one issue and delivery, in the
// order they happened. A grant, an invitation or a sent email that came before
// them stays.
type signInLinkFailure struct{ causes []error }

func (f *signInLinkFailure) Error() string { return errors.Join(f.causes...).Error() }

// signInLinkIssue is the store act that issues one link. refused reports that
// the workspace holds nobody to send it to. After any other error the returned
// link holds only the recipient's email, or nothing when the store failed
// before it could name one.
type signInLinkIssue func(context.Context) (issued core.IssuedSignInLink, refused bool, err error)

// issueAndDeliverSignInLink issues a link for a pending invitation in
// workspaceID and delivers it. The purpose is chosen by the calling handler,
// never by request input; the store refuses with ErrNotFound unless that
// workspace holds a pending invitation for the email
// (component-identity-membership). After a grant the invitation is already
// stored, so a missing one is a failure there and not a refusal.
func (s *Server) issueAndDeliverSignInLink(r *http.Request, workspaceID, email string, purpose store.SignInLinkPurpose) (core.MembershipGrant, error) {
	return s.deliverSignInLink(r, func(ctx context.Context) (core.IssuedSignInLink, bool, error) {
		issued, err := s.InvitationSessions.IssueInvitationSignInLink(ctx, workspaceID, email, purpose)
		if err != nil {
			refused := purpose == store.SignInLinkResend && errors.Is(err, store.ErrNotFound)
			return core.IssuedSignInLink{Email: strings.ToLower(strings.TrimSpace(email))}, refused, err
		}
		return issued, false, nil
	})
}

// deliverSignInLink issues a link, delivers it once, and records the outcome.
// A mail failure is an outcome and not an error. A store failure is an error
// even after the email went out: the link never reaches the answer then, and
// nothing is issued or sent again.
//
// An email goes out only when the deployment's own public address is set.
// Without that address the link would start with the host of the caller's
// request, and a caller who names another site there would receive the secret
// when the recipient opens the email. The check comes after the store found the
// recipient, so its outcome tells nothing about an account.
func (s *Server) deliverSignInLink(r *http.Request, issue signInLinkIssue) (core.MembershipGrant, error) {
	issued, refused, err := issue(r.Context())
	if refused {
		return core.MembershipGrant{}, errNoSignInLinkRecipient
	}
	if err != nil {
		failure := &signInLinkFailure{causes: []error{err}}
		if issued.Email != "" {
			if err := s.recordInvitationDelivery(r, issued.Email, "failed"); err != nil {
				failure.causes = append(failure.causes, err)
			}
		}
		return core.MembershipGrant{}, failure
	}
	result := core.MembershipGrant{Email: issued.Email}
	missing := s.InvitationDelivery.PublicURL == ""
	switch {
	case !s.MailConfigured():
		// The caller passes the link on, so it can start with the address that
		// the caller used.
		result.SignInURL, result.Delivery = s.signInURL(r, issued.Value), "fallback"
	case missing:
		// The caller must not choose where an emailed link leads. Nothing is
		// sent, and the answer does not show the link either.
		log.Printf("sign-in email: not sent because %s is not set", config.PublicURLEnv)
		result.Delivery = "failed"
	default:
		// Configured mail sends one email synchronously through the shared
		// sender. Neither outcome returns the link: a failed send changes no
		// invitation or role and reports failed.
		result.Delivery = "sent"
		if _, err := s.MailSender.Send(r.Context(), invitationMessage(issued.Email, s.signInURL(r, issued.Value))); err != nil {
			// A classified send error names no link, address, or credential.
			log.Printf("invitation email: %s", safeMailError(err))
			result.Delivery = "failed"
		}
	}
	if err := s.recordInvitationDelivery(r, issued.Email, result.Delivery); err != nil {
		return core.MembershipGrant{}, &signInLinkFailure{causes: []error{err}}
	}
	return result, nil
}

// writeSignInLinkError answers an error of deliverSignInLink. Every refused
// recipient gets the one answer of a missing workspace, so the caller learns
// nothing about an account. A store failure logs each cause once and answers
// one generic error.
func writeSignInLinkError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errNoSignInLinkRecipient) {
		writeWorkspaceNotFound(w)
		return
	}
	var failure *signInLinkFailure
	if !errors.As(err, &failure) {
		writeStoreFailure(w, r, err)
		return
	}
	last := len(failure.causes) - 1
	for _, cause := range failure.causes[:last] {
		logStoreFailure(r, cause)
	}
	writeStoreFailure(w, r, failure.causes[last])
}

// invitationMessage is the plain-text invitation email. It carries no
// secret beyond the one sign-in link (req-invitations-and-sign-in AC-1.4).
func invitationMessage(to, link string) mailer.Message {
	return mailer.Message{
		To:      to,
		Subject: "Sign in to Conveyor",
		Text:    "Use this one-time sign-in link:\r\n" + link + "\r\n",
	}
}

// recordInvitationDelivery records the outcome of one delivery. A caller must
// not hide its error, because the outcome is then missing from the record.
func (s *Server) recordInvitationDelivery(r *http.Request, email, outcome string) error {
	if s.InvitationSessions == nil {
		return nil
	}
	return s.InvitationSessions.RecordInvitationDelivery(r.Context(), email, outcome)
}

func (s *Server) signInURL(r *http.Request, token string) string {
	base := s.InvitationDelivery.PublicURL
	if base == "" {
		scheme := "http"
		if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
			scheme = "https"
		}
		base = scheme + "://" + r.Host
	}
	base += "/sign-in"
	return base + "#token=" + url.QueryEscape(token)
}

// resendWorkspaceInvitation re-issues the sign-in link of one pending
// invitation in the request workspace. Every email without such an invitation
// receives the same 404 workspace_not_found, so the route cannot confirm that
// an account exists elsewhere (req-accounts-and-membership AC-4.2, AC-4.3;
// req-invitations-and-sign-in AC-1.3).
func (s *Server) resendWorkspaceInvitation(w http.ResponseWriter, r *http.Request) {
	if s.InvitationSessions == nil {
		http.Error(w, "sign-in unavailable", http.StatusNotFound)
		return
	}
	workspaceID, _ := store.WorkspaceFromContext(r.Context())
	result, err := s.issueAndDeliverSignInLink(r, workspaceID, chiURLParamEmail(r), store.SignInLinkResend)
	if err != nil {
		writeSignInLinkError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// sendMemberRecoveryLink issues a sign-in link for an active member of the
// request workspace and delivers it like an invitation. The link lets the member
// sign in and set a new password, and it changes no role. Every user ID without
// an active member behind it gets the same 404 workspace_not_found, so the route
// cannot confirm that an account exists elsewhere.
func (s *Server) sendMemberRecoveryLink(w http.ResponseWriter, r *http.Request) {
	if s.InvitationSessions == nil {
		http.Error(w, "sign-in unavailable", http.StatusNotFound)
		return
	}
	workspaceID, _ := store.WorkspaceFromContext(r.Context())
	userID := exactURLParam(r, "user_id")
	result, err := s.deliverSignInLink(r, func(ctx context.Context) (core.IssuedSignInLink, bool, error) {
		issued, err := s.InvitationSessions.IssueMemberRecoveryLink(ctx, workspaceID, userID)
		// The store names the member's email once it has found the member, so a
		// missing row after that point is a failure and not a refusal.
		return issued, errors.Is(err, store.ErrNotFound) && issued.Email == "", err
	})
	if err != nil {
		writeSignInLinkError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// exactURLParam returns a route parameter decoded exactly once. chi routes on
// the raw path only when there is one, and the path is decoded already when
// there is none, so a second decoding could turn one ID into another.
func exactURLParam(r *http.Request, name string) string {
	value := chi.URLParam(r, name)
	if r.URL.RawPath == "" {
		return value
	}
	decoded, err := url.PathUnescape(value)
	if err != nil {
		return value
	}
	return decoded
}

func chiURLParamEmail(r *http.Request) string {
	// chi routes on RawPath when it is populated, so route parameters can still
	// be percent-encoded. Keep invalid escapes unchanged for downstream
	// validation instead of turning malformed input into a transport error.
	email := chi.URLParam(r, "email")
	decoded, err := url.PathUnescape(email)
	if err != nil {
		return email
	}
	return decoded
}
