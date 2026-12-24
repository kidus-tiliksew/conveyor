package httpapi

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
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
	if err != nil {
		http.Error(w, "invalid or expired sign-in link", http.StatusUnauthorized)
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

func (s *Server) signOutDashboardSession(w http.ResponseWriter, r *http.Request) {
	credential, _ := store.CredentialFromContext(r.Context())
	if credential.Method != core.CredentialMethodSession {
		http.Error(w, "session required", http.StatusBadRequest)
		return
	}
	if err := s.InvitationSessions.RevokeDashboardSession(r.Context(), credential.OwnerUserID, credential.ID); err != nil {
		http.Error(w, "session unavailable", http.StatusUnauthorized)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: dashboardSessionCookie, Value: "", Path: "/v1", HttpOnly: true, Secure: r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") || strings.HasPrefix(strings.ToLower(s.InvitationDelivery.PublicURL), "https://"), SameSite: http.SameSiteStrictMode, MaxAge: -1})
	w.WriteHeader(http.StatusNoContent)
}

// issueAndDeliverSignInLink issues a link for a pending invitation in
// workspaceID and delivers it. The purpose is chosen by the calling handler,
// never by request input; the store refuses with ErrNotFound unless that
// workspace holds a pending invitation for the email
// (component-identity-membership).
func (s *Server) issueAndDeliverSignInLink(r *http.Request, workspaceID, email string, purpose store.SignInLinkPurpose) (core.MembershipGrant, error) {
	issued, err := s.InvitationSessions.IssueInvitationSignInLink(r.Context(), workspaceID, email, purpose)
	if err != nil {
		return core.MembershipGrant{}, err
	}
	link := s.signInURL(r, issued.Value)
	result := core.MembershipGrant{Email: issued.Email, SignInURL: link, Delivery: "fallback"}
	if !s.MailConfigured() {
		s.recordInvitationDelivery(r, issued.Email, result.Delivery)
		return result, nil
	}
	// Configured mail sends one invitation synchronously through the shared
	// sender. Neither outcome returns the link: a failed send keeps the
	// invitation pending and reports failed (req-outbound-email AC-3.2;
	// component-identity-membership invariant 26).
	result.SignInURL = ""
	if _, err := s.MailSender.Send(r.Context(), invitationMessage(issued.Email, link)); err != nil {
		// A classified send error names no link, address, or credential.
		log.Printf("invitation email: %s", safeMailError(err))
		result.Delivery = "failed"
		s.recordInvitationDelivery(r, issued.Email, result.Delivery)
		return result, nil
	}
	result.Delivery = "sent"
	s.recordInvitationDelivery(r, issued.Email, result.Delivery)
	return result, nil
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

func (s *Server) recordInvitationDelivery(r *http.Request, email, outcome string) {
	if s.InvitationSessions != nil {
		if err := s.InvitationSessions.RecordInvitationDelivery(r.Context(), email, outcome); err != nil {
			log.Printf("audit invitation delivery outcome: %v", err)
		}
	}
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
		if errors.Is(err, store.ErrNotFound) {
			writeWorkspaceNotFound(w)
			return
		}
		http.Error(w, "could not issue sign-in link", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, result)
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
