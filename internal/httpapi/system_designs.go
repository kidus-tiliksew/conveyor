package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/notifications"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// systemDesignView is the per-document read model. It carries no document
// events: the History view reads them from GET /v1/system-designs/{id}/events
// (component-web-document-surfaces).
type systemDesignView struct {
	Document        core.SystemDesign          `json:"document"`
	CurrentVersion  *core.SystemDesignVersion  `json:"current_version,omitempty"`
	PendingVersions []core.SystemDesignVersion `json:"pending_versions"`
	Versions        []core.SystemDesignVersion `json:"versions"`
	Drift           []monitor.Drift            `json:"drift"`
}

// systemDesignSummary is the collection read model. Immutable document
// content, governed paths, version history, lineage, and drift records belong
// to the per-document endpoint and must not be repeated in the navigation tree.
type systemDesignSummary struct {
	Document            core.SystemDesign            `json:"document"`
	CurrentVersion      *systemDesignVersionSummary  `json:"current_version,omitempty"`
	PendingVersions     []systemDesignVersionSummary `json:"pending_versions"`
	PendingVersionCount int                          `json:"pending_version_count"`
	DriftCount          int                          `json:"drift_count"`
}

type systemDesignVersionSummary struct {
	DocumentID      string                  `json:"document_id"`
	Version         int                     `json:"version"`
	Origin          core.SystemDesignOrigin `json:"origin"`
	OriginSessionID string                  `json:"origin_session_id,omitempty"`
	OriginTaskID    string                  `json:"origin_task_id,omitempty"`
	Confirmed       bool                    `json:"confirmed"`
	ConfirmedBy     string                  `json:"confirmed_by,omitempty"`
	ConfirmedAt     time.Time               `json:"confirmed_at,omitempty"`
	Dismissed       bool                    `json:"dismissed"`
	DismissedBy     string                  `json:"dismissed_by,omitempty"`
	DismissedAt     time.Time               `json:"dismissed_at,omitempty"`
	Workspace       string                  `json:"workspace"`
	CreatedAt       time.Time               `json:"created_at"`
}

func summarizeSystemDesignVersion(version core.SystemDesignVersion) systemDesignVersionSummary {
	return systemDesignVersionSummary{
		DocumentID: version.DocumentID, Version: version.Version, Origin: version.Origin,
		OriginSessionID: version.OriginSessionID, OriginTaskID: version.OriginTaskID,
		Confirmed: version.Confirmed, ConfirmedBy: version.ConfirmedBy, ConfirmedAt: version.ConfirmedAt,
		Dismissed: version.Dismissed, DismissedBy: version.DismissedBy, DismissedAt: version.DismissedAt,
		Workspace: version.Workspace, CreatedAt: version.CreatedAt,
	}
}

func (s *Server) systemDesignView(r *http.Request, document core.SystemDesign, drift []monitor.Drift) (systemDesignView, error) {
	versions, err := s.Store.ListSystemDesignVersions(r.Context(), document.ID)
	if err != nil {
		return systemDesignView{}, err
	}
	return buildSystemDesignView(document, versions, drift), nil
}

func buildSystemDesignView(document core.SystemDesign, versions []core.SystemDesignVersion, drift []monitor.Drift) systemDesignView {
	view := systemDesignView{Document: document, PendingVersions: []core.SystemDesignVersion{}, Versions: versions, Drift: []monitor.Drift{}}
	for _, item := range drift {
		if item.SystemDesignID == document.ID {
			view.Drift = append(view.Drift, item)
		}
	}
	for i := range versions {
		if versions[i].Version == document.CurrentVersion {
			copy := versions[i]
			view.CurrentVersion = &copy
		}
		if !versions[i].Confirmed && !versions[i].Dismissed {
			view.PendingVersions = append(view.PendingVersions, versions[i])
		}
	}
	return view
}

