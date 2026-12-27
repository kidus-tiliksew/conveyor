package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const (
	passwordAttemptBudget  = 5
	passwordAttemptWindow  = 15 * time.Minute
	passwordLimiterMaxKeys = 4096
)

const passwordSignInRefusal = "invalid email or password"

type passwordAttemptWindowState struct {
	started time.Time
	count   int
}

func (w passwordAttemptWindowState) finished(now time.Time) bool {
	return now.Sub(w.started) >= passwordAttemptWindow
}

// passwordAttemptLimiter is deliberately process-local: it adds the bounded
// application protection required in front of Argon2id without creating a new
// persistence or queue dependency. Account keys are hashed so email addresses
// do not remain in limiter memory.
type passwordAttemptLimiter struct {
	mu      sync.Mutex
	windows map[string]passwordAttemptWindowState
	now     func() time.Time
}

func newPasswordAttemptLimiter() *passwordAttemptLimiter {
	return &passwordAttemptLimiter{windows: make(map[string]passwordAttemptWindowState), now: time.Now}
}

// allow counts one attempt against each key in order. Callers name the source
// before the account: after a refusal, a later key counts only in a window that
// it already has, so a source that is over its limit cannot add invented
// addresses to the table.
func (l *passwordAttemptLimiter) allow(keys ...string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now().UTC()
	allowed := true
	for _, key := range keys {
		if allowed {
			allowed = l.countLocked(key, now)
		} else if state, known := l.windows[key]; known && !state.finished(now) {
			state.count++
			l.windows[key] = state
		}
	}
	return allowed
}

func (l *passwordAttemptLimiter) countLocked(key string, now time.Time) bool {
	state, known := l.windows[key]
	if !known && !l.makeRoomLocked(now) {
		return false
	}
	if !known || state.finished(now) {
		state = passwordAttemptWindowState{started: now}
	}
	state.count++
	l.windows[key] = state
	return state.count <= passwordAttemptBudget
}

// makeRoomLocked reports whether the table can take one more key. A window that
// is used up stays until it ends, because its removal would give the person who
// used it up new tries. A table that holds only such windows takes no new key.
func (l *passwordAttemptLimiter) makeRoomLocked(now time.Time) bool {
	if len(l.windows) < passwordLimiterMaxKeys {
		return true
	}
	for key, state := range l.windows {
		if state.finished(now) {
			delete(l.windows, key)
		}
	}
	if len(l.windows) < passwordLimiterMaxKeys {
		return true
	}
	var oldestKey string
	var oldest time.Time
	for key, state := range l.windows {
		if state.count >= passwordAttemptBudget {
			continue
		}
		if oldestKey == "" || state.started.Before(oldest) {
			oldestKey, oldest = key, state.started
		}
	}
	if oldestKey == "" {
		return false
	}
	delete(l.windows, oldestKey)
	return true
}

func passwordAccountLimitKey(email string) string {
	hash := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(email))))
	return "account:" + hex.EncodeToString(hash[:])
}

// passwordSourceLimitKey uses the registration limiter's source address, so
// people behind one trusted proxy do not spend each other's attempts and a
// direct client cannot name its own source.
func (s *Server) passwordSourceLimitKey(r *http.Request) string {
	return "source:" + s.oauthSourceAddress(r)
}

func (s *Server) passwordAttempts() *passwordAttemptLimiter {
	s.passwordLimiterOnce.Do(func() { s.passwordLimiter = newPasswordAttemptLimiter() })
	return s.passwordLimiter
}

func (s *Server) signInWithPassword(w http.ResponseWriter, r *http.Request) {
	if s.InvitationSessions == nil {
		http.Error(w, "sign-in unavailable", http.StatusNotFound)
		return
	}
	if !s.requirePasswordSignInProof(w, r) {
		return
	}
	var request struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	reader, err := boundedJSONReader(w, r, accountRouteBodyLimit)
	if err != nil {
		writeBodyTooLarge(w)
		return
	}
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || request.Email == "" || request.Password == "" {
		writeValidationError(w, "credentials", errors.New("email and password are required"))
		return
	}
	if !s.passwordAttempts().allow(s.passwordSourceLimitKey(r), passwordAccountLimitKey(request.Email)) {
		http.Error(w, passwordSignInRefusal, http.StatusTooManyRequests)
		return
	}
	session, user, err := s.InvitationSessions.SignInWithPassword(r.Context(), request.Email, request.Password)
	if err != nil {
		if errors.Is(err, core.ErrInvalidCredential) {
			http.Error(w, passwordSignInRefusal, http.StatusUnauthorized)
			return
		}
		writeStoreFailure(w, r, err)
		return
	}
	setDashboardSessionCookie(w, r, s.InvitationDelivery.PublicURL, session.Value, session.ExpiresAt)
	writeJSON(w, http.StatusOK, map[string]any{"user": user, "expires_at": session.ExpiresAt})
}

func (s *Server) setOwnPassword(w http.ResponseWriter, r *http.Request) {
	credential, _ := store.CredentialFromContext(r.Context())
	if credential.Method != core.CredentialMethodSession {
		http.Error(w, "session required", http.StatusBadRequest)
		return
	}
	var request struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	reader, err := boundedJSONReader(w, r, ownPasswordBodyLimit)
	if err != nil {
		writeBodyTooLarge(w)
		return
	}
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeValidationError(w, "password", errors.New("valid password input is required"))
		return
	}
	if err := s.InvitationSessions.SetOwnPassword(r.Context(), credential.OwnerUserID, credential.ID, request.CurrentPassword, request.NewPassword); err != nil {
		switch {
		case errors.Is(err, store.ErrInvalidPassword):
			writeValidationError(w, "new_password", err)
		case errors.Is(err, store.ErrInvalidCurrentPassword):
			http.Error(w, "current password is incorrect", http.StatusUnauthorized)
		case errors.Is(err, core.ErrInvalidCredential):
			http.Error(w, "session unavailable", http.StatusUnauthorized)
		default:
			logStoreFailure(r, err)
			http.Error(w, "could not update password", http.StatusInternalServerError)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) requirePasswordSignInProof(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("X-Conveyor-CSRF") != "1" {
		http.Error(w, "CSRF proof required", http.StatusForbidden)
		return false
	}
	return s.requireRequestOrigin(w, r)
}
