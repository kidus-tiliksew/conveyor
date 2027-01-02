// Wire types mirroring internal/core/types.go and the httpapi payloads
// Keep field names in lockstep with the Go JSON tags.

import type { GroupKey } from './contracts'

export type TaskState =
  | 'claiming'
  | 'queued'
  | 'running'
  | 'awaiting_human'
  | 'approved'
  | 'merged'
  | 'closed'
  | 'parked'

export type Stage = 'triage' | 'spec' | 'implement' | 'review' | 'verify' | 'risk' | 'gate' | 'merge' | 'monitor'

// Verification is independently queried. Full evidence never enters ActivityItem.
export interface VerificationMetadata {
  id: string
  context_id: string
  run_id: string
  state: string
  at: string
  metadata: Record<string, string>
}
export interface VerificationPage {
  items: VerificationMetadata[]
  next_cursor?: string
}
export type VerificationCollection =
  | 'contexts'
  | 'attempts'
  | 'evidence'
  | 'assertions'
  | 'selections'
  | 'obligations'
  | 'operations'
  | 'publications'
export interface VerificationSummary {
  head_sha: string
  current_context_id: string
  contexts: VerificationPage
  overview: Partial<Record<VerificationCollection, VerificationPage>>
  // Left out when no relevant environment has a preview link.
  environment_previews?: EnvironmentPreview[]
}
export interface VerificationEvidence {
  Digest: string
  Envelope: {
    id: string
    type: string
    context_id: string
    run_id: string
    submitted_by: string
    captured_at: string
    captured_by: { identity: string; attribution: string }
    payload: unknown
    artifacts: Array<{ artifact_id: string; sha256: string; media_type: string }> | null
  }
}
export interface VerificationObservation {
  context_id: string
  run_id: string
  idempotency_key: string
  fact: string
  supporting: Array<{ evidence_id: string }>
}
// A verification subject: one kit exercise or one ordinary obligation
// (component-verification-service). Field names mirror core.VerificationSubject.
export interface VerificationSubjectRef {
  kind: 'kit' | 'ordinary'
  kit_id?: string
  kit_version?: string
  content_digest?: string
  exercise_id?: string
  obligation_id?: string
  contract_digest?: string
}
export interface VerificationAssessment {
  context_ids: string[]
  run_ids: string[]
  evidence_ids: string[]
  actor?: string
}

export type JobState = 'pending' | 'running' | 'done' | 'failed'

export type EscalationLevel = 'L0' | 'L1' | 'L2' | 'L3'

export interface GitHubLifecycle {
  task_id: string
  repository: string
  spec_version: number
  source: string
  source_issue_number?: number
  issue_number?: number
  issue_url?: string
  outcome?: 'created' | 'reused'
  state: 'queued' | 'retrying' | 'published' | 'failed'
  create_state: 'not_started' | 'reconciling' | 'confirmed'
  create_attempts: number
  reconcile_misses: number
  attempts: number
  last_error?: string
  created_at: string
  updated_at: string
}

export interface TaskRestartInput {
  reason: string
  note?: string
  request_id: string
}

export interface TaskRestartResult {
  task: Task
  successor: Task
  created: boolean
  dropped_context?: Array<{ kind: string; id: string; reason: string }>
}

export interface PullRequestClose {
  state: string
  url?: string | null
  number?: number | null
  last_error?: string | null
  forge_error_category?: string | null
  outcome?: string | null
}

export interface Task {
  supersedes?: string | null
  superseded_by?: string | null
  intake_operator_direction?: string | null
  pull_request_close?: PullRequestClose | null
  pull_request_close_state?: string | null
  id: string
  workspace: string
  source: string
  title: string
  body: string
  class: string
  level: EscalationLevel | ''
  // Legacy historical record; no task carries an execution reservation (DEC-125(3)).
  mode?: string
  assignee?: TaskAssignee
  // The task's plan state, read as served and never inferred
  // (component-plan-state invariant 1; component-web-task-surfaces invariant 57).
  plan_state: PlanState
  merge_approval: boolean
  policy_version: number
  policy_contract?: TaskPolicyContract
  reviewed_head_sha?: string
  approved_head_sha?: string
  approval_stale?: boolean
  refresh_baseline_sha?: string
  refresh_head_sha?: string
  refresh_review_scope?: 'delta' | 'full' | 'none'
  repo: string
  base_branch: string
  branch: string
  state: TaskState
  next_stage?: Stage
  recovery_stage?: Stage
  parent_task_id?: string
  origin_spec_version?: number
  origin_sub_id?: string
  dependencies?: TaskRelation[]
  blocking_task_ids?: string[]
  children?: TaskRelation[]
  context?: TaskContext
  github?: GitHubLifecycle
  // The crate the task belongs to, with its current name (component-crates,
  // Public surfaces). Absent when the task is in no crate.
  crate?: TaskCrate | null
  created_at: string
}

export interface TaskCrate {
  id: string
  name: string
}

// A crate row from `GET /v1/crates` (component-crates, Public surfaces). The
// counts and `shipped` are the server's (invariant 9); the page never
// recomputes them.
export interface Crate {
  id: string
  name: string
  target_date: string | null
  // Member task pull requests target this branch (req-crates AC-7.4).
  branch: string | null
  state: 'open' | 'closed'
  shipped: boolean
  created_by: string
  created_at: string
  closed_at: string | null
  open_task_count: number
  merged_task_count: number
  total_task_count: number
  // The task that decides `shipped` when it is set (req-crates AC-5.2).
  consolidation_task_id?: string | null
}

// The part of a stored briefing that GET /v1/crates serves: its headline and
// its generation time (component-crates, Public surfaces).
export interface CrateBriefingSummary {
  headline: string
  generated_at: string
}

// One GET /v1/crates row: the crate row plus `briefing`, null when the crate
// has no stored briefing. Only the crates list reads it (invariants 14 and 17).
export interface CrateListRow extends Crate {
  briefing: CrateBriefingSummary | null
}

// One declared or undeclared requirement on the crate read, with the number
// of member tasks that carry it (invariant 11).
export interface CrateRequirement {
  id: string
  title: string
  task_count: number
}

export interface CratePullRequest {
  number?: number
  url?: string
  repository?: string
}

// One member task on the crate read (req-crates AC-5.3). `next_action` comes
// from the projection `GET /v1/tasks` uses and is printed verbatim.
export interface CrateTask {
  id: string
  title: string
  state: TaskState
  branch: string
  pull_request: CratePullRequest | null
  next_action: NextActionCompact
  // The environments where a merged member is live, [] when it is live
  // nowhere. A member that is not merged has no live_in
  // (component-production-feedback, Public surfaces).
  live_in?: string[]
}

export interface CrateDetail extends Crate {
  requirements: CrateRequirement[]
  undeclared_requirements: CrateRequirement[]
  tasks: CrateTask[]
  // One line per relevant environment, [] when none is relevant
  // (component-production-feedback invariant 18; req-production-feedback
  // AC-3.4).
  environments?: CrateEnvironmentLine[]
  // True when a merged member's status is left out because an answer is not
  // stored yet (component-production-feedback invariant 20).
  environments_pending?: boolean
  // The preview links of the environments that are relevant to a member task,
  // in any state. Left out when there is none.
  environment_previews?: EnvironmentPreview[]
  // The crate's unrevoked reply link, or null. The read never holds the
  // link's value (component-reply-links, Public surfaces; invariant 3).
  reply_link: CrateReplyLink | null
}

// The metadata of a crate's unrevoked reply link on the crate read
// (component-reply-links, Public surfaces). `created_by` is the creator's
// user ID.
export interface CrateReplyLink {
  id: string
  created_by: string
  created_at: string
}

// The 201 answer of `POST /v1/crates/{id}/reply-link`. It is the only answer
// that carries the value, once (component-reply-links invariant 3). The panel
// keeps it in its own state and never in a cache entry or browser storage.
export interface IssuedReplyLink extends CrateReplyLink {
  value: string
}

// The two kinds of message a reply link takes (component-reply-links
// invariant 8).
export type ReplyMessageType = 'problem' | 'request'

export type CrateActivityKind =
  | 'task.created'
  | 'task.crate_set'
  | 'pull_request.opened'
  | 'review.round_completed'
  | 'merge.confirmed'
  | 'merge.reconciled'
  | 'task.cancelled'

// One member task event on `GET /v1/crates/{id}/activity`, newest first
// (component-crates invariant 13).
export interface CrateActivityEvent {
  id: number
  kind: CrateActivityKind | string
  at: string
  actor_id: string
  actor_role: string
  task_id: string
  task_title: string
  pull_request?: CratePullRequest
  verdict?: string
}

export interface CrateActivityPage {
  events: CrateActivityEvent[]
  next_cursor?: string
}

// What a member task is doing on the crate insight view (component-crates,
// Phase). It picks the colour of the task's block on the crate's line.
export type CratePhase = 'queued' | 'planning' | 'building' | 'review' | 'needs_you' | 'blocked' | 'merged' | 'closed'

// Where a member task sits on the crate's line (component-crates, Station).
// `aside` holds closed tasks off the line.
export type CrateStation = 'intake' | 'plan' | 'build' | 'review' | 'gate' | 'crate' | 'aside'

// One member task on `GET /v1/crates/{id}/insight`, in the order the crate
// read shares (component-crates invariant 28). Times are RFC 3339 UTC.
export interface CrateInsightTask {
  id: string
  phase: CratePhase
  station: CrateStation
  base_branch: string
  created_at: string
  pull_request_opened_at: string[]
  changes_requested_at: string[]
  review_rounds: number
  merged_at: string | null
  closed_at: string | null
  // One entry for each task the member depends on, in ID order, a task
  // outside the crate included (component-crates invariant 38).
  depends_on: CrateInsightDependency[]
  // 0 for a member with no entry that is both `waiting` and `member`, and
  // otherwise one more than the highest `wait_depth` among those tasks.
  wait_depth: number
  // The IDs of the members with a `waiting` entry that names this member,
  // in ID order.
  waited_on_by: string[]
}

// One task a crate member depends on, as internal/crateinsight writes it
// (component-crates invariant 38). `member` is true when that task is a
// current member of the crate. `waiting` is true when the member is neither
// merged nor closed and that task is not merged.
export interface CrateInsightDependency {
  id: string
  title: string
  state: TaskState
  member: boolean
  waiting: boolean
}

// One group of the branch map's counts (component-crates invariant 26).
export interface CrateWhereabouts {
  key: 'not_started' | 'task_branch' | 'merged'
  branch: string | null
  task_ids: string[]
}

// One station of the crate's line, as internal/crateinsight writes it
// (component-crates rule 9; DEC-227(3); DEC-232(5)). `files` holds task IDs:
// each file runs from the member nearest the next station to the last. It is
// empty when the task order places the station's members.
export interface CrateLineStation {
  id: Exclude<CrateStation, 'aside'>
  label: string
  // The label on a narrow screen's sign.
  short_label: string
  count: number
  files: string[][]
  // The phase whose colour the station takes.
  tone: CratePhase
}

// Every count, label, and order value of the line of stations: the six
// stations in line order and the eight phases in legend order. `visible` is
// true for a phase that a member has.
export interface CrateLine {
  stations: CrateLineStation[]
  legend: Array<{ phase: CratePhase; label: string; visible: boolean }>
}

// The crate insight view (component-crates, Insight view). The server
// computes every value; the page formats them and derives none (invariant 21;
// DEC-61). `span` runs from the first member's creation to the read instant,
// and with no member `span.start` equals `span.end` (invariant 25).
export interface CrateInsight {
  tasks: CrateInsightTask[]
  line: CrateLine
  branches: string[]
  whereabouts: CrateWhereabouts[]
  progress: RequirementInsightProgress
  first_review: { approved: number; reviewed: number }
  forecast_days_before_target: number | null
  span: { start: string; end: string }
}

// One task the briefing names to look at first, with the served tone of its
// mark and the generated reason (component-crates, Briefing view).
export interface CrateBriefingEntry {
  task_id: string
  tone: 'attention' | 'info' | 'positive'
  reason: string
}

// The stored briefing, as internal/httpapi/crate_briefing.go writes it.
// `current` compares the stored fingerprint with the live one on each read.
// The page shows none of `model`, `generated_at`, or `generated_by`
// (component-crates invariant 35; DEC-142(7)).
export interface CrateBriefing {
  headline: string
  account: string
  look_first: CrateBriefingEntry[]
  model: string
  generated_at: string
  generated_by: string
  current: boolean
}

// The briefing view of GET and POST /v1/crates/{id}/briefing. `briefing` is
// null when no briefing is stored, and `can_generate` is the caller's
// create_tasks capability.
export interface CrateBriefingView {
  briefing: CrateBriefing | null
  fingerprint: string
  can_generate: boolean
}

// The four plan states a task carries (req-task-plan-state REQ-1).
export type PlanState = 'not_required' | 'needed' | 'awaiting_approval' | 'completed'

// The act that recorded a plan version (component-plan-state invariants 2, 5, 8).
export type PlanOrigin = 'plan_order' | 'intake' | 'operator'