// listSystemDesigns serves one page of the System Design list. It reads the
// version summaries and the drift counts of the designs on that page only
// (DEC-197 rule 5; component-http-api).
func (s *Server) listSystemDesigns(w http.ResponseWriter, r *http.Request) {
	page, ok := readListPage(w, r, defaultHistoryPageLimit)
	if !ok {
		return
	}
	items, total, err := s.Store.ListSystemDesignPage(r.Context(), r.URL.Query().Get("include_archived") == "true", page.query())
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	views := make([]systemDesignSummary, 0, len(items))
	// Each summary keeps the current version its listed row named, so a
	// confirmation after the row read cannot drop current_version
	// (component-document-corpus).
	selections := make([]store.DocumentVersionSelection, 0, len(items))
	designIDs := make([]string, 0, len(items))
	for _, item := range items {
		selections = append(selections, store.DocumentVersionSelection{ID: item.ID, CurrentVersion: item.CurrentVersion})
		designIDs = append(designIDs, item.ID)
	}
	versions, err := s.Store.ListSystemDesignVersionSummaries(r.Context(), selections)
	if err != nil {
		log.Printf("handle system design request: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	driftCounts := map[string]int{}
	if s.Monitor != nil {
		driftCounts, err = s.Store.ListPageDesignDriftCounts(r.Context(), designIDs)
		if err != nil {
			writeStoreFailure(w, r, err)
			return
		}
	}
	for _, item := range items {
		summary := systemDesignSummary{Document: item, PendingVersions: []systemDesignVersionSummary{}}
		for _, version := range versions[item.ID] {
			if version.Version == item.CurrentVersion {
				current := summarizeSystemDesignVersion(version)
				summary.CurrentVersion = &current
			}
			if !version.Confirmed && !version.Dismissed {
				summary.PendingVersions = append(summary.PendingVersions, summarizeSystemDesignVersion(version))
			}
		}
		summary.PendingVersionCount = len(summary.PendingVersions)
		summary.DriftCount = driftCounts[item.ID]
		views = append(views, summary)
	}
	page.writeHeaders(w, total)
	writeJSON(w, http.StatusOK, views)
}
func (s *Server) getSystemDesign(w http.ResponseWriter, r *http.Request) {
	item, err := s.Store.GetSystemDesign(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeRecordReadFailure(w, r, err)
		return
	}
	var drift []monitor.Drift
	if s.Monitor != nil {
		unresolved, statusErr := s.Monitor.ListUnresolvedDrift(r.Context())
		if statusErr != nil {
			writeStoreFailure(w, r, statusErr)
			return
		}
		drift = unresolved
	}
	view, err := s.systemDesignView(r, item, drift)
	if err != nil {
		log.Printf("handle system design request: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, systemDesignDetailWithSizeWarnings(view))
}

// systemDesignDetailView is the GET /v1/system-designs/{id} response. Each
// pending version carries the shared size measure's sentences, computed when
// the request is served and never stored (req-short-documents REQ-3; DEC-188).
// current_version and versions carry none.
type systemDesignDetailView struct {
	systemDesignView
	PendingVersions []systemDesignPendingVersion `json:"pending_versions"`
}

type systemDesignPendingVersion struct {
	core.SystemDesignVersion
	SizeWarnings []string `json:"size_warnings,omitempty"`
}

func systemDesignDetailWithSizeWarnings(view systemDesignView) systemDesignDetailView {
	detail := systemDesignDetailView{systemDesignView: view, PendingVersions: make([]systemDesignPendingVersion, 0, len(view.PendingVersions))}
	for _, version := range view.PendingVersions {
		item := systemDesignPendingVersion{SystemDesignVersion: version}
		if !version.Confirmed && !version.Dismissed {
			item.SizeWarnings = core.DocumentSizeWarnings(core.SizeKindSystemDesign, core.SizeContent{Markdown: version.Content})
		}
		detail.PendingVersions = append(detail.PendingVersions, item)
	}
	return detail
}
func (s *Server) listSystemDesignVersions(w http.ResponseWriter, r *http.Request) {
	page, ok := readListPage(w, r, defaultHistoryPageLimit)
	if !ok {
		return
	}
	items, total, err := s.Store.ListSystemDesignVersionPage(r.Context(), chi.URLParam(r, "id"), page.query())
	writeCorpusPage(w, r, page, items, total, err)
}

type systemDesignMutation struct {
	ID              string                  `json:"id"`
	Title           string                  `json:"title"`
	Category        string                  `json:"category"`
	Content         string                  `json:"content"`
	Origin          core.SystemDesignOrigin `json:"origin"`
	OriginSessionID string                  `json:"origin_session_id"`
	OriginTaskID    string                  `json:"origin_task_id"`
}

func (input systemDesignMutation) version(id string) core.SystemDesignVersion {
	return core.SystemDesignVersion{DocumentID: id, Content: input.Content, Origin: core.SystemDesignOriginOperator}
}

func validateOperatorSystemDesignMutation(input systemDesignMutation) error {
	if input.Origin != "" && input.Origin != core.SystemDesignOriginOperator {
		return fmt.Errorf("REST system design mutations support only operator origin")
	}
	if strings.TrimSpace(input.OriginSessionID) != "" || strings.TrimSpace(input.OriginTaskID) != "" {
		return fmt.Errorf("REST system design mutations cannot name an origin session or task")
	}
	return nil
}

// createSystemDesign refuses a valid new design. Requirements and decisions
// hold new rules now, and the designs that remain only take revisions. The
// checks before the refusal stay, so a caller still learns what is wrong with
// the request itself.
func (s *Server) createSystemDesign(w http.ResponseWriter, r *http.Request) {
	var input systemDesignMutation
	reader, err := boundedJSONReader(w, r, taskCreateBodyLimit)
	if err != nil {
		writeBodyTooLarge(w)
		return
	}
	if err := json.NewDecoder(reader).Decode(&input); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	if err := validateOperatorSystemDesignMutation(input); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(input.ID) == "" || strings.TrimSpace(input.Title) == "" || strings.TrimSpace(input.Category) == "" {
		http.Error(w, "system design id, title, and category are required", http.StatusBadRequest)
		return
	}
	if err := core.ValidateSystemDesignID(input.ID); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if version := input.version(input.ID); core.NormalizeSystemDesignVersion(&version) != nil {
		http.Error(w, "invalid system design content", http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusConflict, map[string]string{
		"error":  "system_design_creation_disabled",
		"detail": "Conveyor accepts no new System Design. Propose a revision of an existing design, or record the rule in a requirement or a decision.",
	})
}

func (s *Server) proposeSystemDesignVersion(w http.ResponseWriter, r *http.Request) {
	var input systemDesignMutation
	reader, err := boundedJSONReader(w, r, taskCreateBodyLimit)
	if err != nil {
		writeBodyTooLarge(w)
		return
	}
	if err := json.NewDecoder(reader).Decode(&input); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	if err := validateOperatorSystemDesignMutation(input); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if version := input.version(chi.URLParam(r, "id")); core.NormalizeSystemDesignVersion(&version) != nil {
		http.Error(w, "invalid system design content", http.StatusBadRequest)
		return
	}
	version, err := s.Store.ProposeSystemDesignVersion(r.Context(), input.version(chi.URLParam(r, "id")))
	if err != nil {
		var archived *store.SystemDesignArchivedError
		if errors.As(err, &archived) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "system_design_archived", "message": archived.Error()})
			return
		}
		writeSystemDesignMutationError(w, r, "", err)
		return
	}
	s.notifyProposal(r.Context(), func(workspace, actor string) (notifications.Event, bool) {
		title := version.DocumentID
		if document, getErr := s.Store.GetSystemDesign(r.Context(), version.DocumentID); getErr == nil {
			title = document.Title
		}
		return notifications.SystemDesignProposalEvent(workspace, title, version, actor)
	})
	writeJSON(w, http.StatusCreated, version)
}
func (s *Server) confirmSystemDesignVersion(w http.ResponseWriter, r *http.Request) {
	var decodeErr error
	r, decodeErr = decodeDocumentDismissalNote(w, r)
	if decodeErr != nil {
		writeBodyDecodeError(w, decodeErr)
		return
	}
	version, err := strconv.Atoi(chi.URLParam(r, "version"))
	if err != nil || version < 1 {
		http.Error(w, "system design version must be a positive integer", http.StatusBadRequest)
		return
	}
	var expected []int
	if value := r.Header.Get("If-Match"); value != "" {
		parsed, parseErr := parseRequirementIfMatch(value)
		if parseErr != nil {
			http.Error(w, "If-Match must contain a non-negative current system design version", http.StatusBadRequest)
			return
		}
		expected = append(expected, int(parsed))
	}
	document, confirmed, err := s.Store.ConfirmSystemDesignVersion(r.Context(), chi.URLParam(r, "id"), version, expected...)
	if err != nil {
		var archived *store.SystemDesignArchivedError
		if errors.As(err, &archived) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "system_design_archived", "message": archived.Error()})
			return
		}
		var conflict *store.SystemDesignVersionConflict
		if errors.As(err, &conflict) {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "system_design_version_conflict", "message": conflict.Error(), "document_id": conflict.DocumentID, "requested_version": conflict.Requested, "current_version": conflict.Current})
			return
		}
		writeSystemDesignMutationError(w, r, "", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"document": document, "version": confirmed})
}

