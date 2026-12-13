package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/notifications"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// maxNotificationPreferenceBody bounds a whole-set PUT, as the stage
// preference route does (component-operator-notifications, Public surfaces).
const maxNotificationPreferenceBody = 64 << 10

// notificationService returns the preference service over the server's
// backend, or nil when the backend keeps no notification preferences, no
// membership, or no workspace records.
func (s *Server) notificationService() *notifications.Service {
	if s.Notifications == nil || s.Memberships == nil || s.CallerIdentities == nil {
		return nil
	}
	workspaces := s.Workspaces
	if workspaces == nil {
		workspaces, _ = s.Notifications.(store.WorkspaceControlStore)
	}
	if workspaces == nil {
		return nil
	}
	return &notifications.Service{Store: s.Notifications, Members: notificationMembership{s.Memberships, s.CallerIdentities, workspaces}}
}

// notificationMembership joins the three stores the preference view reads:
// memberships, the caller's role, and workspace records.
type notificationMembership struct {
	store.MembershipStore
	store.CallerIdentityStore
	workspaces store.WorkspaceControlStore
}

func (m notificationMembership) GetWorkspace(ctx context.Context, workspaceID string) (core.Workspace, error) {
	return m.workspaces.GetWorkspace(ctx, workspaceID)
}

// getNotificationPreferences serves GET /v1/me/notifications in the
// self-service class. The subject is the credential's owner, and no path,
// query, or body value names another person or a workspace
// (req-operator-notifications AC-1.1, AC-1.2; component-operator-notifications
// invariants 1 and 4).
func (s *Server) getNotificationPreferences(w http.ResponseWriter, r *http.Request) {
	service := s.notificationService()
	if service == nil {
		http.Error(w, "Notification preferences are not available on this server.", http.StatusNotFound)
		return
	}
	credential, _ := store.CredentialFromContext(r.Context())
	view, err := service.Read(r.Context(), credential.OwnerUserID)
	if err != nil {
		writeNotificationStoreError(w, r, "read", err)
		return
	}
	s.writeNotificationPreferences(w, view)
}

// putNotificationPreferences serves PUT /v1/me/notifications. It accepts a
// dashboard session with its mutation proof, or a personal access token.
// If-Match carries the version the caller read, 0 before the first save
// (req-operator-notifications AC-1.3, AC-1.4; component-operator-notifications
// invariants 2 and 3).
func (s *Server) putNotificationPreferences(w http.ResponseWriter, r *http.Request) {
	service := s.notificationService()
	if service == nil {
		http.Error(w, "Notification preferences are not available on this server.", http.StatusNotFound)
		return
	}
	expected, err := parseNotificationIfMatch(r.Header.Get("If-Match"))
	if err != nil {
		writeJSON(w, http.StatusPreconditionRequired, map[string]any{"error": "if_match_required", "message": err.Error()})
		return
	}
	// The strict whole-body read takes one JSON value with no trailing data.
	// A body over the bound answers 413 before any store access, so nothing
	// is written (component-http-api invariant 17; DEC-105(3)).
	var body json.RawMessage
	err = decodeStrictBoundedJSON(w, r, maxNotificationPreferenceBody, &body)
	if errors.Is(err, errBodyTooLarge) {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "body_too_large", "message": "The notification preferences body must be 64 KiB or less."})
		return
	}
	if err != nil {
		writeNotificationValidation(w, &notifications.ValidationError{Field: "body", Message: "must be one JSON object"})
		return
	}
	credential, _ := store.CredentialFromContext(r.Context())
	view, err := service.Replace(r.Context(), credential.OwnerUserID, expected, body)
	var refused *notifications.ValidationError
	switch {
	case errors.As(err, &refused):
		writeNotificationValidation(w, refused)
	case errors.Is(err, store.ErrVersionConflict):
		writeJSON(w, http.StatusPreconditionFailed, map[string]any{"error": "version_conflict", "message": "Your notification preferences changed after you read them. Read them again and repeat your change."})
	case err != nil:
		writeNotificationStoreError(w, r, "replace", err)
	default:
		s.writeNotificationPreferences(w, view)
	}
}