// The plan acts the server would accept on the task now, setting aside the
// request body and the caller's capability (component-plan-state invariant 6;
// DEC-61). A surface offers exactly the acts marked true.
export interface PlanActs {
  set_needed: boolean
  set_not_required: boolean
  attach: boolean
}

// A task's one assignee is a workspace member or a Companion connection,
// never both (component-task-lifecycle invariant 26; DEC-173(4)). The member
// form keeps the fields of a workspace membership, so a roster entry can stand
// in for it. The connection form carries the connection's ID and name and no
// user field, not even its owner's. The name is absent when the connection
// row is gone: the store keeps the ID and the encoder omits an empty name.
export interface TaskMemberAssignee {
  user_id: string
  email?: string
  display_name?: string
  companion_id?: never
  name?: never
}

export interface TaskCompanionAssignee {
  companion_id: string
  name?: string
  user_id?: never
  email?: never
  display_name?: never
}

export type TaskAssignee = TaskMemberAssignee | TaskCompanionAssignee

// One row of GET /v1/workspaces/{id}/companions/assignable: an unrevoked
// connection that holds claim_work, as its ID and name only
// (component-companions, Public surfaces).
export interface AssignableCompanion {
  id: string
  name: string
}

export interface TaskContext {
  requirements?: Array<{ id: string; title: string; version: number; archived: boolean; superseded_by?: string[] }>
  designs?: Array<{ id: string; title: string; version: number; archived: boolean; superseded_by?: string[] }>
  proposals?: TaskContextProposal[]
}

export interface TaskContextProposal {
  task_id: string
  target_kind: 'requirement' | 'system_design'
  target_id: string
  target_title: string
  state: 'proposed' | 'confirmed' | 'dismissed'
  source: 'planning' | 'triage' | 'operator'
  justification: string
  created_by_event_id: number
  proposed_by: string
  workspace: string
  created_at: string
  updated_at: string
}

export interface CheckpointContextCandidate {
  id: string
  title: string
  state: TaskState
}

export interface TaskRelation {
  id: string
  title: string
  state: TaskState
  origin_spec_version?: number
  origin_sub_id?: string
}

export interface Job {
  id: string
  task_id: string
  stage: Stage
  harness: string
  model_tier: string
  auth_mode?: string
  runner: string
  pack_version?: string
  confinement: string
  cost_usd?: number | null
  tokens_in: number
  tokens_out: number
  state: JobState
  started_at?: string
  ended_at?: string
}

export type TaskAuditKind = 'event' | 'work-order'

export type TaskAuditResponse = { kind: 'event'; event: TaskEvent } | { kind: 'work-order'; work_order: WorkOrder }

export interface TaskEvent {
  audit_available?: boolean
  id: number
  task_id: string
  job_id?: string
  kind: string
  actor_id: string
  actor_role: 'system' | 'human' | 'agent' | 'runner'
  // The user who owns a retired agent credential; set only on an agent:<id> actor the server resolved.
  actor_owner_user_id?: string
  payload: Record<string, unknown> | null
  at: string
}

/**
 * The top-level number and boolean fields an omitted payload keeps, plus the
 * review work-order IDs of a `review.round_completed` (component-http-api,
 * Bounded detail view).
 */
export type TaskEventPayloadIndex = {
  review_work_order_ids?: string[]
  [field: string]: number | boolean | string[] | undefined
}

/**
 * One event of the bounded task-detail view or a task history page. `id` is a
 * canonical decimal string: the dashboard never converts it to a number, sorts
 * by it, or compares it numerically (component-web-dashboard, Contract layer).
 * An oversized event arrives in its minimal form (`id`, `at`, `kind`,
 * `payload_omitted`, `audit_available`), so the attribution fields are optional.
 */
export interface TaskEventView {
  id: string
  task_id?: string
  job_id?: string
  kind: string
  actor_id?: string
  actor_role?: TaskEvent['actor_role']
  actor_owner_user_id?: string
  payload?: Record<string, unknown> | null
  at: string
  audit_available?: boolean
  payload_omitted?: boolean
  payload_bytes?: number
  payload_index?: TaskEventPayloadIndex
  payload_index_truncated?: boolean
}

/** The bounded view's page of human-timeline events. */
export interface TaskEventPage {
  limit: number
  returned: number
  kinds: 'human'
  has_older: boolean
  /** A human-selection history cursor with a 50-event page limit. */
  older_cursor?: string
}

export type TaskHistorySelection = 'technical' | 'human'

/** One page of `GET /v1/tasks/{id}/history`, events ascending by (`at`, `id`). */
export interface TaskHistoryPage {
  selection: TaskHistorySelection
  limit: number
  events: TaskEventView[]
  boundary: { max_id: string; count: number }
  has_older: boolean
  has_newer: boolean
  older_cursor?: string
  newer_cursor?: string
}

/** A summary text value cut at 16,384 bytes names its event and marks the cut. */
export interface TaskSummaryText {
  text: string
  event_id: string
  truncated?: boolean
}

export interface TaskJobResult {
  summary?: TaskSummaryText
  stage_summary?: TaskSummaryText & { review_feedback?: string }
  output_rejection?: { event_id: string; error: string }
  failure_error?: TaskSummaryText
  // The user of the job's latest run:<user id> claim. It names the person
  // behind an attempt after the order's claimed_by clears.
  claimant_user_id?: string
}

export interface TaskReviewResult {
  verdict: 'approve' | 'changes_requested'
  summary: string
  feedback: string
  at: string
  event_id: string
  truncated?: boolean
  // The verdict's recorded value: 'true', 'false', or 'unknown'.
  same_model_as_implementer?: string
  // The seat's stated risk tier and reason, absent when it stated none.
  risk_tier?: RiskTier
  risk_reason?: string
}

export interface TaskReviewRound {
  event_id: string
  verdict: 'approve' | 'changes_requested'
  summary?: string
  at: string
}

/** One consolidated finding of a round summary and the seats that raised it. */
export interface TaskReviewSummaryFinding {
  // 'blocking' or 'non-blocking' as recorded.
  severity: string
  problem: string
  location?: string
  fix?: string
  seats: number[]
}

/** The credential-derived author of a round summary; the model is self-reported. */
export interface TaskReviewSummaryAuthor {
  actor_id: string
  actor_role: string
  actor_owner_user_id?: string
  work_order_id?: string
  session_id?: string
  model?: string
  model_enforcement: string
}

/**
 * A settled round's current summary version, informative only
 * (feature-review-round-summary SU-6; DEC-79). Text cut at 16,384 bytes sets
 * `truncated`, and `event_id` names the event whose audit read has the full text.
 */
export interface TaskReviewRoundSummary {
  summary: string
  findings: TaskReviewSummaryFinding[]
  version: number
  version_count: number
  author: TaskReviewSummaryAuthor
  event_id: string
  recorded_at: string
  truncated?: boolean
}

/**
 * Current task facts the server folds from the complete ledger by (`at`, `id`)
 * order, so no surface reads them from the bounded event page
 * (component-http-api, Bounded detail view).
 */
export interface TaskSummaries {
  creator?: { actor_id: string; actor_role: string; actor_owner_user_id?: string }
  pull_request?: {
    url?: string
    number?: number
    repository?: string
    head_sha?: string
    base_sha?: string
    event_id: string
    at: string
  }
  // The latest review round. Settlement fields come from its
  // review.round_completed and are absent while the round is open; the seat
  // fields describe the round either way (feature-review-seat-minimum RS-7).
  review_round?: {
    verdict?: 'approve' | 'changes_requested'
    summary?: string
    review_count?: number
    event_id?: string
    at?: string
  } & Partial<TaskReviewSeatMetadata>
  returned_for_changes?: { feedback: string; at: string }
  run_implementation?: boolean
  // plan_version is absent for a planning request from a task whose plan
  // state is not_required: it contests no plan version.
  plan_revision_request?: { rationale: string; plan_version?: number; event_id: string; at: string }
  latest_review_completed_event_id?: string
  triage_failure?: {
    job_id: string
    event_id?: string
    error: string
    diagnostic?: { phase?: string; provider_code?: string }
    superseded: boolean
    at: string
  }
  // What the latest triage recorded when it parked the task, absent unless
  // that triage parked it (component-http-api, Bounded detail view).
  park_reason?: {
    summary: string
    questions: string[]
    risks: string[]
    event_id: string
    at: string
    truncated?: boolean
  }
  // The latest recorded dispatch failure.
  dispatch_failure?: {
    error: string
    attempt?: number
    max_attempts?: number
    event_id: string
    at: string
    truncated?: boolean
  }
  // The latest bounce limit when a stage other than review reached it with
  // invalid output: the stage and its last recorded validation error.
  invalid_output_limit?: {
    stage: string
    error: string
    event_id: string
    at: string
    truncated?: boolean
  }
  job_results?: Record<string, TaskJobResult>
  review_results?: { by_order?: Record<string, TaskReviewResult>; by_job?: Record<string, TaskReviewResult> }
  review_rounds?: { by_round?: Record<string, TaskReviewRound>; by_order?: Record<string, TaskReviewRound> }
  review_bounces?: Record<string, number>
  review_round_summaries?: Record<string, TaskReviewRoundSummary>
  // Seat metadata per positive round and per round-zero order, and the task's
  // minimum and approved planned count before any round (RS-7, RS-3).
  review_round_seats?: {
    by_round?: Record<string, TaskReviewSeatMetadata>
    by_order?: Record<string, TaskReviewSeatMetadata>
  }
  review_seat_policy?: {
    minimum_seat_count: number
    planned_seat_count?: number
    risk_seat_count?: number
    floor_seat_count?: number
    floor_source?: string
  }
  // The task's plan cycles, folded from the complete ledger
  // (component-web-task-surfaces invariant 67; DEC-130(2)).
  plan_cycles?: TaskPlanCycle[]
  // Each order's progress report count, keyed by work-order ID. An order
  // with no report has no entry (component-web-task-surfaces invariant 74).
  progress_reports?: Record<string, TaskProgressReportSummary>
}

// One order's progress reports: the count, the newest report, and for an
// order that concluded through submission, the last report it sent before
// that when it is not the newest (component-web-task-surfaces invariant 74;
// req-operator-next-action AC-7.8). Event IDs stay decimal strings.
export interface TaskProgressReportSummary {
  total: number
  latest_event_id: string
  latest_at: string
  closing?: { event_id: string; at: string; position: number; text: string }
}

// One progress report from `GET /v1/tasks/{id}/progress-reports`.
export interface TaskProgressReport {
  event_id: string
  at: string
  text: string
}

// One page of an order's progress reports, newest first.
export interface TaskProgressReportPage {
  reports: TaskProgressReport[]
  has_older: boolean
}

export type TaskPlanCycleOpener = 'plan' | 'revision_request' | 'planning_request'

export type TaskPlanCycleOutcome =
  | 'approved'
  | 'awaiting_decision'
  | 'planning'
  | 'declined'
  | 'not_needed'
  | 'closed'
  | 'merged'

export type TaskPlanCycleStepKind =
  | 'revision_requested'
  | 'planning_requested'
  | 'revision_approved'
  | 'revision_declined'
  | 'revision_rejected'
  | 'plan_drafted'
  | 'plan_filed'
  | 'plan_attached'
  | 'changes_requested'
  | 'plan_approved'
  | 'plan_sent_back'
  | 'plan_not_needed'
  | 'task_started_over'
  | 'task_closed'
  | 'task_merged'

// One step of a plan cycle. event_id names the event that records it and
// intervention_id the intervention, when one does; the timeline renders
// neither as an entry of its own (invariant 68).
export interface TaskPlanCycleStep {
  kind: TaskPlanCycleStepKind
  at: string
  event_id: string
  plan_version?: number
  user_id?: string
  intervention_id?: number
  text?: string
  truncated?: boolean
}

export interface TaskPlanCycle {
  opened_by: TaskPlanCycleOpener
  contested_version: number | null
  first_version: number | null
  final_version: number | null
  outcome: TaskPlanCycleOutcome
  steps: TaskPlanCycleStep[]
}

// risk names a round whose seat count an enforcing task's risk tier set
// (req-risk-based-review AC-7.1).
export type ReviewSeatCountSource = 'declared' | 'planned' | 'carried' | 'minimum' | 'risk'

// A review round's scope: full compares the pull request's base commit with
// the head, and delta compares the task's judged head with it
// (feature-delta-review-rounds DR-7).
export type ReviewRoundScope = 'full' | 'delta'

// One review round's seat count beside the task's minimum
// (feature-review-seat-minimum RS-7), and the round's scope and baseline
// from its seat orders (feature-delta-review-rounds DR-7;
// req-review-gates-evidence AC-12.7). A round recorded before scopes existed,
// or whose orders hold an empty scope, reads as full with no baseline.
export interface CarriedSeatApproval {
  seat_index: number
  approved_head_sha: string
  carried_from_round: number
  review_work_order_id?: string
  covered_paths?: string[]
}

export interface TaskReviewSeatMetadata {
  review_round: number
  seat_count: number
  seat_count_source: ReviewSeatCountSource
  minimum_seat_count: number
  planned_seat_count?: number
  carried_from_round?: number
  carried_seats?: CarriedSeatApproval[]
  superseded?: boolean
  review_scope?: ReviewRoundScope
  baseline_sha?: string
}

