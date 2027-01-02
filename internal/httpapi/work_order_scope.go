package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// A work-order token is the only credential a worker sandbox holds. It
// authenticates as its issuer, so the claim keeps the issuer's claimant
// identity, but it never carries the issuer's general authority. Three checks
// enforce that, and none trusts an earlier request:
//
//   - refuseWorkOrderTokenOutsideScope runs before routing. It refuses an
//     ambiguous presentation and every route outside workOrderTokenRoute.
//   - authenticateWorkOrderToken resolves the token and its live order on
//     every request, on /mcp and on the claim-bound REST routes.
//   - admitWorkOrderTokenCall judges every tool call against
//     workOrderTokenTools and the bound order before the tool reads an
//     argument or writes.
//
// The policy is a closed list kept apart from the tool registry, so a new
// tool stays refused until someone adds it here on purpose.

// workOrderTokenRule is one row of the token's tool list.
type workOrderTokenRule struct {
	// claim marks the one call that may start from a queued order.
	claim bool
	// read marks a document or decision read, which reads only the active
	// corpus on the claim route.
	read bool
}

// workOrderTokenTools is every call a work-order token may make. Each needs
// the bound order's ID. Every call except the claim also needs the bound
// attempt's session.
var workOrderTokenTools = map[string]workOrderTokenRule{
	"claim_work_order":            {claim: true},
	"renew_work_order":            {},
	"release_work_order":          {},
	"get_work_order":              {},
	"read_artifact":               {},
	"read_review_material":        {},
	"report_progress":             {},
	"report_usage":                {},
	"upload_transcript":           {},
	uploadImplementerEvidenceTool: {},
	"request_plan_revision":       {},
	"submit_plan":                 {},
	"submit_for_review":           {},
	"submit_review_verdict":       {},
	"submit_risk_rating":          {},
	"get_document":                {read: true},
	"get_decision":                {read: true},
	// The REST route that gives the pull request template has no tool of its
	// own, so it is judged under this name.
	workOrderTokenTemplateCall: {},

	"prepare_verification_operation":   {},
	"reconcile_verification_operation": {},
	"submit_verification":              {},
	"prepare_verification":             {},
	"get_verification_context":         {},
	"get_verification_publication":     {},
	"register_verification_obligation": {},
	"start_verification_attempt":       {},
	"report_verification_outcome":      {},
	"submit_verification_evidence":     {},
	"upload_verification_artifact":     {},
	"read_verification_evidence":       {},
	"get_evidence_schemas":             {},
}

const workOrderTokenTemplateCall = "pull_request_template"

// workOrderTokenRESTActions are the claim-bound REST routes under
// /v1/work-orders/{id}/ and the one method each admits.
var workOrderTokenRESTActions = map[string]string{
	"pull-request-template": http.MethodGet,
	"submit-for-review":     http.MethodPost,
	"verdict":               http.MethodPost,
	"usage":                 http.MethodPost,
}

var (
	// errWorkOrderTokenToolRefused is the one answer for a call outside the
	// token's tool list.
	errWorkOrderTokenToolRefused = errors.New("not available to a work-order token")
	// errWorkOrderTokenScope is the one answer for a call that names anything
	// but the token's own order and live attempt. It is the same for every
	// cause, so it discloses nothing about another order.
	errWorkOrderTokenScope = errors.New("a work-order token reaches only the work_order_id and session_id of its own order")
	// errWorkOrderTokenEnded refuses a token whose order no longer admits it.
	errWorkOrderTokenEnded = errors.New("this work-order token no longer admits its order")
)

// workOrderTokenShape finds a work-order token anywhere in a header value or
// query, so a token beside another credential is never missed.
var workOrderTokenShape = regexp.MustCompile(`cwo_[A-Za-z0-9_-]{16,}`)

// workOrderTokenStoreFailure carries a store failure of the admission's own
// reads, so each route answers it as a store failure and never as a refusal.
type workOrderTokenStoreFailure struct{ err error }

func (e *workOrderTokenStoreFailure) Error() string { return e.err.Error() }
func (e *workOrderTokenStoreFailure) Unwrap() error { return e.err }

type workOrderTokenScopeKey struct{}
type workOrderTokenAdmittedKey struct{}

// workOrderTokenScope is the authenticated token of a request.
type workOrderTokenScope struct {
	Token store.WorkOrderToken
}

func workOrderTokenScopeFromContext(ctx context.Context) (workOrderTokenScope, bool) {
	scope, ok := ctx.Value(workOrderTokenScopeKey{}).(workOrderTokenScope)
	return scope, ok && scope.Token.ID != ""
}

