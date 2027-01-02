import { onlineManager } from '@tanstack/react-query'
import { type GroupKey, stageGroups } from './contracts'
import {
  type NotificationCategories,
  type NotificationPreferences,
  type NotificationPreferencesUpdate,
  type NotificationWorkspace,
  notificationCategoryKeys,
  notificationModes,
  type TaskSubscription,
  type TaskSubscriptionState,
} from './notifications'
import { describeStagePreferenceField, type StagePreferenceStages, type StagePreferences } from './stage-preferences'
import type {
  ActivityItem,
  Artifact,
  BlueprintView,
  BoardLanePage,
  BoardLanesResponse,
  FindingLedgerEntry,
  InboxBand,
  InterventionAction,
  InterviewBuildInput,
  InterviewBuildProblem,
  InterviewBuildView,
  InterviewPage,
  InterviewRecord,
  InterviewState,
  LineageImpact,
  MonitorDriftOutcome,
  MonitorStatus,
  NextAction,
  NextActionChoice,
  NextActionsPage,
  PendingProposalsResponse,
  PlanningBundle,
  PlanningMessage,
  PlanningMessagePart,
  PlanningSession,
  PlanningSessionGoal,
  RelatedLineage,
  RelatedRootType,
  RepositoryDrift,
  RepositoryInstallResult,
  RepositoryInstallTask,
  RequirementDerivation,
  RequirementMetadata,
  RequirementVersion,
  RequirementView,
  StaleContext,
  StaleContextChange,
  StaleContextClaim,
  Task,
  TaskAuditKind,
  TaskAuditResponse,
  TaskFlow,
  TaskHistoryPage,
  TaskHistorySelection,
  TaskProgressReportPage,
  TaskRestartInput,
  TaskRestartResult,
  TaskState,
  VerificationKitChanges,
  VerificationKitProposal,
  VerificationKitProposalPage,
  VersionedWorkspaceConfig,
  WorkOrder,
  WorkspaceArchivePreview,
  WorkspaceConfigDocument,
  WorkspaceConfigReceipt,
  WorkspaceInfo,
  WorkspaceRecord,
} from './types'

function workspaceURL(path: string, workspace: string) {
  if (!workspace) return path
  const separator = path.includes('?') ? '&' : '?'
  return `${path}${separator}workspace_id=${encodeURIComponent(workspace)}`
}

/**
 * A failed JSON read. It keeps the HTTP status and the refusal code, so callers
 * branch on them, never on message text. The header's code comes first, because
 * it survives a body that cannot be read as JSON.
 */
export class JSONReadError extends Error {
  constructor(
    message: string,
    readonly status: number,
    readonly code?: string,
  ) {
    super(message)
  }
}

/** One answer to a read inside a workspace: the workspace was there, or it was not found. */
export type WorkspaceRead = { workspace: string; path: string; found: boolean }

const workspaceReadListeners = new Set<(read: WorkspaceRead) => void>()

/** Hears each such answer. A failure that says nothing about the workspace is not one. */
export function onWorkspaceRead(listener: (read: WorkspaceRead) => void) {
  workspaceReadListeners.add(listener)
  return () => {
    workspaceReadListeners.delete(listener)
  }
}

// Every request of this file goes through here, unchanged. The address of a
// read names its workspace, so this one place sees each answer about it. The
// callers cannot: many drop the server's code, and some keep no cache entry.
async function fetch(input: string, init?: RequestInit) {
  const response = await globalThis.fetch(input, init)
  if ((init?.method ?? 'GET') === 'GET') void reportWorkspaceRead(input, response)
  return response
}

function workspaceSegment(path: string) {
  const segment = /^\/v1\/workspaces\/([^/]+)\/./.exec(path)?.[1]
  return segment === undefined ? undefined : decodeURIComponent(segment)
}

async function reportWorkspaceRead(input: string, response: Response) {
  if (!response.ok && response.status !== 404) return
  const { pathname: path, searchParams } = new URL(input, window.location.origin)
  const workspace = searchParams.get('workspace_id') ?? workspaceSegment(path)
  if (!workspace) return
  // The caller reads the body itself, so this reads a copy, and only when the
  // header does not carry the code.
  const named = response.ok || response.headers.has('X-Conveyor-Error-Code')
  const body = named
    ? ''
    : await response
        .clone()
        .text()
        .catch(() => '')
  if (!response.ok && refusalCode(response, body) !== 'workspace_not_found') return
  for (const listener of workspaceReadListeners) {
    listener({ workspace, path, found: response.ok })
  }
}

// A 404 that names the workspace itself: it is gone, or the caller lost it. A
// missing record inside a workspace answers 404 with another code.
export function isWorkspaceNotFound(error: unknown) {
  return error instanceof JSONReadError && error.status === 404 && error.code === 'workspace_not_found'
}

function refusalCode(response: Response, body: string) {
  const sent: unknown = response.headers.get('X-Conveyor-Error-Code')?.trim() || membershipErrorCode(body)
  return typeof sent === 'string' ? sent.trim() : ''
}

async function getJSON<T>(url: string, signal?: AbortSignal, init?: RequestInit): Promise<T> {
  const response = await fetch(url, { ...init, signal })
  if (!response.ok) {
    const body = await response.text()
    throw new JSONReadError(
      apiErrorMessage(body, response.statusText),
      response.status,
      refusalCode(response, body) || undefined,
    )
  }
  return response.json() as Promise<T>
}

const corpusPageLimit = 200
const corpusMaxOffset = 2147483647
const corpusRequestLimit = 10000

// readCorpusPages reads every page of a document list, because the server
// answers a request without a page with the first 100 records (DEC-197 rule 5;
// component-http-api). It keeps the first copy of each record in answer order
// and stops when it holds as many records as the latest answer counts, when an
// answer adds no new record, or when an answer carries no count, which is the
// whole list of a server without pages. The next page starts after the rows
// received, not the rows asked for. A failed or cancelled request, an
// unreadable answer or count, or a list that needs more than requestLimit
// requests fails the whole read. A route that wraps its rows in an object names
// their field, and an answer without that list fails the read too.
export async function readCorpusPages<T>(
  url: string,
  rowKey: (row: T) => string,
  signal?: AbortSignal,
  requestLimit = corpusRequestLimit,
  field?: string,
): Promise<T[]> {
  const separator = url.includes('?') ? '&' : '?'
  const records = new Map<string, T>()
  let offset = 0
  for (let request = 0; request < requestLimit; request++) {
    const response = await fetch(`${url}${separator}limit=${corpusPageLimit}&offset=${offset}`, { signal })
    if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
    const body: unknown = await response.json()
    const rows = field === undefined ? ((body as T[] | null) ?? []) : namedRows<T>(body, field)
    const held = records.size
    for (const row of rows) {
      const key = rowKey(row)
      if (!records.has(key)) records.set(key, row)
    }
    const count = response.headers.get('X-Conveyor-Total')
    if (count === null) return [...records.values()]
    const total = /^\d+$/.test(count) ? Number(count) : Number.NaN
    if (!Number.isSafeInteger(total)) throw new Error('The server sent a record count that is not a whole number.')
    if (records.size === held || records.size >= total) return [...records.values()]
    offset += rows.length
    if (offset > corpusMaxOffset) throw new Error('The list is too long to read.')
  }
  throw new Error('The list keeps growing. Try again.')
}

function namedRows<T>(body: unknown, field: string): T[] {
  const rows = (body as Record<string, unknown> | null)?.[field]
  if (!Array.isArray(rows)) throw new Error('The server sent an answer without its list.')
  return rows
}

// A version number repeats across documents, so a version's key names its
// document too.
function corpusVersionKey(documentId: string, version: number) {
  return JSON.stringify([documentId, version])
}

export function fetchVerificationSummary(workspace: string, taskId: string, cursor = '', signal?: AbortSignal) {
  return getJSON<import('./types').VerificationSummary>(
    workspaceURL(
      `/v1/tasks/${encodeURIComponent(taskId)}/verification?cursor=${encodeURIComponent(cursor)}`,
      workspace,
    ),
    signal,
  )
}

export function fetchVerificationPage(
  workspace: string,
  taskId: string,
  contextId: string,
  collection: import('./types').VerificationCollection,
  cursor = '',
  signal?: AbortSignal,
  limit?: number,
) {
  return getJSON<import('./types').VerificationPage>(
    workspaceURL(
      `/v1/tasks/${encodeURIComponent(taskId)}/verification/contexts/${encodeURIComponent(contextId)}/${collection}?cursor=${encodeURIComponent(cursor)}${limit ? `&limit=${limit}` : ''}`,
      workspace,
    ),
    signal,
  )
}

function verificationEvidencePath(taskId: string, contextId: string, evidenceId: string) {
  return `/v1/tasks/${encodeURIComponent(taskId)}/verification/contexts/${encodeURIComponent(contextId)}/evidence/${encodeURIComponent(evidenceId)}`
}

export function fetchVerificationEvidence(
  workspace: string,
  taskId: string,
  contextId: string,
  evidenceId: string,
  signal?: AbortSignal,
) {
  return getJSON<import('./types').VerificationEvidence>(
    workspaceURL(verificationEvidencePath(taskId, contextId, evidenceId), workspace),
    signal,
  )
}

export async function fetchVerificationArtifact(
  workspace: string,
  taskId: string,
  contextId: string,
  evidenceId: string,
  artifactId: string,
  signal?: AbortSignal,
) {
  const response = await fetch(
    workspaceURL(
      `${verificationEvidencePath(taskId, contextId, evidenceId)}/artifacts/${encodeURIComponent(artifactId)}`,
      workspace,
    ),
    { signal },
  )
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.blob()
}

export async function recordVerificationObservation(
  workspace: string,
  taskId: string,
  input: import('./types').VerificationObservation,
) {
  const response = await fetch(
    workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}/verification/observations`, workspace),
    { method: 'POST', headers: mutationHeaders(), body: JSON.stringify(input) },
  )
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<{ ID: string; EvidenceIDs: string[] }>
}

type BoardLaneRead = {
  workspace: string
  signal?: AbortSignal
  limit: number
  // The Board sends its whole filter family to the server, which narrows the
  // whole workspace history before it counts and pages, so the browser never
  // narrows a loaded list itself.
  filter?: Record<string, string[]>
}

function boardLaneURL(path: string, input: BoardLaneRead, page: Record<string, string>) {
  const query = new URLSearchParams(page)
  for (const [key, values] of Object.entries(input.filter ?? {})) {
    for (const value of values) query.append(key, value)
  }
  return workspaceURL(`${path}?${query}`, input.workspace)
}

function isBoardLanePage(page: BoardLanePage | undefined) {
  return Array.isArray(page?.items) && Number.isInteger(page?.total)
}

/**
 * Reads the first page of every Board column. A held answer must come from this
 * exact workspace, filter, and limit: its tag goes out with the request, and an
 * unchanged board returns that same answer without a body to read.
 */
export async function fetchBoardLanes(input: BoardLaneRead & { held?: BoardLanesResponse }) {
  const headers = new Headers()
  if (input.held?.etag) headers.set('If-None-Match', input.held.etag)
  const url = boardLaneURL('/v1/board/lanes', input, { limit: String(input.limit) })
  const response = await fetch(url, { headers, signal: input.signal })
  if (response.status === 304 && input.held) return input.held
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  const { lanes } = (await response.json()) as BoardLanesResponse
  // A missing column would look like a column without work.
  if (!stageGroups.every(({ key }) => isBoardLanePage(lanes?.[key]))) {
    throw new Error('The server sent an answer without every column.')
  }
  return { lanes, etag: response.headers.get('ETag') ?? undefined } satisfies BoardLanesResponse
}

/** Reads one page of one Board column. An offset past the end returns no rows and the true total. */
export async function fetchBoardLanePage(input: BoardLaneRead & { lane: GroupKey; offset: number }) {
  const page = { limit: String(input.limit), offset: String(input.offset) }
  const body = await getJSON<BoardLanePage>(boardLaneURL(`/v1/board/lanes/${input.lane}`, input, page), input.signal)
  if (!isBoardLanePage(body)) throw new Error('The server sent an answer without its tasks.')
  return body
}

export function fetchPendingProposals(workspace: string) {
  return getJSON<PendingProposalsResponse>(workspaceURL('/v1/pending-proposals', workspace))
}

// The full next action for one task (DEC-61), read in the query's workspace.
export function fetchNextAction(workspace: string, taskId: string, signal?: AbortSignal) {
  return getJSON<NextAction>(workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}/next-action`, workspace), signal)
}

// The operator inbox in server order (component-next-action invariant 22).
export async function fetchNextActions(
  workspace: string,
  input: { band?: InboxBand; limit: number; offset: number },
  signal?: AbortSignal,
) {
  const query = new URLSearchParams({ limit: String(input.limit), offset: String(input.offset) })
  if (input.band) query.set('band', input.band)
  const response = await fetch(workspaceURL(`/v1/next-actions?${query}`, workspace), { signal })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  const body = (await response.json()) as {
    items: NextActionsPage['items'] | null
    acts: NextActionsPage['acts'] | null
  }
  const items = body.items ?? []
  return {
    items,
    acts: body.acts ?? [],
    total: Number(response.headers.get('X-Conveyor-Total') ?? items.length),
    limit: Number(response.headers.get('X-Conveyor-Limit') ?? input.limit),
    offset: Number(response.headers.get('X-Conveyor-Offset') ?? input.offset),
  } satisfies NextActionsPage
}

// Sends a server-stated choice exactly as stated: its method to its path, under
// the caller's own session, so the act is the same audited operator act the
// task page records (AC-2.2, DEC-45).
export async function postNextActionChoice(
  workspace: string,
  choice: NextActionChoice,
  body: Record<string, unknown> | undefined,
  idempotencyKey?: string,
) {
  const response = await fetch(workspaceURL(choice.path, workspace), {
    method: choice.method,
    headers: { ...mutationHeaders(), ...(idempotencyKey ? { 'X-Idempotency-Key': idempotencyKey } : {}) },
    body: body === undefined ? undefined : JSON.stringify(body),
  })
  if (!response.ok) throw await gateMutationError(response)
}

// How the task's pull request changes the approved kits now. The lists come
// from a comparison that can be empty, so an absent one reads as empty.
export async function fetchVerificationKitChanges(
  workspace: string,
  taskId: string,
  signal?: AbortSignal,
): Promise<VerificationKitChanges> {
  const body = await getJSON<Partial<VerificationKitChanges>>(
    `/v1/workspaces/${encodeURIComponent(workspace)}/tasks/${encodeURIComponent(taskId)}/verification-kit-changes`,
    signal,
  )
  return {
    task_id: body.task_id ?? '',
    state: body.state ?? 'unavailable',
    message: body.message ?? '',
    base_sha: body.base_sha ?? '',
    head_sha: body.head_sha ?? '',
    change_digest: body.change_digest ?? '',
    kits: (body.kits ?? []).map((kit) => ({
      kit_id: kit.kit_id,
      exercises: kit.exercises ?? [],
      paths: kit.paths ?? [],
      changes: kit.changes ?? [],
    })),
  }
}

// The bounded task-detail view, read in the query's workspace with its abort
// signal so a task or workspace change cancels the read (component-web-dashboard).
export function fetchTaskActivity(workspace: string, taskId: string, signal?: AbortSignal) {
  return getJSON<ActivityItem>(
    workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}/activity?view=bounded`, workspace),
    signal,
  )
}

export async function fetchTaskFindings(
  workspace: string,
  taskId: string,
  signal?: AbortSignal,
): Promise<FindingLedgerEntry[]> {
  const body = await getJSON<{ findings?: FindingLedgerEntry[] | null }>(
    workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}/findings`, workspace),
    signal,
  )
  return body.findings ?? []
}

/**
 * A refused history page. It keeps the HTTP status and the JSON `error` code
 * (`history_restart`, `history_cursor_invalid`, `invalid_history_request`) so
 * callers branch on them, never on message text.
 */
export class TaskHistoryError extends Error {
  constructor(
    message: string,
    readonly status: number,
    readonly code?: string,
  ) {
    super(message)
  }
}

export interface TaskHistoryRequest {
  selection: TaskHistorySelection
  cursor?: string
  limit?: number
}

// One page of a task's stored events (component-http-api, Task history pages),
// always in the explicit workspace of the page's cache key.
export async function fetchTaskHistory(
  workspace: string,
  taskId: string,
  { selection, cursor, limit }: TaskHistoryRequest,
  signal?: AbortSignal,
) {
  const params = new URLSearchParams({ selection })
  if (cursor) params.set('cursor', cursor)
  if (limit) params.set('limit', String(limit))
  const response = await fetch(
    workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}/history?${params.toString()}`, workspace),
    { signal },
  )
  if (!response.ok) {
    const body = await response.text()
    let code: string | undefined
    try {
      const parsed = JSON.parse(body) as { error?: unknown }
      code = typeof parsed.error === 'string' ? parsed.error : undefined
    } catch {
      code = undefined
    }
    throw new TaskHistoryError(apiErrorMessage(body, response.statusText), response.status, code)
  }
  return response.json() as Promise<TaskHistoryPage>
}

// One page of an order's progress reports, newest first, older than `before`
// when it is set (component-web-task-surfaces invariant 74). The read runs in
// the explicit workspace the entry captured, with the entry's abort signal.
export async function fetchTaskProgressReports(
  workspace: string,
  taskId: string,
  workOrderId: string,
  before: string,
  signal?: AbortSignal,
) {
  const params = new URLSearchParams({ work_order_id: workOrderId, before })
  return getJSON<TaskProgressReportPage>(
    workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}/progress-reports?${params.toString()}`, workspace),
    signal,
  )
}