// The result of POST /v1/tasks/{id}/review-round/seats (RS-5).
export interface ReviewSeatAdditionResult {
  request_id: string
  task_id: string
  review_round: number
  prior_seat_count: number
  seat_count: number
}

export type LineageNodeType =
  | 'planning_session'
  | 'planning_bundle'
  | 'requirement'
  | 'requirement_version'
  | 'reference_document'
  | 'reference_document_version'
  | 'system_design'
  | 'system_design_version'
  | 'decision'
  | 'repository_path'
  | 'blueprint'
  | 'blueprint_version'
  | 'task'
  | 'work_order'
  | 'pull_request'
  | 'commit_range'
  | 'evidence'
  | 'verdict'

export interface LineageNode {
  type: LineageNodeType
  id: string
  label?: string
  status?: LineageNodeStatus
}
// The status of one lineage node. Each field applies only to the node types
// that carry it, and a record with no stored row carries no status.
export interface LineageNodeStatus {
  state?: string
  current_version?: number
  archived?: boolean
  outcome?: string
  review_round?: number
  review_seat?: number
}
// The record kinds that GET /v1/lineage/{type}/{id}/related reads
// (component-lineage invariant 40).
export type RelatedRootType = 'task' | 'requirement' | 'system_design' | 'decision'
// One related record. `linked_at` is the time of the newest link that relates
// it, `version` is the highest linked version, and `owner` is the record a
// work order, verdict, bundle, or path belongs to.
export interface RelatedItem {
  node: LineageNode
  linked_at: string
  version?: number
  through?: LineageNode[]
  owner?: LineageNode
  stage?: string
  verdict?: LineageNodeStatus
}
// One relation of the displayed record. `total` counts records, and it is a
// lower bound when `total_capped` is true. `items` holds the newest ones.
export interface RelatedGroup {
  relation: string
  through?: LineageNode
  total: number
  total_capped: boolean
  items: RelatedItem[]
}
export interface RelatedLineage {
  root: LineageNode
  limit: number
  groups: RelatedGroup[]
}
// One version-to-task edge of GET /v1/lineage/{type}/{id}/impact.
export interface LineageImpactEntry {
  version?: number
  version_node?: LineageNode
  version_status: string
  relation: string
  task: LineageNode
  task_state?: string
  merged_ranges?: string[]
  created_by_event_id: number
}
export interface LineageImpact {
  root: LineageNode
  current_version: number
  archived?: boolean
  outdated_only: boolean
  items: LineageImpactEntry[]
  total: number
  limit: number
  offset: number
  next_offset?: number
  truncated: boolean
  exhaustion_reasons?: string[]
}

export type InterventionAction = 'approve' | 'reject' | 'redirect' | 'pull_to_local' | 'cancel'

export interface Intervention {
  id: number
  task_id: string
  job_id?: string
  actor_id: string
  actor_role: 'system' | 'human' | 'agent' | 'runner'
  // The user who owns a retired agent credential; set only on an agent:<id> actor the server resolved.
  actor_owner_user_id?: string
  action: InterventionAction
  reason_code: string
  comment: string
  at: string
}

// Legacy spec-format machine-owned blocks, validated by internal/pipeline/output.go.
export interface AcceptanceCriterion {
  id: string
  criterion: string
  verify: 'test' | 'playwright' | 'computer-use' | 'human'
  ref?: string
}

export interface DecompositionItem {
  id: string
  repo: string
  summary: string
  depends_on: string[]
}

export interface SpecVersion {
  task_id: string
  version: number
  content: string
  acceptance_count: number
  acceptance: AcceptanceCriterion[] | null
  decomposition: DecompositionItem[] | null
  materialized_children?: TaskRelation[]
  approved: boolean
  created_at: string
  approved_at?: string
  // The plan's stated review seat count (feature-review-seat-minimum RS-3).
  review_seats?: number | null
  // The act that recorded this version and the full commit ID the plan was
  // read against, null when none was recorded (req-task-plan-state AC-1.4,
  // AC-2.5).
  origin?: PlanOrigin
  base_commit?: string | null
}

export type ActivityTask = Pick<
  Task,
  | 'supersedes'
  | 'superseded_by'
  | 'id'
  | 'title'
  | 'repo'
  | 'state'
  | 'next_stage'
  | 'plan_state'
  | 'assignee'
  | 'reviewed_head_sha'
  | 'dependencies'
  | 'blocking_task_ids'
  | 'children'
  | 'context'
  | 'created_at'
>

// One saved document or decision version of a task that the confirmed
// authority moved past: a newer version, a retirement, or a replacement.
export interface StaleContextChange {
  kind: 'requirement' | 'system_design' | 'decision'
  id: string
  pinned_version?: number
  current_version?: number
  retired?: boolean
  superseded_by?: string
  reason: 'new_version' | 'retired' | 'superseded'
}

// A task's stale context. The revision names this exact difference, so an
// acknowledgement of an older one is refused.
export interface StaleContext {
  revision: string
  policy: 'warn' | 'block'
  changes: StaleContextChange[]
}

// The difference the first implementation, verification, or review claim saw.
export interface StaleContextClaim {
  work_order_id: string
  attempt_id: string
  stage: string
  claimed_at: string
  revision: string
  policy: 'warn' | 'block'
  changes: StaleContextChange[]
}

// The bounded form a board row carries.
export interface StaleContextSummary {
  revision: string
  policy: 'warn' | 'block'
  change_count: number
}

export interface ActivitySummary {
  task: ActivityTask
  latest_stage?: Stage
  last_event_at: string
  needs_attention: boolean
  forge_failure?: ForgeFailure
  review_diagnostics?: ReviewVerdictDiagnostic[]
  review_recovery?: ReviewRecoveryState
  interrupted_review_recovery?: InterruptedReviewRecoveryState
  stalled?: StalledState
  next_action?: NextActionCompact
  stale_context?: StaleContextSummary
}

// One page of one Board column. `total` counts every matching task of the
// column, not only the returned ones.
export interface BoardLanePage {
  items: ActivitySummary[]
  total: number
  limit: number
  offset: number
}

// GET /v1/board/lanes: the first page of all seven columns. The tag comes from
// the answer's header, and an answer that a write crossed has none.
export interface BoardLanesResponse {
  lanes: Record<GroupKey, BoardLanePage>
  etag?: string
}

// GET /v1/task-map: the Board map's one workspace-wide read (req-board-map
// AC-3.1; component-http-api, Task map read). It carries no task body. It
// states every word the map prints for a hidden dependency, a requirement's
// status summary, and the legend, in display order (DEC-276).
export interface TaskMapResponse {
  tasks: TaskMapItem[]
  requirements: TaskMapRequirement[]
  // Each direct dependency of a returned task that is not itself in `tasks`,
  // once.
  hidden_dependencies: TaskMapHiddenDependency[]
  status_labels: Array<{ id: TaskMapStatus; label: string }>
  // `status` names the status whose icon and colour the group shows.
  legend_groups: Array<{ id: TaskMapLegendGroupId; label: string; status: TaskMapStatus | 'merged' | 'closed' }>
  // Present only when the read includes finished tasks: how many the
  // repository selection holds, and whether `tasks` leaves some of them out.
  finished_task_count?: number
  finished_tasks_omitted?: boolean
}

export interface TaskMapHiddenDependency {
  id: string
  title: string
  state: TaskState
  label: string
}

export type TaskMapStatus = 'blocked' | 'plan_gate' | 'merge_gate' | 'needs_you' | 'running' | 'ready' | 'parked'

export type TaskMapLegendGroupId = 'needs_you' | 'working' | 'queued' | 'blocked' | 'finished'

export interface TaskMapItem {
  id: string
  title: string
  repo: string
  state: TaskState
  last_event_at: string
  next_action: NextActionCompact
  depends_on: string[]
  blocking_task_ids: string[]
  unsatisfiable_task_ids: string[]
  requirements: Array<{ id: string; title: string }>
}

// Workspace-wide counts for one served requirement: total is open plus
// merged, and closed tasks count in neither (AC-1.3).
export interface TaskMapRequirement {
  id: string
  title: string
  open_task_count: number
  merged_task_count: number
  total_task_count: number
}

// The requirement insight views (req-requirement-insights REQ-2 to REQ-4;
// feature-requirement-insights RI-6), mirroring the JSON tags of
// internal/httpapi/requirement_insight.go and internal/insight/types.go.
// Times and days are RFC 3339 strings; days and weeks are UTC. No view
// carries a task body.
export type RequirementInsightTab = 'summary' | 'charts' | 'documents'

// One serving task as a summary section lists it, with its stated next
// action unchanged (DEC-61).
export interface RequirementInsightTask {
  id: string
  title: string
  next_action: NextActionCompact
}

// The open serving tasks whose next action names one actor. The server
// always sends the five actors in the order operator, agent, factory,
// dependency, none.
export interface RequirementInsightGroup {
  actor: NextActionActor
  count: number
  tasks: RequirementInsightTask[]
}

// The stored generated headline; current is false when its inputs differ
// from the requirement's current ones (AC-2.6).
export interface RequirementInsightHeadline {
  text: string
  model: string
  generated_at: string
  generated_by: string
  current: boolean
}

// The completion forecast (AC-3.2): the UTC day the open tasks finish at
// the trailing 14-day delivery rate.
export interface RequirementInsightForecast {
  day: string
  rate_per_day: number
}

// GET and POST /v1/requirements/{id}/insights/summary.
export interface RequirementInsightSummary {
  headline: RequirementInsightHeadline | null
  fingerprint: string
  can_generate: boolean
  groups: RequirementInsightGroup[]
  critical_path: { tasks: RequirementInsightTask[]; length: number }
  forecast: RequirementInsightForecast | null
}

export interface RequirementInsightDailyPoint {
  day: string
  scope: number
  open: number
  delivered: number
}

export interface RequirementInsightWeek {
  week_start: string
  iso_year: number
  iso_week: number
  delivered: number
  in_progress: boolean
}

// GET /v1/requirements/{id}/insights/progress.
export interface RequirementInsightProgress {
  daily: RequirementInsightDailyPoint[]
  forecast: RequirementInsightForecast | null
  weekly: RequirementInsightWeek[]
  delivered: number
  total: number
  open: number
  throughput_per_week: number
  median_cycle_seconds: number | null
  status_mix: {
    delivered: number
    closed: number
    open: Array<{ actor: NextActionActor; count: number }>
  }
}

export interface RequirementInsightDesign {
  id: string
  title: string
  current_version: number
  revision_pending: boolean
  attached_task_count: number
  names_requirement: boolean
  attached_task_ids: string[]
}

export interface RequirementInsightDecision {
  id: string
  statement: string
  context: string
  status: Decision['status']
  names_requirement: boolean
  cited_by_requirement: boolean
  citing_task_ids: string[]
}

export interface RequirementInsightCriterion {
  id: string
  statement: string
  citing_task_ids: string[]
}

// GET /v1/requirements/{id}/insights/documents.
export interface RequirementInsightDocuments {
  designs: RequirementInsightDesign[]
  decisions: RequirementInsightDecision[]
  acceptance_criteria: RequirementInsightCriterion[]
  cited_count: number
  total: number
}

export interface StalledState {
  needed: boolean
  reason: string
  work_order: WorkOrder
  last_failure?: string
  blocking_task_ids?: string[]
  unsatisfiable_edge?: boolean
}

export interface ForgeFailure {
  category: string
  detail: string
  surface: string
  at: string
}

export interface ReviewRecoveryState {
  needed: boolean
  prior_round: number
  reason: string
  timed_out_orders: WorkOrder[]
  inconsistent_orders: WorkOrder[]
}

export interface ReviewRoundRetryResult {
  request_id: string
  task_id: string
  prior_round: number
  new_round: number
  pr_head: string
  work_orders: WorkOrder[]
}

export interface InterruptedReviewRecoveryState {
  needed: boolean
  review_round: number
  reason: string
  eligible_orders: WorkOrder[]
  retained_orders: WorkOrder[]
}

export interface InterruptedReviewRecoveryResult {
  request_id: string
  task_id: string
  review_round: number
  recovered_orders: WorkOrder[]
  retained_orders: WorkOrder[]
}

export interface ReviewVerdictDiagnostic {
  status: 'claimed_without_verdict' | 'expired_without_verdict'
  work_order_id: string
  review_round?: number
  review_seat?: number
  claimed_at?: string
  lease_expires_at?: string
  reason: string
}

// Unauthenticated display snapshot (GET /v1/workspace). The authenticated
// config document below is the mutable Postgres-backed source of truth.
export interface WorkspaceRepo {
  // A write-time opt-in only: a configuration save that sets it on a new
  // repository files one install task. No read carries it, so a page never
  // takes its absence as a value (req-repository-onboarding AC-3.1, AC-3.2;
  // DEC-168).
  install_conveyor?: boolean
  // The latest install task, read-only and never part of a save.
  install_task?: RepositoryInstallTask
  name: string
  url: string
  github?: string
  base: string
}

