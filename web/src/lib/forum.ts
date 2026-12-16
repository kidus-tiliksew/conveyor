import type { QueryClient, QueryKey } from '@tanstack/react-query'
import { type ForumFieldError, ForumRequestError, type ForumResponse, forumRequest } from './api'
import type {
  ForumAgent,
  ForumComment,
  ForumGraduation,
  ForumLink,
  ForumLinkKind,
  ForumMember,
  ForumReadMark,
  ForumSubforum,
  ForumSubscription,
  ForumSubscriptionState,
  ForumThread,
  ForumThreadDetail,
  ForumThreadState,
} from './types'

// Typed helpers for the Workspace Forum (component-forum v2, Public surfaces;
// docs/forum.md). Every request goes through api.ts forumRequest, and every
// path segment is encoded once here. The Forum is discussion only: nothing in
// this file sends Forum text to a work order, lineage, a planning prompt, the
// Inbox, or a proposal (DEC-170(1), (6)).

// --- Paths -----------------------------------------------------------------

const segment = encodeURIComponent

function workspacePath(workspace: string) {
  return `/v1/workspaces/${segment(workspace)}`
}

function forumPath(workspace: string) {
  return `${workspacePath(workspace)}/forum`
}

function subforumPath(workspace: string, subforumId: string) {
  return `${forumPath(workspace)}/subforums/${segment(subforumId)}`
}

function threadPath(workspace: string, threadId: string) {
  return `${forumPath(workspace)}/threads/${segment(threadId)}`
}

// --- Cache scope -----------------------------------------------------------

// Every Forum read is keyed by the workspace and the signed-in caller, so an
// answer for one account or workspace can never fill another's entry. The
// shell removes a workspace's entries when the address leaves it and clears
// the cache on sign-out; forumScopeKey adds the caller so an account change
// in the same workspace starts from empty entries too.
export type ForumScope = { workspace: string; callerId: string }

export function forumScopeKey(scope: ForumScope) {
  return ['forum', scope.workspace, scope.callerId] as const
}

export type ForumThreadFilters = {
  subforumId?: string
  state?: ForumThreadState
  unreadOnly?: boolean
}

export const forumKeys = {
  subforums: (scope: ForumScope) => [...forumScopeKey(scope), 'subforums'] as const,
  threads: (scope: ForumScope, filters: ForumThreadFilters) =>
    [
      ...forumScopeKey(scope),
      'threads',
      { subforum: filters.subforumId ?? '', state: filters.state ?? '', unread: filters.unreadOnly === true },
    ] as const,
  thread: (scope: ForumScope, threadId: string) => [...forumScopeKey(scope), 'thread', threadId] as const,
  members: (scope: ForumScope) => [...forumScopeKey(scope), 'members'] as const,
  agents: (scope: ForumScope) => [...forumScopeKey(scope), 'agents'] as const,
}

// The Forum resources the workspace change stream refreshes while a Forum
// route is open (component-web-dashboard invariants 14 to 17): the sub-forum
// rail, the current thread list, and the open thread. The mention picker's
// rosters and the subscription read are not refreshed by a notice.
export const forumStreamResources = new Set(['subforums', 'threads', 'thread'])

// The scope the Forum page shows now, per QueryClient. A read or write that
// started under another scope drops its answer instead of caching or showing
// it, so a late response after an account or workspace switch never reaches
// the next person.
const currentScopes = new WeakMap<QueryClient, string>()

function scopeToken(scope: ForumScope) {
  return JSON.stringify([scope.workspace, scope.callerId])
}

export function setCurrentForumScope(queryClient: QueryClient, scope: ForumScope | undefined) {
  if (scope) currentScopes.set(queryClient, scopeToken(scope))
  else currentScopes.delete(queryClient)
}

export function isCurrentForumScope(queryClient: QueryClient, scope: ForumScope) {
  return currentScopes.get(queryClient) === scopeToken(scope)
}

// Thrown in place of an answer whose scope is no longer the page's.
class ForumStaleScopeError extends Error {
  constructor() {
    super('The Forum changed account or workspace before this answer arrived.')
  }
}