// parseNotificationIfMatch reads the version a PUT is based on. It accepts
// a bare, quoted, or weak version, and version 0 is the never-saved set. A
// quote that has no partner, or more than one pair of quotes, makes the
// header malformed, so the PUT answers 428 and writes nothing (approved
// plan v3: "A missing or malformed header returns 428").
func parseNotificationIfMatch(value string) (int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, errors.New("If-Match must hold the notification preferences version that you read. Use 0 before the first save")
	}
	malformed := errors.New("If-Match must hold a notification preferences version: a whole number of 0 or more")
	value = strings.TrimPrefix(value, "W/")
	if len(value) >= 2 && strings.HasPrefix(value, "\"") && strings.HasSuffix(value, "\"") {
		value = value[1 : len(value)-1]
	}
	if strings.Contains(value, "\"") {
		return 0, malformed
	}
	version, err := strconv.ParseInt(value, 10, 64)
	if err != nil || version < 0 {
		return 0, malformed
	}
	return version, nil
}

// maxTaskSubscriptionBody bounds a task subscription PUT, as the preference
// route does.
const maxTaskSubscriptionBody = maxNotificationPreferenceBody

// taskSubscriptionJSON is the GET and PUT /v1/tasks/{id}/subscription
// response (component-operator-notifications, Public surfaces). state is
// null when the caller holds no explicit row.
type taskSubscriptionJSON struct {
	TaskID         string  `json:"task_id"`
	State          *string `json:"state"`
	EffectiveScope string  `json:"effective_scope"`
	Subscribed     bool    `json:"subscribed"`
}

// getTaskSubscription serves GET /v1/tasks/{id}/subscription in the
// workspace class with view_workspace. It reads only the credential owner's
// row for the task in the resolved workspace, and no path, query, or body
// value names another person. It answers 404 for a task outside the
// workspace and works whether or not outbound mail is configured
// (req-operator-notifications AC-5.1; component-operator-notifications
// invariants 11 and 16).
func (s *Server) getTaskSubscription(w http.ResponseWriter, r *http.Request) {
	if s.Notifications == nil {
		http.Error(w, "Task subscriptions are not available on this server.", http.StatusNotFound)
		return
	}
	taskID := chi.URLParam(r, "id")
	workspaceID, ok := s.requireWorkspaceTask(w, r, taskID)
	if !ok {
		return
	}
	credential, _ := store.CredentialFromContext(r.Context())
	subscription, held, err := s.Notifications.GetTaskSubscription(r.Context(), workspaceID, taskID, credential.OwnerUserID)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	s.writeTaskSubscription(w, r, workspaceID, taskID, credential.OwnerUserID, subscription, held)
}

// putTaskSubscription serves PUT /v1/tasks/{id}/subscription. It accepts a
// dashboard session with its mutation proof, or a personal access token, of
// a member with view_workspace. The body is the closed object
// {"state": "subscribed" | "unsubscribed"}. A body over 64 KiB answers 413,
// any other refused body answers 422 validation_failed, and a task outside
// the workspace answers 404, each with no write. A success records the
// caller's explicit state and answers the GET view
// (req-operator-notifications AC-5.1; component-operator-notifications
// invariants 11 and 16).
func (s *Server) putTaskSubscription(w http.ResponseWriter, r *http.Request) {
	if s.Notifications == nil {
		http.Error(w, "Task subscriptions are not available on this server.", http.StatusNotFound)
		return
	}
	var body json.RawMessage
	err := decodeStrictBoundedJSON(w, r, maxTaskSubscriptionBody, &body)
	if errors.Is(err, errBodyTooLarge) {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "body_too_large", "message": "The task subscription body must be 64 KiB or less."})
		return
	}
	if err != nil {
		writeNotificationValidation(w, &notifications.ValidationError{Field: "body", Message: "must be one JSON object"})
		return
	}
	state, err := notifications.ParseTaskSubscriptionState(body)
	var refused *notifications.ValidationError
	if errors.As(err, &refused) {
		writeNotificationValidation(w, refused)
		return
	}
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	taskID := chi.URLParam(r, "id")
	workspaceID, ok := s.requireWorkspaceTask(w, r, taskID)
	if !ok {
		return
	}
	credential, _ := store.CredentialFromContext(r.Context())
	subscription, err := s.Notifications.SetTaskSubscription(r.Context(), workspaceID, taskID, credential.OwnerUserID, state, time.Now())
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	s.writeTaskSubscription(w, r, workspaceID, taskID, credential.OwnerUserID, subscription, true)
}

// requireWorkspaceTask answers 404 unless taskID names a task of the
// resolved workspace, and returns that workspace. The task's own workspace
// is compared, so a task of another workspace is not found on every backend.
func (s *Server) requireWorkspaceTask(w http.ResponseWriter, r *http.Request, taskID string) (string, bool) {
	workspaceID, scoped := store.WorkspaceFromContext(r.Context())
	task, err := s.Store.GetTask(r.Context(), taskID)
	if err == nil && (!scoped || task.Workspace != workspaceID) {
		err = store.ErrNotFound
	}
	if err != nil {
		writeTaskReadFailure(w, r, err)
		return "", false
	}
	return workspaceID, true
}

