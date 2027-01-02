package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

const maxArtifactBytes = core.MaxArtifactBytes

// maxMultipartTaskIntakeBytes bounds a whole multipart task intake request:
// room for ten 25 MiB attachments (262,144,000 bytes) plus 6 MiB for the task
// JSON, the idempotency key, and multipart framing. It adds no attachment-count
// or body rule (component-artifacts; req-security-boundaries REQ-4).
const maxMultipartTaskIntakeBytes int64 = 256 << 20

func (s *Server) listWorkOrders(w http.ResponseWriter, r *http.Request) {
	query, paged, err := restWorkOrderQuery(r.URL.RawQuery)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if paged {
		if s.WorkOrders == nil {
			http.Error(w, "work-order service unavailable", http.StatusServiceUnavailable)
			return
		}
		page, err := s.WorkOrders.ListPage(r.Context(), query, projectAssigneeClaimability)
		if err != nil {
			if errors.Is(err, workorder.ErrPageContinuation) {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			log.Printf("handle work order page: %v", err)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
		page.Items, err = s.projectWorkOrderSessions(r.Context(), page.Items)
		if err != nil {
			log.Printf("project work order sessions: %v", err)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
		(listPage{Limit: page.Limit, Offset: page.Offset, Paged: true}).writeHeaders(w, page.Total)
		writeJSON(w, http.StatusOK, page)
		return
	}
	var orders []core.WorkOrder
	if s.WorkOrders != nil {
		orders, err = s.WorkOrders.List(r.Context())
	} else {
		orders, err = s.Store.ListLiveWorkOrders(r.Context())
	}
	if err != nil {
		log.Printf("handle work order request: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	if orders == nil {
		orders = []core.WorkOrder{}
	}
	orders = projectAssigneeClaimability(r.Context(), orders)
	orders, err = s.projectWorkOrderSessions(r.Context(), orders)
	if err != nil {
		log.Printf("project work order sessions: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, 200, orders)
}

// getWorkOrder is the exact read of one order in any state, through the
// list's projections, so a client resolves a terminal order without widening
// the list (component-work-orders, Listing).
func (s *Server) getWorkOrder(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	// The workspace-scoped read decides existence; an order of another
	// workspace is as missing as an unknown ID.
	order, err := s.Store.GetWorkOrder(r.Context(), id)
	if err != nil {
		writeClassifiedStoreError(w, r, err, refuseSentinel(store.ErrNotFound, http.StatusNotFound, "work order not found"))
		return
	}
	if s.WorkOrders != nil {
		if order, err = s.WorkOrders.Lookup(r.Context(), id); err != nil {
			log.Printf("handle work order request: %v", err)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
	}
	// An older pin may hold retired proposal evidence; a read presents only its
	// authority and never rewrites it (DEC-102(6)).
	if order.GovernanceSnapshot != nil {
		presented := order.GovernanceSnapshot.WithoutRetiredEvidence()
		order.GovernanceSnapshot = &presented
	}
	orders := projectAssigneeClaimability(r.Context(), []core.WorkOrder{order})
	orders, err = s.projectWorkOrderSessions(r.Context(), orders)
	if err != nil {
		log.Printf("project work order sessions: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, orders[0])
}

// projectWorkOrderSessions removes bearer session material unless the caller
// is the principal that owns the claim. This projection is for list surfaces;
// claim-time continuation and exact claimed-order reads keep their contracts.
// A Companion connection's claim shares its owner's run:<owner> claimant but
// is never the owner's session, so its session stays hidden from every
// person (component-mcp-protocol v48 invariant 8).
func (s *Server) projectWorkOrderSessions(ctx context.Context, orders []core.WorkOrder) ([]core.WorkOrder, error) {
	credential, credentialAuth := store.CredentialFromContext(ctx)
	for i := range orders {
		owner := credentialAuth && credential.Kind == core.CredentialUser &&
			orders[i].WorkerID == "" && orders[i].CompanionID == "" && orders[i].ClaimantID == core.TaskRunClaimantID(credential.OwnerUserID)
		if !owner {
			orders[i].SessionID = ""
		}
	}
	return orders, nil
}

// projectAssigneeClaimability applies the claim rule of the task's assignee
// to the caller's view of each order (req-task-lifecycle-and-queue AC-2.6;
// component-work-orders invariant 10; component-companions invariant 2). An
// authenticated Companion connection is judged by its connection ID, never
// by its owner, and by its live allowed_stages on every order, an
// unassigned one included, with the stage refusal first as the claim
// decides it. A person is judged by the credential's user ID, with a
// connection assignee reserving only the stages in its live allowed_stages.
// The projection only ever turns claimable off, and every order keeps its
// assignee.
func projectAssigneeClaimability(ctx context.Context, orders []core.WorkOrder) []core.WorkOrder {
	caller := assigneeClaimCaller(ctx)
	for i := range orders {
		if caller.companion && !store.CompanionStageAllows(caller.stages, orders[i].Stage) {
			orders[i].Claimable = false
			orders[i].ClaimRefusalReason = store.CompanionStageRefusalText(orders[i].Stage)
			continue
		}
		assignee := orders[i].Assignee
		if assignee == nil {
			continue
		}
		if !caller.known || store.AssigneeReservedFor(assignee, caller.companionID, caller.userID, orders[i].Stage) {
			orders[i].Claimable = false
			orders[i].ClaimRefusalReason = store.AssignedClaimRefusalText(assignee)
		}
	}
	return orders
}

// claimCaller is the identity a read judges claimability for.
type claimCaller struct {
	companion   bool
	companionID string
	// stages are the authenticated connection's allowed_stages, read live
	// when its token was verified for this request.
	stages []string
	userID string
	known  bool
}

// assigneeClaimCaller names the identity a read judges claimability for:
// the trusted Companion connection that authenticated the request, or else
// the person whose credential did. known is false for neither. A Companion
// actor without its authenticated connection reads no allowed stage, so
// every order reads as refused to it.
func assigneeClaimCaller(ctx context.Context) claimCaller {
	if actor := store.ActorFromContext(ctx); actor.Role == core.ActorCompanion {
		caller := claimCaller{companion: true, companionID: actor.CompanionID, known: actor.CompanionID != ""}
		if connection, ok := mcpCompanionFromContext(ctx); ok && connection.ID == actor.CompanionID {
			caller.stages = append([]string(nil), connection.AllowedStages...)
		}
		return caller
	}
	if credential, ok := store.CredentialFromContext(ctx); ok {
		return claimCaller{userID: credential.OwnerUserID, known: true}
	}
	return claimCaller{}
}

// recoveryOrderTaskID is the task of the order that a refused recovery request
// addresses. It reads the order in the request's workspace, as the recovery
// itself does. A missing order, an order of another workspace, and a failed
// read all give an empty ID, so the refusal is the same for each
// (req-refusal-next-step AC-1.6; component-http-api rule 7). Only the server
// log states a failed read, redacted (component-http-api rule 9).
func (s *Server) recoveryOrderTaskID(r *http.Request) string {
	order, err := s.WorkOrders.Store.GetWorkOrder(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			log.Printf("httpapi: store failure: request_id=%q method=%s path=%q error=%q", loggedRequestID(r), r.Method, loggedPath(r), redactedErrorLogText(err))
		}
		return ""
	}
	return order.TaskID
}

// recoveryRefusalStatus is the status of a refused recovery. A recovery that
// names a task to wait for answers its own input, permission and lookup
// refusals apart; every other refusal is a conflict, as before.
func recoveryRefusalStatus(err error) int {
	var refusal *core.Refusal
	if errors.As(err, &refusal) {
		switch refusal.Code {
		case store.RecoveryWaitTaskInvalidCode, store.RecoveryWaitReasonMissingCode:
			return http.StatusBadRequest
		case store.RecoveryWaitForbiddenCode:
			return http.StatusForbidden
		case store.RecoveryWaitOrderNotFoundCode, store.RecoveryWaitTaskNotFoundCode:
			return http.StatusNotFound
		}
	}
	return http.StatusConflict
}

func (s *Server) recoverWorkOrder(w http.ResponseWriter, r *http.Request) {
	if s.WorkOrders == nil {
		http.Error(w, "work-order service unavailable", http.StatusServiceUnavailable)
		return
	}
	var request struct {
		// The verification object decodes strictly: the former single-attempt
		// object and any unknown field are refused
		// (component-verification-service invariant 45).
		Verification *store.VerificationRecovery `json:"verification,omitempty"`
		RequestID    string                      `json:"request_id"`
		Direction    string                      `json:"direction"`
		// WaitForTaskID names a task that the order's task must wait for. The
		// raw value keeps an explicit null apart from an absent field, so a
		// null is refused and never recovers the order without its wait
		// (component-task-lifecycle rule 6).
		WaitForTaskID json.RawMessage `json:"wait_for_task_id,omitempty"`
	}
	raw, err := readBoundedBody(w, r, 1<<20)
	if errors.Is(err, errBodyTooLarge) {
		writeBodyTooLarge(w)
		return
	}
	if err != nil {
		writeActionRefusal(w, http.StatusBadRequest, recoveryInvalidRequest(err, s.recoveryOrderTaskID(r)))
		return
	}
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := core.DecodeVerificationRequest(raw, &request); err != nil {
			writeActionRefusal(w, http.StatusBadRequest, recoveryInvalidRequest(err, s.recoveryOrderTaskID(r)))
			return
		}
	}
	if request.RequestID == "" {
		request.RequestID = r.Header.Get("X-Idempotency-Key")
	}
	if _, err := core.NormalizeWorkOrderOperatorDirection(request.Direction); err != nil {
		writeActionRefusal(w, http.StatusBadRequest, recoveryInvalidDirection(err, s.recoveryOrderTaskID(r)))
		return
	}
	waiting, waitForTaskID := len(request.WaitForTaskID) > 0, ""
	if waiting {
		var named *string
		if err := json.Unmarshal(request.WaitForTaskID, &named); err != nil || named == nil {
			writeOperationError(w, r, store.RecoveryWaitRefusal(store.RecoveryWaitTaskInvalidCode, s.recoveryOrderTaskID(r), err), http.StatusBadRequest)
			return
		}
		waitForTaskID = *named
	}
	r, releaseRouting := s.holdRouting(r)
	defer releaseRouting()
	var order core.WorkOrder
	if waiting {
		order, err = s.WorkOrders.RecoverWaiting(r.Context(), chi.URLParam(r, "id"), request.RequestID, request.Direction, waitForTaskID, request.Verification)
	} else {
		order, err = s.WorkOrders.RecoverVerification(r.Context(), chi.URLParam(r, "id"), request.RequestID, request.Direction, request.Verification)
	}
	if err != nil {
		status := recoveryRefusalStatus(err)
		var refusal *core.Refusal
		if errors.As(err, &refusal) && (status == http.StatusBadRequest || status == http.StatusForbidden) {
			// These two were refused before the recovery read the order, so
			// the route names its task for the status step.
			err = store.RecoveryWaitRefusal(refusal.Code, s.recoveryOrderTaskID(r), err)
		}
		writeOperationError(w, r, err, status)
		return
	}
	// Recovering a stalled order is the person's participation in the
	// recovered order's task (req-operator-notifications AC-5.4;
	// component-operator-notifications invariant 17).
	s.participate(r.Context(), "", order.TaskID)
	writeJSON(w, http.StatusOK, order)
}

func (s *Server) retryReviewRound(w http.ResponseWriter, r *http.Request) {
	if s.WorkOrders == nil {
		http.Error(w, "work-order service unavailable", http.StatusServiceUnavailable)
		return
	}
	var request struct {
		RequestID string `json:"request_id"`
		Reason    string `json:"reason"`
	}
	if err := decodeOptionalBoundedJSON(w, r, taskRouteBodyLimit, &request); err != nil {
		writeBodyDecodeError(w, err)
		return
	}
	if request.RequestID == "" {
		request.RequestID = r.Header.Get("X-Idempotency-Key")
	}
	if strings.TrimSpace(request.RequestID) == "" || strings.TrimSpace(request.Reason) == "" {
		http.Error(w, "review retry request_id and operator reason are required", http.StatusBadRequest)
		return
	}
	r, releaseRouting := s.holdRouting(r)
	defer releaseRouting()
	result, err := s.WorkOrders.RetryReviewRound(r.Context(), chi.URLParam(r, "id"), request.RequestID, request.Reason)
	if err != nil {
		writeOperationError(w, r, err, http.StatusConflict)
		return
	}
	// Retrying a review round is the person's participation in the task
	// (req-operator-notifications AC-5.4).
	s.participate(r.Context(), "", chi.URLParam(r, "id"))
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) recoverInterruptedReviewRound(w http.ResponseWriter, r *http.Request) {
	if s.WorkOrders == nil {
		http.Error(w, "work-order service unavailable", http.StatusServiceUnavailable)
		return
	}
	var request struct {
		RequestID string `json:"request_id"`
	}
	if err := decodeOptionalBoundedJSON(w, r, taskRouteBodyLimit, &request); err != nil {
		writeBodyDecodeError(w, err)
		return
	}
	if request.RequestID == "" {
		request.RequestID = r.Header.Get("X-Idempotency-Key")
	}
	if strings.TrimSpace(request.RequestID) == "" {
		writeActionRefusal(w, http.StatusBadRequest, reviewRecoveryRequestIDMissing(chi.URLParam(r, "id")))
		return
	}
	r, releaseRouting := s.holdRouting(r)
	defer releaseRouting()
	result, err := s.WorkOrders.RecoverInterruptedReviewRound(r.Context(), chi.URLParam(r, "id"), request.RequestID)
	if err != nil {
		writeOperationError(w, r, err, http.StatusConflict)
		return
	}
	// Recovering an interrupted review is the person's participation in
	// the task (req-operator-notifications AC-5.4).
	s.participate(r.Context(), "", chi.URLParam(r, "id"))
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) getLifecycleDiagram(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"mermaid": core.LifecycleStateDiagram()})
}

// listArtifacts serves GET /v1/artifacts, oldest first. A file with several
// owners is one row per link. The task_id and crate_id filters keep only the
// links of that task or crate, and both together keep the links of either.
func (s *Server) listArtifacts(w http.ResponseWriter, r *http.Request) {
	page, ok := readListPage(w, r, defaultHistoryPageLimit)
	if !ok {
		return
	}
	taskID := strings.TrimSpace(r.URL.Query().Get("task_id"))
	crateID := strings.TrimSpace(r.URL.Query().Get("crate_id"))
	var artifacts []core.Artifact
	var total int
	var err error
	if taskID != "" || crateID != "" {
		artifacts, total, err = s.listOwnedArtifactPage(r, page, taskID, crateID)
	} else {
		artifacts, total, err = s.Store.ListArtifactPage(r.Context(), page.query())
	}
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	if artifacts == nil {
		artifacts = []core.Artifact{}
	}
	for i := range artifacts {
		artifacts[i].DownloadURL = "/v1/artifacts/" + artifacts[i].ID
	}
	page.writeHeaders(w, total)
	writeJSON(w, http.StatusOK, artifacts)
}

// listOwnedArtifactPage reads the links of one task or crate, which are
// bounded by that owner, and cuts the requested page from them.
func (s *Server) listOwnedArtifactPage(r *http.Request, page listPage, taskID, crateID string) ([]core.Artifact, int, error) {
	owners := store.ArtifactOwners{}
	if taskID != "" {
		owners.TaskIDs = []string{taskID}
	}
	if crateID != "" {
		owners.CrateIDs = []string{crateID}
	}
	links, err := s.Store.ListArtifactsForOwners(r.Context(), owners)
	if err != nil {
		return nil, 0, err
	}
	query := page.query()
	total := len(links)
	start := min(query.Offset, total)
	end := min(start+query.Limit, total)
	return links[start:end], total, nil
}

func (s *Server) uploadArtifact(w http.ResponseWriter, r *http.Request) {
	upload, status, err := readMultipartArtifact(w, r)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	header, content := upload.Header, upload.Content
	sum := sha256.Sum256(content)
	contentType := upload.ContentType
	workspace := s.Workspace
	if s.ConfigProvider != nil {
		if cfg, getErr := s.ConfigProvider(r.Context()); getErr == nil {
			workspace = cfg.Workspace
		}
	}
	role := core.ArtifactRole(strings.TrimSpace(r.FormValue("role")))
	crateID := strings.TrimSpace(r.FormValue("crate_id"))
	if role == "" && crateID != "" {
		role = core.ArtifactRolePlanningContext
	}
	if role == "" {
		role = core.ArtifactRoleTaskContext
	}
	if role != core.ArtifactRoleTaskContext && role != core.ArtifactRoleVerificationEvidence && role != core.ArtifactRolePlanningContext {
		http.Error(w, "artifact role must be task_context, verification_evidence, or planning_context", http.StatusBadRequest)
		return
	}
	// The route admits people who may create tasks, because a planning file
	// needs only that. Task context and review evidence still need the gate
	// operator capability that the route asked for before planning files.
	if role != core.ArtifactRolePlanningContext {
		allowed, capErr := s.callerCapability(r.Context(), core.CapabilityOperateGates)
		if capErr != nil {
			writeStoreFailure(w, r, capErr)
			return
		}
		if !allowed {
			http.Error(w, "forbidden: uploading task context or review evidence needs the operate_gates capability", http.StatusForbidden)
			return
		}
	}
	if expected := strings.ToLower(strings.TrimSpace(r.FormValue("sha256"))); expected != "" && expected != fmt.Sprintf("%x", sum) {
		http.Error(w, "the file's SHA-256 digest does not match the sha256 field, so nothing was stored", http.StatusBadRequest)
		return
	}
	artifact := core.Artifact{
		ID: fmt.Sprintf("%x", sum), Workspace: workspace, Name: safeFilename(header),
		ContentType: contentType, SizeBytes: int64(len(content)), Role: role,
		TaskID: strings.TrimSpace(r.FormValue("task_id")),
		// Requirement attachments replace feature attachments on the live API;
		// the store retains legacy fields only for migration compatibility
		// by construction.
		RequirementID:     strings.TrimSpace(r.FormValue("requirement_id")),
		PlanningSessionID: strings.TrimSpace(r.FormValue("planning_session_id")),
		CrateID:           crateID,
		CreatedAt:         time.Now().UTC(),
	}
	if name := strings.TrimSpace(r.FormValue("name")); name != "" {
		artifact.Name = safeName(name)
	}
	if role == core.ArtifactRolePlanningContext {
		artifact, err = s.Store.AttachPlanningArtifact(r.Context(), artifact, content)
	} else {
		artifact, err = s.Store.CreateArtifact(r.Context(), artifact, content)
	}
	if err != nil {
		writeClassifiedStoreError(w, r, err, refuseArtifactUpload)
		return
	}
	writeJSON(w, 201, artifact)
}

// refuseArtifactUpload classifies a CreateArtifact error. Only a refusal the
// store marked, or its verification access refusal, is the uploader's fault,
// and the answer holds only that refusal's own text. A database failure wins
// over a refusal in the same error chain.
func refuseArtifactUpload(err error) (int, string, bool) {
	if errors.Is(err, store.ErrBackendOperation) {
		return 0, "", false
	}
	if errors.Is(err, store.ErrVerificationAccess) {
		return http.StatusBadRequest, store.ErrVerificationAccess.Error(), true
	}
	var refusal *store.ArtifactRefusal
	if errors.As(err, &refusal) {
		return http.StatusBadRequest, refusal.Error(), true
	}
	return 0, "", false
}

type multipartArtifactUpload struct {
	Header      *multipart.FileHeader
	Content     []byte
	ContentType string
}

func readMultipartArtifact(w http.ResponseWriter, r *http.Request) (multipartArtifactUpload, int, error) {
	if err := parseWholeFormToLimit(w, r, maxArtifactBytes+(1<<20), maxArtifactBytes); err != nil {
		if errors.Is(err, errBodyTooLarge) {
			return multipartArtifactUpload{}, http.StatusRequestEntityTooLarge, err
		}
		return multipartArtifactUpload{}, http.StatusRequestEntityTooLarge, fmt.Errorf("artifact exceeds 25 MiB or form is invalid")
	}
	defer r.MultipartForm.RemoveAll()
	file, header, err := r.FormFile("file")
	if err != nil {
		return multipartArtifactUpload{}, http.StatusBadRequest, fmt.Errorf("file is required")
	}
	defer file.Close()
	content, err := io.ReadAll(io.LimitReader(file, maxArtifactBytes+1))
	if err != nil {
		return multipartArtifactUpload{}, http.StatusBadRequest, err
	}
	if len(content) > maxArtifactBytes {
		return multipartArtifactUpload{}, http.StatusRequestEntityTooLarge, fmt.Errorf("artifact exceeds 25 MiB")
	}
	contentType, err := core.ValidateArtifactMedia(header.Header.Get("Content-Type"), content)
	if err != nil {
		return multipartArtifactUpload{}, http.StatusBadRequest, err
	}
	return multipartArtifactUpload{Header: header, Content: content, ContentType: contentType}, 0, nil
}

func safeFilename(header *multipart.FileHeader) string {
	return safeName(header.Filename)
}

// safeName keeps only the last path element of a client-supplied file name.
func safeName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "artifact"
	}
	name = strings.ReplaceAll(name, "\\", "/")
	parts := strings.Split(name, "/")
	if last := parts[len(parts)-1]; last != "" {
		return last
	}
	return "artifact"
}

// artifactDownloadPolicy is the Content-Security-Policy of every artifact
// download.
const artifactDownloadPolicy = "sandbox; default-src 'none'"

// downloadArtifact serves GET /v1/artifacts/{id}. A file reserved for
// verification answers exactly as a missing file does, so the answer never
// shows that the file exists.
func (s *Server) downloadArtifact(w http.ResponseWriter, r *http.Request) {
	artifact, content, err := s.Store.GetArtifact(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeClassifiedStoreError(w, r, err,
			refuseSentinel(store.ErrNotFound, http.StatusNotFound, "artifact not found"),
			refuseSentinel(store.ErrVerificationAccess, http.StatusNotFound, "artifact not found"))
		return
	}
	w.Header().Set("Content-Type", artifact.ContentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", artifact.Name))
	// An uploaded HTML mockup opened from this origin must not run its
	// scripts with the dashboard's cookies. The sandbox policy gives the
	// page a unique origin with no script, and nosniff keeps a browser from
	// treating another type as HTML.
	w.Header().Set("Content-Security-Policy", artifactDownloadPolicy)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", fmt.Sprint(len(content)))
	_, _ = w.Write(content)
}