// Runs one request and returns its answer only while its scope is current.
export async function scoped<T>(queryClient: QueryClient, scope: ForumScope, request: () => Promise<T>) {
  const answer = await request()
  if (!isCurrentForumScope(queryClient, scope)) throw new ForumStaleScopeError()
  return answer
}

// The one recovery read after a write whose answer was lost (plan "Write
// then fail": refresh before an explicit new send after uncertainty;
// reconcile other ambiguous edits by GET first; a failed refresh never means
// a failed save). It reads every shown query under the keys again and is true
// only when each one answered after the read started. A write keeps its lock
// and its draft until this is true, and offers Refresh to read again.
// A query counts only once the server has answered a read of it that was
// sent after the lost answer. A value the page writes into the cache itself,
// such as a confirmed subscription change, is not a read and counts for
// nothing. A read that replaced this one before it answered is awaited
// without being cancelled. When a read fails, the act stays locked with
// Refresh, and the failed read's own refusal comes back to be shown there
// (plan "Refusals in check order").
export async function readAgainAfterLostAnswer(
  queryClient: QueryClient,
  keys: QueryKey[],
): Promise<{ ok: boolean; refusal?: ForumRefusal }> {
  const read = new Set<string>()
  const stop = queryClient.getQueryCache().subscribe((event) => {
    if (event.type === 'updated' && event.action.type === 'success' && !event.action.manual) {
      read.add(event.query.queryHash)
    }
  })
  try {
    const answered = (query: { queryHash: string }) => read.has(query.queryHash)
    // A read already out was sent before the answer was lost, so it cannot
    // show the write: it is cancelled, and a new read is sent for each query.
    await Promise.all(keys.map((queryKey) => queryClient.cancelQueries({ queryKey })))
    await Promise.all(keys.map((queryKey) => queryClient.refetchQueries({ queryKey, type: 'active' })))
    const waiting = {
      type: 'active' as const,
      predicate: (query: { queryHash: string; state: { fetchStatus: string } }) =>
        !answered(query) && query.state.fetchStatus === 'fetching',
    }
    for (let round = 0; round < 3; round++) {
      if (!keys.some((queryKey) => queryClient.getQueryCache().findAll({ queryKey, ...waiting }).length > 0)) break
      await Promise.all(
        keys.map((queryKey) => queryClient.refetchQueries({ queryKey, ...waiting }, { cancelRefetch: false })),
      )
    }
    const groups = keys.map((queryKey) => queryClient.getQueryCache().findAll({ queryKey, type: 'active' }))
    if (groups.every((queries) => queries.length > 0 && queries.every(answered))) return { ok: true }
    const failed = groups.flat().find((query) => !answered(query) && query.state.error)
    return { ok: false, refusal: failed ? forumRefusal(failed.state.error) : undefined }
  } finally {
    stop()
  }
}

// --- Page memory per thread ------------------------------------------------

// State of the thread view that must outlive the view: a subscription that is
// confirmed or unknown, a send still out, and a lock after a lost answer. It
// is kept per caller, workspace and thread (and act), so opening another
// thread and returning neither unlocks an act nor shows a value that a newer
// change made old (plan "Subscription state"; "Write then fail"). Everything
// else of the view still resets on a thread change (Thread detail state).
export function threadMemoryKey(scope: ForumScope, threadId: string, part: string) {
  return JSON.stringify([scope.workspace, scope.callerId, threadId, part])
}

export type PageMemory<T> = {
  get: (key: string) => T | undefined
  // An undefined value removes the entry.
  set: (key: string, value: T | undefined) => void
  subscribe: (listener: () => void) => () => void
}

export function pageMemory<T>(): PageMemory<T> {
  const values = new Map<string, T>()
  const listeners = new Set<() => void>()
  return {
    get: (key) => values.get(key),
    set: (key, value) => {
      if (value === undefined) values.delete(key)
      else values.set(key, value)
      for (const listener of listeners) listener()
    },
    subscribe: (listener) => {
      listeners.add(listener)
      return () => {
        listeners.delete(listener)
      }
    },
  }
}

// --- Paging ----------------------------------------------------------------

const threadPageSize = 50
const commentPageSize = 100

type ForumPageInfo = { total: number; limit: number; offset: number }