export interface WorkspaceInfo {
  workspace: string
  max_bounces: number
  recovery?: { automatic_recoveries: number; window: string }
  database: string
  repos: WorkspaceRepo[] | null
  // The effective default plan state for new tasks (component-runtime).
  default_plan_state?: Extract<PlanState, 'needed' | 'not_required'>
}

export interface WorkspaceRecord {
  id: string
  name: string
  config_version: number
  created_at: string
}

// The work that an archive of the workspace stops, counted at one moment.
export interface WorkspaceArchivePreview {
  unfinished_tasks: number
  live_claims: number
}

// Roles and capabilities are server-defined strings. The dashboard keeps no
// role-to-capability table: GET /v1/me serves the caller's capability list and
// the ordered role chain, both derived from the Go bundle table, so a role or
// capability added on the server needs no client edit
// (req-accounts-and-membership AC-5.1; component-web-dashboard).
export type WorkspaceRole = string
export type WorkspaceCapability = string

// The self-identity projection behind GET /v1/me: deliberately narrow, and
// carrying role, capabilities, and the ascending role chain only when the
// request supplied authorized workspace context.
export interface CallerIdentity {
  id: string
  email: string
  display_name: string
  role?: WorkspaceRole
  capabilities?: WorkspaceCapability[]
  roles?: WorkspaceRole[]
  // The caller's own workspace-creation right, served on every successful
  // read whatever the workspace context (component-identity-membership).
  // Optional here so a missing field is modelled and denies.
  can_create_workspaces?: boolean
}

export interface WorkspaceMembership {
  workspace_id: string
  user_id: string
  email?: string
  display_name?: string
  role: WorkspaceRole
  created_at: string
}

export interface WorkspaceInvitation {
  workspace_id: string
  email: string
  role: WorkspaceRole
  invited_by: string
  invited_by_display_name?: string
  created_at: string
}

/**
 * A membership grant or invitation resend result. `delivery` and
 * `sign_in_url` are present only for an invitation; a grant to an existing
 * account records the binding and issues no sign-in link.
 */
export interface MembershipGrant {
  email: string
  role: WorkspaceRole
  delivery?: 'sent' | 'fallback' | 'failed'
  sign_in_url?: string
}

export interface PersonalAccessToken {
  id: string
  user_id: string
  label: string
  deployment_credential: boolean
  last_used_at?: string
  revoked_at?: string
  created_at: string
}

// The value field belongs to this shape alone: issuance returns it once, and no
// listing response can be assigned to a type that carries it.
export interface IssuedPersonalAccessToken extends PersonalAccessToken {
  value: string
}

// The verified authorization request that `GET /v1/oauth/authorize` serves to
// the consent page (req-mcp-oauth AC-3.2; component-web-dashboard invariant 37).
// Only a metadata-document client has an `origin`.
export type OAuthClientKind = 'metadata_document' | 'dynamic_registration'

export interface OAuthConsentView {
  client: {
    client_id: string
    client_name: string
    kind: OAuthClientKind
    origin?: string
  }
  redirect_host: string
  user: { id: string; email?: string; display_name?: string }
  resource: string
}

export type OAuthDecision = 'approve' | 'deny'

// Both decisions answer only the address the browser opens next: the verified
// redirect URI with a code, or with `error=access_denied`.
export interface OAuthDecisionResult {
  redirect_to: string
}

// One row of `GET /v1/oauth/grants`. The served projection carries no token
// value or hash, and this type holds no field for one (req-mcp-oauth AC-4.5).
export interface OAuthGrant {
  id: string
  client_id: string
  client_name: string
  resource: string
  created_at: string
  last_used_at: string | null
  revoked_at?: string
}

// req-delivery-and-forge AC-1.5: the read model contains no app credentials.
export interface WorkspaceGitHubAppStatus {
  connected: boolean
  app_slug: string
  installation_account: string
  repositories: Array<{ name: string; covered: boolean }>
  installation_url?: string
  webhook: WorkspaceGitHubWebhookStatus
  // Whether the installation can send deployment reports, and what it lacks.
  // The read omits it when the App has no installation
  // (component-production-feedback invariant 12; DEC-149(5)).
  deployment_reports?: DeploymentReportsState
}

// `event_unknown` means that the App has the access and GitHub has not yet told
// Conveyor which events the installation sends.
export type DeploymentReportsState =
  | 'on'
  | 'event_unknown'
  | 'missing_permission'
  | 'missing_event'
  | 'missing_permission_and_event'

// The secret-free webhook projection of GET …/github-app
// (component-identity-membership; req-quiet-idle-runtime AC-3.6). A workspace
// has webhook delivery (`configured`) from its first accepted delivery.
export interface WorkspaceGitHubWebhookStatus {
  receiver_url: string
  events: string[]
  secret_configured: boolean
  secret_set_at: string | null
  last_delivery_at: string | null
  configured: boolean
}

// The one response that carries the webhook secret (POST …/webhook-secret).
// Callers keep `secret` in component state only (component-web-dashboard).
export interface GeneratedGitHubWebhookSecret {
  secret: string
  secret_set_at: string
  receiver_url: string
  events: string[]
}

export interface WorkspaceGitHubAppManifest {
  manifest: {
    name: string
    url: string
    public: boolean
    redirect_url: string
    setup_url: string
    setup_on_update: boolean
    hook_attributes: { active: boolean; url: string }
    default_events: string[]
    default_permissions: Record<string, string>
  }
  state: string
}

export type WorkspaceConfigRepo = WorkspaceRepo

export interface RepositoryInstallTask {
  id: string
  state: string
}

// POST /v1/workspace/repositories/{name}/install answers 201 with the task it
// filed (req-repository-onboarding AC-3.3).
export interface RepositoryInstallResult {
  install_task: RepositoryInstallTask
}

export type WorkspaceReviewSeat = Record<string, never>

export interface ExecutionPolicy {
  // Ask mode's plan state and merge approval for new tasks when intake names
  // none.
  default_plan_state: Extract<PlanState, 'needed' | 'not_required'>
  merge_approval: boolean
  // Each keeps one approval on for new tasks in Auto or Product-only mode
  // alone. Absent reads as off, never as Ask's value.
  auto_plan_approval?: boolean
  auto_merge_approval?: boolean
  product_only_plan_approval?: boolean
  product_only_merge_approval?: boolean
  // Absent on older documents; absent reads as off (DEC-43).
  verify_stage?: boolean
  implement_concurrency: number
  review_concurrency: number
  first_activity_timeout: string
  // How often a session that holds a claim reports progress: duration text,
  // 0 for no interval. The server serves 10m when the workspace never set it
  // and judges every value (req-delegated-execution AC-6.2, AC-6.4).
  progress_report_interval?: string
}

export interface TaskPolicyContract {
  verify_stage?: boolean
  max_bounces: number
  stage_timeouts: Record<'spec' | 'implement' | 'review', string>
  review: { seats?: WorkspaceReviewSeat[]; fail_fast?: boolean; distinct_models?: boolean }
  // A frozen contract may hold none, which no workspace save accepts.
  refresh_review: 'delta' | 'full' | 'none'
  // Absent on contracts frozen before the member existed; absent reads as full
  // (feature-delta-review-rounds DR-1).
  later_round_review?: LaterRoundReview
  advisory_polish_skip_review?: boolean
  advisory_polish_max_lines?: number
  // Present only when the task froze a risk policy in mode record or enforce
  // (req-risk-based-review REQ-1, AC-1.1).
  risk?: RiskPolicy
}

export type RiskMode = 'off' | 'record' | 'enforce'
export type RiskTier = 'low' | 'medium' | 'high'
// How much of a change verification covers. Scopes order narrow, standard,
// full. An absent scope states none, so the server orders and combines them.
export type VerificationScope = 'narrow' | 'standard' | 'full'
export interface RiskTierRequirement {
  agent_reviews: number
  human_approvals: number
  verification_scope?: VerificationScope
}
export type RiskTierTable = Record<RiskTier, RiskTierRequirement>
export interface RiskPolicy {
  mode: RiskMode
  tiers: RiskTierTable
}
// plan and reviewer name ratings recorded before risk orders, from a plan's
// tier line or a review seat; they stay readable (req-risk-based-review
// AC-5.6). risk_agent names a completed risk order's rating.
export type RiskSource = 'plan' | 'path_rule' | 'reviewer' | 'person' | 'risk_agent'
// One recorded rating of a task as the task read serves it
// (req-risk-based-review AC-5.6). A served rating carries counts in place of
// path lists (component-risk-review, Public surfaces).
export interface RiskRating {
  seq: number
  key: string
  source: RiskSource
  tier: RiskTier
  head_sha?: string
  base_sha?: string
  reason: string
  matched_rules: {
    source: string
    index: number
    description: string
    min_tier: RiskTier
    min_human_approvals: number
    path_count: number
  }[]
  human_approvals?: number
  review_round?: number
  review_seat?: number
  reviewer_model?: string
  // The plan version a plan rating or a risk agent rating rates.
  plan_version?: number
  // A risk_agent rating names its completed risk order and the model that
  // order's session reported, and for a head the number of paths it covered
  // (req-risk-based-review AC-5.6, AC-12.2).
  risk_work_order_id?: string
  risk_model?: string
  covered_path_count?: number
  // A risk agent rating of a plan version that is not approved: readable, and
  // counted only once that version is approved (AC-4.3).
  plan_pending?: boolean
  actor_id?: string
  previous_tier?: RiskTier
  created_at: string
}
// What one risk order rates: exactly one plan version, or one head with its
// base (component-work-orders invariant 62).
export interface RiskOrderSubject {
  plan_version?: number
  head_sha?: string
  base_sha?: string
}
// One risk order on the task read: the order, its state, what it rates, and
// the model its claiming session reported (req-risk-based-review AC-5.6,
// AC-11.2; component-risk-review, Public surfaces).
export interface TaskRiskOrder {
  work_order_id: string
  state: WorkOrder['state']
  claimable: boolean
  subject: RiskOrderSubject
  model?: string
  created_at: string
}
// The task read field risk, present only while the task's frozen risk mode is
// record or enforce (req-risk-based-review REQ-11, AC-11.2). tier, source, and
// reason are absent until the task has a rating. The required counts are the
// requirements in effect; the calculated counts are what the tier alone
// would require.
export interface TaskRisk {
  mode: RiskMode
  tier?: RiskTier
  source?: RiskSource
  reason?: string
  head?: string
  required_agent_reviews: number
  required_human_approvals: number
  calculated_agent_reviews: number
  calculated_human_approvals: number
  // The tier's verification scope: required only under enforce, calculated
  // in every rating mode. Absent when the tier table states no scope.
  required_verification_scope?: VerificationScope
  calculated_verification_scope?: VerificationScope
  recorded_approvals: number
  author_approval_needed: boolean
  // The approval state of an enforcing task's reviewed head
  // (req-risk-based-review REQ-8, REQ-9, AC-11.2).
  remaining_approvals?: number
  non_author_approval_needed?: boolean
  author_waiver_needed?: boolean
  untrusted_author?: boolean
  approval_head?: string
  approvals_satisfied?: boolean
  ratings: RiskRating[]
  // The task's risk orders, oldest first. A server before risk orders omits it.
  orders?: TaskRiskOrder[]
}
// The workspace risk_policy key. A saved policy always states its table; a
// policy sent without one takes the default table (AC-1.3).
export interface RiskPolicySettings {
  mode: RiskMode
  tiers?: RiskTierTable
}

// Advice the configuration routes return beside a document. It never refuses
// a save (req-risk-based-review AC-1.4).
export interface ConfigWarning {
  code: string
  field: string
  message: string
  required: number
  available: number
}

export type LaterRoundReview = 'full' | 'delta'
export type WorkspaceRefreshReview = 'delta' | 'full'

export interface WorkspaceConfigDocument {
  workspace: string
  max_bounces: number
  work_order_queue_timeout: string
  stage_timeouts: Record<'spec' | 'implement' | 'review', string>
  review: { seats: WorkspaceReviewSeat[]; fail_fast?: boolean; distinct_models?: boolean }
  // Review scopes a task freezes at intake. Absent reads as delta and delta,
  // and fetchWorkspaceConfig fills both (feature-delta-review-rounds DR-1;
  // req-review-gates-evidence AC-4.3, AC-12.1).
  later_round_review?: LaterRoundReview
  refresh_review?: WorkspaceRefreshReview
  advisory_polish_skip_review?: boolean
  advisory_polish_max_lines?: number
  execution: ExecutionPolicy
  repos: WorkspaceConfigRepo[]
  monitor?: {
    enabled: boolean
    repositories: string[]
    poll_interval: string
    startup_window: string
    merge_deferral_bound?: string
  }
  // Absent on documents that never set it; absent reads as off. The server
  // stamps enabled_at, the last turn-on time, and ignores a sent value
  // (req-delivery-and-forge AC-8.1, AC-8.3).
  issue_publication?: {
    enabled: boolean
    enabled_at?: string
  }
  // Off unless set; Conveyor deletes a task branch on GitHub after its merge
  // when true (req-crates AC-8.1; DEC-155(8)).
  delete_merged_task_branch?: boolean
  // Off unless set; a new crate created without a branch gets a generated
  // crate/* branch when true (req-crates AC-7.5, AC-7.7; DEC-164).
  auto_crate_branch?: boolean
  // Absent when the workspace has no risk policy; absent reads as off.
  risk_policy?: RiskPolicySettings
}