// writeTaskSubscription reads the caller's effective task scope and answers
// 200 with the subscription view.
func (s *Server) writeTaskSubscription(w http.ResponseWriter, r *http.Request, workspaceID, taskID, userID string, subscription store.TaskSubscription, held bool) {
	prefs, err := s.Notifications.GetNotificationPreferences(r.Context(), userID)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	view := notifications.BuildSubscriptionView(taskID, subscription, held, prefs, workspaceID)
	body := taskSubscriptionJSON{TaskID: view.TaskID, EffectiveScope: view.EffectiveScope, Subscribed: view.Subscribed}
	if view.State != "" {
		state := view.State
		body.State = &state
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, body)
}

// notificationCategoriesJSON keeps the six categories in display order,
// Forum last (component-operator-notifications v5, Public surfaces).
type notificationCategoriesJSON struct {
	Approvals   string `json:"approvals"`
	Failures    string `json:"failures"`
	Proposals   string `json:"proposals"`
	Feedback    string `json:"feedback"`
	Completions string `json:"completions"`
	Forum       string `json:"forum"`
}

func notificationCategories(modes map[string]string) notificationCategoriesJSON {
	return notificationCategoriesJSON{
		Approvals: modes[notifications.CategoryApprovals], Failures: modes[notifications.CategoryFailures],
		Proposals: modes[notifications.CategoryProposals], Feedback: modes[notifications.CategoryFeedback],
		Completions: modes[notifications.CategoryCompletions], Forum: modes[notifications.CategoryForum],
	}
}

type notificationDigestJSON struct {
	Cadence string `json:"cadence"`
	UTCHour int    `json:"utc_hour"`
}

type notificationWorkspaceJSON struct {
	ID                  string                     `json:"id"`
	Name                string                     `json:"name"`
	Role                string                     `json:"role"`
	EffectiveCategories notificationCategoriesJSON `json:"effective_categories"`
}

// notificationPreferencesJSON is the GET and PUT response
// (component-operator-notifications, Public surfaces).
type notificationPreferencesJSON struct {
	Version             int64                       `json:"version"`
	Saved               bool                        `json:"saved"`
	MailConfigured      bool                        `json:"mail_configured"`
	Categories          notificationCategoriesJSON  `json:"categories"`
	DefaultTaskScope    string                      `json:"default_task_scope"`
	Digest              notificationDigestJSON      `json:"digest"`
	WorkspaceTaskScopes map[string]string           `json:"workspace_task_scopes"`
	Workspaces          []notificationWorkspaceJSON `json:"workspaces"`
	UpdatedAt           *string                     `json:"updated_at"`
}

// writeNotificationPreferences answers 200 with the view. mail_configured
// comes from the process's one mail sender and nothing else
// (req-operator-notifications AC-2.4).
func (s *Server) writeNotificationPreferences(w http.ResponseWriter, view notifications.View) {
	body := notificationPreferencesJSON{
		Version: view.Preferences.Version, Saved: view.Preferences.Version > 0, MailConfigured: s.MailConfigured(),
		Categories: notificationCategories(view.Categories), DefaultTaskScope: view.DefaultTaskScope,
		Digest:              notificationDigestJSON{Cadence: view.DigestCadence, UTCHour: view.DigestUTCHour},
		WorkspaceTaskScopes: view.TaskScopes, Workspaces: make([]notificationWorkspaceJSON, 0, len(view.Workspaces)),
	}
	for _, workspace := range view.Workspaces {
		body.Workspaces = append(body.Workspaces, notificationWorkspaceJSON{
			ID: workspace.ID, Name: workspace.Name, Role: string(workspace.Role),
			EffectiveCategories: notificationCategories(workspace.EffectiveCategories),
		})
	}
	if at := view.UpdatedAt(); at != nil {
		formatted := at.UTC().Format(time.RFC3339Nano)
		body.UpdatedAt = &formatted
	}
	w.Header().Set("ETag", strconv.Quote(strconv.FormatInt(body.Version, 10)))
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, body)
}

// writeNotificationValidation answers 422 validation_failed naming the
// refused field, with no top-level message (invariant 2).
func writeNotificationValidation(w http.ResponseWriter, refused *notifications.ValidationError) {
	writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "validation_failed", "fields": []map[string]any{{"field": refused.Field, "message": refused.Message}}})
}