func (s *Server) archiveSystemDesign(w http.ResponseWriter, r *http.Request) {
	s.setSystemDesignArchiveState(w, r, true)
}
func (s *Server) restoreSystemDesign(w http.ResponseWriter, r *http.Request) {
	s.setSystemDesignArchiveState(w, r, false)
}
func (s *Server) setSystemDesignArchiveState(w http.ResponseWriter, r *http.Request, archived bool) {
	id := chi.URLParam(r, "id")
	actor := store.ActorFromContext(r.Context()).ID
	var err error
	if archived {
		var input struct {
			SupersededBy []string `json:"superseded_by"`
		}
		reader, readErr := boundedJSONReader(w, r, taskRouteBodyLimit)
		if readErr != nil {
			writeBodyTooLarge(w)
			return
		}
		if decodeErr := json.NewDecoder(reader).Decode(&input); decodeErr != nil && !errors.Is(decodeErr, io.EOF) {
			http.Error(w, decodeErr.Error(), http.StatusBadRequest)
			return
		}
		err = s.Store.ArchiveSystemDesign(r.Context(), id, actor, input.SupersededBy)
	} else {
		err = s.Store.RestoreSystemDesign(r.Context(), id, actor)
	}
	if err != nil {
		var reference *store.SupersededByInvalidError
		var restoreConflict *store.DocumentRestoreConflict
		if errors.Is(err, store.ErrNotFound) {
			http.Error(w, err.Error(), http.StatusNotFound)
		} else if errors.As(err, &restoreConflict) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "no_confirmed_version", "detail": restoreConflict.Error(), "document_id": restoreConflict.DocumentID})
		} else if errors.As(err, &reference) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "superseded_by_invalid", "detail": reference.Error(), "document_id": reference.DocumentID, "reason": reference.Reason})
		} else {
			writeStoreFailure(w, r, err)
		}
		return
	}
	document, err := s.Store.GetSystemDesign(r.Context(), id)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	if !archived {
		writeJSON(w, http.StatusOK, document)
		return
	}
	result := archivedSystemDesign{SystemDesign: document}
	result.UnlinkedDecisionIDs, err = s.unlinkedDecisionIDs(r.Context(), document)
	if err != nil {
		// The archive is already stored, so a failed check must not report it
		// as failed. The caller learns that the list is unknown, not empty.
		log.Printf("httpapi: system design archived without a check of its decision links: request_id=%q document_id=%q error=%q", loggedRequestID(r), redactedLogText(document.ID), redactedErrorLogText(err))
		result.DecisionLinksUnchecked = true
	}
	writeJSON(w, http.StatusOK, result)
}