export type MonitorSignalKind = 'post_merge_failure' | 'direct_push' | 'external_pr_merge' | 'lineaged_merge' | 'revert'
export type MonitorDriftOutcome =
  | 'requirements_amended'
  | 'design_document_updated'
  | 'conflict_resolved'
  | 'change_reverted'
  | 'document_archived'

export interface MonitorObservation {
  workspace_id: string
  repository: string
  kind: MonitorSignalKind
  occurrence_id: string
  source_url: string
  commit_sha?: string
  task_id?: string
  task_outcome?: 'created' | 'reused' | 'recovery_observed'
  last_error?: string
  state: string
  deduplicated_count: number
  created_at: string
  updated_at: string
}
export interface RepositoryDrift {
  id: string
  workspace_id: string
  repository: string
  kind: MonitorSignalKind
  source_url: string
  commit_sha?: string
  requirement_id?: string
  task_id: string
  system_design_id?: string
  system_design_version?: number
  causal_event_id?: number
  matching_paths?: string[]
  detected_at: string
}
export interface MonitorStatus {
  workspace_id: string
  enabled: boolean
  last_successful_observation?: string
  current_error?: string
  forge_error_category?: string
  backoff_until?: string
  // One page of observations, newest first. observations_total counts every
  // observation of the workspace; an older server omits it.
  observations: MonitorObservation[]
  observations_total?: number
  drift: RepositoryDrift[]
  drift_count: number
  oldest_drift_age: number
  // One page of activity, newest first, with the workspace total.
  activity: Array<{ id: number; workspace_id: string; kind: string; payload: Record<string, unknown>; at: string }>
  activity_total?: number
}

export interface RateLimitStatus {
  status: string
  limit?: number
  remaining?: number
  reset_at?: string
}

export interface VersionedWorkspaceConfig {
  document: WorkspaceConfigDocument
  version: number
  warnings?: ConfigWarning[]
}

export interface WorkspaceConfigReceipt extends VersionedWorkspaceConfig {
  event_id: number
  actor_id: string
  sections: string[]
}

/**
 * The bounded task-detail view (`GET /v1/tasks/{id}/activity?view=bounded`):
 * `events` holds at most the newest 100 human-timeline events, and current
 * facts come from `summaries`, never from the page.
 */
export interface ActivityItem {
  task: Task
  // The task detail read names each change of the task's stale context, or
  // the difference its first delivery claim saw.
  stale_context?: StaleContext
  stale_context_at_claim?: StaleContextClaim
  jobs: Job[]
  events: TaskEventView[]
  event_page?: TaskEventPage
  summaries?: TaskSummaries
  interventions: Intervention[]
  checkout_command?: string
  checkout_available: boolean
  checkout_guidance: string
  needs_attention: boolean
  at_merge_gate: boolean
  forge_failure?: ForgeFailure
  spec?: SpecVersion
  attachments?: Artifact[]
  verification_evidence?: Artifact[]
  // Served on the task detail read only (component-plan-state invariant 6).
  plan_acts?: PlanActs
  work_orders: WorkOrder[]
  review_diagnostics?: ReviewVerdictDiagnostic[]
  review_recovery?: ReviewRecoveryState
  interrupted_review_recovery?: InterruptedReviewRecoveryState
  stalled?: StalledState
  merge_readiness?: {
    state: 'MERGEABLE' | 'UNKNOWN' | 'CONFLICTING' | 'STALE' | 'MERGED' | 'MERGED_HEAD_MISMATCH'
    head_sha?: string
    url?: string
    number?: number
  }
  next_action?: NextActionCompact
  // The task's risk tier and requirements (req-risk-based-review REQ-11).
  risk?: TaskRisk
}

export interface PendingProposal {
  id: string
  title: string
  tier: 'requirement' | 'system_design' | 'decision'
  version?: number
  origin_type: 'task' | 'session' | 'drift' | 'operator'
  origin_id?: string
  proposed_at: string
  /** Whole seconds since proposed_at at the read's clock; absent when the
   * proposal has no proposed time or the response predates the field. */
  age_seconds?: number
}

export interface PendingProposalsResponse {
  items: PendingProposal[]
  attention: {
    task_count: number
    pending_proposal_count: number
    operator_decisions: number
    total: number
  }
}

// The server's next action for a task (component-next-action, Public surfaces;
// DEC-61). Mirrors internal/nextaction: every surface renders these fields and
// derives none of them.
export type NextActionActor = 'none' | 'operator' | 'factory' | 'agent' | 'dependency'

export interface NextActionChoice {
  id: string
  label: string
  effect: string
  method: string
  path: string
  capability: string
  allowed: boolean
}

export interface NextActionBlocker {
  task_id: string
  title: string
  state: string
}

export interface NextActionOrder {
  id: string
  stage: string
  state: string
  queue_deadline: string | null
  execution_deadline: string | null
  lease_expires_at: string | null
  recovery_refusal?: string
}

export interface NextActionAttempt {
  harness?: string
  model?: string
  user?: string
  claimed_by?: string
  session_id?: string
  attempt_id?: string
  claimed_at: string | null
  last_check_in: string | null
  lease_expires_at: string | null
  progress?: string
  elapsed_seconds: number
}

export interface NextActionDetails {
  gate_kind?: string
  reason_code?: string
  stall_reason?: string
  release_outcome?: string
  order_ids?: string[]
  checkpoint?: string
  pending_proposals?: {
    tier: string
    id: string
    version?: number
    supersedes?: string
    can_confirm?: boolean
    confirm_withheld_reason?: string
  }[]
  secondary?: { kind: string; reason_code?: string }[]
  refusals?: { choice: string; text: string; code?: string }[]
  merge_readiness?: string
  // Each check a check_hold names, or what a merging task waits on, and why
  // (component-next-action, The statement). The URL is how an operator reruns it.
  checks?: NextActionCheck[]
  check_hold_reason?: string
  check_read_failure?: string
  check_remedy?: string
  // Row 11's disposition set: one entry for each attempt that needs an
  // answer, in the server's order (component-next-action invariant 15).
  dispositions?: NextActionDisposition[]
  finding_dispute?: FindingDisputeDetails
  // Present on the two recovery stops only, a zero count and an empty text
  // included (component-next-action).
  recovery_count?: number
  last_failure?: string
  // Present only on a kit_change: the change to approved checks that a person
  // must decide. Both decisions name these commits and this digest.
  kit_change?: NextActionKitChange
}

export interface NextActionKitChange {
  kits: string[]
  base_sha: string
  head_sha: string
  change_digest: string
}

// GET /v1/workspaces/{workspace_id}/tasks/{id}/verification-kit-changes: what
// the task's pull request does to the approved kits of its repository.
export interface VerificationKitChanges {
  task_id: string
  state: string
  message: string
  base_sha: string
  head_sha: string
  change_digest: string
  kits: VerificationKitChangeSummary[]
}

export interface VerificationKitChangeSummary {
  kit_id: string
  exercises: string[]
  paths: string[]
  changes: { kind: string; name: string; change: string; renamed_to?: string }[]
}

export interface FindingDisputeDetails {
  head_sha?: string
  rationale?: string
  review_round?: number
}

export type FindingAdjudicationResolution = 'upheld' | 'overruled' | 'wont_fix'

export interface FindingAdjudication {
  finding_id: string
  resolution: FindingAdjudicationResolution
  rationale: string
}

export interface FindingLedgerEntry {
  finding_id: string
  task_id: string
  review_work_order_id: string
  review_round: number
  review_seat: number
  severity: string
  location?: string
  ac_ref?: string
  problem: string
  requested_fix: string
  reopens_finding_id?: string
  reopen_evidence?: string
  status: string
  disposition_status?: string
  fix_commit_sha?: string
  fix_evidence?: string
  disposition_reason?: string
  operator_resolution?: string
  operator_rationale?: string
  operator_actor_id?: string
  path_matched?: boolean
  created_at: string
  updated_at: string
}

export interface NextActionCheck {
  name: string
  state: string
  url?: string
}

// One attempt of a verify order's disposition set. The client copies the
// four binding fields into its recovery request and shows subject and state.
export interface NextActionDisposition {
  context_id: string
  run_id: string
  operation_ids: string[]
  input_digest: string
  // kit:<kit-id>/<exercise-id> or ordinary:<obligation-id>
  subject: string
  state: string
}

// The operator's answer for one attempt of the disposition set.
export type DispositionAnswer = 'applied' | 'not_applied'

export interface NextActionCompact {
  label: string
  actor: NextActionActor
  kind: string
  judgment: boolean
  summary: string
  deadline: string | null
  blocked_by?: NextActionBlocker[]
  // Open tasks waiting on this one (component-next-action invariant 13).
  blocks?: NextActionBlocker[]
}

export interface NextAction extends NextActionCompact {
  question?: string
  choices: NextActionChoice[]
  if_ignored?: string
  current_order?: NextActionOrder
  attempt?: NextActionAttempt
  details: NextActionDetails
}

export type InboxBand = 'decisions' | 'feedback' | 'blocked' | 'automatic'

// One GET /v1/next-actions item: a task item carries `task` and its compact
// next action; a document proposal carries `kind: 'document_proposal'` and
// `proposal`; a report from production carries `kind: 'feedback_report'` and
// the served `report` (component-feedback-reports invariant 19). The server
// orders the list.
export interface InboxItem {
  kind?: 'document_proposal' | 'feedback_report'
  band: InboxBand
  task?: Task
  next_action?: NextActionCompact
  pull_request?: InboxPullRequest
  serves?: string[]
  recommendation?: string
  no_judgment_needed?: boolean
  proposal?: PendingProposal
  /** The served report of a `feedback_report` item. Its text is untrusted data. */
  report?: FeedbackReport
  /** Server copy for a document proposal (component-next-action invariant 17). */
  label?: string
  question?: string
  if_ignored?: string
  sentence?: string
  blockers?: NextActionBlocker[]
  deadline?: string | null
  last_event_at?: string
}

// A task item's recorded pull request: the latest pull_request.opened. The
// task's GitHub issue stays on `task.github` (component-next-action invariant 25).
export interface InboxPullRequest {
  url: string
  number?: number
  repository?: string
}

export interface FactoryAct {
  id: number
  task_id: string
  kind: string
  at: string
  automatic: boolean
  summary?: string
}

export interface NextActionsPage {
  items: InboxItem[]
  acts: FactoryAct[]
  total: number
  limit: number
  offset: number
}

export interface WorkOrder {
  audit_available?: boolean
  id: string
  task_id: string
  job_id: string
  stage: 'spec' | 'implement' | 'verify' | 'review' | 'risk'
  state: 'queued' | 'claimed' | 'submitted' | 'completed' | 'cancelled' | 'stale' | 'timed_out'
  claimable: boolean
  blocking_task_ids?: string[]
  assignee?: TaskAssignee
  unsatisfiable_task_ids?: string[]
  claimed_by?: string
  session_id?: string
  attempt_id?: string
  agent?: string
  model?: string
  review_round?: number
  review_seat?: number
  reason_code?: string
  review_kind?: 'refresh'
  review_scope?: 'delta' | 'full'
  baseline_sha?: string
  head_sha?: string
  // What a risk order rates, on the work-order list read only. Task detail
  // reads it from risk.orders (req-risk-based-review AC-11.2).
  risk_subject?: RiskOrderSubject
  required_model?: string
  required_harness?: string
  required_effort?: 'low' | 'medium' | 'high'
  required_harness_config?: Record<string, unknown>
  execution_timeout?: string
  model_enforcement?: 'worker-pinned' | 'self-reported'
  lease_expires_at?: string
  queue_entered_at: string
  queue_deadline: string
  execution_started_at?: string
  execution_deadline?: string
  last_attempt_id?: string
  last_attempt_outcome?: 'child_failure' | 'stalled' | 'released' | 'cancelled' | 'expired' | 'preempted'
  last_failure_category?: 'provider_usage_limit' | string
  last_failure_message?: string
  last_failure_detail?: string
  last_failure_exit_status?: number
  last_failure_at?: string
  automatic_retry_count?: number
  next_retry_at?: string
  retry_suppressed?: boolean
  retry_suppression_reason?: string
  redispatch_count: number
  operator_direction?: string
  checkpoint?: WorkOrderCheckpoint
  progress?: string
  // Historical reported cost only; usage reports no longer carry cost.
  cost_usd?: number
  tokens_in: number
  tokens_out: number
  usage_reported: boolean
  self_reported: boolean
  rate_limit?: RateLimitStatus
  rate_limit_observed_at?: string
  last_agent_activity_at?: string
  last_agent_activity_label?: string
  created_at?: string
  updated_at?: string
}

export interface WorkOrderCheckpoint {
  decision_request?: string
  class?: 'authority_conflict' | string
  citations?: WorkOrderCheckpointCitation[]
  /** The direction the order clock would record, present only once every
   * citation has a confirmed answer and no cited item has a pending proposal. */
  suggested_direction?: string
  verification?: WorkOrderVerificationCheckpoint
}