// The shared paging headers (component-http-api invariant 19). Missing or
// inconsistent headers yield undefined, and the page then offers a refresh
// instead of guessing the next offset.
function readPageInfo(headers: Headers): ForumPageInfo | undefined {
  const read = (name: string) => {
    const raw = headers.get(name)
    if (raw === null || !/^\d{1,10}$/.test(raw.trim())) return undefined
    return Number(raw)
  }
  const total = read('X-Conveyor-Total')
  const limit = read('X-Conveyor-Limit')
  const offset = read('X-Conveyor-Offset')
  if (total === undefined || limit === undefined || offset === undefined || limit < 1) return undefined
  return { total, limit, offset }
}

type LoadedPage<T> = { page?: ForumPageInfo; offset: number; rows: T[] }

// Where paging stands after the loaded pages (plan "Layout and interaction":
// use X-Conveyor-Offset plus X-Conveyor-Limit for the next page while below
// X-Conveyor-Total; stop on empty pages or invalid headers and offer refresh
// rather than loop; Thread list state: stop at total or no progress). The
// last page must answer the offset it asked for with valid headers and bring
// at least one new row before an end; anything else is incomplete, which
// offers Refresh and never asks for another page.
export function pagingProgress<T extends { id: string }>(pages: LoadedPage<T>[]) {
  const last = pages[pages.length - 1]
  if (!last) return { next: undefined, incomplete: false }
  const info = last.page
  if (!info || info.offset !== last.offset) return { next: undefined, incomplete: true }
  const seen = new Set(pages.slice(0, -1).flatMap((page) => page.rows.map((row) => row.id)))
  const fresh = last.rows.filter((row) => !seen.has(row.id)).length
  const end = info.offset + info.limit
  // An empty page is an end only as the first page of an empty list.
  if (last.rows.length === 0) return { next: undefined, incomplete: pages.length > 1 || info.offset < info.total }
  if (fresh === 0) return { next: undefined, incomplete: true }
  return end < info.total ? { next: end, incomplete: false } : { next: undefined, incomplete: false }
}

// Merges pages by ID in arrival order, keeping the first copy's position and
// the newest copy's contents.
export function mergeById<T extends { id: string }>(pages: T[][]): T[] {
  const order: string[] = []
  const rows = new Map<string, T>()
  for (const page of pages) {
    for (const row of page) {
      if (!rows.has(row.id)) order.push(row.id)
      rows.set(row.id, row)
    }
  }
  return order.map((id) => rows.get(id) as T)
}

// --- Transport -------------------------------------------------------------

// One place sees every Forum read and write answer. An access refusal
// (workspace_not_found) from any of them reaches the Forum page's one access
// handler, which hides every act and reads the caller's identity again before
// it offers an act again (component-web-dashboard invariant 11; plan
// "capability-loss"). The page registers the handler for its workspace.
const accessRefusalListeners = new Map<string, { token: string; notify: () => void }>()

export function onForumAccessRefusal(scope: ForumScope, notify: () => void) {
  const entry = { token: scopeToken(scope), notify }
  accessRefusalListeners.set(scope.workspace, entry)
  return () => {
    if (accessRefusalListeners.get(scope.workspace) === entry) accessRefusalListeners.delete(scope.workspace)
  }
}

async function call<T>(workspace: string, input: Parameters<typeof forumRequest>[0]) {
  // The caller scope that sent the request. A refusal reaches the handler
  // only while that same caller and workspace are shown, so a late refusal
  // for an earlier caller never hides the next caller's acts.
  const sentBy = accessRefusalListeners.get(workspace)?.token
  try {
    return await forumRequest<T>(input)
  } catch (error) {
    const current = accessRefusalListeners.get(workspace)
    if (isAccessRefusal(error) && current && sentBy !== undefined && current.token === sentBy) current.notify()
    throw error
  }
}

// A sequence number taken when a request starts or a write completes. A read
// whose number is lower than the last completed write started before that
// write finished, so its answer can be older than the write.
let forumSequence = 0

export function nextForumSequence() {
  forumSequence += 1
  return forumSequence
}

// --- Reads -----------------------------------------------------------------

export async function fetchForumSubforums(workspace: string, signal?: AbortSignal) {
  const answer = await call<{ subforums?: ForumSubforum[] }>(workspace, {
    method: 'GET',
    path: `${forumPath(workspace)}/subforums`,
    signal,
  })
  return arrayOf(answer.data?.subforums)
}