// writeNotificationStoreError logs the failure and answers a generic 500. A
// failed membership read is a store failure, never a refusal. The log line
// holds a fixed action and outcome, the request ID that this server made, a
// fixed class of the cause, and the cause, redacted, by the shared
// redactedErrorLogText that every other route's store failure line uses:
// credentials and every registered secret removed, and the text cut at
// errorLogLimit (DEC-105(1); component-http-api invariant 16). Nothing else
// is removed, so a store error that repeats a workspace ID or a preference
// value shows it, as on every other route (operator decision, 2026-12-08).
func writeNotificationStoreError(w http.ResponseWriter, r *http.Request, action string, err error) {
	log.Printf("httpapi: notification preferences: action=%s outcome=store_failure request_id=%s failure=%s cause=%q", action, notificationLogRequestID(r), notificationFailureClass(err), redactedErrorLogText(err))
	http.Error(w, "internal server error", http.StatusInternalServerError)
}

// notificationServerRequestID matches only an ID in the form the request ID
// middleware makes itself: the host name, a slash, ten random characters, a
// dash, and a counter.
var notificationServerRequestID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,253}/[A-Za-z0-9]{10}-[0-9]{6,20}$`)

// notificationRequestIDKey holds the safe request ID that
// notificationAccessLog chose for a notification preference request. Every
// log line of the two routes reads it, so the access line and a failure line
// of one request carry the same ID (component-http-api invariant 16;
// DEC-105(1)).
type notificationRequestIDKey struct{}

// notificationRequestIDPrefix is the host part and random part of the IDs
// that notificationAccessLog makes, in the form the request ID middleware
// uses: the host name, a slash, and ten random characters.
var notificationRequestIDPrefix = newNotificationRequestIDPrefix()

func newNotificationRequestIDPrefix() string {
	host, _ := os.Hostname()
	host = strings.Map(func(c rune) rune {
		if c == '.' || c == '_' || c == '-' || ('0' <= c && c <= '9') || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') {
			return c
		}
		return -1
	}, host)
	if host == "" || len(host) > 253 {
		host = "localhost"
	}
	const letters = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	random := make([]byte, 10)
	_, _ = rand.Read(random)
	for i, b := range random {
		random[i] = letters[int(b)%len(letters)]
	}
	return host + "/" + string(random)
}

// notificationSafeRequestID returns the request ID that the logs of a
// notification preference request carry. The request ID middleware adopts a
// caller's X-Request-Id header, so a request that sent one gets a new ID
// that this server makes, unique per request, and the caller's value is
// never logged. A request that sent none keeps the middleware's own ID. An
// ID in any other form becomes the fixed label unavailable.
func notificationSafeRequestID(r *http.Request) string {
	if r.Header.Get(middleware.RequestIDHeader) != "" {
		return fmt.Sprintf("%s-%06d", notificationRequestIDPrefix, middleware.NextRequestID())
	}
	if id := middleware.GetReqID(r.Context()); notificationServerRequestID.MatchString(id) {
		return id
	}
	return "unavailable"
}

// notificationLogRequestID returns the request ID for a log line of the two
// routes: the safe ID that notificationAccessLog chose for the request. A
// request that did not pass through it gets the same rules without a new ID:
// a server ID is logged as it is, and anything else is the fixed label
// unavailable.
func notificationLogRequestID(r *http.Request) string {
	if id, ok := r.Context().Value(notificationRequestIDKey{}).(string); ok {
		return id
	}
	if r.Header.Get(middleware.RequestIDHeader) == "" {
		if id := middleware.GetReqID(r.Context()); notificationServerRequestID.MatchString(id) {
			return id
		}
	}
	return "unavailable"
}

// notificationFailureClass names the cause of a failure by a fixed class and
// never by its text.
func notificationFailureClass(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, store.ErrRetryable):
		return "store_retryable"
	case errors.Is(err, store.ErrBackendOperation):
		return "backend_operation"
	case errors.Is(err, store.ErrNotFound):
		return "not_found"
	default:
		return "store_error"
	}
}

// notificationPreferencePath is the one path of both notification
// preference routes.
const notificationPreferencePath = "/v1/me/notifications"

// notificationLoggedHost replaces the caller's Host header in the access log
// line of a notification preference request.
const notificationLoggedHost = "conveyord"

// notificationOriginalRequestKey carries the routed request past the access
// logger, which sees only the guarded copy.
type notificationOriginalRequestKey struct{}

// notificationAccessLog wraps the router's access logger. A request to any
// other path goes to logger exactly as before, so its access log line does
// not change. A request to the notification preference path goes to logger
// as a copy with fixed route fields: the method when it is GET or PUT and
// OTHER otherwise, the host conveyord, the path with no query, and the
// protocol version numbers. The copy's request ID, which the access line
// prints and every later log line reads, is the one notificationSafeRequestID
// returns: an ID this server made, also a new one for each request that sent
// its own X-Request-Id, so the caller's value is never logged. The
// routed request keeps its own method, host, URL, and headers, so routing,
// session proof, and the response do not change.
func notificationAccessLog(logger func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		unchanged := logger(next)
		guarded := logger(http.HandlerFunc(func(w http.ResponseWriter, lr *http.Request) {
			original, ok := lr.Context().Value(notificationOriginalRequestKey{}).(*http.Request)
			if !ok {
				original = lr
			}
			next.ServeHTTP(w, original.WithContext(lr.Context()))
		}))
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != notificationPreferencePath {
				unchanged.ServeHTTP(w, r)
				return
			}
			guarded.ServeHTTP(w, notificationLoggedRequest(r))
		})
	}
}

// notificationLoggedRequest builds the guarded copy that the access logger
// sees for a notification preference request.
func notificationLoggedRequest(r *http.Request) *http.Request {
	id := notificationSafeRequestID(r)
	ctx := context.WithValue(r.Context(), middleware.RequestIDKey, id)
	ctx = context.WithValue(ctx, notificationRequestIDKey{}, id)
	ctx = context.WithValue(ctx, notificationOriginalRequestKey{}, r)
	logged := r.Clone(ctx)
	if r.Method != http.MethodGet && r.Method != http.MethodPut {
		logged.Method = "OTHER"
	}
	logged.Host = notificationLoggedHost
	logged.URL = &url.URL{Path: notificationPreferencePath}
	logged.RequestURI = notificationPreferencePath
	logged.Proto = fmt.Sprintf("HTTP/%d.%d", r.ProtoMajor, r.ProtoMinor)
	return logged
}

// requireNotificationCredential is the self-service credential check of both
// notification preference routes. A verification failure that is not a
// refused credential logs a fixed action and outcome, the safe request ID,
// a fixed failure class, and the cause, redacted by the shared
// redactedErrorLogText, as logCredentialVerificationFailure does for every
// other self-service route (DEC-105(1); component-http-api invariant 16).
func (s *Server) requireNotificationCredential(next http.Handler) http.Handler {
	return s.selfServiceCredential(next, logNotificationCredentialFailure)
}

func logNotificationCredentialFailure(r *http.Request, err error) {
	log.Printf("httpapi: notification preferences: action=authenticate outcome=credential_verification_failed request_id=%s failure=%s cause=%q", notificationLogRequestID(r), notificationFailureClass(err), redactedErrorLogText(err))
}

// notificationRecoverer wraps the router's panic recovery. A request to any
// other path goes to recoverer exactly as before, so its panic output and
// response do not change. For a request to the notification preference
// path it recovers the panic itself and answers as chi's Recoverer does: it
// re-panics http.ErrAbortHandler and otherwise answers 500. These routes
// never upgrade a connection, so a Connection: Upgrade header changes
// nothing and the answer is still 500 (component-http-api invariant 1).
// Its log line holds a fixed action, a fixed panic class, and the safe
// request ID. It never prints the recovered value or a stack, because a
// value from credential checking or the store can repeat a request or
// preference value.
func notificationRecoverer(recoverer func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		unchanged := recoverer(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != notificationPreferencePath {
				unchanged.ServeHTTP(w, r)
				return
			}
			defer func() {
				recovered := recover()
				if recovered == nil {
					return
				}
				if recovered == http.ErrAbortHandler {
					panic(recovered)
				}
				log.Printf("httpapi: notification preferences: action=%s outcome=panic request_id=%s failure=%s", notificationAction(r.Method), notificationLogRequestID(r), notificationPanicClass(recovered))
				w.WriteHeader(http.StatusInternalServerError)
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// notificationAction names the route's act for a log line.
func notificationAction(method string) string {
	switch method {
	case http.MethodGet:
		return "read"
	case http.MethodPut:
		return "replace"
	}
	return "other"
}

// notificationPanicClass names a recovered value by its kind and never by
// its text. It checks the dynamic type only and calls no method of the
// recovered value, so a value with a broken method cannot fail recovery.
func notificationPanicClass(recovered any) string {
	switch recovered.(type) {
	case runtime.Error:
		return "runtime_error"
	case error:
		return "error"
	default:
		return "value"
	}
}