// archivedSystemDesign is the archive answer: the document, plus advice about
// the decisions that only this design tied to the work they govern.
type archivedSystemDesign struct {
	core.SystemDesign
	UnlinkedDecisionIDs    []string `json:"unlinked_decision_ids,omitempty"`
	DecisionLinksUnchecked bool     `json:"decision_links_unchecked,omitempty"`
}

// unlinkedDecisionIDs lists the active decisions that the design's confirmed
// text cites and that name no requirement and no code path. It reads the
// version itself, because the citation index drops an archived document.
func (s *Server) unlinkedDecisionIDs(ctx context.Context, document core.SystemDesign) ([]string, error) {
	if document.CurrentVersion < 1 {
		return nil, nil
	}
	version, err := s.Store.GetSystemDesignVersion(ctx, document.ID, document.CurrentVersion)
	if err != nil {
		return nil, err
	}
	cited := core.DecisionTokens(version.Content)
	if len(cited) == 0 {
		return nil, nil
	}
	decisions, err := s.Store.ListDecisions(ctx)
	if err != nil {
		return nil, err
	}
	return core.UnlinkedDecisionIDs(cited, decisions), nil
}

func (s *Server) dismissSystemDesignVersion(w http.ResponseWriter, r *http.Request) {
	var decodeErr error
	r, decodeErr = decodeDocumentDismissalNote(w, r)
	if decodeErr != nil {
		writeBodyDecodeError(w, decodeErr)
		return
	}
	version, err := strconv.Atoi(chi.URLParam(r, "version"))
	if err != nil || version < 1 {
		http.Error(w, "system design version must be a positive integer", http.StatusBadRequest)
		return
	}
	document, dismissed, err := s.Store.DismissSystemDesignVersion(r.Context(), chi.URLParam(r, "id"), version)
	if err != nil {
		var conflict *store.SystemDesignVersionDismissalConflict
		if errors.As(err, &conflict) {
			code := "system_design_version_" + string(conflict.Reason)
			body := map[string]any{
				"error": code, "message": conflict.Error(), "document_id": conflict.DocumentID,
				"requested_version": conflict.Requested, "current_version": conflict.Current,
			}
			if conflict.SupersededBy > 0 {
				body["superseded_by_version"] = conflict.SupersededBy
			}
			writeJSON(w, http.StatusConflict, body)
			return
		}
		writeSystemDesignMutationError(w, r, "", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"document": document, "version": dismissed})
}