export type ForumThreadPage = { threads: ForumThread[]; page?: ForumPageInfo; offset: number }

export async function fetchForumThreads(
  workspace: string,
  filters: ForumThreadFilters,
  offset: number,
  signal?: AbortSignal,
): Promise<ForumThreadPage> {
  const params = new URLSearchParams()
  if (filters.subforumId) params.set('subforum_id', filters.subforumId)
  if (filters.state) params.set('state', filters.state)
  if (filters.unreadOnly) params.set('unread_only', 'true')
  params.set('limit', String(threadPageSize))
  params.set('offset', String(offset))
  const answer = await call<{ threads?: ForumThread[] }>(workspace, {
    method: 'GET',
    path: `${forumPath(workspace)}/threads?${params.toString()}`,
    signal,
  })
  return { threads: arrayOf(answer.data?.threads), page: readPageInfo(answer.headers), offset }
}

// requestSeq is the sequence number taken when the read was sent, so a read
// that started before a write completed cannot replace that write's answer.
type ForumThreadDetailPage = ForumThreadDetail & { page?: ForumPageInfo; offset: number; requestSeq: number }

export async function fetchForumThread(
  workspace: string,
  threadId: string,
  offset: number,
  signal?: AbortSignal,
): Promise<ForumThreadDetailPage> {
  const params = new URLSearchParams({ limit: String(commentPageSize), offset: String(offset) })
  const requestSeq = nextForumSequence()
  const answer = await call<ForumThreadDetail>(workspace, {
    method: 'GET',
    path: `${threadPath(workspace, threadId)}?${params.toString()}`,
    signal,
  })
  const detail = answer.data
  if (!detail || typeof detail !== 'object' || !detail.thread || detail.thread.id !== threadId) {
    throw new ForumRequestError('', 0, '', [])
  }
  return {
    thread: detail.thread,
    links: arrayOf(detail.links),
    comments: arrayOf(detail.comments),
    subscription_state: subscriptionStateOf(detail.subscription_state),
    page: readPageInfo(answer.headers),
    offset,
    requestSeq,
  }
}

export async function fetchForumMembers(workspace: string, signal?: AbortSignal) {
  const answer = await call<{ members?: ForumMember[] }>(workspace, {
    method: 'GET',
    path: `${forumPath(workspace)}/members`,
    signal,
  })
  return arrayOf(answer.data?.members)
}

export async function fetchForumAgents(workspace: string, signal?: AbortSignal) {
  const answer = await call<{ agents?: ForumAgent[] }>(workspace, {
    method: 'GET',
    path: `${workspacePath(workspace)}/companions/agents`,
    signal,
  })
  return arrayOf(answer.data?.agents)
}

export async function fetchForumSubscription(workspace: string, threadId: string, signal?: AbortSignal) {
  const answer = await call<ForumSubscription>(workspace, {
    method: 'GET',
    path: `${threadPath(workspace, threadId)}/subscription`,
    signal,
  })
  return confirmedSubscription(answer, threadId)
}

// --- Writes ----------------------------------------------------------------

type SubforumInput = {
  slug: string
  name: string
  description: string
  humans_only: boolean
  max_agent_rounds: number
}

export async function createForumSubforum(workspace: string, input: SubforumInput) {
  return (
    await call<ForumSubforum>(workspace, { method: 'POST', path: `${forumPath(workspace)}/subforums`, body: input })
  ).data
}

export async function updateForumSubforum(
  workspace: string,
  subforumId: string,
  changes: Partial<Omit<SubforumInput, 'slug'>>,
) {
  return (
    await call<ForumSubforum>(workspace, { method: 'PATCH', path: subforumPath(workspace, subforumId), body: changes })
  ).data
}

export async function archiveForumSubforum(workspace: string, subforumId: string) {
  return (
    await call<ForumSubforum>(workspace, { method: 'POST', path: `${subforumPath(workspace, subforumId)}/archive` })
  ).data
}

