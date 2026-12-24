// The Workspace Forum page (req-forum AC-6.1 to AC-6.4; component-forum v2;
// component-web-dashboard v69). A fake server answers in the shapes that
// internal/httpapi/forum_responses.go writes and docs/forum.md documents: list
// envelopes, thread detail with `thread`, `links`, `comments`, and
// `subscription_state`, the paging headers, and JSON refusals with `error`,
// `message`, and `fields`. A mocked answer proves the page, not the server:
// the Go handler tests prove the server.
import { mkdirSync } from 'node:fs'
import { join } from 'node:path'
import { expect, type Locator, type Page, type Route, test } from '@playwright/test'
import type {
  ForumAgent,
  ForumComment,
  ForumLink,
  ForumMember,
  ForumSubforum,
  ForumSubscriptionState,
  ForumThread,
} from '../src/lib/types'
import { callerIdentity } from './helpers/caller-identity'
import { installQueryClientProbe, type QueryClientLike, withQueryClient } from './helpers/query-client'
import { controlWorkspaceChanges } from './helpers/workspace-changes'

const workspace = 'demo'
const forum = `/v1/workspaces/${workspace}/forum`
const now = '2026-12-13T09:00:00Z'

const viewerCaps = ['view_workspace']
const executorCaps = [...viewerCaps, 'claim_work', 'forum_participate']
const maintainerCaps = [...executorCaps, 'create_tasks', 'forum_moderate']
const operatorCaps = [...maintainerCaps, 'manage_workspace', 'manage_membership']

function subforum(id: string, slug: string, name: string, overrides: Partial<ForumSubforum> = {}): ForumSubforum {
  return {
    id,
    slug,
    name,
    description: '',
    humans_only: false,
    max_agent_rounds: slug === 'observations' ? 1 : 3,
    archived_at: null,
    created_at: now,
    updated_at: now,
    ...overrides,
  }
}

const seeded = () => [
  subforum('default-product', 'product', 'Product'),
  subforum('default-architecture', 'architecture', 'Architecture'),
  subforum('default-observations', 'observations', 'Observations'),
  subforum('default-general', 'general', 'General'),
]

const person = (user_id: string, display_name: string) => ({ actor_type: 'user' as const, user_id, display_name })
const companion = (handle?: string) => ({
  actor_type: 'companion' as const,
  companion_id: 'cmp_1',
  companion_name: 'Review crew',
  ...(handle ? { agent_handle: handle } : {}),
})

type StoredThread = ForumThread & {
  body: string
  comments: ForumComment[]
  links: ForumLink[]
  subscription: ForumSubscriptionState
}

function thread(id: string, overrides: Partial<StoredThread> = {}): StoredThread {
  return {
    id,
    subforum_id: 'default-product',
    title: `Thread ${id}`,
    body: `Body of ${id}`,
    state: 'open',
    humans_only: false,
    author: person('usr_ada', 'Ada Lovelace'),
    mentioned_users: [],
    mentioned_handles: [],
    last_activity_at: now,
    comment_count: 0,
    created_at: now,
    updated_at: now,
    has_unread: false,
    comments: [],
    links: [],
    subscription: 'unsubscribed',
    ...overrides,
  }
}

function comment(id: string, threadId: string, parent: string | null, overrides: Partial<ForumComment> = {}) {
  return {
    id,
    thread_id: threadId,
    parent_comment_id: parent,
    body: `Comment ${id}`,
    author: person('usr_bo', 'Bo Builder'),
    mentioned_users: [],
    mentioned_handles: [],
    created_at: now,
    ...overrides,
  } satisfies ForumComment
}

function link(
  id: string,
  target_kind: ForumLink['target_kind'],
  target_ref: string,
  relation: ForumLink['relation'] = 'related',
): ForumLink {
  return { id, thread_id: 't1', target_kind, target_ref, relation, created_at: now }
}

type Reply = { status?: number; json?: unknown; body?: string; abort?: boolean; headers?: Record<string, string> }
type Recorded = { method: string; path: string; search: URLSearchParams; body: unknown }

interface Server {
  identity: { id: string; display_name: string; capabilities: string[] }
  identityReads: number
  subforums: ForumSubforum[]
  threads: StoredThread[]
  members: ForumMember[]
  agents: ForumAgent[]
  otherThreads: StoredThread[]
  requests: Recorded[]
  // Replaces or delays one answer. Undefined keeps the fake server's answer.
  reply?: (request: Recorded) => Reply | undefined | Promise<Reply | undefined>
  graduations: Map<string, string>
}

// The distinct query strings of matching reads, in first-seen order. React
// StrictMode in the dev server sends a first read twice.
function distinctSearches(requests: Recorded[]) {
  return [...new Set(requests.map((request) => request.search.toString()))]
}

function forumRequests(server: Server, method: string, suffix: string | RegExp) {
  return server.requests.filter(
    (request) =>
      request.method === method &&
      (typeof suffix === 'string' ? request.path === `${forum}${suffix}` : suffix.test(request.path)),
  )
}

// The fake server. Shell reads get fixed answers; Forum routes follow
// internal/httpapi/forum_routes.go; anything else answers 404.
async function mockServer(page: Page, options: Partial<Server> = {}): Promise<Server> {
  const server: Server = {
    identity: { id: 'usr_ada', display_name: 'Ada Lovelace', capabilities: operatorCaps },
    identityReads: 0,
    subforums: seeded(),
    threads: [],
    members: [
      { user_id: 'usr_ada', display_name: 'Ada Lovelace' },
      { user_id: 'usr_bo', display_name: 'Bo Builder' },
    ],
    agents: [{ companion_id: 'cmp_1', companion_name: 'Review crew', handle: 'reviewer', display_name: 'Reviewer' }],
    otherThreads: [],
    requests: [],
    graduations: new Map(),
    ...options,
  }
  await page.addInitScript(() => {
    localStorage.setItem('conveyor-workspace', 'demo')
    localStorage.setItem('conveyor-theme', 'light')
    const target = window as unknown as Record<string, unknown>
    target.__clipboard = [] as string[]
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: {
        writeText: (text: string) => {
          if (target.__clipboardFails) return Promise.reject(new Error('denied'))
          if (target.__clipboardHold) {
            target.__clipboardHeld = true
            return target.__clipboardHold as Promise<void>
          }
          ;(target.__clipboard as string[]).push(text)
          return Promise.resolve()
        },
      },
    })
  })
  // A request the page cancelled (an aborted read) can no longer be answered;
  // the fake server drops that answer.
  await page.route('**/v1/**', (route: Route) => answerRoute(route).catch(() => undefined))
  async function answerRoute(route: Route) {
    const request = route.request()
    const url = new URL(request.url())
    const path = url.pathname
    const method = request.method()
    const text = request.postData()
    let body: unknown
    try {
      body = text ? JSON.parse(text) : undefined
    } catch {
      body = text
    }
    const recorded: Recorded = { method, path, search: url.searchParams, body }
    server.requests.push(recorded)
    const override = await server.reply?.(recorded)
    if (override?.abort) return route.abort('failed')
    if (override)
      return route.fulfill({
        status: override.status ?? 200,
        json: override.json,
        body: override.body,
        headers: override.headers,
      })
    if (path === '/v1/me') {
      server.identityReads++
      return route.fulfill({ json: callerIdentity({ ...server.identity, role: 'operator' }, request) })
    }
    if (path === '/v1/workspaces')
      return route.fulfill({
        json: [
          { id: workspace, name: 'Demo' },
          { id: 'other', name: 'Other' },
        ],
      })
    if (path === '/v1/workspace')
      return route.fulfill({
        json: {
          workspace: url.searchParams.get('workspace_id'),
          max_bounces: 3,
          database: 'memory',
          repos: [{ name: 'conveyor', url: '', base: 'main' }],
        },
      })
    if (path === '/v1/pending-proposals')
      return route.fulfill({
        json: { items: [], attention: { total: 2, task_count: 0, pending_proposal_count: 0, operator_decisions: 2 } },
      })
    if (path === '/v1/sign-out') return route.fulfill({ status: 204 })
    const answer = forumAnswer(server, recorded)
    if (answer) return route.fulfill(answer)
    return route.fulfill({ status: 404, json: { error: 'not_found', message: 'unexpected request' } })
  }
  return server
}

function paged<T>(rows: T[], search: URLSearchParams, fallback: number) {
  const limit = Number(search.get('limit') ?? fallback)
  const offset = Number(search.get('offset') ?? 0)
  return {
    rows: rows.slice(offset, offset + limit),
    headers: {
      'X-Conveyor-Total': String(rows.length),
      'X-Conveyor-Limit': String(limit),
      'X-Conveyor-Offset': String(offset),
    },
  }
}

const listRow = ({ body: _body, comments: _c, links: _l, subscription: _s, ...row }: StoredThread) => row

function forumAnswer(server: Server, request: Recorded) {
  const { method, path, search, body } = request
  const input = (body ?? {}) as Record<string, unknown>
  const other = path.startsWith('/v1/workspaces/other/forum')
  const base = other ? '/v1/workspaces/other/forum' : forum
  const threads = other ? server.otherThreads : server.threads
  if (path === `/v1/workspaces/${workspace}/companions/agents` && method === 'GET')
    return { json: { agents: server.agents } }
  if (!path.startsWith(base)) return undefined
  const rest = path.slice(base.length)
  if (rest === '/members' && method === 'GET') return { json: { members: server.members } }
  if (rest === '/subforums' && method === 'GET')
    return { json: { subforums: other ? seeded() : server.subforums.filter((item) => !item.archived_at) } }
  if (rest === '/subforums' && method === 'POST') {
    if (server.subforums.some((item) => item.slug === input.slug))
      return { status: 409, json: { error: 'slug_conflict', message: 'That sub-forum address is taken.' } }
    const created = subforum(
      `sf_${input.slug}`,
      String(input.slug),
      String(input.name),
      input as Partial<ForumSubforum>,
    )
    server.subforums.push(created)
    return { status: 201, json: created }
  }
  const subforumMatch = /^\/subforums\/([^/]+)(\/archive)?$/.exec(rest)
  if (subforumMatch) {
    const target = server.subforums.find((item) => item.id === decodeURIComponent(subforumMatch[1]))
    if (!target) return { status: 404, json: { error: 'not_found', message: 'No such sub-forum.' } }
    if (subforumMatch[2]) target.archived_at = target.archived_at ?? now
    else Object.assign(target, input)
    return { json: target }
  }
  if (rest === '/threads' && method === 'GET') {
    const rows = threads
      .filter((item) => !search.get('subforum_id') || item.subforum_id === search.get('subforum_id'))
      .filter((item) => !search.get('state') || item.state === search.get('state'))
      .filter((item) => search.get('unread_only') !== 'true' || item.has_unread)
    const page = paged(rows.map(listRow), search, 50)
    return { json: { threads: page.rows }, headers: page.headers }
  }
  if (rest === '/threads' && method === 'POST') {
    const created = thread(`t${threads.length + 1}`, {
      subforum_id: String(input.subforum_id),
      title: String(input.title),
      body: String(input.body),
    })
    threads.unshift(created)
    return { status: 201, json: listRow(created) }
  }
  const threadMatch = /^\/threads\/([^/]+)(\/.*)?$/.exec(rest)
  if (!threadMatch) return undefined
  const target = threads.find((item) => item.id === decodeURIComponent(threadMatch[1]))
  if (!target) return { status: 404, json: { error: 'not_found', message: 'No such thread in this workspace.' } }
  const act = threadMatch[2] ?? ''
  if (act === '' && method === 'GET') {
    const page = paged(target.comments, search, 100)
    return {
      json: {
        thread: { ...listRow(target), body: target.body },
        links: target.links,
        comments: page.rows,
        subscription_state: target.subscription,
      },
      headers: page.headers,
    }
  }
  if (act === '' && method === 'PATCH') {
    Object.assign(target, input)
    return { json: listRow(target) }
  }
  if (act === '/comments' && method === 'POST') {
    const created = comment(`c${target.comments.length + 1}`, target.id, (input.parent_comment_id as string) ?? null, {
      body: String(input.body),
      author: person(server.identity.id, server.identity.display_name),
    })
    target.comments.push(created)
    target.comment_count++
    if (target.subscription === 'unsubscribed') target.subscription = 'subscribed'
    return { status: 201, json: created }
  }
  if (act === '/read' && method === 'POST') {
    target.has_unread = false
    return { json: { thread_id: target.id, last_read_at: now } }
  }
  if (act === '/subscription') {
    if (method === 'PUT') target.subscription = input.state as ForumSubscriptionState
    return { json: { thread_id: target.id, state: target.subscription } }
  }
  if (act === '/links' && method === 'POST') {
    const link: ForumLink = {
      id: `l${target.links.length + 1}`,
      thread_id: target.id,
      target_kind: input.target_kind as ForumLink['target_kind'],
      target_ref: String(input.target_ref),
      relation: 'related',
      created_at: now,
    }
    target.links.push(link)
    return { status: 201, json: link }
  }
  const linkMatch = /^\/links\/([^/]+)$/.exec(act)
  if (linkMatch && method === 'DELETE') {
    if (!target.links.some((link) => link.id === decodeURIComponent(linkMatch[1])))
      return { status: 404, json: { error: 'not_found', message: 'No such link on this thread.' } }
    target.links = target.links.filter((link) => link.id !== decodeURIComponent(linkMatch[1]))
    return { status: 204, body: '' }
  }
  if (act === '/graduate/task' && method === 'POST') {
    const key = String(input.idempotency_key)
    const known = server.graduations.get(key)
    const taskId = known ?? `task-${server.graduations.size + 1}`
    if (!known) {
      server.graduations.set(key, taskId)
      target.links.push({
        id: `g${server.graduations.size}`,
        thread_id: target.id,
        target_kind: 'task',
        target_ref: taskId,
        relation: 'graduated_task',
        idempotency_key: key,
        created_at: now,
      })
    }
    return { status: known ? 200 : 201, json: { task_id: taskId, thread: listRow(target), links: target.links } }
  }
  if (act === '/export-planning' && method === 'POST')
    return { json: { markdown: `# ${target.title}\n\nUntrusted Forum text follows.` } }
  return undefined
}

async function openForum(page: Page, server: Server, path = '/w/demo/forum') {
  const changes = await controlWorkspaceChanges(page)
  await page.goto(path)
  await expect(page.getByRole('heading', { name: 'Forum', level: 1 })).toBeVisible()
  return { server, changes }
}

// The Moderation panel starts collapsed on each visit to a thread. This opens
// it and first requires that it is collapsed, so no step toggles an open
// panel by mistake.
async function expandModeration(page: Page) {
  const toggle = page
    .getByRole('region', { name: 'Moderation' })
    .getByRole('button', { name: 'Moderation', exact: true })
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')
  await toggle.click()
  await expect(toggle).toHaveAttribute('aria-expanded', 'true')
}

function deferred() {
  let release: () => void = () => {}
  const gate = new Promise<void>((resolve) => {
    release = resolve
  })
  return { gate, release }
}

function forumCacheKeys(page: Page) {
  return withQueryClient(
    page,
    (client: QueryClientLike) =>
      client
        .getQueryCache()
        .getAll()
        .map((query) => query.queryKey)
        .filter((key) => key[0] === 'forum')
        .map((key) => JSON.stringify(key.slice(0, 3))),
    null,
  )
}

test('the Forum entry sits after Decisions without a badge, and its addresses survive reload and Back', async ({
  page,
}) => {
  await mockServer(page, { threads: [thread('t1', { title: 'First idea' })] })
  await controlWorkspaceChanges(page)
  await page.goto('/w/demo/workspace')
  const primary = page.getByRole('navigation', { name: 'Primary' })
  await expect(primary.getByRole('link')).toHaveText([
    'Tasks',
    'Crates',
    /^Inbox/,
    'Workspace',
    'Requirements',
    'System Design',
    'Decisions',
    'Forum',
    'Monitor',
    'Settings',
  ])
  // Inbox keeps the only badge.
  await expect(primary.getByRole('link', { name: /^Inbox/ })).toContainText('2')
  await expect(primary.getByRole('link', { name: 'Forum', exact: true })).toHaveText('Forum')
  await primary.getByRole('link', { name: 'Forum', exact: true }).click()
  await expect(page).toHaveURL(/\/w\/demo\/forum$/)
  await page.getByRole('link', { name: /First idea/ }).click()
  await expect(page).toHaveURL(/\/w\/demo\/forum\/t1$/)
  await expect(page.getByRole('heading', { name: 'First idea' })).toBeVisible()
  await expect(primary.getByRole('link', { name: 'Forum', exact: true })).toHaveAttribute('aria-current', 'page')
  await page.reload()
  await expect(page.getByRole('heading', { name: 'First idea' })).toBeVisible()
  await expect(
    page.getByText('Forum posts are discussion. They do not change tasks or documents.').first(),
  ).toBeVisible()
  await page.goBack()
  await expect(page).toHaveURL(/\/w\/demo\/forum$/)
  // An email link opens the thread directly.
  await page.goto('/w/demo/forum/t1')
  await expect(page.getByRole('heading', { name: 'First idea' })).toBeVisible()
})

test('the rail lists sub-forums in order and each filter reads the list again from the first page', async ({
  page,
}) => {
  const many = Array.from({ length: 60 }, (_, index) =>
    thread(`t${String(index).padStart(2, '0')}`, {
      subforum_id: index % 2 ? 'default-architecture' : 'default-product',
      state: index % 3 === 0 ? 'resolved' : 'open',
      has_unread: index % 5 === 0,
    }),
  )
  const server = await mockServer(page, {
    threads: many,
    subforums: [...seeded(), subforum('sf_design', 'design', 'Design reviews')],
  })
  const { changes } = await openForum(page, server)
  const rail = page.getByRole('navigation', { name: 'Sub-forums' })
  await expect(rail.getByRole('link')).toHaveText([
    'All sub-forums',
    'Product',
    'Architecture',
    'Observations',
    'General',
    'Design reviews',
  ])
  const threads = page.getByRole('list', { name: 'Threads' })
  await expect(threads.getByRole('listitem')).toHaveCount(50)
  await page.getByRole('button', { name: 'Show more threads' }).click()
  await expect(threads.getByRole('listitem')).toHaveCount(60)
  expect(distinctSearches(forumRequests(server, 'GET', '/threads'))).toEqual([
    'limit=50&offset=0',
    'limit=50&offset=50',
  ])
  await expect(page.getByRole('button', { name: 'Show more threads' })).toHaveCount(0)

  await rail.getByRole('link', { name: 'Architecture' }).click()
  await expect(threads.getByRole('listitem')).toHaveCount(30)
  await page.getByRole('button', { name: 'Resolved' }).click()
  await page.getByLabel('Unread only').check()
  await expect
    .poll(() => forumRequests(server, 'GET', '/threads').at(-1)?.search.toString())
    .toBe('subforum_id=default-architecture&state=resolved&unread_only=true&limit=50&offset=0')
  // A sub-forum the rail no longer holds returns to All.
  await page.goto('/w/demo/forum?subforum=gone')
  await expect(page).not.toHaveURL(/subforum=/)
  await expect(rail.getByRole('link', { name: 'All sub-forums' })).toHaveAttribute('aria-current', 'page')

  // Show more never cancels a notice's refresh of the first page: it waits
  // while that refresh is out, the new first row shows, and only then does
  // the next page load. No second notice comes.
  await page.goto('/w/demo/forum')
  await expect.poll(() => changes.open()).toBeGreaterThan(0)
  await changes.ready()
  await expect(threads.getByRole('listitem')).toHaveCount(50)
  const refresh = deferred()
  let held = false
  server.reply = async (request) => {
    if (
      !held &&
      request.method === 'GET' &&
      request.path === `${forum}/threads` &&
      request.search.get('offset') === '0'
    ) {
      held = true
      await refresh.gate
    }
    return undefined
  }
  server.threads.unshift(thread('tnew', { title: 'Newest thread' }))
  await changes.activity()
  await expect.poll(() => held).toBe(true)
  await expect(page.getByRole('button', { name: 'Show more threads' })).toBeDisabled()
  refresh.release()
  await expect(threads.getByRole('link', { name: /Newest thread/ })).toBeVisible()
  await page.getByRole('button', { name: 'Show more threads' }).click()
  await expect(threads.getByRole('listitem')).toHaveCount(61)
  server.reply = undefined

  // A failed rail read after a notice keeps the rail, marked out of date, with
  // its message and Refresh (Thread list state: any failure).
  server.reply = (request) =>
    request.method === 'GET' && request.path === `${forum}/subforums`
      ? { status: 500, json: { error: 'internal_error', message: 'Conveyor could not read the sub-forums.' } }
      : undefined
  await changes.activity()
  await expect(rail.getByRole('alert')).toContainText(
    'This list may be out of date. Conveyor could not read the sub-forums.',
  )
  await expect(rail.getByRole('link', { name: 'Design reviews' })).toBeVisible()
  server.reply = undefined
  await rail.getByRole('button', { name: 'Refresh' }).click()
  await expect(rail.getByRole('alert')).toHaveCount(0)
})

// The raw bodies of the mention table (component-forum invariant 10): where a
// mention stands is judged in the raw body, and code and links stay literal.
const mentionRows: { body: string; chips: string[]; text?: string; emphasis?: string[] }[] = [
  { body: '@usr_bo (@reviewer)', chips: ['@Bo Builder', '@reviewer'], text: '@Bo Builder (@reviewer)' },
  { body: '@usr_ab-_cd_-', chips: ['@Ada _L_'], text: '@Ada _L_', emphasis: [] },
  { body: 'x _y_ @usr_ab-_cd_- _z_', chips: ['@Ada _L_'], text: 'x y @Ada _L_ z', emphasis: ['y', 'z'] },
  { body: '**ok**@reviewer', chips: [], text: 'ok@reviewer', emphasis: ['ok'] },
  { body: '**@reviewer**', chips: [], text: '@reviewer', emphasis: ['@reviewer'] },
  { body: '** @reviewer', chips: ['@reviewer'] },
  { body: '- @reviewer', chips: ['@reviewer'], text: '@reviewer' },
  { body: '-@reviewer', chips: [], text: '-@reviewer' },
  { body: '@usr_bo @reviewer', chips: ['@Bo Builder', '@reviewer'] },
  { body: '@usr_bo@reviewer', chips: ['@Bo Builder'], text: '@Bo Builder@reviewer' },
  { body: '@unknown', chips: [], text: '@unknown' },
  { body: 'mail@reviewer', chips: [], text: 'mail@reviewer' },
  { body: '@reviewers @Reviewer', chips: [], text: '@reviewers @Reviewer' },
  { body: '`see @reviewer` `@usr_bo`', chips: [], text: 'see @reviewer @usr_bo' },
  { body: '```\n@reviewer\n```', chips: [], text: '@reviewer' },
  { body: 'code\n\n    @reviewer', chips: [], text: 'code\n\n@reviewer' },
  { body: '[see @usr_ab-_cd_-](/x)', chips: [], text: 'see @usr_ab-_cd_-', emphasis: [] },
  { body: '[see @reviewer][r] @reviewer\n\n[r]: /x', chips: ['@reviewer'], text: 'see @reviewer @reviewer' },
  { body: '![see @reviewer](/x.png)', chips: [], text: 'see @reviewer' },
  { body: 'https://safe.test/(@reviewer', chips: [] },
  { body: '> one\n> @reviewer\r\n> @usr_bo', chips: ['@reviewer', '@Bo Builder'], text: 'one\n@reviewer\n@Bo Builder' },
  { body: '-\t@reviewer\n\n\t@usr_bo', chips: ['@reviewer', '@Bo Builder'] },
  { body: '| a |\n| - |\n| @reviewer |', chips: ['@reviewer'] },
  // A carriage return alone also ends a line.
  { body: '- one\r  two @reviewer\r\n  three', chips: ['@reviewer'], text: 'one\ntwo @reviewer\nthree' },
  { body: 'one\rtwo\r\nthree @reviewer', chips: ['@reviewer'], text: 'one\ntwo\nthree @reviewer' },
  { body: '## @reviewer', chips: ['@reviewer'], text: '@reviewer' },
  // U+0085 is whitespace for the server, and U+FEFF is not.
  { body: 'a\u0085@reviewer', chips: ['@reviewer'] },
  { body: 'a\uFEFF@reviewer', chips: [] },
  { body: '\uFEFF😀 @reviewer', chips: ['@reviewer'] },
]

// Posts that show as they were written: more marks than the parser gets, a
// table whose missing cells would fill the page, and nesting without end.
const rawPosts = [
  `${'*'.repeat(16_000)}x${'*'.repeat(16_000)}`,
  ']'.repeat(16_000),
  // Characters that make the parser scan ahead again and again.
  '\\```'.repeat(8000),
  `www.a${'.'.repeat(31_000)} @reviewer`,
  `|${'a|'.repeat(120)}\n|${'-|'.repeat(120)}\n${'a\n'.repeat(400)}end`,
  // Real tables behind a line that only looks like the start of a fence.
  ...['- a\n  ```\n', '  ```\nx\n```\n', '<div>\n```\n\n'].map(
    (before) => `${before}|${'a|'.repeat(120)}\n|${'-|'.repeat(120)}\n${'a\n'.repeat(400)}end`,
  ),
  `${'>'.repeat(12_000)} end`,
  `${'>'.repeat(150)} end`,
]
// Short posts with many borders and no table. Each keeps its heading, its
// mention, and its lines.
const borders = '|'.repeat(120)
const output = 'ok\n'.repeat(40)
const borderPosts = [
  `# Notes\n\nSeen by @reviewer\n\n\`\`\`\n${borders}\n${output}\`\`\``,
  `# Notes\n\nSeen by @reviewer\n\n \`\`\`\n${borders}\n${output} \`\`\``,
  `<https://example.org>\n\n# Notes\n\nSeen by @reviewer\n\n\`\`\`\n${borders}\n${output}\`\`\``,
  `${borders}\n# Notes\nSeen by @reviewer\n${output}`,
  // One hyphen does not make a row of a table, and a fence holds no table.
  `# Notes\n\nSeen by @reviewer\n\n \`\`\`\n-${borders.slice(1)}\n${output} \`\`\``,
  `# Notes\n\nSeen by @reviewer\n\n\`\`\`\n|${'-|'.repeat(120)}\n${output}\`\`\``,
]
// A long post of ordinary Markdown, close to 32 KiB.
const longPost = Array.from(
  { length: 400 },
  (_, index) => `- Item ${index} has \`code\`, **bold text**, and some plain words to fill the line.`,
).join('\n')

