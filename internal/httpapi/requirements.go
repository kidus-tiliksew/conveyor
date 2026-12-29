package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/notifications"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/planning"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// requirementView is the dashboard read model for one living requirement.
// It deliberately exposes immutable versions and pipeline-owned lineage
// together so the UI never has to reconstruct authority from feature-tree
// assignments (component-document-corpus). It carries no document events:
// the History view reads them from GET /v1/requirements/{id}/events, so the
// Document and Changes views never wait for that read
// (component-web-document-surfaces).
type requirementView struct {
	Requirement          core.Requirement             `json:"requirement"`
	CurrentVersion       *core.RequirementVersion     `json:"current_version,omitempty"`
	PendingVersions      []core.RequirementVersion    `json:"pending_versions"`
	ServingBlueprints    []blueprintLineage           `json:"serving_blueprints"`
	ServingTasks         []requirementTaskSummary     `json:"serving_tasks"`
	RequirementLinks     []core.RequirementServesLink `json:"requirement_links"`
	PlanningSessions     []core.PlanningSession       `json:"planning_sessions"`
	Artifacts            []core.Artifact              `json:"artifacts"`
	Staleness            requirementStaleness         `json:"staleness"`
	MigratedSeed         bool                         `json:"migrated_seed"`
	ConfirmationEligible bool                         `json:"confirmation_eligible"`
}

// requirementSummary is the compact read model used by the document tree.
// Content, histories, graph data, and action payloads stay on the detail route
// (component-document-corpus).
type requirementSummary struct {
	Requirement          core.Requirement           `json:"requirement"`
	CurrentVersion       *requirementVersionSummary `json:"current_version,omitempty"`
	PendingVersionCount  int                        `json:"pending_version_count"`
	ServingTasks         []requirementTaskSummary   `json:"serving_tasks"`
	Staleness            requirementStaleness       `json:"staleness"`
	ConfirmationEligible bool                       `json:"confirmation_eligible"`
}

type requirementTaskSummary struct {
	ID    string         `json:"id"`
	Title string         `json:"title"`
	State core.TaskState `json:"state"`
}

type requirementVersionSummary struct {
	RequirementID string                 `json:"requirement_id"`
	Version       int                    `json:"version"`
	Origin        core.RequirementOrigin `json:"origin"`
	OriginTaskID  string                 `json:"origin_task_id,omitempty"`
	Confirmed     bool                   `json:"confirmed"`
	ConfirmedBy   string                 `json:"confirmed_by,omitempty"`
	ConfirmedAt   time.Time              `json:"confirmed_at,omitempty"`
	CreatedAt     time.Time              `json:"created_at"`
	// The links are references for navigation. The replacements of old IDs stay
	// on the detail and version reads.
	Format                core.RequirementFormat `json:"format"`
	RelatedRequirementIDs []string               `json:"related_requirement_ids,omitempty"`
}

type requirementStaleness struct {
	DeliveryAfterIntent bool                  `json:"delivery_after_intent"`
	PartialEvaluation   bool                  `json:"partial_evaluation"`
	Deliveries          []requirementDelivery `json:"deliveries"`
	ActiveDrift         []monitor.Drift       `json:"active_drift"`
}

type requirementDelivery struct {
	SignalID        string               `json:"signal_id"`
	TaskID          string               `json:"task_id"`
	DeliveryEventID int64                `json:"delivery_event_id"`
	EventKind       string               `json:"event_kind"`
	Label           string               `json:"label"`
	URL             string               `json:"url,omitempty"`
	At              time.Time            `json:"at"`
	PinnedVersion   int                  `json:"pinned_version,omitempty"`
	CurrentVersion  int                  `json:"current_version,omitempty"`
	NeedsAttention  bool                 `json:"needs_attention"`
	Reasons         []string             `json:"reasons"`
	FollowUp        *requirementFollowUp `json:"follow_up,omitempty"`
}

type requirementFollowUp struct {
	TaskID string         `json:"task_id"`
	Title  string         `json:"title"`
	State  core.TaskState `json:"state"`
}

type requirementDeliveryWatermark struct {
	At      time.Time
	EventID int64
}

// blueprintLineage is one confirmed requirement link on the detail: the
// linked task's ID, title, and state, and its latest plan version's number
// and approval flag. Spec is absent when the task has no plan version. The
// detail carries no task body and no plan content
// (component-document-corpus; component-web-document-surfaces).
type blueprintLineage struct {
	Task requirementTaskSummary  `json:"task"`
	Spec *requirementPlanSummary `json:"spec,omitempty"`
}

type requirementPlanSummary struct {
	Version  int  `json:"version"`
	Approved bool `json:"approved"`
}

// requirementDetailTaskOf reduces a full task to the facts the requirement
// read model labels and filters by.
func requirementDetailTaskOf(task core.Task) store.RequirementDetailTask {
	return store.RequirementDetailTask{ID: task.ID, Title: task.Title, State: task.State, HasChildren: core.BlueprintAnchor(task)}
}

func requirementTaskSummaryOf(task store.RequirementDetailTask) requirementTaskSummary {
	return requirementTaskSummary{ID: task.ID, Title: task.Title, State: task.State}
}