export async function createForumThread(
  workspace: string,
  input: { subforum_id: string; title: string; body: string; humans_only?: boolean },
) {
  return (await call<ForumThread>(workspace, { method: 'POST', path: `${forumPath(workspace)}/threads`, body: input }))
    .data
}

export async function updateForumThread(
  workspace: string,
  threadId: string,
  changes: { state?: ForumThreadState; humans_only?: boolean },
) {
  return (await call<ForumThread>(workspace, { method: 'PATCH', path: threadPath(workspace, threadId), body: changes }))
    .data
}

export async function postForumComment(
  workspace: string,
  threadId: string,
  input: { body: string; parent_comment_id?: string },
) {
  return (
    await call<ForumComment>(workspace, {
      method: 'POST',
      path: `${threadPath(workspace, threadId)}/comments`,
      body: input,
    })
  ).data
}

export async function markForumThreadRead(workspace: string, threadId: string) {
  return (await call<ForumReadMark>(workspace, { method: 'POST', path: `${threadPath(workspace, threadId)}/read` }))
    .data
}

export async function addForumLink(
  workspace: string,
  threadId: string,
  input: { target_kind: ForumLinkKind; target_ref: string },
) {
  return (
    await call<ForumLink>(workspace, { method: 'POST', path: `${threadPath(workspace, threadId)}/links`, body: input })
  ).data
}

export async function removeForumLink(workspace: string, threadId: string, linkId: string) {
  await call<void>(workspace, {
    method: 'DELETE',
    path: `${threadPath(workspace, threadId)}/links/${segment(linkId)}`,
    noContent: true,
  })
}

export async function graduateForumThread(
  workspace: string,
  threadId: string,
  input: { repo: string; idempotency_key: string },
) {
  const answer = await call<ForumGraduation>(workspace, {
    method: 'POST',
    path: `${threadPath(workspace, threadId)}/graduate/task`,
    body: input,
  })
  if (!answer.data || typeof answer.data.task_id !== 'string' || !answer.data.task_id) {
    throw new ForumRequestError('', 0, '', [])
  }
  return { ...answer.data, created: answer.status === 201 }
}

export async function exportForumPlanningBrief(workspace: string, threadId: string) {
  const answer = await call<{ markdown?: string }>(workspace, {
    method: 'POST',
    path: `${threadPath(workspace, threadId)}/export-planning`,
  })
  if (typeof answer.data?.markdown !== 'string') throw new ForumRequestError('', 0, '', [])
  return answer.data.markdown
}

export async function setForumSubscription(workspace: string, threadId: string, state: ForumSubscriptionState) {
  const answer = await call<ForumSubscription>(workspace, {
    method: 'PUT',
    path: `${threadPath(workspace, threadId)}/subscription`,
    body: { state },
  })
  return confirmedSubscription(answer, threadId)
}

function confirmedSubscription(answer: ForumResponse<ForumSubscription>, threadId: string) {
  const state = subscriptionStateOf(answer.data?.state)
  if (!state || answer.data.thread_id !== threadId) throw new ForumRequestError('', 0, '', [])
  return state
}

function subscriptionStateOf(value: unknown): ForumSubscriptionState | undefined {
  return value === 'subscribed' || value === 'unsubscribed' ? value : undefined
}

function arrayOf<T>(value: T[] | undefined | null): T[] {
  return Array.isArray(value) ? value : []
}

// --- Refusals --------------------------------------------------------------

// The page's own words for a refusal that arrives without a message
// (component-forum v2, State and failure). A server message always wins.
const refusalFallbacks: Record<string, string> = {
  unauthorized: 'Sign in again.',
  workspace_conflict: 'Choose one workspace.',
  workspace_not_found: 'You cannot open this workspace or use this action.',
  forbidden: 'Check the agent or work claim.',
  body_too_large: 'Send less text.',
  validation_failed: 'Check the marked fields.',
  not_found: 'This item is not available in this workspace.',
  subforum_archived: 'This sub-forum is archived.',
  thread_archived: 'This thread is archived. Reopen it first.',
  thread_humans_only: 'Only people can post here.',
  claim_post_limit_reached: 'This work order has reached its three-post limit.',
  slug_conflict: 'Choose another sub-forum address.',
  idempotency_conflict: 'This request already has different task details. Check the existing task.',
  task_intake_refused: 'Conveyor did not accept the task.',
}