// component-verification-service: the sealed verify checkpoint's
// context reference. It never makes the order review-eligible.
export interface WorkOrderVerificationCheckpoint {
  context_id: string
  head_sha: string
  reason: string
  required_action: string
  summary?: string
  grounds: WorkOrderVerificationCheckpointGround[]
  operation_ids?: string[]
}

export interface WorkOrderVerificationCheckpointGround {
  kind:
    | 'attempt_blocked'
    | 'attempt_waiting'
    | 'attempt_timed_out'
    | 'attempt_cancelled'
    // Read-only history: a checkpoint stored before server grants were removed
    // (DEC-175(4)). No current verifier records this kind.
    | 'missing_grant'
    | 'admission_refused'
    | 'operation_unresolved'
  subject: VerificationSubjectRef
  attempt_id?: string
  explanation?: string
  permissions?: WorkOrderVerificationCheckpointPermission[]
  evidence_ids?: string[]
  operation_ids?: string[]
  truncated?: boolean
  server_verified: boolean
}

export interface WorkOrderVerificationCheckpointPermission {
  kind: string
  target_binding?: string
  path?: string
}

export type WorkOrderCheckpointCitation = WorkOrderCheckpointDocumentCitation | WorkOrderCheckpointDecisionCitation

export interface WorkOrderCheckpointDocumentCitation {
  document_id: string
  document_kind: 'requirement' | 'system_design'
  document_title: string
  cited_version: number
  statement_or_section_id?: string
  current_confirmed_version: number
  newer_confirmed: boolean
  pending_proposals: WorkOrderCheckpointPendingProposal[]
}

// A decision has no versions. Its confirmed replacement answers the citation
// (component-work-orders rule 9; DEC-199).
export interface WorkOrderCheckpointDecisionCitation {
  document_id: string
  document_kind: 'decision'
  document_title: string
  statement_or_section_id?: string
  confirmed_successor_id?: string
  newer_confirmed: boolean
  pending_proposals: WorkOrderCheckpointDecisionProposal[]
}

export interface WorkOrderCheckpointPendingProposal {
  id: string
  title: string
  tier: 'requirement' | 'system_design'
  version?: number
  origin_type: 'task' | 'session' | 'drift' | 'operator'
  origin_id?: string
  proposed_at: string
}

// A proposed replacement of a cited decision. The server states whether its
// confirm route can still accept it.
export interface WorkOrderCheckpointDecisionProposal {
  id: string
  title: string
  tier: 'decision'
  version?: undefined
  origin_type: 'task' | 'session' | 'drift' | 'operator'
  origin_id?: string
  proposed_at: string
  supersedes: string
  can_confirm: boolean
  confirm_withheld_reason?: string
}

export interface Artifact {
  id: string
  workspace: string
  name: string
  content_type: string
  size_bytes: number
  role: 'task_context' | 'generated_audit' | 'generated_output' | 'verification_evidence'
  task_id?: string
  requirement_id?: string
  planning_session_id?: string
  download_url?: string
  created_at: string
}

export interface ReferenceDocument {
  id: string
  workspace: string
  name: string
  current_version: number
  deleted: boolean
  /** The zero time on a live document, so read `deleted` first. */
  deleted_at: string
  created_at: string
  updated_at: string
}

export interface ReferenceDocumentVersion {
  document_id: string
  workspace: string
  version: number
  filename: string
  content_type: string
  content: string
  supersedes_version?: number
  created_by: string
  created_at: string
}

export interface RequirementStatement {
  id: string
  statement: string
  user_story?: { as_a: string; i_want: string; so_that: string }
  acceptance_criteria?: Array<{ id: string; statement: string }>
}

export interface Requirement {
  id: string
  slug: string
  title: string
  current_version?: number
  // The confirmed parent. It is absent for a requirement at the top level and
  // for one with no confirmed version.
  parent_id?: string
  statement_high_water_mark: number
  archived: boolean
  archived_by?: string
  archived_at?: string
  archive_reason?: string
  archive_note?: string
  superseded_by?: string[]
  workspace: string
  created_at: string
  updated_at: string
}

// What a version states beside its Markdown. In a request, an absent field
// keeps the confirmed value, and an empty list clears it. An older server
// sends none of these fields.
export interface RequirementMetadata {
  format?: 'legacy' | 'story'
  related_requirement_ids?: string[]
  legacy_replacements?: RequirementReplacement[]
}

export interface RequirementReplacement {
  source_id: string
  target_requirement_id: string
  target_criterion_id?: string
  target_version?: number
}

export interface RequirementVersion extends RequirementMetadata {
  // The parent this version gives the requirement, which a pending version
  // does not share with the document until a person confirms it.
  parent_id?: string
  dismissal_note?: string
  requirement_id: string
  version: number
  content: string
  statements: RequirementStatement[]
  // Size sentences on a pending version of the detail read only (DEC-188).
  size_warnings?: string[]
  origin: 'chat' | 'drift_amendment' | 'feature_migration' | 'operator' | 'implementation'
  origin_session_id?: string
  origin_task_id?: string
  origin_drift_id?: string
  derived_from?: RequirementDerivation
  confirmed: boolean
  confirmed_by?: string
  confirmed_at?: string
  retired: boolean
  retired_by?: string
  retired_at?: string
  retired_by_version?: number
  workspace: string
  created_at: string
}

export interface RequirementDerivation {
  document_id: string
  version: number
  section_anchor: string
  target_id: string
}

/** The artifact a session declares it is working toward. */
export type PlanningSessionGoal = 'requirement' | 'system_design' | 'blueprint' | 'bundle' | 'open'

export interface PlanningBundle {
  id: string
  session_id: string
  title: string
  documents: Array<{
    kind: 'requirement' | 'system_design' | 'decision'
    id: string
    version?: number
    title?: string
    status?: string
  }>
  tasks: Array<{
    member_id: string
    created_task_id: string
    title: string
    body: string
    repo: string
    base_branch?: string
    depends_on?: string[]
    context?: { requirement_ids?: string[]; system_design_ids?: string[] }
  }>
  status: 'pending' | 'approved' | 'rejected'
  workspace: string
  decided_by?: string
  created_at: string
  decided_at?: string
}

export interface PlanningSession {
  id: string
  title?: string
  status: 'active' | 'finalized' | 'abandoned'
  /** Declared once at creation; sessions predating the goal read as `open`. */
  goal?: PlanningSessionGoal
  system_design_context_id?: string
  produced_system_design_id?: string
  produced_bundle_id?: string
  requirement_context_id?: string
  promotion?: RequirementDerivation
  produced_requirement_id?: string
  produced_task_id?: string
  transcript_artifact_id?: string
  model?: string
  effort?: string
  exploration_output_tokens?: number
  exploration_tokens_used?: number
  primary_repo?: string
  pinned_revisions?: Record<string, string>
  workspace: string
  created_at: string
  updated_at: string
  finalized_at?: string
}

export interface PlanningMessage {
  session_id: string
  seq: number
  role: 'user' | 'assistant' | 'system' | 'tool'
  content: string
  parts?: PlanningMessagePart[]
  workspace: string
  created_at: string
}

export interface PlanningMessagePart {
  type: string
  text?: string
  delta?: string
  toolName?: string
  toolCallId?: string
  state?: string
  input?: unknown
  output?: unknown
  errorText?: string
  [key: string]: unknown
}

// One confirmed requirement link on the requirement detail: the linked task's
// ID, title, and state, and its latest plan version's number and approval
// flag. The detail carries no task body and no plan content.
export interface BlueprintLineage {
  task: Pick<Task, 'id' | 'title' | 'state'>
  spec?: Pick<SpecVersion, 'version' | 'approved'>
}

// The blueprint presentation surface. An anchor is an intent
// artifact derived from existing parent/child relations, never a stored
// entity, so this projection is read-only by construction.
export type BlueprintDeliveryState = 'in_delivery' | 'completed' | 'cancelled'

export interface BlueprintDelivery {
  state: BlueprintDeliveryState
  total: number
  merged: number
  closed: number
  open: number
}

export interface BlueprintChild extends TaskRelation {
  repo?: string
  summary?: string
  depends_on?: string[]
}

export interface BlueprintRequirementRef {
  id: string
  slug: string
  title: string
}

export interface BlueprintView {
  task: Task
  spec?: SpecVersion
  governing_version: number
  children: BlueprintChild[]
  delivery: BlueprintDelivery
  serves: BlueprintRequirementRef[]
  events: TaskEvent[]
  artifacts: Artifact[]
  planning_session?: PlanningSession
}

export interface RequirementView {
  requirement: Requirement
  current_version?: RequirementVersion
  pending_versions: RequirementVersion[]
  serving_blueprints: BlueprintLineage[]
  serving_tasks?: Array<Pick<Task, 'id' | 'title' | 'state'>>
  planning_sessions: PlanningSession[]
  artifacts: Artifact[]
  staleness?: RequirementStaleness
  migrated_seed: boolean
  confirmation_eligible: boolean
}

export interface RequirementSummary {
  requirement: Requirement
  current_version?: RequirementVersionSummary
  pending_version_count: number
  serving_tasks: Array<Pick<Task, 'id' | 'title' | 'state'>>
  staleness: RequirementStaleness
  confirmation_eligible: boolean
}

export type RequirementVersionSummary = Pick<
  RequirementVersion,
  | 'requirement_id'
  | 'version'
  | 'origin'
  | 'origin_task_id'
  | 'confirmed'
  | 'confirmed_by'
  | 'confirmed_at'
  | 'created_at'
  | 'format'
  | 'related_requirement_ids'
>

export interface RequirementStaleness {
  delivery_after_intent: boolean
  partial_evaluation: boolean
  deliveries: RequirementDelivery[]
  active_drift: RepositoryDrift[]
}

export interface RequirementDelivery {
  signal_id: string
  task_id: string
  delivery_event_id: number
  event_kind: string
  label: string
  url?: string
  at: string
  pinned_version?: number
  current_version?: number
  needs_attention: boolean
  reasons: string[]
  follow_up?: {
    task_id: string
    title: string
    state: Task['state']
  }
}

export interface GovernedScope {
  repository: string
  paths: string[]
}
export interface SystemDesign {
  id: string
  slug: string
  title: string
  category: string
  current_version?: number
  archived: boolean
  archived_by?: string
  archived_at?: string
  archive_reason?: string
  archive_note?: string
  superseded_by?: string[]
  workspace: string
  created_at: string
  updated_at: string
}
// The archive answer is the document plus advice. It lists the active decisions
// that the design cites and that name no requirement and no code path. When the
// server could not check them, it says so and sends no list.
export interface ArchivedSystemDesign extends SystemDesign {
  unlinked_decision_ids?: string[]
  decision_links_unchecked?: boolean
}
export interface SystemDesignVersion {
  dismissal_note?: string
  document_id: string
  version: number
  content: string
  governs: GovernedScope[]
  // Size sentences on a pending version of the detail read only (DEC-188).
  size_warnings?: string[]
  origin: 'planning_session' | 'implementation_deliberation' | 'operator'
  origin_session_id?: string
  origin_task_id?: string
  confirmed: boolean
  confirmed_by?: string
  confirmed_at?: string
  dismissed: boolean
  dismissed_by?: string
  dismissed_at?: string
  workspace: string
  created_at: string
}
export interface SystemDesignView {
  document: SystemDesign
  current_version?: SystemDesignVersion
  pending_versions: SystemDesignVersion[]
  versions: SystemDesignVersion[]
  drift: RepositoryDrift[]
}
export type SystemDesignVersionSummary = Omit<SystemDesignVersion, 'content' | 'governs'>
export interface SystemDesignSummary {
  document: SystemDesign
  current_version?: SystemDesignVersionSummary
  pending_versions: SystemDesignVersionSummary[]
  pending_version_count: number
  drift_count: number
}
export type DecisionParty = 'human' | 'factory'
export interface DecisionGovernedScope {
  repository: string
  paths: string[]
}
export interface Decision {
  id: string
  statement: string
  context: string
  alternatives_rejected: string
  status: 'proposed' | 'confirmed' | 'dismissed' | 'superseded'
  // Size sentences on a proposed decision of the detail read only (DEC-188).
  size_warnings?: string[]
  origin: 'planning_session' | 'implementation_deliberation' | 'operator'
  origin_task_id?: string
  origin_session_id?: string
  supersedes?: string
  confirmed_by?: string
  confirmed_at?: string
  dismissed_by?: string
  dismissed_at?: string
  superseded_by?: string
  // An older record can lack every field from here to the lifecycle.
  kind?: 'standard' | 'architecture'
  summary?: string
  requirement_ids?: string[]
  governs?: DecisionGovernedScope[]
  // The author never changes. The owner moves from factory to human when a
  // person adopts the decision.
  author_kind?: DecisionParty
  owner_kind?: DecisionParty
  adopted_by?: string
  adopted_at?: string
  lifecycle?: 'pending' | 'active' | 'lapsed'
  sweep: {
    clean: boolean
    entries: DecisionSupersessionSweepEntry[]
  }
  workspace: string
  created_at: string
}
export interface DecisionSupersessionSweepEntry {
  decision_id: string
  superseded_decision_id: string
  document_id: string
  document_tier: 'requirement' | 'system_design' | 'reference_document'
  status: 'open' | 'dismissed' | 'auto_cleared'
  detected_by: string
  detected_at: string
  resolved_by?: string
  resolved_at?: string
}
// GET /v1/decision-citations: one item per pair of a workspace decision and a
// live document whose current confirmed version names it as a whole token.
export interface DecisionCitation {
  decision_id: string
  tier: 'requirement' | 'system_design'
  document_id: string
  title: string
  version: number
}
export interface DecisionCitationList {
  items: DecisionCitation[]
}