// workOrderTokenPresented reports whether any header value or the query of
// the request holds a work-order token.
func workOrderTokenPresented(r *http.Request) bool {
	for _, values := range r.Header {
		if slices.ContainsFunc(values, workOrderTokenShape.MatchString) {
			return true
		}
	}
	if workOrderTokenShape.MatchString(r.URL.RawQuery) || workOrderTokenShape.MatchString(r.URL.Path) || workOrderTokenShape.MatchString(r.URL.EscapedPath()) {
		return true
	}
	decoded, err := url.QueryUnescape(r.URL.RawQuery)
	return err == nil && workOrderTokenShape.MatchString(decoded)
}

// presentedWorkOrderToken returns the token of a request that presents it in
// exactly one way: one Authorization value holding one well-formed bearer,
// with no cookie, no other header, and no query that holds a token too.
func presentedWorkOrderToken(r *http.Request) (string, bool) {
	authorization := r.Header.Values("Authorization")
	if len(authorization) != 1 {
		return "", false
	}
	token, ok := bearerValue(authorization[0])
	if !ok || !store.WellFormedWorkOrderToken(token) {
		return "", false
	}
	if _, cookies := r.Header["Cookie"]; cookies {
		return "", false
	}
	for name, values := range r.Header {
		if name != "Authorization" && slices.ContainsFunc(values, workOrderTokenShape.MatchString) {
			return "", false
		}
	}
	if workOrderTokenShape.MatchString(r.URL.RawQuery) || workOrderTokenShape.MatchString(r.URL.Path) || workOrderTokenShape.MatchString(r.URL.EscapedPath()) {
		return "", false
	}
	if decoded, err := url.QueryUnescape(r.URL.RawQuery); err != nil || workOrderTokenShape.MatchString(decoded) {
		return "", false
	}
	return token, true
}

// workOrderTokenRoute reports whether the method and escaped path are one of
// the routes a token may reach. Each path segment must be plain, so an
// encoded form that the router would read differently never matches.
func workOrderTokenRoute(r *http.Request) bool {
	path := r.URL.EscapedPath()
	if path == "/mcp" {
		// The endpoint answers every method other than POST with 405, as a
		// streamable HTTP client that probes for a stream expects.
		return true
	}
	rest, ok := strings.CutPrefix(path, "/v1/work-orders/")
	if !ok {
		return false
	}
	parts := strings.Split(rest, "/")
	for _, part := range parts {
		if part == "" || strings.ContainsAny(part, "%;") {
			return false
		}
	}
	switch len(parts) {
	case 2:
		method, listed := workOrderTokenRESTActions[parts[1]]
		return listed && r.Method == method
	case 3:
		operation := strings.ReplaceAll(parts[2], "-", "_")
		if parts[1] != "verification" || workorder.VerificationRequestType(operation) == nil {
			return false
		}
		if _, listed := workOrderTokenTools[operation]; !listed {
			return false
		}
		return r.Method == http.MethodPost || (r.Method == http.MethodGet && verificationRead(operation))
	}
	return false
}