const uncertainWriteMessage = 'The server did not confirm the change. Refresh before you try again.'
const failedReadMessage = 'Conveyor could not read this. Check your connection and try again.'

export type ForumRefusal = {
  message: string
  code: string
  status: number
  fields: ForumFieldError[]
  // No response arrived, so the write may have happened.
  uncertain: boolean
}

// What the page shows for a failed Forum request: the exact server message
// and every field message, or the page's fallback for the code or status.
// `write` chooses the wording when no response arrived.
export function forumRefusal(error: unknown, options: { write: boolean; fallback?: string } = { write: false }) {
  if (!(error instanceof ForumRequestError)) {
    return {
      message: options.write ? uncertainWriteMessage : failedReadMessage,
      code: '',
      status: 0,
      fields: [],
      uncertain: options.write,
    } satisfies ForumRefusal
  }
  let message = error.message
  if (!message && error.status === 0) message = options.write ? uncertainWriteMessage : failedReadMessage
  if (!message) message = options.fallback && error.code === 'validation_failed' ? options.fallback : ''
  if (!message && error.code) message = refusalFallbacks[error.code] ?? `Conveyor refused this request (${error.code}).`
  if (!message) message = statusFallback(error.status)
  return {
    message,
    code: error.code,
    status: error.status,
    fields: error.fields,
    uncertain: error.status === 0 && options.write,
  } satisfies ForumRefusal
}

function statusFallback(status: number) {
  if (status === 401) return refusalFallbacks.unauthorized
  // The session proof failed before the Forum handler ran.
  if (status === 403) return 'Reload the page and try again.'
  if (status === 400) return 'Reload this list.'
  if (status === 404) return refusalFallbacks.workspace_not_found
  if (status >= 500) return 'Conveyor could not finish this request. Try again.'
  return `Conveyor refused this request (HTTP ${status}).`
}

// A refusal that means the caller's access changed: the page hides the act
// and reads the caller's identity again before it offers the act again.
export function isAccessRefusal(error: unknown) {
  return error instanceof ForumRequestError && error.code === 'workspace_not_found'
}

// --- Input bounds ----------------------------------------------------------

// A character is one Unicode code point (component-forum invariant 9).
export function codePoints(text: string) {
  let count = 0
  for (const _ of text) count++
  return count
}

const encoder = new TextEncoder()

export function utf8Bytes(text: string) {
  return encoder.encode(text).length
}

export const forumBounds = {
  slug: /^[a-z0-9][a-z0-9-]{0,39}$/,
  subforumName: 120,
  subforumDescription: 2000,
  maxAgentRounds: 100,
  title: 200,
  threadBodyBytes: 32 * 1024,
  commentBodyBytes: 16 * 1024,
  targetRefBytes: 1024,
  mentions: 50,
}

// The first problem with a post body, or '' when it can be sent.
export function bodyProblem(body: string, maxBytes: number) {
  if (!body.trim()) return 'Write some text first.'
  const bytes = utf8Bytes(body)
  if (bytes > maxBytes) return `This text is ${bytes - maxBytes} bytes too long. Make it shorter.`
  return ''
}

export function titleProblem(title: string) {
  const length = codePoints(title.trim())
  if (length === 0) return 'Write a title.'
  if (length > forumBounds.title) return `Use at most ${forumBounds.title} characters in the title.`
  return ''
}

// --- Mentions --------------------------------------------------------------