export interface DocumentEventPage {
  events: TaskEvent[]
  total: number
  limit: number
  offset: number
  snapshot_id: number
}

// Workspace verification kit registry (component-verification-kit-contract).
export type VerificationKitRepositoryState = 'ok' | 'no_manifest' | 'invalid' | 'unavailable'
export type VerificationKitUnavailableReason =
  | 'no_app'
  | 'permission'
  | 'unknown_revision'
  | 'truncated'
  | 'rate_limited'
  | 'transport'
export type VerificationKitStatus = 'current' | 'behind' | 'pending' | 'unresolved' | 'unpinned' | 'invalid'
export type VerificationKitPinStatus = 'current' | 'behind' | 'pending' | 'unresolved'

export interface VerificationKitDiagnostic {
  path: string
  message: string
}

export type VerificationKitPinKind = 'requirement' | 'acceptance_criterion' | 'system_design'

export interface VerificationKitPin {
  kind: VerificationKitPinKind
  // An acceptance criterion pin names the requirement that holds the criterion.
  document_id: string
  version: number
  acceptance_criterion_id?: string
  status: VerificationKitPinStatus
  // `criterion_missing` when the requirement resolves without the criterion.
  reason?: string
  current_version?: number
}

export interface VerificationKitExercise {
  id: string
  description: string
  stages: string[]
  kind: string
  prerequisites: Array<{ id: string; kind: string; environment_binding: string }>
  permissions: Array<{ kind: string; target_binding?: string; path?: string }>
  required_assertions: Array<{ id: string; description: string }>
  retry_policy: string
  safety_basis: string
  operations: Array<{ id: string; target_binding: string }>
  evidence_outputs: Array<{ type: string; schema_version: number; minimum_items: number }>
  supports: Array<{ document_id: string; version: number; acceptance_criterion_id: string }>
}

export interface VerificationKit {
  id: string
  name: string
  version: string
  description: string
  path: string
  digest: string
  stages: string[]
  status: VerificationKitStatus
  pins: VerificationKitPin[]
  diagnostics: VerificationKitDiagnostic[]
  exercises: VerificationKitExercise[]
  // Whether a person approved exactly this content. It is separate from
  // `status`, which says whether the pins fit the confirmed documents.
  approval?: { state: string; proposal_id?: string }
}

export type VerificationKitProposalState = 'pending' | 'approved' | 'rejected'

export interface VerificationKitTarget {
  kind: VerificationKitPinKind
  document_id: string
  version: number
  acceptance_criterion_id?: string
  title: string
  statement?: string
}

// One proposed kit with the single decision on it. An approval covers exactly
// this digest with exactly this text.
export interface VerificationKitProposal {
  id: string
  workspace_id: string
  repository: string
  source_sha: string
  kit_id: string
  kit_digest: string
  scenario: string
  expected_result: string
  targets: VerificationKitTarget[]
  proposed_by: string
  created_at: string
  state: VerificationKitProposalState
  decided_by?: string
  decided_at?: string
  decision_reason?: string
}

export interface VerificationKitProposalPage {
  items: VerificationKitProposal[]
  total: number
  limit: number
  offset: number
}

export interface VerificationKitRepository {
  repository: string
  base: string
  commit_sha: string
  state: VerificationKitRepositoryState
  reason?: VerificationKitUnavailableReason
  schema_version?: number
  diagnostics: VerificationKitDiagnostic[]
  kits: VerificationKit[]
}

export interface VerificationKitRegistry {
  repositories: VerificationKitRepository[]
}

// GET /v1/tasks/{id}/flow (component-next-action, Public surfaces; component-http-api,
// Next-action and task-flow reads): the task's position on its stage path,
// folded on the server from its events. The client draws it and derives
// nothing from events itself (req-operator-next-action AC-7.7).
export type TaskFlowStatus = 'done' | 'in_progress' | 'waiting' | 'needs_operator' | 'off' | 'upcoming'

export type TaskFlowStageId = 'triage' | 'spec' | 'implement' | 'verify' | 'review' | 'merge'

// A flow stage's current-attempt block (component-next-action, Public surfaces):
// who holds the current attempt and how fresh it is.
export interface TaskFlowAttemptView {
  harness?: string
  model?: string
  user?: string
  claimed_by?: string
  session_id?: string
  attempt_id?: string
  claimed_at: string | null
  last_check_in: string | null
  lease_expires_at: string | null
  progress?: string
  elapsed_seconds: number
}

export interface TaskFlowAttempt {
  order_id: string
  attempt_id: string
  started_at: string | null
  ended_at: string | null
  outcome: string
  superseded: boolean
  auto: boolean
}

export interface TaskFlowStage {
  id: TaskFlowStageId
  // The node's name on the chart: Triage, Plan, Implement, Verify, Review, and
  // Merge, which the server names Merged once its row is done.
  label: string
  // Null when the stage has no gate or the frozen policy turned it off.
  gate: 'plan_approval' | 'merge_approval' | null
  // "Plan approval" on spec and "Merge approval" on merge, also when off;
  // empty on every other row.
  gate_label: string
  // The gate's own mark, independent of the row status: non-null on exactly
  // the spec and merge rows. needs_operator only when the next action is that
  // gate's decision.
  gate_status: TaskFlowStatus | null
  gate_status_label: string
  gate_status_text: string
  status: TaskFlowStatus
  // Server-stated copy, printed as sent. missed_check_in is empty unless the
  // current attempt's lease is past due.
  description: string
  status_label: string
  status_text: string
  missed_check_in: string
  // Whether the recorded path has reached the stage node and the gate node.
  traversed: boolean
  gate_traversed: boolean
  attempts: TaskFlowAttempt[]
  current_attempt: TaskFlowAttemptView | null
}

export interface TaskFlowLoop {
  from: TaskFlowStageId
  to: TaskFlowStageId
  count: number
  // The server's "sent back ×N".
  label: string
}

export interface TaskFlowBlocker {
  task_id: string
  title: string
  state: string
}

export type TaskFlowSideName = 'blocked_by' | 'retrying' | 'parked' | 'closed' | 'agent_question'

export interface TaskFlowSide {
  blocked_by: TaskFlowBlocker[]
  // attempt and of count the same thing; of is null when no limit is
  // recorded and is never defaulted on the client.
  retrying: { attempt: number; of: number | null } | null
  parked: boolean
  closed: boolean
  agent_question: boolean
  // One server label per present side state, none for an absent one.
  labels: Partial<Record<TaskFlowSideName, string>>
}

// The chart's remaining server copy: the legend, a label for every side state
// whether present or not, and the skipped, bypass and from-any-step labels.
export interface TaskFlowDisplay {
  legend: { status: TaskFlowStatus; label: string }[]
  side_labels: Record<TaskFlowSideName, string>
  skipped_label: string
  plan_bypass_label: string
  from_any_step_label: string
}

// The next-action statement (component-next-action, Public surfaces), embedded
// unchanged. Only the fields the flow reads are typed here; the Inbox, Board,
// and task-detail surfaces own the rest of the statement.
export interface TaskFlowNextAction {
  label: string
  actor: string
  kind: string
  summary: string
}

export interface TaskFlowRaw {
  state: string
  next_stage: string
  recovery_stage: string
  gate_kind: string
  order_ids: string[]
}

export interface TaskFlow {
  stages: TaskFlowStage[]
  loops: TaskFlowLoop[]
  side: TaskFlowSide
  // The stage present side states connect to, or null.
  current_stage: TaskFlowStageId | null
  // The instant the server folded the flow at.
  as_of: string
  display: TaskFlowDisplay
  next_action: TaskFlowNextAction
  raw: TaskFlowRaw
}

// Environments (component-environments, Public surfaces). The rows of
// `GET /v1/environments` in the shape internal/httpapi/feedback_signals.go
// writes: the environment record, its keys that are not revoked, and the
// listening state, last signal, and newest unresolved version
// (component-production-feedback invariant 21).
export type EnvironmentVersionRuleKind = 'commit_pattern' | 'tag_template'

export interface EnvironmentVersionRule {
  kind: EnvironmentVersionRuleKind
  text: string
}

export interface EnvironmentKey {
  id: string
  label: string
  created_by: string
  created_at: string
  last_used_at: string | null
}

// The answer to issuing a key, the only answer that holds its value
// (component-environments invariant 11). The dashboard keeps it only in the
// mounted key dialog's state.
export interface IssuedEnvironmentKey extends EnvironmentKey {
  value: string
}

export interface EnvironmentUnresolvedVersion {
  service: string
  repository?: string
  commit?: string
  version?: string
  deployed_at: string
  reason: string
}

export interface EnvironmentRecord {
  id: string
  name: string
  tracked_branches: Record<string, string> | null
  github_environments: string[] | null
  version_rule: EnvironmentVersionRule | null
  timing_window_minutes: number
  archived: boolean
  // A link for people, '' for none.
  preview_url: string
  // Whether Conveyor files fix tasks by itself. Only its own route changes it.
  auto_fix_enabled: boolean
  created_by: string
  created_at: string
  keys: EnvironmentKey[] | null
}

export interface EnvironmentRow extends EnvironmentRecord {
  // Absent when the answer states no listening state. The dashboard then
  // shows no watcher state, never a false one.
  listening?: boolean
  last_signal_at: string | null
  newest_unresolved: EnvironmentUnresolvedVersion | null
}

// The body of a create or edit. An omitted field stays unchanged on edit, and
// an explicit null version_rule clears the rule.
export interface EnvironmentInput {
  name?: string
  tracked_branches?: Record<string, string>
  github_environments?: string[]
  version_rule?: EnvironmentVersionRule | null
  timing_window_minutes?: number
  archived?: boolean
  // '' clears the link.
  preview_url?: string
}

export type EnvironmentProposalKind =
  | 'create_environment'
  | 'update_environment'
  | 'issue_key'
  | 'revoke_key'
  | 'deploy_pipeline'
  | 'watcher_binding'

// The proposed fields. A field that the proposal does not change is left out.
export interface EnvironmentProposalPayload extends Omit<EnvironmentInput, 'tracked_branches' | 'github_environments'> {
  tracked_branches?: Record<string, string> | null
  github_environments?: string[] | null
  label?: string
  key_id?: string
  repository?: string
  pipeline?: string
  service?: string
  config_references?: string[]
}

// One row of `GET /v1/environment-proposals`. A decision repeats `digest`, so it
// applies only to the content that the person read.
export interface EnvironmentProposal {
  id: string
  workspace_id: string
  kind: EnvironmentProposalKind | string
  environment_id?: string
  payload: EnvironmentProposalPayload
  digest: string
  proposed_by: string
  created_at: string
  state: 'pending' | 'approved' | 'rejected' | string
  decided_by?: string
  decided_at?: string
  decision_reason?: string
  result_environment_id?: string
  result_key_id?: string
}

export interface EnvironmentProposalPage {
  items: EnvironmentProposal[]
  total: number
  limit: number
  offset: number
}

// The answer to a decision. Only the first approval of a key holds `key`.
export interface EnvironmentProposalOutcome extends EnvironmentProposal {
  key?: IssuedEnvironmentKey
}

export interface EnvironmentSuggestion {
  github_environment: string
  repository: string
  last_reported_at: string
}

// Live status (component-production-feedback invariants 16 to 18).
export type LiveStatus = 'live' | 'not_live_yet' | 'no_longer_live' | 'unknown'

export interface LiveEnvironmentRef {
  id: string
  name: string
}

// One entry of `environment_previews` on a task, crate, or verification read.
export interface EnvironmentPreview extends LiveEnvironmentRef {
  preview_url: string
}

// One merged task's status in one relevant environment on
// `GET /v1/tasks/{id}`.
export interface TaskEnvironmentStatus {
  environment: LiveEnvironmentRef
  status: LiveStatus | string
  services: string[] | null
  live_since: string | null
  on_tracked_branch?: boolean
  as_of: string | null
}

// The live status that the task read serves for a merged task: its lines and
// whether a status is left out because an answer is not stored yet
// (component-production-feedback, Public surfaces; invariant 20).
export interface TaskLiveStatusAnswer {
  environments: TaskEnvironmentStatus[]
  environments_pending: boolean
  // Served for a task in any state.
  environment_previews: EnvironmentPreview[]
}

export interface CrateEnvironmentLine {
  environment: LiveEnvironmentRef
  live_task_count: number
  merged_task_count: number
  newest_live_at: string | null
  listening?: boolean
  last_signal_at: string | null
  as_of: string | null
  // The open reports of this environment that belong to the crate
  // (component-feedback-reports invariant 23). An absent count is 0.
  open_report_count?: number
}