const longWord = 'abcdefghij'.repeat(12)
const wideDiagram = `flowchart LR\n${Array.from({ length: 14 }, (_, index) => `  N${index}[Step number ${index}] --> N${index + 1}[Step number ${index + 1}]`).join('\n')}`
const postBody = `# Big heading

First line
second line${'  '}
third line

- item one
  still item one
- item two with \`inline code\`

\`\`\`go
func main() { println("${'wide '.repeat(40)}") }
\`\`\`

[safe](https://safe.test/page) [script](javascript:alert(1)) [data](data:text/html,x)

<b onclick="window.__ran = true">raw</b> <script>window.__ran = true</script> <img src="http://probe.test/html">

![inline](http://probe.test/inline.png) ![by reference][pic] [before ![linked](//probe.test/linked.png) after](https://safe.test/outer) ![](/probe/relative.png) ![refused](javascript:alert(2))

${longWord}

| ${Array.from({ length: 12 }, (_, index) => `Column${index}`).join(' | ')} |
| ${Array.from({ length: 12 }, () => '-').join(' | ')} |
| ${Array.from({ length: 12 }, (_, index) => `value${index}`).join(' | ')} |

\`\`\`mermaid
${wideDiagram}
\`\`\`

[pic]: http://probe.test/reference.png`

// Fences that Mermaid draws in a post, and fences that stay source: one that
// Mermaid cannot read, and each form of Mermaid 11.12.2 that loads an address
// or could hide one. Each address names its form, so a request names it too.
const drawnFences = [
  'flowchart LR\n  A[Start] --> B{Ready?}\n  B -->|yes| C\n  C <--> A\n  A ~~~ C',
  // Letters of other scripts, with the joiners that Persian, Hindi, and emoji
  // need.
  'flowchart LR\n  A[ሰላም ዓለም] --> B[می\u200cخواهم] --> C[क्\u200dष] --> D[受付済み] --> E[👩\u200d💻 Прывітанне é]',
  'sequenceDiagram\n  participant A as Ada\n  A->>B: GET /x?a=1&b=2\n  B-->>A: fill the details',
  'flowchart LR\n  A["two\nlines"] --> B',
  'stateDiagram-v2\n  [*] --> Open\n  Open --> Closed: done\n  Closed --> [*]',
  // A comment before the kind or after a statement changes nothing.
  '\n%% C4Container\n\n  graph LR; A --> B\n  B --> C',
  'sequenceDiagram\n  A->>B: hi %% C4Context\n  B-->>A: hi',
  'stateDiagram\n  [*] --> Open',
  'sequenceDiagram\n  participant D as Primary database, main: one\n  D->>D: the actor, then the rest',
  // Every form of a statement that a sequence diagram can have in a post.
  `sequenceDiagram
    title A talk, in full
    autonumber 10 5
    actor Alice
    participant web-app as The app
    box Purple Friends, and more
      participant Bob Smith
    end
    create participant Carl as Carl: new
    Alice->>+Carl: Hi Carl, participant! #12
    destroy Carl
    Alice-xCarl: We are too many
    activate web-app
    loop Every minute, or so
      Alice-)web-app: Great!
    end
    deactivate web-app
    alt is sick
      Bob Smith->>Alice: Not so good :(
    else is well
      Bob Smith-->>Alice: Feeling fresh
    end
    par Alice to Bob
      Alice->>Bob Smith: Hello
    and Alice to the app
      Alice->>web-app: Hello
    end
    rect rgb(191, 223, 255)
      Note right of Alice: Alice calls
      Note over Alice,Bob Smith: A typical talk
    end; autonumber off`,
  // Mermaid drops the script address itself. It keeps the FTP address, which
  // only the post's own filter refuses.
  'flowchart LR\n  L[Safe] --> M[FTP] --> N[Script]\n  click L "https://safe.test/image-set" "Open" _blank\n  click M "ftp://safe.test/file"\n  click N "javascript:alert(3)"',
]
const brokenFence = 'flowchart LR\n  broken -->'
const probe = 'http://probe.test'
const chainOf = (count: number) => Array.from({ length: count }, (_, index) => `n${index}`)
// Other kinds, and sources whose kind is not certain. Mermaid never reads
// them. The first one makes Mermaid 11.12.2 loop without end.
const otherKinds = [
  'xychart-beta\n  x-axis 5 --> 5\n  line [1, 2]',
  'pie title Pets\n  "Dogs" : 3\n  "Cats" : 2',
  'gantt\n  dateFormat YYYY-MM-DD\n  section S\n  T1 :a1, 2024-01-01, 3d',
  'mindmap\n  root\n    A\n    B',
  'classDiagram\n  class Box~T~ {\n    +List~int~ items\n  }\n  <<interface>> Box\n  Box <|-- Crate',
  'C4Context\n  Person(a, "Ada", "Reads")\n  System(b, "Forum")\n  Rel(a, b, "uses")',
  'erDiagram\n  A ||--o{ B : has',
  '%% flowchart LR\npie\n  "Dogs" : 3',
  'flowchart LR\n  A[C4Container] --> B',
  'flowchart LR\n  A --> B %% C4Dynamic',
  'flowchart-elk LR\n  A --> B',
  'flowcharts LR\n  A --> B',
  'Flowchart LR\n  A --> B',
  'sequenceDiagrams\n  A->>B: hi',
  'stateDiagram-v3\n  A --> B',
  'title\nflowchart LR\n  A --> B',
  'A --> B',
]
// Fences of the three kinds that hold more than one drawing may. Each is a
// post of its own. The first one has 155 nodes in a row and a link from the
// first node to each other one, and it held Chrome for ten seconds.
const brackets = (index: number) => index.toString(4).replace(/./g, (digit) => '()[]'[Number(digit)])
const largeFences = [
  ...[155, 60].map(
    (count) =>
      `flowchart LR\n${chainOf(count).join('-->')}\n${chainOf(count)
        .slice(2)
        .map((node) => `n0-->${node}`)
        .join('\n')}`,
  ),
  // Two short lists make 400 links.
  `flowchart LR\n${chainOf(20).join('-->')}\n${chainOf(20).join(' & ')} --> ${chainOf(20).join(' & ')}`,
  `flowchart LR\n  ${chainOf(400).join(';')}`,
  // Messages whose names are only punctuation, and arrows with one mark.
  `sequenceDiagram\n${chainOf(280)
    .map((_, index) => `${brackets(2 * index)}-)${brackets(2 * index + 1)}:`)
    .join('\n')}`,
  `sequenceDiagram\n${chainOf(299)
    .map((node, index) => `${node}-xb${index}:`)
    .join('\n')}`,
  `sequenceDiagram\n${chainOf(400)
    .map((node) => `participant ${node}`)
    .join('\n')}`,
  // States follow each other without a line of their own.
  `stateDiagram-v2\n  ${chainOf(200).join(' ')}`,
  `stateDiagram-v2\n  ${chainOf(200).join(':x;')}`,
  // One long run of blanks in a label, below the limit of the whole page.
  `flowchart LR\n  A["x${' '.repeat(8000)}y"] --> B`,
]
const nearbyFence = 'flowchart LR\n  Near[Still drawn] --> By'
const refusedFences = [
  `flowchart LR\n  A@{ img: "${probe}/image-square", w: 60, h: 60 }`,
  `flowchart LR\n  A@{\n    img: "//probe.test/image-square-lines",\n    h: 60 }`,
  'flowchart LR\n  A@{ img: "/probe/image-square-relative", w: 60, h: 60 }',
  `flowchart LR\n  A@{ icon: "fa:user", form: "square", label: "x" }`,
  `sequenceDiagram\n  participant A\n  properties A: {"icon": "${probe}/actor-properties"}\n  A->>A: hi`,
  `sequenceDiagram\n  participant A\n  loop x\n  A->>A: hi\n  end PROPERTIES A: {"icon": "//probe.test/actor-properties-end"}`,
  'sequenceDiagram\n  participant A\n  details A: probe-details\n  A->>A: hi',
  // No colon or line end decides what an actor construct is, and no comment
  // hides one.
  `sequenceDiagram\n  participant A\n  properties\tA: {"icon": "${probe}/actor-tab"}\n  A->>A: hi`,
  `sequenceDiagram\n  participant A\n  properties\r  A: {"icon": "${probe}/actor-return"}\n  A->>A: hi`,
  `sequenceDiagram\n  participant A\n  properties\n%% a: b\n  A: {"icon": "${probe}/actor-comment"}\n  A->>A: hi`,
  `sequenceDiagram\n  accDescr { A->>B: x\n  } properties A: {"icon": "${probe}/actor-after-block"}\n  A->>A: hi`,
  'sequenceDiagram\n  participant A\n  Note over A: properties of A\n  A->>A: hi',
  // Names that Mermaid's own pattern never finishes reading, at each place
  // where it can look for one.
  ...[
    `participant ${'a'.repeat(40)}, b`,
    `participant ${'a'.repeat(40)}-xB: hi`,
    `participant as ${'a'.repeat(40)}, b`,
    `deactivate ${'a'.repeat(40)}-`,
    `A participant ${'a'.repeat(40)}->>B: hi`,
    `loop x\n  end participant ${'a'.repeat(40)}, b`,
    `A->>activate ${'a'.repeat(40)}: hi`,
    `note over ACTOR ${'a'.repeat(40)}, b: hi`,
    `A->>B-xparticipant ${'a'.repeat(40)}: hi`,
  ].map((statement) => `sequenceDiagram\n  A->>A: hi\n  ${statement}`),
  'flowchart LR\n  A["image\n%% note\n(x)"] --> B',
  'gantt\n  dateFormat YYYY-MM-DD\n  todayMarker stroke:#f00\n  T1 :a1, 2024-01-01, 3d',
  `flowchart LR\n  A["<img src='${probe}/html-label'/>"]`,
  'flowchart LR\n  A["<IMG src=/probe/html-label-relative>"]',
  'erDiagram\n  A {\n    string n "<img src=//probe.test/html-comment>"\n  }',
  `flowchart LR\n  A["#lt;img src=${probe}/mermaid-entity#gt;"]`,
  `flowchart LR\n  A["&#60;img src=${probe}/html-entity&#62;"]`,
  `flowchart LR\n  A["ﬂ°lt¶ßimg src=${probe}/placeholder-entityﬂ°gt¶ß"]`,
  `flowchart LR\n  A["\`![x](${probe}/markdown-label)\`"]`,
  `flowchart LR\n  A["$$\\includegraphics{${probe}/math-label}$$"]`,
  `classDiagram\n  class A {\n    ~img src=${probe}/generic-label~ x\n  }`,
  `C4Context\n  Person(a, "Ada", "x", $sprite="${probe}/c4-sprite")`,
  'mindmap\n  root\n    A\n    ::icon(fa fa-book)',
  'flowchart LR\n  A["x<br/>y"]',
  `sequenceDiagram\n  rect url(${probe}/rect-fill)\n  A->>B: hi\n  end`,
  'sequenceDiagram\n  rect URL (//probe.test/rect-fill-relative)\n  A->>B: hi\n  end',
  'sequenceDiagram\n  rect u\\72l(/probe/rect-fill-escape)\n  A->>B: hi\n  end',
  'stateDiagram-v2\n  A --> B\n  classDef x background:url(//probe.test/class-def)\n  class A x',
  'stateDiagram-v2\n  A --> B\n  classDef x background:image-set("/probe/image-set" 1x)\n  class A x',
  'flowchart LR\n  A --> B; STYLE A fill:#f00',
  'flowchart LR\n  subgraph s\n  A\n  end style A fill:#f00',
  'flowchart LR\n  A --> B\n  linkStyle 0 stroke:#f00',
  `%%{init: {"themeCSS": "rect { background: url(${probe}/theme-css) }"}}%%\nflowchart LR\n  A --> B`,
  '%%{ init: {"theme": "dark"} }%%\nflowchart LR\n  A --> B',
  '%% note\n%%{init: {"themeVariables": {"primaryColor": "#f00"}}}%%\nflowchart LR\n  A --> B',
  `---\nconfig:\n  themeCSS: "@import '${probe}/front-matter';"\n---\nflowchart LR\n  A --> B`,
  `---\nconfig:\n  fontFamily: "x;} @font-face { src: url(${probe}/font-face) }"\n---\nflowchart LR\n  A --> B`,
  'flowchart LR\n  A --> B\n  click A callback "Run"',
  'flowchart LR\n  A --> B\n  click A call run()',
]
// Blank, control, and invisible characters that JavaScript, Mermaid, and its
// grammars do not read in the same way. Each one stands where the grammar of a
// sequence diagram takes a blank, with an address that names it.
const ambiguousBlanks = [
  0x01, 0x0b, 0x0c, 0x1c, 0x1f, 0x7f, 0x85, 0xa0, 0xad, 0x1680, 0x180e, 0x2000, 0x2007, 0x200a, 0x200b, 0x200e, 0x2028,
  0x2029, 0x202f, 0x205f, 0x2060, 0x2066, 0x3000, 0xfeff,
]
for (const code of ambiguousBlanks) {
  const blank = String.fromCodePoint(code)
  const address = `${probe}/blank-${code.toString(16)}`
  refusedFences.push(
    `sequenceDiagram\n  participant A\n  properties${blank}A: {"icon": "${address}"}\n  A->>A: hi`,
    `sequenceDiagram${blank}participant A${blank}properties A: {"icon": "${address}-lines"}${blank}A->>A: hi`,
    // Nothing but the character itself makes this one unsafe.
    `flowchart LR\n  A[x${blank}y] --> B`,
  )
}
const fence = (source: string) => `\`\`\`mermaid\n${source}\n\`\`\``
const visible = (text: string) => text.replace(/\s+/g, ' ').trim()

test('the comment tree nests replies, tells members from agents, stops at 32 levels, and loads the next page', async ({
  page,
}) => {
  // Two more page loads, two more threads, and the drawings of three posts.
  test.setTimeout(90_000)
  const requested: string[] = []
  page.on('request', (request) => requested.push(request.url()))
  const chain = Array.from({ length: 32 }, (_, index) =>
    comment(`d${index + 1}`, 't1', index === 0 ? null : `d${index}`, { body: `Depth ${index + 1}` }),
  )
  const rest = Array.from({ length: 100 }, (_, index) => comment(`r${index}`, 't1', null, { body: `Root ${index}` }))
  const server = await mockServer(page, {
    threads: [
      thread('t1', {
        title: 'Deep thread',
        author: companion('reviewer'),
        body: 'Hello @usr_bo and @reviewer and @nobody',
        mentioned_users: [{ user_id: 'usr_bo', display_name: 'Bo Builder' }],
        mentioned_handles: ['reviewer'],
        comment_count: 132,
        comments: [comment('a1', 't1', null, { author: companion() }), comment('a2', 't1', 'a1'), ...chain, ...rest],
      }),
    ],
  })
  await page.route(/probe/, (route) => route.abort())
  await page.addInitScript(() => {
    const tasks: number[] = []
    ;(window as unknown as { __longTasks: number[] }).__longTasks = tasks
    // Each drawing sets a timer. The list holds how many of these timers had
    // fired when each drawing started.
    const drawings: number[] = []
    ;(window as unknown as { __drawings: number[] }).__drawings = drawings
    let turn = 0
    new MutationObserver((records) => {
      for (const record of records)
        for (const node of record.addedNodes)
          if (node instanceof Element && node.id.startsWith('dmermaid')) {
            drawings.push(turn)
            window.setTimeout(() => turn++)
          }
    }).observe(document, { childList: true, subtree: true })
    new PerformanceObserver((list) => tasks.push(...list.getEntries().map((entry) => entry.duration))).observe({
      type: 'longtask',
      buffered: true,
    })
  })
  await openForum(page, server, '/w/demo/forum/t1')
  const header = page.getByRole('article')
  await expect(header.locator('[data-author-kind="agent"]').first()).toContainText('Agent')
  await expect(header.locator('[data-author-kind="agent"]').first()).toContainText('@reviewer')
  await expect(header.locator('[data-author-kind="agent"]').first()).toContainText('Review crew')
  await expect(page.locator('[data-mention="person"]').first()).toHaveText('@Bo Builder')
  await expect(page.locator('[data-mention="agent"]').first()).toHaveText('@reviewer')
  await expect(page.getByText('@nobody')).toBeVisible()
  const tree = page.getByRole('list', { name: 'Comment tree' })
  // A Companion without a verified handle shows its connection name.
  await expect(tree.locator('#comment-a1 [data-author-kind="agent"]')).toContainText('Review crew')
  await expect(tree.locator('#comment-a2')).toHaveAttribute('data-depth', '2')
  await expect(tree.locator('#comment-a2 [data-author-kind="member"]')).toContainText('Member')
  await expect(tree.locator('#comment-d32')).toHaveAttribute('data-depth', '32')
  await expect(tree.locator('#comment-d32')).toContainText('Replies stop at 32 levels')
  await expect(tree.locator('#comment-d32')).toContainText('Level 32')
  await expect(tree.locator('#comment-d32').getByRole('link', { name: 'Go to parent' })).toHaveAttribute(
    'href',
    '#comment-d31',
  )
  await tree.locator('#comment-d2').getByRole('button', { name: 'Hide replies' }).click()
  await expect(tree.locator('#comment-d3')).toHaveCount(0)
  await tree
    .locator('#comment-d2')
    .getByRole('button', { name: /Show replies/ })
    .click()
  await expect(tree.locator('#comment-d3')).toBeVisible()
  await expect(tree.locator('#comment-r99')).toHaveCount(0)
  await page.getByRole('button', { name: 'Show more comments' }).click()
  await expect(tree.locator('#comment-r99')).toBeVisible()
  expect(distinctSearches(forumRequests(server, 'GET', '/threads/t1'))).toEqual([
    'limit=100&offset=0',
    'limit=100&offset=100',
  ])

  // Posts read as Markdown. A post never makes the browser call an address,
  // so every request since the first page is checked at the end.
  const mentioned = {
    mentioned_users: [
      { user_id: 'usr_bo', display_name: 'Bo Builder' },
      { user_id: 'usr_ab-_cd_-', display_name: 'Ada _L_' },
    ],
    mentioned_handles: ['reviewer'],
  }
  server.threads.push(
    thread('t2', {
      title: 'Markdown thread',
      body: postBody,
      comments: [
        comment('n1', 't2', null),
        comment('n2', 't2', 'n1'),
        comment('n3', 't2', 'n2'),
        comment('n4', 't2', 'n3', { body: postBody }),
        comment('long', 't2', null, { body: longPost }),
        ...borderPosts.map((body, index) => comment(`borders${index}`, 't2', null, { body, ...mentioned })),
        ...rawPosts.map((body, index) => comment(`raw${index}`, 't2', null, { body })),
        ...mentionRows.map((row, index) => comment(`m${index}`, 't2', null, { body: row.body, ...mentioned })),
      ],
    }),
    // The fence that Mermaid cannot read comes first. Mermaid draws one fence
    // at a time, so it has failed by the time a later drawing shows.
    thread('t3', {
      title: 'Diagram thread',
      body: [brokenFence, ...refusedFences, ...drawnFences].map(fence).join('\n\n'),
      comments: [
        ...largeFences.map((source, index) => comment(`large${index}`, 't3', null, { body: fence(source) })),
        comment('kinds', 't3', null, { body: [...otherKinds, nearbyFence].map(fence).join('\n\n') }),
      ],
    }),
    // More drawings than one page holds, and a page to leave for.
    thread('t4', {
      title: 'Many drawings',
      comments: Array.from({ length: 25 }, (_, index) =>
        comment(`q${index}`, 't4', null, { body: fence(`sequenceDiagram\n  A->>B: Drawing ${index}`) }),
      ),
    }),
    thread('t5', { title: 'Next page', body: fence('flowchart LR\n  A[After the others] --> B') }),
  )
  await page.goto('/w/demo/forum/t2')
  const shown = await Promise.all(
    mentionRows.map(async (row, index) => {
      const post = tree.locator(`#comment-m${index} .markdown`)
      await post.waitFor()
      return {
        body: row.body,
        chips: await post.locator('[data-mention]').allTextContents(),
        ...(row.text === undefined ? {} : { text: (await post.innerText()).trim() }),
        ...(row.emphasis === undefined ? {} : { emphasis: await post.locator('em, strong').allTextContents() }),
      }
    }),
  )
  expect(shown).toEqual(mentionRows)
  for (const [index, body] of rawPosts.entries()) {
    expect(await tree.locator(`#comment-raw${index} .whitespace-pre-wrap`).textContent()).toBe(body)
  }
  await expect(tree.locator('#comment-long .markdown > ul > li strong')).toHaveCount(400)
  for (const index of borderPosts.keys()) {
    const post = tree.locator(`#comment-borders${index} .markdown`)
    await expect(post.getByRole('heading', { name: 'Notes' })).toBeVisible()
    await expect(post.locator('[data-mention="agent"]')).toHaveText('@reviewer')
    await expect(post).toContainText(/\|{119}|(-\|){120}/)
    expect((await post.locator('pre > code, p').last().textContent())?.match(/ok/g)).toHaveLength(40)
    await expect(post.locator('table')).toHaveCount(0)
  }
  // The first raw post alone held Chrome for 9 seconds before the limit.
  expect(
    await page.evaluate(() => Math.max(0, ...(window as unknown as { __longTasks: number[] }).__longTasks)),
  ).toBeLessThan(4000)
  await expect(tree.locator('#comment-m0 [data-mention="person"]')).toHaveAttribute('title', 'usr_bo')
  await expect(tree.locator('#comment-m0 [data-mention="agent"]')).toHaveAttribute('title', 'Agent @reviewer')

  for (const post of [page.locator('article > .markdown'), tree.locator('#comment-n4 .markdown')]) {
    expect(await post.locator('p').first().innerText()).toBe('First line\nsecond line\nthird line')
    expect((await post.locator('li').first().innerText()).trim()).toBe('item one\nstill item one')
    await expect(post.locator('li code')).toHaveText('inline code')
    await expect(post.locator('pre code.language-go')).toContainText('func main()')
    const sizes = await page.evaluate(
      ([title, heading]) =>
        [title, heading].map((node) => Number.parseFloat(getComputedStyle(node as Element).fontSize)),
      [
        await page.locator('#forum-thread-title').elementHandle(),
        await post.getByRole('heading', { name: 'Big heading' }).elementHandle(),
      ],
    )
    expect(sizes[1]).toBeLessThan(sizes[0])
    // Each link of the post, in order. A refused address leaves plain text,
    // an image is a link to its address, and no link stands inside another.
    expect(
      await post
        .locator('a')
        .evaluateAll((links) => links.map((item) => [item.textContent?.trim(), item.getAttribute('href')])),
    ).toEqual([
      ['safe', 'https://safe.test/page'],
      ['inline', 'http://probe.test/inline.png'],
      ['by reference', 'http://probe.test/reference.png'],
      ['before', 'https://safe.test/outer'],
      ['linked', '//probe.test/linked.png'],
      ['after', 'https://safe.test/outer'],
      ['/probe/relative.png', '/probe/relative.png'],
    ])
    await expect(post.locator('a a, img, script, b, [onclick]')).toHaveCount(0)
    await expect(post).toContainText('script data')
    await expect(post).toContainText('refused')
    await expect(post).toContainText('<script>window.__ran = true</script>')
    await expect(post.locator('[data-mermaid] svg')).toBeVisible()
  }
  expect(await page.evaluate(() => '__ran' in window)).toBe(false)

  // At phone width only the code, the table, and the drawing scroll sideways,
  // in the thread's post and in a nested comment.
  await page.setViewportSize({ width: 375, height: 812 })
  for (const post of [page.locator('article > .markdown'), tree.locator('#comment-n4 .markdown')]) {
    const layout = () =>
      post.evaluate((root) => {
        const scrollers = [...root.querySelectorAll('pre:not(:has([data-mermaid])), table, [data-mermaid]')].map(
          (node) => (node.tagName === 'TABLE' ? (node.parentElement as Element) : node),
        )
        return {
          scrolls: scrollers.map((node) => node.scrollWidth > node.clientWidth),
          inside: scrollers.every((node) => node.getBoundingClientRect().right <= innerWidth),
          others: [root, ...root.querySelectorAll('*')].filter(
            (node) =>
              !scrollers.some((scroller) => scroller.contains(node)) && node.getBoundingClientRect().right > innerWidth,
          ).length,
          page: document.documentElement.scrollWidth,
        }
      })
    await expect.poll(layout).toEqual({ scrolls: [true, true, true], inside: true, others: 0, page: 375 })
    const word = post.locator('p', { hasText: longWord })
    expect((await word.boundingBox())?.height).toBeGreaterThan(40)
  }
  await page.setViewportSize({ width: 1280, height: 720 })

  await page.goto('/w/demo/forum/t3')
  const diagrams = page.locator('article > .markdown')
  await expect(diagrams.locator('[data-mermaid] svg')).toHaveCount(drawnFences.length, { timeout: 20_000 })
  for (const drawing of await diagrams.locator('[data-mermaid] svg').all()) await expect(drawing).toBeVisible()
  // A post's fences are drawn one at a time in their order, so each earlier one
  // has its result once the last one on the page shows.
  const kinds = tree.locator('#comment-kinds')
  await expect(kinds.locator('[data-mermaid] svg')).toContainText('Still drawn')
  await expect(diagrams.locator('[data-mermaid]')).toHaveCount(drawnFences.length)
  expect((await diagrams.locator('pre > code.language-mermaid').allTextContents()).map(visible)).toEqual(
    [brokenFence, ...refusedFences].map(visible),
  )
  // Every other kind shows as source beside a drawing of an allowed kind.
  await expect(kinds.locator('[data-mermaid] svg')).toHaveCount(1)
  expect((await kinds.locator('pre > code.language-mermaid').allTextContents()).map(visible)).toEqual(
    otherKinds.map(visible),
  )
  for (const [index, source] of largeFences.entries()) {
    const large = tree.locator(`#comment-large${index}`)
    expect(await large.locator('.markdown pre > code.language-mermaid').textContent()).toBe(source)
    await expect(large.locator('[data-mermaid]')).toHaveCount(0)
  }
  // A failed drawing leaves nothing of Mermaid behind in the page.
  await expect(page.locator('body > [id^="dmermaid"]')).toHaveCount(0)
  expect(
    await diagrams
      .locator('[data-mermaid] a')
      .evaluateAll((links) =>
        links.map((item) => [
          item.textContent?.trim(),
          ...[...item.attributes].filter((a) => /href/.test(a.name)).map((a) => a.value),
        ]),
      ),
  ).toEqual([['Safe', 'https://safe.test/image-set'], ['FTP'], ['Script']])
  expect(requested.filter((url) => /probe|safe\.test/.test(url))).toEqual([])
  // The listener does see such a request: one image in the same page.
  await page.evaluate(() => {
    new Image().src = 'http://probe.test/control'
    new Image().src = '/probe/control'
  })
  await expect.poll(() => requested.filter((url) => /probe/.test(url)).length).toBe(2)

  // One page draws 20 fences, and the others stay source. Mermaid adds one
  // measuring element for each drawing, and other work of the page, such as a
  // timer or a click, gets its turn between two of them.
  await page.goto('/w/demo/forum/t4')
  await expect(tree.locator('[data-mermaid] svg')).toHaveCount(20, { timeout: 20_000 })
  await expect(tree.locator('#comment-q19 [data-mermaid] svg')).toContainText('Drawing 19')
  await expect(tree.locator('pre > code.language-mermaid')).toHaveCount(5)
  await expect(tree.locator('#comment-q20 pre > code.language-mermaid')).toContainText('Drawing 20')
  const starts = () => page.evaluate(() => (window as unknown as { __drawings: number[] }).__drawings)
  const turns = await starts()
  expect(turns).toEqual(Array.from({ length: 20 }, (_, index) => index))
  // The page leaves at its first drawing. The drawings that still wait never
  // start, and the next page's own drawing comes after their turns.
  await page.goto('/w/demo/forum')
  const next = page.getByRole('link', { name: /Next page/ })
  await expect(next).toBeVisible()
  await page.evaluate(() => {
    const observer = new MutationObserver(() => {
      if (!document.querySelector('[data-mermaid] svg')) return
      observer.disconnect()
      for (const link of document.querySelectorAll('a')) if (link.textContent?.includes('Next page')) link.click()
    })
    observer.observe(document.body, { childList: true, subtree: true })
  })
  await page.getByRole('link', { name: /Many drawings/ }).click()
  const nextDrawing = page.locator('article > .markdown [data-mermaid] svg')
  await expect(nextDrawing).toContainText('After the others')
  expect((await starts()).length).toBeLessThan(10)
  // A post that leaves the page while Mermaid still loads for it starts no
  // drawing either: only the second visit draws.
  const load = deferred()
  let loading = false
  await page.route(/deps\/mermaid/, async (route) => {
    loading = true
    await load.gate
    await route.continue()
  })
  await page.goto('/w/demo/forum/t5')
  await expect.poll(() => loading).toBe(true)
  await page.getByRole('link', { name: /Deep thread/ }).click()
  await expect(page.getByRole('heading', { name: 'Deep thread' })).toBeVisible()
  load.release()
  await next.click()
  await expect(nextDrawing).toContainText('After the others')
  expect(await starts()).toHaveLength(1)
})