// The flow projection for the opt-in Board stage stripe (component-next-action,
// Public surfaces), read in the
// query's workspace.
export async function fetchTaskFlow(workspace: string, taskId: string, signal?: AbortSignal) {
  const body = await getJSON<{ flow: TaskFlow }>(
    workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}/flow`, workspace),
    signal,
  )
  return body.flow
}

// Use the query's workspace and cancellation signal, never a later selection.
export async function fetchTaskAudit(
  workspace: string,
  taskId: string,
  kind: TaskAuditKind,
  recordId: string,
  signal: AbortSignal,
) {
  const path = `/v1/tasks/${encodeURIComponent(taskId)}/audit/${kind}/${encodeURIComponent(recordId)}`
  const response = await fetch(`${path}?workspace_id=${encodeURIComponent(workspace)}`, { signal })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<TaskAuditResponse>
}

export function fetchWorkspace(workspace: string) {
  return getJSON<WorkspaceInfo>(workspaceURL('/v1/workspace', workspace))
}

/**
 * A refused workspace-list read. It keeps the HTTP status so the shell signs
 * out only on 401 (component-web-dashboard). A network rejection is never a
 * `WorkspacesError`: it carries no HTTP status.
 */
export class WorkspacesError extends Error {
  constructor(
    message: string,
    readonly status: number,
  ) {
    super(message)
  }
}

/**
 * Whether a task answers in one workspace: true for 200, false for 404, and a
 * thrown error for any other answer. The legacy task-address redirect probes
 * only the caller's memberships with it (req-workspace-addresses AC-1.8).
 */
export async function probeTaskWorkspace(workspace: string, taskId: string, signal?: AbortSignal) {
  const response = await fetch(workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}`, workspace), { signal })
  if (response.ok) return true
  if (response.status === 404) return false
  throw new Error(apiErrorMessage(await response.text(), response.statusText))
}

export async function fetchWorkspaces() {
  const response = await fetch('/v1/workspaces')
  if (!response.ok) {
    // A body that fails to read still leaves the received status decisive.
    const body = await response.text().catch(() => '')
    throw new WorkspacesError(apiErrorMessage(body, response.statusText), response.status)
  }
  return response.json() as Promise<WorkspaceRecord[]>
}

export async function redeemSignInLink(token: string) {
  const response = await fetch('/v1/sign-in/redeem', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ token }),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<{
    user: import('./types').CallerIdentity
    expires_at: string
    onboarding_required: true
  }>
}

