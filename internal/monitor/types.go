// Package monitor implements the Phase 5.6 repository observer. It turns
// external GitHub signals into ordinary task intake requests; it never owns a
// pipeline stage, worker claim, review, merge, or deployment capability.
package monitor

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
)

type SignalKind string

const (
	PostMergeFailure SignalKind = "post_merge_failure"
	DirectPush       SignalKind = "direct_push"
	ExternalPRMerge  SignalKind = "external_pr_merge"
	LineagedMerge    SignalKind = "lineaged_merge"
	Revert           SignalKind = "revert"
)

func (k SignalKind) Valid() bool {
	switch k {
	case PostMergeFailure, DirectPush, ExternalPRMerge, LineagedMerge, Revert:
		return true
	default:
		return false
	}
}

func (k SignalKind) Drift() bool {
	return k == DirectPush || k == ExternalPRMerge || k == LineagedMerge || k == Revert
}

type Observation struct {
	WorkspaceID       string            `json:"workspace_id"`
	Repository        string            `json:"repository"`
	Kind              SignalKind        `json:"kind"`
	OccurrenceID      string            `json:"occurrence_id"`
	SourceURL         string            `json:"source_url"`
	CommitSHA         string            `json:"commit_sha,omitempty"`
	PullRequestNumber int               `json:"pull_request_number,omitempty"`
	CheckRunID        string            `json:"check_run_id,omitempty"`
	Attempt           int               `json:"attempt,omitempty"`
	RecoveryObserved  bool              `json:"recovery_observed,omitempty"`
	RequirementID     string            `json:"requirement_id,omitempty"`
	ChangedPaths      []string          `json:"changed_paths,omitempty"`
	CausalEventID     int64             `json:"causal_event_id,omitempty"`
	ObservedAt        time.Time         `json:"observed_at"`
	Context           map[string]string `json:"context,omitempty"`
	Hints             *HintContext      `json:"hints,omitempty"`
}

func (o *Observation) Normalize(workspace string, now time.Time) error {
	o.WorkspaceID = strings.TrimSpace(o.WorkspaceID)
	o.Repository = strings.TrimSpace(o.Repository)
	o.OccurrenceID = strings.TrimSpace(o.OccurrenceID)
	o.SourceURL = strings.TrimSpace(o.SourceURL)
	o.CommitSHA = strings.TrimSpace(o.CommitSHA)
	o.CheckRunID = strings.TrimSpace(o.CheckRunID)
	o.RequirementID = strings.TrimSpace(o.RequirementID)
	paths := make([]string, 0, len(o.ChangedPaths))
	for _, changed := range o.ChangedPaths {
		changed = strings.TrimPrefix(strings.TrimSpace(strings.ReplaceAll(changed, "\\", "/")), "./")
		if changed == "" || strings.HasPrefix(changed, "/") || changed == ".." || strings.HasPrefix(changed, "../") || strings.Contains(changed, "/../") {
			return fmt.Errorf("changed path %q must be repository-relative", changed)
		}
		paths = append(paths, changed)
	}
	sort.Strings(paths)
	o.ChangedPaths = compactStrings(paths)
	if o.WorkspaceID == "" {
		o.WorkspaceID = workspace
	}
	if o.WorkspaceID == "" || o.WorkspaceID != workspace {
		return errors.New("observation workspace must match the immutable workspace context")
	}
	if o.RecoveryObserved && o.Kind != PostMergeFailure {
		return errors.New("recovery_observed is only valid for post_merge_failure")
	}
	if o.Repository == "" || !o.Kind.Valid() || o.OccurrenceID == "" || o.SourceURL == "" {
		return errors.New("repository, supported kind, occurrence_id, and source_url are required")
	}
	parsedSource, err := url.Parse(o.SourceURL)
	if err != nil || (parsedSource.Scheme != "https" && parsedSource.Scheme != "http") || parsedSource.Host == "" || parsedSource.User != nil {
		return errors.New("source_url must be an absolute HTTP(S) URL without embedded credentials")
	}
	redactor := redact.New(nil)
	if clean, _ := redactor.Redact(o.SourceURL); clean != o.SourceURL {
		return errors.New("source_url contains credential-shaped data")
	}
	for key, value := range o.Context {
		lowerKey := strings.ToLower(key)
		if strings.Contains(lowerKey, "token") || strings.Contains(lowerKey, "secret") ||
			strings.Contains(lowerKey, "password") || strings.Contains(lowerKey, "api_key") {
			return fmt.Errorf("context key %q may contain credentials", key)
		}
		clean, _ := redactor.Redact(value)
		o.Context[key] = clean
	}
	if len(o.OccurrenceID) > 200 {
		return errors.New("occurrence_id must be at most 200 characters")
	}
	if o.ObservedAt.IsZero() {
		o.ObservedAt = now.UTC()
	}
	return nil
}

func (o Observation) Identity() string {
	return string(o.Kind) + ":" + o.Repository + ":" + o.OccurrenceID
}

// IntakeKey preserves occurrence-level idempotency. Reuse across distinct
// occurrences is derived separately from the open task for the repository and
// signal class.
func (o Observation) IntakeKey() string {
	return "monitor:" + o.Identity()
}

func (k SignalKind) ReusesOpenTask() bool {
	return k == PostMergeFailure || k == DirectPush || k == ExternalPRMerge
}