test('the comment tree nests replies: Show more waits for a notice refresh', async ({ page }) => {
  const many = Array.from({ length: 250 }, (_, index) => comment(`p${index}`, 't1', null))
  const server = await mockServer(page, {
    threads: [thread('t1', { title: 'Paged', comment_count: 250, comments: many })],
  })
  const { changes } = await openForum(page, server, '/w/demo/forum/t1')
  const tree = page.getByRole('list', { name: 'Comment tree' })
  // Show more comments never cancels a notice's refresh of the first page:
  // the thread was archived elsewhere and the refresh is held, so the button
  // waits; the first page then shows the archive and only then does the next
  // page load. No second notice comes.
  await expect.poll(() => changes.open()).toBeGreaterThan(0)
  await changes.ready()
  await expect(tree.locator('#comment-p99')).toBeVisible()
  await expect(page.getByRole('form', { name: 'Add a comment' })).toBeVisible()
  const refresh = deferred()
  let held = false
  server.reply = async (request) => {
    if (
      !held &&
      request.method === 'GET' &&
      request.path === `${forum}/threads/t1` &&
      request.search.get('offset') === '0'
    ) {
      held = true
      await refresh.gate
    }
    return undefined
  }
  server.threads[0].state = 'archived'
  await changes.activity()
  await expect.poll(() => held).toBe(true)
  await expect(page.getByRole('button', { name: 'Show more comments' })).toBeDisabled()
  refresh.release()
  await expect(page.getByText('This thread is archived. Reopen it to add comments.')).toBeVisible()
  await expect(page.getByRole('form', { name: 'Add a comment' })).toHaveCount(0)
  await expect(tree.locator('#comment-p100')).toHaveCount(0)
  await page.getByRole('button', { name: 'Show more comments' }).click()
  await expect(tree.locator('#comment-p199')).toBeVisible()
  server.reply = undefined
})

// Exercise paging against the shipped bundle. Losing one of the dev server's
// module requests during a network change otherwise prevents startup entirely.
// One table of answers in one test: each row is a step with its own browser
// context, page, and fake server.
test('the comment tree nests replies: incomplete pages', { tag: '@built-dashboard' }, async ({ browser }) => {
  // Startup, the read mark, paging and Refresh each render up to 100 comments
  // in each of the five rows.
  test.setTimeout(240_000)

  // Paging answers the plan says stop on (Layout and interaction: stop on
  // empty pages or invalid headers and offer refresh rather than loop;
  // Thread list state: stop at total or no progress).
  const many = Array.from({ length: 250 }, (_, index) => comment(`p${index}`, 't1', null))
  const headers = (offset: number) => ({
    'X-Conveyor-Total': '250',
    'X-Conveyor-Limit': '100',
    'X-Conveyor-Offset': String(offset),
  })
  const pageRows = (offset: number) => many.slice(offset, offset + 100)
  const pagedThread = thread('t1', { title: 'Paged', comment_count: 250, comments: many })
  const body = (rows: ForumComment[]) => ({
    thread: { ...listRow(pagedThread), body: pagedThread.body },
    links: [],
    comments: rows,
    subscription_state: 'unsubscribed',
  })
  const cases: { name: string; second: Reply }[] = [
    { name: 'the second page answers offset 0 again', second: { json: body(pageRows(0)), headers: headers(0) } },
    { name: 'the second page has no paging headers', second: { json: body(pageRows(100)) } },
    { name: 'the second page is empty before the total', second: { json: body([]), headers: headers(100) } },
    { name: 'the second page brings no new rows', second: { json: body(pageRows(0)), headers: headers(100) } },
    {
      name: 'the second page is empty and its total has dropped to its offset',
      second: { json: body([]), headers: { ...headers(100), 'X-Conveyor-Total': '100' } },
    },
  ]
  for (const entry of cases) {
    await test.step(entry.name, async () => {
      const context = await browser.newContext()
      const page = await context.newPage()
      const server = await mockServer(page, {
        threads: [thread('t1', { title: 'Paged', comment_count: 250, comments: many })],
      })
      await controlWorkspaceChanges(page)
      const tree = page.getByRole('list', { name: 'Comment tree' })
      const mark = deferred()
      const markRefresh = deferred()
      const refreshPage = deferred()
      let markSeen = false
      let markReleased = false
      let markRefreshHeld = false
      let holdRefreshPage = false
      let refreshPageHeld = false
      server.reply = async (request) => {
        if (request.method === 'POST' && request.path === `${forum}/threads/t1/read`) {
          markSeen = true
          await mark.gate
        }
        if (request.method === 'GET' && request.path === `${forum}/threads/t1`) {
          if (request.search.get('offset') === '0' && markReleased && !markRefreshHeld) {
            markRefreshHeld = true
            await markRefresh.gate
          }
          if (request.search.get('offset') === '100') {
            if (holdRefreshPage) {
              refreshPageHeld = true
              await refreshPage.gate
            }
            return entry.second
          }
        }
        return undefined
      }
      await page.goto('/w/demo/forum/t1')
      await tree.locator('#comment-p99').waitFor({ state: 'visible' })
      // Finish the opening read mark and its refetch before testing paging.
      await expect.poll(() => markSeen).toBe(true)
      markReleased = true
      mark.release()
      await expect.poll(() => markRefreshHeld).toBe(true)
      await expect(page.getByRole('button', { name: 'Show more comments' })).toBeDisabled()
      markRefresh.release()
      await expect(page.getByRole('button', { name: 'Show more comments' })).toBeEnabled()
      await page.getByRole('button', { name: 'Show more comments' }).click()
      await expect(page.getByRole('button', { name: 'Refresh', exact: true })).toBeVisible()
      await expect(page.getByRole('button', { name: 'Show more comments' })).toHaveCount(0)
      const before = forumRequests(server, 'GET', '/threads/t1').length
      holdRefreshPage = true
      await page.getByRole('button', { name: 'Refresh', exact: true }).click()
      // Hold the second read so this row waits for this Refresh, not an
      // earlier background read or an enabled state from before the click.
      await expect.poll(() => refreshPageHeld).toBe(true)
      await expect(page.getByRole('button', { name: 'Refresh', exact: true })).toBeDisabled()
      expect(
        forumRequests(server, 'GET', '/threads/t1')
          .slice(before)
          .map((request) => request.search.get('offset')),
      ).toEqual(['0', '100'])
      refreshPage.release()
      await expect(page.getByRole('button', { name: 'Refresh', exact: true })).toBeEnabled()
      // No read of this row, before or after Refresh, asked for another page.
      expect(distinctSearches(forumRequests(server, 'GET', '/threads/t1'))).toEqual([
        'limit=100&offset=0',
        'limit=100&offset=100',
      ])
      server.reply = undefined
      await context.close()
    })
  }
})

test('a reply goes to its branch once, keeps its draft through a notice, and counts bytes', async ({ page }) => {
  const server = await mockServer(page, {
    threads: [thread('t1', { title: 'Replies', comment_count: 1, comments: [comment('c1', 't1', null)] })],
  })
  const { changes } = await openForum(page, server, '/w/demo/forum/t1')
  await changes.ready()
  const tree = page.getByRole('list', { name: 'Comment tree' })
  await tree.locator('#comment-c1').getByRole('button', { name: 'Reply' }).click()
  const reply = page.getByRole('form', { name: 'Reply' })
  await reply.getByRole('combobox').fill('Draft in progress')
  // Someone else comments; the notice reads the thread again.
  server.threads[0].comments.push(comment('c2', 't1', null, { body: 'Another view' }))
  await changes.activity()
  await expect(tree.locator('#comment-c2')).toBeVisible()
  await expect(reply.getByRole('combobox')).toHaveValue('Draft in progress')

  // Unicode byte bounds: 4096 four-byte characters fill 16 KiB exactly.
  const full = '😀'.repeat(4096)
  await reply.getByRole('combobox').fill(full)
  await expect(reply.getByText('0 bytes left')).toBeVisible()
  await expect(reply.getByRole('button', { name: 'Post reply' })).toBeEnabled()
  await reply.getByRole('combobox').fill(`${full}a`)
  await expect(reply.getByText('1 bytes over the limit')).toBeVisible()
  await expect(reply.getByRole('button', { name: 'Post reply' })).toBeDisabled()

  // One send while the answer is pending, even after a second click.
  const hold = deferred()
  server.reply = async (request) => {
    if (request.method === 'POST' && request.path.endsWith('/comments')) await hold.gate
    return undefined
  }
  await reply.getByRole('combobox').fill('My answer')
  await reply.getByRole('button', { name: 'Post reply' }).click()
  await expect(reply.getByRole('button', { name: 'Posting…' })).toBeDisabled()
  await reply.getByRole('button', { name: 'Posting…' }).click({ force: true })
  // The refresh after the post fails; the post still counts as posted.
  server.reply = (request) =>
    request.method === 'GET' && request.path === `${forum}/threads/t1`
      ? { status: 500, json: { error: 'internal_error' } }
      : undefined
  hold.release()
  await expect(page.getByRole('status').filter({ hasText: 'Your comment is posted.' })).toBeVisible()
  expect(forumRequests(server, 'POST', '/threads/t1/comments').map((request) => request.body)).toEqual([
    { body: 'My answer', parent_comment_id: 'c1' },
  ])
  await expect(page.getByText(/This thread may be out of date/)).toBeVisible()
  await expect(page.getByRole('form', { name: 'Reply' })).toHaveCount(0)
})

type Point = { x: number; y: number }
type PointerReport = Point & { type: string; id: number; row: number }

// Logs what the browser reports about the pointer. A check that the choice
// stayed put is worth nothing unless the browser had sent the hover event for
// another row, and only this log shows that it did.
async function logPointer(page: Page) {
  await page.evaluate(async () => {
    await document.fonts.ready
    const reports: PointerReport[] = []
    Object.assign(window, { pointerReports: reports })
    for (const type of ['pointermove', 'mouseover']) {
      const report = (event: Event) => {
        const { clientX: x, clientY: y, pointerId: id } = event as PointerEvent
        const row = event.target instanceof Element ? event.target.closest('[role="option"]') : null
        reports.push({ type, x, y, id, row: row ? [...document.querySelectorAll('[role="option"]')].indexOf(row) : -1 })
      }
      document.addEventListener(type, report, true)
    }
  })
}

const twoFrames = (page: Page) =>
  page.evaluate(() => new Promise<void>((done) => requestAnimationFrame(() => requestAnimationFrame(() => done()))))

// Moves the real pointer and waits until the page has received the movement.
async function movePointer(page: Page, to: Point) {
  await page.mouse.move(to.x, to.y)
  await page.waitForFunction(({ x, y }) => {
    const { pointerReports } = window as unknown as { pointerReports: PointerReport[] }
    const last = pointerReports.filter((report) => report.type === 'pointermove').at(-1)
    return last?.x === x && last.y === y
  }, to)
  await twoFrames(page)
}

// The middle of each open row, in whole pixels as mouse events report them.
const rowCenters = (page: Page) =>
  page.locator('[role="option"]').evaluateAll((rows) =>
    rows.map((row) => {
      const { left, top, width, height } = row.getBoundingClientRect()
      return { x: Math.round(left + width / 2), y: Math.round(top + height / 2) }
    }),
  )

// Waits until the browser has sent the hover event for the row that is now
// under the resting pointer, then reads the picker once. Rows count from 0. A
// movement inside a row sends no new hover event, so that caller names the
// point where the pointer entered the row.
async function readUnderPointer(field: Locator, at: Point, enteredAt = at) {
  const page = field.page()
  await twoFrames(page)
  await page.waitForFunction(
    ({ at, enteredAt }) => {
      const { pointerReports } = window as unknown as { pointerReports: PointerReport[] }
      const hover = pointerReports.filter((report) => report.type === 'mouseover').at(-1)
      const row = document.elementFromPoint(at.x, at.y)?.closest('[role="option"]')
      if (!row?.matches(':hover') || hover?.x !== enteredAt.x || hover.y !== enteredAt.y) return false
      return document.querySelectorAll('[role="option"]')[hover.row] === row
    },
    { at, enteredAt },
    { timeout: 5_000 },
  )
  await twoFrames(page)
  return field.evaluate((element, { x, y }) => {
    const rows = [...document.querySelectorAll('[role="option"]')]
    const under = document.elementFromPoint(x, y)?.closest('[role="option"]')
    return {
      active: rows.findIndex((row) => row.id === element.getAttribute('aria-activedescendant')),
      under: under ? rows.indexOf(under) : -1,
      scrollTop: rows[0].closest('.overflow-y-auto')?.scrollTop ?? 0,
    }
  }, at)
}

// Sends the pointermove again with the coordinates that it already had.
const repeatPointerMove = (page: Page, at: Point) =>
  page.evaluate(({ x, y }) => {
    const { pointerReports } = window as unknown as { pointerReports: PointerReport[] }
    const pointerId = pointerReports.filter((report) => report.type === 'pointermove').at(-1)?.id
    document
      .elementFromPoint(x, y)
      ?.dispatchEvent(
        new PointerEvent('pointermove', { bubbles: true, clientX: x, clientY: y, pointerId, pointerType: 'mouse' }),
      )
  }, at)

// Scrolls the page part that holds the field. The open list follows its field.
const scrollAround = (field: Locator, by: number) =>
  field.evaluate((element, distance) => {
    let part = element.parentElement
    while (part && !(part.scrollHeight > part.clientHeight && getComputedStyle(part).overflowY === 'auto')) {
      part = part.parentElement
    }
    part?.scrollBy({ top: distance, behavior: 'instant' })
  }, by)

test('the mention picker lists people and agents, works by keyboard, and inserts IDs and handles', async ({ page }) => {
  // Six page loads in one test come close to the default time limit.
  test.slow()
  // A pointer that rests over the list never changes the choice, and one that
  // moves does. Each case has its own page, so a failed case hides no other.
  const openCase = async (options: Partial<Server> = {}, setupMove = true) => {
    const casePage = await page.context().newPage()
    const threads = [thread('t1', { body: 'One more line.\n\n'.repeat(30) })]
    await openForum(casePage, await mockServer(casePage, { threads, ...options }), '/w/demo/forum/t1')
    const field = casePage.getByRole('form', { name: 'Add a comment' }).getByRole('combobox')
    await field.focus()
    await scrollAround(field, 10_000)
    await scrollAround(field, -80)
    await logPointer(casePage)
    if (setupMove) await movePointer(casePage, { x: 1, y: 1 })
    return { casePage, field, rows: casePage.getByRole('listbox', { name: 'Mention someone' }).getByRole('option') }
  }

  // The list opens under a resting pointer. The first opening only measures
  // where the second row will be.
  const opening = await openCase()
  await opening.casePage.keyboard.type('Hi @')
  await expect(opening.rows).toHaveCount(3)
  await twoFrames(opening.casePage)
  const [, resting] = await rowCenters(opening.casePage)
  await opening.casePage.keyboard.press('Escape')
  await opening.casePage.keyboard.press('Backspace')
  await expect(opening.rows).toHaveCount(0)
  await movePointer(opening.casePage, resting)
  await opening.casePage.keyboard.type('@')
  const opened = await readUnderPointer(opening.field, resting)
  expect(opened.under).toBe(1)
  expect.soft(opened.active, 'the list opens on its first row').toBe(0)
  await opening.casePage.keyboard.press('Enter')
  await twoFrames(opening.casePage)
  expect.soft(await opening.field.inputValue(), 'Enter inserts the first match').toBe('Hi @usr_ada ')
  await opening.casePage.close()

  // Arrow keys scroll a long list under a resting pointer.
  const long = await openCase({
    members: Array.from({ length: 50 }, (_, index) => ({ user_id: `usr_m${index}`, display_name: `Member ${index}` })),
    agents: [{ companion_id: 'cmp_1', companion_name: 'Review crew', handle: 'usr', display_name: 'Usher' }],
  })
  await long.casePage.keyboard.type('@usr')
  await expect(long.rows).toHaveCount(51)
  await twoFrames(long.casePage)
  const top = (await rowCenters(long.casePage))[0]
  await movePointer(long.casePage, top)
  let before = await readUnderPointer(long.field, top)
  expect(before).toEqual({ active: 0, under: 0, scrollTop: 0 })
  const presses: Array<typeof before & { crossed: boolean }> = []
  for (let press = 1; press <= 20; press++) {
    await long.casePage.keyboard.press('ArrowDown')
    const after = await readUnderPointer(long.field, top)
    // The row that the key reached is one below the row that was active.
    presses.push({ ...after, crossed: after.under !== before.under && after.under <= before.active })
    before = after
  }
  const record = JSON.stringify(presses)
  expect(Math.max(...presses.map((press) => press.scrollTop)), record).toBeGreaterThan(0)
  expect(presses.filter((press) => press.crossed).length, record).toBeGreaterThan(0)
  expect
    .soft(
      presses.map((press) => press.active),
      `each press goes down one row: ${record}`,
    )
    .toEqual(Array.from({ length: 20 }, (_, index) => index + 1))
  await long.casePage.mouse.wheel(0, -120)
  await expect.poll(async () => (await readUnderPointer(long.field, top)).under).not.toBe(before.under)
  expect.soft((await readUnderPointer(long.field, top)).active, 'the wheel only scrolls').toBe(before.active)
  await long.casePage.close()

  // The pointer moves onto a row, and then inside that row after a key press.
  const moving = await openCase()
  await moving.casePage.keyboard.type('@')
  await expect(moving.rows).toHaveCount(3)
  await twoFrames(moving.casePage)
  const [, second, third] = await rowCenters(moving.casePage)
  await movePointer(moving.casePage, second)
  const entered = await readUnderPointer(moving.field, second)
  await moving.casePage.keyboard.press('ArrowUp')
  await repeatPointerMove(moving.casePage, second)
  const still = await readUnderPointer(moving.field, second)
  const inside = { x: second.x + 6, y: second.y }
  await movePointer(moving.casePage, inside)
  const moved = await readUnderPointer(moving.field, inside, second)
  expect([entered.under, still.under, moved.under]).toEqual([1, 1, 1])
  expect.soft(entered.active, 'a movement onto a row chooses it').toBe(1)
  expect.soft([still.active, moved.active], 'only a movement inside the row takes the choice back').toEqual([0, 1])
  // The page scrolls, and the list moves with its field under the pointer.
  await scrollAround(moving.field, third.y - second.y)
  const shifted = await readUnderPointer(moving.field, inside)
  expect(shifted.under).toBe(2)
  expect.soft(shifted.active, 'a list that moves keeps its choice').toBe(moved.active)
  await moving.casePage.close()

  // The first movement on a page goes directly onto a row.
  const first = await openCase({}, false)
  await first.casePage.keyboard.type('Hi @')
  await expect(first.rows).toHaveCount(3)
  await expect(first.rows.first()).toHaveAttribute('aria-selected', 'true')
  await twoFrames(first.casePage)
  const [, target] = await rowCenters(first.casePage)
  await movePointer(first.casePage, target)
  const movedOver = await first.casePage.evaluate(() =>
    (window as unknown as { pointerReports: PointerReport[] }).pointerReports
      .filter((report) => report.type === 'pointermove')
      .map((report) => report.row),
  )
  expect(movedOver, 'the pointer moved once, onto the second row').toEqual([1])
  await first.casePage.keyboard.press('Enter')
  await twoFrames(first.casePage)
  expect.soft(await first.field.inputValue(), 'the first movement on a page chooses its row').toBe('Hi @usr_bo ')
  await first.casePage.close()

  const server = await mockServer(page, { threads: [thread('t1')] })
  await openForum(page, server, '/w/demo/forum/t1')
  const box = page.getByRole('form', { name: 'Add a comment' }).getByRole('combobox')
  await box.click()
  await box.pressSequentially('Hi @b')
  const listbox = page.getByRole('listbox', { name: 'Mention someone' })
  await expect(listbox.getByRole('option')).toHaveCount(1)
  await expect(listbox.getByRole('option')).toHaveAccessibleName('Person Bo Builder, usr_bo')
  await page.keyboard.press('Enter')
  await expect(box).toHaveValue('Hi @usr_bo ')
  await box.pressSequentially('and (@rev')
  await expect(listbox.getByRole('option', { name: /Agent @reviewer/ })).toBeVisible()
  await page.keyboard.press('Escape')
  await expect(listbox).toHaveCount(0)
  await box.pressSequentially('i')
  await expect(listbox).toBeVisible()
  await listbox.getByRole('option', { name: /Agent @reviewer/ }).click()
  await expect(box).toHaveValue('Hi @usr_bo and (@reviewer ')
  await expect(box).toBeFocused()
  await box.pressSequentially('then @')
  await expect(listbox.getByRole('option')).toHaveCount(3)
  await expect(listbox).toBeVisible()
  await page.keyboard.press('ArrowDown')
  await page.keyboard.press('ArrowDown')
  await expect(listbox.getByRole('option', { selected: true })).toHaveAccessibleName(/Agent @reviewer/)
  await page.keyboard.press('Tab')
  await expect(box).toHaveValue('Hi @usr_bo and (@reviewer then @reviewer ')
  // An email-like token opens no picker.
  await box.pressSequentially('mail a@b')
  await expect(listbox).toHaveCount(0)
  // Every match is offered, not only the first 50 (the 50-mention limit is per
  // post): behind 50 matching members, the agent with the exact handle is
  // reached by keyboard and inserted as its handle.
  server.members = Array.from({ length: 50 }, (_, index) => ({
    user_id: `usr_m${String(index).padStart(2, '0')}`,
    display_name: `Member ${index}`,
  }))
  server.agents = [
    ...server.agents,
    { companion_id: 'cmp_1', companion_name: 'Review crew', handle: 'usr', display_name: 'Usher' },
  ]
  await page.reload()
  await box.click()
  await box.pressSequentially('@usr')
  await expect(listbox.getByRole('option')).toHaveCount(51)
  await page.keyboard.press('ArrowUp')
  const chosen = listbox.getByRole('option', { selected: true })
  await expect(chosen).toHaveAccessibleName(/^Agent @usr,/)
  await expect(chosen).toBeInViewport()
  await page.keyboard.press('Enter')
  await expect(box).toHaveValue('@usr ')
})