// A mention is `@` and the longest run of A-Z, a-z, 0-9, `_`, and `-`, where
// the `@` starts the text or follows whitespace or `(` (component-forum
// invariant 10). Whitespace is Unicode White_Space, as the server reads it
// (internal/forum/mentions.go); JavaScript's \s differs from it.
const mentionPattern = /(^|[\p{White_Space}(])@([A-Za-z0-9_-]+)/gu

// One place in a returned body where a resolved mention stands. `start` is
// the UTF-16 offset of the `@` and `end` the offset after the token.
export type BodyMention = { start: number; end: number; token: string } & (
  | { kind: 'person'; name: string }
  | { kind: 'agent' }
)

// Finds the mentions the server resolved, in the raw body as it was returned.
// A person is shown by the display name the server returned for that user
// ID; an agent by its handle. Any other token stays plain text. Only the
// server resolves mentions; this never adds one.
export function bodyMentions(
  body: string,
  mentionedUsers: { user_id: string; display_name: string }[],
  handles: string[],
) {
  const people = new Map(mentionedUsers.map((user) => [user.user_id, user.display_name]))
  const agents = new Set(handles)
  const mentions: BodyMention[] = []
  for (const match of body.matchAll(mentionPattern)) {
    const token = match[2]
    const start = match.index + match[1].length
    const end = start + 1 + token.length
    const name = people.get(token)
    if (name !== undefined) mentions.push({ kind: 'person', start, end, token, name: name || token })
    else if (agents.has(token)) mentions.push({ kind: 'agent', start, end, token })
  }
  return mentions
}

// The mention token the caret is in, if any: its start (the `@`) and the
// typed text after it.
export function mentionAtCaret(text: string, caret: number) {
  const before = text.slice(0, caret)
  const match = /(^|[\s(])@([A-Za-z0-9_-]*)$/.exec(before)
  if (!match) return undefined
  const start = caret - match[2].length - 1
  // The token runs on past the caret while the text continues it.
  const rest = /^[A-Za-z0-9_-]*/.exec(text.slice(caret))?.[0] ?? ''
  return { start, end: caret + rest.length, query: match[2] }
}

export type MentionOption =
  | { kind: 'person'; token: string; label: string; detail: string }
  | { kind: 'agent'; token: string; label: string; detail: string }

// Picker options for a typed query, people first. A person is inserted as
// `@<user ID>` and an agent as `@<handle>`, never by display name or email.
// Every match is offered: the 50-mention limit is per post (component-forum
// invariant 9), not per directory, and the picker list scrolls.
export function mentionOptions(query: string, members: ForumMember[], agents: ForumAgent[]) {
  const needle = query.toLowerCase()
  const matches = (...values: string[]) => !needle || values.some((value) => value.toLowerCase().includes(needle))
  const people: MentionOption[] = members
    .filter((member) => matches(member.user_id, member.display_name))
    .map((member) => ({
      kind: 'person',
      token: member.user_id,
      label: member.display_name || member.user_id,
      detail: member.user_id,
    }))
  const agentOptions: MentionOption[] = agents
    .filter((agent) => matches(agent.handle, agent.display_name, agent.companion_name))
    .map((agent) => ({
      kind: 'agent',
      token: agent.handle,
      label: `@${agent.handle}`,
      detail: [agent.display_name, agent.companion_name].filter(Boolean).join(' · '),
    }))
  return [...people, ...agentOptions]
}

// Replaces only the token at the caret with the chosen mention and a space.
export function insertMention(text: string, token: { start: number; end: number }, value: string) {
  const inserted = `@${value} `
  const next = text.slice(0, token.start) + inserted + text.slice(token.end).replace(/^ /, '')
  return { text: next, caret: token.start + inserted.length }
}

// --- Links -----------------------------------------------------------------

// The stored links of one thread that name the same target. `relations` holds
// each relation other than `related` once, in the order of the links.
export type ForumLinkGroup = { key: string; links: [ForumLink, ...ForumLink[]]; relations: string[] }

// Groups links by kind and reference. A group stands where its first link
// stood. Two links of different kinds never share a group, whatever their
// references hold, because the key is the JSON of the pair.
export function linkGroups(links: ForumLink[]) {
  const groups = new Map<string, ForumLinkGroup>()
  for (const link of links) {
    const key = JSON.stringify([link.target_kind, link.target_ref])
    const group = groups.get(key)
    if (!group) {
      groups.set(key, { key, links: [link], relations: link.relation === 'related' ? [] : [link.relation] })
      continue
    }
    group.links.push(link)
    if (link.relation !== 'related' && !group.relations.includes(link.relation)) group.relations.push(link.relation)
  }
  return [...groups.values()]
}

// --- Comment tree ----------------------------------------------------------

export const maxCommentDepth = 32

type TreeRow = {
  comment: ForumComment
  depth: number
  // The parent is not loaded yet, so the row starts a placeholder branch.
  orphan: boolean
  childCount: number
}

// Orders loaded comments depth first: each root in response order, then its
// replies in response order. Built iteratively from a map, so a deep tree
// cannot overflow the stack, and guarded against cycles and duplicates. A
// comment whose parent is not loaded starts its own branch with a placeholder.
export function commentTree(comments: ForumComment[]): TreeRow[] {
  const byId = new Map<string, ForumComment>()
  for (const comment of comments) if (!byId.has(comment.id)) byId.set(comment.id, comment)
  const children = new Map<string, string[]>()
  const roots: { id: string; orphan: boolean }[] = []
  for (const comment of byId.values()) {
    const parent = comment.parent_comment_id
    if (parent && parent !== comment.id && byId.has(parent)) {
      const list = children.get(parent) ?? []
      list.push(comment.id)
      children.set(parent, list)
    } else {
      roots.push({ id: comment.id, orphan: Boolean(parent) })
    }
  }
  const rows: TreeRow[] = []
  const seen = new Set<string>()
  const visit = (rootId: string, orphan: boolean) => {
    const stack: { id: string; depth: number; orphan: boolean }[] = [{ id: rootId, depth: orphan ? 2 : 1, orphan }]
    while (stack.length > 0) {
      const next = stack.pop() as { id: string; depth: number; orphan: boolean }
      if (seen.has(next.id)) continue
      seen.add(next.id)
      const comment = byId.get(next.id) as ForumComment
      const kids = (children.get(next.id) ?? []).filter((id) => !seen.has(id))
      rows.push({ comment, depth: next.depth, orphan: next.orphan, childCount: kids.length })
      for (let index = kids.length - 1; index >= 0; index--) {
        stack.push({ id: kids[index], depth: next.depth + 1, orphan: false })
      }
    }
  }
  for (const root of roots) visit(root.id, root.orphan)
  // A cycle among loaded comments leaves rows unreached; show them flat.
  for (const comment of byId.values()) if (!seen.has(comment.id)) visit(comment.id, true)
  return rows
}

// --- Links -----------------------------------------------------------------

export const linkKindLabels: Record<ForumLinkKind, string> = {
  task: 'Task',
  requirement: 'Requirement',
  system_design: 'System Design',
  decision: 'Decision',
  feedback_report: 'Report',
  repo_path: 'File',
}

export const linkRelationLabels: Record<string, string> = {
  related: 'Related',
  origin: 'Origin',
  graduated_task: 'Created task',
}

// Where a link opens inside the same workspace, or undefined when the kind
// has no page: a report or a file shows its exact reference to copy. A
// reference is never read as a URL.
type LinkDestination =
  | { to: '/w/$workspaceId/tasks/$taskId'; params: { taskId: string } }
  | { to: '/w/$workspaceId/requirements'; search: { requirement: string } }
  | { to: '/w/$workspaceId/system-design'; search: { document: string } }
  | { to: '/w/$workspaceId/decisions/$decisionId'; params: { decisionId: string } }

export function linkDestination(link: Pick<ForumLink, 'target_kind' | 'target_ref'>): LinkDestination | undefined {
  switch (link.target_kind) {
    case 'task':
      return { to: '/w/$workspaceId/tasks/$taskId', params: { taskId: link.target_ref } }
    case 'requirement':
      return { to: '/w/$workspaceId/requirements', search: { requirement: link.target_ref } }
    case 'system_design':
      return { to: '/w/$workspaceId/system-design', search: { document: link.target_ref } }
    case 'decision':
      return { to: '/w/$workspaceId/decisions/$decisionId', params: { decisionId: link.target_ref } }
    default:
      return undefined
  }
}

// --- Authors ---------------------------------------------------------------

export function authorView(author: ForumThread['author'] | undefined) {
  if (author?.actor_type === 'companion') {
    return {
      kind: 'agent' as const,
      badge: 'Agent',
      name: author.agent_handle ? `@${author.agent_handle}` : author.companion_name || author.companion_id,
      detail: author.agent_handle ? author.companion_name || author.companion_id : '',
      identity: author.companion_id,
    }
  }
  return {
    kind: 'member' as const,
    badge: 'Member',
    name: author?.display_name || author?.user_id || 'Unknown member',
    detail: '',
    identity: author?.user_id ?? '',
  }
}