type ObservationRecord struct {
	Observation
	TaskID             string    `json:"task_id,omitempty"`
	TaskOutcome        string    `json:"task_outcome,omitempty"`
	State              string    `json:"state"`
	DeduplicatedCount  int       `json:"deduplicated_count"`
	ForgeErrorCategory string    `json:"forge_error_category,omitempty"`
	LastError          string    `json:"last_error,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

type Drift struct {
	ID                  string     `json:"id"`
	WorkspaceID         string     `json:"workspace_id"`
	Repository          string     `json:"repository"`
	Kind                SignalKind `json:"kind"`
	SourceURL           string     `json:"source_url"`
	CommitSHA           string     `json:"commit_sha,omitempty"`
	RequirementID       string     `json:"requirement_id,omitempty"`
	SystemDesignID      string     `json:"system_design_id,omitempty"`
	SystemDesignVersion int        `json:"system_design_version,omitempty"`
	CausalEventID       int64      `json:"causal_event_id,omitempty"`
	MatchingPaths       []string   `json:"matching_paths,omitempty"`
	TaskID              string     `json:"task_id"`
	DetectedAt          time.Time  `json:"detected_at"`
	ResolvedAt          time.Time  `json:"resolved_at,omitzero"`
	Outcome             string     `json:"outcome,omitempty"`
}

// Observation context fields a source sets beside the changed paths.
const (
	// ContextPathsIncomplete says the changed paths don't name every file the
	// commit changed. Its value is PathsFileLimit or PathsInvalidFilename
	// (component-monitor-drift invariant 13).
	ContextPathsIncomplete = "paths_incomplete"
	PathsFileLimit         = "file_limit"
	PathsInvalidFilename   = "invalid_filename"
	// ContextHintsSkipped names why the commit was processed without its
	// repository hints (component-monitor-drift invariant 14).
	ContextHintsSkipped = "hints_skipped"
	// ContextRecoveryTask names the post-merge task that was open when a
	// recovery observation was first recorded. Its absence means none was open.
	// The first pass stores it with the row, so a later pass can tell a link
	// still owed from nothing to link (component-monitor-drift invariant 17).
	ContextRecoveryTask = "recovery_task_id"
)

// OutcomeRecoveryObserved is the task outcome of a recovery observation's link,
// and EventRecoveryObserved the kind of its task event and its activity row
// (component-monitor-drift invariant 17).
const (
	OutcomeRecoveryObserved = "recovery_observed"
	EventRecoveryObserved   = "monitor.recovery_observed"
)

// RepositoryStatus is one repository's row of monitor status
// (req-delivery-and-forge AC-4.5; component-monitor-drift invariant 15).
type RepositoryStatus struct {
	Repository         string    `json:"repository"`
	LastSuccessfulAt   time.Time `json:"last_successful_observation,omitzero"`
	CurrentError       string    `json:"current_error,omitempty"`
	ForgeErrorCategory string    `json:"forge_error_category,omitempty"`
	BackoffUntil       time.Time `json:"backoff_until,omitzero"`
}

type Status struct {
	WorkspaceID string `json:"workspace_id"`
	Enabled     bool   `json:"enabled"`
	// The four fields below summarize Repositories: the oldest successful
	// observation, and the first non-empty error with its category and backoff.
	LastSuccessfulAt   time.Time           `json:"last_successful_observation,omitzero"`
	CurrentError       string              `json:"current_error,omitempty"`
	ForgeErrorCategory string              `json:"forge_error_category,omitempty"`
	BackoffUntil       time.Time           `json:"backoff_until,omitzero"`
	Repositories       []RepositoryStatus  `json:"repositories"`
	Observations       []ObservationRecord `json:"observations"`
	// ObservationsTotal and ActivityTotal count every observation and
	// activity row of the workspace. Only a paged read sets them, so a nil
	// total tells a reader that the response is a full read or comes from an
	// older server, and a set zero is a served zero (component-monitor-drift;
	// DEC-105(4)).
	ObservationsTotal *int          `json:"observations_total,omitempty"`
	Drift             []Drift       `json:"drift"`
	DriftCount        int           `json:"drift_count"`
	OldestDriftAge    time.Duration `json:"oldest_drift_age"`
	Activity          []Activity    `json:"activity"`
	ActivityTotal     *int          `json:"activity_total,omitempty"`
}

// Status page bounds. They match the shared REST page parameters
// (component-http-api invariant 19), and the HTTP route refuses a value
// outside them before any store read.
const (
	MaxStatusPageLimit  = 200
	MaxStatusPageOffset = 2147483647
)

// StatusPageQuery is one page of the observation and activity histories and of
// the open drift of a status read. The same limit and offset apply to each
// list on its own. Observations are newest first by created_at and then
// identity bytes, and activity by at and then id, both descending. Drift is
// oldest first by detected_at and then id. The drift count, the oldest age,
// and the repository rows are outside the page (component-monitor-drift;
// DEC-197).
type StatusPageQuery struct {
	Limit  int
	Offset int
}

// Validate refuses a page outside the status page bounds.
func (q StatusPageQuery) Validate() error {
	if q.Limit < 1 || q.Limit > MaxStatusPageLimit {
		return fmt.Errorf("monitor status page limit must be between 1 and %d", MaxStatusPageLimit)
	}
	if q.Offset < 0 || q.Offset > MaxStatusPageOffset {
		return fmt.Errorf("monitor status page offset must be between 0 and %d", MaxStatusPageOffset)
	}
	return nil
}

// NewerObservation reports whether a sorts before b in the newest-first page
// order: later created_at first, then the greater identity by bytes.
func NewerObservation(a, b ObservationRecord) bool {
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.After(b.CreatedAt)
	}
	return a.Identity() > b.Identity()
}

// NewerActivity reports whether a sorts before b in the newest-first page
// order: later at first, then the greater numeric id.
func NewerActivity(a, b Activity) bool {
	if !a.At.Equal(b.At) {
		return a.At.After(b.At)
	}
	return a.ID > b.ID
}

// SetHistoryTotals records the two served totals of a paged read.
func (s *Status) SetHistoryTotals(observations, activity int) {
	s.ObservationsTotal, s.ActivityTotal = &observations, &activity
}

// SetRepositories stores the repository rows in name order and derives the
// top-level summary from them, so one summary rule serves every backend.
func (s *Status) SetRepositories(rows []RepositoryStatus) {
	s.Repositories = slices.Clone(rows)
	if s.Repositories == nil {
		s.Repositories = []RepositoryStatus{}
	}
	sort.Slice(s.Repositories, func(i, j int) bool { return s.Repositories[i].Repository < s.Repositories[j].Repository })
	s.LastSuccessfulAt, s.CurrentError, s.ForgeErrorCategory, s.BackoffUntil = time.Time{}, "", "", time.Time{}
	for _, row := range s.Repositories {
		if !row.LastSuccessfulAt.IsZero() && (s.LastSuccessfulAt.IsZero() || row.LastSuccessfulAt.Before(s.LastSuccessfulAt)) {
			s.LastSuccessfulAt = row.LastSuccessfulAt
		}
		if s.CurrentError == "" && row.CurrentError != "" {
			s.CurrentError, s.ForgeErrorCategory, s.BackoffUntil = row.CurrentError, row.ForgeErrorCategory, row.BackoffUntil
		}
	}
}

type Activity struct {
	ID          int64          `json:"id"`
	WorkspaceID string         `json:"workspace_id"`
	Kind        string         `json:"kind"`
	Payload     map[string]any `json:"payload"`
	At          time.Time      `json:"at"`
}

type ProposalSuppression struct {
	EventID int64
	Status  string
}

type SystemDesignMergeJudgment struct {
	CausalEventValid bool
	Proposal         ProposalSuppression
	AttachedVersion  int
	Judged           bool
}

type TaskRequest struct {
	Body               string
	Repository         string
	Source             string
	IntakeKey          string
	ReuseExistingByKey bool
	Hints              *HintContext
}

type IntakeResult struct {
	Task    core.Task
	Created bool
}

// MergeState is the monitor's view of whether an observed default-branch
// commit is a recorded Conveyor merge, an in-flight merge, or neither
// (component-monitor-drift; req-260811-228be6).
type MergeState int

const (
	MergeNone MergeState = iota
	MergeInFlight
	MergeRecorded
)

// DecideMergeState prefers a recorded Conveyor merge over an in-flight
// request. Deferral requires both the commit and the merge.requested
// event to be younger than MergeDeferralBound, so a future-dated commit
// cannot hide behind a stuck request (component-monitor-drift; 261013-9f494b).
func DecideMergeState(recordedTaskID, inFlightTaskID string, committedAt, requestAt, now time.Time, bound time.Duration) (MergeState, string) {
	if recordedTaskID != "" {
		return MergeRecorded, recordedTaskID
	}
	if inFlightTaskID != "" && bound > 0 && now.Sub(committedAt) < bound && now.Sub(requestAt) < bound {
		return MergeInFlight, inFlightTaskID
	}
	return MergeNone, ""
}

type Store interface {
	RequirementExists(context.Context, string) (bool, error)
	Observe(context.Context, Observation) (ObservationRecord, bool, error)
	LinkTask(context.Context, string, string, string) (ObservationRecord, error)
	// LinkRecoveryTask links a recovery observation to its task with
	// OutcomeRecoveryObserved and writes the EventRecoveryObserved task event
	// and activity row in one transaction, so all three commit or none does
	// (component-persistence invariant 5). An observation that already links
	// that task writes nothing, and one linking another task is refused.
	LinkRecoveryTask(ctx context.Context, identity, taskID string, taskPayload, activityPayload map[string]any) (ObservationRecord, error)
	RecordDrift(context.Context, Drift) (Drift, bool, error)
	ResolveDrift(context.Context, string, string, string) (Drift, error)
	// MonitorStatus is the full read: every observation and activity row,
	// oldest first, with no totals. MonitorStatusPage is its bounded form. It
	// reads one StatusPageQuery page of each history, newest first, with both
	// workspace totals, and the same repository rows and unresolved drift.
	// Neither falls back to the other on an error.
	MonitorStatus(context.Context, bool, time.Time) (Status, error)
	MonitorStatusPage(ctx context.Context, enabled bool, now time.Time, page StatusPageQuery) (Status, error)
	ListUnresolvedDrift(context.Context) ([]Drift, error)
	// ListRequirementPageDrift reads the unresolved drift that names one of
	// the requirements or one of the tasks, each record once, in
	// ListUnresolvedDrift order. An empty set selects nothing, so two empty
	// sets read no row (component-monitor-drift).
	ListRequirementPageDrift(ctx context.Context, requirementIDs, taskIDs []string) ([]Drift, error)
	// RecordMonitorSuccess and RecordMonitorFailure write one repository's
	// status row and leave every other repository's untouched
	// (req-delivery-and-forge AC-4.5).
	RecordMonitorSuccess(ctx context.Context, repository string, at time.Time) error
	RecordMonitorFailure(ctx context.Context, repository, category, detail string, backoffUntil time.Time) error
	// MonitorTip reads the repository's last-processed tip, empty when it has
	// none (component-monitor-drift invariant 4).
	MonitorTip(ctx context.Context, repository string) (string, error)
	// AdvanceMonitorTip moves the tip from expected to next and reports whether
	// it did. A stored value other than expected changes nothing, so a slower
	// concurrent pass can't move the tip backward. An empty expected means no
	// stored tip.
	AdvanceMonitorTip(ctx context.Context, repository, expected, next string) (bool, error)
	AuditTask(context.Context, string, string, map[string]any) error
	AuditMonitor(context.Context, string, map[string]any) error
	WithMonitorSignalClassLock(context.Context, string, SignalKind, func(context.Context) error) error
	FindOpenMonitorTask(context.Context, string, SignalKind) (string, bool, error)
	// MonitorMergeCommitState classifies an observed commit against recorded
	// and in-flight merges in this workspace. Only merge.confirmed or
	// merge.reconciled whose payload.repository equals the observed GitHub
	// slug and whose merge_commit_sha matches is MergeRecorded; head_sha
	// and stale approvals are not evidence (AC-4.3; DEC-39).
	MonitorMergeCommitState(ctx context.Context, repository, commitSHA string, committedAt, now time.Time, bound time.Duration) (MergeState, string, error)
	ListSystemDesigns(context.Context, bool) ([]core.SystemDesign, error)
	GetSystemDesignVersion(context.Context, string, int) (core.SystemDesignVersion, error)
	// ResolveCausalSystemDesignMerge atomically resolves the delivering task's
	// same-task proposal and merge-time pinned design attachment. When requested,
	// a design the task held gets one retry-safe merge_judged event, whether or
	// not the task also proposed a version of it. The commit is the PR head SHA
	// recorded in merge.confirmed, not the landed squash or merge-commit SHA.
	ResolveCausalSystemDesignMerge(context.Context, string, string, string, int64, string, []string, bool) (SystemDesignMergeJudgment, error)
}

var (
	ErrUnknownRequirementID    = errors.New("unknown monitor requirement_id")
	ErrRequirementIDMissing    = errors.New("monitor requirement_id is missing")
	ErrRequirementIDInvalid    = errors.New("monitor requirement_id is invalid")
	ErrRequirementIDNotAllowed = errors.New("monitor requirement_id is only allowed for requirements_amended")
	// ErrRepositoryRequired refuses a status or tip write that names no repository.
	ErrRepositoryRequired = errors.New("monitor repository is required")
	// ErrTipRequired refuses a tip advance to an empty value.
	ErrTipRequired = errors.New("monitor tip is required")
)

type Service struct {
	Store            Store
	Intake           func(context.Context, TaskRequest) (IntakeResult, error)
	WorkspaceID      string
	Enabled          bool
	Repositories     map[string]struct{}
	Now              func() time.Time
	ResolveScope     func(context.Context) (workspace string, enabled bool, repositories map[string]struct{}, err error)
	RedactionSecrets redact.SecretSource
	// NotifyDrift receives each drift record that RecordDrift stored fresh,
	// after that write returns (component-operator-notifications
	// invariants 13 and 14). A repeated observation of a stored drift is
	// not fresh and notifies nobody. Nil notifies nobody.
	NotifyDrift func(ctx context.Context, drift Drift)
}

// notifyDrift calls the drift hook for a fresh record. The record is already
// committed, so the hook runs with a context that keeps the request's values
// but not its cancellation: a client that disconnects after the write does
// not drop the notification.
func (s *Service) notifyDrift(ctx context.Context, drift Drift) {
	if s.NotifyDrift != nil {
		s.NotifyDrift(context.WithoutCancel(ctx), drift)
	}
}

// Status is the full status read: both histories in full, oldest first.
func (s *Service) Status(ctx context.Context) (Status, error) {
	return s.status(ctx, s.Store.MonitorStatus)
}

// StatusPage is the bounded status read that GET /v1/monitor serves: one page
// of each history, newest first, with their totals, and one page of the open
// drift, oldest first, with its whole count and oldest age
// (component-monitor-drift; DEC-197).
func (s *Service) StatusPage(ctx context.Context, page StatusPageQuery) (Status, error) {
	if err := page.Validate(); err != nil {
		return Status{}, err
	}
	return s.status(ctx, func(ctx context.Context, enabled bool, now time.Time) (Status, error) {
		return s.Store.MonitorStatusPage(ctx, enabled, now, page)
	})
}

// status applies the service clock and the configured scope to one store read.
func (s *Service) status(ctx context.Context, read func(context.Context, bool, time.Time) (Status, error)) (Status, error) {
	now := time.Now().UTC()
	if s.Now != nil {
		now = s.Now().UTC()
	}
	enabled, repositories := s.Enabled, s.Repositories
	if s.ResolveScope != nil {
		_, resolved, scope, err := s.ResolveScope(ctx)
		if err != nil {
			return Status{}, err
		}
		enabled, repositories = resolved, scope
	}
	status, err := read(ctx, enabled, now)
	if err != nil {
		// A failed read returns no part of a status.
		return Status{}, err
	}
	if !enabled || len(repositories) == 0 {
		return status, nil
	}
	// No pass reads a repository outside the monitor's scope, so nothing would
	// ever clear its row's error from the summary.
	status.SetRepositories(slices.DeleteFunc(status.Repositories, func(row RepositoryStatus) bool {
		_, monitored := repositories[row.Repository]
		return !monitored
	}))
	return status, nil
}

// ListUnresolvedDrift reads the document attention signal without loading monitor history.
func (s *Service) ListUnresolvedDrift(ctx context.Context) ([]Drift, error) {
	if s.ResolveScope != nil {
		if _, _, _, err := s.ResolveScope(ctx); err != nil {
			return nil, err
		}
	}
	return s.Store.ListUnresolvedDrift(ctx)
}

// ListRequirementPageDrift reads the unresolved drift of the requirements on
// one page and of the tasks reachable from them. It resolves the scope first,
// as ListUnresolvedDrift does.
func (s *Service) ListRequirementPageDrift(ctx context.Context, requirementIDs, taskIDs []string) ([]Drift, error) {
	if s.ResolveScope != nil {
		if _, _, _, err := s.ResolveScope(ctx); err != nil {
			return nil, err
		}
	}
	return s.Store.ListRequirementPageDrift(ctx, requirementIDs, taskIDs)
}

func (s *Service) Resolve(ctx context.Context, id, outcome, requirementID string) (Drift, error) {
	if s.Store == nil {
		return Drift{}, errors.New("monitor storage is unavailable")
	}
	drift, err := s.Store.ResolveDrift(ctx, strings.TrimSpace(id), strings.TrimSpace(outcome), strings.TrimSpace(requirementID))
	// requirements_amended proposes the requirement revision and leaves the
	// drift open; confirming that exact version closes it (DEC-46;
	// req-delivery-and-forge AC-4.2, AC-4.3). Only a closed record is audited
	// as reconciled.
	if err == nil && !drift.ResolvedAt.IsZero() {
		_ = s.Store.AuditMonitor(ctx, "monitor.drift_reconciled", map[string]any{
			"drift_id": drift.ID, "task_id": drift.TaskID, "outcome": drift.Outcome, "requirement_id": drift.RequirementID,
		})
	}
	return drift, err
}

// ProcessDesignMerge records a Conveyor-owned merge observation and evaluates
// only system-design drift. The delivery already has a durable task, so this
// path must not create a second intake task.
func (s *Service) ProcessDesignMerge(ctx context.Context, observation Observation, deliveryTaskID string) (ObservationRecord, error) {
	workspace, enabled, repositories := s.WorkspaceID, s.Enabled, s.Repositories
	if s.ResolveScope != nil {
		var err error
		workspace, enabled, repositories, err = s.ResolveScope(ctx)
		if err != nil {
			return ObservationRecord{}, err
		}
	}
	if !enabled {
		return ObservationRecord{}, errors.New("monitor is disabled for this workspace")
	}
	if s.Store == nil || strings.TrimSpace(deliveryTaskID) == "" {
		return ObservationRecord{}, errors.New("monitor storage and delivery task are required")
	}
	now := time.Now().UTC()
	if s.Now != nil {
		now = s.Now().UTC()
	}
	if err := observation.Normalize(workspace, now); err != nil {
		return ObservationRecord{}, err
	}
	if _, ok := repositories[observation.Repository]; !ok {
		return ObservationRecord{}, fmt.Errorf("repository %q is outside configured monitor scope", observation.Repository)
	}
	record, fresh, err := s.Store.Observe(ctx, observation)
	if err != nil {
		return ObservationRecord{}, err
	}
	_ = s.Store.AuditMonitor(ctx, "system_design.drift_evaluated", map[string]any{
		"identity": observation.Identity(), "delivery_task_id": deliveryTaskID, "causal_event_id": observation.CausalEventID,
		"repository": observation.Repository, "changed_paths": observation.ChangedPaths, "fresh": fresh,
	})
	if err = s.recordSystemDesignDrift(ctx, observation, deliveryTaskID); err != nil {
		return ObservationRecord{}, err
	}
	return record, nil
}

// ObservationRefusalReason says why Process refused an observation.
type ObservationRefusalReason string

const (
	// ObservationInvalid is an observation with input the sender can correct.
	ObservationInvalid ObservationRefusalReason = "invalid"
	// ObservationOutsideScope names a repository the monitor does not watch.
	ObservationOutsideScope ObservationRefusalReason = "outside_scope"
	// ObservationDisabled means that the workspace's monitor is off.
	ObservationDisabled ObservationRefusalReason = "disabled"
)

// ObservationRefusal is a refusal that Process decided before it stored
// anything. Its type tells a caller that the text is safe to show and that the
// store did not fail.
type ObservationRefusal struct {
	Reason ObservationRefusalReason
	cause  error
}

func (e *ObservationRefusal) Error() string { return e.cause.Error() }

func (e *ObservationRefusal) Unwrap() error { return e.cause }

func refuseObservation(reason ObservationRefusalReason, cause error) error {
	return &ObservationRefusal{Reason: reason, cause: cause}
}

// Process records one observation. Status success belongs to the pass that
// read and processed everything, so it is Poller.Poll's to record and never
// one observation's (component-monitor-drift invariant 15;
// req-delivery-and-forge AC-4.5).
func (s *Service) Process(ctx context.Context, observation Observation) (ObservationRecord, error) {
	workspace, enabled, repositories := s.WorkspaceID, s.Enabled, s.Repositories
	if s.ResolveScope != nil {
		var err error
		workspace, enabled, repositories, err = s.ResolveScope(ctx)
		if err != nil {
			return ObservationRecord{}, err
		}
	}
	if !enabled {
		return ObservationRecord{}, refuseObservation(ObservationDisabled, errors.New("monitor is disabled for this workspace"))
	}
	if s.Store == nil || s.Intake == nil {
		return ObservationRecord{}, errors.New("monitor storage or normal task intake is unavailable")
	}
	now := time.Now().UTC()
	if s.Now != nil {
		now = s.Now().UTC()
	}
	if err := observation.Normalize(workspace, now); err != nil {
		return ObservationRecord{}, refuseObservation(ObservationInvalid, err)
	}
	if _, ok := repositories[observation.Repository]; !ok {
		return ObservationRecord{}, refuseObservation(ObservationOutsideScope, fmt.Errorf("repository %q is outside configured monitor scope", observation.Repository))
	}
	if observation.RequirementID != "" {
		exists, err := s.Store.RequirementExists(ctx, observation.RequirementID)
		if err != nil {
			return ObservationRecord{}, err
		}
		if !exists {
			return ObservationRecord{}, fmt.Errorf("%w: %s", ErrUnknownRequirementID, observation.RequirementID)
		}
	}
	if observation.RecoveryObserved {
		return s.processRecovery(ctx, observation)
	}
	record, fresh, err := s.Store.Observe(ctx, observation)
	if err != nil {
		return ObservationRecord{}, err
	}
	_ = s.Store.AuditMonitor(ctx, "monitor.observed", map[string]any{
		"identity": observation.Identity(), "repository": observation.Repository,
		"kind": observation.Kind, "source_url": observation.SourceURL, "fresh": fresh,
	})
	if record.TaskID != "" {
		_ = s.Store.AuditMonitor(ctx, "monitor.deduplicated", map[string]any{
			"identity": observation.Identity(), "task_id": record.TaskID,
			"deduplicated_count": record.DeduplicatedCount,
		})
		_ = s.Store.AuditTask(ctx, record.TaskID, "monitor.observation_deduplicated", map[string]any{
			"identity": observation.Identity(), "occurrence_id": observation.OccurrenceID,
			"deduplicated_count": record.DeduplicatedCount,
		})
		if observation.Kind.Drift() {
			// A repeat retries a drift write that failed after the link, from
			// the stored first observation so the record is the one that write
			// would have made. The write is idempotent and never reopens a
			// resolved record, and this path files no task
			// (req-delivery-and-forge AC-4.10).
			if err = s.recordRepositoryDrift(ctx, record.Observation, record.TaskID); err != nil {
				return ObservationRecord{}, err
			}
			if err = s.recordSystemDesignDrift(ctx, observation, record.TaskID); err != nil {
				return ObservationRecord{}, err
			}
		}
		return record, nil
	}
	body := taskBody(observation)
	request := TaskRequest{
		Body: body, Repository: observation.Repository,
		Source: "monitor:" + string(observation.Kind), IntakeKey: observation.IntakeKey(),
		ReuseExistingByKey: observation.Kind.ReusesOpenTask(), Hints: observation.Hints,
	}
	var result IntakeResult
	reusedOpenTask := false
	createOrReuse := func(lockedCtx context.Context) error {
		if observation.Kind.ReusesOpenTask() {
			if taskID, found, findErr := s.Store.FindOpenMonitorTask(lockedCtx, observation.Repository, observation.Kind); findErr != nil {
				return findErr
			} else if found {
				result.Task.ID = taskID
				reusedOpenTask = true
				return nil
			}
		}
		result, err = s.Intake(lockedCtx, request)
		return err
	}
	if observation.Kind.ReusesOpenTask() {
		err = s.Store.WithMonitorSignalClassLock(ctx, observation.Repository, observation.Kind, createOrReuse)
	} else {
		err = createOrReuse(ctx)
	}
	if err != nil {
		return ObservationRecord{}, err
	}
	outcome := "reused"
	if result.Created {
		outcome = "created"
	}
	record, err = s.Store.LinkTask(ctx, observation.Identity(), result.Task.ID, outcome)
	if err != nil {
		return ObservationRecord{}, err
	}
	_ = s.Store.AuditMonitor(ctx, "monitor.task_"+outcome, map[string]any{
		"identity": observation.Identity(), "task_id": result.Task.ID,
		"repository": observation.Repository,
	})
	if reusedOpenTask {
		_ = s.Store.AuditTask(ctx, result.Task.ID, "monitor.task_reused", map[string]any{
			"workspace_id": observation.WorkspaceID, "repository": observation.Repository,
			"source": request.Source, "intake_key": request.IntakeKey,
		})
	}
	observedPayload := map[string]any{
		"identity": observation.Identity(), "kind": observation.Kind,
		"repository": observation.Repository, "source_url": observation.SourceURL,
		"commit_sha": observation.CommitSHA, "check_run_id": observation.CheckRunID,
		"attempt": observation.Attempt, "occurrence_id": observation.OccurrenceID,
	}
	// A reused task's body was written for an earlier occurrence, so its events
	// are where this occurrence states that its path list is incomplete.
	if incomplete := observation.Context[ContextPathsIncomplete]; incomplete != "" {
		observedPayload[ContextPathsIncomplete] = incomplete
	}
	_ = s.Store.AuditTask(ctx, result.Task.ID, "monitor.observed", observedPayload)
	if observation.Kind.ReusesOpenTask() && fresh {
		_ = s.Store.AuditTask(ctx, result.Task.ID, "monitor.occurrence_observed", map[string]any{
			"identity": observation.Identity(), "kind": observation.Kind,
			"repository": observation.Repository, "source_url": observation.SourceURL,
			"commit_sha": observation.CommitSHA, "check_run_id": observation.CheckRunID,
			"attempt": observation.Attempt, "occurrence_id": observation.OccurrenceID,
		})
	}
	_ = s.Store.AuditTask(ctx, result.Task.ID, "monitor.classified", map[string]any{
		"identity": observation.Identity(), "classification": observation.Kind,
		"drift": observation.Kind.Drift(),
	})
	if reason := observation.Context[ContextHintsSkipped]; reason != "" {
		_ = s.Store.AuditTask(ctx, result.Task.ID, "repository_hints.skipped", map[string]any{
			"path": hintsPath, "revision": observation.CommitSHA, "reason": reason,
		})
	}
	if observation.Kind.Drift() {
		if err = s.recordRepositoryDrift(ctx, observation, result.Task.ID); err != nil {
			return ObservationRecord{}, err
		}
		if err = s.recordSystemDesignDrift(ctx, observation, result.Task.ID); err != nil {
			return ObservationRecord{}, err
		}
	}
	return record, nil
}

// recordRepositoryDrift records the observation's repository drift under its
// identity and audits only the write that created the record, so a retry adds
// no second audit (component-monitor-drift invariants 3 and 20).
// processRecovery annotates the post-merge task that was open when the recovery
// was first observed, and changes no task state (component-monitor-drift
// invariant 17). The tip can hold at the commit, so the same observation can
// arrive on many passes (invariant 4).
//
// The class lock makes finding the open task and recording the row one decision
// against failure intake. The first pass stores that task on the row, and every
// later pass reads the stored value instead of what is open now. A row with no
// stored task therefore never annotates a task opened after it, because that
// recovery predates the failure. Observations recorded before the field existed
// read the same way, so none is backfilled. A row with a stored task and no link
// owes the link until it commits or the task ends.
//
// LinkRecoveryTask commits the link and both events together. A process that
// dies or a write that fails before that commit leaves the row unlinked for a
// later pass, and one that commits leaves nothing for a later pass to do.
func (s *Service) processRecovery(ctx context.Context, observation Observation) (ObservationRecord, error) {
	identity := observation.Identity()
	var record ObservationRecord
	err := s.Store.WithMonitorSignalClassLock(ctx, observation.Repository, PostMergeFailure, func(lockedCtx context.Context) error {
		openTask, _, err := s.Store.FindOpenMonitorTask(lockedCtx, observation.Repository, PostMergeFailure)
		if err != nil {
			return err
		}
		var fresh bool
		record, fresh, err = s.Store.Observe(lockedCtx, withRecoveryTask(observation, openTask))
		if err != nil {
			return err
		}
		_ = s.Store.AuditMonitor(lockedCtx, "monitor.observed", map[string]any{
			"identity": identity, "repository": observation.Repository,
			"kind": observation.Kind, "source_url": observation.SourceURL, "fresh": fresh,
		})
		// FindOpenMonitorTask answers the oldest open task, and the stored task
		// was that when recorded, so a different answer means the stored task
		// has ended and is no longer the open post-merge task to annotate.
		target := record.Context[ContextRecoveryTask]
		if record.TaskID != "" || target == "" || target != openTask {
			return nil
		}
		record, err = s.Store.LinkRecoveryTask(lockedCtx, identity, target, map[string]any{
			"identity": identity, "repository": observation.Repository,
			"commit_sha": observation.CommitSHA, "source_url": observation.SourceURL,
		}, map[string]any{
			"identity": identity, "task_id": target, "repository": observation.Repository,
		})
		return err
	})
	if err != nil {
		return ObservationRecord{}, err
	}
	return record, nil
}

// withRecoveryTask returns the observation with its context naming only the
// given task, which also discards a value a submitted observation supplied.
func withRecoveryTask(observation Observation, taskID string) Observation {
	recorded := make(map[string]string, len(observation.Context)+1)
	for key, value := range observation.Context {
		recorded[key] = value
	}
	delete(recorded, ContextRecoveryTask)
	if taskID != "" {
		recorded[ContextRecoveryTask] = taskID
	}
	observation.Context = recorded
	return observation
}

func (s *Service) recordRepositoryDrift(ctx context.Context, observation Observation, taskID string) error {
	drift := Drift{
		ID: observation.Identity(), WorkspaceID: observation.WorkspaceID,
		Repository: observation.Repository, Kind: observation.Kind,
		SourceURL: observation.SourceURL, CommitSHA: observation.CommitSHA,
		RequirementID: observation.RequirementID, TaskID: taskID,
		DetectedAt: observation.ObservedAt,
	}
	stored, fresh, err := s.Store.RecordDrift(ctx, drift)
	if err != nil {
		return err
	}
	if !fresh {
		return nil
	}
	if stored.ID != "" {
		drift = stored
	}
	defer s.notifyDrift(ctx, drift)
	_ = s.Store.AuditMonitor(ctx, "monitor.drift_detected", map[string]any{
		"drift_id": observation.Identity(), "task_id": taskID,
		"commit_sha": observation.CommitSHA,
	})
	_ = s.Store.AuditTask(ctx, taskID, "monitor.drift_detected", map[string]any{
		"drift_id": observation.Identity(), "commit_sha": observation.CommitSHA,
		"requirement_id": observation.RequirementID,
	})
	return nil
}

func (s *Service) recordSystemDesignDrift(ctx context.Context, observation Observation, taskID string) error {
	fileLimit := observation.Context[ContextPathsIncomplete] == PathsFileLimit
	if len(observation.ChangedPaths) == 0 && !fileLimit {
		return nil
	}
	documents, err := s.Store.ListSystemDesigns(ctx, false)
	if err != nil {
		return err
	}
	designs := make([]core.GovernanceDesignContext, 0, len(documents))
	for _, document := range documents {
		if document.CurrentVersion == 0 {
			continue
		}
		version, getErr := s.Store.GetSystemDesignVersion(ctx, document.ID, document.CurrentVersion)
		if getErr != nil {
			return getErr
		}
		designs = append(designs, core.GovernanceDesignContext{ID: document.ID, Title: document.Title, Category: document.Category, Version: version.Version, Content: version.Content, Governs: version.Governs})
	}
	matches := core.ResolveGovernedDesigns(designs, observation.Repository, observation.ChangedPaths)
	if fileLimit {
		matches = withRepositoryGovernors(matches, designs, observation.Repository)
	}
	handoff := observation.Kind == LineagedMerge
	for _, match := range matches {
		design := match.Design
		id := "design:" + design.ID + ":" + observation.Identity()
		judgment, judgmentErr := s.Store.ResolveCausalSystemDesignMerge(ctx, design.ID, observation.Repository, observation.CommitSHA, observation.CausalEventID, id, match.MatchingPaths, handoff)
		if judgmentErr != nil {
			return judgmentErr
		}
		if handoff {
			// In a hand-off only a judgment of a design the task held spares
			// the drift. A proposal does not, so it cannot hide a change to a
			// design the task never held.
			if judgment.CausalEventValid && judgment.AttachedVersion > 0 && judgment.Judged {
				continue
			}
		} else if judgment.Proposal.EventID != 0 {
			continue
		}
		causalEventID := int64(0)
		if judgment.CausalEventValid {
			causalEventID = observation.CausalEventID
		}
		drift := Drift{ID: id, WorkspaceID: observation.WorkspaceID, Repository: observation.Repository, Kind: observation.Kind, SourceURL: observation.SourceURL, CommitSHA: observation.CommitSHA, SystemDesignID: design.ID, SystemDesignVersion: design.Version, CausalEventID: causalEventID, MatchingPaths: match.MatchingPaths, TaskID: taskID, DetectedAt: observation.ObservedAt}
		stored, fresh, recordErr := s.Store.RecordDrift(ctx, drift)
		if recordErr != nil {
			return recordErr
		}
		if fresh {
			_ = s.Store.AuditMonitor(ctx, "system_design.drift_detected", map[string]any{"drift_id": id, "document_id": design.ID, "version": design.Version, "causal_event_id": causalEventID, "matching_paths": match.MatchingPaths})
			if stored.ID != "" {
				drift = stored
			}
			s.notifyDrift(ctx, drift)
		}
	}
	return nil
}

// withRepositoryGovernors adds every design that governs a path in repository
// and no listed path. A list cut off at the file limit can't rule one out, and
// each added match records no matching path because none matched
// (component-monitor-drift invariant 23).
func withRepositoryGovernors(matches []core.GovernedDesignMatch, designs []core.GovernanceDesignContext, repository string) []core.GovernedDesignMatch {
	matched := make(map[string]struct{}, len(matches))
	for _, match := range matches {
		matched[match.Design.ID] = struct{}{}
	}
	for _, design := range designs {
		if _, found := matched[design.ID]; found {
			continue
		}
		if slices.ContainsFunc(design.Governs, func(scope core.GovernedScope) bool {
			return scope.Repository == repository && len(scope.Paths) > 0
		}) {
			matches = append(matches, core.GovernedDesignMatch{Design: design, MatchingPaths: []string{}})
		}
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].Design.ID < matches[j].Design.ID })
	return matches
}

func compactStrings(values []string) []string {
	if len(values) < 2 {
		return values
	}
	out := values[:1]
	for _, value := range values[1:] {
		if value != out[len(out)-1] {
			out = append(out, value)
		}
	}
	return out
}

func taskBody(o Observation) string {
	purpose := "Investigate and repair the post-merge failure through Conveyor's normal pipeline."
	if o.Kind.Drift() {
		purpose = "Reconcile this out-of-pipeline repository change against the confirmed documents, and surface any requirement or code conflict for an operator decision. Do not rewrite approved requirements."
	}
	body := fmt.Sprintf("Monitor signal: %s\nRepository: %s\nOccurrence: %s\nSource: %s\nCommit: %s\n\n%s",
		o.Kind, o.Repository, o.OccurrenceID, o.SourceURL, o.CommitSHA, purpose)
	if failedChecks := strings.TrimSpace(o.Context["failed_check_runs"]); failedChecks != "" {
		body += "\n\nFailed checks:\n" + failedChecks
	}
	switch o.Context[ContextPathsIncomplete] {
	case PathsFileLimit:
		body += "\n\nChanged paths: GitHub's comparison stops at 300 files, so the recorded list of changed paths is cut off and omits files this commit changed."
	case PathsInvalidFilename:
		body += "\n\nChanged paths: the recorded list of changed paths leaves out at least one file whose name is not a clean repository-relative path."
	}
	if o.Hints != nil {
		body += "\n\n" + o.Hints.AdvisoryText()
	}
	return body
}