// listRequirements serves one page of the requirement list. Every joined read
// names only the requirements on that page (DEC-197 rule 5;
// component-http-api).
func (s *Server) listRequirements(w http.ResponseWriter, r *http.Request) {
	page, ok := readListPage(w, r, defaultHistoryPageLimit)
	if !ok {
		return
	}
	requirements, total, err := s.Store.ListRequirementPage(r.Context(), r.URL.Query().Get("include_archived") == "true", page.query())
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	views, err := s.requirementViews(r, requirements, false)
	if err != nil {
		log.Printf("handle requirement request: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	summaries := make([]requirementSummary, 0, len(views))
	for _, view := range views {
		var current *requirementVersionSummary
		if view.CurrentVersion != nil {
			current = &requirementVersionSummary{
				RequirementID: view.CurrentVersion.RequirementID,
				Version:       view.CurrentVersion.Version,
				Origin:        view.CurrentVersion.Origin,
				OriginTaskID:  view.CurrentVersion.OriginTaskID,
				Confirmed:     view.CurrentVersion.Confirmed,
				ConfirmedBy:   view.CurrentVersion.ConfirmedBy,
				ConfirmedAt:   view.CurrentVersion.ConfirmedAt,
				CreatedAt:     view.CurrentVersion.CreatedAt,

				Format:                view.CurrentVersion.Format,
				RelatedRequirementIDs: view.CurrentVersion.RelatedRequirementIDs,
			}
		}
		summaries = append(summaries, requirementSummary{
			Requirement:          view.Requirement,
			CurrentVersion:       current,
			PendingVersionCount:  len(view.PendingVersions),
			ServingTasks:         view.ServingTasks,
			Staleness:            view.Staleness,
			ConfirmationEligible: view.ConfirmationEligible,
		})
	}
	page.writeHeaders(w, total)
	writeJSON(w, http.StatusOK, summaries)
}

// refuseNamed answers status with the refusal's own text when err wraps target.
// Only the store writes that text, and it names the record or the rule.
func refuseNamed(target error, status int) storeRefusal {
	return func(err error) (int, string, bool) {
		return status, err.Error(), errors.Is(err, target) && !errors.Is(err, store.ErrBackendOperation)
	}
}

// refuseTyped is refuseNamed for a typed refusal.
func refuseTyped[T error](status int) storeRefusal {
	return func(err error) (int, string, bool) {
		var typed T
		return status, err.Error(), errors.As(err, &typed)
	}
}

// writeRecordReadFailure answers a failed read of the record a route addresses:
// a missing record is 404 with its name, and anything else is a store failure.
func writeRecordReadFailure(w http.ResponseWriter, r *http.Request, err error) {
	writeClassifiedStoreError(w, r, err, refuseNamed(store.ErrNotFound, http.StatusNotFound))
}

func (s *Server) getRequirement(w http.ResponseWriter, r *http.Request) {
	requirement, err := s.Store.GetRequirement(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeRecordReadFailure(w, r, err)
		return
	}
	views, err := s.requirementViews(r, []core.Requirement{requirement}, true)
	if err != nil {
		log.Printf("handle requirement request: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, requirementDetailWithSizeWarnings(views[0]))
}

// requirementDetailView is the GET /v1/requirements/{id} response. Each
// pending version carries the shared size measure's sentences, computed when
// the request is served and never stored (req-short-documents REQ-3; DEC-188).
// No other read of a requirement carries them.
type requirementDetailView struct {
	requirementView
	PendingVersions []requirementPendingVersion `json:"pending_versions"`
}

type requirementPendingVersion struct {
	core.RequirementVersion
	SizeWarnings []string `json:"size_warnings,omitempty"`
}

func requirementDetailWithSizeWarnings(view requirementView) requirementDetailView {
	detail := requirementDetailView{requirementView: view, PendingVersions: make([]requirementPendingVersion, 0, len(view.PendingVersions))}
	for _, version := range view.PendingVersions {
		item := requirementPendingVersion{RequirementVersion: version}
		if !version.Confirmed && !version.Retired {
			item.SizeWarnings = core.DocumentSizeWarnings(core.SizeKindRequirement, core.SizeContent{Markdown: version.Content, Statements: version.Statements})
		}
		detail.PendingVersions = append(detail.PendingVersions, item)
	}
	return detail
}

// writeCorpusPage answers one page of a document list that the store read: the
// paging headers with the count of the whole list, then the rows as an array.
// A failed read answers a generic 500 and no paging header (DEC-197).
func writeCorpusPage[T any](w http.ResponseWriter, r *http.Request, page listPage, rows []T, total int, err error) {
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	if rows == nil {
		rows = []T{}
	}
	page.writeHeaders(w, total)
	writeJSON(w, http.StatusOK, rows)
}

// sliceTokenAndCorpusPage cuts a token list, which has no default page, to the
// page the request names, and writes the paging headers with the full row
// count. Without limit it returns the rows unchanged, nil included, and writes
// no header (DEC-197 rule 4). Call it only after the store list succeeds. The
// document lists have a default page and read it from the store.
func sliceTokenAndCorpusPage[T any](w http.ResponseWriter, page listPage, rows []T) []T {
	if !page.Paged {
		return rows
	}
	page.writeHeaders(w, len(rows))
	if page.Offset >= len(rows) {
		return []T{}
	}
	tail := rows[page.Offset:]
	return tail[:min(page.Limit, len(tail))]
}

func (s *Server) listRequirementVersions(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	page, ok := readListPage(w, r, defaultHistoryPageLimit)
	if !ok {
		return
	}
	if _, err := s.Store.GetRequirement(r.Context(), id); err != nil {
		writeRecordReadFailure(w, r, err)
		return
	}
	versions, total, err := s.Store.ListRequirementVersionPage(r.Context(), id, page.query())
	writeCorpusPage(w, r, page, versions, total, err)
}

// resolveRequirementLocalID answers what a statement or criterion ID of one
// requirement names now, after a conversion too. An optional version reads that
// version alone.
func (s *Server) resolveRequirementLocalID(w http.ResponseWriter, r *http.Request) {
	version := 0
	if value := r.URL.Query().Get("version"); value != "" {
		var err error
		if version, err = strconv.Atoi(value); err != nil || version < 1 {
			http.Error(w, "requirement version must be a positive integer", http.StatusBadRequest)
			return
		}
	}
	resolution, err := store.ResolveRequirementLocalID(r.Context(), s.Store, chi.URLParam(r, "id"), chi.URLParam(r, "localID"), version)
	if err != nil {
		writeClassifiedStoreError(w, r, err,
			refuseNamed(store.ErrNotFound, http.StatusNotFound), refuseNamed(store.ErrRefusal, http.StatusBadRequest))
		return
	}
	writeJSON(w, http.StatusOK, resolution)
}

func (s *Server) acknowledgeRequirementStaleness(w http.ResponseWriter, r *http.Request) {
	requirementID, signalID := chi.URLParam(r, "id"), chi.URLParam(r, "signal")
	delivery, err := s.currentRequirementDelivery(r, requirementID, signalID, false)
	if err != nil {
		writeClassifiedStoreError(w, r, err,
			refuseNamed(store.ErrNotFound, http.StatusNotFound), refuseNamed(store.ErrRefusal, http.StatusConflict))
		return
	}
	acknowledgment, err := s.Store.AcknowledgeRequirementStaleness(r.Context(), core.RequirementStalenessAcknowledgment{
		RequirementID: requirementID, SignalID: signalID, DeliveryTaskID: delivery.TaskID,
		DeliveryEventID: delivery.DeliveryEventID, AcknowledgedThrough: delivery.At,
	})
	if err != nil {
		writeRequirementMutationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, acknowledgment)
}

func (s *Server) createRequirementStalenessFollowUp(w http.ResponseWriter, r *http.Request) {
	requirementID, signalID := chi.URLParam(r, "id"), chi.URLParam(r, "signal")
	delivery, err := s.currentRequirementDelivery(r, requirementID, signalID, true)
	if err != nil {
		writeClassifiedStoreError(w, r, err,
			refuseNamed(store.ErrNotFound, http.StatusNotFound), refuseNamed(store.ErrRefusal, http.StatusConflict))
		return
	}
	deliveryTask, err := s.Store.GetTask(r.Context(), delivery.TaskID)
	if err != nil {
		writeTaskReadFailure(w, r, err)
		return
	}
	comparison := "No served-version skew was recorded."
	if delivery.PinnedVersion > 0 || delivery.CurrentVersion > 0 {
		comparison = fmt.Sprintf("Served version: v%d; current at delivery: v%d.", delivery.PinnedVersion, delivery.CurrentVersion)
	}
	link := delivery.URL
	if link == "" {
		link = "No pull-request URL was recorded."
	}
	body := fmt.Sprintf("# Investigate requirement delivery-staleness signal\n\nRequirement: `%s`\nSignal: `%s`\nDelivery task: `%s`\nDelivery event: `%s` (%d) at %s\nDelivery link: %s\n\n## Firing condition\n\n- %s\n\n## Version context\n\n%s\n", requirementID, signalID, delivery.TaskID, delivery.EventKind, delivery.DeliveryEventID, delivery.At.UTC().Format(time.RFC3339Nano), link, strings.Join(delivery.Reasons, "\n- "), comparison)
	result, err := s.createTaskRecord(r.Context(), createTaskReq{
		Body: body, Repo: deliveryTask.Repo, BaseBranch: deliveryTask.BaseBranch,
		Source: "requirement-staleness", RequirementIDs: []string{requirementID},
	}, requirementStalenessIntakeKey(signalID), "requirement-staleness")
	if err != nil {
		writeTaskCreateError(w, r, err)
		return
	}
	status := http.StatusOK
	if result.Created {
		status = http.StatusCreated
	}
	s.writeRedactedTaskJSON(w, r, status, map[string]any{"task": result.Task, "created": result.Created})
}

func (s *Server) currentRequirementDelivery(r *http.Request, requirementID, signalID string, allowLinked bool) (requirementDelivery, error) {
	requirement, err := s.Store.GetRequirement(r.Context(), requirementID)
	if err != nil {
		return requirementDelivery{}, err
	}
	views, err := s.requirementViews(r, []core.Requirement{requirement}, true)
	if err != nil {
		return requirementDelivery{}, err
	}
	for _, delivery := range views[0].Staleness.Deliveries {
		if delivery.SignalID == signalID && (delivery.NeedsAttention || (allowLinked && delivery.FollowUp != nil)) {
			return delivery, nil
		}
	}
	return requirementDelivery{}, store.Refusef("staleness signal %s is no longer actionable", signalID)
}

type requirementMutation struct {
	ID              string                      `json:"id"`
	Title           string                      `json:"title"`
	Content         string                      `json:"content"`
	DerivedFrom     *core.RequirementDerivation `json:"derived_from,omitempty"`
	Origin          core.RequirementOrigin      `json:"origin"`
	OriginSessionID string                      `json:"origin_session_id"`
	OriginTaskID    string                      `json:"origin_task_id"`
	OriginDriftID   string                      `json:"origin_drift_id"`
	// ParentID is nil when the body states no parent_id, which keeps the
	// confirmed parent. An empty string makes the requirement a root.
	ParentID *string `json:"parent_id"`
	// An absent or null field keeps the confirmed value, and an empty list
	// clears the links. A sent target_version is ignored.
	core.RequirementMetadata
}

func validateOperatorRequirementMutation(input requirementMutation) error {
	if input.Origin != "" && input.Origin != core.RequirementOriginOperator {
		return fmt.Errorf("REST requirement proposals support only operator origin")
	}
	if strings.TrimSpace(input.OriginSessionID) != "" || strings.TrimSpace(input.OriginTaskID) != "" || strings.TrimSpace(input.OriginDriftID) != "" {
		return fmt.Errorf("REST requirement proposals cannot name an origin session, task, or drift")
	}
	return nil
}

func (s *Server) operatorRequirementVersion(r *http.Request, id string, input requirementMutation) (core.RequirementVersion, error) {
	if err := validateOperatorRequirementMutation(input); err != nil {
		return core.RequirementVersion{}, store.Refuse(err)
	}
	document, err := pipeline.ParseRequirementDocument(input.Content)
	if err != nil {
		return core.RequirementVersion{}, store.Refuse(err)
	}
	version := core.RequirementVersion{
		RequirementID: id, Content: document.Markdown, Statements: document.Statements,
		Origin: core.RequirementOriginOperator, DerivedFrom: input.DerivedFrom,
		RequirementMetadata: input.RequirementMetadata,
	}
	if input.ParentID != nil {
		version.ParentID, version.ParentIDSet = strings.TrimSpace(*input.ParentID), true
	}
	if input.DerivedFrom != nil {
		validator := s.Planning
		if validator == nil {
			validator = &planning.Service{Store: s.Store}
		}
		if err = validator.ValidateRequirementDerivation(r.Context(), input.DerivedFrom, document.Statements); err != nil {
			return core.RequirementVersion{}, err
		}
	}
	return version, nil
}

func (s *Server) createRequirement(w http.ResponseWriter, r *http.Request) {
	var input requirementMutation
	reader, err := boundedJSONReader(w, r, taskCreateBodyLimit)
	if err != nil {
		writeBodyTooLarge(w)
		return
	}
	if err := json.NewDecoder(reader).Decode(&input); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	id, title := strings.TrimSpace(input.ID), strings.TrimSpace(input.Title)
	if id == "" || title == "" {
		http.Error(w, "requirement id and title are required", http.StatusBadRequest)
		return
	}
	version, err := s.operatorRequirementVersion(r, id, input)
	if err != nil {
		writePlanningInputError(w, r, err)
		return
	}
	requirement, version, err := s.Store.CreateRequirement(r.Context(), core.Requirement{ID: id, Title: title}, version)
	if err != nil {
		writeRequirementMutationError(w, r, err)
		return
	}
	s.notifyProposal(r.Context(), func(workspace, actor string) (notifications.Event, bool) {
		return notifications.RequirementProposalEvent(workspace, requirement.Title, version, actor)
	})
	writeJSON(w, http.StatusCreated, map[string]any{"requirement": requirement, "version": version})
}

func (s *Server) proposeRequirementVersion(w http.ResponseWriter, r *http.Request) {
	var input requirementMutation
	reader, err := boundedJSONReader(w, r, taskCreateBodyLimit)
	if err != nil {
		writeBodyTooLarge(w)
		return
	}
	if err := json.NewDecoder(reader).Decode(&input); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	id := chi.URLParam(r, "id")
	requirement, err := s.Store.GetRequirement(r.Context(), id)
	if err != nil {
		writeRecordReadFailure(w, r, err)
		return
	}
	version, err := s.operatorRequirementVersion(r, id, input)
	if err != nil {
		writePlanningInputError(w, r, err)
		return
	}
	version, err = s.Store.ProposeRequirementVersion(r.Context(), version)
	if err != nil {
		var archived *store.RequirementArchivedError
		if errors.As(err, &archived) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "requirement_archived", "message": archived.Error()})
			return
		}
		// The store owns content coherence, high-water, and additive AC rules;
		// violations are safe, specific client errors rather than SQL details.
		writeRequirementMutationError(w, r, err)
		return
	}
	s.notifyProposal(r.Context(), func(workspace, actor string) (notifications.Event, bool) {
		title := requirement.Title
		// A proposal that reopens a dismissed draft can rename it.
		if requirement.DismissedDraft() {
			title, _ = core.ConfirmedDocumentTitle(requirement.Title, version.Content)
			if reopened, getErr := s.Store.GetRequirement(r.Context(), id); getErr == nil {
				title = reopened.Title
			}
		}
		return notifications.RequirementProposalEvent(workspace, title, version, actor)
	})
	writeJSON(w, http.StatusCreated, version)
}

// writeRequirementMutationError answers a refused requirement write by its
// type: a missing requirement or version is 404, a taken ID or slug is 409, and
// a rule the request broke is 400. Any other error is a store failure.
func writeRequirementMutationError(w http.ResponseWriter, r *http.Request, err error) {
	writeClassifiedStoreError(w, r, err,
		refuseNamed(store.ErrNotFound, http.StatusNotFound),
		refuseNamed(store.ErrRequirementSlugConflict, http.StatusConflict),
		refuseTyped[*store.RequirementExistsError](http.StatusConflict),
		refuseTyped[*store.RequirementArchivedError](http.StatusBadRequest),
		refuseNamed(store.ErrRefusal, http.StatusBadRequest),
	)
}

func (s *Server) confirmRequirementVersion(w http.ResponseWriter, r *http.Request) {
	var decodeErr error
	r, decodeErr = decodeDocumentDismissalNote(w, r)
	if decodeErr != nil {
		writeBodyDecodeError(w, decodeErr)
		return
	}
	version, err := strconv.Atoi(chi.URLParam(r, "version"))
	if err != nil || version < 1 {
		http.Error(w, "requirement version must be a positive integer", http.StatusBadRequest)
		return
	}
	var expected []int
	if value := r.Header.Get("If-Match"); value != "" {
		parsed, parseErr := parseRequirementIfMatch(value)
		if parseErr != nil || parsed > int64(^uint(0)>>1) {
			http.Error(w, "If-Match must contain a non-negative current requirement version", http.StatusBadRequest)
			return
		}
		expected = append(expected, int(parsed))
	}
	requirement, confirmed, err := s.Store.ConfirmRequirementVersion(
		r.Context(), chi.URLParam(r, "id"), version, expected...,
	)
	if err != nil {
		var archived *store.RequirementArchivedError
		if errors.As(err, &archived) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "requirement_archived", "message": archived.Error()})
			return
		}
		var superseded *store.RequirementVersionSuperseded
		if errors.As(err, &superseded) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error": "requirement_version_superseded", "message": superseded.Error(),
				"requirement_id":        superseded.RequirementID,
				"requested_version":     superseded.Requested,
				"current_version":       superseded.Current,
				"superseded_by_version": superseded.SupersededBy,
			})
			return
		}
		var conflict *store.RequirementVersionConflict
		if errors.As(err, &conflict) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error": "requirement_current_version_mismatch", "message": conflict.Error(),
				"requirement_id":    conflict.RequirementID,
				"requested_version": conflict.Requested,
				"current_version":   conflict.Current,
			})
			return
		}
		writeClassifiedStoreError(w, r, err,
			refuseNamed(store.ErrNotFound, http.StatusNotFound), refuseNamed(store.ErrRefusal, http.StatusConflict))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"requirement": requirement,
		"version":     confirmed,
	})
}