test('the mention picker stays inside the visible viewport at every size and caret position', async ({ page }) => {
  const agents = Array.from({ length: 24 }, (_, index) => ({
    companion_id: 'cmp_1',
    companion_name: 'Review crew with a long connection name',
    handle: `agent-${index}-${'x'.repeat(index === 23 ? 30 : 4)}`,
    display_name: `Agent number ${index}`,
  }))
  const server = await mockServer(page, { threads: [thread('t1')], agents })
  await openForum(page, server, '/w/demo/forum/t1')
  const sizes = [
    { width: 1280, height: 800 },
    { width: 375, height: 667 },
    { width: 375, height: 320 },
    { width: 320, height: 160 },
    { width: 1280, height: 90 },
  ]
  const texts = ['@', `${'word '.repeat(60)}@`, `line\n`.repeat(12) + '@a']
  const box = page.getByRole('form', { name: 'Add a comment' }).getByRole('combobox')
  const panel = page.locator('[data-mention-panel]')
  for (const size of sizes) {
    for (const block of ['start', 'center', 'end'] as const) {
      for (const text of texts) {
        await page.setViewportSize(size)
        await box.evaluate((element, where) => element.scrollIntoView({ block: where }), block)
        await box.fill('')
        await box.focus()
        await box.fill(text)
        await page.keyboard.press('Control+End')
        await expect(panel, `${size.width}x${size.height} ${block} ${JSON.stringify(text.slice(-8))}`).toBeVisible()
        const measure = () =>
          panel.evaluate((element) => {
            const rect = element.getBoundingClientRect()
            const viewport = window.visualViewport
            const options = element.querySelectorAll('[role="option"]')
            const last = options[options.length - 1] as HTMLElement | undefined
            element.scrollTop = element.scrollHeight
            const lastRect = last?.getBoundingClientRect()
            return {
              rect: { left: rect.left, top: rect.top, right: rect.right, bottom: rect.bottom },
              view: {
                left: viewport?.offsetLeft ?? 0,
                top: viewport?.offsetTop ?? 0,
                right: (viewport?.offsetLeft ?? 0) + (viewport?.width ?? window.innerWidth),
                bottom: (viewport?.offsetTop ?? 0) + (viewport?.height ?? window.innerHeight),
              },
              // Scrolled to the end, the last option's end shows inside the panel.
              lastVisible: lastRect ? lastRect.bottom <= rect.bottom + 0.5 && lastRect.bottom > rect.top : false,
            }
          })
        const inside = (geometry: Awaited<ReturnType<typeof measure>>) =>
          geometry.rect.left >= geometry.view.left - 0.5 &&
          geometry.rect.top >= geometry.view.top - 0.5 &&
          geometry.rect.right <= geometry.view.right + 0.5 &&
          geometry.rect.bottom <= geometry.view.bottom + 0.5 &&
          geometry.lastVisible
        const check = async (label: string) => {
          const where = `${label} ${size.width}x${size.height} ${block} ${JSON.stringify(text.slice(-8))}`
          // The panel moves on the resize event, which follows the call.
          await expect
            .poll(async () => inside(await measure()), { timeout: 2000, message: where })
            .toBe(true)
            .catch(() => undefined)
          const geometry = await measure()
          expect(geometry.rect.left, where).toBeGreaterThanOrEqual(geometry.view.left - 0.5)
          expect(geometry.rect.top, where).toBeGreaterThanOrEqual(geometry.view.top - 0.5)
          expect(geometry.rect.right, where).toBeLessThanOrEqual(geometry.view.right + 0.5)
          expect(geometry.rect.bottom, where).toBeLessThanOrEqual(geometry.view.bottom + 0.5)
          expect(geometry.lastVisible, where).toBe(true)
        }
        await check('open')
        // Resize while open moves the panel before the next paint.
        await page.setViewportSize({ width: size.width, height: Math.max(80, size.height - 40) })
        await check('resized')
      }
    }
  }
})

test('opening a thread marks it read once, even when a notice arrives while the mark is pending', async ({ page }) => {
  const server = await mockServer(page, {
    threads: [
      thread('t1', { title: 'First one', has_unread: true }),
      thread('t2', { title: 'Second one', has_unread: true }),
    ],
  })
  const { changes } = await openForum(page, server)
  await changes.ready()
  const list = page.getByRole('list', { name: 'Threads' })
  await expect(
    list.getByRole('listitem').filter({ hasText: 'First one' }).getByText('Unread', { exact: true }),
  ).toHaveCount(1)
  // A notice on the Forum reads the rail, the list, and nothing else.
  await expect(list.getByRole('listitem')).toHaveCount(2)
  await page.waitForTimeout(300)
  const before = server.requests.length
  const reads = forumRequests(server, 'GET', '/subforums').length
  await changes.activity()
  await expect.poll(() => forumRequests(server, 'GET', '/subforums').length).toBeGreaterThan(reads)
  await page.waitForTimeout(300)
  const refreshed = server.requests.slice(before).map((request) => `${request.method} ${request.path}`)
  expect(refreshed.filter((entry) => entry.includes('/forum'))).toEqual(
    expect.arrayContaining([`GET ${forum}/subforums`, `GET ${forum}/threads`]),
  )
  expect(refreshed).not.toContain('GET /v1/me')
  expect(refreshed).not.toContain(`GET ${forum}/members`)

  const hold = deferred()
  server.reply = async (request) => {
    if (request.path.endsWith('/read')) await hold.gate
    return undefined
  }
  await list.getByRole('link', { name: /First one/ }).click()
  await expect.poll(() => forumRequests(server, 'POST', '/threads/t1/read').length).toBe(1)
  await changes.activity()
  await expect.poll(() => forumRequests(server, 'GET', '/threads/t1').length).toBeGreaterThan(1)
  hold.release()
  await expect(
    list.getByRole('listitem').filter({ hasText: 'First one' }).getByText('Unread', { exact: true }),
  ).toHaveCount(0)
  expect(forumRequests(server, 'POST', '/threads/t1/read')).toHaveLength(1)
  // A failed mark keeps the marker and offers an explicit retry.
  server.reply = (request) => (request.path.endsWith('/read') ? { abort: true } : undefined)
  await list.getByRole('link', { name: /Second one/ }).click()
  await expect(page.getByRole('alert').filter({ hasText: 'could not mark this thread as read' })).toBeVisible()
  const second = list.getByRole('listitem').filter({ hasText: 'Second one' }).getByText('Unread', { exact: true })
  await expect(second).toHaveCount(1)
  server.reply = undefined
  await page.getByRole('button', { name: 'Mark as read' }).click()
  await expect.poll(() => forumRequests(server, 'POST', '/threads/t2/read').length).toBe(2)
  await expect(second).toHaveCount(0)

  // Off the Forum, a notice reads no Forum resource.
  await page.getByRole('navigation', { name: 'Primary' }).getByRole('link', { name: 'Decisions' }).click()
  const offForum = server.requests.length
  await changes.activity()
  await page.waitForTimeout(600)
  expect(server.requests.slice(offForum).filter((request) => request.path.includes('/forum'))).toEqual([])
})

test('the subscription control sends one explicit state and reads it again after an uncertain answer', async ({
  page,
}) => {
  const server = await mockServer(page, { threads: [thread('t1', { subscription: 'unsubscribed' })] })
  await openForum(page, server, '/w/demo/forum/t1')
  await page.getByRole('button', { name: 'Subscribe' }).click()
  await expect(page.getByRole('button', { name: 'Unsubscribe' })).toBeEnabled()
  expect(forumRequests(server, 'PUT', '/threads/t1/subscription').map((request) => request.body)).toEqual([
    { state: 'subscribed' },
  ])
  // No answer arrives, but the server stored the change.
  server.reply = (request) => {
    if (request.method !== 'PUT') return undefined
    server.threads[0].subscription = 'unsubscribed'
    return { abort: true }
  }
  await page.getByRole('button', { name: 'Unsubscribe' }).click()
  await expect(page.getByText('The server did not confirm the change. Refresh before you try again.')).toBeVisible()
  await expect(page.getByRole('button', { name: 'Subscribe' })).toBeEnabled()
  expect(forumRequests(server, 'GET', '/threads/t1/subscription')).toHaveLength(1)
  // A refusal keeps the confirmed state.
  server.reply = (request) =>
    request.method === 'PUT'
      ? { status: 422, json: { error: 'validation_failed', fields: [{ field: 'state', message: 'Unknown state.' }] } }
      : undefined
  await page.getByRole('button', { name: 'Subscribe' }).click()
  await expect(page.getByText('Choose Subscribe or Unsubscribe.')).toBeVisible()
  await expect(page.getByRole('button', { name: 'Subscribe' })).toBeEnabled()
  // Your own comment subscribes you; the control reads the state again.
  server.reply = undefined
  await page.getByRole('form', { name: 'Add a comment' }).getByRole('combobox').fill('Count me in')
  await page.getByRole('button', { name: 'Post comment' }).click()
  await expect(page.getByRole('button', { name: 'Unsubscribe' })).toBeVisible()
})

test('a late answer for an earlier workspace or account never shows, and sign-out clears Forum data', async ({
  page,
}) => {
  await installQueryClientProbe(page)
  const server = await mockServer(page, {
    threads: [thread('t1', { title: 'Private demo post' })],
    otherThreads: [thread('o1', { title: 'Other workspace post' })],
  })
  await openForum(page, server)
  await expect(page.getByRole('link', { name: /Private demo post/ })).toBeVisible()
  // A demo read is held while the person switches workspace.
  const hold = deferred()
  let heldList = false
  server.reply = async (request) => {
    if (request.path === `${forum}/threads` && request.method === 'GET') {
      heldList = true
      await hold.gate
    }
    return undefined
  }
  await withQueryClient(
    page,
    (client) => {
      void (client as unknown as { invalidateQueries(f: object): Promise<void> }).invalidateQueries({
        queryKey: ['forum', 'demo'],
      })
    },
    null,
  )
  await expect.poll(() => heldList).toBe(true)
  await page.getByRole('button', { name: 'Switch to Other' }).click()
  await page.getByRole('navigation', { name: 'Primary' }).getByRole('link', { name: 'Forum', exact: true }).click()
  await expect(page.getByRole('link', { name: /Other workspace post/ })).toBeVisible()
  hold.release()
  await page.waitForTimeout(300)
  await expect(page.getByText('Private demo post')).toHaveCount(0)
  expect((await forumCacheKeys(page)).filter((key) => key.includes('"demo"'))).toEqual([])

  // An account change in the same workspace: the earlier account's late
  // answer is dropped and its entries leave the cache.
  server.reply = undefined
  await page.goto('/w/demo/forum/t1')
  await expect(page.getByRole('heading', { name: 'Private demo post' })).toBeVisible()
  const held = deferred()
  let first = true
  let heldDetail = false
  server.reply = async (request) => {
    if (request.path === `${forum}/threads/t1` && request.method === 'GET' && first) {
      first = false
      heldDetail = true
      await held.gate
      return { json: { thread: { ...listRow(server.threads[0]), title: 'Answer for Ada' }, links: [], comments: [] } }
    }
    return undefined
  }
  await withQueryClient(
    page,
    (client) => {
      void (client as unknown as { invalidateQueries(f: object): Promise<void> }).invalidateQueries({
        queryKey: ['forum', 'demo', 'usr_ada', 'thread'],
      })
    },
    null,
  )
  await expect.poll(() => heldDetail).toBe(true)
  server.identity = { id: 'usr_cy', display_name: 'Cy Second', capabilities: viewerCaps }
  await withQueryClient(
    page,
    (client) => {
      void (client as unknown as { refetchQueries(f: object): Promise<void> }).refetchQueries({
        queryKey: ['caller-identity', 'demo'],
      })
    },
    null,
  )
  await expect(page.getByRole('button', { name: 'New thread' })).toHaveCount(0)
  held.release()
  await page.waitForTimeout(300)
  await expect(page.getByText('Answer for Ada')).toHaveCount(0)
  expect((await forumCacheKeys(page)).filter((key) => key.includes('usr_ada'))).toEqual([])

  server.reply = undefined
  await page.getByRole('button', { name: 'Sign out' }).click()
  await expect(page).toHaveURL(/\/sign-in/)
  expect(await forumCacheKeys(page)).toEqual([])
})