export async function signInWithPassword(email: string, password: string) {
  const response = await fetch('/v1/sign-in/password', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', 'X-Conveyor-CSRF': '1' },
    body: JSON.stringify({ email, password }),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<{ user: import('./types').CallerIdentity; expires_at: string }>
}

export async function updateOwnPassword(currentPassword: string, newPassword: string) {
  const response = await fetch('/v1/password', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', 'X-Conveyor-CSRF': '1' },
    body: JSON.stringify({ current_password: currentPassword, new_password: newPassword }),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
}

export async function fetchOwnProfile() {
  const response = await fetch('/v1/me')
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return (await response.json()) as import('./types').CallerIdentity
}

export async function updateOwnDisplayName(displayName: string) {
  const response = await fetch('/v1/me', {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json', 'X-Conveyor-CSRF': '1' },
    body: JSON.stringify({ display_name: displayName }),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return (await response.json()) as import('./types').CallerIdentity
}

/**
 * A failed stage preference read or save. `status` is kept beside the
 * message, so the card branches on 412 without reading message text
 * (component-web-dashboard invariant 13).
 */
export class StagePreferencesError extends Error {
  status: number

  constructor(message: string, status: number) {
    super(message)
    this.status = status
  }
}

export async function fetchStagePreferences(): Promise<StagePreferences> {
  const response = await fetch('/v1/me/stage-preferences', { cache: 'no-store' })
  if (!response.ok) {
    throw new StagePreferencesError(
      response.status >= 500
        ? 'Conveyor could not read your stage preferences. Try again.'
        : apiErrorMessage(await response.text(), response.statusText),
      response.status,
    )
  }
  return readStagePreferences(await response.json())
}

// A read or save answer must carry the set's shape; anything else is an error,
// never an empty set shown as current.
function readStagePreferences(body: unknown): StagePreferences {
  const set = body as Partial<StagePreferences> | null
  if (!set || typeof set !== 'object' || Array.isArray(set) || !set.stages || typeof set.stages !== 'object') {
    throw new StagePreferencesError('Conveyor sent stage preferences that this page cannot read. Try again.', 0)
  }
  return set as StagePreferences
}

/**
 * Replace the whole set. `version` is the version the draft started from; the
 * server refuses a stale one with 412 and changes nothing
 * (component-stage-preferences invariant 4).
 */
export async function saveStagePreferences(stages: StagePreferenceStages, version: number): Promise<StagePreferences> {
  const response = await fetch('/v1/me/stage-preferences', {
    method: 'PUT',
    headers: { ...mutationHeaders(), 'If-Match': `"${version}"` },
    body: JSON.stringify({ stages }),
  })
  if (!response.ok) {
    const body = await response.text()
    let message = apiErrorMessage(body, response.statusText)
    if (response.status === 412) {
      message = 'Your stage preferences changed in another place. Your changes are not saved yet.'
    } else if (response.status === 422) {
      const field = stagePreferenceRefusedField(body)
      if (field) message = `${describeStagePreferenceField(field.field, field.position)}: ${field.message}`
    } else if (response.status >= 500) {
      message = 'Conveyor could not save your stage preferences. Your changes are still here. Try again.'
    }
    throw new StagePreferencesError(message, response.status)
  }
  return readStagePreferences(await response.json())
}

function stagePreferenceRefusedField(body: string) {
  try {
    const parsed = JSON.parse(body) as { fields?: Array<{ field?: unknown; message?: unknown; position?: unknown }> }
    const first = parsed.fields?.[0]
    if (typeof first?.field !== 'string' || typeof first.message !== 'string') return null
    return {
      field: first.field,
      message: first.message,
      position: typeof first.position === 'number' ? first.position : undefined,
    }
  } catch {
    return null
  }
}

/**
 * A failed notification preference read or save. `status` is kept beside the
 * message, so the Notifications card branches on 412, 422, and 428 without
 * reading message text or the response body (component-web-dashboard
 * invariant 13). Status 0 is a request with no HTTP answer or an answer this
 * page cannot read.
 */
export class NotificationPreferencesError extends Error {
  status: number

  constructor(message: string, status: number) {
    super(message)
    this.status = status
  }
}

const notificationPreferencesPath = '/v1/me/notifications'
const unreadableNotificationPreferences = 'Conveyor sent notification settings that this page cannot read. Try again.'

/**
 * Read the caller's own notification preferences
 * (req-operator-notifications AC-4.1; component-operator-notifications,
 * Public surfaces). The query's abort signal stops a read that the card no
 * longer needs.
 */
export async function fetchNotificationPreferences(signal?: AbortSignal): Promise<NotificationPreferences> {
  let response: Response
  try {
    response = await fetch(notificationPreferencesPath, { cache: 'no-store', signal })
  } catch (cause) {
    if (signal?.aborted) throw cause
    throw new NotificationPreferencesError('Conveyor could not read your notification settings. Try again.', 0)
  }
  if (!response.ok) {
    throw new NotificationPreferencesError(
      response.status === 404
        ? 'This server does not offer notification settings.'
        : 'Conveyor could not read your notification settings. Try again.',
      response.status,
    )
  }
  return readNotificationPreferences(await response.json().catch(() => undefined))
}

/**
 * Replace the whole set. `version` is the version the person reviewed, 0
 * before the first save. It goes in If-Match in its quoted form. The server
 * refuses a stale version with 412, a missing or malformed one with 428, and
 * an invalid set with 422, and writes nothing for any of them
 * (req-operator-notifications AC-1.3, AC-1.4, AC-4.2). The message comes from
 * the status alone: the card prints no part of the response body.
 */
export async function saveNotificationPreferences(
  update: NotificationPreferencesUpdate,
  version: number,
): Promise<NotificationPreferences> {
  let response: Response
  try {
    response = await fetch(notificationPreferencesPath, {
      method: 'PUT',
      headers: { ...mutationHeaders(), 'If-Match': `"${version}"` },
      body: JSON.stringify(update),
    })
  } catch {
    throw new NotificationPreferencesError(notificationSaveFailure, 0)
  }
  if (!response.ok) {
    throw new NotificationPreferencesError(notificationSaveMessage(response.status), response.status)
  }
  return readNotificationPreferences(await response.json().catch(() => undefined))
}

const notificationSaveFailure =
  'Conveyor could not save your notification settings. Your changes are still here. Try again.'

function notificationSaveMessage(status: number) {
  switch (status) {
    case 412:
      return 'Your notification settings changed elsewhere. Review your changes, then save again.'
    case 422:
      return 'Conveyor did not save your notification settings. Check your choices and try again.'
    case 428:
      return 'Conveyor needs the current version of your notification settings. Read them again, then save.'
    default:
      return notificationSaveFailure
  }
}

// A read or save answer must carry the whole projection. Anything else is an
// error, never a partial set shown as current: one bad category, scope,
// override, or workspace refuses the whole answer.
function readNotificationPreferences(body: unknown): NotificationPreferences {
  const set = plainObject(body)
  const digest = plainObject(set?.digest)
  const overrides = plainObject(set?.workspace_task_scopes)
  if (
    !set ||
    !digest ||
    !overrides ||
    !isWholeNumber(set.version) ||
    typeof set.saved !== 'boolean' ||
    typeof set.mail_configured !== 'boolean' ||
    !isNotificationCategories(set.categories) ||
    !isNotificationTaskScope(set.default_task_scope) ||
    (digest.cadence !== 'hourly' && digest.cadence !== 'daily') ||
    !isWholeNumber(digest.utc_hour) ||
    digest.utc_hour > 23 ||
    !Object.values(overrides).every(isNotificationTaskScope) ||
    !Array.isArray(set.workspaces) ||
    !set.workspaces.every(isNotificationWorkspace) ||
    (set.updated_at !== null && typeof set.updated_at !== 'string')
  ) {
    throw new NotificationPreferencesError(unreadableNotificationPreferences, 0)
  }
  return set as unknown as NotificationPreferences
}

function plainObject(value: unknown): Record<string, unknown> | null {
  return value && typeof value === 'object' && !Array.isArray(value) ? (value as Record<string, unknown>) : null
}

function isWholeNumber(value: unknown): value is number {
  return typeof value === 'number' && Number.isInteger(value) && value >= 0
}

function isNotificationTaskScope(value: unknown) {
  return value === 'all' || value === 'subscribed'
}

function isNotificationCategories(value: unknown): value is NotificationCategories {
  const categories = plainObject(value)
  return Boolean(
    categories &&
      notificationCategoryKeys.every((key) =>
        (notificationModes as readonly string[]).includes(categories[key] as string),
      ),
  )
}

function isNotificationWorkspace(value: unknown): value is NotificationWorkspace {
  const workspace = plainObject(value)
  return Boolean(
    workspace &&
      typeof workspace.id === 'string' &&
      workspace.id !== '' &&
      typeof workspace.name === 'string' &&
      typeof workspace.role === 'string' &&
      isNotificationCategories(workspace.effective_categories),
  )
}

/**
 * A failed task subscription read or write. `status` is kept beside the
 * message so the control can tell a refused answer from no answer. Status 0
 * is a request with no HTTP answer or an answer this page cannot read.
 */
export class TaskSubscriptionError extends Error {
  status: number

  constructor(message: string, status: number) {
    super(message)
    this.status = status
  }
}

const taskSubscriptionReadFailure = 'Conveyor could not read your subscription. Try again.'
const taskSubscriptionSaveFailure = 'Conveyor could not save your subscription. Try again.'

function taskSubscriptionPath(taskId: string) {
  return `/v1/tasks/${encodeURIComponent(taskId)}/subscription`
}

/**
 * Read the caller's own subscription on one task (req-operator-notifications
 * AC-4.3, AC-5.1). The read does not depend on outbound mail. The query's abort
 * signal stops a read that the control no longer needs.
 */
export async function fetchTaskSubscription(
  workspace: string,
  taskId: string,
  signal?: AbortSignal,
): Promise<TaskSubscription> {
  let response: Response
  try {
    response = await fetch(workspaceURL(taskSubscriptionPath(taskId), workspace), { cache: 'no-store', signal })
  } catch (cause) {
    if (signal?.aborted) throw cause
    throw new TaskSubscriptionError(taskSubscriptionReadFailure, 0)
  }
  if (!response.ok) throw new TaskSubscriptionError(taskSubscriptionReadFailure, response.status)
  return readTaskSubscription(await response.json().catch(() => undefined), taskId, taskSubscriptionReadFailure)
}

/**
 * Record the caller's explicit state on one task. The body is only
 * `{"state": ...}`, and the answer is the same view the read returns
 * (req-operator-notifications AC-4.3, AC-5.1).
 */
export async function setTaskSubscription(
  workspace: string,
  taskId: string,
  state: TaskSubscriptionState,
): Promise<TaskSubscription> {
  let response: Response
  try {
    response = await fetch(workspaceURL(taskSubscriptionPath(taskId), workspace), {
      method: 'PUT',
      headers: mutationHeaders(),
      body: JSON.stringify({ state }),
    })
  } catch {
    throw new TaskSubscriptionError(taskSubscriptionSaveFailure, 0)
  }
  if (!response.ok) throw new TaskSubscriptionError(taskSubscriptionSaveFailure, response.status)
  return readTaskSubscription(await response.json().catch(() => undefined), taskId, taskSubscriptionSaveFailure)
}

// The answer must be the whole view for the task asked about. Anything else
// is an error, never a guessed state.
function readTaskSubscription(body: unknown, taskId: string, failure: string): TaskSubscription {
  const view = plainObject(body)
  if (
    !view ||
    view.task_id !== taskId ||
    (view.state !== null && view.state !== 'subscribed' && view.state !== 'unsubscribed') ||
    !isNotificationTaskScope(view.effective_scope) ||
    typeof view.subscribed !== 'boolean'
  ) {
    throw new TaskSubscriptionError(failure, 0)
  }
  return view as unknown as TaskSubscription
}

export async function signOutDashboardSession() {
  const response = await fetch('/v1/sign-out', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', 'X-Conveyor-CSRF': '1' },
  })
  if (!response.ok && response.status !== 400 && response.status !== 401) {
    throw new Error(apiErrorMessage(await response.text(), response.statusText))
  }
}

export interface CreateWorkspaceInput {
  id: string
  name: string
  document?: Partial<WorkspaceConfigDocument>
}

// The one explanation shown wherever the caller lacks the right to create
// workspaces: the guarded dialog and a refused creation request. It names who
// may create a workspace (req-accounts-and-membership AC-1.4; DEC-75(2)); the
// browser still reads only the served can_create_workspaces boolean.
export const workspaceCreationRefusal =
  'Creating a workspace requires being an operator of an existing workspace or the instance administrator.'

// The server answers a caller without the creation right with the uniform
// 404 workspace_not_found (component-http-api). Only that exact status and
// code becomes this type; every other failure keeps its own message.
export class WorkspaceCreationDeniedError extends Error {}

export async function createWorkspace(input: CreateWorkspaceInput) {
  const response = await fetch('/v1/workspaces', {
    method: 'POST',
    headers: mutationHeaders(),
    body: JSON.stringify(input),
  })
  if (!response.ok) {
    const body = await response.text()
    if (response.status === 404 && membershipErrorCode(body) === 'workspace_not_found') {
      throw new WorkspaceCreationDeniedError(workspaceCreationRefusal)
    }
    throw new Error(apiErrorMessage(body, response.statusText))
  }
  return response.json() as Promise<WorkspaceRecord>
}

// The browser follows a redirect by itself, and a followed 307 or 308 repeats
// the request at the new address. That address can name another workspace, so
// the two archive requests refuse every redirect before it is followed.
const archiveRequestInit: RequestInit = { redirect: 'error' }

function workspaceArchiveURL(workspace: string, action: 'archive-preview' | 'archive') {
  return `/v1/workspaces/${encodeURIComponent(workspace)}/${action}`
}

function isCount(value: unknown): value is number {
  return Number.isSafeInteger(value) && (value as number) >= 0
}

/**
 * Reads how much work an archive would stop. An answer without both counts is
 * a failed read, so a missing count never shows as zero.
 */
export async function fetchWorkspaceArchivePreview(
  workspace: string,
  signal?: AbortSignal,
): Promise<WorkspaceArchivePreview> {
  const body = await getJSON<{ unfinished_tasks?: unknown; live_claims?: unknown } | null>(
    workspaceArchiveURL(workspace, 'archive-preview'),
    signal,
    archiveRequestInit,
  )
  const unfinished = body?.unfinished_tasks
  const claims = body?.live_claims
  if (!isCount(unfinished) || !isCount(claims)) throw new Error('The archive preview is not readable.')
  return { unfinished_tasks: unfinished, live_claims: claims }
}

/**
 * The answer to an archive request. `refused` carries the server's status and
 * code. `unconfirmed` means that no usable answer came back, so the workspace
 * can be archived or not.
 */
export type WorkspaceArchiveResult =
  | { kind: 'archived' }
  | { kind: 'refused'; status: number; code: string }
  | { kind: 'unconfirmed' }

// A parsed time rolls over: 30 February becomes 2 March, and 24:00 the next
// day. Only a real time comes back with the same date and clock fields.
function isUTCTime(value: unknown) {
  if (typeof value !== 'string' || !/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z$/.test(value)) return false
  const time = new Date(value)
  return !Number.isNaN(time.getTime()) && time.toISOString().slice(0, 19) === value.slice(0, 19)
}

function isArchiveReceipt(body: unknown, workspace: string) {
  if (!body || typeof body !== 'object') return false
  const receipt = body as { id?: unknown; archived?: unknown; archived_at?: unknown; archived_by?: unknown }
  return (
    receipt.id === workspace &&
    receipt.archived === true &&
    isUTCTime(receipt.archived_at) &&
    typeof receipt.archived_by === 'string' &&
    receipt.archived_by.trim() !== ''
  )
}

/**
 * Archives one workspace. The request is sent once and never repeated. The
 * server compares `name` with the stored name and decides.
 */
export async function archiveWorkspace(workspace: string, name: string): Promise<WorkspaceArchiveResult> {
  try {
    const response = await fetch(workspaceArchiveURL(workspace, 'archive'), {
      ...archiveRequestInit,
      method: 'POST',
      headers: mutationHeaders(),
      body: JSON.stringify({ name }),
    })
    const text = await response.text()
    if (response.status >= 400) return { kind: 'refused', status: response.status, code: refusalCode(response, text) }
    const confirmed = response.status === 200 && isArchiveReceipt(JSON.parse(text), workspace)
    return { kind: confirmed ? 'archived' : 'unconfirmed' }
  } catch {
    return { kind: 'unconfirmed' }
  }
}

// Membership routes carry the workspace in the path. resolveWorkspaceContext
// rejects a request whose path and query name different workspaces, so these
// URLs are built explicitly instead of going through workspaceURL().
function membersURL(workspace: string, suffix = '') {
  return `/v1/workspaces/${encodeURIComponent(workspace)}/members${suffix}`
}
function invitationsURL(workspace: string, suffix = '') {
  return `/v1/workspaces/${encodeURIComponent(workspace)}/invitations${suffix}`
}

export async function fetchWorkspaceMembers(workspace: string) {
  const response = await fetch(membersURL(workspace), { headers: mutationHeaders() })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return ((await response.json()) as import('./types').WorkspaceMembership[]) ?? []
}

// GET /v1/workspaces/{id}/companions/assignable, behind set_assignee: every
// unrevoked connection that holds claim_work, in name order, as ID and name
// (component-companions, Public surfaces). The read sends no page parameters,
// so it is the whole list. A body that is not {companions: [{id, name}]} with
// nonempty string fields is a failed read, not an empty list.
export async function fetchAssignableCompanions(workspace: string, signal?: AbortSignal) {
  const response = await fetch(`/v1/workspaces/${encodeURIComponent(workspace)}/companions/assignable`, {
    headers: mutationHeaders(),
    signal,
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  const body = (await response.json()) as unknown
  const rows =
    body && typeof body === 'object' && !Array.isArray(body) ? (body as { companions?: unknown }).companions : undefined
  if (!Array.isArray(rows)) throw new Error('The assignable connections response is not readable.')
  return rows.map((row): import('./types').AssignableCompanion => {
    const entry = row && typeof row === 'object' ? (row as Record<string, unknown>) : {}
    if (typeof entry.id !== 'string' || !entry.id || typeof entry.name !== 'string' || !entry.name.trim()) {
      throw new Error('The assignable connections response is not readable.')
    }
    return { id: entry.id, name: entry.name }
  })
}

// A caller without the membership-management capability is answered exactly
// like one addressing a workspace that does not exist. That is the deliberate
// server contract, so the distinct error type lets the surface fall back to a
// read-only member list instead of reporting a failure.
export class WorkspaceNotVisibleError extends Error {}

export async function fetchWorkspaceInvitations(workspace: string) {
  const response = await fetch(invitationsURL(workspace), { headers: mutationHeaders() })
  if (!response.ok) {
    const message = apiErrorMessage(await response.text(), response.statusText)
    if (response.status === 404) throw new WorkspaceNotVisibleError(message)
    throw new Error(message)
  }
  return ((await response.json()) as import('./types').WorkspaceInvitation[]) ?? []
}

// The workspace refuses to lose its last operator. That conflict is the one
// membership failure a person can act on, so it gets its own error type.
export class LastWorkspaceOperatorError extends Error {}

export async function inviteWorkspaceMember(
  workspace: string,
  input: { email: string; role: import('./types').WorkspaceRole },
) {
  const response = await fetch(membersURL(workspace), {
    method: 'POST',
    headers: mutationHeaders(),
    body: JSON.stringify(input),
  })
  if (!response.ok) {
    const body = await response.text()
    const message = apiErrorMessage(body, response.statusText)
    if (response.status === 409 && membershipErrorCode(body) === 'last_workspace_operator') {
      throw new LastWorkspaceOperatorError(message)
    }
    throw new Error(message)
  }
  return response.json() as Promise<import('./types').MembershipGrant>
}

export async function revokeWorkspaceMember(workspace: string, userID: string) {
  const response = await fetch(membersURL(workspace, `/${encodeURIComponent(userID)}`), {
    method: 'DELETE',
    headers: mutationHeaders(),
  })
  if (!response.ok) {
    const message = apiErrorMessage(await response.text(), response.statusText)
    if (response.status === 409) throw new LastWorkspaceOperatorError(message)
    throw new Error(message)
  }
}

export async function revokeWorkspaceInvitation(workspace: string, email: string) {
  const response = await fetch(invitationsURL(workspace, `/${encodeURIComponent(email)}`), {
    method: 'DELETE',
    headers: mutationHeaders(),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
}

export async function resendWorkspaceInvitation(workspace: string, email: string) {
  const response = await fetch(invitationsURL(workspace, `/${encodeURIComponent(email)}/resend`), {
    method: 'POST',
    headers: mutationHeaders(),
  })
  if (!response.ok) {
    const message = apiErrorMessage(await response.text(), response.statusText)
    // The server answers not-found for any email without a pending invitation
    // in this workspace, including one already revoked or accepted.
    if (response.status === 404) throw new WorkspaceNotVisibleError(message)
    throw new Error(message)
  }
  return response.json() as Promise<import('./types').MembershipGrant>
}

/**
 * A gate mutation refusal that keeps the response's HTTP status, so a caller
 * branches on the status (a 409 conflict means the gate changed underneath the
 * page) instead of on message text. The message is the same decoded text the
 * plain errors carry, and the name stays `Error` so rendered refusals read the
 * same (req-review-gates-evidence REQ-1, component-web-dashboard).
 */
export class GateMutationError extends Error {
  constructor(
    message: string,
    readonly status: number,
    // The merge readiness a refused one-act merge names (DEC-64(3)).
    readonly readiness?: string,
    // The stable code of a structured refusal, which a caller branches on in
    // place of message text (req-refusal-next-step AC-1.3;
    // component-web-dashboard invariant 13). It is undefined for every other
    // answer.
    readonly code?: string,
    // What the refused act left unchanged and the next step, as the server
    // states them in a structured refusal.
    readonly remedy?: string,
  ) {
    super(message)
  }
}

// structuredRefusal reads a decoded body as the shared refusal shape: a code
// of lower-case letters, digits, and underscores, a message, and what did not
// change (DEC-184(2)). It reads no other text and reports undefined for any
// other body.
function structuredRefusal(parsed: unknown): { code: string; message: string; remedy: string } | undefined {
  if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return undefined
  const envelope = parsed as { error?: unknown; message?: unknown; unchanged?: unknown; next_step?: unknown }
  if (typeof envelope.error !== 'string' || !/^[a-z][a-z0-9_]*$/.test(envelope.error)) return undefined
  if (typeof envelope.message !== 'string' || !envelope.message.trim()) return undefined
  if (typeof envelope.unchanged !== 'string' || !envelope.unchanged.trim()) return undefined
  const step = (envelope.next_step as { text?: unknown } | null | undefined)?.text
  const remedy = [envelope.unchanged, step].filter((text): text is string => typeof text === 'string')
  return { code: envelope.error, message: envelope.message.trim(), remedy: remedy.join(' ').trim() }
}

// The sentence a refused one-act merge shows, keyed by the readiness state the
// server names in its 409 answer (DEC-64(3)).
export const mergeReadinessRefusals: Record<string, string> = {
  CONFLICTING: 'Not merged: the pull request has merge conflicts.',
  STALE: 'Not merged: new commits need review. Conveyor will review them and bring this card back when they pass.',
  UNKNOWN: 'Not merged: GitHub cannot confirm the pull request is mergeable right now.',
}

// TaskRestartError is a failed restart. The message is the decoded API text
// and never includes the request ID; that stays in requestId for the dialog.
export class TaskRestartError extends Error {
  constructor(
    message: string,
    readonly requestId: string | null,
  ) {
    super(message)
    this.name = 'TaskRestartError'
  }
}

// The body is decoded once. A typed refusal keeps its code and shows its own
// message, before any readiness copy. An untyped body that names a readiness
// state shows that state's sentence, whatever text it carries (DEC-255(2)).
// Every other body keeps the decoded API text.
async function gateMutationError(response: Response) {
  const body = await response.text()
  let parsed: unknown
  try {
    parsed = JSON.parse(body)
  } catch {
    parsed = undefined
  }
  const readiness =
    parsed && typeof parsed === 'object' && 'readiness' in parsed && typeof parsed.readiness === 'string'
      ? parsed.readiness
      : undefined
  const refusal = structuredRefusal(parsed)
  if (refusal) return new GateMutationError(refusal.message, response.status, readiness, refusal.code, refusal.remedy)
  const message = readiness
    ? (mergeReadinessRefusals[readiness] ?? `Not merged: the pull request is ${readiness}.`)
    : apiErrorMessage(body, response.statusText)
  return new GateMutationError(message, response.status, readiness)
}

// API failures arrive either as a JSON envelope or as plain text. This is the
// one decoder of a failed response's body: every thrown message comes from it,
// so a page prints the message it is given and parses no body
// (component-web-dashboard invariant 13). A body that is neither an envelope
// with a message nor a short plain sentence, such as a proxy's HTML page or a
// stack trace, yields the fallback instead of reaching a person.
function apiErrorMessage(body: string, fallback: string) {
  const text = body.trim()
  if (!text) return fallback
  let parsed: unknown
  try {
    parsed = JSON.parse(text)
  } catch {
    return plainErrorText(text) ?? fallback
  }
  if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return fallback
  const envelope = parsed as { error?: unknown; detail?: unknown; message?: unknown; fields?: unknown }
  const firstField = Array.isArray(envelope.fields)
    ? (envelope.fields[0] as { message?: unknown } | undefined)
    : undefined
  for (const known of [envelope.detail, envelope.message, firstField?.message]) {
    if (typeof known === 'string' && known.trim()) return known.trim()
  }
  // Some handlers send only `{ "error": ... }`: a sentence, or a bare code.
  if (typeof envelope.error === 'string' && envelope.error.trim()) {
    const error = envelope.error.trim()
    return /^[a-z0-9_.-]+$/.test(error) ? `Something went wrong (${error}).` : error
  }
  return fallback
}

// A plain-text body is a message only while it reads as one short sentence.
function plainErrorText(text: string) {
  return text.length > 240 || /[{}<>]/.test(text) ? undefined : text
}

function membershipErrorCode(body: string) {
  try {
    return (JSON.parse(body) as { error?: string }).error
  } catch {
    return undefined
  }
}

// Who the caller is in one workspace. The response carries the caller's role,
// served capability list, and role chain for that workspace, so the browser
// never derives a capability itself (REQ-5, DEC-19). The workspace is the one
// captured by the caller's query key, never a later stored selection, so a
// delayed response cannot fill another workspace's cache entry.
export async function fetchCallerIdentity(workspace: string) {
  const response = await fetch(workspaceURL('/v1/me', workspace), { headers: mutationHeaders() })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return (await response.json()) as import('./types').CallerIdentity
}

export async function fetchPersonalAccessTokens() {
  const response = await fetch('/v1/tokens', { headers: mutationHeaders() })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return ((await response.json()) as import('./types').PersonalAccessToken[]) ?? []
}

// The response of this call is the only place the token value ever exists.
export async function issuePersonalAccessToken(label: string) {
  const response = await fetch('/v1/tokens', {
    method: 'POST',
    headers: mutationHeaders(),
    body: JSON.stringify({ label }),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<import('./types').IssuedPersonalAccessToken>
}

export async function revokePersonalAccessToken(id: string) {
  const response = await fetch(`/v1/tokens/${encodeURIComponent(id)}`, {
    method: 'DELETE',
    headers: mutationHeaders(),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
}

// --- MCP OAuth (req-mcp-oauth REQ-3, AC-4.4, AC-4.5; DEC-146) ---

/**
 * A refused OAuth consent or grant request. It keeps the HTTP status and the
 * OAuth error code beside the message, so a page branches on 401 without
 * reading message text (component-web-dashboard invariant 13). A network
 * rejection is never an `OAuthRequestError`: it carries no HTTP status.
 */
export class OAuthRequestError extends Error {
  constructor(
    message: string,
    readonly status: number,
    readonly code?: string,
  ) {
    super(message)
  }
}

// An OAuth refusal answers `{error, error_description}`. The description is a
// lower-case phrase, so it becomes one sentence here. Any other body goes
// through the shared decoder.
async function oauthFailure(response: Response) {
  const body = await response.text().catch(() => '')
  let code: string | undefined
  let description: string | undefined
  try {
    const parsed = JSON.parse(body) as { error?: unknown; error_description?: unknown }
    if (typeof parsed?.error === 'string') code = parsed.error
    if (typeof parsed?.error_description === 'string') description = parsed.error_description.trim()
  } catch {
    // A plain-text body, such as the 401 `unauthorized`, has no code.
  }
  const message =
    description && plainErrorText(description)
      ? `${description[0].toUpperCase()}${description.slice(1)}${/[.!?]$/.test(description) ? '' : '.'}`
      : apiErrorMessage(body, response.statusText || `Conveyor answered ${response.status}.`)
  return new OAuthRequestError(message, response.status, code)
}

// The consent reads carry the client's authorization query, so the browser
// keeps no cached copy and sends no referrer with them. They are reads, so no
// Origin header is needed (component-web-dashboard invariant 37).
const oauthConsentReadInit: RequestInit = {
  cache: 'no-store',
  credentials: 'same-origin',
  referrerPolicy: 'no-referrer',
}

/** The signed-in caller, read without a workspace for the consent page. */
export async function fetchOAuthConsentCaller(signal?: AbortSignal) {
  const response = await fetch('/v1/me', { ...oauthConsentReadInit, signal })
  if (!response.ok) throw await oauthFailure(response)
  return (await response.json()) as import('./types').CallerIdentity
}

/**
 * Verifies one authorization request for the consent page. `search` is the
 * page's own query string, passed through exactly as the client wrote it: an
 * omitted `resource` stays omitted and an empty one stays empty, so the
 * server alone decides what each means (req-mcp-oauth AC-3.2, AC-3.4).
 */
export async function fetchOAuthAuthorization(search: string, signal?: AbortSignal) {
  const query = search === '' || search.startsWith('?') ? search : `?${search}`
  const response = await fetch(`/v1/oauth/authorize${query}`, { ...oauthConsentReadInit, signal })
  if (!response.ok) throw await oauthFailure(response)
  return (await response.json()) as import('./types').OAuthConsentView
}

// The request fields the decision body repeats. The server decodes the body
// strictly, so only these fields and `decision` are sent.
const oauthDecisionFields = [
  'response_type',
  'client_id',
  'redirect_uri',
  'code_challenge',
  'code_challenge_method',
  'state',
  'resource',
  'scope',
] as const

/**
 * The decision body for one authorization query. A field the query omits is
 * omitted, and a field it names is sent as written, empty or not, so an
 * explicit empty `resource` is still refused by the server rather than read
 * as the default audience.
 */
export function oauthDecisionBody(search: string, decision: import('./types').OAuthDecision) {
  const query = new URLSearchParams(search)
  const body: Record<string, string> = {}
  for (const field of oauthDecisionFields) {
    const value = query.get(field)
    if (value !== null) body[field] = value
  }
  body.decision = decision
  return body
}

/**
 * Records an explicit approve or deny decision (req-mcp-oauth AC-3.2). The
 * request carries the session cookie, `X-Conveyor-CSRF: 1`, and the browser's
 * own Origin header, and no Authorization header. `strict-origin` keeps the
 * Origin header and sends only the origin as the referrer.
 */
export async function decideOAuthAuthorization(
  search: string,
  decision: import('./types').OAuthDecision,
  signal?: AbortSignal,
) {
  const response = await fetch('/v1/oauth/authorize', {
    method: 'POST',
    headers: mutationHeaders(),
    body: JSON.stringify(oauthDecisionBody(search, decision)),
    cache: 'no-store',
    credentials: 'same-origin',
    referrerPolicy: 'strict-origin',
    signal,
  })
  if (!response.ok) throw await oauthFailure(response)
  const body = (await response.json().catch(() => null)) as Partial<import('./types').OAuthDecisionResult> | null
  if (typeof body?.redirect_to !== 'string' || !body.redirect_to)
    throw new OAuthRequestError('Conveyor did not return the address of the client.', response.status)
  return { redirect_to: body.redirect_to }
}

const oauthLoopbackHosts = new Set(['127.0.0.1', '[::1]', 'localhost'])

/**
 * The address a decision may open, or undefined. Conveyor opens only the
 * server's `redirect_to`, and only when it is an https address, or a loopback
 * http address, on the redirect host that the server verified and under the
 * redirect URI of this request. The browser never builds the address itself
 * (req-mcp-oauth AC-3.3, AC-3.4).
 */
export function safeOAuthRedirect(redirectTo: string, redirectHost: string, redirectURI: string | null) {
  let target: URL
  let expected: URL
  try {
    target = new URL(redirectTo)
    expected = new URL(`${target.protocol}//${redirectHost}`)
  } catch {
    return undefined
  }
  if (target.protocol !== 'https:' && !(target.protocol === 'http:' && oauthLoopbackHosts.has(target.hostname)))
    return undefined
  if (target.username || target.password || target.hash || target.host !== expected.host) return undefined
  if (!redirectURI) return undefined
  const base = redirectURI.split('?')[0]
  if (!redirectTo.startsWith(`${base}?`)) return undefined
  return redirectTo
}

/** The consent page's own address, the only page a sign-in returns to. */
export const oauthAuthorizePath = '/oauth/authorize'

/**
 * The validated return path for `next` on `/sign-in` and `/onboarding`, or
 * undefined (req-mcp-oauth AC-3.1; component-web-dashboard invariants 22,
 * 23). Only the consent page, with an optional query, is accepted:
 *
 * - The value starts with exactly `/oauth/authorize`, followed by the end or
 *   by `?`. Absolute and protocol-relative URLs, other paths, and prefixes
 *   such as `/oauth/authorizeX` or `/oauth/authorize/` are refused.
 * - It holds only printable ASCII, with no backslash and no `#`. Control
 *   characters, spaces, and characters that a browser rewrites are refused.
 * - It reads the same after URL parsing against this origin, so a value that
 *   needs decoding or normalization to match, such as `/oauth%2Fauthorize`,
 *   is refused.
 *
 * The accepted value is returned unchanged, and its query is never rebuilt.
 *
 * No length cap applies here. The client's percent-encoded query can be
 * longer than the decoded decision body, and the server ignores unknown
 * query fields, so any size limit of the body does not bound a valid
 * address. The address is already bounded where it travels: Chromium refuses
 * a URL longer than 2 MiB (`url::kMaxURLChars`), and conveyord's Go HTTP
 * server refuses a request line and headers over 1 MiB
 * (`http.DefaultMaxHeaderBytes`). A request that reaches this page passed
 * both limits, so it is kept whole (req-mcp-oauth AC-3.1).
 */
export function safeOAuthReturnPath(raw: unknown, origin = window.location.origin): string | undefined {
  if (typeof raw !== 'string') return undefined
  if (raw !== oauthAuthorizePath && !raw.startsWith(`${oauthAuthorizePath}?`)) return undefined
  if (!/^[\x21-\x7e]+$/.test(raw) || raw.includes('\\') || raw.includes('#')) return undefined
  let parsed: URL
  try {
    parsed = new URL(raw, origin)
  } catch {
    return undefined
  }
  if (parsed.origin !== origin || parsed.pathname !== oauthAuthorizePath) return undefined
  if (`${parsed.pathname}${parsed.search}` !== raw) return undefined
  return raw
}

/** The one `next` value of a query string, validated, or undefined. */
export function oauthReturnPathFromSearch(search: string) {
  const values = new URLSearchParams(search).getAll('next')
  return values.length === 1 ? safeOAuthReturnPath(values[0]) : undefined
}

/**
 * The caller's own active OAuth grants, newest first (req-mcp-oauth AC-4.5).
 * The route answers the whole list when no page is asked for. A row holds no
 * token value or hash.
 */
export async function fetchOAuthGrants(signal?: AbortSignal) {
  const response = await fetch('/v1/oauth/grants', { cache: 'no-store', credentials: 'same-origin', signal })
  if (!response.ok) throw await oauthFailure(response)
  return ((await response.json()) as import('./types').OAuthGrant[] | null) ?? []
}

/** Revokes one of the caller's grants by its ID (req-mcp-oauth AC-4.4). */
export async function revokeOAuthGrant(id: string) {
  const response = await fetch(`/v1/oauth/grants/${encodeURIComponent(id)}`, {
    method: 'DELETE',
    headers: mutationHeaders(),
    credentials: 'same-origin',
  })
  if (!response.ok) throw await oauthFailure(response)
}

// Preserve server remedies, but do not display a machine-only JSON error envelope.
function githubAppErrorMessage(body: string, fallback: string) {
  let parsed: unknown
  try {
    parsed = JSON.parse(body)
  } catch {
    return plainErrorText(body.trim()) || fallback
  }
  const envelope = (parsed && typeof parsed === 'object' ? parsed : {}) as { detail?: unknown; message?: unknown }
  for (const known of [envelope.detail, envelope.message]) {
    if (typeof known === 'string' && known.trim()) return known.trim()
  }
  return fallback
}

/**
 * The workspace change stream's address (component-http-api, Workspace change
 * stream). The shell opens it with `EventSource`, which sends the session
 * cookie (component-web-dashboard, Workspace change stream).
 */
export function workspaceChangeStreamURL(workspace: string) {
  return `/v1/workspaces/${encodeURIComponent(workspace)}/changes`
}

export async function fetchWorkspaceGitHubApp(workspace: string) {
  const response = await fetch(`/v1/workspaces/${encodeURIComponent(workspace)}/github-app`)
  if (!response.ok)
    throw new Error(githubAppErrorMessage(await response.text(), 'Could not load the GitHub connection.'))
  return response.json() as Promise<import('./types').WorkspaceGitHubAppStatus>
}

export async function fetchWorkspaceVerificationKits(workspace: string, signal?: AbortSignal) {
  const response = await fetch(`/v1/workspaces/${encodeURIComponent(workspace)}/verification-kits`, { signal })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), 'Could not load verification kits.'))
  return normalizeVerificationKitRegistry(await response.json())
}

function verificationKitProposalURL(workspace: string, proposalId?: string) {
  const base = `/v1/workspaces/${encodeURIComponent(workspace)}/verification-kits/proposals`
  return proposalId === undefined ? base : `${base}/${encodeURIComponent(proposalId)}`
}

function normalizeKitProposal(raw: VerificationKitProposal): VerificationKitProposal {
  return { ...raw, targets: raw.targets ?? [] }
}

/** One page of the proposed kits that wait for a person's decision, newest first. */
export async function fetchPendingKitProposals(
  workspace: string,
  page: { limit: number; offset: number },
  signal?: AbortSignal,
): Promise<VerificationKitProposalPage> {
  const query = new URLSearchParams({ state: 'pending', limit: String(page.limit), offset: String(page.offset) })
  const body = await getJSON<Omit<VerificationKitProposalPage, 'items'> & { items: VerificationKitProposal[] | null }>(
    `${verificationKitProposalURL(workspace)}?${query}`,
    signal,
  )
  return { ...body, items: (body.items ?? []).map(normalizeKitProposal) }
}

export async function fetchKitProposal(workspace: string, proposalId: string, signal?: AbortSignal) {
  return normalizeKitProposal(
    await getJSON<VerificationKitProposal>(verificationKitProposalURL(workspace, proposalId), signal),
  )
}

/**
 * Records a person's one decision on a proposed kit under their own session.
 * The digest is the one that the person read, so a decision never covers other
 * content.
 */
export async function decideKitProposal(
  workspace: string,
  proposalId: string,
  decision: { decision: 'approve' | 'reject'; kit_digest: string; reason?: string },
) {
  return normalizeKitProposal(
    await getJSON<VerificationKitProposal>(`${verificationKitProposalURL(workspace, proposalId)}/decision`, undefined, {
      method: 'POST',
      headers: mutationHeaders(),
      body: JSON.stringify(decision),
    }),
  )
}

// The registry reflects repository-authored manifests, so the dashboard
// normalizes its shape once: a missing or null string or list becomes empty
// instead of crashing the Workspace page.
function normalizeVerificationKitRegistry(raw: unknown): import('./types').VerificationKitRegistry {
  const text = (value: unknown) => (typeof value === 'string' ? value : '')
  const list = <T>(value: unknown, map: (item: Record<string, unknown>) => T): T[] =>
    Array.isArray(value) ? value.filter((item) => item && typeof item === 'object').map((item) => map(item)) : []
  const record = (value: unknown) => (value && typeof value === 'object' ? (value as Record<string, unknown>) : {})
  const diagnostics = (value: unknown) => list(value, (d) => ({ path: text(d.path), message: text(d.message) }))
  const number = (value: unknown) => (typeof value === 'number' ? value : 0)
  return {
    repositories: list(record(raw).repositories, (repo) => ({
      repository: text(repo.repository),
      base: text(repo.base),
      commit_sha: text(repo.commit_sha),
      state: text(repo.state) as import('./types').VerificationKitRepositoryState,
      reason: (text(repo.reason) || undefined) as import('./types').VerificationKitUnavailableReason | undefined,
      schema_version: typeof repo.schema_version === 'number' ? repo.schema_version : undefined,
      diagnostics: diagnostics(repo.diagnostics),
      kits: list(repo.kits, (kit) => ({
        id: text(kit.id),
        name: text(kit.name) || text(kit.id),
        version: text(kit.version),
        description: text(kit.description),
        path: text(kit.path),
        digest: text(kit.digest),
        stages: Array.isArray(kit.stages) ? kit.stages.filter((s): s is string => typeof s === 'string') : [],
        status: (text(kit.status) || 'unresolved') as import('./types').VerificationKitStatus,
        pins: list(kit.pins, (pin) => ({
          kind: (['system_design', 'acceptance_criterion'].includes(text(pin.kind))
            ? text(pin.kind)
            : 'requirement') as import('./types').VerificationKitPinKind,
          document_id: text(pin.document_id),
          version: number(pin.version),
          acceptance_criterion_id: text(pin.acceptance_criterion_id) || undefined,
          reason: text(pin.reason) || undefined,
          status: (text(pin.status) || 'unresolved') as import('./types').VerificationKitPinStatus,
          current_version: typeof pin.current_version === 'number' ? pin.current_version : undefined,
        })),
        diagnostics: diagnostics(kit.diagnostics),
        approval: text(record(kit.approval).state)
          ? {
              state: text(record(kit.approval).state),
              proposal_id: text(record(kit.approval).proposal_id) || undefined,
            }
          : undefined,
        exercises: list(kit.exercises, (exercise) => ({
          id: text(exercise.id),
          description: text(exercise.description),
          stages: Array.isArray(exercise.stages)
            ? exercise.stages.filter((s): s is string => typeof s === 'string')
            : [],
          kind: text(exercise.kind),
          prerequisites: list(exercise.prerequisites, (p) => ({
            id: text(p.id),
            kind: text(p.kind),
            environment_binding: text(p.environment_binding),
          })),
          permissions: list(exercise.permissions, (p) => ({
            kind: text(p.kind),
            target_binding: text(p.target_binding) || undefined,
            path: text(p.path) || undefined,
          })),
          required_assertions: list(exercise.required_assertions, (a) => ({
            id: text(a.id),
            description: text(a.description),
          })),
          retry_policy: text(exercise.retry_policy),
          safety_basis: text(exercise.safety_basis),
          operations: list(exercise.operations, (o) => ({ id: text(o.id), target_binding: text(o.target_binding) })),
          evidence_outputs: list(exercise.evidence_outputs, (o) => ({
            type: text(o.type),
            schema_version: number(o.schema_version),
            minimum_items: number(o.minimum_items),
          })),
          supports: list(exercise.supports, (s) => ({
            document_id: text(s.document_id),
            version: number(s.version),
            acceptance_criterion_id: text(s.acceptance_criterion_id),
          })),
        })),
      })),
    })),
  }
}

export async function createWorkspaceGitHubAppManifest(workspace: string) {
  const response = await fetch(`/v1/workspaces/${encodeURIComponent(workspace)}/github-app/manifest`, {
    method: 'POST',
    headers: mutationHeaders(),
  })
  if (!response.ok) throw new Error(githubAppErrorMessage(await response.text(), 'Could not connect GitHub.'))
  return response.json() as Promise<import('./types').WorkspaceGitHubAppManifest>
}

// The response is the only one that carries the webhook secret; it is
// served with Cache-Control: no-store (component-identity-membership).
export async function createWorkspaceGitHubWebhookSecret(workspace: string) {
  const response = await fetch(`/v1/workspaces/${encodeURIComponent(workspace)}/github-app/webhook-secret`, {
    method: 'POST',
    headers: mutationHeaders(),
  })
  if (!response.ok)
    throw new Error(githubAppErrorMessage(await response.text(), 'Could not generate a webhook secret.'))
  return response.json() as Promise<import('./types').GeneratedGitHubWebhookSecret>
}

export async function disconnectWorkspaceGitHubApp(workspace: string) {
  const response = await fetch(`/v1/workspaces/${encodeURIComponent(workspace)}/github-app`, {
    method: 'DELETE',
    headers: mutationHeaders(),
  })
  if (!response.ok) throw new Error(githubAppErrorMessage(await response.text(), 'Could not disconnect GitHub.'))
}

export function fetchBlueprints(workspace: string) {
  return readCorpusPages<BlueprintView>(workspaceURL('/v1/blueprints', workspace), (row) => row.task.id)
}
export function fetchRequirements(
  workspace: string,
  options: { includeArchived?: boolean } = {},
): Promise<import('./types').RequirementSummary[]> {
  const path = options.includeArchived ? '/v1/requirements?include_archived=true' : '/v1/requirements'
  return readCorpusPages<import('./types').RequirementSummary>(
    workspaceURL(path, workspace),
    (summary) => summary.requirement.id,
  )
}
export function fetchRequirement(
  requirementId: string,
  workspace: string,
  signal?: AbortSignal,
): Promise<RequirementView> {
  return getJSON<RequirementView>(
    workspaceURL(`/v1/requirements/${encodeURIComponent(requirementId)}`, workspace),
    signal,
  )
}
export function fetchRequirementVersions(requirementId: string, workspace: string, signal?: AbortSignal) {
  return readCorpusPages<RequirementVersion>(
    workspaceURL(`/v1/requirements/${encodeURIComponent(requirementId)}/versions`, workspace),
    (version) => corpusVersionKey(version.requirement_id, version.version),
    signal,
  )
}
export function fetchCheckpointContextCandidates(workspace: string, requirementId: string) {
  return getJSON<import('./types').CheckpointContextCandidate[]>(
    workspaceURL(`/v1/requirements/${encodeURIComponent(requirementId)}/checkpoint-context-candidates`, workspace),
  )
}
// An absent field keeps the confirmed value. An empty parent_id moves the
// requirement to the top level.
export type RequirementPlacementInput = RequirementMetadata & { parent_id?: string }

export async function proposeRequirementVersion(
  workspace: string,
  id: string,
  content: string,
  placement: RequirementPlacementInput = {},
) {
  return proposeDocumentVersion<RequirementVersion>(workspace, 'requirements', id, content, placement)
}

export async function createRequirement(
  workspace: string,
  input: { id: string; title: string; content: string; parent_id?: string },
) {
  const response = await fetch(workspaceURL('/v1/requirements', workspace), {
    method: 'POST',
    headers: { ...mutationHeaders(), 'Content-Type': 'application/json' },
    body: JSON.stringify({ ...input, format: 'story', origin: 'operator' }),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<{ requirement: RequirementView['requirement']; version: RequirementVersion }>
}

export async function proposeSystemDesignVersion(workspace: string, id: string, content: string) {
  return proposeDocumentVersion<import('./types').SystemDesignVersion>(workspace, 'system-designs', id, content)
}

async function proposeDocumentVersion<T>(
  workspace: string,
  tier: string,
  id: string,
  content: string,
  extra: RequirementPlacementInput = {},
): Promise<T> {
  const response = await fetch(workspaceURL(`/v1/${tier}/${encodeURIComponent(id)}/versions`, workspace), {
    method: 'POST',
    headers: { ...mutationHeaders(), 'Content-Type': 'application/json' },
    body: JSON.stringify({ ...extra, content, origin: 'operator' }),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<T>
}

function operatorNoteBody(note?: string) {
  const trimmed = note?.trim()
  return trimmed ? JSON.stringify({ note: trimmed }) : undefined
}

export async function confirmRequirementVersion(
  workspace: string,
  requirementId: string,
  version: number,
  expectedVersion: number,
  note?: string,
) {
  const response = await fetch(
    workspaceURL(`/v1/requirements/${encodeURIComponent(requirementId)}/versions/${version}/confirm`, workspace),
    {
      method: 'POST',
      headers: { ...mutationHeaders(), 'If-Match': `"${expectedVersion}"` },
      body: operatorNoteBody(note),
    },
  )
  if (!response.ok) {
    const body = await response.text()
    let message = apiErrorMessage(body, response.statusText)
    const code = membershipErrorCode(body) ?? ''
    if (response.status === 409 && code === 'requirement_archived')
      message = 'This requirement is archived. Restore it before confirming a version.'
    else if (response.status === 409 && code === 'requirement_version_superseded')
      message = 'This requirement version was superseded by a newer confirmed version and can no longer be confirmed.'
    else if (response.status === 409)
      message = 'This requirement changed while you were reviewing it. Refresh and choose the version again.'
    throw new Error(message)
  }
  return response.json() as Promise<{ requirement: RequirementView['requirement']; version: RequirementVersion }>
}

async function setRequirementArchived(
  workspace: string,
  requirementId: string,
  action: 'archive' | 'restore',
  supersededBy: string[] = [],
) {
  const response = await fetch(
    workspaceURL(`/v1/requirements/${encodeURIComponent(requirementId)}/${action}`, workspace),
    {
      method: 'POST',
      headers: mutationHeaders(),
      body: action === 'archive' ? JSON.stringify({ superseded_by: supersededBy }) : undefined,
    },
  )
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<import('./types').Requirement>
}

export function archiveRequirement(
  workspace: string,
  requirementId: string,
  supersededBy: string[] = [],
): Promise<import('./types').Requirement> {
  return setRequirementArchived(workspace, requirementId, 'archive', supersededBy)
}

export function restoreRequirement(workspace: string, requirementId: string): Promise<import('./types').Requirement> {
  return setRequirementArchived(workspace, requirementId, 'restore')
}

export async function dismissRequirementVersion(
  workspace: string,
  requirementId: string,
  version: number,
  note?: string,
) {
  const response = await fetch(
    workspaceURL(`/v1/requirements/${encodeURIComponent(requirementId)}/versions/${version}/dismiss`, workspace),
    { method: 'POST', headers: mutationHeaders(), body: operatorNoteBody(note) },
  )
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<{ requirement: RequirementView['requirement']; version: RequirementVersion }>
}

export async function acknowledgeRequirementStaleness(workspace: string, requirementId: string, signalId: string) {
  const response = await fetch(
    workspaceURL(
      `/v1/requirements/${encodeURIComponent(requirementId)}/staleness/${encodeURIComponent(signalId)}/acknowledge`,
      workspace,
    ),
    { method: 'POST', headers: mutationHeaders() },
  )
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json()
}

export async function createRequirementStalenessFollowUp(workspace: string, requirementId: string, signalId: string) {
  const response = await fetch(
    workspaceURL(
      `/v1/requirements/${encodeURIComponent(requirementId)}/staleness/${encodeURIComponent(signalId)}/follow-up`,
      workspace,
    ),
    { method: 'POST', headers: mutationHeaders() },
  )
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<{ task: Task; created: boolean }>
}
export function fetchPlanningSessions(workspace: string) {
  return readCorpusPages<PlanningSession>(workspaceURL('/v1/planning-sessions', workspace), (session) => session.id)
}
export function fetchPlanningBundles(workspace: string) {
  return readCorpusPages<PlanningBundle>(workspaceURL('/v1/planning-bundles', workspace), (bundle) => bundle.id)
}
export async function decidePlanningBundle(workspace: string, id: string, decision: 'approve' | 'reject') {
  const response = await fetch(workspaceURL(`/v1/planning-bundles/${encodeURIComponent(id)}/${decision}`, workspace), {
    method: 'POST',
    headers: mutationHeaders(),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<PlanningBundle>
}
export function fetchPlanningSession(workspace: string, sessionId: string) {
  return getJSON<PlanningSession>(workspaceURL(`/v1/planning-sessions/${encodeURIComponent(sessionId)}`, workspace))
}
export function fetchPlanningMessages(workspace: string, sessionId: string) {
  return readCorpusPages<PlanningMessage>(
    workspaceURL(`/v1/planning-sessions/${encodeURIComponent(sessionId)}/messages`, workspace),
    (message) => JSON.stringify([message.session_id, message.seq]),
  )
}
export async function createPlanningSession(
  workspace: string,
  input: {
    requirement_context_id?: string
    system_design_context_id?: string
    goal?: PlanningSessionGoal
    promotion?: RequirementDerivation
  },
) {
  const response = await fetch(workspaceURL('/v1/planning-sessions', workspace), {
    method: 'POST',
    headers: mutationHeaders(),
    body: JSON.stringify(input),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<PlanningSession>
}
export async function abandonPlanningSession(workspace: string, sessionId: string, reason?: string) {
  const response = await fetch(
    workspaceURL(`/v1/planning-sessions/${encodeURIComponent(sessionId)}/abandon`, workspace),
    {
      method: 'POST',
      headers: mutationHeaders(),
      body: JSON.stringify({ reason: reason?.trim() || undefined }),
    },
  )
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<PlanningSession>
}
export async function streamPlanningMessage(
  workspace: string,
  sessionId: string,
  content: string,
  onPart: (part: PlanningMessagePart) => void,
  options: { signal?: AbortSignal; attachments?: Artifact[] } = {},
) {
  const response = await fetch(
    workspaceURL(`/v1/planning-sessions/${encodeURIComponent(sessionId)}/messages`, workspace),
    {
      method: 'POST',
      headers: mutationHeaders(),
      signal: options.signal,
      body: JSON.stringify({
        message: {
          role: 'user',
          content,
          parts: [
            { type: 'text', text: content },
            ...(options.attachments ?? []).map((artifact) => ({
              type: 'file',
              artifactId: artifact.id,
              filename: artifact.name,
              mediaType: artifact.content_type,
              size: artifact.size_bytes,
            })),
          ],
        },
      }),
    },
  )
  if (!response.ok) {
    const message = apiErrorMessage(await response.text(), response.statusText)
    if (response.status === 409) throw new Error('A reply is already in progress for this session.')
    throw new Error(message)
  }
  if (!response.body) throw new Error('Planning response did not include a stream.')
  const reader = response.body.getReader()
  const decoder = new TextDecoder()
  let buffer = ''
  const processFrame = (frame: string) => {
    const data = frame
      .split(/\r?\n/)
      .filter((line) => line.startsWith('data:'))
      .map((line) => line.slice(5).trim())
      .join('\n')
    if (!data || data === '[DONE]') return
    let part: PlanningMessagePart
    try {
      part = JSON.parse(data) as PlanningMessagePart
    } catch {
      return
    }
    onPart(part)
    if (part.type === 'error')
      throw new Error(
        apiErrorMessage(part.errorText ?? '', 'Planning stopped before the reply finished. You can retry.'),
      )
  }
  try {
    for (;;) {
      const { value, done } = await reader.read()
      buffer += decoder.decode(value, { stream: !done })
      const frames = buffer.split(/\r?\n\r?\n/)
      buffer = frames.pop() ?? ''
      for (const frame of frames) processFrame(frame)
      if (done) {
        if (buffer.trim()) processFrame(buffer)
        break
      }
    }
  } finally {
    try {
      await reader.cancel()
    } catch {
      /* the stream may already be closed */
    }
  }
}
export function fetchLifecycleDiagram(workspace: string) {
  return getJSON<{ mermaid: string }>(workspaceURL('/v1/lifecycle-diagram', workspace))
}
// The related read: one record's recorded relationships, grouped and counted
// by the server (component-lineage invariants 40 to 46). It is the only source
// of the Knowledge explorer's lists (req-document-operating-surfaces AC-3.2).
// The workspace is the caller's explicit context, never the stored selection.
export function fetchRelatedLineage(workspace: string, type: RelatedRootType, id: string, signal?: AbortSignal) {
  return getJSON<RelatedLineage>(
    workspaceURL(`/v1/lineage/${encodeURIComponent(type)}/${encodeURIComponent(id)}/related?limit=50`, workspace),
    signal,
  )
}
// The impact read lists merged work built on a superseded version of a
// requirement or System Design (component-lineage).
export function fetchLineageImpact(
  workspace: string,
  type: 'requirement' | 'system_design',
  id: string,
  signal?: AbortSignal,
) {
  return getJSON<LineageImpact>(
    workspaceURL(
      `/v1/lineage/${encodeURIComponent(type)}/${encodeURIComponent(id)}/impact?outdated=true&limit=100`,
      workspace,
    ),
    signal,
  )
}
/**
 * `GET /v1/monitor`. The server pages observations and activity on their own,
 * newest first, 50 of each by default, and serves both totals. A page names
 * the shared limit and offset; without one the request sends neither and
 * reads the default page (component-monitor-drift).
 */
export function fetchMonitorStatus(workspace: string, page?: { limit: number; offset?: number }) {
  if (!page) return getJSON<MonitorStatus>(workspaceURL('/v1/monitor', workspace))
  const query = new URLSearchParams({ limit: String(page.limit), offset: String(page.offset ?? 0) })
  return getJSON<MonitorStatus>(workspaceURL(`/v1/monitor?${query}`, workspace))
}
export async function resolveMonitorDrift(
  workspace: string,
  driftId: string,
  outcome: MonitorDriftOutcome,
  requirementId?: string,
) {
  const response = await fetch(workspaceURL(`/v1/monitor/drift/${encodeURIComponent(driftId)}/resolve`, workspace), {
    method: 'POST',
    headers: mutationHeaders(),
    body: JSON.stringify({ outcome, ...(requirementId ? { requirement_id: requirementId } : {}) }),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<RepositoryDrift>
}
// The task states other than merged and closed.
const openTaskStates = [
  'claiming',
  'queued',
  'running',
  'awaiting_human',
  'approved',
  'parked',
] as const satisfies readonly TaskState[]
// Dependency pickers offer open tasks only. GET /v1/tasks serves one bounded
// page, so they read the 200 newest open tasks in one request rather than the
// workspace's whole history (component-http-api, Task list read).
export function fetchOpenTasks(workspace: string) {
  const params = new URLSearchParams()
  for (const state of openTaskStates) params.append('state', state)
  params.set('limit', '200')
  return getJSON<Task[]>(workspaceURL(`/v1/tasks?${params.toString()}`, workspace))
}
export async function updateTaskContext(
  workspace: string,
  taskId: string,
  change: {
    add: { requirement_ids?: string[]; system_design_ids?: string[] }
    remove: { requirement_ids?: string[]; system_design_ids?: string[] }
  },
) {
  const response = await fetch(workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}/context`, workspace), {
    method: 'POST',
    headers: mutationHeaders(),
    body: JSON.stringify(change),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<import('./types').TaskContext>
}
// The Board map's one read (req-board-map AC-3.1, AC-3.4): every open task
// with its relations, stated next action, and served requirements, plus the
// workspace's requirement progress. The repository filter and the finished
// toggle travel to the server; the response is never paginated.
export function fetchTaskMap(
  workspace: string,
  options: { repositories?: string[]; includeFinished?: boolean } = {},
  signal?: AbortSignal,
) {
  const query = new URLSearchParams()
  for (const repository of options.repositories ?? []) query.append('repository', repository)
  if (options.includeFinished) query.set('include_finished', 'true')
  const suffix = query.toString() ? `?${query}` : ''
  return getJSON<import('./types').TaskMapResponse>(workspaceURL(`/v1/task-map${suffix}`, workspace), signal)
}

// A refused insight read or generation, keeping the HTTP status and the
// server's error code and redacted detail, so the panel branches on the
// status and names the code rather than raw JSON (feature-requirement-insights
// RI-6, RI-7).
export class RequirementInsightError extends Error {
  constructor(
    message: string,
    readonly status: number,
    readonly code?: string,
    readonly detail?: string,
  ) {
    super(message)
  }
}

async function requirementInsightJSON<T>(response: Response): Promise<T> {
  if (response.ok) return response.json() as Promise<T>
  const text = await response.text().catch(() => '')
  let code: string | undefined
  let detail: string | undefined
  try {
    const parsed = JSON.parse(text) as { error?: unknown; detail?: unknown }
    if (typeof parsed.error === 'string') code = parsed.error
    if (typeof parsed.detail === 'string') detail = parsed.detail
  } catch {
    // A non-JSON body keeps only the status.
  }
  throw new RequirementInsightError(
    detail || code || apiErrorMessage(text, response.statusText || `HTTP ${response.status}`),
    response.status,
    code,
    detail,
  )
}

function requirementInsightURL(workspace: string, requirementId: string, view: 'summary' | 'progress' | 'documents') {
  return workspaceURL(`/v1/requirements/${encodeURIComponent(requirementId)}/insights/${view}`, workspace)
}

// The Summary tab's read (req-requirement-insights REQ-2). It never calls
// the model.
export async function fetchRequirementInsightSummary(workspace: string, requirementId: string, signal?: AbortSignal) {
  return requirementInsightJSON<import('./types').RequirementInsightSummary>(
    await fetch(requirementInsightURL(workspace, requirementId, 'summary'), { signal }),
  )
}

// Generates and stores the headline under create_tasks (AC-2.5, AC-2.6).
// 409 insight_headline_current, 503 insight_model_unconfigured, and 502
// insight_generation_failed arrive as RequirementInsightError.
export async function generateRequirementInsightSummary(
  workspace: string,
  requirementId: string,
  signal?: AbortSignal,
) {
  return requirementInsightJSON<import('./types').RequirementInsightSummary>(
    await fetch(requirementInsightURL(workspace, requirementId, 'summary'), {
      method: 'POST',
      headers: mutationHeaders(),
      signal,
    }),
  )
}

// The Charts tab's read (REQ-3).
export async function fetchRequirementInsightProgress(workspace: string, requirementId: string, signal?: AbortSignal) {
  return requirementInsightJSON<import('./types').RequirementInsightProgress>(
    await fetch(requirementInsightURL(workspace, requirementId, 'progress'), { signal }),
  )
}

// The Documents tab's read (REQ-4).
export async function fetchRequirementInsightDocuments(workspace: string, requirementId: string, signal?: AbortSignal) {
  return requirementInsightJSON<import('./types').RequirementInsightDocuments>(
    await fetch(requirementInsightURL(workspace, requirementId, 'documents'), { signal }),
  )
}
// A file with several owners is one row per link, so a row's key is its link.
export function fetchArtifacts(workspace: string) {
  return readCorpusPages<Artifact>(workspaceURL('/v1/artifacts', workspace), (row) =>
    JSON.stringify([row.id, row.role, row.task_id ?? '', row.requirement_id ?? '', row.planning_session_id ?? '']),
  )
}
export async function uploadArtifact(
  workspace: string,
  file: File,
  taskId?: string,
  requirementId?: string,
  role?: Artifact['role'],
  planningSessionId?: string,
) {
  const body = new FormData()
  body.set('file', file)
  if (taskId) body.set('task_id', taskId)
  if (requirementId) body.set('requirement_id', requirementId)
  if (planningSessionId) body.set('planning_session_id', planningSessionId)
  if (role) body.set('role', role)
  const response = await fetch(workspaceURL('/v1/artifacts', workspace), {
    method: 'POST',
    headers: mutationAuthHeaders(),
    body,
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<Artifact>
}

// The list holds deleted overviews too, because their saved versions stay
// readable and links still name them. Each row says whether it is deleted.
export function fetchReferenceDocuments(workspace: string) {
  return readCorpusPages<import('./types').ReferenceDocument>(
    workspaceURL('/v1/reference-documents?include_deleted=true', workspace),
    (document) => document.id,
  )
}
export function fetchSystemDesigns(
  workspace: string,
  options: { includeArchived?: boolean } = {},
): Promise<import('./types').SystemDesignSummary[]> {
  const path = options.includeArchived ? '/v1/system-designs?include_archived=true' : '/v1/system-designs'
  return readCorpusPages<import('./types').SystemDesignSummary>(
    workspaceURL(path, workspace),
    (summary) => summary.document.id,
  )
}
export function fetchSystemDesign(
  id: string,
  workspace: string,
  signal?: AbortSignal,
): Promise<import('./types').SystemDesignView> {
  return getJSON<import('./types').SystemDesignView>(
    workspaceURL(`/v1/system-designs/${encodeURIComponent(id)}`, workspace),
    signal,
  )
}
export function fetchSystemDesignVersions(workspace: string, id: string) {
  return readCorpusPages<import('./types').SystemDesignVersion>(
    workspaceURL(`/v1/system-designs/${encodeURIComponent(id)}/versions`, workspace),
    (version) => corpusVersionKey(version.document_id, version.version),
  )
}
export async function confirmSystemDesignVersion(
  workspace: string,
  id: string,
  version: number,
  expected: number,
  note?: string,
) {
  const response = await fetch(
    workspaceURL(`/v1/system-designs/${encodeURIComponent(id)}/versions/${version}/confirm`, workspace),
    { method: 'POST', headers: { ...mutationHeaders(), 'If-Match': `"${expected}"` }, body: operatorNoteBody(note) },
  )
  if (!response.ok) {
    const body = await response.text()
    const message = apiErrorMessage(body, response.statusText)
    const code = membershipErrorCode(body) ?? ''
    if (response.status === 409 && code === 'system_design_archived')
      throw new SystemDesignConflictError(
        'This System Design document is archived. Restore it before confirming a version.',
      )
    if (response.status === 409)
      throw new SystemDesignConflictError(
        'This design changed while you were reviewing it. The latest versions are loading; review them and try again.',
      )
    throw new Error(message)
  }
  return response.json()
}

async function setSystemDesignArchived<T>(
  workspace: string,
  id: string,
  action: 'archive' | 'restore',
  supersededBy: string[] = [],
): Promise<T> {
  const response = await fetch(workspaceURL(`/v1/system-designs/${encodeURIComponent(id)}/${action}`, workspace), {
    method: 'POST',
    headers: mutationHeaders(),
    body: action === 'archive' ? JSON.stringify({ superseded_by: supersededBy }) : undefined,
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<T>
}

export function archiveSystemDesign(
  workspace: string,
  id: string,
  supersededBy: string[] = [],
): Promise<import('./types').ArchivedSystemDesign> {
  return setSystemDesignArchived(workspace, id, 'archive', supersededBy)
}

export function restoreSystemDesign(workspace: string, id: string): Promise<import('./types').SystemDesign> {
  return setSystemDesignArchived(workspace, id, 'restore')
}

export async function dismissSystemDesignVersion(workspace: string, id: string, version: number, note?: string) {
  const response = await fetch(
    workspaceURL(`/v1/system-designs/${encodeURIComponent(id)}/versions/${version}/dismiss`, workspace),
    { method: 'POST', headers: mutationHeaders(), body: operatorNoteBody(note) },
  )
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<{
    document: import('./types').SystemDesign
    version: import('./types').SystemDesignVersion
  }>
}
export class SystemDesignConflictError extends Error {}
export function fetchDecisions(workspace: string, signal?: AbortSignal) {
  return readCorpusPages<import('./types').Decision>(
    workspaceURL('/v1/decisions', workspace),
    (decision) => decision.id,
    signal,
  )
}
// One decision with its statement, context and rejected alternatives, for
// the Inbox's decision-proposal detail (req-operator-next-action AC-2.9).
export function fetchDecision(id: string, workspace: string, signal?: AbortSignal) {
  return getJSON<import('./types').Decision>(workspaceURL(`/v1/decisions/${encodeURIComponent(id)}`, workspace), signal)
}
// Every live document whose current confirmed version cites each decision,
// for the Decisions surface's counts and the decision page's citing documents
// (req-document-operating-surfaces AC-7.1, AC-8.5). The workspace is explicit.
// A document cites many decisions, and a requirement and a System Design can
// share an ID, so a citation's key names all three.
export async function fetchDecisionCitations(
  workspace: string,
  signal?: AbortSignal,
): Promise<import('./types').DecisionCitationList> {
  const items = await readCorpusPages<import('./types').DecisionCitation>(
    workspaceURL('/v1/decision-citations', workspace),
    (row) => JSON.stringify([row.decision_id, row.tier, row.document_id]),
    signal,
    undefined,
    'items',
  )
  return { items }
}
export async function resolveDecision(workspace: string, id: string, action: 'confirm' | 'dismiss') {
  const response = await fetch(workspaceURL(`/v1/decisions/${encodeURIComponent(id)}/${action}`, workspace), {
    method: 'POST',
    headers: mutationHeaders(),
  })
  if (!response.ok) {
    const message = apiErrorMessage(await response.text(), response.statusText)
    if (response.status === 409) throw new DecisionConflictError(message)
    throw new Error(message)
  }
  return response.json() as Promise<import('./types').Decision>
}
export class DecisionConflictError extends Error {}
// Makes the calling person the owner of a factory decision. The server checks
// the person's right and returns the stored record.
export async function adoptDecision(workspace: string, id: string) {
  const response = await fetch(workspaceURL(`/v1/decisions/${encodeURIComponent(id)}/adopt`, workspace), {
    method: 'POST',
    headers: mutationHeaders(),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<import('./types').Decision>
}
export async function dismissDecisionSupersessionSweep(
  workspace: string,
  decisionId: string,
  documentTier: string,
  documentId: string,
) {
  const response = await fetch(
    workspaceURL(
      `/v1/decisions/${encodeURIComponent(decisionId)}/sweep/${encodeURIComponent(documentTier)}/${encodeURIComponent(documentId)}/dismiss`,
      workspace,
    ),
    { method: 'POST', headers: mutationHeaders() },
  )
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<import('./types').DecisionSupersessionSweepEntry>
}
export function fetchReferenceDocumentVersions(workspace: string, id: string) {
  return readCorpusPages<import('./types').ReferenceDocumentVersion>(
    workspaceURL(`/v1/reference-documents/${encodeURIComponent(id)}/versions`, workspace),
    (version) => corpusVersionKey(version.document_id, version.version),
  )
}
export async function uploadReferenceDocument(workspace: string, file: File, id?: string) {
  const body = new FormData()
  body.set('file', file)
  if (!id) body.set('name', file.name.replace(/\.(md|markdown)$/i, ''))
  const path = id ? `/v1/reference-documents/${encodeURIComponent(id)}/versions` : '/v1/reference-documents'
  // The browser names the form's content type itself, because only it knows
  // the boundary between the parts.
  const response = await fetch(workspaceURL(path, workspace), { method: 'POST', headers: mutationAuthHeaders(), body })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json()
}
export async function deleteReferenceDocument(workspace: string, id: string) {
  const response = await fetch(workspaceURL(`/v1/reference-documents/${encodeURIComponent(id)}`, workspace), {
    method: 'DELETE',
    headers: mutationHeaders(),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
}
// Fetch an attachment's bytes as an object URL for inline preview. The caller
// revokes the returned URL when the preview unmounts.
export async function fetchArtifactObjectURL(workspace: string, artifact: Artifact) {
  const response = await fetch(
    workspaceURL(artifact.download_url ?? `/v1/artifacts/${encodeURIComponent(artifact.id)}`, workspace),
  )
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return URL.createObjectURL(await response.blob())
}
export async function downloadArtifact(workspace: string, artifact: Artifact) {
  const response = await fetch(
    workspaceURL(artifact.download_url ?? `/v1/artifacts/${encodeURIComponent(artifact.id)}`, workspace),
  )
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  const blob = await response.blob()
  const url = URL.createObjectURL(blob)
  const anchor = document.createElement('a')
  anchor.href = url
  anchor.download = artifact.name
  anchor.click()
  URL.revokeObjectURL(url)
}

// The lineage explorer downloads an evidence artifact it only knows by ID. The
// workspace is passed explicitly, so the read is bound to the workspace whose
// lineage listed it rather than whatever the stored selection is by then.
export async function downloadLineageEvidence(workspace: string, artifactId: string, signal?: AbortSignal) {
  const response = await fetch(workspaceURL(`/v1/artifacts/${encodeURIComponent(artifactId)}`, workspace), { signal })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  const blob = await response.blob()
  // A download that the reader left behind saves no file.
  signal?.throwIfAborted()
  const url = URL.createObjectURL(blob)
  const anchor = document.createElement('a')
  anchor.href = url
  anchor.download = artifactId
  anchor.click()
  URL.revokeObjectURL(url)
}

export function fetchWorkspaceConfig(workspace: string) {
  return fetch(workspaceURL('/v1/workspace/config', workspace), { headers: mutationHeaders() }).then(
    async (response) => {
      if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
      const result = (await response.json()) as VersionedWorkspaceConfig
      return {
        ...result,
        document: {
          ...result.document,
          // install_conveyor is a write-time opt-in, so a read never seeds a
          // draft with it (req-repository-onboarding AC-3.1, AC-3.2).
          repos: (result.document.repos ?? []).map(({ install_conveyor: _optIn, ...repo }) => repo),
          monitor: result.document.monitor ?? {
            enabled: false,
            repositories: [],
            poll_interval: '1m',
            startup_window: '24h',
          },
          review: {
            seats: result.document.review?.seats ?? [{}],
            fail_fast: result.document.review?.fail_fast ?? false,
            // Kept only when on, so a save that leaves it off sends no new key.
            ...(result.document.review?.distinct_models ? { distinct_models: true } : {}),
          },
          later_round_review: result.document.later_round_review ?? 'delta',
          refresh_review: result.document.refresh_review ?? 'delta',
          stage_timeouts: {
            spec: result.document.stage_timeouts?.spec ?? '30m',
            implement: result.document.stage_timeouts?.implement ?? '4h',
            review: result.document.stage_timeouts?.review ?? '1h',
          },
        },
      }
    },
  )
}

export class ConfigValidationError extends Error {
  fields: Array<{ field: string; message: string }>

  constructor(message: string, fields: Array<{ field: string; message: string }> = []) {
    super(message)
    this.fields = fields
  }
}

export async function updateWorkspaceConfig(workspace: string, document: WorkspaceConfigDocument, version: number) {
  const response = await fetch(workspaceURL('/v1/workspace/config', workspace), {
    method: 'PUT',
    headers: { ...mutationHeaders(), 'If-Match': String(version) },
    body: JSON.stringify({ document }),
  })
  if (!response.ok) {
    const body = (await response.json().catch(() => null)) as {
      message?: string
      fields?: Array<{ field: string; message: string }>
    } | null
    throw new ConfigValidationError(body?.message ?? body?.fields?.[0]?.message ?? response.statusText, body?.fields)
  }
  return response.json() as Promise<WorkspaceConfigReceipt>
}

// A refused repository install. `installTask` is set only for 409
// repository_install_exists, which names the open or merged task that blocks
// another one (req-repository-onboarding AC-3.3). Every other refusal keeps its
// status, code, and decoded message.
export class RepositoryInstallError extends Error {
  constructor(
    message: string,
    readonly status: number,
    readonly code: string,
    readonly installTask?: RepositoryInstallTask,
  ) {
    super(message)
    this.name = 'RepositoryInstallError'
  }
}

function installTaskFrom(value: unknown): RepositoryInstallTask | undefined {
  if (!value || typeof value !== 'object') return undefined
  const { id, state } = value as { id?: unknown; state?: unknown }
  return typeof id === 'string' && id && typeof state === 'string' && state ? { id, state } : undefined
}

// Files one install task for a saved repository. The server takes the
// repository, its base, and the actor from the saved configuration and the
// session, so the request has no body (req-repository-onboarding AC-3.3;
// component-web-dashboard invariant 32).
export async function installWorkspaceRepository(
  workspace: string,
  repoName: string,
): Promise<RepositoryInstallResult> {
  const response = await fetch(
    workspaceURL(`/v1/workspace/repositories/${encodeURIComponent(repoName)}/install`, workspace),
    { method: 'POST', headers: mutationHeaders() },
  )
  const text = await response.text()
  let parsed: unknown
  try {
    parsed = JSON.parse(text)
  } catch {
    parsed = undefined
  }
  const body = parsed && typeof parsed === 'object' ? (parsed as { error?: unknown; install_task?: unknown }) : {}
  if (!response.ok) {
    const code = typeof body.error === 'string' ? body.error : ''
    const installTask = code === 'repository_install_exists' ? installTaskFrom(body.install_task) : undefined
    throw new RepositoryInstallError(apiErrorMessage(text, response.statusText), response.status, code, installTask)
  }
  const installTask = installTaskFrom(body.install_task)
  if (!installTask)
    throw new RepositoryInstallError('The install answer named no install task.', response.status, 'invalid_response')
  return { install_task: installTask }
}

function mutationHeaders(_legacyToken?: string) {
  return {
    'Content-Type': 'application/json',
    ...mutationAuthHeaders(),
  }
}

function mutationAuthHeaders(_legacyToken?: string) {
  return { 'X-Conveyor-CSRF': '1' }
}

export interface CreateTaskInput {
  body: string
  repo: string
  base_branch?: string
  // Omitted, the server applies the workspace default; never sent with
  // `plan` (req-task-plan-state AC-2.1, AC-2.6).
  plan_state?: 'needed' | 'not_required'
  // A Markdown execution plan becomes plan version 1 (AC-2.2), read against
  // the full commit ID in `plan_base_commit` (AC-2.5) and approved at intake
  // only with `plan_approved: true` (AC-2.3).
  plan?: string
  plan_base_commit?: string
  plan_approved?: boolean
  merge_approval?: boolean
  depends_on?: string[]
  requirement_ids?: string[]
  system_design_ids?: string[]
  // The open crate the task joins at creation. It attaches no requirement by
  // itself (component-crates invariant 7; req-crates AC-3.1).
  crate_id?: string
}

export class TaskIntakeError extends Error {
  code: 'invalid_dependencies' | 'request_failed'
  // The HTTP status of the refusal.
  status: number

  constructor(message: string, code: TaskIntakeError['code'], status: number) {
    super(message)
    this.code = code
    this.status = status
  }
}

export async function createTask(
  workspace: string,
  input: CreateTaskInput,
  attachments: File[] = [],
  idempotencyKey = '',
) {
  const body = new FormData()
  body.set('task', JSON.stringify({ ...input, source: 'dashboard' }))
  if (idempotencyKey) body.set('idempotency_key', idempotencyKey)
  for (const file of attachments) body.append('attachments', file)
  const response = await fetch(workspaceURL('/v1/tasks', workspace), {
    method: 'POST',
    headers: mutationAuthHeaders(),
    body,
  })
  if (!response.ok) {
    const raw = await response.text()
    const message = apiErrorMessage(raw, response.statusText)
    const code = membershipErrorCode(raw) === 'invalid_dependencies' ? 'invalid_dependencies' : 'request_failed'
    throw new TaskIntakeError(message, code, response.status)
  }
  return response.json() as Promise<Task>
}

/**
 * A refused plan act. It keeps the HTTP status so the dialog refetches detail
 * on a 409 and never retries a 400, 403, or 409; the message is the server's
 * decoded text (component-web-task-surfaces invariant 64).
 */
export class PlanActError extends Error {
  constructor(
    message: string,
    readonly status: number,
  ) {
    super(message)
  }
}

async function postPlanAct(workspace: string, path: string, body: Record<string, unknown>) {
  const response = await fetch(workspaceURL(path, workspace), {
    method: 'POST',
    headers: mutationHeaders(),
    body: JSON.stringify(body),
  })
  if (!response.ok) throw new PlanActError(apiErrorMessage(await response.text(), response.statusText), response.status)
  return response.json() as Promise<unknown>
}

export interface TaskPlanStateInput {
  plan_state: 'needed' | 'not_required'
  reason: string
  request_id: string
}

// POST /v1/tasks/{id}/policy carrying plan_state alone, the operator's audited
// plan-state change (req-task-plan-state AC-3.1; component-plan-state
// invariant 4).
export function changeTaskPlanState(workspace: string, taskId: string, input: TaskPlanStateInput) {
  return postPlanAct(workspace, `/v1/tasks/${encodeURIComponent(taskId)}/policy`, { ...input })
}

export interface TaskPlanAttachInput {
  plan: string
  base_commit?: string
  reason: string
  request_id: string
}

// POST /v1/tasks/{id}/plan, the operator's attached plan (req-task-plan-state
// AC-3.2; component-plan-state invariant 5). Approval stays on the gate.
export function attachTaskPlan(workspace: string, taskId: string, input: TaskPlanAttachInput) {
  return postPlanAct(workspace, `/v1/tasks/${encodeURIComponent(taskId)}/plan`, { ...input })
}

export async function removeTaskDependency(
  workspace: string,
  taskId: string,
  dependencyId: string,
  reason: string,
  requestId: string,
) {
  const response = await fetch(
    workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}/dependencies/${encodeURIComponent(dependencyId)}`, workspace),
    {
      method: 'DELETE',
      headers: mutationHeaders(),
      body: JSON.stringify({ reason, request_id: requestId }),
    },
  )
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<{ task: Task; request_id: string; removed: boolean }>
}

export async function addTaskDependency(
  workspace: string,
  taskId: string,
  dependencyId: string,
  reason: string,
  requestId: string,
) {
  const response = await fetch(workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}/dependencies`, workspace), {
    method: 'POST',
    headers: mutationHeaders(),
    body: JSON.stringify({ depends_on_task_id: dependencyId, reason, request_id: requestId }),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<{ task: Task; request_id: string; added: boolean }>
}

export async function redispatchTask(workspace: string, taskId: string) {
  const response = await fetch(workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}/redispatch`, workspace), {
    method: 'POST',
    headers: mutationHeaders(),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<Task>
}

// The task read carries each change of its stale context, which the bounded
// board and detail rows only count.
export function fetchTaskStaleContext(workspace: string, taskId: string, signal?: AbortSignal) {
  return getJSON<{ stale_context?: StaleContext; stale_context_at_claim?: StaleContextClaim }>(
    workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}`, workspace),
    signal,
  )
}

// A person clears stale context by accepting the revision they read. The
// server rechecks the person's right and the current changes, and refuses an
// older revision without changing anything.
export async function acknowledgeStaleContext(workspace: string, taskId: string, revision: string) {
  const response = await fetch(workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}/ack-stale`, workspace), {
    method: 'POST',
    headers: mutationHeaders(),
    body: JSON.stringify({ revision }),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<{ task_id: string; changed: boolean; cleared: StaleContextChange[] }>
}

export async function cancelTask(workspace: string, taskId: string, reason: string) {
  const response = await fetch(workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}/close`, workspace), {
    method: 'POST',
    headers: mutationHeaders(),
    body: JSON.stringify({ reason }),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<Task>
}

// The one assignee a PUT names: a member, a Companion connection, or nobody.
// A member is sent as assignee_user_id and a connection as
// assignee_companion_id, never both, and a clear sends an empty
// assignee_user_id (component-task-lifecycle invariant 26).
export type AssigneeChoice =
  | { kind: 'member'; userId: string }
  | { kind: 'companion'; companionId: string }
  | { kind: 'clear' }

function assigneeBody(choice: AssigneeChoice) {
  switch (choice.kind) {
    case 'member':
      return { assignee_user_id: choice.userId }
    case 'companion':
      return { assignee_companion_id: choice.companionId }
    case 'clear':
      return { assignee_user_id: '' }
  }
}

export async function setTaskAssignee(workspace: string, taskId: string, choice: AssigneeChoice) {
  const response = await fetch(workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}/assignee`, workspace), {
    method: 'PUT',
    headers: mutationHeaders(),
    body: JSON.stringify(assigneeBody(choice)),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<Task>
}

export async function recoverWorkOrder(workspace: string, workOrderId: string, requestId: string, direction?: string) {
  const response = await fetch(workspaceURL(`/v1/work-orders/${encodeURIComponent(workOrderId)}/recover`, workspace), {
    method: 'POST',
    headers: { ...mutationHeaders(), 'Content-Type': 'application/json', 'X-Idempotency-Key': requestId },
    body: JSON.stringify({ request_id: requestId, direction }),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<WorkOrder>
}

export async function preemptWorkOrder(workspace: string, workOrderId: string, reason: string, requestId: string) {
  const response = await fetch(workspaceURL(`/v1/work-orders/${encodeURIComponent(workOrderId)}/preempt`, workspace), {
    method: 'POST',
    headers: { ...mutationHeaders(), 'X-Idempotency-Key': requestId },
    body: JSON.stringify({ reason, request_id: requestId }),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<{
    request_id: string
    work_order: WorkOrder
    revoked_attempt_id: string
    revoked_session_id: string
    grace_bound: string
  }>
}

export async function retryReviewRound(workspace: string, taskId: string, requestId: string, reason: string) {
  const response = await fetch(workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}/review-round/retry`, workspace), {
    method: 'POST',
    headers: { ...mutationHeaders(), 'Content-Type': 'application/json', 'X-Idempotency-Key': requestId },
    body: JSON.stringify({ request_id: requestId, reason }),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<import('./types').ReviewRoundRetryResult>
}

// A refused review seat addition: the HTTP status, the server's error code
// (such as review_round_not_open, review_round_settled, or
// review_seat_addition_conflict), and its message (feature-review-seat-minimum RS-7).
export class ReviewSeatAdditionError extends Error {
  constructor(
    message: string,
    readonly status: number,
    readonly code?: string,
  ) {
    super(message)
  }
}

// Adds `add` seats to the task's open review round in the workspace captured
// when the mutation started. `add` is a count of new seats, never a target.
export async function addReviewSeats(
  taskId: string,
  workspace: string,
  input: { request_id: string; reason: string; add: number },
) {
  const response = await fetch(workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}/review-round/seats`, workspace), {
    method: 'POST',
    headers: mutationHeaders(),
    body: JSON.stringify({ request_id: input.request_id, reason: input.reason, add: input.add }),
  })
  if (!response.ok) {
    const body = await response.text()
    throw new ReviewSeatAdditionError(
      apiErrorMessage(body, response.statusText),
      response.status,
      membershipErrorCode(body),
    )
  }
  return response.json() as Promise<import('./types').ReviewSeatAdditionResult>
}

export async function recoverInterruptedReviewRound(workspace: string, taskId: string, requestId: string) {
  const response = await fetch(
    workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}/review-round/recover`, workspace),
    {
      method: 'POST',
      headers: { ...mutationHeaders(), 'Content-Type': 'application/json', 'X-Idempotency-Key': requestId },
      body: JSON.stringify({ request_id: requestId }),
    },
  )
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<import('./types').InterruptedReviewRecoveryResult>
}

export interface ReviewInput {
  action: InterventionAction
  reasonCode: string
  comment: string
}

export async function reviewTask(workspace: string, taskId: string, input: ReviewInput) {
  const response = await fetch(workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}/review`, workspace), {
    method: 'POST',
    headers: mutationHeaders(),
    body: JSON.stringify({ action: input.action, reason_code: input.reasonCode, comment: input.comment }),
  })
  if (!response.ok) throw await gateMutationError(response)
  return response.json() as Promise<{
    task: Task
    checkout_command?: string
    checkout_available: boolean
    checkout_guidance: string
  }>
}

export async function requestTaskChanges(workspace: string, taskId: string, feedback: string) {
  const response = await fetch(workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}/request-changes`, workspace), {
    method: 'POST',
    headers: mutationHeaders(),
    body: JSON.stringify({ feedback }),
  })
  if (!response.ok) throw await gateMutationError(response)
  return response.json() as Promise<{ task: Task; feedback: string }>
}

export async function mergeTask(workspace: string, taskId: string) {
  const response = await fetch(workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}/merge`, workspace), {
    method: 'POST',
    headers: mutationHeaders(),
  })
  if (!response.ok) throw await gateMutationError(response)
  return response.json() as Promise<Task>
}

export async function fixMergeConflict(workspace: string, taskId: string) {
  const response = await fetch(workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}/merge-conflict-fix`, workspace), {
    method: 'POST',
    headers: mutationHeaders(),
  })
  if (!response.ok) throw await gateMutationError(response)
  return response.json() as Promise<import('./types').WorkOrder>
}

// The first page omits snapshot_id. A later page passes the first page's
// snapshot_id, zero included (component-web-document-surfaces invariant 8).
export function fetchDocumentEvents(
  workspace: string,
  kind: 'requirement' | 'system_design',
  id: string,
  offset: number,
  snapshot?: number,
  signal?: AbortSignal,
) {
  const collection = kind === 'requirement' ? 'requirements' : 'system-designs'
  const params = new URLSearchParams({ limit: '50', offset: String(offset) })
  if (snapshot !== undefined) params.set('snapshot_id', String(snapshot))
  return getJSON<import('./types').DocumentEventPage>(
    workspaceURL(`/v1/${collection}/${encodeURIComponent(id)}/events?${params}`, workspace),
    signal,
  )
}

// One key covers a submission and its network retries (AC-7.5).
export async function restartTask(workspace: string, taskId: string, input: TaskRestartInput) {
  const response = await fetch(workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}/restart`, workspace), {
    method: 'POST',
    headers: { ...mutationHeaders(), 'X-Idempotency-Key': input.request_id },
    body: JSON.stringify(input),
  })
  if (!response.ok) {
    throw new TaskRestartError(
      apiErrorMessage(await response.text(), response.statusText),
      response.headers.get('X-Request-Id'),
    )
  }
  return response.json() as Promise<TaskRestartResult>
}

// Crates (component-crates, Public surfaces). Reads need view_workspace and
// every act needs create_tasks; the server checks both.
export type CrateListState = 'open' | 'closed' | 'all'

export function fetchCrates(workspace: string, state: CrateListState = 'open') {
  return readCorpusPages<import('./types').CrateListRow>(
    workspaceURL(`/v1/crates?state=${state}`, workspace),
    (row) => row.id,
  )
}

// Uncrated tasks for the Independent crates view (req-crates AC-9.2). The
// view shows at most 100 rows and uses X-Conveyor-Total when more exist.
export async function fetchIndependentTasks(workspace: string, signal?: AbortSignal) {
  const response = await fetch(workspaceURL('/v1/tasks?no_crate=true&limit=100', workspace), { signal })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  const items = ((await response.json()) as Task[] | null) ?? []
  const total = Number(response.headers.get('X-Conveyor-Total') ?? items.length)
  return { items, total: Number.isFinite(total) ? total : items.length }
}

export function fetchCrate(workspace: string, crateId: string) {
  return getJSON<import('./types').CrateDetail>(workspaceURL(`/v1/crates/${encodeURIComponent(crateId)}`, workspace))
}

export function fetchCrateActivity(workspace: string, crateId: string, cursor = '') {
  const params = new URLSearchParams({ limit: '25' })
  if (cursor) params.set('cursor', cursor)
  return getJSON<import('./types').CrateActivityPage>(
    workspaceURL(`/v1/crates/${encodeURIComponent(crateId)}/activity?${params.toString()}`, workspace),
  )
}

// The crate insight view (component-crates, Insight view): each member's
// phase and station, the span of the branch map's time axis, and the
// delivery numbers.
export function fetchCrateInsight(workspace: string, crateId: string) {
  return getJSON<import('./types').CrateInsight>(
    workspaceURL(`/v1/crates/${encodeURIComponent(crateId)}/insight`, workspace),
  )
}

// A refused briefing read or generation. It keeps the HTTP status, the
// server's error code, and its redacted detail, so the page tells a 409 from
// another failure and names the code and detail in its notice
// (component-crates invariant 35).
export class CrateBriefingError extends Error {
  constructor(
    message: string,
    readonly status: number,
    readonly code?: string,
    readonly detail?: string,
  ) {
    super(message)
  }
}

async function crateBriefingJSON(response: Response): Promise<import('./types').CrateBriefingView> {
  if (response.ok) return response.json() as Promise<import('./types').CrateBriefingView>
  const text = await response.text().catch(() => '')
  let code: string | undefined
  let detail: string | undefined
  try {
    const parsed = JSON.parse(text) as { error?: unknown; detail?: unknown }
    if (typeof parsed.error === 'string') code = parsed.error
    if (typeof parsed.detail === 'string') detail = parsed.detail
  } catch {
    // A body that is not JSON keeps only the status.
  }
  throw new CrateBriefingError(
    apiErrorMessage(text, response.statusText || `HTTP ${response.status}`),
    response.status,
    code,
    detail,
  )
}

function crateBriefingURL(workspace: string, crateId: string) {
  return workspaceURL(`/v1/crates/${encodeURIComponent(crateId)}/briefing`, workspace)
}

// The stored briefing (req-crate-insights REQ-5). This read never calls the
// model.
export async function fetchCrateBriefing(workspace: string, crateId: string, signal?: AbortSignal) {
  return crateBriefingJSON(await fetch(crateBriefingURL(workspace, crateId), { signal }))
}

// Generates and stores a briefing under create_tasks. 409 crate_empty,
// 409 crate_briefing_current, 502 crate_briefing_failed with its detail, and
// 503 crate_briefing_unconfigured arrive as CrateBriefingError.
export async function generateCrateBriefing(workspace: string, crateId: string) {
  return crateBriefingJSON(
    await fetch(crateBriefingURL(workspace, crateId), { method: 'POST', headers: mutationHeaders() }),
  )
}

export interface CrateInput {
  name?: string
  target_date?: string | null
  branch?: string | null
  requirement_ids?: string[]
  state?: 'open' | 'closed'
}

async function sendCrateJSON<T>(workspace: string, method: string, path: string, body?: unknown) {
  const response = await fetch(workspaceURL(path, workspace), {
    method,
    headers: mutationHeaders(),
    body: body === undefined ? undefined : JSON.stringify(body),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return response.json() as Promise<T>
}

export function createCrate(workspace: string, input: CrateInput) {
  return sendCrateJSON<import('./types').Crate>(workspace, 'POST', '/v1/crates', input)
}

export function updateCrate(workspace: string, crateId: string, input: CrateInput) {
  return sendCrateJSON<import('./types').Crate>(workspace, 'PATCH', `/v1/crates/${encodeURIComponent(crateId)}`, input)
}

export function addTaskToCrate(workspace: string, taskId: string, crateId: string) {
  return sendCrateJSON<Task>(workspace, 'PUT', `/v1/tasks/${encodeURIComponent(taskId)}/crate`, { crate_id: crateId })
}

export function removeTaskFromCrate(workspace: string, taskId: string) {
  return sendCrateJSON<Task>(workspace, 'DELETE', `/v1/tasks/${encodeURIComponent(taskId)}/crate`)
}

// Reply links (component-reply-links, Public surfaces). The two acts for
// people are workspace routes that need create_tasks; the server checks it
// again.

export type DecisionMode = 'ask' | 'auto' | 'product_only'
export type DecisionModeLevel = 'workspace' | 'crate' | 'task'
// What a new task takes for each approval that its request leaves out.
export type TaskApprovalDefaults = { plan_state: 'needed' | 'not_required'; merge_approval: boolean }
// mode is the level's own choice, or null when it sets none. The server resolves
// the other two.
export type DecisionModeSetting = {
  mode: DecisionMode | null
  effective_mode: DecisionMode
  source: DecisionModeLevel | 'default'
  // A workspace and a crate serve it. A task keeps the approvals it has.
  task_defaults?: TaskApprovalDefaults
}

function decisionModeURL(workspace: string, level: DecisionModeLevel, id: string) {
  return workspaceURL(`/v1/${level}s/${encodeURIComponent(id)}/decision-mode`, workspace)
}

export function fetchDecisionMode(workspace: string, level: DecisionModeLevel, id: string, signal?: AbortSignal) {
  return getJSON<DecisionModeSetting>(decisionModeURL(workspace, level, id), signal)
}

/** Saves a level's own choice. A null mode removes the choice of a crate or a task. */
export function saveDecisionMode(workspace: string, level: DecisionModeLevel, id: string, mode: DecisionMode | null) {
  return getJSON<DecisionModeSetting>(decisionModeURL(workspace, level, id), undefined, {
    method: 'PUT',
    headers: mutationHeaders(),
    body: JSON.stringify({ mode }),
  })
}

function replyLinkPath(crateId: string) {
  return `/v1/crates/${encodeURIComponent(crateId)}/reply-link`
}

/**
 * Creates the crate's reply link and revokes the earlier one (AC-9.1). The
 * answer is the only one that carries the link's value. The caller keeps it
 * in component state only: never in a Query or Mutation result, a cache
 * entry, browser storage, or a log line (component-reply-links invariant 3).
 * A refusal, such as 409 `crate_closed`, arrives as an Error whose message
 * the server wrote; no refusal repeats a value.
 */
export async function createReplyLink(workspace: string, crateId: string) {
  const response = await fetch(workspaceURL(replyLinkPath(crateId), workspace), {
    method: 'POST',
    headers: mutationHeaders(),
    cache: 'no-store',
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  return (await response.json()) as import('./types').IssuedReplyLink
}

/** Revokes the crate's reply link (AC-9.6). The server answers 204 with no body, also when the crate has none. */
export async function revokeReplyLink(workspace: string, crateId: string) {
  const response = await fetch(workspaceURL(replyLinkPath(crateId), workspace), {
    method: 'DELETE',
    headers: mutationHeaders(),
  })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
}

// The two public routes of a reply link (component-reply-links invariants
// 1, 6, 9, 10, and 14). They read no credential, so the reply page sends
// none: no cookie, no Authorization header, no workspace, and no CSRF
// header. The link's value travels only in the JSON body. Each request is
// sent once; the page alone decides to send again after a person acts.
const replyRequestInit: RequestInit = {
  method: 'POST',
  headers: { 'Content-Type': 'application/json' },
  credentials: 'omit',
  cache: 'no-store',
  referrerPolicy: 'no-referrer',
  redirect: 'error',
}

/** The answer of the form read. `unavailable` covers 413, 503, every other status, and no answer. */
export type ReplyFormResult =
  | { kind: 'form'; crateName: string }
  | { kind: 'not_found' }
  | { kind: 'too_many' }
  | { kind: 'unavailable' }

/** The answer of a message. `unavailable` covers 413, 503, every other status, and no answer. */
export type ReplySendResult =
  | { kind: 'sent' }
  | { kind: 'refused'; field: string; message: string }
  | { kind: 'too_many' }
  | { kind: 'not_found' }
  | { kind: 'unavailable' }

async function postReply(path: string, body: Record<string, string>, signal?: AbortSignal) {
  try {
    return await fetch(path, { ...replyRequestInit, body: JSON.stringify(body), signal })
  } catch {
    return undefined
  }
}

/** Reads the form of one reply link: the crate's name and nothing else (invariant 7). */
export async function fetchReplyForm(link: string, signal?: AbortSignal): Promise<ReplyFormResult> {
  const response = await postReply('/v1/reply/form', { link }, signal)
  if (!response) return { kind: 'unavailable' }
  if (response.status === 404) return { kind: 'not_found' }
  if (response.status === 429) return { kind: 'too_many' }
  if (response.status !== 200) return { kind: 'unavailable' }
  const parsed = (await response.json().catch(() => null)) as { crate_name?: unknown } | null
  return typeof parsed?.crate_name === 'string'
    ? { kind: 'form', crateName: parsed.crate_name }
    : { kind: 'unavailable' }
}

/**
 * Sends one message through a reply link (AC-9.3). A 400 `invalid_message`
 * gives only its `field` and `message`, which repeat no submitted value. A
 * 404 means that the link is not active (AC-9.4). Any other refusal, or no
 * answer, is `unavailable`: the message can have arrived, so the page does
 * not say that it was lost.
 */
export async function sendReplyMessage(
  link: string,
  type: import('./types').ReplyMessageType,
  text: string,
  signal?: AbortSignal,
): Promise<ReplySendResult> {
  const response = await postReply('/v1/reply/messages', { link, type, text }, signal)
  if (!response) return { kind: 'unavailable' }
  if (response.status === 202) return { kind: 'sent' }
  if (response.status === 404) return { kind: 'not_found' }
  if (response.status === 429) return { kind: 'too_many' }
  if (response.status === 400) {
    const parsed = (await response.json().catch(() => null)) as {
      error?: unknown
      field?: unknown
      message?: unknown
    } | null
    if (parsed?.error === 'invalid_message' && typeof parsed.field === 'string')
      return {
        kind: 'refused',
        field: parsed.field,
        message: typeof parsed.message === 'string' ? (plainErrorText(parsed.message.trim()) ?? '') : '',
      }
  }
  return { kind: 'unavailable' }
}

// Environments (component-environments, Public surfaces). Reads need
// view_workspace and every act needs manage_workspace; the server checks both.

/**
 * A refused environment request. It keeps the HTTP status, the server's error
 * code, and the field the server names, so a form shows the refusal beside
 * that field (component-environments invariant 2; req-environments AC-1.1 to
 * AC-1.5).
 */
export class EnvironmentRequestError extends Error {
  status: number
  code: string
  field: string

  constructor(status: number, code: string, field: string, message: string) {
    super(message)
    this.status = status
    this.code = code
    this.field = field
  }
}

async function environmentRequestError(response: Response) {
  const text = await response.text()
  let code = ''
  let field = ''
  try {
    const body = JSON.parse(text) as { error?: unknown; field?: unknown }
    if (typeof body.error === 'string') code = body.error
    if (typeof body.field === 'string') field = body.field
  } catch {
    // A body that is not JSON keeps no code and no field.
  }
  return new EnvironmentRequestError(response.status, code, field, apiErrorMessage(text, response.statusText))
}

async function environmentRequest(workspace: string, path: string, method: string, body?: unknown) {
  const response = await fetch(workspaceURL(path, workspace), {
    method,
    headers: mutationHeaders(),
    body: body === undefined ? undefined : JSON.stringify(body),
  })
  if (!response.ok) throw await environmentRequestError(response)
  return response
}

// The unarchived environments, or the archived ones on request
// (req-environments AC-1.8).
export function fetchEnvironments(workspace: string, archived: boolean, signal?: AbortSignal) {
  return getJSON<import('./types').EnvironmentRow[]>(
    workspaceURL(`/v1/environments?archived=${archived ? 'true' : 'false'}`, workspace),
    signal,
  )
}

// The largest page the list routes serve (component-http-api invariant 19).
const environmentSuggestionPageLimit = 200

/**
 * A suggestions read whose pages stopped before the served total. The read
 * fails with it instead of showing part of the list as the whole list.
 */
export class EnvironmentSuggestionPagingError extends Error {}

/**
 * Every suggestion of the workspace. The suggestions route serves a default
 * page of 100 rows with the X-Conveyor-Total, X-Conveyor-Limit, and
 * X-Conveyor-Offset headers, so the read follows each page until it holds the
 * served total, however many pages that takes. A manager then sees, accepts,
 * and ignores every suggestion (req-environments AC-1.6;
 * component-environments invariant 16). Every page names the workspace and
 * takes the read's abort signal. An answer without the total header is the
 * whole list. A page that is empty or does not advance the offset before the
 * total is reached fails the read, so no suggestion is dropped without a
 * message. A suggestion that two pages repeat shows once.
 */
export async function fetchEnvironmentSuggestions(workspace: string, signal?: AbortSignal) {
  type Suggestion = import('./types').EnvironmentSuggestion
  const suggestions: Suggestion[] = []
  const seen = new Set<string>()
  let offset = 0
  for (;;) {
    const params = new URLSearchParams({ limit: String(environmentSuggestionPageLimit), offset: String(offset) })
    const response = await fetch(workspaceURL(`/v1/environments/suggestions?${params.toString()}`, workspace), {
      signal,
    })
    if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
    const page = (await response.json()) as Suggestion[] | null
    const items = Array.isArray(page) ? page : []
    for (const item of items) {
      const key = `${item.github_environment}\u0000${item.repository}`
      if (seen.has(key)) continue
      seen.add(key)
      suggestions.push(item)
    }
    const totalHeader = response.headers.get('X-Conveyor-Total')
    if (totalHeader === null) return suggestions
    const total = Number(totalHeader)
    const served = Number(response.headers.get('X-Conveyor-Offset') ?? offset)
    if (!Number.isFinite(total) || !Number.isFinite(served))
      throw new EnvironmentSuggestionPagingError('The suggestions list sent page headers that are not numbers.')
    const next = served + items.length
    if (next >= total) return suggestions
    if (items.length === 0 || next <= offset)
      throw new EnvironmentSuggestionPagingError(
        `The suggestions list stopped at ${next} of ${total} rows. Refresh the page to read it again.`,
      )
    offset = next
  }
}

export async function createEnvironment(workspace: string, input: import('./types').EnvironmentInput) {
  const response = await environmentRequest(workspace, '/v1/environments', 'POST', input)
  return response.json() as Promise<import('./types').EnvironmentRecord>
}

export async function updateEnvironment(
  workspace: string,
  environmentId: string,
  patch: import('./types').EnvironmentInput,
) {
  const response = await environmentRequest(
    workspace,
    `/v1/environments/${encodeURIComponent(environmentId)}`,
    'PATCH',
    patch,
  )
  return response.json() as Promise<import('./types').EnvironmentRecord>
}

// The answer is the only one that ever holds the key's value. The caller keeps
// it in a mounted dialog's state and never in a cache (component-environments
// invariant 11; req-environments AC-2.1).
export async function issueEnvironmentKey(workspace: string, environmentId: string, label: string) {
  const response = await environmentRequest(
    workspace,
    `/v1/environments/${encodeURIComponent(environmentId)}/keys`,
    'POST',
    { label },
  )
  return response.json() as Promise<import('./types').IssuedEnvironmentKey>
}

export async function revokeEnvironmentKey(workspace: string, environmentId: string, keyId: string) {
  await environmentRequest(
    workspace,
    `/v1/environments/${encodeURIComponent(environmentId)}/keys/${encodeURIComponent(keyId)}`,
    'DELETE',
  )
}

export async function ignoreEnvironmentSuggestion(workspace: string, githubEnvironment: string) {
  await environmentRequest(workspace, '/v1/environments/suggestions/ignore', 'POST', {
    github_environment: githubEnvironment,
  })
}

// Turns the automatic fixes of one environment on or off. This route takes the
// one field, and no other environment write carries it.
export async function setEnvironmentAutoFix(workspace: string, environmentId: string, enabled: boolean) {
  await environmentRequest(workspace, `/v1/environments/${encodeURIComponent(environmentId)}/auto-fix`, 'PATCH', {
    auto_fix_enabled: enabled,
  })
}

export const environmentProposalPageSize = 25

export function fetchEnvironmentProposals(workspace: string, offset: number, signal?: AbortSignal) {
  return getJSON<import('./types').EnvironmentProposalPage>(
    workspaceURL(
      `/v1/environment-proposals?state=pending&limit=${environmentProposalPageSize}&offset=${offset}`,
      workspace,
    ),
    signal,
  )
}

export function fetchEnvironmentProposal(workspace: string, proposalId: string) {
  return getJSON<import('./types').EnvironmentProposal>(
    workspaceURL(`/v1/environment-proposals/${encodeURIComponent(proposalId)}`, workspace),
  )
}

// Decides one proposal under the digest that the person read. The answer can
// hold a key value once, so the caller never puts it in a cache.
export async function decideEnvironmentProposal(
  workspace: string,
  proposal: Pick<import('./types').EnvironmentProposal, 'id' | 'digest'>,
  decision: 'approve' | 'reject',
  reason: string,
) {
  const response = await environmentRequest(
    workspace,
    `/v1/environment-proposals/${encodeURIComponent(proposal.id)}/decision`,
    'POST',
    { decision, digest: proposal.digest, ...(reason ? { reason } : {}) },
  )
  return response.json() as Promise<import('./types').EnvironmentProposalOutcome>
}

// The preview links of a task and, once it is merged, its live status, from
// `GET /v1/tasks/{id}` (component-production-feedback, Public surfaces;
// invariant 19). Only those fields are kept. An absent flag is false.
export async function fetchTaskLiveStatus(
  workspace: string,
  taskId: string,
  signal?: AbortSignal,
): Promise<import('./types').TaskLiveStatusAnswer> {
  const task = await getJSON<{
    environments?: import('./types').TaskEnvironmentStatus[] | null
    environments_pending?: boolean
    environment_previews?: import('./types').EnvironmentPreview[] | null
  }>(workspaceURL(`/v1/tasks/${encodeURIComponent(taskId)}`, workspace), signal)
  return {
    environments: task.environments ?? [],
    environments_pending: task.environments_pending === true,
    environment_previews: task.environment_previews ?? [],
  }
}

// Feedback reports (component-feedback-reports v4, Public surfaces). A read
// needs view_workspace and an act needs create_tasks; the server checks both.

// A report list shows one page of 50 reports at a time. The route serves at
// most 200 in one answer (component-http-api invariant 19); that is a limit
// of one request. The served offset and total reach every report of a list
// that does not change between page reads; the route has no snapshot, so a
// report seen again between two reads can move to an earlier page.
export const feedbackReportPageSize = 50

/**
 * One page of `GET /v1/feedback-reports` at `offset`, newest `last_seen`
 * first, with the served total from `X-Conveyor-Total` and the served offset
 * from `X-Conveyor-Offset`. The page keeps the server's order.
 */
export async function fetchFeedbackReports(
  workspace: string,
  filter: import('./types').FeedbackReportFilter,
  offset: number,
  signal?: AbortSignal,
): Promise<import('./types').FeedbackReportPage> {
  const params = new URLSearchParams()
  if (filter.state === 'closed') params.set('state', 'closed')
  if (filter.environment_id) params.set('environment_id', filter.environment_id)
  if (filter.task_id) params.set('task_id', filter.task_id)
  if (filter.crate_id) params.set('crate_id', filter.crate_id)
  if (filter.no_crate) params.set('no_crate', 'true')
  // An explicit false is sent too: it selects the reports that have an
  // environment (component-feedback-reports v9 invariant 21).
  if (filter.no_environment !== undefined) params.set('no_environment', String(filter.no_environment))
  params.set('limit', String(feedbackReportPageSize))
  params.set('offset', String(Math.max(0, offset)))
  const response = await fetch(workspaceURL(`/v1/feedback-reports?${params.toString()}`, workspace), { signal })
  if (!response.ok) throw new Error(apiErrorMessage(await response.text(), response.statusText))
  const items = ((await response.json()) as import('./types').FeedbackReport[] | null) ?? []
  const total = Number(response.headers.get('X-Conveyor-Total') ?? items.length)
  const served = Number(response.headers.get('X-Conveyor-Offset') ?? offset)
  return {
    items,
    total: Number.isFinite(total) ? total : items.length,
    offset: Number.isFinite(served) ? served : offset,
  }
}

export function fetchFeedbackReport(workspace: string, reportId: string, signal?: AbortSignal) {
  return getJSON<import('./types').FeedbackReport>(
    workspaceURL(`/v1/feedback-reports/${encodeURIComponent(reportId)}`, workspace),
    signal,
  )
}

/**
 * What an act's answer means (docs/feedback-reports.md, Acts):
 * - `refused`: the server refused the act and recorded nothing.
 * - `retryable`: the browser is offline, so nothing was sent. No answer of the
 *   server has this outcome.
 * - `unknown`: a server error or no answer. The act may be recorded, so the
 *   page reads the report again and never sends the act again by itself.
 */
export type FeedbackReportActOutcome = 'refused' | 'retryable' | 'unknown'

export class FeedbackReportActError extends Error {
  status: number
  code: string
  field: string
  outcome: FeedbackReportActOutcome

  constructor(status: number, code: string, field: string, message: string, outcome: FeedbackReportActOutcome) {
    super(message)
    this.status = status
    this.code = code
    this.field = field
    this.outcome = outcome
  }
}

/**
 * True while the browser says it is offline. The report requests then fail at
 * once and wait in no offline queue: nothing is sent, so nothing can arrive
 * later on reconnect (component-feedback-reports invariant 18).
 */
export function browserOffline() {
  return !onlineManager.isOnline()
}

async function feedbackReportAct(workspace: string, method: string, path: string, body?: unknown) {
  // Offline, the act is not sent, so the server records nothing.
  if (browserOffline())
    throw new FeedbackReportActError(0, 'offline', '', 'This browser is offline, so nothing was sent.', 'retryable')
  let response: Response
  try {
    response = await fetch(workspaceURL(path, workspace), {
      method,
      headers: mutationHeaders(),
      body: body === undefined ? undefined : JSON.stringify(body),
    })
  } catch {
    // No answer arrived: the act may or may not be recorded.
    throw new FeedbackReportActError(0, '', '', 'No answer arrived.', 'unknown')
  }
  if (response.ok) {
    try {
      return (await response.json()) as import('./types').FeedbackReport
    } catch {
      // The answer broke off: the act is recorded or not, and the page
      // cannot tell which.
      throw new FeedbackReportActError(response.status, '', '', 'The answer was cut off.', 'unknown')
    }
  }
  const text = await response.text().catch(() => '')
  let code = ''
  let field = ''
  try {
    const parsed = JSON.parse(text) as { error?: unknown; field?: unknown }
    if (typeof parsed.error === 'string') code = parsed.error
    if (typeof parsed.field === 'string') field = parsed.field
  } catch {
    // A body that is not JSON keeps no code and no field.
  }
  const outcome: FeedbackReportActOutcome = response.status >= 500 ? 'unknown' : 'refused'
  throw new FeedbackReportActError(response.status, code, field, apiErrorMessage(text, response.statusText), outcome)
}

function feedbackReportPath(reportId: string, rest = '') {
  return `/v1/feedback-reports/${encodeURIComponent(reportId)}${rest}`
}

/** Confirms a possible link, or adds a confirmed one, to one task or one crate. */
export function linkFeedbackReport(
  workspace: string,
  reportId: string,
  target: { task_id: string } | { crate_id: string },
) {
  return feedbackReportAct(workspace, 'POST', feedbackReportPath(reportId, '/links'), target)
}

export function removeFeedbackReportLink(workspace: string, reportId: string, linkId: string) {
  return feedbackReportAct(workspace, 'DELETE', feedbackReportPath(reportId, `/links/${encodeURIComponent(linkId)}`))
}

export function closeFeedbackReport(workspace: string, reportId: string, reason: string) {
  return feedbackReportAct(workspace, 'POST', feedbackReportPath(reportId, '/close'), { reason })
}

export function reopenFeedbackReport(workspace: string, reportId: string) {
  return feedbackReportAct(workspace, 'POST', feedbackReportPath(reportId, '/reopen'))
}

/** Records the fix task and confirms a link to each cause (invariant 18). */
export function setFeedbackReportFixTask(workspace: string, reportId: string, taskId: string, causeTaskIds: string[]) {
  return feedbackReportAct(workspace, 'PUT', feedbackReportPath(reportId, '/fix-task'), {
    task_id: taskId,
    ...(causeTaskIds.length > 0 ? { cause_task_ids: causeTaskIds } : {}),
  })
}

/** Up to 20 merged tasks of the workspace whose title or ID matches `query`. */
export function fetchMergedTasks(workspace: string, query: string, signal?: AbortSignal) {
  const params = new URLSearchParams({ state: 'merged', limit: '20' })
  if (query.trim()) params.set('q', query.trim())
  return getJSON<Task[]>(workspaceURL(`/v1/tasks?${params.toString()}`, workspace), signal)
}

// The Workspace Forum transport (component-forum v2, Public surfaces;
// component-web-dashboard invariants 9, 10, and 13). Every Forum request
// leaves through forumRequest: the dashboard session cookie, JSON bodies,
// `X-Conveyor-CSRF: 1` on every unsafe method, and the browser's own Origin.
// It never sends Authorization. A refusal keeps its status, its JSON `error`
// code, its message, and every `fields[]` entry, or a short plain-text body,
// so lib/forum.ts can show exactly what the server said.
export interface ForumFieldError {
  field: string
  message: string
}

export class ForumRequestError extends Error {
  constructor(
    message: string,
    // 0 when no response arrived.
    readonly status: number,
    // The JSON `error` code, or '' for a plain-text or empty refusal.
    readonly code: string,
    readonly fields: ForumFieldError[],
  ) {
    super(message)
  }

  // No response arrived, so the server may or may not have acted.
  get uncertain() {
    return this.status === 0
  }
}

export interface ForumResponse<T> {
  status: number
  data: T
  headers: Headers
}

export async function forumRequest<T>(input: {
  method: 'GET' | 'POST' | 'PUT' | 'PATCH' | 'DELETE'
  path: string
  body?: unknown
  signal?: AbortSignal
  // A 204 answer carries no JSON to decode.
  noContent?: boolean
}): Promise<ForumResponse<T>> {
  const write = input.method !== 'GET'
  let response: Response
  try {
    response = await fetch(input.path, {
      method: input.method,
      headers: write ? mutationHeaders() : undefined,
      body: input.body === undefined ? undefined : JSON.stringify(input.body),
      cache: 'no-store',
      credentials: 'same-origin',
      signal: input.signal,
    })
  } catch (cause) {
    if (input.signal?.aborted) throw cause
    throw new ForumRequestError('', 0, '', [])
  }
  if (!response.ok) {
    const text = await response.text().catch(() => '')
    throw forumRefusal(response.status, text)
  }
  if (input.noContent) return { status: response.status, data: undefined as T, headers: response.headers }
  let data: unknown
  try {
    data = await response.json()
  } catch {
    // A success without a readable body is not a confirmed result.
    throw new ForumRequestError('', 0, '', [])
  }
  return { status: response.status, data: data as T, headers: response.headers }
}

function forumRefusal(status: number, body: string) {
  const text = body.trim()
  let parsed: unknown
  try {
    parsed = text ? JSON.parse(text) : undefined
  } catch {
    return new ForumRequestError(plainErrorText(text) ?? '', status, '', [])
  }
  const envelope = plainObject(parsed)
  if (!envelope) return new ForumRequestError('', status, '', [])
  const code = typeof envelope.error === 'string' && /^[a-z0-9_.-]{1,64}$/.test(envelope.error) ? envelope.error : ''
  const message = typeof envelope.message === 'string' ? (plainErrorText(envelope.message.trim()) ?? '') : ''
  const fields = Array.isArray(envelope.fields)
    ? envelope.fields.flatMap((entry) => {
        const item = plainObject(entry)
        if (!item || typeof item.field !== 'string' || typeof item.message !== 'string') return []
        const field = plainErrorText(item.field.trim())
        const fieldMessage = plainErrorText(item.message.trim())
        return field && fieldMessage ? [{ field, message: fieldMessage }] : []
      })
    : []
  return new ForumRequestError(message, status, code, fields)
}

/** A refused or failed interview request. `problems` name draft items by their own IDs. */
export class InterviewRequestError extends JSONReadError {
  constructor(
    message: string,
    status: number,
    code: string | undefined,
    readonly problems: InterviewBuildProblem[],
  ) {
    super(message, status, code)
  }
}

async function interviewJSON<T>(
  workspace: string,
  path: string,
  init: { method?: 'POST' | 'PUT'; body?: unknown; signal?: AbortSignal } = {},
): Promise<T> {
  const response = await fetch(`/v1/workspaces/${encodeURIComponent(workspace)}/interviews${path}`, {
    method: init.method ?? 'GET',
    headers: init.method ? mutationHeaders() : undefined,
    body: init.method ? JSON.stringify(init.body) : undefined,
    signal: init.signal,
  })
  if (response.ok) return response.json() as Promise<T>
  const body = await response.text()
  let problems: unknown
  try {
    problems = (JSON.parse(body) as { problems?: unknown } | null)?.problems
  } catch {
    // A proxy can answer with plain text, which names no draft item.
  }
  throw new InterviewRequestError(
    apiErrorMessage(body, response.statusText),
    response.status,
    refusalCode(response, body) || undefined,
    Array.isArray(problems) ? (problems as InterviewBuildProblem[]) : [],
  )
}

export function fetchInterviews(workspace: string, limit: number, offset: number, signal?: AbortSignal) {
  return interviewJSON<InterviewPage>(workspace, `?limit=${limit}&offset=${offset}`, { signal })
}

export function fetchInterview(workspace: string, id: string, signal?: AbortSignal) {
  return interviewJSON<InterviewRecord>(workspace, `/${encodeURIComponent(id)}`, { signal })
}

export function createInterview(workspace: string, state: InterviewState) {
  return interviewJSON<InterviewRecord>(workspace, '', { method: 'POST', body: { state } })
}

export function saveInterview(workspace: string, id: string, revision: number, state: InterviewState) {
  return interviewJSON<InterviewRecord>(workspace, `/${encodeURIComponent(id)}`, {
    method: 'PUT',
    body: { expected_revision: revision, state },
  })
}

export function fetchInterviewBuild(workspace: string, id: string, signal?: AbortSignal) {
  return interviewJSON<InterviewBuildView>(workspace, `/${encodeURIComponent(id)}/build`, { signal })
}

export function buildInterview(workspace: string, id: string, input: InterviewBuildInput) {
  return interviewJSON<InterviewBuildView>(workspace, `/${encodeURIComponent(id)}/build`, {
    method: 'POST',
    body: input,
  })
}