func (s *Server) archiveRequirement(w http.ResponseWriter, r *http.Request) {
	s.setRequirementArchiveState(w, r, true)
}

func (s *Server) restoreRequirement(w http.ResponseWriter, r *http.Request) {
	s.setRequirementArchiveState(w, r, false)
}

func (s *Server) setRequirementArchiveState(w http.ResponseWriter, r *http.Request, archived bool) {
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
		err = s.Store.ArchiveRequirement(r.Context(), id, actor, input.SupersededBy)
	} else {
		err = s.Store.RestoreRequirement(r.Context(), id, actor)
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
	document, err := s.Store.GetRequirement(r.Context(), id)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, document)
}

func (s *Server) dismissRequirementVersion(w http.ResponseWriter, r *http.Request) {
	var decodeErr error
	r, decodeErr = decodeDocumentDismissalNote(w, r)
	if decodeErr != nil {
		writeBodyDecodeError(w, decodeErr)
		return
	}
	version, err := strconv.Atoi(chi.URLParam(r, "version"))
	if err != nil || version < 1 {
		http.Error(w, "requirement version must be a positive integer", http.StatusBadRequest)
		return
	}
	requirement, dismissed, err := s.Store.DismissRequirementVersion(r.Context(), chi.URLParam(r, "id"), version)
	if err != nil {
		var conflict *store.RequirementVersionDismissalConflict
		if errors.As(err, &conflict) {
			code := "requirement_version_" + string(conflict.Reason)
			body := map[string]any{
				"error": code, "message": conflict.Error(), "requirement_id": conflict.RequirementID,
				"requested_version": conflict.Requested, "current_version": conflict.Current,
			}
			if conflict.SupersededBy > 0 {
				body["superseded_by_version"] = conflict.SupersededBy
			}
			writeJSON(w, http.StatusConflict, body)
			return
		}
		writeRequirementMutationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requirement": requirement, "version": dismissed})
}

func (s *Server) listCheckpointContextCandidates(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, err := s.Store.GetRequirement(r.Context(), id); err != nil {
		writeRecordReadFailure(w, r, err)
		return
	}
	candidates, err := s.Store.ListCheckpointContextCandidates(r.Context(), id)
	if err != nil {
		log.Printf("handle requirement request: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, candidates)
}

func parseRequirementIfMatch(value string) (int64, error) {
	value = strings.TrimSpace(value)
	value = strings.TrimPrefix(value, "W/")
	value = strings.Trim(value, "\"")
	version, err := strconv.ParseInt(value, 10, 64)
	if err != nil || version < 0 {
		return 0, fmt.Errorf("If-Match must contain a non-negative current requirement version")
	}
	return version, nil
}

func (s *Server) requirementViews(r *http.Request, requirements []core.Requirement, includeDetail bool) ([]requirementView, error) {
	sessions := []core.PlanningSession{}
	var err error
	if includeDetail {
		sessions, err = s.Store.ListPlanningSessions(r.Context())
		if err != nil {
			return nil, err
		}
	}
	workspace, _ := store.WorkspaceFromContext(r.Context())
	// Staleness is an authority decision, not prompt rendering. Keep enough
	// fixed delivery-chain depth even when operators tune agent context lower.
	deliveryBudget := core.LineageTraversalBudget{MaxDepth: 3, MaxNodes: 256, MaxLinks: 1024, Workspace: workspace}
	deliveryGraphs := make(map[string]core.LineageTraversal, len(requirements))
	displayServingByRequirement := make(map[string]map[string]bool, len(requirements))
	deliveryLineageByRequirement := map[string][]core.LineageLink{}
	if !includeDetail {
		requirementIDs := make([]string, 0, len(requirements))
		for _, requirement := range requirements {
			requirementIDs = append(requirementIDs, requirement.ID)
		}
		deliveryLineageByRequirement, err = s.Store.ListRequirementDeliveryLineageByRequirement(r.Context(), requirementIDs, deliveryBudget)
		if err != nil {
			return nil, err
		}
	}
	for _, requirement := range requirements {
		root := core.LineageNode{Type: core.LineageRequirement, ID: requirement.ID}
		deliveryLineage := deliveryLineageByRequirement[requirement.ID]
		if includeDetail {
			var deliveryErr error
			deliveryLineage, deliveryErr = s.Store.ListRequirementDeliveryLineage(r.Context(), requirement.ID, deliveryBudget)
			if deliveryErr != nil {
				return nil, deliveryErr
			}
		}
		deliveryGraph, deliveryErr := core.TraverseLineage(deliveryLineage, []core.LineageNode{root}, deliveryBudget)
		if deliveryErr != nil {
			return nil, deliveryErr
		}
		deliveryGraphs[root.ID] = deliveryGraph
		if includeDetail {
			displayServing, displayErr := s.requirementDisplayServingTaskIDs(r.Context(), root)
			if displayErr != nil {
				return nil, displayErr
			}
			displayServingByRequirement[root.ID] = displayServing
		}
	}
	artifacts := []core.Artifact{}
	if includeDetail {
		// The detail shows only artifacts attached to the requirement itself,
		// so it reads them by owner instead of through a lineage walk
		// (component-artifacts; component-lineage).
		requirementIDs := make([]string, 0, len(requirements))
		for _, requirement := range requirements {
			requirementIDs = append(requirementIDs, requirement.ID)
		}
		artifacts, err = s.Store.ListArtifactsForOwners(r.Context(), store.ArtifactOwners{RequirementIDs: requirementIDs})
		if err != nil {
			return nil, err
		}
	}
	servesLinks := []core.RequirementServesLink{}
	if includeDetail {
		servesLinks, err = s.Store.ListRequirementServes(r.Context())
		if err != nil {
			return nil, err
		}
	}
	linksByRequirement := make(map[string][]core.RequirementServesLink)
	for _, link := range servesLinks {
		linksByRequirement[link.RequirementID] = append(linksByRequirement[link.RequirementID], link)
	}
	eventsByTask := map[string][]core.Event{}
	// Staleness needs delivery/context events, not full blueprint activity.
	taskSet := map[string]bool{}
	// Active drift names a live requirement or a task reachable from one. An
	// archived requirement shows no drift, so it selects none.
	driftRequirementIDs := []string{}
	driftTaskSet := map[string]bool{}
	for _, requirement := range requirements {
		deliveryGraph := deliveryGraphs[requirement.ID]
		if !requirement.Archived {
			driftRequirementIDs = append(driftRequirementIDs, requirement.ID)
		}
		for taskID := range deliveryReachableTasks(deliveryGraph.Links, requirement.ID) {
			taskSet[taskID] = true
			if !requirement.Archived {
				driftTaskSet[taskID] = true
			}
		}
		for taskID := range directServingTaskIDs(deliveryGraph.Links, requirement.ID) {
			taskSet[taskID] = true
		}
	}
	taskIDs := make([]string, 0, len(taskSet))
	for taskID := range taskSet {
		taskIDs = append(taskIDs, taskID)
	}
	sort.Strings(taskIDs)
	activeDrift := []monitor.Drift{}
	if s.Monitor != nil {
		sort.Strings(driftRequirementIDs)
		unresolved, driftErr := s.Monitor.ListRequirementPageDrift(r.Context(), driftRequirementIDs, slices.Sorted(maps.Keys(driftTaskSet)))
		if driftErr != nil {
			return nil, fmt.Errorf("resolve requirement drift: %w", driftErr)
		}
		activeDrift = unresolved
	}
	eventsByTask, err = s.Store.ListRequirementDeliveryEventsForTasks(r.Context(), taskIDs)
	if err != nil {
		return nil, err
	}
	loadTaskEvents := func(taskID string) ([]core.Event, error) {
		return eventsByTask[taskID], nil
	}
	versionsByRequirement := map[string][]core.RequirementVersion{}
	requirementEventsByRequirement := map[string][]core.Event{}
	if !includeDetail {
		requirementIDs := make([]string, 0, len(requirements))
		// Each summary keeps the current version its listed row named, so a
		// confirmation after the row read cannot empty the listed current
		// content (component-document-corpus).
		selections := make([]store.DocumentVersionSelection, 0, len(requirements))
		for _, requirement := range requirements {
			requirementIDs = append(requirementIDs, requirement.ID)
			selections = append(selections, store.DocumentVersionSelection{ID: requirement.ID, CurrentVersion: requirement.CurrentVersion})
		}
		versionsByRequirement, err = s.Store.ListRequirementVersionSummaries(r.Context(), selections)
		if err != nil {
			return nil, err
		}
		requirementEventsByRequirement, err = s.Store.ListRequirementEventsForRequirements(r.Context(), requirementIDs)
		if err != nil {
			return nil, err
		}
	}
	// Both list and detail select only the task summaries they name.
	tasksByID := map[string]store.RequirementDetailTask{}
	plansByTask := map[string]store.PlanSummary{}
	if includeDetail {
		detailTaskIDs, linkedTaskIDs := requirementDetailTaskIDs(requirements, linksByRequirement, displayServingByRequirement, deliveryGraphs)
		tasksByID, err = s.Store.ListRequirementDetailTasks(r.Context(), detailTaskIDs)
		if err != nil {
			return nil, err
		}
		plansByTask, err = s.Store.ListLatestPlanSummaries(r.Context(), linkedTaskIDs)
		if err != nil {
			return nil, err
		}
	} else {
		tasksByID, err = s.Store.ListRequirementDetailTasks(r.Context(), taskIDs)
		if err != nil {
			return nil, err
		}
	}
	loadTask := func(taskID string) (store.RequirementDetailTask, error) {
		if task, ok := tasksByID[taskID]; ok {
			return task, nil
		}
		return store.RequirementDetailTask{}, fmt.Errorf("%w: task %s", store.ErrNotFound, taskID)
	}
	views := make([]requirementView, 0, len(requirements))
	for _, requirement := range requirements {
		versions := versionsByRequirement[requirement.ID]
		requirementEvents := requirementEventsByRequirement[requirement.ID]
		if includeDetail {
			var listErr error
			versions, listErr = s.Store.ListRequirementVersions(r.Context(), requirement.ID)
			if listErr != nil {
				return nil, listErr
			}
			requirementEvents, listErr = s.Store.ListRequirementEvents(r.Context(), requirement.ID)
			if listErr != nil {
				return nil, listErr
			}
		}
		view := requirementView{
			Requirement:       requirement,
			PendingVersions:   []core.RequirementVersion{},
			ServingBlueprints: []blueprintLineage{},
			ServingTasks:      []requirementTaskSummary{},
			RequirementLinks:  linksByRequirement[requirement.ID],
			PlanningSessions:  []core.PlanningSession{},
			Artifacts:         []core.Artifact{},
			Staleness:         requirementStaleness{Deliveries: []requirementDelivery{}, ActiveDrift: []monitor.Drift{}},
		}
		if view.RequirementLinks == nil {
			view.RequirementLinks = []core.RequirementServesLink{}
		}
		originSessionIDs := map[string]bool{}
		var confirmedAt time.Time
		for index := range versions {
			version := versions[index]
			if version.OriginSessionID != "" {
				originSessionIDs[version.OriginSessionID] = true
			}
			if version.Version == requirement.CurrentVersion && version.Confirmed {
				current := version
				view.CurrentVersion = &current
				confirmedAt = version.ConfirmedAt
			}
			if !version.Confirmed && !version.Retired {
				view.PendingVersions = append(view.PendingVersions, version)
			}
		}
		if len(view.PendingVersions) > 0 {
			latest := view.PendingVersions[len(view.PendingVersions)-1]
			view.ConfirmationEligible = core.ConfirmableRequirementVersion(latest) == nil
			view.MigratedSeed = requirement.CurrentVersion == 0 && len(versions) == 1 &&
				latest.Origin == core.RequirementOriginFeatureMigration
		}
		for _, artifact := range artifacts {
			if artifact.RequirementID == requirement.ID {
				view.Artifacts = append(view.Artifacts, artifact)
			}
		}
		for _, session := range sessions {
			if session.RequirementContextID != requirement.ID &&
				session.ProducedRequirementID != requirement.ID &&
				!originSessionIDs[session.ID] {
				continue
			}
			view.PlanningSessions = append(view.PlanningSessions, session)
		}
		for _, link := range view.RequirementLinks {
			if link.State != core.RequirementServesConfirmed {
				continue
			}
			task, getErr := loadTask(link.BlueprintTaskID)
			if getErr != nil {
				return nil, getErr
			}
			item := blueprintLineage{Task: requirementTaskSummaryOf(task)}
			if plan, exists := plansByTask[task.ID]; exists {
				item.Spec = &requirementPlanSummary{Version: plan.Version, Approved: plan.Approved}
			}
			view.ServingBlueprints = append(view.ServingBlueprints, item)
		}
		deliveryGraph := deliveryGraphs[requirement.ID]
		view.Staleness.PartialEvaluation = deliveryGraph.Truncated
		reachableTasks := deliveryReachableTasks(deliveryGraph.Links, requirement.ID)
		deliveryServingTaskIDs := directServingTaskIDs(deliveryGraph.Links, requirement.ID)
		servingTaskIDs := deliveryServingTaskIDs
		if includeDetail {
			servingTaskIDs = displayServingByRequirement[requirement.ID]
		}
		for taskID := range servingTaskIDs {
			task, getErr := loadTask(taskID)
			if getErr != nil {
				return nil, getErr
			}
			if !task.HasChildren {
				view.ServingTasks = append(view.ServingTasks, requirementTaskSummaryOf(task))
			}
		}
		sort.Slice(view.ServingTasks, func(i, j int) bool { return view.ServingTasks[i].ID < view.ServingTasks[j].ID })
		if includeDetail && len(view.ServingTasks) > requirementDetailServingTaskLimit {
			// The cut keeps the response shape: no marker is added, and
			// staleness.partial_evaluation keeps reporting delivery
			// truncation only.
			view.ServingTasks = view.ServingTasks[:requirementDetailServingTaskLimit]
		}
		effectiveBoundary := requirementAcknowledgedThrough(requirementEvents, confirmedAt)
		if requirement.Archived {
			effectiveBoundary = requirementDeliveryWatermark{}
		}
		if !effectiveBoundary.At.IsZero() && !view.Staleness.PartialEvaluation {
			for taskID := range reachableTasks {
				task, taskErr := loadTask(taskID)
				if taskErr != nil {
					return nil, taskErr
				}
				events, eventsErr := loadTaskEvents(taskID)
				if eventsErr != nil {
					return nil, eventsErr
				}
				for _, delivery := range classifyRequirementDeliveries(taskID, events, versions, requirement.ID, effectiveBoundary, deliveryServingTaskIDs[taskID]) {
					if delivery.Label == taskID && strings.TrimSpace(task.Title) != "" {
						delivery.Label = task.Title
					}
					view.Staleness.Deliveries = append(view.Staleness.Deliveries, delivery)
					view.Staleness.DeliveryAfterIntent = view.Staleness.DeliveryAfterIntent || delivery.NeedsAttention
				}
			}
			sort.Slice(view.Staleness.Deliveries, func(i, j int) bool {
				if view.Staleness.Deliveries[i].At.Equal(view.Staleness.Deliveries[j].At) {
					if view.Staleness.Deliveries[i].DeliveryEventID != view.Staleness.Deliveries[j].DeliveryEventID {
						return view.Staleness.Deliveries[i].DeliveryEventID > view.Staleness.Deliveries[j].DeliveryEventID
					}
					return view.Staleness.Deliveries[i].TaskID < view.Staleness.Deliveries[j].TaskID
				}
				return view.Staleness.Deliveries[i].At.After(view.Staleness.Deliveries[j].At)
			})
		}
		for _, drift := range activeDrift {
			if requirement.Archived {
				continue
			}
			if drift.RequirementID == requirement.ID || reachableTasks[drift.TaskID] {
				view.Staleness.ActiveDrift = append(view.Staleness.ActiveDrift, drift)
			}
		}
		views = append(views, view)
	}
	followUpKeys := []string{}
	for _, view := range views {
		for _, delivery := range view.Staleness.Deliveries {
			if delivery.NeedsAttention {
				followUpKeys = append(followUpKeys, requirementStalenessIntakeKey(delivery.SignalID))
			}
		}
	}
	followUps, err := s.Store.ListRequirementFollowUps(r.Context(), followUpKeys)
	if err != nil {
		return nil, err
	}
	for i := range views {
		views[i].Staleness.DeliveryAfterIntent = false
		for j := range views[i].Staleness.Deliveries {
			delivery := &views[i].Staleness.Deliveries[j]
			if delivery.NeedsAttention {
				if followUp, found := followUps[requirementStalenessIntakeKey(delivery.SignalID)]; found && requirementFollowUpOpen(followUp.State) {
					delivery.FollowUp = &requirementFollowUp{TaskID: followUp.ID, Title: followUp.Title, State: followUp.State}
					delivery.NeedsAttention = false
				}
			}
			views[i].Staleness.DeliveryAfterIntent = views[i].Staleness.DeliveryAfterIntent || delivery.NeedsAttention
		}
	}
	return views, nil
}

// requirementDetailServingTaskLimit caps the detail's serving_tasks list.
// The detail lists every eligible serving task in task-ID order and keeps
// the first 255. A requirement with more eligible tasks lists 255 of them.
const requirementDetailServingTaskLimit = 255

// requirementDetailServesReadLimit is the first bound of each direct serves
// read: the display cap plus one overflow probe.
const requirementDetailServesReadLimit = requirementDetailServingTaskLimit + 1

// requirementDisplayServingTaskIDs names the tasks the detail lists as
// serving the requirement: its direct requirement -serves-> task links and
// its legacy task -serves-> requirement links. Both are read directly, so
// blueprint nodes in the delivery graph cannot take their place. The links
// are for display only. They never enter the delivery graph, the delivery
// event batch, reachability, or classification (component-lineage;
// req-260811-228be6 REQ-1).
func (s *Server) requirementDisplayServingTaskIDs(ctx context.Context, root core.LineageNode) (map[string]bool, error) {
	taskIDs := map[string]bool{}
	for _, inbound := range []bool{false, true} {
		links, err := s.requirementServesTaskLinks(ctx, root, inbound)
		if err != nil {
			return nil, err
		}
		for taskID := range directServingTaskIDs(links, root.ID) {
			taskIDs[taskID] = true
		}
	}
	return taskIDs, nil
}

// requirementServesTaskLinks reads every serves link between the
// requirement and a task in one direction. The store returns a prefix in
// event-ID order, not task-ID order, so a full prefix can hide an eligible
// task or an earlier task ID. A read that fills its bound is therefore read
// again with a larger bound until the store returns fewer links than the
// bound (component-lineage).
func (s *Server) requirementServesTaskLinks(ctx context.Context, root core.LineageNode, inbound bool) ([]core.LineageLink, error) {
	for limit := requirementDetailServesReadLimit; ; limit *= 2 {
		links, err := s.Store.ListLineageKindLinks(ctx, core.LineageKindLinkQuery{
			Nodes: []core.LineageNode{root}, Kind: "serves", Inbound: inbound, FarType: core.LineageTask, Limit: limit,
		})
		if err != nil {
			return nil, err
		}
		if len(links) < limit {
			return links, nil
		}
		if limit > math.MaxInt32 {
			return nil, fmt.Errorf("requirement %s has more than %d serves links in one direction", root.ID, limit)
		}
	}
}

// requirementDetailTaskIDs names every task the detail reads: the tasks of
// confirmed requirement links, the tasks the detail lists as serving, and
// the delivery-reachable tasks. The second result names the confirmed-link
// tasks, whose latest plan the detail shows.
func requirementDetailTaskIDs(requirements []core.Requirement, links map[string][]core.RequirementServesLink, displayServing map[string]map[string]bool, deliveryGraphs map[string]core.LineageTraversal) ([]string, []string) {
	taskSet, linkedSet := map[string]bool{}, map[string]bool{}
	for _, requirement := range requirements {
		for _, link := range links[requirement.ID] {
			if link.State == core.RequirementServesConfirmed {
				taskSet[link.BlueprintTaskID], linkedSet[link.BlueprintTaskID] = true, true
			}
		}
		for taskID := range displayServing[requirement.ID] {
			taskSet[taskID] = true
		}
		for taskID := range deliveryReachableTasks(deliveryGraphs[requirement.ID].Links, requirement.ID) {
			taskSet[taskID] = true
		}
	}
	return sortedIDs(taskSet), sortedIDs(linkedSet)
}

func sortedIDs(set map[string]bool) []string {
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func directServingTaskIDs(links []core.LineageLink, requirementID string) map[string]bool {
	tasks := map[string]bool{}
	for _, link := range links {
		if link.Kind != "serves" {
			continue
		}
		if link.SrcType == core.LineageRequirement && link.SrcID == requirementID && link.DstType == core.LineageTask {
			tasks[link.DstID] = true
		}
		if link.DstType == core.LineageRequirement && link.DstID == requirementID && link.SrcType == core.LineageTask {
			tasks[link.SrcID] = true
		}
	}
	return tasks
}

// deliveryReachableTasks finds the delivery candidates that classification
// evaluates. It walks delivery edges at task level, so it follows `serves`
// straight onto the task the requirement is attached to (change 3) as well as
// the historical blueprint chain that predates it, which stays readable as
// record. Planning-session and dependency hops remain excluded: they cannot
// import unrelated merges.
func deliveryReachableTasks(links []core.LineageLink, requirementID string) map[string]bool {
	reachable := map[core.LineageNode]bool{{Type: core.LineageRequirement, ID: requirementID}: true}
	tasks := map[string]bool{}
	changed := true
	for changed {
		changed = false
		for _, link := range links {
			src := core.LineageNode{Type: link.SrcType, ID: link.SrcID}
			dst := core.LineageNode{Type: link.DstType, ID: link.DstID}
			if !reachable[src] {
				continue
			}
			allowed := (link.Kind == "serves" && link.SrcType == core.LineageRequirement &&
				(link.DstType == core.LineageTask || link.DstType == core.LineageBlueprint)) ||
				(link.Kind == "versions" && link.SrcType == core.LineageBlueprint && link.DstType == core.LineageBlueprintVersion) ||
				(link.Kind == "materializes" && link.SrcType == core.LineageBlueprintVersion && link.DstType == core.LineageTask)
			if !allowed || reachable[dst] {
				continue
			}
			reachable[dst] = true
			changed = true
			if dst.Type == core.LineageBlueprint || dst.Type == core.LineageTask {
				tasks[dst.ID] = true
			}
		}
	}
	return tasks
}

func classifyRequirementDeliveries(taskID string, events []core.Event, versions []core.RequirementVersion, requirementID string, after requirementDeliveryWatermark, directlyServing bool) []requirementDelivery {
	deliveries := []requirementDelivery{}
	for _, event := range events {
		if (event.Kind != "merge.confirmed" && event.Kind != "merge.reconciled") || !deliveryAfterWatermark(event, after) {
			continue
		}
		currentVersion := confirmedRequirementVersionAt(versions, event.At)
		pinnedVersion := taskRequirementVersionAt(events, versions, requirementID, event)
		reasons := []string{}
		// A directly serving delivery whose planned version cannot be
		// recovered is an incomplete evaluation. It stays neutral delivery
		// activity and raises no staleness signal from any condition
		// (req-260811-228be6 AC-1.1, AC-1.2, AC-1.4).
		incomplete := directlyServing && currentVersion > 0 && pinnedVersion == 0
		if !incomplete {
			if pinnedVersion > 0 && currentVersion > pinnedVersion {
				reasons = append(reasons, fmt.Sprintf("planned against v%d; v%d was current at merge", pinnedVersion, currentVersion))
			}
			if event.Kind == "merge.reconciled" && !reconciledMergeHasFactoryReview(events, event) {
				reasons = append(reasons, "merged outside factory review")
			}
			if !directlyServing {
				reasons = append(reasons, "delivered through related work without serving this requirement")
			}
		}
		var payload struct {
			URL string `json:"url"`
		}
		_ = json.Unmarshal(event.Payload, &payload)
		signalMaterial := fmt.Sprintf("%s\x00%s\x00%d\x00%d\x00%d\x00%s", requirementID, taskID, event.ID, pinnedVersion, currentVersion, strings.Join(reasons, "\x00"))
		signalID := fmt.Sprintf("%x", sha256.Sum256([]byte(signalMaterial)))
		deliveries = append(deliveries, requirementDelivery{
			SignalID: signalID, TaskID: taskID, DeliveryEventID: event.ID, EventKind: event.Kind,
			Label: deliveryLabel(event), URL: payload.URL, At: event.At,
			PinnedVersion: pinnedVersion, CurrentVersion: currentVersion,
			NeedsAttention: len(reasons) > 0, Reasons: reasons,
		})
	}
	return deliveries
}

func reconciledMergeHasFactoryReview(events []core.Event, delivery core.Event) bool {
	var merge struct {
		HeadSHA                string `json:"head_sha"`
		ReviewedHeadSHA        string `json:"reviewed_head_sha"`
		ApprovedHeadSHA        string `json:"approved_head_sha"`
		FactoryReviewValidated *bool  `json:"factory_review_validated"`
	}
	if json.Unmarshal(delivery.Payload, &merge) != nil {
		return false
	}
	reviewHead := merge.ApprovedHeadSHA
	if reviewHead == "" {
		reviewHead = merge.ReviewedHeadSHA
	}
	if merge.FactoryReviewValidated != nil {
		return *merge.FactoryReviewValidated && reviewHead != "" && merge.HeadSHA != "" && strings.EqualFold(reviewHead, merge.HeadSHA)
	}

	// Historical reconciliation events predate explicit provenance. Only an
	// aggregate round proves that the whole configured panel accepted one head;
	// an isolated per-seat decision is ambiguous and stays actionable.
	for i := len(events) - 1; i >= 0; i-- {
		event := events[i]
		if event.Kind != "review.round_completed" || !eventBeforeDelivery(event, delivery) {
			continue
		}
		var round struct {
			Verdict         string `json:"verdict"`
			ApprovedHeadSHA string `json:"approved_head_sha"`
			Reviews         []struct {
				Verdict           string `json:"verdict"`
				ReviewedCommitSHA string `json:"reviewed_commit_sha"`
			} `json:"reviews"`
		}
		if json.Unmarshal(event.Payload, &round) != nil || round.Verdict != "approve" {
			return false
		}
		head := round.ApprovedHeadSHA
		if head == "" && len(round.Reviews) > 0 {
			head = round.Reviews[0].ReviewedCommitSHA
			for _, review := range round.Reviews {
				if review.Verdict != "approve" || review.ReviewedCommitSHA == "" || !strings.EqualFold(head, review.ReviewedCommitSHA) {
					return false
				}
			}
		}
		return head != "" && merge.HeadSHA != "" && strings.EqualFold(head, merge.HeadSHA)
	}
	return false
}

func eventBeforeDelivery(event, delivery core.Event) bool {
	return event.At.Before(delivery.At) || (event.At.Equal(delivery.At) && event.ID < delivery.ID)
}

func requirementAcknowledgedThrough(events []core.Event, confirmedAt time.Time) requirementDeliveryWatermark {
	boundary := requirementDeliveryWatermark{At: confirmedAt}
	for _, event := range events {
		if event.Kind != "requirement.staleness_acknowledged" {
			continue
		}
		var payload struct {
			AcknowledgedThrough time.Time `json:"acknowledged_through"`
			DeliveryEventID     int64     `json:"delivery_event_id"`
		}
		if json.Unmarshal(event.Payload, &payload) != nil {
			continue
		}
		candidate := requirementDeliveryWatermark{At: payload.AcknowledgedThrough, EventID: payload.DeliveryEventID}
		if watermarkAfter(candidate, boundary) {
			boundary = candidate
		}
	}
	return boundary
}

func deliveryAfterWatermark(event core.Event, watermark requirementDeliveryWatermark) bool {
	return event.At.After(watermark.At) || (event.At.Equal(watermark.At) && event.ID > watermark.EventID)
}

func watermarkAfter(candidate, boundary requirementDeliveryWatermark) bool {
	return candidate.At.After(boundary.At) || (candidate.At.Equal(boundary.At) && candidate.EventID > boundary.EventID)
}

func requirementStalenessIntakeKey(signalID string) string {
	return "requirement-staleness:" + signalID
}

func requirementFollowUpOpen(state core.TaskState) bool {
	return state != core.TaskMerged && state != core.TaskClosed
}

func confirmedRequirementVersionAt(versions []core.RequirementVersion, at time.Time) int {
	current := 0
	var confirmedAt time.Time
	for _, version := range versions {
		if !version.Confirmed || version.ConfirmedAt.IsZero() || version.ConfirmedAt.After(at) {
			continue
		}
		if confirmedAt.IsZero() || version.ConfirmedAt.After(confirmedAt) || (version.ConfirmedAt.Equal(confirmedAt) && version.Version > current) {
			current, confirmedAt = version.Version, version.ConfirmedAt
		}
	}
	return current
}

func taskRequirementVersionAt(events []core.Event, versions []core.RequirementVersion, requirementID string, delivery core.Event) int {
	active, pinned := false, 0
	for _, event := range events {
		// Event ID is the append-only ordering tie-breaker when durable events
		// share a stored timestamp (REQ-5; component-document-corpus).
		if event.At.After(delivery.At) || (event.At.Equal(delivery.At) && delivery.ID > 0 && event.ID > delivery.ID) {
			continue
		}
		var payload struct {
			ID          string `json:"id"`
			Version     int    `json:"version"`
			Unconfirmed bool   `json:"unconfirmed"`
		}
		if json.Unmarshal(event.Payload, &payload) != nil || payload.ID != requirementID {
			continue
		}
		switch event.Kind {
		case store.TaskContextRequirementAdded:
			if payload.Unconfirmed {
				active, pinned = false, 0
				continue
			}
			active, pinned = true, payload.Version
			if pinned == 0 {
				pinned = confirmedRequirementVersionAt(versions, event.At)
			}
		case store.TaskContextRequirementActive:
			active, pinned = true, payload.Version
			if pinned == 0 {
				pinned = confirmedRequirementVersionAt(versions, event.At)
			}
		case store.TaskContextRequirementRemoved:
			active, pinned = false, 0
		}
	}
	if !active {
		return 0
	}
	return pinned
}

func deliveryLabel(event core.Event) string {
	var payload map[string]any
	_ = json.Unmarshal(event.Payload, &payload)
	for _, key := range []string{"title", "task_title"} {
		if value, ok := payload[key].(string); ok && strings.TrimSpace(value) != "" {
			return value
		}
	}
	if event.TaskID != "" {
		return event.TaskID
	}
	return "a serving delivery"
}

func annotateBackfilledEvents(events []core.Event) []core.Event {
	annotated := make([]core.Event, len(events))
	copy(annotated, events)
	for index := range annotated {
		event := &annotated[index]
		if event.ActorID != "migration-050" || (event.Kind != "requirement.created" && event.Kind != "requirement.version_proposed") {
			continue
		}
		var payload map[string]any
		if json.Unmarshal(event.Payload, &payload) == nil {
			payload["backfilled"] = true
			event.Payload = core.JSONPayload(payload)
		}
	}
	return annotated
}