// Feedback reports (component-feedback-reports v4, Public surfaces). Every
// text field is untrusted data that a page prints as plain text
// (invariant 5). The page prints what the served report holds and derives
// no state of its own (invariant 21).
export type FeedbackReportKind = 'error' | 'alert' | 'message'
export type FeedbackReportState = 'open' | 'closed'
export type FeedbackReportLinkState = 'possible' | 'confirmed'

export interface FeedbackReportEnvironment {
  id: string
  name: string
  listening: boolean
  last_signal_at: string | null
}

// The type a person chose for a reply message.
export type FeedbackReportMessageType = 'problem' | 'request'

// The reply link a reply message came through: its ID, whether it is revoked
// now, and the crate it belongs to (component-feedback-reports v9 invariant
// 36). It still names that crate after a person removes the report's link to
// the crate.
export interface FeedbackReportReply {
  link_id: string
  link_revoked: boolean
  crate: FeedbackReportCrateRef
}

export interface FeedbackReportVersion {
  repository: string | null
  commit: string | null
  version: string | null
}

export interface FeedbackReportClosed {
  at: string
  by: string
  reason: string
}

export interface FeedbackReportCrateRef {
  id: string
  name: string
}

export interface FeedbackReportTaskRef {
  id: string
  title: string
}

export interface FeedbackReportLinkTask extends FeedbackReportTaskRef {
  crate: FeedbackReportCrateRef | null
}

export interface FeedbackReportDeploy {
  service: string
  version: FeedbackReportVersion
  deployed_at: string
  source: string
}

// One piece of evidence: `line` with the file, the line, and the commit that
// last changed it, or `timing` with the deploy (invariants 12 and 13).
export interface FeedbackReportEvidence {
  kind: 'line' | 'timing' | string
  file?: string
  line?: number
  commit?: string
  service?: string
  version?: FeedbackReportVersion
  deployed_at?: string
  source?: string
  elapsed_minutes?: number
  prior_signal_at?: string
}

export interface FeedbackReportLink {
  id: string
  state: FeedbackReportLinkState | string
  task?: FeedbackReportLinkTask
  crate?: FeedbackReportCrateRef
  evidence: FeedbackReportEvidence[]
  confirmed_by?: string
  confirmed_at?: string
}

export type FeedbackReportNoteKind =
  | 'too_many_tasks'
  | 'no_task_deploy'
  | 'deploy_not_compared'
  | 'file_not_found'
  | 'commit_unresolved'
  | 'not_checked'

export interface FeedbackReportNote {
  kind: FeedbackReportNoteKind | string
  deploy?: FeedbackReportDeploy
  task_count?: number
  rule?: 'line' | 'timing' | string
  reason?: string
  file?: string
  commit?: string
}

export interface FeedbackReport {
  id: string
  kind: FeedbackReportKind | string
  key: string
  summary: string
  // Null for a reply message: a message that a person sent through a crate's
  // reply link has no environment (component-feedback-reports v9 invariant
  // 35). A report is a reply message by this null alone, never by its kind.
  environment: FeedbackReportEnvironment | null
  // Served for a reply message alone, and left out for every other report
  // (component-feedback-reports v9, Public surfaces).
  message_type?: FeedbackReportMessageType | string
  reply?: FeedbackReportReply
  service: string | null
  count: number
  first_seen: string
  last_seen: string
  file: string | null
  line: number | null
  first: FeedbackReportVersion
  latest: FeedbackReportVersion
  state: FeedbackReportState | string
  closed: FeedbackReportClosed | null
  reopened_at: string | null
  in_inbox: boolean
  // Served only while the open report is in the Inbox, and left out
  // otherwise (component-feedback-reports invariant 19).
  in_inbox_since?: string
  in_inbox_reason?: FeedbackReportInboxReason | string
  links: FeedbackReportLink[]
  links_pending: boolean
  notes: FeedbackReportNote[]
  fix_task: FeedbackReportTaskRef | null
  // Left out when the report has no fix task (invariant 30). A server older
  // than the dashboard leaves it out too.
  fix_status?: FeedbackFixStatus
  // The time of the return to the Inbox for the current fix task, or null
  // (invariant 32). Optional, so an older server that leaves it out reads safely.
  came_back_at?: string | null
  // True while Conveyor files no more automatic fixes for the report. A later
  // reopening can be the Inbox reason while this stays true. Both are optional,
  // so an older server that leaves them out reads safely.
  auto_fix_paused?: boolean
  auto_fix_failure_count?: number
  created_at: string
}

// Why an open report is in the Inbox (component-feedback-reports invariant 19).
export type FeedbackReportInboxReason = 'new' | 'reopened' | 'came_back' | 'auto_fix_paused'

export type FeedbackFixState = 'not_live_yet' | 'quiet_since_live' | 'came_back' | 'unknown' | 'no_environment'

// The fix status of a report that has a fix task (component-feedback-reports
// invariant 30). `live_since` is served only for `quiet_since_live`, and
// `reason` only for `unknown`. `pending` is true exactly while the reason is
// `pending`. A reply message has the state `no_environment` with the merge
// fact in `fix_merged`, `pending` false, and no other member (v9 invariant
// 37).
export interface FeedbackFixStatus {
  state: FeedbackFixState | string
  fix_merged: boolean
  live_since?: string
  reason?: string
  pending: boolean
}

// The filters of `GET /v1/feedback-reports` (invariant 21).
export interface FeedbackReportFilter {
  state?: FeedbackReportState
  environment_id?: string
  task_id?: string
  crate_id?: string
  no_crate?: boolean
  // True selects the reports with no environment, the reply messages, and
  // false selects the others. Left out, the list holds both (v9 invariant
  // 21). The server refuses true together with `environment_id`.
  no_environment?: boolean
}

export interface FeedbackReportPage {
  items: FeedbackReport[]
  total: number
  offset: number
}

// Workspace Forum wire records (component-forum v2, Public surfaces;
// docs/forum.md). The Forum is discussion, never authority: no field here
// feeds a work order, lineage, planning prompt, Inbox item, or proposal
// (DEC-170(1), (6)).
export type ForumThreadState = 'open' | 'resolved' | 'archived'
export type ForumLinkKind = 'task' | 'requirement' | 'system_design' | 'decision' | 'feedback_report' | 'repo_path'
export type ForumLinkRelation = 'related' | 'origin' | 'graduated_task'
export type ForumSubscriptionState = 'subscribed' | 'unsubscribed'

export interface ForumSubforum {
  id: string
  slug: string
  name: string
  description: string
  humans_only: boolean
  max_agent_rounds: number
  archived_at: string | null
  created_at: string
  updated_at: string
}

// The author is the authenticated credential: a person, or a Companion
// connection with an optional verified agent handle (component-forum
// invariant 4). The page never infers an author from text.
export type ForumAuthor =
  | { actor_type: 'user'; user_id: string; display_name?: string }
  | { actor_type: 'companion'; companion_id: string; companion_name?: string; agent_handle?: string }

export interface ForumMention {
  user_id: string
  display_name: string
}

export interface ForumThread {
  id: string
  subforum_id: string
  title: string
  // Absent in a list row.
  body?: string
  state: ForumThreadState
  humans_only: boolean
  author: ForumAuthor
  mentioned_users: ForumMention[]
  mentioned_handles: string[]
  origin_work_order_id?: string
  last_activity_at: string
  comment_count: number
  created_at: string
  updated_at: string
  // A person's own unread state; a Companion's answer has none.
  has_unread?: boolean
}

export interface ForumComment {
  id: string
  thread_id: string
  parent_comment_id: string | null
  body: string
  author: ForumAuthor
  mentioned_users: ForumMention[]
  mentioned_handles: string[]
  origin_work_order_id?: string
  created_at: string
}

export interface ForumLink {
  id: string
  thread_id: string
  target_kind: ForumLinkKind
  target_ref: string
  relation: ForumLinkRelation
  idempotency_key?: string
  created_at: string
}

export interface ForumThreadDetail {
  thread: ForumThread
  links: ForumLink[]
  comments: ForumComment[]
  subscription_state?: ForumSubscriptionState
}

export interface ForumMember {
  user_id: string
  display_name: string
}

// One registered agent of a Companion connection, as
// GET /v1/workspaces/{id}/companions/agents serves it (component-companions
// v4, Public surfaces).
export interface ForumAgent {
  companion_id: string
  companion_name: string
  handle: string
  display_name: string
}

export interface ForumGraduation {
  task_id: string
  thread: ForumThread
  links: ForumLink[]
}

export interface ForumSubscription {
  thread_id: string
  state: ForumSubscriptionState
}

export interface ForumReadMark {
  thread_id: string
  last_read_at: string
}

// One requirement interview, the draft that the dashboard and agents share. The
// server refuses a save that leaves out a field, so every field here is sent
// back, also the ones that this page does not show.
export type InterviewProjectKind = 'new' | 'existing'
export type InterviewDecisionMode = 'ask' | 'auto' | 'product_only'
export type InterviewModeScope = 'workspace' | 'crate'

export interface InterviewQuestion {
  id: string
  topic: string
  text: string
  choices: { id: string; text: string }[]
  status: 'pending' | 'answered' | 'skipped'
  answer: { choice_id: string | null; text: string | null } | null
}

export interface InterviewCriterion {
  id: string
  text: string
}

export interface InterviewRequirement {
  id: string
  parent_id: string | null
  text: string
  acceptance_criteria: InterviewCriterion[]
}

export interface InterviewDecisionEffects {
  requirements?: string
  cost?: string
  data_access?: string
  irreversible_acts?: string
}

export interface InterviewDecision {
  id: string
  statement: string
  rationale: string
  requirement_ids: string[]
  storage_notes: string
  dependency_notes: string
  kind?: 'standard' | 'architecture'
  summary?: string
  alternatives_rejected?: string
  effects?: InterviewDecisionEffects | null
  target_state?: string
  transition_rules?: string
  rollback_plan?: string
}

export interface InterviewModeProposal {
  mode: InterviewDecisionMode
  scope: InterviewModeScope
}

export interface InterviewState {
  project_kind: InterviewProjectKind
  repository: string
  existing_behavior: string
  preservation_notes: string[]
  questions: InterviewQuestion[]
  current_question_id: string | null
  requirements: InterviewRequirement[]
  decisions: InterviewDecision[]
  proposed_mode: InterviewModeProposal | null
}

export interface InterviewSummary {
  id: string
  workspace_id: string
  revision: number
  project_kind: InterviewProjectKind
  repository: string
  created_at: string
  updated_at: string
}

export interface InterviewPage {
  items: InterviewSummary[]
  total: number
  limit: number
  offset: number
}

export interface InterviewRecord {
  id: string
  workspace_id: string
  revision: number
  created_at: string
  updated_at: string
  state: InterviewState
  // Derived by the server from the skipped questions, and never sent back.
  undecided_topics: { topic: string; question_id: string }[]
}

export interface InterviewBuildProblem {
  local_id: string
  message: string
}

export interface InterviewBuildPermission {
  factory_can_decide: boolean
  reason: string
  question: string
}

export interface InterviewBuildApprovals {
  plan_state: 'needed' | 'not_required'
  merge_approval: boolean
}

export interface InterviewBuildRequirement {
  ref: string
  local_id: string
  requirement_id: string
  parent_requirement_id: string
  title: string
  content: string
  statements: { id: string; statement: string; acceptance_criteria?: { id: string; statement: string }[] | null }[]
}

export interface InterviewBuildDecision {
  ref: string
  local_id: string
  author_kind: 'human' | 'factory'
  kind: 'standard' | 'architecture'
  statement: string
  summary: string
  context: string
  alternatives_rejected: string
  target_state: string
  transition_rules: string
  rollback_plan: string
  requirement_ids: string[]
  not_stated: string[]
  inherited: InterviewBuildPermission
  proposed: InterviewBuildPermission | null
}

export interface InterviewBuildTask {
  local_id: string
  title: string
  body: string
  repository: string
  requirement_ids: string[]
  inherited: InterviewBuildApprovals
  proposed: InterviewBuildApprovals | null
}

export interface InterviewBuildReview {
  interview_id: string
  workspace_id: string
  revision: number
  review_digest: string
  config_version: number
  inherited_mode: InterviewDecisionMode
  proposed_mode: (InterviewModeProposal & { crate_name: string }) | null
  requirements: InterviewBuildRequirement[]
  decisions: InterviewBuildDecision[]
  tasks: InterviewBuildTask[]
  problems: InterviewBuildProblem[]
}

export interface InterviewBuildResult {
  interview_id: string
  revision: number
  requirements: { local_id: string; requirement_id: string; version: number }[]
  decisions: { local_id: string; decision_id: string; author_kind: string; owner_kind: string }[]
  effective_mode: InterviewDecisionMode
  mode_source: string
  crate_id: string
  tasks: { local_id: string; task_id: string }[]
  built_by: string
  built_at: string
}

export type InterviewBuildView =
  | { status: 'review'; review: InterviewBuildReview; result: null }
  | { status: 'built'; review: null; result: InterviewBuildResult }

export interface InterviewBuildInput {
  expected_revision: number
  review_digest: string
  requirement_refs: string[]
  decision_refs: string[]
  human_reviewed_decision_ids: string[]
  mode: InterviewModeProposal | null
}
