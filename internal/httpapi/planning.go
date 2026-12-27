package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/planning"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

const maxPlanningRequestBytes = 1 << 20

func (s *Server) listPlanningSessions(w http.ResponseWriter, r *http.Request) {
	page, ok := readListPage(w, r, defaultHistoryPageLimit)
	if !ok {
		return
	}
	sessions, total, err := s.Store.ListPlanningSessionPage(r.Context(), page.query())
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	if sessions == nil {
		sessions = []core.PlanningSession{}
	}
	page.writeHeaders(w, total)
	writeJSON(w, http.StatusOK, sessions)
}

func (s *Server) createPlanningSession(w http.ResponseWriter, r *http.Request) {
	// No title is accepted: the session is named by its goal and then by the
	// artifact it produces.
	var request struct {
		RequirementContextID  string `json:"requirement_context_id"`
		SystemDesignContextID string `json:"system_design_context_id"`
		Model                 string `json:"model"`
		// Goal is accepted once at creation and never updated.
		Goal      string                      `json:"goal"`
		Promotion *core.RequirementDerivation `json:"promotion"`
	}
	reader, err := boundedJSONReader(w, r, maxPlanningRequestBytes)
	if err != nil {
		writeBodyTooLarge(w)
		return
	}
	if err := json.NewDecoder(reader).Decode(&request); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	request.RequirementContextID = strings.TrimSpace(request.RequirementContextID)
	request.SystemDesignContextID = strings.TrimSpace(request.SystemDesignContextID)
	request.Model = strings.TrimSpace(request.Model)
	goal, err := core.NormalizePlanningSessionGoal(
		core.PlanningSessionGoal(strings.TrimSpace(request.Goal)))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if goal == core.PlanningGoalBlueprint {
		http.Error(w, "blueprint planning is historical; use a bundle goal", http.StatusBadRequest)
		return
	}
	var session core.PlanningSession
	if s.Planning != nil && s.Planning.ConfigProvider != nil {
		session, err = s.Planning.CreateSession(r.Context(), planning.CreateSessionInput{
			RequirementContextID:  request.RequirementContextID,
			SystemDesignContextID: request.SystemDesignContextID,
			ModelOverride:         request.Model,
			Goal:                  goal,
			Promotion:             request.Promotion,
		})
	} else {
		if request.Promotion != nil {
			if goal != core.PlanningGoalRequirement {
				err = store.Refusef("promotion requires a requirement goal")
			} else {
				err = (&planning.Service{Store: s.Store}).ValidatePromotionSource(r.Context(), request.Promotion)
			}
			if err != nil {
				writePlanningInputError(w, r, err)
				return
			}
		}
		id := core.NewPlanningSessionID()
		session, err = s.Store.CreatePlanningSession(r.Context(), core.PlanningSession{
			ID: id, Title: goal.ProvisionalTitle(id), Goal: goal,
			RequirementContextID:  request.RequirementContextID,
			SystemDesignContextID: request.SystemDesignContextID,
			Promotion:             request.Promotion,
		})
	}
	if err != nil {
		writePlanningInputError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, session)
}

// writePlanningInputError answers a planning input that the service refused. A
// named document that does not exist is a wrong value in the request, so it
// answers 400 and not 404. Any other error is a store failure.
func writePlanningInputError(w http.ResponseWriter, r *http.Request, err error) {
	writeClassifiedStoreError(w, r, err,
		refuseNamed(store.ErrNotFound, http.StatusBadRequest), refuseNamed(store.ErrRefusal, http.StatusBadRequest))
}