// listDecisions serves GET /v1/decisions: one page of the workspace's
// decisions. The optional origin_task_id parameter narrows the page and its
// total to the decisions one task recorded, so a task page reads only its
// own decisions instead of paging the whole workspace list.
func (s *Server) listDecisions(w http.ResponseWriter, r *http.Request) {
	filter, err := parseDecisionPageFilter(r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	page, ok := readListPage(w, r, defaultHistoryPageLimit)
	if !ok {
		return
	}
	items, total, err := s.Store.ListDecisionPage(r.Context(), page.query(), filter)
	writeCorpusPage(w, r, page, items, total, err)
}

// parseDecisionPageFilter reads the decision list's optional origin_task_id
// parameter. It appears at most once and is not blank after trimming, because
// a blank value would read as no filter and silently serve every decision.
func parseDecisionPageFilter(values url.Values) (store.DecisionPageFilter, error) {
	list, present := values["origin_task_id"]
	if !present {
		return store.DecisionPageFilter{}, nil
	}
	if len(list) != 1 {
		return store.DecisionPageFilter{}, errors.New("origin_task_id must be supplied once")
	}
	originTaskID := strings.TrimSpace(list[0])
	if originTaskID == "" {
		return store.DecisionPageFilter{}, errors.New("origin_task_id must not be blank")
	}
	return store.DecisionPageFilter{OriginTaskID: originTaskID}, nil
}

// listDecisionCitations serves GET /v1/decision-citations: one page of the live
// documents whose current confirmed version names each workspace decision, from
// one store call. The page counts citations, not decisions
// (component-document-corpus; DEC-197 rule 5; req-document-operating-surfaces
// AC-7.1, AC-8.5).
func (s *Server) listDecisionCitations(w http.ResponseWriter, r *http.Request) {
	page, ok := readListPage(w, r, defaultHistoryPageLimit)
	if !ok {
		return
	}
	items, total, err := s.Store.ListDecisionCitationPage(r.Context(), page.query())
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	if items == nil {
		items = []core.DecisionCitation{}
	}
	page.writeHeaders(w, total)
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}
func (s *Server) getDecision(w http.ResponseWriter, r *http.Request) {
	item, err := s.Store.GetDecision(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeRecordReadFailure(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, decisionDetailWithSizeWarnings(item))
}

// decisionDetailView is the GET /v1/decisions/{id} response. A proposed
// decision carries the shared size measure's sentences, computed when the
// request is served and never stored (req-short-documents REQ-3; DEC-188).
// A confirmed, dismissed, or superseded decision carries none.
type decisionDetailView struct {
	core.Decision
	SizeWarnings []string `json:"size_warnings,omitempty"`
}

func decisionDetailWithSizeWarnings(item core.Decision) decisionDetailView {
	detail := decisionDetailView{Decision: item}
	if item.Status == core.DecisionProposed {
		detail.SizeWarnings = core.DocumentSizeWarnings(core.SizeKindDecision, core.SizeContent{Decision: item})
	}
	return detail
}
func (s *Server) proposeDecision(w http.ResponseWriter, r *http.Request) {
	var input core.Decision
	reader, err := boundedJSONReader(w, r, taskCreateBodyLimit)
	if err != nil {
		writeBodyTooLarge(w)
		return
	}
	var body json.RawMessage
	var sent struct {
		Summary *string `json:"summary"`
	}
	if json.NewDecoder(reader).Decode(&body) != nil || json.Unmarshal(body, &input) != nil || json.Unmarshal(body, &sent) != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	if sent.Summary != nil && strings.TrimSpace(*sent.Summary) == "" {
		http.Error(w, "decision summary must not be blank", http.StatusBadRequest)
		return
	}
	if input.AuthorKind != "" || input.OwnerKind != "" || input.AdoptedBy != "" || !input.AdoptedAt.IsZero() || input.Lifecycle != "" {
		http.Error(w, "a decision proposal cannot state its author, owner, adoption, or lifecycle", http.StatusBadRequest)
		return
	}
	if input.Origin != "" && input.Origin != core.DecisionOriginOperator {
		http.Error(w, "REST decision proposals support only operator origin", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(input.OriginSessionID) != "" || strings.TrimSpace(input.OriginTaskID) != "" {
		http.Error(w, "REST decision proposals cannot name an origin session or task", http.StatusBadRequest)
		return
	}
	input.Origin, input.OriginSessionID, input.OriginTaskID = core.DecisionOriginOperator, "", ""
	if _, err := core.NormalizeDecision(input); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	item, err := s.Store.ProposeDecision(r.Context(), input)
	if err != nil {
		writeSystemDesignMutationError(w, r, "", err)
		return
	}
	s.notifyProposal(r.Context(), func(workspace, actor string) (notifications.Event, bool) {
		return notifications.DecisionProposalEvent(workspace, item, actor)
	})
	writeJSON(w, http.StatusCreated, item)
}
func (s *Server) confirmDecision(w http.ResponseWriter, r *http.Request) {
	item, err := s.Store.ConfirmDecision(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeSystemDesignMutationError(w, r, "confirm decision: ", err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}
func (s *Server) dismissDecision(w http.ResponseWriter, r *http.Request) {
	item, err := s.Store.DismissDecision(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeSystemDesignMutationError(w, r, "dismiss decision: ", err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

// adoptDecision makes the calling person the owner of a factory decision. The
// route's capability check admits a person only, and the store records the
// person from the credential.
func (s *Server) adoptDecision(w http.ResponseWriter, r *http.Request) {
	item, err := s.Store.AdoptDecision(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeSystemDesignMutationError(w, r, "adopt decision: ", err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

// decisionScopeRequest is the whole replacement link set. Both lists are
// required, so a caller that leaves one out cannot clear it by accident. An
// empty list clears its category.
type decisionScopeRequest struct {
	RequirementIDs *[]string                  `json:"requirement_ids"`
	Governs        *[]decisionScopeRepository `json:"governs"`
}

type decisionScopeRepository struct {
	Repository string   `json:"repository"`
	Paths      []string `json:"paths"`
}

// setDecisionScope replaces what a decision in effect governs. The route's
// capability check admits a person only, and the store records the person
// from the credential.
func (s *Server) setDecisionScope(w http.ResponseWriter, r *http.Request) {
	const act = "set decision scope: "
	// A client token asks to act for an agent's work order, and only a person
	// outside a claim can change what a decision governs.
	if len(r.Header.Values("X-Conveyor-Client-Token")) > 0 {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "person_required", "message": "A work-order session cannot change what a decision governs. Ask a person to change it."})
		return
	}
	var request decisionScopeRequest
	if err := decodeStrictBoundedJSON(w, r, taskRouteBodyLimit, &request); err != nil {
		if errors.Is(err, errBodyTooLarge) {
			writeBodyTooLarge(w)
			return
		}
		http.Error(w, act+"send one JSON object with only requirement_ids and governs", http.StatusBadRequest)
		return
	}
	if request.RequirementIDs == nil || request.Governs == nil {
		http.Error(w, act+"send both requirement_ids and governs as lists; send [] to clear one", http.StatusBadRequest)
		return
	}
	links := core.DecisionLinks{RequirementIDs: *request.RequirementIDs, Governs: make([]core.GovernedScope, 0, len(*request.Governs))}
	for _, scope := range *request.Governs {
		links.Governs = append(links.Governs, core.GovernedScope{Repository: scope.Repository, Paths: scope.Paths})
	}
	item, err := s.Store.SetDecisionScope(r.Context(), chi.URLParam(r, "id"), links)
	if err != nil {
		writeSystemDesignMutationError(w, r, act, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (s *Server) dismissDecisionSupersessionSweep(w http.ResponseWriter, r *http.Request) {
	entry, err := s.Store.DismissDecisionSupersessionSweep(r.Context(), chi.URLParam(r, "id"), chi.URLParam(r, "tier"), chi.URLParam(r, "document_id"))
	if err != nil {
		writeSystemDesignMutationError(w, r, "dismiss decision supersession sweep: ", err)
		return
	}
	writeJSON(w, http.StatusOK, entry)
}

// writeSystemDesignMutationError answers a refused design or decision write by
// its type, with act before the refusal's text. Any other error is a store
// failure.
func writeSystemDesignMutationError(w http.ResponseWriter, r *http.Request, act string, err error) {
	refusals := []storeRefusal{refuseNamed(store.ErrNotFound, http.StatusNotFound), refuseNamed(store.ErrDecisionInvalid, http.StatusBadRequest)}
	for _, conflict := range []error{
		store.ErrSystemDesignIDConflict, store.ErrSystemDesignSlugConflict,
		store.ErrDecisionIDConflict, store.ErrDecisionSupersessionConflict, store.ErrDecisionSweepTransition,
		store.ErrDecisionAdoption, store.ErrDecisionHumanOwned, store.ErrDecisionAuthority, store.ErrDecisionScopeInactive,
	} {
		refusals = append(refusals, refuseNamed(conflict, http.StatusConflict))
	}
	for _, refusal := range refusals {
		if status, message, refused := refusal(err); refused {
			http.Error(w, act+message, status)
			return
		}
	}
	writeStoreFailure(w, r, err)
}