// refuseWorkOrderTokenOutsideScope runs before routing. A request that holds
// a work-order token anywhere must present it alone, as its one bearer, and
// must name a route of workOrderTokenRoute. Nothing falls back to a cookie or
// another credential beside it. It reads no store.
func (s *Server) refuseWorkOrderTokenOutsideScope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !workOrderTokenPresented(r) {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if _, ok := presentedWorkOrderToken(r); !ok {
			s.workOrderTokenChallenge(w, r)
			return
		}
		if !workOrderTokenRoute(r) {
			writeWorkspaceNotFound(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) workOrderTokenChallenge(w http.ResponseWriter, r *http.Request) {
	challenge := "Bearer"
	if provider, enabled := s.oauth(); enabled && r.URL.EscapedPath() == "/mcp" {
		challenge = `Bearer resource_metadata="` + provider.resourceMetadataURL() + `"`
	}
	w.Header().Set("WWW-Authenticate", challenge)
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

// authenticateWorkOrderToken resolves a presented token and its live order.
// It returns core.ErrInvalidCredential for every refused token, and a store
// error otherwise. The request context gets the issuer as its actor, a
// credential marked as a work-order token, the token's workspace, and the
// scope that admitWorkOrderTokenCall reads.
func (s *Server) authenticateWorkOrderToken(ctx context.Context, secret string) (context.Context, error) {
	if s.WorkOrderTokens == nil || s.Store == nil {
		return ctx, core.ErrInvalidCredential
	}
	token, err := s.WorkOrderTokens.ResolveWorkOrderToken(ctx, secret)
	if err != nil {
		return ctx, err
	}
	if _, err := s.liveWorkOrderTokenOrder(ctx, token); err != nil {
		if errors.Is(err, errWorkOrderTokenEnded) {
			return ctx, core.ErrInvalidCredential
		}
		return ctx, err
	}
	credential := core.AuthenticatedCredential{
		ID: token.ID, OwnerUserID: token.IssuerUserID, Kind: core.CredentialUser,
		Scope: core.CredentialScopeUser, Method: core.CredentialMethodWorkOrderToken,
	}
	ctx = store.WithCredential(ctx, credential)
	ctx = store.WithActor(ctx, store.Actor{ID: store.UserActorID(token.IssuerUserID), Role: core.ActorUser})
	ctx = store.WithWorkspaceRoleMemo(ctx)
	ctx = context.WithValue(ctx, workOrderTokenScopeKey{}, workOrderTokenScope{Token: token})
	return ctx, nil
}

// liveWorkOrderTokenOrder reads the token's order now and checks that the
// token admits it and that the issuer may still claim work in the workspace.
// A refusal answers errWorkOrderTokenEnded, and a store failure its own error.
func (s *Server) liveWorkOrderTokenOrder(ctx context.Context, token store.WorkOrderToken) (core.WorkOrder, error) {
	ctx = store.WithWorkspace(ctx, token.WorkspaceID)
	order, err := s.Store.GetWorkOrder(ctx, token.WorkOrderID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return core.WorkOrder{}, errWorkOrderTokenEnded
		}
		return core.WorkOrder{}, err
	}
	if !store.WorkOrderTokenAdmitsOrder(token, order, time.Now()) {
		return core.WorkOrder{}, errWorkOrderTokenEnded
	}
	if s.Workspaces != nil {
		if s.Memberships == nil {
			return core.WorkOrder{}, errWorkOrderTokenEnded
		}
		allowed, err := s.Memberships.AuthorizeWorkspace(ctx, token.IssuerUserID, token.WorkspaceID, core.CapabilityClaimWork)
		if err != nil {
			return core.WorkOrder{}, err
		}
		if !allowed {
			return core.WorkOrder{}, errWorkOrderTokenEnded
		}
	}
	return order, nil
}

// admitWorkOrderTokenCall judges one call of a token-authenticated request
// before the call reads an argument, resolves anything, or writes. It
// refuses a call outside workOrderTokenTools, any workspace, order, session,
// or task other than the token's own, and the selectors a token never uses.
// An omitted workspace_id is set to the token's workspace, so no default
// workspace is ever resolved. It reads the order again, so a call after the
// order ended is refused even on a reused connection. A context without a
// token is returned unchanged.
func (s *Server) admitWorkOrderTokenCall(ctx context.Context, name string, args map[string]any) (context.Context, error) {
	scope, scoped := workOrderTokenScopeFromContext(ctx)
	if !scoped {
		return ctx, nil
	}
	if admitted, _ := ctx.Value(workOrderTokenAdmittedKey{}).(string); admitted == name {
		return ctx, nil
	}
	rule, listed := workOrderTokenTools[name]
	if !listed {
		return ctx, errWorkOrderTokenToolRefused
	}
	if args == nil {
		return ctx, errWorkOrderTokenScope
	}
	token := scope.Token
	if value, supplied := args["workspace_id"]; supplied {
		if explicit, ok := value.(string); !ok || explicit != token.WorkspaceID {
			return ctx, errWorkspaceNotVisible
		}
	} else {
		args["workspace_id"] = token.WorkspaceID
	}
	for _, selector := range []string{"interview_id", "include_history", "include_archived", "task_ids", "crate_id"} {
		if value, supplied := args[selector]; supplied && value != nil && value != false {
			return ctx, errWorkOrderTokenScope
		}
	}
	if orderID, ok := args["work_order_id"].(string); !ok || orderID != token.WorkOrderID {
		return ctx, errWorkOrderTokenScope
	}
	order, err := s.liveWorkOrderTokenOrder(ctx, token)
	if err != nil {
		if errors.Is(err, errWorkOrderTokenEnded) {
			return ctx, errWorkOrderTokenEnded
		}
		return ctx, &workOrderTokenStoreFailure{err: err}
	}
	if value, supplied := args["task_id"]; supplied {
		if taskID, ok := value.(string); !ok || taskID != order.TaskID {
			return ctx, errWorkOrderTokenScope
		}
	}
	if !rule.claim {
		session, _ := args["session_id"].(string)
		if token.AttemptID == "" || session == "" || session != order.SessionID {
			return ctx, errWorkOrderTokenScope
		}
	}
	ctx = store.WithWorkspace(ctx, token.WorkspaceID)
	return context.WithValue(ctx, workOrderTokenAdmittedKey{}, name), nil
}

// workOrderTokenRESTSelectors are the fields that name a scope in a REST
// request. Each may appear once, and each must name the token's own scope.
var workOrderTokenRESTSelectors = []string{"workspace_id", "work_order_id", "session_id", "task_id"}

// admitWorkOrderTokenREST checks a claim-bound REST request of a token: the
// path's order, the workspace header, the query, and the body's top-level
// selectors must all name the token's own workspace and order, and any
// session the live attempt's session. The body is read within the route's
// limit and given back unchanged. An omitted workspace header is set to the
// token's workspace.
func (s *Server) admitWorkOrderTokenREST(w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	scope, _ := workOrderTokenScopeFromContext(r.Context())
	token := scope.Token
	order, err := s.liveWorkOrderTokenOrder(r.Context(), token)
	if err != nil {
		if errors.Is(err, errWorkOrderTokenEnded) {
			s.workOrderTokenChallenge(w, r)
			return r, false
		}
		writeStoreFailure(w, r, err)
		return r, false
	}
	want := map[string]string{"workspace_id": token.WorkspaceID, "work_order_id": token.WorkOrderID, "session_id": order.SessionID, "task_id": order.TaskID}
	if chi.URLParam(r, "id") != token.WorkOrderID || token.AttemptID == "" {
		writeWorkspaceNotFound(w)
		return r, false
	}
	headers := r.Header.Values("X-Workspace-ID")
	if len(headers) > 1 || (len(headers) == 1 && headers[0] != token.WorkspaceID) {
		writeWorkspaceNotFound(w)
		return r, false
	}
	query := r.URL.Query()
	for _, selector := range workOrderTokenRESTSelectors {
		values, supplied := query[selector]
		if supplied && (len(values) != 1 || values[0] != want[selector]) {
			writeWorkspaceNotFound(w)
			return r, false
		}
	}
	if r.Method == http.MethodPost && r.Body != nil {
		raw, err := readBoundedBody(w, r, 8<<20)
		if errors.Is(err, errBodyTooLarge) {
			writeBodyTooLarge(w)
			return r, false
		}
		if err != nil {
			http.Error(w, "cannot read the request body", http.StatusBadRequest)
			return r, false
		}
		if !workOrderTokenBodyInScope(raw, want) {
			writeWorkspaceNotFound(w)
			return r, false
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		r.ContentLength = int64(len(raw))
	}
	r.Header.Set("X-Workspace-ID", token.WorkspaceID)
	return r, true
}

// workOrderTokenBodyInScope reports whether every top-level selector of a
// JSON object body appears at most once and names its wanted value. A body
// that is empty or not an object names no selector; the route's own decoder
// judges it.
func workOrderTokenBodyInScope(raw []byte, want map[string]string) bool {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('{') {
		return true
	}
	seen := map[string]bool{}
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return true
		}
		key, _ := keyToken.(string)
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return true
		}
		wanted, selector := want[key]
		if !selector {
			continue
		}
		if seen[key] {
			return false
		}
		seen[key] = true
		var text string
		if err := json.Unmarshal(value, &text); err != nil || text != wanted {
			return false
		}
	}
	return true
}