func (s *Server) getPlanningSession(w http.ResponseWriter, r *http.Request) {
	session, err := s.Store.GetPlanningSession(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeRecordReadFailure(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, session)
}

func (s *Server) listPlanningBundles(w http.ResponseWriter, r *http.Request) {
	page, ok := readListPage(w, r, defaultHistoryPageLimit)
	if !ok {
		return
	}
	bundles, total, err := s.Store.ListPlanningBundlePage(r.Context(), page.query())
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	if bundles == nil {
		bundles = []core.PlanningBundle{}
	}
	page.writeHeaders(w, total)
	writeJSON(w, http.StatusOK, bundles)
}

func (s *Server) getPlanningBundle(w http.ResponseWriter, r *http.Request) {
	bundle, err := s.Store.GetPlanningBundle(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeRecordReadFailure(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, bundle)
}

func (s *Server) approvePlanningBundle(w http.ResponseWriter, r *http.Request) {
	prior, err := s.Store.GetPlanningBundle(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writePlanningBundleError(w, err)
		return
	}
	approveCtx, outcome := store.WithMutationOutcome(r.Context())
	bundle, err := s.Store.ApprovePlanningBundle(approveCtx, chi.URLParam(r, "id"))
	if err != nil {
		writePlanningBundleError(w, err)
		return
	}
	if outcome.Committed() {
		// This call changed the bundle from pending to approved under the
		// store's bundle lock and created the member tasks: the approving
		// person created each one and is subscribed to it before the
		// handler dispatches it. A concurrent approval that lost that race,
		// and an approval of an already approved bundle, created nothing
		// and subscribe nobody, even when they read the bundle pending
		// first (req-operator-notifications AC-5.2;
		// component-operator-notifications invariant 17).
		for _, member := range bundle.Tasks {
			if member.CreatedTaskID != "" {
				s.subscribeCreated(r.Context(), bundle.Workspace, core.Task{ID: member.CreatedTaskID})
			}
		}
	}
	notify := false
	if prior.Status == core.PlanningBundlePending && bundle.Status == core.PlanningBundleApproved && s.OnCreate != nil {
		key := bundle.Workspace + "\x00" + bundle.ID
		s.planningBundleMu.Lock()
		if s.planningBundleDispatched == nil {
			s.planningBundleDispatched = map[string]struct{}{}
		}
		_, alreadyDispatched := s.planningBundleDispatched[key]
		if !alreadyDispatched {
			s.planningBundleDispatched[key] = struct{}{}
			notify = true
		}
		s.planningBundleMu.Unlock()
	}
	if notify {
		for _, member := range bundle.Tasks {
			s.OnCreate(r.Context(), member.CreatedTaskID)
		}
	}
	writeJSON(w, http.StatusOK, bundle)
}

func (s *Server) rejectPlanningBundle(w http.ResponseWriter, r *http.Request) {
	bundle, err := s.Store.RejectPlanningBundle(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writePlanningBundleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, bundle)
}

func writePlanningBundleError(w http.ResponseWriter, err error) {
	if writeContextArchiveError(w, err) {
		return
	}
	var referenceErr *store.TaskContextReferenceError
	var conflictErr *store.PlanningBundleConflictError
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "planning_bundle_not_found", "message": "planning bundle was not found"})
	case errors.As(err, &referenceErr):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_bundle_context", "message": referenceErr.Error()})
	case errors.As(err, &conflictErr):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "planning_bundle_conflict", "message": conflictErr.Error()})
	default:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "planning_bundle_failed", "message": "planning bundle operation failed"})
	}
}

func (s *Server) listPlanningMessages(w http.ResponseWriter, r *http.Request) {
	page, ok := readListPage(w, r, defaultHistoryPageLimit)
	if !ok {
		return
	}
	if _, err := s.Store.GetPlanningSession(r.Context(), chi.URLParam(r, "id")); err != nil {
		writeRecordReadFailure(w, r, err)
		return
	}
	messages, total, err := s.Store.ListPlanningMessagePage(r.Context(), chi.URLParam(r, "id"), page.query())
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	if messages == nil {
		messages = []core.PlanningMessage{}
	}
	page.writeHeaders(w, total)
	writeJSON(w, http.StatusOK, messages)
}