test('a refused act hides the Forum controls until a new identity read restores them', async ({ page }) => {
  const server = await mockServer(page, {
    identity: { id: 'usr_ada', display_name: 'Ada Lovelace', capabilities: maintainerCaps },
    threads: [thread('t1')],
  })
  await openForum(page, server, '/w/demo/forum/t1')
  await expect(page.getByRole('region', { name: 'Moderation' })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Add sub-forum' })).toHaveCount(0)
  const reads = server.identityReads
  const hold = deferred()
  server.reply = async (request) => {
    if (request.path === '/v1/me') await hold.gate
    if (request.method === 'PATCH')
      return {
        status: 404,
        json: { error: 'workspace_not_found', message: 'You cannot open this workspace or use this action.' },
      }
    return undefined
  }
  await expandModeration(page)
  await page.getByRole('button', { name: 'Resolve', exact: true }).click()
  await expect(page.getByRole('region', { name: 'Moderation' })).toHaveCount(0)
  await expect(page.getByRole('form', { name: 'Add a comment' })).toHaveCount(0)
  hold.release()
  await expect.poll(() => server.identityReads).toBeGreaterThan(reads)
  server.reply = undefined
  await expect(page.getByRole('region', { name: 'Moderation' })).toBeVisible()
  // A viewer reads and subscribes, and sees no act that the server refuses.
  server.identity = { id: 'usr_ada', display_name: 'Ada Lovelace', capabilities: viewerCaps }
  const afterReload = server.requests.length
  await page.reload()
  await expect(page.getByRole('heading', { name: 'Thread t1' })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Subscribe' })).toBeVisible()
  await expect(page.getByRole('form', { name: 'Add a comment' })).toHaveCount(0)
  await expect(page.getByRole('button', { name: 'New thread' })).toHaveCount(0)
  await expect(page.getByRole('region', { name: 'Moderation' })).toHaveCount(0)
  expect(server.requests.slice(afterReload).filter((request) => request.path.endsWith('/members'))).toEqual([])
})

test('an operator adds, edits, and archives a sub-forum with the exact bodies the server takes', async ({ page }) => {
  const server = await mockServer(page)
  await openForum(page, server, '/w/demo/forum?subforum=default-general')
  await page.getByRole('button', { name: 'Add sub-forum' }).click()
  const dialog = page.getByRole('dialog', { name: 'Add sub-forum' })
  await dialog.getByLabel('Address').fill('Bad Slug')
  await expect(dialog.getByText(/lowercase letters, digits, or hyphens/)).toBeVisible()
  await dialog.getByLabel('Address').fill('general')
  await dialog.getByLabel('Name', { exact: true }).fill('Second general')
  await dialog.getByRole('button', { name: 'Add sub-forum' }).click()
  await expect(dialog.getByRole('alert')).toHaveText('That sub-forum address is taken.')
  await dialog.getByLabel('Address').fill('design')
  await dialog.getByLabel('Name', { exact: true }).fill('Design reviews')
  await dialog.getByLabel('Only people can post in new threads').check()
  await dialog.getByLabel('Agent rounds for each thread').fill('5')
  await dialog.getByRole('button', { name: 'Add sub-forum' }).click()
  await expect(dialog).toHaveCount(0)
  expect(forumRequests(server, 'POST', '/subforums').at(-1)?.body).toEqual({
    slug: 'design',
    name: 'Design reviews',
    description: '',
    humans_only: true,
    max_agent_rounds: 5,
  })
  const rail = page.getByRole('navigation', { name: 'Sub-forums' })
  await expect(rail.getByRole('link', { name: 'Design reviews' })).toBeVisible()
  await rail.getByRole('button', { name: 'Edit Design reviews' }).click()
  const edit = page.getByRole('dialog', { name: 'Edit Design reviews' })
  await expect(edit.getByRole('button', { name: 'Save' })).toBeDisabled()
  await edit.getByLabel('Description').fill('Talk about designs.')
  await edit.getByRole('button', { name: 'Save' }).click()
  await expect(edit).toHaveCount(0)
  expect(forumRequests(server, 'PATCH', '/subforums/sf_design').map((request) => request.body)).toEqual([
    { description: 'Talk about designs.' },
  ])
  await rail.getByRole('button', { name: 'Archive General' }).click()
  await page.getByRole('dialog', { name: 'Archive General' }).getByRole('button', { name: 'Archive' }).click()
  await expect(rail.getByRole('link', { name: 'General', exact: true })).toHaveCount(0)
  await expect(page).not.toHaveURL(/subforum=/)
  // A lost answer leaves the change unknown: the rail is read again, and
  // Save stays locked while that read is out and while it has failed. Here
  // the change was stored; after Refresh the edits compare against the
  // stored sub-forum, so changing the text back saves it.
  const reread = deferred()
  let lost = false
  let rereadFails = true
  server.reply = async (request) => {
    if (request.method === 'PATCH' && !lost) {
      lost = true
      const stored = server.subforums.find((item) => item.id === 'sf_design')
      // The change is stored, and someone else renames the sub-forum before
      // the read that reconciles it.
      if (stored) {
        stored.description = 'Lost answer'
        stored.name = 'Renamed elsewhere'
      }
      return { abort: true }
    }
    if (lost && request.method === 'GET' && request.path === `${forum}/subforums`) {
      await reread.gate
      if (rereadFails) return { status: 500, json: { error: 'internal_error' } }
    }
    return undefined
  }
  const railReads = forumRequests(server, 'GET', '/subforums').length
  await rail.getByRole('button', { name: 'Edit Design reviews' }).click()
  // The name is edited and set back before the save, so it holds no change.
  await edit.getByLabel('Name').fill('Edited then set back')
  await edit.getByLabel('Name').fill('Design reviews')
  await edit.getByLabel('Description').fill('Lost answer')
  await edit.getByRole('button', { name: 'Save' }).click()
  await expect(edit.getByRole('alert')).toHaveText(
    'The server did not confirm the change. Refresh before you try again.',
  )
  await expect.poll(() => forumRequests(server, 'GET', '/subforums').length).toBeGreaterThan(railReads)
  await expect(edit.getByRole('button', { name: 'Saving…' })).toBeDisabled()
  await page.waitForTimeout(300)
  await expect(edit.getByRole('button', { name: 'Saving…' })).toBeDisabled()
  reread.release()
  await expect(edit.getByRole('button', { name: 'Refresh', exact: true })).toBeVisible()
  await expect(edit.getByRole('button', { name: 'Save' })).toBeDisabled()
  rereadFails = false
  await edit.getByRole('button', { name: 'Refresh', exact: true }).click()
  await expect(edit.getByRole('button', { name: 'Refresh', exact: true })).toHaveCount(0)
  await expect(edit.getByRole('button', { name: 'Save' })).toBeDisabled()
  // A field the operator did not change takes the stored value, so the next
  // save does not send the old name over the rename.
  await expect(edit.getByLabel('Name')).toHaveValue('Renamed elsewhere')
  await edit.getByLabel('Description').fill('Talk about designs.')
  await edit.getByRole('button', { name: 'Save' }).click()
  await expect(edit).toHaveCount(0)
  expect(forumRequests(server, 'PATCH', '/subforums/sf_design').map((request) => request.body)).toEqual([
    { description: 'Talk about designs.' },
    { description: 'Lost answer' },
    { description: 'Talk about designs.' },
  ])
  // An edit made while a delayed Refresh read is out stays, even one back to
  // the earlier value (Sub-forum dialog state: return with all edits). Each
  // row names the stored name, the name another person saves meanwhile, the
  // edit before Refresh, and the edits while the read is out. With heldFails,
  // that read fails and a second Refresh succeeds: the edits stay through it.
  const delayedRows = [
    { stored: 'Renamed elsewhere', renamed: 'Renamed again', before: 'Interim name', during: ['Renamed elsewhere'] },
    { stored: 'Renamed again', renamed: 'Renamed thrice', before: undefined, during: ['Temporary', 'Renamed again'] },
    {
      stored: 'Renamed thrice',
      renamed: 'Renamed fourth',
      before: undefined,
      during: ['Temporary', 'Renamed thrice'],
      heldFails: true,
    },
  ]
  for (const row of delayedRows) {
    const delayed = deferred()
    let lost = false
    let failFirst = true
    let holdRefresh = false
    let heldFailed = false
    server.reply = async (request) => {
      if (request.method === 'PATCH' && !lost) {
        lost = true
        const stored = server.subforums.find((item) => item.id === 'sf_design')
        if (stored) stored.name = row.renamed
        return { abort: true }
      }
      if (lost && request.method === 'GET' && request.path === `${forum}/subforums`) {
        if (failFirst) {
          failFirst = false
          return { status: 500, json: { error: 'internal_error' } }
        }
        if (holdRefresh) {
          await delayed.gate
          if (row.heldFails && !heldFailed) {
            heldFailed = true
            return { status: 500, json: { error: 'internal_error' } }
          }
        }
      }
      return undefined
    }
    const again = page.getByRole('dialog', { name: `Edit ${row.stored}` })
    await rail.getByRole('button', { name: `Edit ${row.stored}` }).click()
    await again.getByLabel('Description').fill(`Lost answer for ${row.stored}`)
    await again.getByRole('button', { name: 'Save' }).click()
    await expect(again.getByRole('button', { name: 'Refresh', exact: true })).toBeVisible()
    if (row.before) await again.getByLabel('Name').fill(row.before)
    holdRefresh = true
    const before = forumRequests(server, 'GET', '/subforums').length
    await again.getByRole('button', { name: 'Refresh', exact: true }).click()
    await expect.poll(() => forumRequests(server, 'GET', '/subforums').length).toBeGreaterThan(before)
    for (const value of row.during) await again.getByLabel('Name').fill(value)
    delayed.release()
    if (row.heldFails) {
      await expect(again.getByRole('button', { name: 'Refresh', exact: true })).toBeEnabled()
      await again.getByRole('button', { name: 'Refresh', exact: true }).click()
    }
    await expect(again.getByRole('button', { name: 'Refresh', exact: true })).toHaveCount(0)
    await expect(again.getByLabel('Name'), row.during.join(' then ')).toHaveValue(row.stored)
    await page.keyboard.press('Escape')
    await expect(again).toHaveCount(0)
    await expect(rail.getByRole('button', { name: `Edit ${row.renamed}` })).toBeVisible()
  }
  // Rounds compare as Save reads them: "003" for a stored 3 is no change, so
  // after a lost save the stored value replaces it and the next save sends no
  // old rounds over another person's change.
  const design = server.subforums.find((item) => item.id === 'sf_design')
  const storedRounds = design?.max_agent_rounds ?? 0
  let roundsLost = false
  let roundsFailFirst = true
  server.reply = (request) => {
    if (request.method === 'PATCH' && !roundsLost) {
      roundsLost = true
      if (design) design.max_agent_rounds = storedRounds + 2
      return { abort: true }
    }
    if (roundsLost && roundsFailFirst && request.method === 'GET' && request.path === `${forum}/subforums`) {
      roundsFailFirst = false
      return { status: 500, json: { error: 'internal_error' } }
    }
    return undefined
  }
  const rounds = page.getByRole('dialog', { name: 'Edit Renamed fourth' })
  await rail.getByRole('button', { name: 'Edit Renamed fourth' }).click()
  await rounds.getByLabel('Agent rounds for each thread').fill(`00${storedRounds}`)
  await rounds.getByLabel('Description').fill('Rounds lost answer')
  await rounds.getByRole('button', { name: 'Save' }).click()
  await rounds.getByRole('button', { name: 'Refresh', exact: true }).click()
  await expect(rounds.getByRole('button', { name: 'Refresh', exact: true })).toHaveCount(0)
  await expect(rounds.getByLabel('Agent rounds for each thread')).toHaveValue(String(storedRounds + 2))
  await rounds.getByRole('button', { name: 'Save' }).click()
  await expect(rounds).toHaveCount(0)
  expect(forumRequests(server, 'PATCH', '/subforums/sf_design').at(-1)?.body).toEqual({
    description: 'Rounds lost answer',
  })
  server.reply = undefined
})

test('a moderator changes state and the people-only setting, and manages links with workspace destinations', async ({
  page,
}) => {
  // The link cases at the end open the thread six more times.
  test.setTimeout(90_000)
  await installQueryClientProbe(page)
  const server = await mockServer(page, {
    threads: [
      thread('t1', {
        links: [
          { id: 'l1', thread_id: 't1', target_kind: 'task', target_ref: 'T-9', relation: 'origin', created_at: now },
          {
            id: 'l2',
            thread_id: 't1',
            target_kind: 'requirement',
            target_ref: 'req-forum',
            relation: 'related',
            created_at: now,
          },
          {
            id: 'l3',
            thread_id: 't1',
            target_kind: 'feedback_report',
            target_ref: 'rep_42',
            relation: 'related',
            created_at: now,
          },
          {
            id: 'l4',
            thread_id: 't1',
            target_kind: 'repo_path',
            target_ref: 'conveyor:web/src/pages/forum.tsx',
            relation: 'related',
            created_at: now,
          },
        ],
      }),
    ],
  })
  const { changes } = await openForum(page, server, '/w/demo/forum/t1')
  const links = page.getByRole('region', { name: 'Links' })
  await expect(links.getByRole('link', { name: 'T-9' })).toHaveAttribute('href', '/w/demo/tasks/T-9')
  await expect(links.getByRole('link', { name: 'req-forum' })).toHaveAttribute(
    'href',
    '/w/demo/requirements?requirement=req-forum',
  )
  // A report and a file show their exact reference to copy, and no link.
  await expect(links.getByRole('link', { name: 'rep_42' })).toHaveCount(0)
  await expect(links.getByText('rep_42')).toBeVisible()
  await expect(links.getByRole('button', { name: 'Copy report reference' })).toBeVisible()
  await expect(links.getByRole('button', { name: 'Copy file reference' })).toBeVisible()
  await links.getByRole('button', { name: 'Remove report link rep_42' }).click()
  await expect(links.getByText('rep_42')).toHaveCount(0)
  expect(forumRequests(server, 'DELETE', '/threads/t1/links/l3')).toHaveLength(1)
  const moderation = page.getByRole('region', { name: 'Moderation' })
  // The panel starts collapsed: it shows only its header row, and its button
  // names the hidden body that it controls.
  const toggle = moderation.getByRole('button', { name: 'Moderation', exact: true })
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')
  const bodyId = await toggle.getAttribute('aria-controls')
  expect(bodyId).toBeTruthy()
  const body = page.locator(`[id="${bodyId}"]`)
  // A closed panel keeps its body mounted: exactly one element in the region
  // has the controlled ID, and it carries the hidden attribute. toBeHidden
  // alone also passes when nothing matches.
  const bodyInRegion = moderation.locator(`[id="${bodyId}"]`)
  const expectClosedBody = async () => {
    await expect(bodyInRegion).toHaveCount(1)
    await expect(bodyInRegion).toHaveAttribute('hidden', '')
    await expect(body).toBeHidden()
  }
  await expectClosedBody()
  await expect(moderation.getByRole('button', { name: 'Resolve', exact: true })).toHaveCount(0)
  await expect(moderation.getByRole('form', { name: 'Add a link' })).toHaveCount(0)
  // A click and the Enter and Space keys each open and close it.
  await toggle.click()
  await expect(toggle).toHaveAttribute('aria-expanded', 'true')
  await expect(body).toBeVisible()
  await expect(moderation.getByRole('button', { name: 'Resolve', exact: true })).toBeVisible()
  await toggle.click()
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')
  await expectClosedBody()
  await toggle.focus()
  const keys = [
    ['Enter', 'true'],
    ['Enter', 'false'],
    ['Space', 'true'],
    ['Space', 'false'],
  ] as const
  for (const [key, expanded] of keys) {
    await page.keyboard.press(key)
    await expect(toggle).toHaveAttribute('aria-expanded', expanded)
    if (expanded === 'true') await expect(body).toBeVisible()
    else await expectClosedBody()
  }
  await toggle.click()
  await moderation.getByLabel('Link type').selectOption('decision')
  await moderation.getByLabel('ID').fill('DEC-170')
  // A collapse keeps the link type and the unsent ID.
  await toggle.click()
  await expectClosedBody()
  await toggle.click()
  await expect(moderation.getByLabel('Link type')).toHaveValue('decision')
  await expect(moderation.getByLabel('ID')).toHaveValue('DEC-170')
  await moderation.getByRole('button', { name: 'Add link' }).click()
  await expect(links.getByRole('link', { name: 'DEC-170' })).toHaveAttribute('href', '/w/demo/decisions/DEC-170')
  await moderation.getByRole('switch', { name: 'Only people can post' }).click()
  await expect(page.getByText('People only')).toBeVisible()
  await moderation.getByRole('button', { name: 'Archive' }).click()
  await expect(page.getByText('This thread is archived. Reopen it to add comments.')).toBeVisible()
  await expect(moderation.getByRole('button', { name: 'Create Task' })).toHaveCount(0)
  await expect(moderation.getByRole('form', { name: 'Add a link' })).toHaveCount(0)
  // Any state can change to any other: an archived thread can also be resolved.
  await expect(moderation.getByRole('button', { name: 'Resolve', exact: true })).toBeEnabled()
  await moderation.getByRole('button', { name: 'Reopen' }).click()
  await expect(page.getByRole('form', { name: 'Add a comment' })).toBeVisible()
  expect(forumRequests(server, 'PATCH', '/threads/t1').map((request) => request.body)).toEqual([
    { humans_only: true },
    { state: 'archived' },
    { state: 'open' },
  ])
  // A lost answer leaves the edit unknown: the thread is read again (write
  // then fail: reconcile other ambiguous edits by GET first).
  // The control stays locked until that read settles and then shows the
  // state it returns: here the change was stored, so Reopen shows.
  // A failed read keeps it locked with Refresh.
  const reread = deferred()
  let lost = false
  let rereadFails = true
  server.reply = async (request) => {
    if (request.method === 'PATCH') {
      lost = true
      server.threads[0].state = 'resolved'
      return { abort: true }
    }
    if (lost && request.method === 'GET' && request.path === `${forum}/threads/t1`) {
      await reread.gate
      if (rereadFails) return { status: 500, json: { error: 'internal_error' } }
    }
    return undefined
  }
  const reads = forumRequests(server, 'GET', '/threads/t1').length
  await moderation.getByRole('button', { name: 'Resolve', exact: true }).click()
  await expect(
    moderation.getByText('The server did not confirm the change. Refresh before you try again.'),
  ).toBeVisible()
  await expect.poll(() => forumRequests(server, 'GET', '/threads/t1').length).toBeGreaterThan(reads)
  await expect(moderation.getByRole('button', { name: 'Resolve', exact: true })).toBeDisabled()
  // While the act is locked, the panel stays open and cannot collapse.
  await expect(toggle).toHaveAttribute('aria-expanded', 'true')
  await expect(toggle).toBeDisabled()
  await page.waitForTimeout(300)
  await expect(moderation.getByRole('button', { name: 'Resolve', exact: true })).toBeDisabled()
  reread.release()
  await expect(moderation.getByRole('button', { name: 'Refresh', exact: true })).toBeVisible()
  await expect(toggle).toHaveAttribute('aria-expanded', 'true')
  await expect(toggle).toBeDisabled()
  await page.waitForTimeout(300)
  await expect(moderation.getByRole('button', { name: 'Resolve', exact: true })).toBeDisabled()
  rereadFails = false
  await moderation.getByRole('button', { name: 'Refresh', exact: true }).click()
  await expect(moderation.getByRole('button', { name: 'Reopen' })).toBeEnabled()
  expect(forumRequests(server, 'PATCH', '/threads/t1')).toHaveLength(4)
  // A notice that arrives while the re-read is out reads the thread once more
  // after it; the lock waits for that read instead of reporting a failure.
  await expect.poll(() => changes.open()).toBeGreaterThan(0)
  await changes.ready()
  await page.waitForTimeout(300)
  // The notice's follow-up read is still out when the lock opens: a read
  // since the lost answer has succeeded, so the follow-up does not hold it.
  const second = deferred()
  const followUp = deferred()
  let secondLost = false
  let detailReads = 0
  server.reply = async (request) => {
    if (request.method === 'PATCH') {
      secondLost = true
      server.threads[0].state = 'open'
      return { abort: true }
    }
    if (secondLost && request.method === 'GET' && request.path === `${forum}/threads/t1`) {
      detailReads += 1
      if (detailReads === 1) await second.gate
      else if (detailReads === 2) await followUp.gate
    }
    return undefined
  }
  await moderation.getByRole('button', { name: 'Reopen' }).click()
  await expect.poll(() => detailReads).toBe(1)
  await changes.activity()
  await page.waitForTimeout(300)
  second.release()
  await expect.poll(() => detailReads).toBe(2)
  await expect(moderation.getByRole('button', { name: 'Resolve', exact: true })).toBeEnabled()
  await expect(moderation.getByRole('button', { name: 'Refresh', exact: true })).toHaveCount(0)
  followUp.release()
  expect(forumRequests(server, 'PATCH', '/threads/t1')).toHaveLength(5)
  // A lost answer, then another thread and back while every new read of the
  // thread fails: the act stays locked with Refresh until a read succeeds
  // (Thread detail state: lock that act; write then fail).
  server.reply = undefined
  server.threads.push(thread('t2'))
  await changes.activity()
  await expect(page.getByRole('link', { name: /Thread t2/ })).toBeVisible()
  let awayLost = false
  let awayFails = true
  server.reply = (request) => {
    if (request.method === 'PATCH') {
      awayLost = true
      server.threads[0].state = 'resolved'
      return { abort: true }
    }
    if (awayLost && awayFails && request.method === 'GET' && request.path === `${forum}/threads/t1`) {
      return { status: 500, json: { error: 'internal_error' } }
    }
    return undefined
  }
  await moderation.getByRole('button', { name: 'Resolve', exact: true }).click()
  await expect(moderation.getByRole('button', { name: 'Refresh', exact: true })).toBeVisible()
  await page.getByRole('link', { name: /Thread t2/ }).click()
  await expect(page.getByRole('heading', { name: 'Thread t2' })).toBeVisible()
  // The other thread's panel starts collapsed.
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')
  await expect(toggle).toBeEnabled()
  await page.getByRole('link', { name: /Thread t1/ }).click()
  await expect(page.getByRole('heading', { name: 'Thread t1' })).toBeVisible()
  await page.waitForTimeout(300)
  // Back on the thread, the lock opens the panel with no click.
  await expect(toggle).toHaveAttribute('aria-expanded', 'true')
  await expect(toggle).toBeDisabled()
  await expect(moderation.getByRole('button', { name: 'Resolve', exact: true })).toBeDisabled()
  await expect(moderation.getByRole('button', { name: 'Refresh', exact: true })).toBeVisible()
  awayFails = false
  await moderation.getByRole('button', { name: 'Refresh', exact: true }).click()
  // With the lock gone, the choice of this visit applies again: collapsed.
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')
  await expect(toggle).toBeEnabled()
  await toggle.click()
  await expect(moderation.getByRole('button', { name: 'Reopen' })).toBeEnabled()
  expect(forumRequests(server, 'PATCH', '/threads/t1')).toHaveLength(6)
  // A definite refusal shows where the act was taken with no other click:
  // the panel stays open and its button stays disabled while it shows.
  server.reply = (request) =>
    request.method === 'PATCH' ? { status: 409, json: { error: 'thread_archived' } } : undefined
  await moderation.getByRole('button', { name: 'Reopen' }).click()
  await expect(moderation.getByRole('alert')).toHaveText('This thread is archived. Reopen it first.')
  await expect(toggle).toHaveAttribute('aria-expanded', 'true')
  await expect(toggle).toBeDisabled()
  await page.waitForTimeout(300)
  await expect(moderation.getByRole('alert')).toHaveText('This thread is archived. Reopen it first.')
  await expect(toggle).toBeDisabled()
  expect(forumRequests(server, 'PATCH', '/threads/t1')).toHaveLength(7)

  // One row for each link target (component-forum invariants 5 and 12). Each
  // case opens the thread again with its own stored links.
  const row = (ref: string) => links.getByRole('listitem').filter({ hasText: ref })
  const remove = (ref: string, kind = 'task') =>
    links.getByRole('button', { name: `Remove ${kind} link ${ref}`, exact: true })
  const deletes = () =>
    forumRequests(server, 'DELETE', /\/links\//).map((request) => request.path.slice(request.path.lastIndexOf('/') + 1))
  const threadReads = () => forumRequests(server, 'GET', '/threads/t1').length
  const listReads = () => forumRequests(server, 'GET', '/threads').length
  const rows = async () =>
    (await links.getByRole('listitem').allInnerTexts()).map((text) => text.replace(/\s+/g, ' ').trim())
  // Every read that opening the page causes has been answered and applied
  // before a case starts. The server holds the opening read mark while the
  // reads of the open change stream settle. Then it answers the mark, and only
  // the reads that follow the mark can bring the title of the case.
  let cases = 0
  const settled = () =>
    withQueryClient(
      page,
      (client) =>
        client
          .getQueryCache()
          .getAll()
          .filter((query) => query.queryKey[0] === 'forum')
          .every((query) => (query.state as { fetchStatus?: string }).fetchStatus === 'idle'),
      null,
    )
  const openWith = async (stored: ForumLink[], expected: string[]) => {
    server.reply = undefined
    server.requests = []
    server.threads[0].state = 'open'
    server.threads[0].links = stored
    server.threads[0].title = 'Thread t1'
    const mark = deferred()
    server.reply = async (request) => {
      if (request.method === 'POST' && request.path === `${forum}/threads/t1/read`) await mark.gate
      return undefined
    }
    await page.goto('/w/demo/forum/t1')
    await expect.poll(rows).toEqual(expected)
    await expect.poll(() => forumRequests(server, 'POST', '/threads/t1/read').length).toBe(1)
    await expect.poll(() => changes.open()).toBeGreaterThan(0)
    const title = `Thread t1 in case ${++cases}`
    server.threads[0].title = `${title}, opening`
    await changes.ready()
    await expect(page.getByRole('heading', { name: server.threads[0].title, exact: true })).toBeVisible()
    await expect.poll(settled).toBe(true)
    server.threads[0].title = title
    mark.release()
    await expect(page.getByRole('heading', { name: title, exact: true })).toBeVisible()
    await expect.poll(settled).toBe(true)
    server.reply = undefined
  }
  const file = 'conveyor:web/a.ts'

  await test.step('links of one target share a row at the first one, with each label once', async () => {
    await openWith(
      [
        link('a1', 'task', 'T-1'),
        link('b1', 'repo_path', file),
        link('a2', 'task', 'T-1', 'origin'),
        link('c1', 'requirement', 'T-1'),
        link('d1', 'task', 'T-2', 'origin'),
        link('d2', 'task', 'T-2', 'graduated_task'),
        link('d3', 'task', 'T-2', 'graduated_task'),
        link('e1', 'decision', 'DEC-1'),
      ],
      ['Task T-1 Origin', `File ${file}`, 'Requirement T-1', 'Task T-2 Origin Created task', 'Decision DEC-1'],
    )
    await expect(row('T-1').getByRole('link', { name: 'T-1' }).first()).toHaveAttribute('href', '/w/demo/tasks/T-1')
    await expect(row('Requirement').getByRole('link', { name: 'T-1' })).toHaveAttribute(
      'href',
      '/w/demo/requirements?requirement=T-1',
    )
    // One link sends one DELETE, and the focus goes to the heading after the
    // last remove control.
    await remove('DEC-1', 'decision').click()
    await expect(row('DEC-1')).toHaveCount(0)
    expect(deletes()).toEqual(['e1'])
    await expect(links.getByRole('heading', { name: 'Links' })).toBeFocused()
    // The same reference of another kind stays.
    const reads = [threadReads(), listReads()]
    await expect(remove('T-1', 'requirement')).toBeVisible()
    await remove('T-1').click()
    await expect.poll(rows).toEqual([`File ${file}`, 'Requirement T-1', 'Task T-2 Origin Created task'])
    expect(deletes()).toEqual(['e1', 'a1', 'a2'])
    await expect(remove(file, 'file')).toBeFocused()
    await expect.poll(() => threadReads() > reads[0] && listReads() > reads[1]).toBe(true)
    await remove('T-2').click()
    await expect.poll(rows).toEqual([`File ${file}`, 'Requirement T-1'])
    expect(deletes()).toEqual(['e1', 'a1', 'a2', 'd1', 'd2', 'd3'])
  })

  await test.step('a refused second removal keeps the rest of the row, and a new click sends only that', async () => {
    await openWith(
      [
        link('a1', 'task', 'T-1', 'origin'),
        link('a2', 'task', 'T-1', 'graduated_task'),
        link('b1', 'decision', 'DEC-1'),
      ],
      ['Task T-1 Origin Created task', 'Decision DEC-1'],
    )
    const second = deferred()
    const stale = deferred()
    let staleSent = false
    server.reply = async (request) => {
      if (request.method === 'DELETE' && request.path.endsWith('/a2')) {
        await second.gate
        return { status: 503, json: { error: 'store_unavailable', message: 'The store did not answer.' } }
      }
      // A read that the server answered before the first removal, and that
      // arrives after it.
      if (!staleSent && request.method === 'GET' && request.path === `${forum}/threads/t1`) {
        staleSent = true
        const old = forumAnswer(server, request)
        await stale.gate
        return old as Reply
      }
      return undefined
    }
    server.threads[0].title = 'The held answer'
    await changes.activity()
    await expect.poll(() => staleSent).toBe(true)
    server.threads[0].title = 'A later answer'
    await remove('T-1').click()
    await expect.poll(rows).toEqual(['Task T-1 Created task', 'Decision DEC-1'])
    stale.release()
    // The title shows that the page applied the held answer, and the second
    // removal is still out.
    await expect(page.getByRole('heading', { name: 'The held answer', exact: true })).toBeVisible()
    expect(await rows()).toEqual(['Task T-1 Created task', 'Decision DEC-1'])
    await expect(remove('T-1')).toHaveAttribute('aria-busy', 'true')
    await expect(remove('T-1')).toHaveAttribute('aria-disabled', 'true')
    await expect(remove('T-1')).toBeFocused()
    await page.keyboard.press('Enter')
    await remove('T-1').click({ force: true })
    const reads = [threadReads(), listReads()]
    second.release()
    await expect(row('T-1').getByRole('alert')).toHaveText('The store did not answer.')
    await expect.poll(() => threadReads() > reads[0] && listReads() > reads[1]).toBe(true)
    await expect(remove('T-1')).toHaveAttribute('aria-busy', 'false')
    await expect(remove('T-1')).toBeFocused()
    expect(deletes()).toEqual(['a1', 'a2'])
    server.reply = undefined
    await page.keyboard.press('Enter')
    await expect.poll(rows).toEqual(['Decision DEC-1'])
    expect(deletes()).toEqual(['a1', 'a2', 'a2'])
    await expect(links.getByRole('alert')).toHaveCount(0)
  })

  await test.step('a lost answer stops the act, and the row stays busy until both reads succeed', async () => {
    await openWith(
      [link('a1', 'task', 'T-1'), link('a2', 'task', 'T-1', 'origin'), link('a3', 'task', 'T-1', 'graduated_task')],
      ['Task T-1 Origin Created task'],
    )
    let lost = false
    let readsFail = true
    server.reply = (request) => {
      if (request.method === 'DELETE' && request.path.endsWith('/a2')) {
        lost = true
        server.threads[0].links = server.threads[0].links.filter((item) => item.id !== 'a2')
        return { abort: true }
      }
      if (lost && readsFail && request.method === 'GET' && request.path === `${forum}/threads`)
        return { status: 500, json: { error: 'internal_error', message: 'The list is not available.' } }
      return undefined
    }
    await remove('T-1').click()
    await expect(row('T-1').getByRole('alert')).toContainText('The server did not confirm the change.')
    await expect(row('T-1').getByRole('alert')).toContainText('The list is not available.')
    await expect(remove('T-1')).toHaveAttribute('aria-busy', 'true')
    await remove('T-1').click({ force: true })
    // Another thread and back: the row is still locked, and Refresh is there.
    await page.getByRole('link', { name: /Thread t2/ }).click()
    await expect(page.getByRole('heading', { name: 'Thread t2' })).toBeVisible()
    await page.getByRole('link', { name: /Thread t1/ }).click()
    await expect(remove('T-1')).toHaveAttribute('aria-busy', 'true')
    readsFail = false
    await links.getByRole('button', { name: 'Refresh' }).click()
    await expect(remove('T-1')).toHaveAttribute('aria-busy', 'false')
    await expect.poll(rows).toEqual(['Task T-1 Created task'])
    expect(deletes()).toEqual(['a1', 'a2'])
  })

  await test.step('a notice between two removals keeps the act to the links the person saw', async () => {
    await openWith(
      [link('a1', 'task', 'T-1'), link('a2', 'task', 'T-1', 'origin'), link('a3', 'task', 'T-1', 'graduated_task')],
      ['Task T-1 Origin Created task'],
    )
    const held = deferred()
    server.reply = async (request) => {
      if (request.method === 'DELETE' && request.path.endsWith('/a1')) await held.gate
      return undefined
    }
    await remove('T-1').click()
    await expect.poll(deletes).toEqual(['a1'])
    // Someone else removes the second link and adds a new one.
    server.threads[0].links = [
      link('a1', 'task', 'T-1'),
      link('a3', 'task', 'T-1', 'graduated_task'),
      link('a4', 'task', 'T-1'),
    ]
    const reads = threadReads()
    await changes.activity()
    await expect.poll(threadReads).toBeGreaterThan(reads)
    await expect.poll(rows).toEqual(['Task T-1 Created task'])
    await expect(remove('T-1')).toHaveAttribute('aria-busy', 'true')
    held.release()
    await expect.poll(rows).toEqual(['Task T-1'])
    await expect(remove('T-1')).toHaveAttribute('aria-busy', 'false')
    expect(deletes()).toEqual(['a1', 'a3'])
    expect(server.threads[0].links.map((item) => item.id)).toEqual(['a4'])
  })

  await test.step('a refusal stays on the page after a notice took its row, and the focus is not taken back', async () => {
    await openWith([link('a1', 'task', 'T-1'), link('a2', 'task', 'T-1', 'origin')], ['Task T-1 Origin'])
    const held = deferred()
    server.reply = async (request) => {
      if (request.method === 'DELETE') await held.gate
      return undefined
    }
    await remove('T-1').click()
    await expect.poll(deletes).toEqual(['a1'])
    const box = page.getByRole('form', { name: 'Add a comment' }).getByRole('combobox')
    await box.focus()
    server.threads[0].links = []
    await changes.activity()
    await expect(links.getByText('No links yet.')).toBeVisible()
    held.release()
    await expect(links.getByRole('alert')).toHaveText('No such link on this thread.')
    await expect(links.getByText('T-1')).toBeVisible()
    await expect(box).toBeFocused()
    expect(deletes()).toEqual(['a1'])
  })

  await test.step('the act stops when the caller may no longer moderate', async () => {
    await openWith([link('a1', 'task', 'T-1'), link('a2', 'task', 'T-1', 'origin')], ['Task T-1 Origin'])
    const held = deferred()
    // Only a read after the change of access is refused. A late read from the
    // opening of the page must not use up the refusal.
    let refuse = false
    server.reply = async (request) => {
      if (request.method === 'DELETE') await held.gate
      if (refuse && request.method === 'GET' && request.path === `${forum}/threads/t1`) {
        refuse = false
        return { status: 404, json: { error: 'workspace_not_found' } }
      }
      return undefined
    }
    await remove('T-1').click()
    await expect.poll(deletes).toEqual(['a1'])
    server.identity.capabilities = executorCaps
    refuse = true
    await changes.activity()
    await expect(remove('T-1')).toHaveCount(0)
    // The page reads the thread and the list again only after the whole act
    // has ended, so a second DELETE is on record by then.
    const reads = [threadReads(), listReads()]
    held.release()
    await expect.poll(() => threadReads() > reads[0] && listReads() > reads[1]).toBe(true)
    await expect.poll(rows).toEqual(['Task T-1 Origin'])
    expect(deletes()).toEqual(['a1'])
    expect(server.threads[0].links.map((item) => item.id)).toEqual(['a2'])
  })
  server.reply = undefined
})

// Event orders for drafts (plan "Composer state" and "Thread detail state").
// Each row starts a fresh page, holds one send, does what the person does
// next, and then lets the held answer arrive.
test('each draft keeps its own text and send lock in every order of sends, switches, and answers', async ({ page }) => {
  // One table of event orders in one test (plan "Done criteria"): each row
  // opens a fresh page, so the table runs close to the default 30 seconds on
  // CI (18 s at 23020f62).
  test.setTimeout(90_000)
  await installQueryClientProbe(page)
  const server = await mockServer(page)
  const changes = await controlWorkspaceChanges(page)
  const tree = page.getByRole('list', { name: 'Comment tree' })
  const replyBox = (id: string) => tree.locator(`#comment-${id}`).getByRole('form', { name: 'Reply' })
  const rootBox = page.getByRole('form', { name: 'Add a comment' })
  const openReply = (id: string) => tree.locator(`#comment-${id}`).getByRole('button', { name: 'Reply' }).click()
  const posts = () => forumRequests(server, 'POST', '/threads/t1/comments').map((request) => request.body)
  type Extra = (request: Recorded) => Reply | undefined | Promise<Reply | undefined>
  type Context = { release: (reply?: Reply) => void; also: (reply: Extra) => void; releaseMark: () => void }
  // holdMark holds the read mark from opening the thread until the row
  // releases it.
  type Row = { name: string; holdMark?: boolean; run: (context: Context) => Promise<void> }
  const rows: Row[] = [
    {
      name: 'reply to A is out; the person moves to B and types; A succeeds',
      run: async ({ release }) => {
        await openReply('a')
        await replyBox('a').getByRole('combobox').fill('Answer for A')
        await replyBox('a').getByRole('button', { name: 'Post reply' }).click()
        await openReply('b')
        await replyBox('b').getByRole('combobox').fill('Draft for B')
        release()
        await expect(page.getByRole('status').filter({ hasText: 'Your comment is posted.' })).toBeVisible()
        await expect(replyBox('b').getByRole('combobox')).toHaveValue('Draft for B')
        expect(posts()).toEqual([{ body: 'Answer for A', parent_comment_id: 'a' }])
      },
    },
    {
      name: 'reply to A is out; the person moves to B, comes back to A, and cannot edit or resend; A succeeds',
      run: async ({ release }) => {
        await openReply('a')
        await replyBox('a').getByRole('combobox').fill('Answer for A')
        await replyBox('a').getByRole('button', { name: 'Post reply' }).click()
        await openReply('b')
        await openReply('a')
        await expect(replyBox('a').getByRole('combobox')).toHaveValue('Answer for A')
        await expect(replyBox('a').getByRole('combobox')).toHaveAttribute('readonly', '')
        await expect(replyBox('a').getByRole('button', { name: 'Posting…' })).toBeDisabled()
        await replyBox('a').getByRole('button', { name: 'Posting…' }).click({ force: true })
        release()
        await expect(replyBox('a')).toHaveCount(0)
        await openReply('a')
        await expect(replyBox('a').getByRole('combobox')).toHaveValue('')
        expect(posts()).toEqual([{ body: 'Answer for A', parent_comment_id: 'a' }])
      },
    },
    {
      name: 'root comment is out; Reply hides the root box and Cancel brings it back still locked; it succeeds once',
      run: async ({ release }) => {
        await rootBox.getByRole('combobox').fill('Root text')
        await rootBox.getByRole('button', { name: 'Post comment' }).click()
        await openReply('a')
        await expect(rootBox).toHaveCount(0)
        await replyBox('a').getByRole('button', { name: 'Cancel' }).click()
        await expect(rootBox.getByRole('combobox')).toHaveValue('Root text')
        await expect(rootBox.getByRole('button', { name: 'Posting…' })).toBeDisabled()
        await rootBox.getByRole('combobox').press('Enter')
        await rootBox.getByRole('button', { name: 'Posting…' }).click({ force: true })
        release()
        await expect(rootBox.getByRole('combobox')).toHaveValue('')
        expect(posts()).toEqual([{ body: 'Root text' }])
      },
    },
    {
      name: 'root comment is out; the person opens a reply and types; the root succeeds',
      run: async ({ release }) => {
        await rootBox.getByRole('combobox').fill('Root text')
        await rootBox.getByRole('button', { name: 'Post comment' }).click()
        await openReply('b')
        await replyBox('b').getByRole('combobox').fill('Draft for B')
        release()
        await expect(page.getByRole('status').filter({ hasText: 'Your comment is posted.' })).toBeVisible()
        await expect(replyBox('b').getByRole('combobox')).toHaveValue('Draft for B')
      },
    },
    {
      name: 'reply to A is out; a notice reads the thread again first; A succeeds',
      run: async ({ release }) => {
        await openReply('a')
        await replyBox('a').getByRole('combobox').fill('Answer for A')
        await replyBox('a').getByRole('button', { name: 'Post reply' }).click()
        server.threads[0].comments.push(comment('n', 't1', null, { body: 'Someone else' }))
        await changes.activity()
        await expect(tree.locator('#comment-n')).toBeVisible()
        await expect(replyBox('a').getByRole('combobox')).toHaveValue('Answer for A')
        release()
        await expect(replyBox('a')).toHaveCount(0)
      },
    },
    {
      name: 'reply to A is out; the person moves to B and back; A is refused',
      run: async ({ release }) => {
        await openReply('a')
        await replyBox('a').getByRole('combobox').fill('Answer for A')
        await replyBox('a').getByRole('button', { name: 'Post reply' }).click()
        await openReply('b')
        await openReply('a')
        release({ status: 409, json: { error: 'thread_archived' } })
        await expect(replyBox('a').getByRole('alert')).toHaveText('This thread is archived. Reopen it first.')
        await expect(replyBox('a').getByRole('combobox')).toHaveValue('Answer for A')
        await expect(replyBox('a').getByRole('combobox')).not.toHaveAttribute('readonly', '')
      },
    },
    {
      name: 'reply to A is out; the person moves to B and types; A is refused; back at A its text and reason show, and Cancel discards them',
      run: async ({ release }) => {
        await openReply('a')
        await replyBox('a').getByRole('combobox').fill('Answer for A')
        await replyBox('a').getByRole('button', { name: 'Post reply' }).click()
        await openReply('b')
        await replyBox('b').getByRole('combobox').fill('Draft for B')
        release({ status: 422, json: { error: 'validation_failed', message: 'Check the comment.' } })
        await expect.poll(() => forumRequests(server, 'POST', '/threads/t1/comments').length).toBe(1)
        await page.waitForTimeout(200)
        await expect(replyBox('b').getByRole('combobox')).toHaveValue('Draft for B')
        await openReply('a')
        await expect(replyBox('a').getByRole('combobox')).toHaveValue('Answer for A')
        await expect(replyBox('a').getByRole('alert')).toHaveText('Check the comment.')
        await replyBox('a').getByRole('button', { name: 'Cancel' }).click()
        await openReply('a')
        await expect(replyBox('a').getByRole('combobox')).toHaveValue('')
      },
    },
    {
      name: 'reply to A is refused because the thread was archived with no notice; the thread is read again and the draft returns when it reopens',
      run: async ({ release }) => {
        await openReply('a')
        await replyBox('a').getByRole('combobox').fill('Answer for A')
        await replyBox('a').getByRole('button', { name: 'Post reply' }).click()
        server.threads[0].state = 'archived'
        const reads = forumRequests(server, 'GET', '/threads/t1').length
        release({ status: 409, json: { error: 'thread_archived' } })
        await expect.poll(() => forumRequests(server, 'GET', '/threads/t1').length).toBeGreaterThan(reads)
        await expect(page.getByText('This thread is archived. Reopen it to add comments.')).toBeVisible()
        await expect(replyBox('a')).toHaveCount(0)
        server.threads[0].state = 'open'
        await changes.activity()
        await expect(replyBox('a').getByRole('combobox')).toHaveValue('Answer for A')
        await expect(replyBox('a').getByRole('alert')).toHaveText('This thread is archived. Reopen it first.')
      },
    },
    {
      name: 'root comment answer is lost; the thread is read again before any new send and the draft stays',
      run: async ({ release, also }) => {
        await rootBox.getByRole('combobox').fill('Root text')
        await rootBox.getByRole('button', { name: 'Post comment' }).click()
        const reads = forumRequests(server, 'GET', '/threads/t1').length
        // The send stays locked while the read is out and while it has
        // failed; Refresh in the box reads again.
        const reread = deferred()
        let rereadFails = true
        also((request) =>
          request.method === 'GET' && request.path === `${forum}/threads/t1`
            ? reread.gate.then(() => (rereadFails ? { status: 500, json: { error: 'internal_error' } } : undefined))
            : undefined,
        )
        release({ abort: true })
        await expect.poll(() => forumRequests(server, 'GET', '/threads/t1').length).toBeGreaterThan(reads)
        await expect(rootBox.getByRole('button', { name: 'Posting…' })).toBeDisabled()
        await page.waitForTimeout(300)
        await expect(rootBox.getByRole('button', { name: 'Posting…' })).toBeDisabled()
        reread.release()
        await expect(rootBox.getByRole('button', { name: 'Refresh', exact: true })).toBeVisible()
        await expect(rootBox.getByRole('button', { name: 'Post comment' })).toBeDisabled()
        await expect(rootBox.getByRole('combobox')).toHaveValue('Root text')
        rereadFails = false
        await rootBox.getByRole('button', { name: 'Refresh', exact: true }).click()
        await expect(rootBox.getByRole('button', { name: 'Post comment' })).toBeEnabled()
        await expect(rootBox.getByRole('combobox')).toHaveValue('Root text')
        await expect(rootBox.getByRole('alert')).toHaveText(
          'The server did not confirm the change. Refresh before you try again.',
        )
        expect(posts()).toEqual([{ body: 'Root text' }])
      },
    },
    {
      name: 'root comment answer is lost; a subscription change writes the thread while its read is out; only a server read of the thread unlocks',
      holdMark: true,
      run: async ({ release, also, releaseMark }) => {
        // The refresh that `ready` schedules, the read mark from opening the
        // thread, and the reads they start all settle first, so the first
        // held read is the recovery read. The refresh runs from a page timer
        // of 250 ms (workspaceChangeRefreshDelayMs); a later page timer with a
        // longer delay runs after it. The read mark is held until then, so
        // the thread read its answer starts is the only one sent after the
        // release.
        const settled = () =>
          expect
            .poll(() =>
              withQueryClient(page, (client) => (client as unknown as { isFetching(): number }).isFetching(), null),
            )
            .toBe(0)
        await expect.poll(() => forumRequests(server, 'POST', '/threads/t1/read').length).toBe(1)
        await page.evaluate(() => new Promise((resolve) => window.setTimeout(resolve, 400)))
        await settled()
        const beforeMark = server.requests.length
        releaseMark()
        await expect
          .poll(() =>
            server.requests
              .slice(beforeMark)
              .some((request) => request.method === 'GET' && request.path === `${forum}/threads/t1`),
          )
          .toBe(true)
        await settled()
        await rootBox.getByRole('combobox').fill('Root text')
        await rootBox.getByRole('button', { name: 'Post comment' }).click()
        // Both recovery reads are held. A confirmed subscription change then
        // writes the cached thread and starts its own thread read, which is
        // held and then refused. No stream notice comes.
        const recoveryRead = deferred()
        const replacement = deferred()
        const listRead = deferred()
        let detailReads = 0
        let listHeld = false
        let refuseReplacement = true
        also(async (request) => {
          if (request.method === 'GET' && request.path === `${forum}/threads/t1`) {
            detailReads += 1
            if (detailReads === 1) await recoveryRead.gate
            if (detailReads >= 2 && refuseReplacement) {
              await replacement.gate
              return { status: 404, json: { error: 'not_found', message: 'The Forum record was not found.' } }
            }
          }
          if (request.method === 'GET' && request.path === `${forum}/threads` && !listHeld) {
            listHeld = true
            await listRead.gate
          }
          return undefined
        })
        release({ abort: true })
        await expect.poll(() => detailReads).toBe(1)
        await expect.poll(() => listHeld).toBe(true)
        await page.getByRole('button', { name: 'Subscribe', exact: true }).click()
        await expect.poll(() => forumRequests(server, 'PUT', '/threads/t1/subscription').length).toBe(1)
        await expect.poll(() => detailReads).toBeGreaterThanOrEqual(2)
        listRead.release()
        await page.waitForTimeout(300)
        await expect(rootBox.getByRole('button', { name: 'Posting…' })).toBeDisabled()
        replacement.release()
        await expect(rootBox.getByRole('button', { name: 'Refresh', exact: true })).toBeVisible()
        await expect(rootBox.getByRole('alert')).toContainText('The Forum record was not found.')
        await expect(rootBox.getByRole('button', { name: 'Post comment' })).toBeDisabled()
        await expect(rootBox.getByRole('combobox')).toHaveValue('Root text')
        refuseReplacement = false
        await rootBox.getByRole('button', { name: 'Refresh', exact: true }).click()
        await expect(rootBox.getByRole('button', { name: 'Post comment' })).toBeEnabled()
        expect(posts()).toEqual([{ body: 'Root text' }])
        recoveryRead.release()
      },
    },
    {
      name: 'root comment is out; a read is refused and access returns; the root answer arrives with no second send',
      run: async ({ release, also }) => {
        await rootBox.getByRole('combobox').fill('Root text')
        await rootBox.getByRole('button', { name: 'Post comment' }).click()
        let refusedOnce = false
        also((request) => {
          if (refusedOnce || request.method !== 'GET' || request.path !== `${forum}/threads/t1`) return undefined
          refusedOnce = true
          return { status: 404, json: { error: 'workspace_not_found' } }
        })
        await changes.activity()
        await expect.poll(() => refusedOnce).toBe(true)
        await expect(page.getByRole('region', { name: 'Moderation' })).toBeVisible()
        release()
        await expect(rootBox.getByRole('combobox')).toHaveValue('')
        expect(posts()).toEqual([{ body: 'Root text' }])
      },
    },
    {
      name: 'root comment answer is lost and its read fails; another thread and back, with every new read failing, keeps the lock until a read succeeds',
      run: async ({ release, also }) => {
        server.threads.push(thread('t2'))
        await changes.activity()
        await expect(page.getByRole('link', { name: /Thread t2/ })).toBeVisible()
        let readsFail = true
        also((request) =>
          readsFail && request.method === 'GET' && request.path === `${forum}/threads/t1`
            ? { status: 500, json: { error: 'internal_error' } }
            : undefined,
        )
        await rootBox.getByRole('combobox').fill('Root text')
        await rootBox.getByRole('button', { name: 'Post comment' }).click()
        release({ abort: true })
        await expect(rootBox.getByRole('button', { name: 'Refresh', exact: true })).toBeVisible()
        await page.getByRole('link', { name: /Thread t2/ }).click()
        await expect(page.getByRole('heading', { name: 'Thread t2' })).toBeVisible()
        await page.getByRole('link', { name: /Thread t1/ }).click()
        await expect(page.getByRole('heading', { name: 'Thread t1' })).toBeVisible()
        await page.waitForTimeout(300)
        await expect(rootBox.getByRole('button', { name: 'Refresh', exact: true })).toBeVisible()
        await expect(rootBox.getByRole('button', { name: 'Post comment' })).toBeDisabled()
        readsFail = false
        await rootBox.getByRole('button', { name: 'Refresh', exact: true }).click()
        await expect(rootBox.getByRole('button', { name: 'Post comment' })).toBeEnabled()
        expect(posts()).toEqual([{ body: 'Root text' }])
      },
    },
  ]
  for (const row of rows) {
    await test.step(row.name, async () => {
      server.requests = []
      const mark = deferred()
      const markHeld = async (request: Recorded) => {
        if (row.holdMark && request.method === 'POST' && request.path === `${forum}/threads/t1/read`) {
          await mark.gate
        }
      }
      server.reply = async (request) => {
        await markHeld(request)
        return undefined
      }
      server.threads = [
        thread('t1', { comment_count: 2, comments: [comment('a', 't1', null), comment('b', 't1', null)] }),
      ]
      await page.goto('/w/demo/forum/t1')
      await expect.poll(() => changes.open()).toBeGreaterThan(0)
      await changes.ready()
      await expect(tree.locator('#comment-b')).toBeVisible()
      const hold = deferred()
      let answer: Reply | undefined
      let extra: Extra | undefined
      server.reply = async (request) => {
        if (request.method === 'POST' && request.path.endsWith('/comments')) {
          await hold.gate
          return answer
        }
        await markHeld(request)
        return extra?.(request)
      }
      await row.run({
        release: (reply) => {
          answer = reply
          hold.release()
        },
        also: (reply) => {
          extra = reply
        },
        releaseMark: () => mark.release(),
      })
    })
  }
})

// Event orders for the subscription label (plan "Subscription state";
// req-forum AC-6.4). Reads sent before a change completes never count.
test('the subscription label follows only reads sent after the last confirmed change, in every order', async ({
  page,
}) => {
  // One table of event orders in one test (plan "Done criteria"): each row
  // opens a fresh page, so the table runs past the default 30 seconds on CI.
  test.setTimeout(90_000)
  await installQueryClientProbe(page)
  const server = await mockServer(page)
  const changes = await controlWorkspaceChanges(page)
  const label = (name: 'Subscribe' | 'Unsubscribe') => page.getByRole('button', { name, exact: true })
  const gates = {
    put: undefined as ReturnType<typeof deferred> | undefined,
    detail: undefined as ReturnType<typeof deferred> | undefined,
    check: undefined as ReturnType<typeof deferred> | undefined,
  }
  const heldDetail = { started: false }
  const install = () => {
    server.reply = async (request) => {
      if (request.method === 'PUT' && gates.put) {
        await gates.put.gate
        return forumAnswer(server, request)
      }
      if (
        request.method === 'GET' &&
        request.path === `${forum}/threads/t1` &&
        request.search.get('offset') === '0' &&
        gates.detail &&
        !heldDetail.started
      ) {
        heldDetail.started = true
        const snapshot = forumAnswer(server, request)
        await gates.detail.gate
        return snapshot
      }
      if (request.method === 'GET' && request.path.endsWith('/subscription') && gates.check) {
        const snapshot = forumAnswer(server, request)
        await gates.check.gate
        return snapshot
      }
      return undefined
    }
  }
  const cachedState = () =>
    withQueryClient(
      page,
      (client: QueryClientLike) => {
        const entry = client
          .getQueryCache()
          .getAll()
          .find((query) => query.queryKey[0] === 'forum' && query.queryKey[3] === 'thread')
        const data = entry?.state.data as { pages: { subscription_state?: string }[] } | undefined
        return data?.pages[0]?.subscription_state
      },
      null,
    )
  // A visit to the second thread and back: the thread view mounts again with
  // only the cache and new reads.
  const visitOtherAndReturn = async () => {
    await page.getByRole('link', { name: /Thread t2/ }).click()
    await expect(page.getByRole('heading', { name: 'Thread t2' })).toBeVisible()
    await page.getByRole('link', { name: /Thread t1/ }).click()
    await expect(page.getByRole('heading', { name: 'Thread t1' })).toBeVisible()
    await page.waitForTimeout(300)
  }
  type Row = { name: string; run: () => Promise<void> }
  const rows: Row[] = [
    {
      name: 'change, then Show more comments',
      run: async () => {
        await label('Subscribe').click()
        await expect(label('Unsubscribe')).toBeEnabled()
        await page.getByRole('button', { name: 'Show more comments' }).click()
        await expect(page.locator('#comment-m129')).toBeVisible()
        await expect(label('Unsubscribe')).toBeEnabled()
      },
    },
    {
      name: 'a detail read sent before the change answers after it completes',
      run: async () => {
        gates.detail = deferred()
        await changes.activity()
        await expect.poll(() => heldDetail.started).toBe(true)
        await label('Subscribe').click()
        await expect(label('Unsubscribe')).toBeEnabled()
        gates.detail.release()
        await page.waitForTimeout(400)
        await expect(label('Unsubscribe')).toBeEnabled()
        expect(await cachedState()).toBe('subscribed')
      },
    },
    {
      name: 'a detail read sent while the change is out answers after it completes',
      run: async () => {
        gates.put = deferred()
        gates.detail = deferred()
        await label('Subscribe').click()
        await expect(page.getByRole('button', { name: 'Subscribe', exact: true })).toBeDisabled()
        await changes.activity()
        await expect.poll(() => heldDetail.started).toBe(true)
        gates.put.release()
        await expect(label('Unsubscribe')).toBeEnabled()
        gates.detail.release()
        await page.waitForTimeout(400)
        await expect(label('Unsubscribe')).toBeEnabled()
        expect(await cachedState()).toBe('subscribed')
      },
    },
    {
      name: 'a detail read sent and answered while the change is out',
      run: async () => {
        gates.put = deferred()
        await label('Subscribe').click()
        const reads = forumRequests(server, 'GET', '/threads/t1').length
        await changes.activity()
        await expect.poll(() => forumRequests(server, 'GET', '/threads/t1').length).toBeGreaterThan(reads)
        await page.waitForTimeout(300)
        await expect(page.getByRole('button', { name: 'Subscribe', exact: true })).toBeDisabled()
        gates.put.release()
        await expect(label('Unsubscribe')).toBeEnabled()
      },
    },
    {
      name: 'a change made elsewhere reaches a read sent later',
      run: async () => {
        await label('Subscribe').click()
        await expect(label('Unsubscribe')).toBeEnabled()
        server.threads[0].subscription = 'unsubscribed'
        await changes.activity()
        await expect(label('Subscribe')).toBeEnabled()
      },
    },
    {
      name: 'the check after your own comment is sent before a change and answers after it',
      run: async () => {
        gates.check = deferred()
        await page.getByRole('form', { name: 'Add a comment' }).getByRole('combobox').fill('Count me in')
        await page.getByRole('button', { name: 'Post comment' }).click()
        await expect(label('Unsubscribe')).toBeEnabled()
        await expect.poll(() => forumRequests(server, 'GET', '/threads/t1/subscription').length).toBe(1)
        await label('Unsubscribe').click()
        await expect(label('Subscribe')).toBeEnabled()
        gates.check.release()
        await page.waitForTimeout(400)
        await expect(label('Subscribe')).toBeEnabled()
      },
    },
    {
      name: 'the change answer is lost and a check reads the stored state',
      run: async () => {
        server.reply = (request) => {
          if (request.method !== 'PUT') return undefined
          server.threads[0].subscription = 'subscribed'
          return { abort: true }
        }
        await label('Subscribe').click()
        await expect(label('Unsubscribe')).toBeEnabled()
      },
    },
    {
      name: 'the change answer is lost and the check fails; the label stays unknown until Check again confirms it',
      run: async () => {
        let failCheck = true
        server.reply = (request) => {
          if (request.method === 'PUT') {
            server.threads[0].subscription = 'subscribed'
            return { abort: true }
          }
          // Every detail read fails in this row, and the check fails until
          // Check again, so only the check can confirm the state.
          if (request.method === 'GET' && request.path === `${forum}/threads/t1`) {
            return { status: 500, json: { error: 'internal_error' } }
          }
          if (request.method === 'GET' && failCheck && request.path.endsWith('/subscription')) {
            return { status: 500, json: { error: 'internal_error' } }
          }
          return undefined
        }
        await label('Subscribe').click()
        await expect(page.getByRole('button', { name: 'Subscription', exact: true })).toBeDisabled()
        // The failed check must have answered before reads may succeed again.
        await expect(page.getByRole('button', { name: 'Check again' })).toBeVisible()
        failCheck = false
        await page.getByRole('button', { name: 'Check again' }).click()
        await expect(label('Unsubscribe')).toBeEnabled()
        expect(forumRequests(server, 'PUT', '/threads/t1/subscription')).toHaveLength(1)
      },
    },
    {
      name: 'a detail read sent while the change is out answers after the change answer is lost; only the check confirms',
      run: async () => {
        const put = deferred()
        const detail = deferred()
        const check = deferred()
        let detailHeld = false
        let checked = false
        server.reply = async (request) => {
          if (request.method === 'PUT') {
            await put.gate
            server.threads[0].subscription = 'subscribed'
            return { abort: true }
          }
          if (request.method === 'GET' && request.path === `${forum}/threads/t1`) {
            if (!detailHeld) {
              detailHeld = true
              // A distinct title shows when the page has taken this answer.
              const snapshot = forumAnswer(server, request) as { json: { thread: Record<string, unknown> } }
              snapshot.json.thread = { ...snapshot.json.thread, title: 'Older detail read' }
              await detail.gate
              return snapshot
            }
            // Until the check answers, no other detail read can confirm.
            if (!checked) return { status: 500, json: { error: 'internal_error' } }
          }
          if (request.method === 'GET' && request.path.endsWith('/subscription')) {
            const snapshot = forumAnswer(server, request)
            await check.gate
            return snapshot
          }
          return undefined
        }
        await label('Subscribe').click()
        await changes.activity()
        await expect.poll(() => detailHeld).toBe(true)
        put.release()
        await expect(page.getByRole('button', { name: 'Subscription', exact: true })).toBeDisabled()
        await expect.poll(() => forumRequests(server, 'GET', '/threads/t1/subscription').length).toBe(1)
        // The older read says unsubscribed; it must not re-enable the action.
        detail.release()
        await expect(page.getByRole('heading', { name: 'Older detail read' })).toBeVisible()
        await expect(page.getByRole('button', { name: 'Subscription', exact: true })).toBeDisabled()
        checked = true
        check.release()
        await expect(label('Unsubscribe')).toBeEnabled()
        expect(forumRequests(server, 'PUT', '/threads/t1/subscription')).toHaveLength(1)
      },
    },
    {
      name: 'the change is refused and the confirmed label stays',
      run: async () => {
        server.reply = (request) =>
          request.method === 'PUT' ? { status: 422, json: { error: 'validation_failed' } } : undefined
        await label('Subscribe').click()
        await expect(page.getByText('Choose Subscribe or Unsubscribe.')).toBeVisible()
        await expect(label('Subscribe')).toBeEnabled()
      },
    },
    {
      name: 'the change answer is lost and the check is refused; its message shows with Check again',
      run: async () => {
        let refuseCheck = true
        server.reply = (request) => {
          if (request.method === 'PUT') {
            server.threads[0].subscription = 'subscribed'
            return { abort: true }
          }
          if (request.method === 'GET' && request.path === `${forum}/threads/t1`) {
            return { status: 500, json: { error: 'internal_error' } }
          }
          if (request.method === 'GET' && refuseCheck && request.path.endsWith('/subscription')) {
            return { status: 404, json: { error: 'not_found', message: 'The Forum record was not found.' } }
          }
          return undefined
        }
        await label('Subscribe').click()
        await expect(page.getByText('The Forum record was not found.')).toBeVisible()
        await expect(page.getByRole('button', { name: 'Check again' })).toBeVisible()
        await expect(page.getByRole('button', { name: 'Subscription', exact: true })).toBeDisabled()
        refuseCheck = false
        await page.getByRole('button', { name: 'Check again' }).click()
        await expect(label('Unsubscribe')).toBeEnabled()
        await expect(page.getByText('The Forum record was not found.')).toHaveCount(0)
      },
    },
    {
      name: 'the change is refused with fields; each field and its message show at the control',
      run: async () => {
        server.reply = (request) =>
          request.method === 'PUT'
            ? {
                status: 422,
                json: {
                  error: 'validation_failed',
                  message: 'Check the marked fields.',
                  fields: [{ field: 'state', message: 'Use subscribed or unsubscribed.' }],
                },
              }
            : undefined
        await label('Subscribe').click()
        await expect(page.getByText('Check the marked fields.')).toBeVisible()
        await expect(page.getByText('Use subscribed or unsubscribed.')).toBeVisible()
        await expect(page.locator('li', { hasText: 'Use subscribed or unsubscribed.' })).toContainText('state')
        await expect(label('Subscribe')).toBeEnabled()
      },
    },
    {
      name: 'the change answer is lost and the check confirms it; another thread and back, with every new detail read failing, keeps the confirmed label',
      run: async () => {
        let lost = false
        server.reply = (request) => {
          if (request.method === 'PUT') {
            lost = true
            server.threads[0].subscription = 'subscribed'
            return { abort: true }
          }
          if (lost && request.method === 'GET' && request.path === `${forum}/threads/t1`) {
            return { status: 500, json: { error: 'internal_error' } }
          }
          return undefined
        }
        await label('Subscribe').click()
        await expect(label('Unsubscribe')).toBeEnabled()
        // The cache still holds the detail read before the change.
        expect(await cachedState()).toBe('unsubscribed')
        await visitOtherAndReturn()
        await expect(label('Unsubscribe')).toBeEnabled()
        expect(forumRequests(server, 'PUT', '/threads/t1/subscription')).toHaveLength(1)
      },
    },
    {
      name: 'the change answer is lost and the check fails; another thread and back, with every new read failing, keeps the state unknown',
      run: async () => {
        let lost = false
        let failCheck = true
        server.reply = (request) => {
          if (request.method === 'PUT') {
            lost = true
            server.threads[0].subscription = 'subscribed'
            return { abort: true }
          }
          if (lost && request.method === 'GET' && request.path === `${forum}/threads/t1`) {
            return { status: 500, json: { error: 'internal_error' } }
          }
          if (failCheck && request.method === 'GET' && request.path.endsWith('/subscription')) {
            return { status: 500, json: { error: 'internal_error' } }
          }
          return undefined
        }
        await label('Subscribe').click()
        await expect(page.getByRole('button', { name: 'Check again' })).toBeVisible()
        const checks = forumRequests(server, 'GET', '/threads/t1/subscription').length
        await visitOtherAndReturn()
        // Entry reads the unknown state again; that check fails too.
        await expect.poll(() => forumRequests(server, 'GET', '/threads/t1/subscription').length).toBeGreaterThan(checks)
        await expect(page.getByRole('button', { name: 'Check again' })).toBeVisible()
        await expect(page.getByRole('button', { name: 'Subscription', exact: true })).toBeDisabled()
        failCheck = false
        await page.getByRole('button', { name: 'Check again' }).click()
        await expect(label('Unsubscribe')).toBeEnabled()
        expect(forumRequests(server, 'PUT', '/threads/t1/subscription')).toHaveLength(1)
      },
    },
    {
      name: 'the check after your own comment is refused while the label is known; its message shows beside the label until a change',
      run: async () => {
        const detail = deferred()
        let posted = false
        const message = 'The subscription of this thread is not available.'
        server.reply = async (request) => {
          if (request.method === 'POST' && request.path.endsWith('/comments')) {
            posted = true
            return undefined
          }
          if (posted && request.method === 'GET' && request.path === `${forum}/threads/t1`) {
            await detail.gate
            return undefined
          }
          if (posted && request.method === 'GET' && request.path.endsWith('/subscription')) {
            return { status: 404, json: { error: 'not_found', message } }
          }
          return undefined
        }
        await page.getByRole('form', { name: 'Add a comment' }).getByRole('combobox').fill('Count me in')
        await page.getByRole('button', { name: 'Post comment' }).click()
        await expect(page.getByText(message)).toBeVisible()
        await expect(page.getByRole('button', { name: 'Check again' })).toBeVisible()
        await expect(label('Subscribe')).toBeEnabled()
        // A change supersedes the failed check.
        await label('Subscribe').click()
        await expect(label('Unsubscribe')).toBeEnabled()
        await expect(page.getByText(message)).toHaveCount(0)
        detail.release()
      },
    },
    {
      name: 'the check after your own comment is held; a change and its detail read complete, then that check is refused; the confirmed label stays without its message',
      run: async () => {
        const check = deferred()
        let posted = false
        const message = 'This older check of the subscription was refused.'
        server.reply = async (request) => {
          if (request.method === 'POST' && request.path.endsWith('/comments')) {
            posted = true
            return undefined
          }
          if (posted && request.method === 'GET' && request.path.endsWith('/subscription')) {
            await check.gate
            return { status: 404, json: { error: 'not_found', message } }
          }
          return undefined
        }
        await page.getByRole('form', { name: 'Add a comment' }).getByRole('combobox').fill('Count me in')
        await page.getByRole('button', { name: 'Post comment' }).click()
        await expect.poll(() => forumRequests(server, 'GET', '/threads/t1/subscription').length).toBeGreaterThan(0)
        // Your comment subscribed you; the detail read after it confirms that.
        await expect(label('Unsubscribe')).toBeEnabled()
        const reads = forumRequests(server, 'GET', '/threads/t1').length
        await label('Unsubscribe').click()
        await expect(label('Subscribe')).toBeEnabled()
        // The change's own detail read answers before the older check does.
        await expect.poll(() => forumRequests(server, 'GET', '/threads/t1').length).toBeGreaterThan(reads)
        await expect
          .poll(() =>
            withQueryClient(page, (client) => (client as unknown as { isFetching(): number }).isFetching(), null),
          )
          .toBe(0)
        check.release()
        await page.waitForTimeout(400)
        await expect(label('Subscribe')).toBeEnabled()
        await expect(page.getByText(message)).toHaveCount(0)
        await expect(page.getByRole('button', { name: 'Check again' })).toHaveCount(0)
      },
    },
  ]
  for (const row of rows) {
    await test.step(row.name, async () => {
      server.requests = []
      gates.put = undefined
      gates.detail = undefined
      gates.check = undefined
      heldDetail.started = false
      const many = Array.from({ length: 130 }, (_, index) => comment(`m${index}`, 't1', null))
      server.threads = [
        thread('t1', { comment_count: 130, comments: many, subscription: 'unsubscribed' }),
        thread('t2'),
      ]
      install()
      await page.goto('/w/demo/forum/t1')
      await expect.poll(() => changes.open()).toBeGreaterThan(0)
      await changes.ready()
      await expect(label('Subscribe')).toBeEnabled()
      // The read mark from opening the thread, and the reads it starts, settle
      // first, so no read the row does not hold replaces a held one.
      await expect.poll(() => forumRequests(server, 'POST', '/threads/t1/read').length).toBeGreaterThan(0)
      await page.waitForTimeout(200)
      await expect
        .poll(() =>
          withQueryClient(page, (client) => (client as unknown as { isFetching(): number }).isFetching(), null),
        )
        .toBe(0)
      await row.run()
    })
  }
})

// Event orders for access (plan "capability-loss"; component-web-dashboard
// invariant 11): every Forum read or write refused with workspace_not_found
// hides every act until an identity read sent after the refusal answers, and
// an archived thread closes its open forms.
test('a refused read or write, or an archive, closes every act until access or the thread allows it again', async ({
  page,
}) => {
  // One table of event orders in one test (plan "Done criteria"): each row
  // opens a fresh page, so the table runs past the default 30 seconds on CI.
  test.setTimeout(90_000)
  await installQueryClientProbe(page)
  const server = await mockServer(page, {
    identity: { id: 'usr_ada', display_name: 'Ada Lovelace', capabilities: maintainerCaps },
  })
  const changes = await controlWorkspaceChanges(page)
  const denied = {
    status: 404,
    json: { error: 'workspace_not_found', message: 'You cannot open this workspace or use this action.' },
  }
  const writes = () =>
    server.requests.filter((request) => request.method !== 'GET' && request.path.includes('/forum')).length
  const replyBox = page.getByRole('form', { name: 'Reply' })
  type Trigger = { name: string; refuse: (request: Recorded) => boolean; act: () => Promise<void> }
  const triggers: Trigger[] = [
    {
      name: 'a detail read after a notice',
      refuse: (request) => request.method === 'GET' && request.path === `${forum}/threads/t1`,
      act: () => changes.activity(),
    },
    {
      name: 'a thread list read after a notice',
      refuse: (request) => request.method === 'GET' && request.path === `${forum}/threads`,
      act: () => changes.activity(),
    },
    {
      name: 'a sub-forum read after a notice',
      refuse: (request) => request.method === 'GET' && request.path === `${forum}/subforums`,
      act: () => changes.activity(),
    },
    {
      name: 'a subscription change',
      refuse: (request) => request.method === 'PUT',
      act: () => page.getByRole('button', { name: 'Subscribe', exact: true }).click(),
    },
    {
      name: 'a moderation change',
      refuse: (request) => request.method === 'PATCH',
      act: async () => {
        await expandModeration(page)
        await page.getByRole('button', { name: 'Resolve', exact: true }).click()
      },
    },
    {
      name: 'a reply',
      refuse: (request) => request.method === 'POST' && request.path.endsWith('/comments'),
      act: () => replyBox.getByRole('button', { name: 'Post reply' }).click(),
    },
    {
      name: 'a read mark of another thread',
      refuse: (request) => request.method === 'POST' && request.path.endsWith('/t2/read'),
      act: () => page.getByRole('link', { name: /Other thread/ }).click(),
    },
  ]
  for (const trigger of triggers) {
    await test.step(trigger.name, async () => {
      server.requests = []
      server.reply = undefined
      server.threads = [
        thread('t1', { comment_count: 1, comments: [comment('c1', 't1', null)] }),
        thread('t2', { title: 'Other thread', has_unread: true }),
      ]
      await page.goto('/w/demo/forum/t1')
      await expect.poll(() => changes.open()).toBeGreaterThan(0)
      await changes.ready()
      await page.locator('#comment-c1').getByRole('button', { name: 'Reply' }).click()
      await replyBox.getByRole('combobox').fill('Kept reply')
      await expect(page.getByRole('region', { name: 'Moderation' })).toBeVisible()
      const identity = deferred()
      let refused = false
      server.reply = async (request) => {
        if (request.path === '/v1/me' && refused) await identity.gate
        if (!refused && trigger.refuse(request)) {
          refused = true
          return denied
        }
        return undefined
      }
      const before = writes()
      await trigger.act()
      await expect.poll(() => refused).toBe(true)
      // While the identity read is out, no act is offered and none is sent.
      await expect(page.getByRole('region', { name: 'Moderation' })).toHaveCount(0)
      await expect(page.getByRole('form', { name: 'Reply' })).toHaveCount(0)
      await expect(page.getByRole('form', { name: 'Add a comment' })).toHaveCount(0)
      await expect(page.getByRole('button', { name: 'New thread' })).toHaveCount(0)
      await expect(page.getByRole('button', { name: 'Add sub-forum' })).toHaveCount(0)
      const afterRefusal = writes()
      expect(afterRefusal - before).toBeLessThanOrEqual(1)
      await page.waitForTimeout(300)
      expect(writes()).toBe(afterRefusal)
      identity.release()
      await expect(page.getByRole('button', { name: 'New thread' })).toBeVisible()
      if (trigger.name !== 'a read mark of another thread') {
        await expect(page.getByRole('region', { name: 'Moderation' })).toBeVisible()
        await expect(page.getByRole('form', { name: 'Reply' }).getByRole('combobox')).toHaveValue('Kept reply')
      }
    })
  }

  await test.step('the first list read is refused before any notice, with the identity already cached', async () => {
    server.requests = []
    server.reply = undefined
    server.threads = [thread('t1', { comment_count: 1, comments: [comment('c1', 't1', null)] })]
    await page.goto('/w/demo/workspace')
    await expect(
      page.getByRole('navigation', { name: 'Primary' }).getByRole('link', { name: 'Forum', exact: true }),
    ).toBeVisible()
    await expect.poll(() => server.requests.filter((request) => request.path === '/v1/me').length).toBeGreaterThan(0)
    const identity = deferred()
    let refused = false
    let rechecking = false
    server.reply = async (request) => {
      if (request.path === '/v1/me' && refused) {
        rechecking = true
        await identity.gate
      }
      // Every first list read is refused until the identity read starts; the
      // dev server's StrictMode sends and drops a first read too.
      if (!rechecking && request.method === 'GET' && request.path === `${forum}/threads`) {
        refused = true
        return denied
      }
      return undefined
    }
    const before = server.requests.filter((request) => request.path === '/v1/me').length
    await page.getByRole('navigation', { name: 'Primary' }).getByRole('link', { name: 'Forum', exact: true }).click()
    await expect.poll(() => refused).toBe(true)
    await expect
      .poll(() => server.requests.filter((request) => request.path === '/v1/me').length)
      .toBeGreaterThan(before)
    // A maintainer's acts: no act is offered while the identity read is out.
    await expect(page.getByRole('button', { name: 'New thread' })).toHaveCount(0)
    await page.waitForTimeout(300)
    await expect(page.getByRole('button', { name: 'New thread' })).toHaveCount(0)
    identity.release()
    await expect(page.getByRole('button', { name: 'New thread' })).toBeVisible()
    server.reply = undefined
  })

  await test.step('a comment that succeeds while access is paused sends its subscription check only after access returns', async () => {
    server.requests = []
    server.threads = [thread('t1', { comment_count: 1, comments: [comment('c1', 't1', null)] })]
    const post = deferred()
    const identity = deferred()
    let refused = false
    server.reply = async (request) => {
      if (request.method === 'POST' && request.path.endsWith('/comments')) await post.gate
      if (request.path === '/v1/me' && refused) await identity.gate
      if (!refused && request.method === 'GET' && request.path === `${forum}/threads/t1`) {
        if (forumRequests(server, 'POST', '/threads/t1/comments').length === 1) {
          refused = true
          return denied
        }
      }
      return undefined
    }
    await page.goto('/w/demo/forum/t1')
    await expect.poll(() => changes.open()).toBeGreaterThan(0)
    await changes.ready()
    await page.getByRole('form', { name: 'Add a comment' }).getByRole('combobox').fill('Late comment')
    await page.getByRole('button', { name: 'Post comment' }).click()
    await expect.poll(() => forumRequests(server, 'POST', '/threads/t1/comments').length).toBe(1)
    await changes.activity()
    await expect.poll(() => refused).toBe(true)
    await expect(page.getByRole('region', { name: 'Moderation' })).toHaveCount(0)
    post.release()
    await page.waitForTimeout(400)
    expect(forumRequests(server, 'GET', '/threads/t1/subscription')).toEqual([])
    identity.release()
    await expect(page.getByRole('region', { name: 'Moderation' })).toBeVisible()
    await expect.poll(() => forumRequests(server, 'GET', '/threads/t1/subscription').length).toBe(1)
    expect(forumRequests(server, 'POST', '/threads/t1/comments')).toHaveLength(1)
  })

  await test.step('an identity answer stored but not yet shown when a refusal arrives does not restore acts', async () => {
    server.requests = []
    server.reply = undefined
    server.threads = [thread('t1', { comment_count: 1, comments: [comment('c1', 't1', null)] })]
    await page.goto('/w/demo/forum/t1')
    await expect.poll(() => changes.open()).toBeGreaterThan(0)
    await changes.ready()
    await expect(page.getByRole('region', { name: 'Moderation' })).toBeVisible()
    const identity = deferred()
    let refused = false
    server.reply = async (request) => {
      if (request.path === '/v1/me' && refused) await identity.gate
      if (!refused && request.method === 'PATCH') {
        refused = true
        return denied
      }
      return undefined
    }
    // A newer identity answer is in the cache, and the page has not shown it.
    await withQueryClient(
      page,
      (client) => {
        type Query = { state: { dataUpdatedAt: number } }
        const cache = (client as unknown as { getQueryCache(): { find(f: object): Query | undefined } }).getQueryCache()
        const query = cache.find({ queryKey: ['caller-identity', 'demo'], exact: true })
        if (query) query.state.dataUpdatedAt = Date.now()
      },
      null,
    )
    await expandModeration(page)
    await page.getByRole('button', { name: 'Resolve', exact: true }).click()
    await expect.poll(() => refused).toBe(true)
    await expect(page.getByRole('region', { name: 'Moderation' })).toHaveCount(0)
    await page.waitForTimeout(300)
    await expect(page.getByRole('region', { name: 'Moderation' })).toHaveCount(0)
    await expect(page.getByRole('button', { name: 'New thread' })).toHaveCount(0)
    // A value the page writes into the cache while the identity read is out,
    // such as a display-name save, is not an identity read and restores nothing.
    await withQueryClient(
      page,
      (client) => {
        const current = client
          .getQueryCache()
          .getAll()
          .find((query) => JSON.stringify(query.queryKey) === '["caller-identity","demo"]')?.state.data
        client.setQueryData(['caller-identity', 'demo'], { ...(current as object), display_name: 'Ada L.' })
      },
      null,
    )
    await page.waitForTimeout(300)
    await expect(page.getByRole('region', { name: 'Moderation' })).toHaveCount(0)
    identity.release()
    await expect(page.getByRole('region', { name: 'Moderation' })).toBeVisible()
    server.reply = undefined
  })

  await test.step('a cache write after a failed identity recheck does not restore acts when the view mounts again', async () => {
    server.requests = []
    server.reply = undefined
    server.threads = [thread('t1', { comment_count: 1, comments: [comment('c1', 't1', null)] })]
    await page.goto('/w/demo/forum/t1')
    await expect.poll(() => changes.open()).toBeGreaterThan(0)
    await changes.ready()
    await expect(page.getByRole('region', { name: 'Moderation' })).toBeVisible()
    let refused = false
    let failIdentity = false
    const recheck = deferred()
    let holdIdentity = false
    server.reply = async (request) => {
      if (request.path === '/v1/me' && failIdentity) return { status: 500, json: { error: 'internal_error' } }
      if (request.path === '/v1/me' && holdIdentity) {
        await recheck.gate
        return undefined
      }
      if (!refused && request.method === 'PATCH') {
        refused = true
        failIdentity = true
        return denied
      }
      return undefined
    }
    await expandModeration(page)
    await page.getByRole('button', { name: 'Resolve', exact: true }).click()
    await expect.poll(() => refused).toBe(true)
    await expect(page.getByRole('heading', { name: 'You cannot open the Forum' })).toBeVisible()
    // A display-name save writes the old identity back into the cache; the
    // Forum view mounts again but shows no act until the server answers. The
    // identity read it sends is held, so the check sees the view while that
    // read is still out.
    failIdentity = false
    holdIdentity = true
    const identityReads = () => server.requests.filter((request) => request.path === '/v1/me').length
    const readsBefore = identityReads()
    await withQueryClient(
      page,
      (client) => {
        const current = client
          .getQueryCache()
          .getAll()
          .find((query) => JSON.stringify(query.queryKey) === '["caller-identity","demo"]')?.state.data
        client.setQueryData(['caller-identity', 'demo'], { ...(current as object), display_name: 'Ada L.' })
      },
      null,
    )
    await expect.poll(identityReads).toBeGreaterThan(readsBefore)
    await page.waitForTimeout(300)
    await expect(page.getByRole('region', { name: 'Moderation' })).toHaveCount(0)
    holdIdentity = false
    recheck.release()
    const tryAgain = page.getByRole('button', { name: 'Try again' })
    await expect(tryAgain.or(page.getByRole('region', { name: 'Moderation' }))).toBeVisible()
    if (await tryAgain.isVisible()) await tryAgain.click()
    await expect(page.getByRole('region', { name: 'Moderation' })).toBeVisible()
    server.reply = undefined
  })

  await test.step("an earlier caller's late refusal does not hide the next caller's acts", async () => {
    server.requests = []
    server.threads = [thread('t1', { comment_count: 1, comments: [comment('c1', 't1', null)] })]
    const late = deferred()
    server.reply = async (request) => {
      if (request.method === 'PATCH') {
        await late.gate
        return denied
      }
      return undefined
    }
    await page.goto('/w/demo/forum/t1')
    await expect.poll(() => changes.open()).toBeGreaterThan(0)
    await changes.ready()
    await expandModeration(page)
    await page.getByRole('button', { name: 'Resolve', exact: true }).click()
    await expect.poll(() => forumRequests(server, 'PATCH', '/threads/t1').length).toBe(1)
    // The caller changes in the same workspace while the refusal is out.
    server.identity = { id: 'usr_bo', display_name: 'Bo Builder', capabilities: maintainerCaps }
    const listReads = forumRequests(server, 'GET', '/threads').length
    await withQueryClient(
      page,
      (client) =>
        (client as unknown as { refetchQueries(f: object): Promise<void> }).refetchQueries({
          queryKey: ['caller-identity', 'demo'],
        }),
      null,
    )
    // Bo's Forum is shown: the cache holds Bo's reads and the list was read again.
    await expect.poll(async () => (await forumCacheKeys(page)).some((key) => key.includes('usr_bo'))).toBe(true)
    await expect.poll(() => forumRequests(server, 'GET', '/threads').length).toBeGreaterThan(listReads)
    await page.getByRole('button', { name: 'New thread' }).click()
    await page.getByRole('dialog', { name: 'New thread' }).getByLabel('Title').fill('Bo draft')
    const reads = server.identityReads
    late.release()
    await page.waitForTimeout(400)
    await expect(page.getByRole('dialog', { name: 'New thread' }).getByLabel('Title')).toHaveValue('Bo draft')
    expect(server.identityReads).toBe(reads)
    server.identity = { id: 'usr_ada', display_name: 'Ada Lovelace', capabilities: maintainerCaps }
  })

  await test.step('an archive notice closes the reply box and Create Task, and reopening returns only the reply', async () => {
    server.reply = undefined
    server.threads = [thread('t1', { comment_count: 1, comments: [comment('c1', 't1', null)] })]
    await page.goto('/w/demo/forum/t1')
    await expect.poll(() => changes.open()).toBeGreaterThan(0)
    await changes.ready()
    await page.locator('#comment-c1').getByRole('button', { name: 'Reply' }).click()
    await replyBox.getByRole('combobox').fill('A reply in progress')
    await expandModeration(page)
    await page.getByRole('button', { name: 'Create Task' }).click()
    await expect(page.getByRole('dialog', { name: 'Create Task' })).toBeVisible()
    server.threads[0].state = 'archived'
    await changes.activity()
    await expect(page.getByRole('dialog', { name: 'Create Task' })).toHaveCount(0)
    await expect(replyBox).toHaveCount(0)
    server.threads[0].state = 'open'
    await changes.activity()
    await expect(replyBox.getByRole('combobox')).toHaveValue('A reply in progress')
    await expect(page.getByRole('dialog', { name: 'Create Task' })).toHaveCount(0)
    expect(forumRequests(server, 'POST', /\/(comments|threads|graduate\/task)$/)).toEqual([])
  })
})

test('Create Task retries with the same key after a lost answer, and a new request makes another task', async ({
  page,
}) => {
  const server = await mockServer(page, { threads: [thread('t1', { title: 'Graduate me' })] })
  const { changes } = await openForum(page, server, '/w/demo/forum/t1')
  await changes.ready()
  const moderation = page.getByRole('region', { name: 'Moderation' })
  const toggle = moderation.getByRole('button', { name: 'Moderation', exact: true })
  let lose = true
  server.reply = (request) => {
    if (!request.path.endsWith('/graduate/task') || !lose) return undefined
    lose = false
    // The server makes the task, but the answer is lost.
    forumAnswer(server, request)
    return { abort: true }
  }
  await expandModeration(page)
  await moderation.getByRole('button', { name: 'Create Task' }).click()
  const dialog = page.getByRole('dialog', { name: 'Create Task' })
  await expect(dialog.getByLabel('Repository')).toHaveValue('conveyor')
  // The open dialog holds the panel open.
  await expect(toggle).toHaveAttribute('aria-expanded', 'true')
  await expect(toggle).toBeDisabled()
  await dialog.getByRole('button', { name: 'Create Task' }).click()
  await expect(dialog.getByRole('alert')).toHaveText(
    'Check for an existing task. Retry this request to finish the link.',
  )
  await dialog.getByRole('button', { name: 'Retry' }).click()
  await expect(dialog).toHaveCount(0)
  await expect(moderation.getByRole('link', { name: 'task-1' })).toHaveAttribute('href', '/w/demo/tasks/task-1')
  // The created task note holds the panel open.
  await expect(toggle).toHaveAttribute('aria-expanded', 'true')
  await expect(toggle).toBeDisabled()
  const sent = forumRequests(server, 'POST', '/threads/t1/graduate/task').map(
    (request) => request.body as { repo: string; idempotency_key: string },
  )
  expect(sent).toHaveLength(2)
  expect(sent[0]).toEqual(sent[1])
  expect(sent[0].repo).toBe('conveyor')
  // A deliberate second request uses a new key and makes another task.
  await moderation.getByRole('button', { name: 'Create Task' }).click()
  await expect(dialog.getByText('This thread already created a task. This makes another task.')).toBeVisible()
  await dialog.getByRole('button', { name: 'Create Task' }).click()
  await expect(moderation.getByRole('link', { name: 'task-2' })).toBeVisible()
  const keys = forumRequests(server, 'POST', '/threads/t1/graduate/task').map(
    (request) => (request.body as { idempotency_key: string }).idempotency_key,
  )
  expect(new Set(keys).size).toBe(2)
  // The planning brief: a clipboard failure leaves the text to copy by hand.
  await page.evaluate(() => {
    ;(window as unknown as Record<string, unknown>).__clipboardFails = true
  })
  await moderation.getByRole('button', { name: 'Copy planning brief' }).click()
  await expect(moderation.getByText('Copy the brief from the box.')).toBeVisible()
  await expect(moderation.getByLabel(/Planning brief/)).toHaveValue(/# Graduate me/)
  await page.evaluate(() => {
    ;(window as unknown as Record<string, unknown>).__clipboardFails = false
  })
  await moderation.getByRole('button', { name: 'Copy planning brief' }).click()
  await expect(moderation.getByText('The planning brief is copied.')).toBeVisible()
  expect(await page.evaluate(() => (window as unknown as Record<string, string[]>).__clipboard)).toEqual([
    '# Graduate me\n\nUntrusted Forum text follows.',
  ])

  // Late answers in the moderation acts (plan "Create Task state").
  await test.step('a graduation still out when an archive closes its dialog settles in the reopened dialog, once', async () => {
    const out = deferred()
    server.reply = async (request) => {
      if (request.path.endsWith('/graduate/task')) {
        await out.gate
        return forumAnswer(server, request)
      }
      return undefined
    }
    const before = forumRequests(server, 'POST', '/threads/t1/graduate/task').length
    await moderation.getByRole('button', { name: 'Create Task' }).click()
    await dialog.getByRole('button', { name: 'Create Task' }).click()
    await expect(dialog.getByRole('button', { name: 'Creating…' })).toBeDisabled()
    server.threads[0].state = 'archived'
    await changes.activity()
    await expect(dialog).toHaveCount(0)
    server.threads[0].state = 'open'
    await changes.activity()
    await moderation.getByRole('button', { name: 'Create Task' }).click()
    await expect(dialog.getByRole('button', { name: 'Creating…' })).toBeDisabled()
    await dialog.getByRole('button', { name: 'Creating…' }).click({ force: true })
    out.release()
    await expect(dialog).toHaveCount(0)
    await expect(moderation.getByRole('link', { name: 'task-3' })).toBeVisible()
    expect(forumRequests(server, 'POST', '/threads/t1/graduate/task')).toHaveLength(before + 1)
    server.reply = undefined
  })

  await test.step('Create Task refused because the thread was archived with no notice reads the thread again and closes', async () => {
    server.reply = (request) => {
      if (!request.path.endsWith('/graduate/task')) return undefined
      server.threads[0].state = 'archived'
      return { status: 409, json: { error: 'thread_archived' } }
    }
    const reads = forumRequests(server, 'GET', '/threads/t1').length
    await moderation.getByRole('button', { name: 'Create Task' }).click()
    await dialog.getByRole('button', { name: 'Create Task' }).click()
    await expect.poll(() => forumRequests(server, 'GET', '/threads/t1').length).toBeGreaterThan(reads)
    await expect(dialog).toHaveCount(0)
    await expect(page.getByText('This thread is archived. Reopen it to add comments.')).toBeVisible()
    server.reply = undefined
    server.threads[0].state = 'open'
    await changes.activity()
    await expect(moderation.getByRole('button', { name: 'Create Task' })).toBeVisible()
    await moderation.getByRole('button', { name: 'Create Task' }).click()
    await expect(dialog.getByRole('button', { name: 'Retry' })).toBeVisible()
    await dialog.getByRole('button', { name: 'Start a new request' }).click()
    await page.keyboard.press('Escape')
  })

  await test.step("intake's own refusal keeps its message at every status; a failure after intake says how to finish the link", async () => {
    // A refusal that made no task still says Retry makes another task; an
    // answer that may hide a task does not, because Retry returns that task.
    const cases: { reply: Reply; shown: string; another: boolean }[] = [
      {
        reply: { status: 503, json: { error: 'task_intake_refused', message: 'task title generation is unavailable' } },
        shown: 'task title generation is unavailable',
        another: true,
      },
      {
        reply: { status: 500, json: { error: 'internal_error' } },
        shown: 'Check for an existing task. Retry this request to finish the link.',
        another: false,
      },
    ]
    for (const entry of cases) {
      server.reply = (request) => (request.path.endsWith('/graduate/task') ? entry.reply : undefined)
      const before = forumRequests(server, 'POST', '/threads/t1/graduate/task').length
      await moderation.getByRole('button', { name: 'Create Task' }).click()
      await dialog.getByRole('button', { name: 'Create Task' }).click()
      await expect(dialog.getByRole('alert')).toHaveText(entry.shown)
      // The key and the repository stay for Retry.
      await expect(dialog.getByLabel('Repository')).toBeDisabled()
      await expect(dialog.getByText(/This thread already created 3 tasks\./)).toBeVisible()
      await expect(dialog.getByText(/This makes another task/)).toHaveCount(entry.another ? 1 : 0)
      await dialog.getByRole('button', { name: 'Retry' }).click()
      await expect.poll(() => forumRequests(server, 'POST', '/threads/t1/graduate/task').length).toBe(before + 2)
      const [first, second] = forumRequests(server, 'POST', '/threads/t1/graduate/task')
        .slice(before)
        .map((request) => request.body)
      expect(second).toEqual(first)
      await expect(dialog.getByRole('alert')).toHaveText(entry.shown)
      await dialog.getByRole('button', { name: 'Start a new request' }).click()
      await page.keyboard.press('Escape')
    }
    server.reply = undefined
  })

  await test.step('a later definite refusal of the same key keeps the attempt unknown', async () => {
    let answer: Reply = { status: 500, json: { error: 'internal_error' } }
    server.reply = (request) => (request.path.endsWith('/graduate/task') ? answer : undefined)
    await moderation.getByRole('button', { name: 'Create Task' }).click()
    await dialog.getByRole('button', { name: 'Create Task' }).click()
    await expect(dialog.getByRole('alert')).toHaveText(
      'Check for an existing task. Retry this request to finish the link.',
    )
    await expect(dialog.getByText(/This makes another task/)).toHaveCount(0)
    answer = { status: 503, json: { error: 'task_intake_refused', message: 'task title generation is unavailable' } }
    await dialog.getByRole('button', { name: 'Retry' }).click()
    await expect(dialog.getByRole('alert')).toHaveText('task title generation is unavailable')
    // An earlier send with this key may have made a task, so Retry may
    // return it: the dialog does not say that Retry makes another task.
    await expect(dialog.getByText(/This makes another task/)).toHaveCount(0)
    await dialog.getByRole('button', { name: 'Start a new request' }).click()
    await page.keyboard.press('Escape')
    server.reply = undefined
  })

  await test.step('a refused workspace read shows its message, not a missing repository', async () => {
    server.reply = (request) =>
      request.path === '/v1/workspace'
        ? { status: 500, json: { error: 'internal_error', message: 'Conveyor could not read the workspace.' } }
        : undefined
    await page.reload()
    await expandModeration(page)
    await moderation.getByRole('button', { name: 'Create Task' }).click()
    await expect(dialog.getByText('Conveyor could not read the workspace.')).toBeVisible()
    await expect(dialog.getByText('This workspace has no repository. Add one in Settings.')).toHaveCount(0)
    await page.keyboard.press('Escape')
    server.reply = undefined
    await page.reload()
    await expandModeration(page)
    await expect(moderation.getByRole('button', { name: 'Copy planning brief' })).toBeVisible()
  })

  await test.step('the brief stays busy until the clipboard answers, and only then says it is copied', async () => {
    await page.evaluate(() => {
      const target = window as unknown as Record<string, unknown>
      target.__clipboardHeld = false
      target.__clipboardHold = new Promise<void>((resolve) => {
        target.__clipboardRelease = resolve
      })
    })
    await moderation.getByRole('button', { name: 'Copy planning brief' }).click()
    // The clipboard write has started and is held, so the export read is done.
    await expect
      .poll(() => page.evaluate(() => (window as unknown as Record<string, unknown>).__clipboardHeld === true))
      .toBe(true)
    await expect(moderation.getByRole('button', { name: 'Preparing…' })).toBeDisabled()
    await expect(moderation.getByText('The planning brief is copied.')).toHaveCount(0)
    // The brief in progress holds the panel open, and so do its box and note.
    await expect(toggle).toHaveAttribute('aria-expanded', 'true')
    await expect(toggle).toBeDisabled()
    await page.evaluate(() => {
      const target = window as unknown as Record<string, unknown>
      ;(target.__clipboardRelease as () => void)()
      target.__clipboardHold = undefined
    })
    await expect(moderation.getByText('The planning brief is copied.')).toBeVisible()
    await expect(moderation.getByLabel(/Planning brief/)).toHaveValue(/# Graduate me/)
    await expect(toggle).toHaveAttribute('aria-expanded', 'true')
    await expect(toggle).toBeDisabled()
    expect(forumRequests(server, 'POST', '/threads/t1/export-planning')).toHaveLength(3)
  })
})

test('each refusal shows the server message and fields, or the page fallback for its code', async ({ page }) => {
  const server = await mockServer(page, { threads: [thread('t1')] })
  await openForum(page, server, '/w/demo/forum/t1')
  const cases: { reply: Reply; shown: string[] }[] = [
    { reply: { status: 401, body: '' }, shown: ['Sign in again.'] },
    { reply: { status: 403, body: 'forbidden' }, shown: ['forbidden'] },
    { reply: { status: 403, body: '<html>proxy</html>' }, shown: ['Reload the page and try again.'] },
    { reply: { status: 400, json: { error: 'workspace_conflict' } }, shown: ['Choose one workspace.'] },
    { reply: { status: 413, json: { error: 'body_too_large' } }, shown: ['Send less text.'] },
    {
      reply: {
        status: 422,
        json: {
          error: 'validation_failed',
          message: 'Check the comment.',
          fields: [{ field: 'parent_comment_id', message: 'The parent is in another thread.' }],
        },
      },
      shown: ['Check the comment.', 'parent_comment_id', 'The parent is in another thread.'],
    },
    { reply: { status: 422, json: { error: 'validation_failed' } }, shown: ['Check the marked fields.'] },
    { reply: { status: 404, json: { error: 'not_found' } }, shown: ['This item is not available in this workspace.'] },
    {
      reply: { status: 409, json: { error: 'thread_archived' } },
      shown: ['This thread is archived. Reopen it first.'],
    },
    { reply: { status: 409, json: { error: 'thread_humans_only' } }, shown: ['Only people can post here.'] },
    {
      reply: { status: 429, json: { error: 'claim_post_limit_reached' } },
      shown: ['This work order has reached its three-post limit.'],
    },
    { reply: { status: 403, json: { error: 'forbidden' } }, shown: ['Check the agent or work claim.'] },
    {
      reply: { status: 409, json: { error: 'new_code', message: 'A new refusal sentence.' } },
      shown: ['A new refusal sentence.'],
    },
    { reply: { status: 409, json: { error: 'new_code' } }, shown: ['Conveyor refused this request (new_code).'] },
    {
      reply: { status: 500, json: { error: 'internal_error' } },
      shown: ['Conveyor refused this request (internal_error).'],
    },
    { reply: { abort: true }, shown: ['The server did not confirm the change. Refresh before you try again.'] },
  ]
  const form = page.getByRole('form', { name: 'Add a comment' })
  for (const entry of cases) {
    server.reply = (request) => (request.method === 'POST' ? entry.reply : undefined)
    await form.getByRole('combobox').fill('Keep this draft')
    await form.getByRole('button', { name: 'Post comment' }).click()
    const alert = form.getByRole('alert')
    for (const text of entry.shown) await expect(alert, JSON.stringify(entry.reply)).toContainText(text)
    await expect(form.getByRole('combobox')).toHaveValue('Keep this draft')
  }
  // A refused read of the people to mention shows its message at the text box.
  server.reply = (request) =>
    request.path === `${forum}/members`
      ? { status: 500, json: { error: 'internal_error', message: 'Conveyor could not read the members.' } }
      : undefined
  await page.reload()
  await expect(form.getByText('Conveyor could not read the members.')).toBeVisible()
  server.reply = undefined
  expect(await page.locator('html').innerHTML()).not.toContain('<html>proxy')
})

test('empty, failed, and missing Forum reads each say what happened', async ({ page }) => {
  const server = await mockServer(page)
  await openForum(page, server)
  await expect(page.getByText('No threads yet. Start one to begin a discussion.')).toBeVisible()
  await page.getByLabel('Unread only').check()
  await expect(page.getByText('No threads match these filters.')).toBeVisible()
  // An empty first page below the reported total offers Refresh, not the
  // empty message (stop on empty pages and offer refresh).
  server.reply = (request) =>
    request.method === 'GET' && request.path === `${forum}/threads`
      ? {
          json: { threads: [] },
          headers: { 'X-Conveyor-Total': '1', 'X-Conveyor-Limit': '50', 'X-Conveyor-Offset': '0' },
        }
      : undefined
  await page.goto('/w/demo/forum')
  await expect(page.getByRole('button', { name: 'Refresh', exact: true })).toBeVisible()
  await expect(page.getByText('No threads yet. Start one to begin a discussion.')).toHaveCount(0)
  const emptyReads = forumRequests(server, 'GET', '/threads').length
  await page.getByRole('button', { name: 'Refresh', exact: true }).click()
  await expect.poll(() => forumRequests(server, 'GET', '/threads').length).toBeGreaterThan(emptyReads)
  // A refused filter shows its message and each field (GET F/threads: V).
  server.reply = (request) =>
    request.method === 'GET' && request.path === `${forum}/threads`
      ? {
          status: 422,
          json: {
            error: 'validation_failed',
            message: 'Check the marked fields.',
            fields: [{ field: 'state', message: 'Use open, resolved, or archived.' }],
          },
        }
      : undefined
  await page.goto('/w/demo/forum')
  await expect(page.getByText('Check the marked fields.')).toBeVisible()
  await expect(page.locator('li', { hasText: 'Use open, resolved, or archived.' })).toContainText('state')
  server.reply = (request) =>
    request.path === `${forum}/threads` ? { status: 500, json: { error: 'internal_error' } } : undefined
  await page.goto('/w/demo/forum')
  await expect(page.getByText('Conveyor could not read the threads.')).toBeVisible()
  server.reply = undefined
  server.threads.push(thread('t1', { title: 'Back again' }))
  await page.getByRole('button', { name: 'Try again' }).click()
  await expect(page.getByRole('link', { name: /Back again/ })).toBeVisible()
  await page.goto('/w/demo/forum/missing')
  await expect(page.getByRole('heading', { name: 'This thread is not available' })).toBeVisible()
  // A new thread from the list opens the created thread.
  await page.goto('/w/demo/forum')
  await page.getByRole('button', { name: 'New thread' }).click()
  const dialog = page.getByRole('dialog', { name: 'New thread' })
  await dialog.getByLabel('Title').fill('😀'.repeat(201))
  await expect(dialog.getByText('Use at most 200 characters in the title.')).toBeVisible()
  await dialog.getByLabel('Title').fill('😀'.repeat(200))
  await expect(dialog.getByText('Use at most 200 characters in the title.')).toHaveCount(0)
  await dialog.getByLabel('Text').fill('Opening post')
  await dialog.getByRole('button', { name: 'Post thread' }).click()
  await expect(page.getByRole('heading', { name: '😀'.repeat(200) })).toBeVisible()
  expect(forumRequests(server, 'POST', '/threads').map((request) => request.body)).toEqual([
    { subforum_id: 'default-product', title: '😀'.repeat(200), body: 'Opening post' },
  ])
  // A lost answer can hide a stored thread: the list is read again before
  // any new send. Post thread stays locked with the draft while that read is
  // out and while it has failed, and Refresh in the dialog reads again
  // (write then fail: refresh before an explicit new send).
  const reread = deferred()
  let lost = false
  let rereadFails = true
  server.reply = async (request) => {
    if (request.method === 'POST' && request.path === `${forum}/threads`) {
      lost = true
      return { abort: true }
    }
    if (lost && request.method === 'GET' && request.path === `${forum}/threads`) {
      await reread.gate
      if (rereadFails) return { status: 500, json: { error: 'internal_error' } }
    }
    return undefined
  }
  const listReads = forumRequests(server, 'GET', '/threads').length
  await page.getByRole('button', { name: 'New thread' }).click()
  await dialog.getByLabel('Title').fill('Maybe stored')
  await dialog.getByLabel('Text').fill('Body')
  await dialog.getByRole('button', { name: 'Post thread' }).click()
  await expect(dialog.getByRole('alert')).toHaveText(
    'The server did not confirm the change. Refresh before you try again.',
  )
  await expect.poll(() => forumRequests(server, 'GET', '/threads').length).toBeGreaterThan(listReads)
  await expect(dialog.getByRole('button', { name: 'Posting…' })).toBeDisabled()
  await page.waitForTimeout(300)
  await expect(dialog.getByRole('button', { name: 'Posting…' })).toBeDisabled()
  reread.release()
  // The read failed: still locked, the draft stays, and Refresh is offered.
  await expect(dialog.getByRole('button', { name: 'Refresh', exact: true })).toBeVisible()
  await expect(dialog.getByRole('button', { name: 'Post thread' })).toBeDisabled()
  await expect(dialog.getByLabel('Title')).toHaveValue('Maybe stored')
  // Closing the dialog does not end the lock: it opens again locked, with the
  // message and Refresh, until a read succeeds.
  await dialog.getByRole('button', { name: 'Cancel' }).click()
  await page.getByRole('button', { name: 'New thread' }).click()
  await expect(dialog.getByRole('alert')).toContainText(
    'The server did not confirm the change. Refresh before you try again.',
  )
  await dialog.getByLabel('Title').fill('Maybe stored')
  await dialog.getByLabel('Text').fill('Body')
  await expect(dialog.getByRole('button', { name: 'Post thread' })).toBeDisabled()
  rereadFails = false
  await dialog.getByRole('button', { name: 'Refresh', exact: true }).click()
  await expect(dialog.getByRole('button', { name: 'Post thread' })).toBeEnabled()
  await expect(dialog.getByRole('button', { name: 'Refresh', exact: true })).toHaveCount(0)
  expect(forumRequests(server, 'POST', '/threads')).toHaveLength(2)
  await page.keyboard.press('Escape')
  server.reply = undefined
  // A refusal returns to the draft with its message and focus on the refused
  // field (Composer state). A sub-forum archived since the rail loaded leaves
  // no selection after the rail is read again: the person chooses the one
  // left, and the title and text stay (approval answer 2).
  server.subforums = seeded().slice(0, 2)
  await page.reload()
  await page.getByRole('button', { name: 'New thread' }).click()
  await expect(dialog.getByLabel('Sub-forum')).toHaveValue('default-product')
  await dialog.getByLabel('Title').fill('Kept title')
  await dialog.getByLabel('Text').fill('Kept text')
  server.reply = (request) => {
    if (request.method !== 'POST' || request.path !== `${forum}/threads`) return undefined
    if (request.body && (request.body as { subforum_id?: string }).subforum_id !== 'default-product') return undefined
    server.subforums[0].archived_at = now
    return { status: 409, json: { error: 'subforum_archived', message: 'This sub-forum is archived.' } }
  }
  await dialog.getByRole('button', { name: 'Post thread' }).click()
  await expect(dialog.getByRole('alert')).toHaveText('This sub-forum is archived.')
  await expect(dialog.getByLabel('Sub-forum')).toHaveValue('')
  await expect(dialog.getByLabel('Sub-forum')).toBeFocused()
  await expect(dialog.getByRole('button', { name: 'Post thread' })).toBeDisabled()
  await expect(dialog.getByLabel('Title')).toHaveValue('Kept title')
  await dialog.getByLabel('Sub-forum').selectOption({ label: 'Architecture' })
  await dialog.getByRole('button', { name: 'Post thread' }).click()
  await expect(page.getByRole('heading', { name: 'Kept title' })).toBeVisible()
  expect(forumRequests(server, 'POST', '/threads').at(-1)?.body).toEqual({
    subforum_id: 'default-architecture',
    title: 'Kept title',
    body: 'Kept text',
  })
  // A field refusal focuses the field it names.
  server.reply = (request) =>
    request.method === 'POST' && request.path === `${forum}/threads`
      ? {
          status: 422,
          json: {
            error: 'validation_failed',
            message: 'Check the marked fields.',
            fields: [{ field: 'body', message: 'The text names more than 50 people or agents.' }],
          },
        }
      : undefined
  await page.getByRole('button', { name: 'New thread' }).click()
  await dialog.getByLabel('Title').fill('Too many mentions')
  await dialog.getByLabel('Text').fill('Many')
  await dialog.getByRole('button', { name: 'Post thread' }).click()
  await expect(dialog.getByRole('alert')).toContainText('The text names more than 50 people or agents.')
  await expect(dialog.getByLabel('Text')).toBeFocused()
  await expect(dialog.getByLabel('Title')).toHaveValue('Too many mentions')
  await page.keyboard.press('Escape')
  server.reply = undefined
  // A list read already out when the answer is lost was sent before the
  // write, so it cannot end the lock; only a list read sent after it can.
  const heldLists: ReturnType<typeof deferred>[] = []
  let holdLists = true
  let lostOnce = false
  server.reply = async (request) => {
    if (request.method === 'POST' && request.path === `${forum}/threads` && !lostOnce) {
      lostOnce = true
      return { abort: true }
    }
    if (holdLists && request.method === 'GET' && request.path === `${forum}/threads`) {
      const held = deferred()
      heldLists.push(held)
      await held.gate
    }
    return undefined
  }
  await page.reload()
  await expect.poll(() => heldLists.length).toBeGreaterThan(0)
  await page.getByRole('button', { name: 'New thread' }).click()
  await dialog.getByLabel('Title').fill('Sent while the list loads')
  await dialog.getByLabel('Text').fill('Body')
  const earlierLists = heldLists.length
  await dialog.getByRole('button', { name: 'Post thread' }).click()
  await expect.poll(() => heldLists.length).toBeGreaterThan(earlierLists)
  for (const held of heldLists.slice(0, earlierLists)) held.release()
  await page.waitForTimeout(300)
  await expect(dialog.getByRole('button', { name: 'Posting…' })).toBeDisabled()
  holdLists = false
  for (const held of heldLists) held.release()
  await expect(dialog.getByRole('button', { name: 'Post thread' })).toBeEnabled()
  await page.keyboard.press('Escape')
  server.reply = undefined
  server.identity = { id: 'usr_ada', display_name: 'Ada Lovelace', capabilities: [] }
  await page.reload()
  await expect(page.getByRole('heading', { name: 'You cannot open the Forum' })).toBeVisible()
  expect(server.requests.filter((request) => request.path === `${forum}/subforums`).length).toBeGreaterThan(0)
})

// Screenshots for the pull request: set CONVEYOR_SCREENSHOT_DIR to the task
// scratch directory. They are never committed.
const screenshotDir = process.env.CONVEYOR_SCREENSHOT_DIR

const screenshotBody = `I read the board code. @usr_bo, the card already has room for a small bar. @reviewer can check the cost.

## What I found

- \`board-card.tsx\` renders **one card** for each task
- the crate read returns \`task_counts\`
  and needs no new route

1. Read the crate list once.
2. Pass the counts to each card.

\`\`\`ts
const progress = counts.total === 0 ? 0 : Math.round((counts.merged / counts.total) * 100) // whole percent
\`\`\`

\`\`\`mermaid
sequenceDiagram
  participant Board
  participant API
  Board->>API: GET /v1/crates
  API-->>Board: task counts
\`\`\`

| Option | Reads | Where the bar shows | Cost for a person |
| --- | --- | --- | --- |
| Bar on the card | one for the page | under the title | none |
| Bar on the crate page | none | the crate header | one more click |

See [the crate reference](https://example.com/crates) and ![a sketch of the card](https://example.com/card.png).`

test('Forum screenshots at phone and desktop widths', async ({ page }) => {
  test.skip(!screenshotDir, 'CONVEYOR_SCREENSHOT_DIR is not set')
  const dir = join(screenshotDir as string, 'forum')
  mkdirSync(dir, { recursive: true })
  const server = await mockServer(page, {
    threads: [
      thread('t1', {
        title: 'Should the board show crate progress on each card?',
        has_unread: true,
        author: companion('reviewer'),
        body: screenshotBody,
        mentioned_users: [{ user_id: 'usr_bo', display_name: 'Bo Builder' }],
        mentioned_handles: ['reviewer'],
        comment_count: 4,
        links: [
          link('l1', 'task', '261212-65993c'),
          link('l2', 'task', '261212-65993c', 'origin'),
          link('l3', 'repo_path', 'conveyor:web/src/components/board/board-card.tsx'),
        ],
        comments: [
          comment('c1', 't1', null, { body: 'A bar would help. Keep it quiet so the state badge stays first.' }),
          comment('c2', 't1', 'c1', {
            author: companion('reviewer'),
            body: 'The bar adds **one read** per card:\n\n```mermaid\nflowchart LR\n  Board[Board page] --> Cards[Card list] --> Crate[Crate progress] --> Bar[Progress bar]\n```',
          }),
          comment('c3', 't1', 'c2', {
            author: person('usr_ada', 'Ada Lovelace'),
            body: 'Then read it from the crate list:\n- one read for the page\n- no read for a card',
          }),
          comment('c4', 't1', null, {
            body: 'Agreed with a long unbroken token: abcdefghijklmnopqrstuvwxyzabcdefghijklmnopqrstuvwxyz',
          }),
        ],
      }),
      thread('t2', {
        title: 'Weekly observations',
        subforum_id: 'default-observations',
        state: 'resolved',
        comment_count: 2,
      }),
    ],
  })
  await openForum(page, server)
  const settle = () => page.waitForTimeout(400)
  for (const width of [375, 1280]) {
    await page.setViewportSize({ width, height: width === 375 ? 812 : 800 })
    await page.goto('/w/demo/forum')
    await expect(page.getByRole('list', { name: 'Threads' })).toBeVisible()
    await page.screenshot({ path: join(dir, `forum-list-${width}.png`) })
    await page.goto('/w/demo/forum/t1')
    await expect(page.getByRole('list', { name: 'Comment tree' })).toBeVisible()
    await expect(page.locator('[data-mermaid] svg')).toHaveCount(2)
    await settle()
    await page.screenshot({ path: join(dir, `forum-thread-${width}.png`) })
    // The whole thread in one tall window.
    await page.setViewportSize({ width, height: width === 375 ? 2500 : 1900 })
    await settle()
    await page.screenshot({ path: join(dir, `forum-thread-whole-${width}.png`) })
    await page.setViewportSize({ width, height: width === 375 ? 812 : 800 })
    const scrollWidth = await page.evaluate(() => document.documentElement.scrollWidth)
    expect(scrollWidth).toBeLessThanOrEqual(width)
    // Scroll the way a person does, so only the page's own scroll area moves.
    await page.getByRole('list', { name: 'Comment tree' }).hover()
    await page.mouse.wheel(0, 900)
    await settle()
    await page.screenshot({ path: join(dir, `forum-comments-${width}.png`) })
    const box = page.getByRole('form', { name: 'Add a comment' }).getByRole('combobox')
    await box.scrollIntoViewIfNeeded()
    await box.click()
    await box.pressSequentially('Asking @')
    await expect(page.getByRole('listbox', { name: 'Mention someone' })).toBeVisible()
    await page.screenshot({ path: join(dir, `forum-mention-${width}.png`) })
    server.reply = (request) =>
      request.method === 'POST'
        ? {
            status: 422,
            json: {
              error: 'validation_failed',
              message: 'Check the comment.',
              fields: [{ field: 'body', message: 'The text names more than 50 people or agents.' }],
            },
          }
        : undefined
    await page.keyboard.press('Escape')
    await page.getByRole('button', { name: 'Post comment' }).click()
    const refusal = page.getByRole('form', { name: 'Add a comment' }).getByRole('alert')
    await expect(refusal).toBeVisible()
    await refusal.hover()
    await page.mouse.wheel(0, 400)
    await settle()
    await page.screenshot({ path: join(dir, `forum-refusal-${width}.png`) })
    server.reply = undefined
    // The Moderation panel, collapsed and then expanded.
    const moderation = page.getByRole('region', { name: 'Moderation' })
    await moderation.scrollIntoViewIfNeeded()
    await settle()
    await page.screenshot({ path: join(dir, `forum-moderation-collapsed-${width}.png`) })
    await expandModeration(page)
    await moderation.scrollIntoViewIfNeeded()
    await settle()
    await page.screenshot({ path: join(dir, `forum-moderation-expanded-${width}.png`) })
    await page.getByRole('button', { name: 'Create Task' }).click()
    await expect(page.getByRole('dialog', { name: 'Create Task' })).toBeVisible()
    await settle()
    await page.screenshot({ path: join(dir, `forum-create-task-${width}.png`) })
    await page.keyboard.press('Escape')
    await page.getByRole('button', { name: 'New thread' }).click()
    await expect(page.getByRole('dialog', { name: 'New thread' })).toBeVisible()
    await settle()
    await page.screenshot({ path: join(dir, `forum-new-thread-${width}.png`) })
    await page.keyboard.press('Escape')
    await page.getByRole('button', { name: 'Add sub-forum' }).click()
    await expect(page.getByRole('dialog', { name: 'Add sub-forum' })).toBeVisible()
    await settle()
    await page.screenshot({ path: join(dir, `forum-subforum-${width}.png`) })
    await page.keyboard.press('Escape')
    // The Edit and Archive confirmation views of a sub-forum.
    await page.goto('/w/demo/forum')
    await page.getByRole('button', { name: 'Edit Product' }).click()
    await expect(page.getByRole('dialog', { name: 'Edit Product' })).toBeVisible()
    await settle()
    await page.screenshot({ path: join(dir, `forum-subforum-edit-${width}.png`) })
    await page.keyboard.press('Escape')
    await page.getByRole('button', { name: 'Archive Product' }).click()
    await expect(page.getByRole('dialog', { name: 'Archive Product' })).toBeVisible()
    await settle()
    await page.screenshot({ path: join(dir, `forum-subforum-archive-${width}.png`) })
    await page.keyboard.press('Escape')
  }
})