// authenticateRESTWorkOrderToken admits a token on a claim-bound REST route.
// A refused token answers the route's 401, a store failure the generic 500,
// and a request outside the token's scope the workspace refusal.
func (s *Server) authenticateRESTWorkOrderToken(w http.ResponseWriter, r *http.Request, secret string) (*http.Request, bool) {
	ctx, err := s.authenticateWorkOrderToken(r.Context(), secret)
	if err != nil {
		if errors.Is(err, core.ErrInvalidCredential) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return r, false
		}
		writeStoreFailure(w, r, err)
		return r, false
	}
	return s.admitWorkOrderTokenREST(w, r.WithContext(ctx))
}

// authenticateMCPWorkOrderToken admits a token on /mcp. A refused token
// answers the endpoint's 401 challenge and a store failure the plain 500, as
// for every other bearer class.
func (s *Server) authenticateMCPWorkOrderToken(w http.ResponseWriter, r *http.Request, secret string, challenge func()) (*http.Request, bool) {
	ctx, err := s.authenticateWorkOrderToken(r.Context(), secret)
	if err != nil {
		if errors.Is(err, core.ErrInvalidCredential) {
			challenge()
			return r, false
		}
		log.Printf("httpapi: mcp credential verification failed: request_id=%q error=%q", loggedRequestID(r), redactedErrorLogText(err))
		http.Error(w, "credential verification failed", http.StatusInternalServerError)
		return r, false
	}
	return r.WithContext(ctx), true
}