func (s *Server) abandonPlanningSession(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Reason string `json:"reason"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		reader, err := boundedJSONReader(w, r, taskRouteBodyLimit)
		if err != nil {
			writeBodyTooLarge(w)
			return
		}
		if err := json.NewDecoder(reader).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	session, err := s.Store.AbandonPlanningSession(r.Context(), chi.URLParam(r, "id"), request.Reason)
	if err != nil {
		writeClassifiedStoreError(w, r, err,
			refuseNamed(store.ErrNotFound, http.StatusNotFound), refuseNamed(store.ErrRefusal, http.StatusConflict))
		return
	}
	if s.Planning != nil {
		if err = s.Planning.CloseSessionSnapshot(r.Context(), session.ID); err != nil {
			writeStoreFailure(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, session)
}

func (s *Server) streamPlanningMessage(w http.ResponseWriter, r *http.Request) {
	if s.Planning == nil {
		http.Error(w, "planning service unavailable", http.StatusServiceUnavailable)
		return
	}
	sessionID := chi.URLParam(r, "id")
	if _, err := s.Store.GetPlanningSession(r.Context(), sessionID); err != nil {
		writeRecordReadFailure(w, r, err)
		return
	}
	reader, err := boundedJSONReader(w, r, maxPlanningRequestBytes)
	if err != nil {
		writeBodyTooLarge(w)
		return
	}
	message, err := decodePlanningUserMessage(reader)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err = s.validatePlanningAttachments(r.Context(), sessionID, message.Parts); err != nil {
		writeClassifiedStoreError(w, r, err, refuseNamed(store.ErrRefusal, http.StatusBadRequest))
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("X-Vercel-AI-UI-Message-Stream", "v1")
	started := false
	// withheld is set once the workspace is archived, or its state cannot be
	// read, during the turn. The stream then writes nothing more.
	var withheld error
	emit := func(part map[string]any) error {
		if withheld == nil {
			withheld = s.requireOpenWorkspace(r.Context())
		}
		if withheld != nil {
			return withheld
		}
		data, marshalErr := json.Marshal(part)
		if marshalErr != nil {
			return marshalErr
		}
		if _, writeErr := fmt.Fprintf(w, "data: %s\n\n", data); writeErr != nil {
			return writeErr
		}
		started = true
		flusher.Flush()
		return nil
	}
	err = s.Planning.Run(r.Context(), sessionID, message, emit)
	if withheld != nil {
		if started {
			return
		}
		clearPlanningStreamHeaders(w.Header())
		if errors.Is(withheld, errWorkspaceStateRead) {
			writeStoreFailure(w, r, withheld)
			return
		}
		writeWorkspaceNotFound(w)
		return
	}
	if err != nil {
		if !started && errors.Is(err, store.ErrPlanningSessionRunConflict) {
			clearPlanningStreamHeaders(w.Header())
			http.Error(w, "planning session already has a message in progress", http.StatusConflict)
			return
		}
		// A client that disconnected cancelled the request, and the log line
		// still needs the secret read (req-security-boundaries REQ-2).
		log.Printf("planning session %s run failed: %s", sessionID, s.redactedFailureDetail(context.WithoutCancel(r.Context()), err, "detail withheld because redaction is unavailable"))
		if !started {
			clearPlanningStreamHeaders(w.Header())
			http.Error(w, "planning request failed", http.StatusInternalServerError)
			return
		}
		_ = emit(map[string]any{"type": "error", "errorText": s.planningTurnFailureText(context.WithoutCancel(r.Context()), err)})
	}
	// The end marker is one more frame, so it takes its own check. A turn that
	// failed during the archive can also find it out only here.
	if withheld == nil {
		withheld = s.requireOpenWorkspace(r.Context())
	}
	if withheld != nil {
		return
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	flusher.Flush()
}

// planningTurnFailureText is what a failed turn tells the caller. A forge
// permission failure shows its own text, which names the repository and the
// workspace-settings remedy (req-delivery-and-forge AC-1.4, AC-1.8; DEC-105(1)).
// Only the categorized failure's text is shown, not the wrapping around it, and
// it passes redaction first (req-security-boundaries REQ-2). Every other failure
// keeps the generic text.
func (s *Server) planningTurnFailureText(ctx context.Context, err error) string {
	const generic = "Planning request failed. Please retry."
	var forge *github.Error
	if !errors.As(err, &forge) || forge.Category != github.ForgePermission {
		return generic
	}
	return s.redactedFailureDetail(ctx, forge, generic)
}

func (s *Server) validatePlanningAttachments(ctx context.Context, sessionID string, raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	var parts []struct {
		Type       string `json:"type"`
		ArtifactID string `json:"artifactId"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return store.Refusef("message parts: %w", err)
	}
	for _, part := range parts {
		if part.Type != "file" && part.Type != "attachment" {
			continue
		}
		if strings.TrimSpace(part.ArtifactID) == "" {
			return store.Refusef("planning file part requires an artifactId")
		}
		if _, _, err := s.Store.GetArtifactForPlanningSession(ctx, part.ArtifactID, sessionID); errors.Is(err, store.ErrNotFound) {
			return store.Refusef("artifact %s is not owned by planning session %s", part.ArtifactID, sessionID)
		} else if err != nil {
			return err
		}
	}
	return nil
}

func clearPlanningStreamHeaders(header http.Header) {
	for _, name := range []string{
		"Content-Type", "Cache-Control", "Connection", "X-Accel-Buffering", "X-Vercel-AI-UI-Message-Stream",
	} {
		header.Del(name)
	}
}

type planningUIMessage struct {
	Role    string          `json:"role"`
	Content string          `json:"content"`
	Parts   json.RawMessage `json:"parts"`
}

func decodePlanningUserMessage(reader io.Reader) (planning.UserMessage, error) {
	var request struct {
		Content  string              `json:"content"`
		Message  planningUIMessage   `json:"message"`
		Messages []planningUIMessage `json:"messages"`
	}
	decoder := json.NewDecoder(reader)
	if err := decoder.Decode(&request); err != nil {
		return planning.UserMessage{}, err
	}
	candidate := request.Message
	if request.Content != "" {
		candidate = planningUIMessage{Role: "user", Content: request.Content}
	}
	if candidate.Content == "" && len(candidate.Parts) == 0 {
		for index := len(request.Messages) - 1; index >= 0; index-- {
			if request.Messages[index].Role == "user" {
				candidate = request.Messages[index]
				break
			}
		}
	}
	if candidate.Role != "" && candidate.Role != "user" {
		return planning.UserMessage{}, fmt.Errorf("planning chat requires a user message")
	}
	content := strings.TrimSpace(candidate.Content)
	if content == "" && len(candidate.Parts) != 0 {
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(candidate.Parts, &parts); err != nil {
			return planning.UserMessage{}, fmt.Errorf("message parts: %w", err)
		}
		var text []string
		for _, part := range parts {
			if part.Type == "text" && strings.TrimSpace(part.Text) != "" {
				text = append(text, part.Text)
			}
		}
		content = strings.TrimSpace(strings.Join(text, "\n"))
	}
	if content == "" {
		return planning.UserMessage{}, fmt.Errorf("planning chat requires non-empty text content")
	}
	return planning.UserMessage{Content: content, Parts: candidate.Parts}, nil
}
