// The Companions card of the Workspace page (component-companions v2;
// req-companion-connections AC-5.1, AC-5.2; req-security-boundaries AC-2.9).
// A fake server answers in the shapes internal/httpapi/companion_routes.go
// writes: the C and A records, the 201 and 200 answers that alone hold a
// one-time bearer token or webhook signing secret, and JSON refusals with
// `error` and a fixed `message`. Every token and secret here is generated per
// run, and the mock refuses every request it does not expect. A mocked answer
// proves the page, not the server: the Go handler tests prove the server.
import { randomBytes } from 'node:crypto'
import { mkdirSync } from 'node:fs'
import { join } from 'node:path'
import { expect, type Locator, type Page, type Route, test } from '@playwright/test'
import type { CompanionAgent, CompanionConnection } from '../src/lib/companions'
import type { WorkspaceMembership } from '../src/lib/types'
import { callerIdentity } from './helpers/caller-identity'
import { installQueryClientProbe, withQueryClient } from './helpers/query-client'

const workspace = 'demo'
const companionsPath = `/v1/workspaces/${workspace}/companions`

function secretValue(kind: 'token' | 'webhook', id: string) {
  const value = randomBytes(24).toString('hex')
  return kind === 'token' ? `cv_cmp_${id}_${value}` : `whsec_${value}`
}

function connection(id: string, name: string, overrides: Partial<CompanionConnection> = {}): CompanionConnection {
  return {
    id,
    workspace_id: workspace,
    name,
    status: 'active',
    owner_user_id: 'usr_operator',
    owner_display_name: 'Ada Operator',
    capabilities: ['forum_participate'],
    allowed_stages: [],
    subscribed_event_types: [],
    webhook_url: null,
    webhook_configured: false,
    last_delivery_http_status: null,
    last_delivery_error_class: null,
    last_delivery_at: null,
    last_delivery_id: null,
    revoked_at: null,
    created_at: '2026-12-01T09:00:00Z',
    updated_at: '2026-12-01T09:00:00Z',
    agents: [],
    ...overrides,
  }
}

function agent(
  companion: CompanionConnection,
  handle: string,
  overrides: Partial<CompanionAgent> = {},
): CompanionAgent {
  return {
    companion_id: companion.id,
    companion_name: companion.name,
    handle,
    display_name: `Agent ${handle}`,
    role_summary: 'Writes code.',
    is_admin: false,
    ...overrides,
  }
}

const members: WorkspaceMembership[] = [
  { workspace_id: workspace, user_id: 'usr_operator', display_name: 'Ada Operator', role: 'operator', created_at: '' },
  { workspace_id: workspace, user_id: 'usr_second', display_name: 'Bo Second', role: 'operator', created_at: '' },
  { workspace_id: workspace, user_id: 'usr_viewer', display_name: 'Cy Viewer', role: 'viewer', created_at: '' },
]

const configDocument = {
  workspace,
  max_bounces: 3,
  work_order_queue_timeout: '24h',
  stage_timeouts: { spec: '30m', implement: '4h', review: '1h' },
  review: { seats: [{}] },
  execution: { default_plan_state: 'needed', merge_approval: true },
  repos: [],
  monitor: { enabled: false, repositories: [], poll_interval: '1m', startup_window: '24h' },
}

type Reply = { status?: number; json?: unknown; body?: string; abort?: boolean }
type Recorded = { method: string; path: string; body: unknown }

interface Server {
  connections: CompanionConnection[]
  agents: CompanionAgent[]
  role: string
  capabilities?: string[]
  identityFails: boolean
  membersFail?: boolean
  requests: Recorded[]
  unexpected: string[]
  identityReads: number
  // Replaces the answer of one Companion request. Undefined keeps the fake
  // server's own answer.
  reply?: (request: Recorded) => Reply | undefined | Promise<Reply | undefined>
  issued: string[]
  // Lists a second workspace, Other. The mock answers every request in that
  // workspace with HTTP 500 and records it here.
  otherWorkspace?: boolean
  foreign: string[]
}

function companionRequests(server: Server, method?: string) {
  return server.requests.filter(
    (request) => request.path.startsWith(companionsPath) && (!method || request.method === method),
  )
}

// The fake server. Shell reads that the Workspace page always makes get a
// fixed answer; a Companion route follows internal/httpapi/companion_routes.go;
// anything else is refused and recorded as unexpected.
async function mockServer(page: Page, options: Partial<Server> = {}): Promise<Server> {
  const server: Server = {
    connections: [],
    agents: [],
    role: 'operator',
    identityFails: false,
    requests: [],
    unexpected: [],
    identityReads: 0,
    issued: [],
    foreign: [],
    ...options,
  }
  await page.addInitScript(() => {
    localStorage.setItem('conveyor-workspace', 'demo')
    localStorage.setItem('conveyor-theme', 'light')
  })
  const shell: Record<string, unknown> = {
    '/v1/workspaces': [{ id: workspace, name: 'Demo' }],
    '/v1/workspace': { workspace, max_bounces: 3, database: 'postgres', repos: [] },
    '/v1/workspace/config': { document: configDocument, version: 1 },
    '/v1/pending-proposals': { items: [], attention: { total: 0, task_count: 0, pending_proposal_count: 0 } },
    [`/v1/workspaces/${workspace}/changes`]: [],
    [`/v1/workspaces/${workspace}/verification-kits`]: { repositories: [] },
    [`/v1/workspaces/${workspace}/verification-kits/proposals`]: { items: [], total: 0, limit: 25, offset: 0 },
    [`/v1/workspaces/${workspace}/members`]: members,
    [`/v1/workspaces/${workspace}/invitations`]: [],
    '/v1/environments': [],
    '/v1/environment-proposals': { items: [], total: 0, limit: 25, offset: 0 },
  }
  await page.route('**/v1/**', async (route: Route) => {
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
    const recorded = { method, path: `${path}${url.search}`, body }
    server.requests.push(recorded)
    if (path === '/v1/me') {
      server.identityReads++
      if (server.identityFails) return route.fulfill({ status: 500, body: 'internal server error' })
      return route.fulfill({
        json: callerIdentity(
          { id: 'usr_operator', display_name: 'Ada Operator', role: server.role, capabilities: server.capabilities },
          request,
        ),
      })
    }
    if (method === 'GET' && path === '/v1/workspaces')
      return route.fulfill({
        json: [{ id: workspace, name: 'Demo' }, ...(server.otherWorkspace ? [{ id: 'other', name: 'Other' }] : [])],
      })
    if (
      server.otherWorkspace &&
      (url.searchParams.get('workspace_id') === 'other' ||
        request.headers()['x-workspace-id'] === 'other' ||
        path.startsWith('/v1/workspaces/other'))
    ) {
      server.foreign.push(`${method} ${path}`)
      return route.fulfill({ status: 500, json: { error: 'internal_error', message: 'An internal error occurred.' } })
    }
    if (method === 'GET' && path === `/v1/workspaces/${workspace}/members` && server.membersFail)
      return route.fulfill({ status: 500, body: 'internal server error' })
    if (method === 'GET' && path in shell) return route.fulfill({ json: shell[path] })
    if (path.startsWith(companionsPath)) {
      const override = await server.reply?.(recorded)
      if (override?.abort) return route.abort('failed')
      if (override) return route.fulfill({ status: override.status ?? 200, json: override.json, body: override.body })
      const answer = companionAnswer(server, method, path, body)
      if (answer) return route.fulfill(answer)
    }
    if (method === 'GET' && path === '/v1/workspaces/demo/decision-mode')
      return route.fulfill({ json: { mode: null, effective_mode: 'ask', source: 'default' } })
    server.unexpected.push(`${method} ${path}`)
    return route.fulfill({ status: 404, json: { error: 'not_found', message: 'unexpected request' } })
  })
  return server
}

function companionAnswer(server: Server, method: string, path: string, body: unknown) {
  const now = '2026-12-12T10:00:00Z'
  if (path === companionsPath && method === 'GET') return { json: { companions: server.connections } }
  if (path === `${companionsPath}/agents` && method === 'GET') return { json: { agents: server.agents } }
  if (path === companionsPath && method === 'POST') {
    const input = body as {
      name: string
      capabilities: string[]
      allowed_stages: string[]
      subscribed_event_types: string[]
      webhook_url: string | null
    }
    const id = `cmp_${server.connections.length + 1}`
    const created = connection(id, input.name, {
      capabilities: input.capabilities,
      allowed_stages: input.allowed_stages,
      subscribed_event_types: input.subscribed_event_types,
      webhook_url: input.webhook_url,
      webhook_configured: Boolean(input.webhook_url),
      created_at: now,
      updated_at: now,
    })
    server.connections.push(created)
    const token = secretValue('token', id)
    server.issued.push(token)
    const answer: Record<string, unknown> = { companion: created, bearer_token: token }
    if (input.webhook_url) {
      answer.webhook_secret = secretValue('webhook', id)
      server.issued.push(answer.webhook_secret as string)
    }
    return { status: 201, json: answer, headers: { 'Cache-Control': 'no-store' } }
  }
  const match = path.match(/^\/v1\/workspaces\/demo\/companions\/([^/]+)(?:\/([a-z-]+))?$/)
  const target = match && server.connections.find((entry) => entry.id === decodeURIComponent(match[1]))
  if (!match || !target) return undefined
  const act = match[2]
  if (method === 'PATCH' && !act) {
    const input = body as Partial<CompanionConnection>
    const firstURL = typeof input.webhook_url === 'string' && !target.webhook_configured
    const owner = members.find((member) => member.user_id === input.owner_user_id)
    Object.assign(target, input, {
      webhook_configured: input.webhook_url === undefined ? target.webhook_configured : input.webhook_url !== null,
      owner_display_name: owner?.display_name ?? target.owner_display_name,
      updated_at: now,
    })
    const answer: Record<string, unknown> = { companion: target }
    if (firstURL) {
      answer.webhook_secret = secretValue('webhook', target.id)
      server.issued.push(answer.webhook_secret as string)
    }
    return { json: answer }
  }
  if (method === 'POST' && act === 'rotate-token') {
    const token = secretValue('token', target.id)
    server.issued.push(token)
    return { json: { companion: target, bearer_token: token } }
  }
  if (method === 'POST' && act === 'rotate-webhook-secret') {
    const secret = secretValue('webhook', target.id)
    server.issued.push(secret)
    return { json: { companion: target, webhook_secret: secret } }
  }
  if (method === 'POST' && act === 'revoke') {
    Object.assign(target, { status: 'revoked', revoked_at: now, updated_at: now, agents: [] })
    server.agents = server.agents.filter((entry) => entry.companion_id !== target.id)
    return { json: { companion: target } }
  }
  return undefined
}

const card = (page: Page) => page.locator('[data-companions-card]')
const row = (page: Page, id: string) => page.locator(`[data-companion="${id}"]`)
const secretDialog = (page: Page) => page.locator('[data-secret-dialog]')

async function openWorkspace(page: Page) {
  await page.goto('/w/demo/workspace')
  await expect(card(page)).toBeVisible()
}

// Invalidates queries in the running app, as a background refetch does.
async function invalidate(page: Page, key: string[]) {
  await withQueryClient(
    page,
    (client, queryKey) =>
      (client as unknown as { invalidateQueries(filter: { queryKey: unknown[] }): Promise<void> }).invalidateQueries({
        queryKey,
      }),
    key,
  )
}

// No issued value is anywhere the page can keep it: the DOM, browser
// storage, the URL, the query cache, or the mutation cache.
async function expectNoSecretKept(page: Page, server: Server) {
  const kept = await page.evaluate(
    () =>
      `${document.body.innerHTML}\n${JSON.stringify({ ...localStorage })}\n${JSON.stringify({ ...sessionStorage })}\n${location.href}`,
  )
  const cached = await withQueryClient(
    page,
    (client) =>
      JSON.stringify([
        client
          .getQueryCache()
          .getAll()
          .map((entry) => entry.state.data),
        client
          .getMutationCache()
          .getAll()
          .map((entry) => entry.state.data),
      ]),
    null,
  )
  for (const value of server.issued) {
    expect(kept.includes(value)).toBe(false)
    expect(cached.includes(value)).toBe(false)
  }
}

async function noHorizontalOverflow(page: Page) {
  const overflow = await page.evaluate(() => {
    const root = document.scrollingElement ?? document.documentElement
    return root.scrollWidth - window.innerWidth
  })
  expect(overflow).toBeLessThanOrEqual(0)
}

// A control scrolled into view lies inside the viewport and inside its dialog.
async function expectReachable(page: Page, dialog: Locator, control: Locator) {
  await control.scrollIntoViewIfNeeded()
  const box = await control.boundingBox()
  const panel = await dialog.boundingBox()
  const viewport = page.viewportSize()
  expect(box && panel && viewport).toBeTruthy()
  if (!box || !panel || !viewport) return
  expect(box.x).toBeGreaterThanOrEqual(0)
  expect(box.x + box.width).toBeLessThanOrEqual(viewport.width)
  expect(box.y).toBeGreaterThanOrEqual(0)
  expect(box.y + box.height).toBeLessThanOrEqual(viewport.height)
  expect(box.x).toBeGreaterThanOrEqual(panel.x - 1)
  expect(box.x + box.width).toBeLessThanOrEqual(panel.x + panel.width + 1)
}

test.beforeEach(async ({ page, context }) => {
  await context.grantPermissions(['clipboard-read', 'clipboard-write'])
  await installQueryClientProbe(page)
})

test('lists each connection with its delivery summary, revoked history, roster, and long text', async ({ page }) => {
  const longName = 'n'.repeat(120)
  const longURL = `https://hooks.example.test/${'p'.repeat(1900)}`
  const delivered = connection('cmp_delivered', 'Release bot', {
    capabilities: ['forum_participate', 'claim_work'],
    allowed_stages: ['plan', 'implement'],
    subscribed_event_types: ['work_order.claimable'],
    webhook_url: 'https://hooks.example.test/release',
    webhook_configured: true,
    last_delivery_http_status: 204,
    last_delivery_at: '2026-12-11T10:00:00Z',
    last_delivery_id: 'dlv_1',
    agents: [],
  })
  const failing = connection('cmp_failing', longName, {
    owner_display_name: '',
    owner_user_id: 'usr_ownerless',
    webhook_url: longURL,
    webhook_configured: true,
    last_delivery_error_class: 'timeout',
    last_delivery_at: '2026-12-11T11:00:00Z',
  })
  const revoked = connection('cmp_revoked', 'Old bot', {
    status: 'revoked',
    revoked_at: '2026-12-10T09:00:00Z',
  })
  const server = await mockServer(page, {
    connections: [delivered, failing, revoked],
    agents: [agent(delivered, 'builder'), agent(delivered, 'reviewer', { is_admin: true })],
  })
  await openWorkspace(page)

  const first = row(page, 'cmp_delivered')
  await expect(first).toContainText('Release bot')
  await expect(first).toContainText('Owner: Ada Operator')
  await expect(first.locator('[data-companion-status]')).toHaveText('Active')
  for (const text of ['forum_participate', 'claim_work', 'plan', 'implement', 'work_order.claimable'])
    await expect(first).toContainText(text)
  await expect(first.locator('[data-companion-webhook]')).toHaveText('https://hooks.example.test/release')
  await expect(first.locator('[data-companion-delivery]')).toContainText('Delivered (HTTP 204)')
  // The roster joins by companion_id from the agents read.
  await expect(first.locator('[data-companion-agents]')).toHaveText('@builder@reviewer')

  const second = row(page, 'cmp_failing')
  await expect(second).toContainText(longName)
  await expect(second).toContainText('Owner: usr_ownerless')
  await expect(second.locator('[data-companion-delivery]')).toContainText('Failed (timeout)')
  await expect(second.locator('[data-companion-agents]')).toHaveText('None registered')

  const third = row(page, 'cmp_revoked')
  await expect(third.locator('[data-companion-status]')).toHaveText('Revoked')
  await expect(third).toContainText('Its token does not work.')
  await expect(third.getByRole('button')).toHaveCount(0)

  await page.setViewportSize({ width: 375, height: 800 })
  await noHorizontalOverflow(page)
  expect(server.unexpected).toEqual([])
})

test('shows the card only for an exact manage_workspace grant and sends no read otherwise', async ({ page }) => {
  const server = await mockServer(page)
  const rows: Array<{ name: string; role: string; capabilities?: string[]; fails?: boolean; shown: boolean }> = [
    { name: 'operator', role: 'operator', shown: true },
    { name: 'exact grant', role: 'custom', capabilities: ['view_workspace', 'manage_workspace'], shown: true },
    { name: 'maintainer', role: 'maintainer', shown: false },
    { name: 'viewer', role: 'viewer', shown: false },
    { name: 'empty list', role: 'operator', capabilities: [], shown: false },
    {
      name: 'similar name only',
      role: 'custom',
      capabilities: ['manage_workspaces', 'manage_membership'],
      shown: false,
    },
    { name: 'failed identity', role: 'operator', fails: true, shown: false },
  ]
  for (const entry of rows) {
    server.role = entry.role
    server.capabilities = entry.capabilities
    server.identityFails = entry.fails ?? false
    server.requests = []
    await page.goto('/w/demo/workspace')
    if (entry.shown) {
      await expect(card(page), entry.name).toBeVisible()
      await expect(page.getByRole('button', { name: 'Add connection' }), entry.name).toBeVisible()
    } else {
      await expect(page.getByRole('heading', { name: 'Workspace' }), entry.name).toBeVisible()
      await page.waitForLoadState('networkidle')
      await expect(card(page), entry.name).toHaveCount(0)
      await expect(page.getByRole('button', { name: 'Add connection' }), entry.name).toHaveCount(0)
      expect(companionRequests(server), entry.name).toEqual([])
    }
  }
  expect(server.unexpected).toEqual([])
})

test('creates a connection, shows its one-time values once, and never shows them again', async ({ page }) => {
  const server = await mockServer(page)
  await openWorkspace(page)
  const cases = [
    { name: 'Docs bot', url: '', expect: { token: true, webhook: false } },
    { name: '  Hook bot  ', url: 'https://hooks.example.test/in', expect: { token: true, webhook: true } },
  ]
  for (const entry of cases) {
    const before = companionRequests(server, 'POST').length
    await page.getByRole('button', { name: 'Add connection' }).click()
    const form = page.getByRole('form', { name: 'Add a companion connection' })
    await form.getByLabel('Name').fill(entry.name)
    await form.getByRole('checkbox', { name: /Take part in the Forum/ }).check()
    await form.getByRole('checkbox', { name: /Claim work orders/ }).check()
    await form.getByRole('checkbox', { name: /^Review/ }).check()
    await form.getByRole('checkbox', { name: /^Plan/ }).check()
    await form.getByRole('checkbox', { name: /A gate is decided/ }).check()
    await form.getByLabel('Webhook address').fill(entry.url)
    const answer = page.waitForResponse((response) => response.request().method() === 'POST')
    await form.getByRole('button', { name: 'Add connection' }).click()
    const response = await answer
    expect(response.status()).toBe(201)
    const json = (await response.json()) as Record<string, unknown>
    expect('bearer_token' in json).toBe(entry.expect.token)
    expect('webhook_secret' in json).toBe(entry.expect.webhook)

    const posts = companionRequests(server, 'POST')
    expect(posts.length).toBe(before + 1)
    // The exact payload: the name trimmed, sets in the listed order, and null
    // for no webhook address.
    expect(posts.at(-1)?.body).toEqual({
      name: entry.name.trim(),
      capabilities: ['forum_participate', 'claim_work'],
      allowed_stages: ['plan', 'review'],
      subscribed_event_types: ['gate.resolved'],
      webhook_url: entry.url === '' ? null : entry.url,
    })
    const dialog = secretDialog(page)
    await expect(dialog).toHaveAttribute('data-secret-dialog', 'create')
    await expect(dialog.locator('[data-secret-value="Bearer token"]')).toHaveText(json.bearer_token as string)
    await expect(dialog.locator('[data-secret-value="Webhook signing secret"]')).toHaveCount(
      entry.expect.webhook ? 1 : 0,
    )
    await dialog.getByRole('button', { name: 'Copy bearer token' }).click()
    await expect(dialog.getByRole('button', { name: 'Copy bearer token' })).toHaveText('Copied')
    expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(json.bearer_token)
    if (entry.expect.webhook) {
      await dialog.getByRole('button', { name: 'Copy webhook signing secret' }).click()
      expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(json.webhook_secret)
    }
    await dialog.getByRole('button', { name: 'Done' }).click()
    await expect(dialog).toHaveCount(0)
    await page.evaluate(() => navigator.clipboard.writeText(''))
    await expect(row(page, `cmp_${posts.length}`)).toContainText(entry.name.trim())
    await expectNoSecretKept(page, server)
  }
  await page.reload()
  await expect(row(page, 'cmp_2')).toBeVisible()
  await expect(secretDialog(page)).toHaveCount(0)
  await expectNoSecretKept(page, server)
  expect(server.unexpected).toEqual([])
})

test('edits fields and the owner and sends only the changed fields', async ({ page }) => {
  const plain = connection('cmp_plain', 'Plain bot')
  const hooked = connection('cmp_hooked', 'Hooked bot', {
    webhook_url: 'https://hooks.example.test/a',
    webhook_configured: true,
  })
  // A stored name that String.prototype.trim would change (U+FEFF).
  const bom = connection('cmp_bom', '\uFEFFBom bot')
  const server = await mockServer(page, { connections: [plain, hooked, bom] })
  await openWorkspace(page)
  const form = page.getByRole('form', { name: /^Edit / })

  // The owner picker lists only operators.
  await row(page, 'cmp_plain').getByRole('button', { name: 'Edit Plain bot' }).click()
  const owner = form.getByLabel('Owner')
  await expect(owner.locator('option')).toHaveText(['Ada Operator', 'Bo Second'])
  // Client checks keep the request from leaving.
  await form.getByLabel('Name').fill('   ')
  await form.getByRole('button', { name: 'Save changes' }).click()
  await expect(form.locator('[data-field-error]')).toHaveText('Enter a name.')
  await form.getByLabel('Name').fill('Plain bot')
  await form.getByRole('button', { name: 'Save changes' }).click()
  await expect(form.getByRole('alert')).toHaveText('Change at least one field before you save.')
  await form.getByLabel('Webhook address').fill('http://hooks.example.test/b')
  await form.getByRole('button', { name: 'Save changes' }).click()
  await expect(form.locator('[data-field-error]')).toHaveText('Use an address that starts with https://.')
  await form.getByLabel('Webhook address').fill('https://user:pass@hooks.example.test/b')
  await form.getByRole('button', { name: 'Save changes' }).click()
  await expect(form.locator('[data-field-error]')).toHaveText('Remove the user name and password from the address.')
  await form.getByLabel('Name').fill('Hooked bot')
  await form.getByLabel('Webhook address').fill('')
  // The server decides whether a name is taken: the list can be out of date.
  server.reply = (request) =>
    request.method === 'PATCH' ? { status: 409, json: { error: 'name_conflict', message: 'x' } } : undefined
  await form.getByRole('button', { name: 'Save changes' }).click()
  await expect(form.locator('[data-field-error]')).toContainText('Another connection in this workspace has this name.')
  expect(companionRequests(server, 'PATCH').map((request) => request.body)).toEqual([{ name: 'Hooked bot' }])
  server.reply = undefined
  await form.getByRole('button', { name: 'Cancel' }).click()

  const cases = [
    {
      name: 'first webhook address adds a one-time secret',
      id: 'cmp_plain',
      edit: async () => {
        await form.getByLabel('Name').fill('Plain bot 2')
        await form.getByRole('checkbox', { name: /Request changes/ }).check()
        await form.getByLabel('Owner').selectOption('usr_second')
        await form.getByLabel('Webhook address').fill('https://hooks.example.test/new')
      },
      payload: {
        name: 'Plain bot 2',
        capabilities: ['forum_participate', 'request_changes'],
        webhook_url: 'https://hooks.example.test/new',
        owner_user_id: 'usr_second',
      },
      secret: true,
      after: 'Owner: Bo Second',
    },
    {
      name: 'a new address keeps the secret',
      id: 'cmp_hooked',
      edit: () => form.getByLabel('Webhook address').fill('https://hooks.example.test/b'),
      payload: { webhook_url: 'https://hooks.example.test/b' },
      secret: false,
      after: 'https://hooks.example.test/b',
    },
    {
      name: 'an empty address removes it',
      id: 'cmp_hooked',
      edit: () => form.getByLabel('Webhook address').fill(''),
      payload: { webhook_url: null },
      secret: false,
      after: 'Not set',
    },
    {
      name: 'an untouched name is not sent',
      id: 'cmp_bom',
      edit: () => form.getByRole('checkbox', { name: /Claim work orders/ }).check(),
      payload: { capabilities: ['forum_participate', 'claim_work'] },
      secret: false,
      after: 'claim_work',
    },
    {
      name: 'a pending owner that the operator read no longer confirms goes back',
      id: 'cmp_bom',
      edit: async () => {
        await form.getByLabel('Owner').selectOption('usr_second')
        server.membersFail = true
        await invalidate(page, ['workspace-members', workspace])
        await expect(form.locator('[data-owner-picker-failed]')).toContainText('The owner stays Ada Operator.')
        await form.getByRole('checkbox', { name: /Claim work orders/ }).uncheck()
      },
      payload: { capabilities: ['forum_participate'] },
      secret: false,
      after: 'Owner: Ada Operator',
    },
  ]
  for (const entry of cases) {
    await row(page, entry.id)
      .getByRole('button', { name: /^Edit / })
      .click()
    await entry.edit()
    await form.getByRole('button', { name: 'Save changes' }).click()
    await expect(form, entry.name).toHaveCount(0)
    expect(companionRequests(server, 'PATCH').at(-1), entry.name).toEqual({
      method: 'PATCH',
      path: `${companionsPath}/${entry.id}`,
      body: entry.payload,
    })
    if (entry.secret) {
      await expect(secretDialog(page), entry.name).toHaveAttribute('data-secret-dialog', 'edit')
      await expect(secretDialog(page).locator('[data-secret-value="Bearer token"]')).toHaveCount(0)
      await expect(secretDialog(page).locator('[data-secret-value="Webhook signing secret"]')).toHaveText(
        server.issued.at(-1) as string,
      )
      await secretDialog(page).getByRole('button', { name: 'Done' }).click()
    } else {
      await expect(secretDialog(page), entry.name).toHaveCount(0)
    }
    await expect(row(page, entry.id), entry.name).toContainText(entry.after)
  }
  expect(server.unexpected).toEqual([])
})

test('rotates the token and the webhook secret and shows only the new value', async ({ page }) => {
  const hooked = connection('cmp_hooked', 'Hooked bot', {
    webhook_url: 'https://hooks.example.test/a',
    webhook_configured: true,
  })
  const plain = connection('cmp_plain', 'Plain bot')
  const server = await mockServer(page, { connections: [hooked, plain] })
  await openWorkspace(page)
  // No webhook, no secret to rotate.
  await expect(
    row(page, 'cmp_plain').getByRole('button', { name: 'Rotate webhook secret of Plain bot' }),
  ).toBeDisabled()
  const cases = [
    {
      button: 'Rotate token of Hooked bot',
      path: 'rotate-token',
      origin: 'token',
      label: 'Bearer token',
      note: 'The old token does not work now.',
    },
    {
      button: 'Rotate webhook secret of Hooked bot',
      path: 'rotate-webhook-secret',
      origin: 'webhook',
      label: 'Webhook signing secret',
      note: 'rotated the webhook signing secret',
    },
  ]
  for (const entry of cases) {
    const reads = companionRequests(server, 'GET').length
    await row(page, 'cmp_hooked').getByRole('button', { name: entry.button }).click()
    const confirm = page.getByRole('dialog', { name: /^Rotate the/ })
    await expect(confirm).toContainText('Hooked bot')
    await confirm.getByRole('button', { name: /^Rotate/ }).click()
    const dialog = secretDialog(page)
    await expect(dialog).toHaveAttribute('data-secret-dialog', entry.origin)
    await expect(dialog).toContainText(entry.note)
    await expect(dialog.locator('[data-secret-value]')).toHaveCount(1)
    await expect(dialog.locator(`[data-secret-value="${entry.label}"]`)).toHaveText(server.issued.at(-1) as string)
    expect(companionRequests(server, 'POST').at(-1)).toEqual({
      method: 'POST',
      path: `${companionsPath}/cmp_hooked/${entry.path}`,
      body: {},
    })
    await dialog.getByRole('button', { name: `Copy ${entry.label.toLowerCase()}` }).click()
    expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(server.issued.at(-1))
    await dialog.getByRole('button', { name: 'Done' }).click()
    await page.evaluate(() => navigator.clipboard.writeText(''))
    // The act reads the sanitized list again.
    await expect.poll(() => companionRequests(server, 'GET').length).toBeGreaterThan(reads)
  }
  await expectNoSecretKept(page, server)
  expect(server.unexpected).toEqual([])
})

test('revokes a connection after confirmation and keeps it in the list as revoked', async ({ page }) => {
  const bot = connection('cmp_bot', 'Bot')
  const server = await mockServer(page, { connections: [bot], agents: [agent(bot, 'worker')] })
  await openWorkspace(page)
  const revoke = row(page, 'cmp_bot').getByRole('button', { name: 'Revoke Bot' })
  const confirm = page.getByRole('dialog', { name: 'Revoke the connection of Bot' })
  // Cancel and Escape send nothing, and focus returns to the button.
  await revoke.click()
  await confirm.getByRole('button', { name: 'Cancel' }).click()
  await expect(confirm).toHaveCount(0)
  await revoke.click()
  await page.keyboard.press('Escape')
  await expect(confirm).toHaveCount(0)
  await expect(revoke).toBeFocused()
  expect(companionRequests(server, 'POST')).toEqual([])

  await revoke.click()
  await expect(confirm).toContainText('You cannot undo this.')
  await confirm.getByRole('button', { name: 'Revoke' }).click()
  await expect(confirm).toHaveCount(0)
  expect(companionRequests(server, 'POST')).toEqual([
    { method: 'POST', path: `${companionsPath}/cmp_bot/revoke`, body: {} },
  ])
  await expect(row(page, 'cmp_bot').locator('[data-companion-status]')).toHaveText('Revoked')
  await expect(row(page, 'cmp_bot').getByRole('button')).toHaveCount(0)
  await expect(row(page, 'cmp_bot').locator('[data-companion-agents]')).toHaveText('None, the connection is revoked')
  await expect(secretDialog(page)).toHaveCount(0)
  expect(server.unexpected).toEqual([])
})

test('tells an empty list, a failed read, a failed roster, and an old list apart', async ({ page }) => {
  const bot = connection('cmp_bot', 'Bot', { agents: [agent(connection('cmp_bot', 'Bot'), 'cached')] })
  const quiet = connection('cmp_quiet', 'Quiet')
  const cases: Array<{
    name: string
    connections: CompanionConnection[]
    list?: Reply
    agents?: Reply
    expect: (page: Page) => Promise<void>
  }> = [
    {
      name: 'empty',
      connections: [],
      expect: (p) =>
        expect(p.locator('[data-companions-empty]')).toHaveText('This workspace has no companion connections.'),
    },
    {
      name: 'initial failure',
      connections: [bot],
      list: { status: 500, json: { error: 'internal_error', message: 'An internal error occurred.' } },
      expect: async (p) => {
        await expect(card(p).getByRole('alert')).toHaveText(/Conveyor could not read the companion connections\./)
        await expect(card(p)).not.toContainText('An internal error occurred.')
      },
    },
    {
      name: 'unreadable list',
      connections: [bot],
      list: { status: 200, json: [] },
      expect: (p) =>
        expect(card(p).getByRole('alert')).toHaveText(/Conveyor could not read the companion connections\./),
    },
    {
      name: 'roster failure',
      connections: [bot, quiet],
      agents: { status: 500, body: 'internal server error' },
      expect: async (p) => {
        await expect(p.locator('[data-roster-warning]')).toBeVisible()
        await expect(row(p, 'cmp_bot').locator('[data-companion-agents]')).toHaveText('@cached')
        await expect(row(p, 'cmp_quiet').locator('[data-companion-agents]')).toHaveText(
          'Not known, the roster read failed',
        )
      },
    },
  ]
  const server = await mockServer(page)
  for (const entry of cases) {
    server.connections = entry.connections
    server.agents = []
    server.reply = (request) => {
      if (request.method !== 'GET') return undefined
      if (request.path === companionsPath) return entry.list
      if (request.path === `${companionsPath}/agents`) return entry.agents
      return undefined
    }
    await page.goto('/w/demo/workspace')
    await expect(card(page), entry.name).toBeVisible()
    await entry.expect(page)
  }

  // A failed first read recovers with Try again.
  server.connections = [bot]
  server.reply = (request) =>
    request.method === 'GET' && request.path === companionsPath
      ? { status: 500, json: { error: 'internal_error' } }
      : undefined
  await page.goto('/w/demo/workspace')
  await expect(card(page).getByRole('alert')).toBeVisible()
  server.reply = undefined
  await card(page).getByRole('button', { name: 'Try again' }).click()
  await expect(row(page, 'cmp_bot')).toBeVisible()

  // A failed or unanswered refresh keeps the last list and says so.
  for (const failure of [{ status: 500, json: { error: 'internal_error' } }, { abort: true }] as Reply[]) {
    server.reply = (request) => (request.method === 'GET' && request.path === companionsPath ? failure : undefined)
    await card(page).getByRole('button', { name: 'Refresh companion connections' }).click()
    await expect(card(page).getByRole('alert').first()).toHaveText(
      failure.abort
        ? 'Conveyor did not get an answer, so the list can be out of date.'
        : 'Conveyor could not refresh the list. It shows the last list that it read.',
    )
    await expect(row(page, 'cmp_bot')).toBeVisible()
  }
  server.reply = undefined
  await card(page).getByRole('button', { name: 'Refresh companion connections' }).click()
  await expect(card(page).getByRole('alert')).toHaveCount(0)

  // A failed roster refresh keeps the last roster that a read returned, with
  // its own warning, not the older roster in the list record.
  server.agents = [agent(bot, 'fresh')]
  await card(page).getByRole('button', { name: 'Refresh companion connections' }).click()
  await expect(row(page, 'cmp_bot').locator('[data-companion-agents]')).toHaveText('@fresh')
  server.reply = (request) =>
    request.method === 'GET' && request.path === `${companionsPath}/agents` ? { status: 500, body: 'x' } : undefined
  await card(page).getByRole('button', { name: 'Refresh companion connections' }).click()
  await expect(page.locator('[data-roster-warning]')).toBeVisible()
  await expect(row(page, 'cmp_bot').locator('[data-companion-agents]')).toHaveText('@fresh')
  server.reply = undefined
  expect(server.unexpected).toEqual([])
})

test('distinguishes refusals, unanswered requests and unreadable success', async ({ page }) => {
  test.setTimeout(180_000)
  const bot = connection('cmp_bot', 'Bot', { webhook_url: 'https://hooks.example.test/a', webhook_configured: true })
  const server = await mockServer(page, { connections: [bot] })
  const generalText = 'Conveyor could not complete the request. Try again.'
  type Act = 'create' | 'edit' | 'rotate-token' | 'rotate-webhook' | 'revoke'
  const refusal = (status: number, error: string, extra: Record<string, unknown> = {}): Reply => ({
    status,
    json: { error, message: `server sentence for ${error}`, ...extra },
  })
  const validation = (field: string, entry: { message?: string; code?: string } = {}): Reply =>
    refusal(422, 'validation_failed', { fields: [{ field, message: 'server field text', ...entry }] })
  const signingKeyMessage = 'webhook signing encryption is not configured'
  const rows: Array<{
    name: string
    act: Act
    reply: Reply
    field?: RegExp
    message?: RegExp
    absent?: string
    refetch?: boolean
  }> = [
    {
      name: '409 name_conflict',
      act: 'create',
      reply: refusal(409, 'name_conflict'),
      field: /Another connection in this workspace has this name/,
    },
    {
      name: '409 companion_revoked',
      act: 'edit',
      reply: refusal(409, 'companion_revoked'),
      message: /This connection is revoked/,
      refetch: true,
    },
    {
      name: '404 companion_not_found',
      act: 'rotate-token',
      reply: refusal(404, 'companion_not_found'),
      message: /cannot find this connection/,
      refetch: true,
    },
    {
      name: '422 missing signing key on create',
      act: 'create',
      reply: validation('webhook_url', { code: 'signing_key_unavailable' }),
      field: /webhook signing is not set up/,
      absent: 'Use an HTTPS address of at most',
    },
    {
      name: '422 missing signing key on rotation',
      act: 'rotate-webhook',
      reply: validation('webhook_secret', { code: 'signing_key_unavailable' }),
      message: /webhook signing is not set up\. Nothing changed\./,
      absent: 'Conveyor refused the request',
    },
    {
      name: '422 signing key sentence with no code on create',
      act: 'create',
      reply: validation('webhook_url', { message: signingKeyMessage }),
      field: /Use an HTTPS address of at most/,
      absent: 'webhook signing is not set up',
    },
    {
      name: '422 signing key sentence with no code on rotation',
      act: 'rotate-webhook',
      reply: validation('webhook_secret', { message: signingKeyMessage }),
      message: /Conveyor refused the request/,
      absent: 'webhook signing is not set up',
    },
    {
      name: '422 rotation with no address',
      act: 'rotate-webhook',
      reply: validation('webhook_url'),
      message: /no webhook address/,
    },
    {
      name: '422 ineligible owner',
      act: 'edit',
      reply: validation('owner_user_id'),
      field: /active operator of this workspace/,
    },
    { name: '422 request field', act: 'create', reply: validation('request'), message: /Conveyor refused the request/ },
    {
      name: '500 internal_error',
      act: 'create',
      reply: refusal(500, 'internal_error'),
      message: new RegExp(generalText),
    },
    {
      name: '500 plain text',
      act: 'revoke',
      reply: { status: 500, body: 'internal server error' },
      message: new RegExp(generalText),
    },
    {
      name: '400 workspace_conflict',
      act: 'revoke',
      reply: refusal(400, 'workspace_conflict'),
      message: new RegExp(generalText),
    },
    {
      name: '413 body_too_large',
      act: 'create',
      reply: refusal(413, 'body_too_large'),
      message: new RegExp(generalText),
    },
    {
      name: 'no answer on create',
      act: 'create',
      reply: { abort: true },
      message: /possibly made\. Conveyor did not try again\. If the new connection shows in the list, rotate its token/,
      refetch: true,
    },
    {
      name: 'no answer on rotation',
      act: 'rotate-token',
      reply: { abort: true },
      message: /token possibly changed/,
      refetch: true,
    },
  ]
  await openWorkspace(page)
  const open = async (act: Act) => {
    if (act === 'create') {
      await page.getByRole('button', { name: 'Add connection' }).click()
      await page.getByLabel('Name').fill('Draft name')
      await page.getByLabel('Webhook address').fill('https://hooks.example.test/draft')
      return page.getByRole('form', { name: 'Add a companion connection' })
    }
    if (act === 'edit') {
      await row(page, 'cmp_bot').getByRole('button', { name: 'Edit Bot' }).click()
      await page.getByLabel('Name').fill('Draft name')
      return page.getByRole('form', { name: 'Edit Bot' })
    }
    const button = {
      'rotate-token': 'Rotate token of Bot',
      'rotate-webhook': 'Rotate webhook secret of Bot',
      revoke: 'Revoke Bot',
    }[act]
    await row(page, 'cmp_bot').getByRole('button', { name: button }).click()
    return page.getByRole('dialog').last()
  }
  const send = async (act: Act, dialog: Locator) => {
    const name = {
      create: 'Add connection',
      edit: 'Save changes',
      'rotate-token': 'Rotate token',
      'rotate-webhook': 'Rotate webhook secret',
      revoke: 'Revoke',
    }[act]
    await dialog.getByRole('button', { name, exact: true }).click()
  }
  for (const entry of rows) {
    server.reply = (request) => (request.method === 'GET' ? undefined : entry.reply)
    const acts = server.requests.filter((request) => request.method !== 'GET').length
    const reads = companionRequests(server, 'GET').length
    const dialog = await open(entry.act)
    await send(entry.act, dialog)
    if (entry.field) await expect(dialog.locator('[data-field-error]'), entry.name).toHaveText(entry.field)
    if (entry.message) await expect(dialog.locator('[data-dialog-failure]'), entry.name).toHaveText(entry.message)
    if (entry.absent) {
      // toHaveText also matches hidden text, so the explanation must be
      // visible before the other one counts as absent.
      await expect(
        dialog.locator(entry.field ? '[data-field-error]' : '[data-dialog-failure]'),
        entry.name,
      ).toBeVisible()
      await expect(dialog, entry.name).not.toContainText(entry.absent)
    }
    await expect(dialog, entry.name).not.toContainText('server sentence')
    await expect(dialog, entry.name).not.toContainText('server field text')
    if (entry.act === 'create' || entry.act === 'edit')
      await expect(dialog.getByLabel('Name'), entry.name).toHaveValue('Draft name')
    // Conveyor never sends an act again by itself.
    expect(server.requests.filter((request) => request.method !== 'GET').length, entry.name).toBe(acts + 1)
    if (entry.refetch)
      await expect.poll(() => companionRequests(server, 'GET').length, entry.name).toBeGreaterThan(reads)
    await dialog.getByRole('button', { name: 'Cancel' }).click()
    await expect(page.getByRole('dialog'), entry.name).toHaveCount(0)
  }

  // A success answer that the card cannot read is not a refusal. The mock
  // makes the change first, then sends the bad answer. The card shows fixed
  // text, keeps no form, reads the list and the roster again, and never sends
  // the act again or shows a value or server text.
  const made = 'Conveyor made the change. The dashboard cannot read the answer.'
  const lostToken = 'The dashboard did not show the bearer token. Rotate the token to get a new one.'
  const lostWebhook =
    'The dashboard did not show the webhook signing secret. Rotate the webhook secret to get a new one.'
  const lostBoth =
    'The dashboard did not show the bearer token or the webhook signing secret. Rotate the token to get a new token. Rotate the webhook secret to get a new secret.'
  const sentinel = 'server sentence for unreadable'
  const notJSON: Reply = { status: 200, body: `{not json ${sentinel}` }
  type Applied = { status: number; json: Record<string, unknown> }
  const unreadableRows: Array<{
    name: string
    act: Act
    target?: string
    url?: string
    // Turns the answer of the applied change into the answer the card gets.
    answer: (applied: Applied) => Reply
    text: string[]
    listed?: () => Promise<void>
  }> = [
    {
      name: 'create without an address, body not JSON',
      act: 'create',
      url: '',
      answer: (applied) => ({ ...notJSON, status: applied.status }),
      text: [made, lostToken],
      listed: () => expect(row(page, 'cmp_3')).toContainText('Unread bot'),
    },
    {
      name: 'create with an address, the webhook secret missing',
      act: 'create',
      url: 'https://hooks.example.test/new',
      answer: ({ status, json }) => ({
        status,
        json: { companion: json.companion, bearer_token: json.bearer_token, message: sentinel },
      }),
      text: [made, lostBoth],
      listed: () => expect(row(page, 'cmp_3').locator('[data-companion-webhook]')).toHaveText(/\/new$/),
    },
    {
      name: 'edit that adds the first address, the secret missing',
      act: 'edit',
      target: 'cmp_plain',
      url: 'https://hooks.example.test/first',
      answer: ({ status, json }) => ({ status, json: { companion: json.companion, message: sentinel } }),
      text: [made, lostWebhook],
      listed: () => expect(row(page, 'cmp_plain').locator('[data-companion-webhook]')).toHaveText(/\/first$/),
    },
    {
      name: 'edit that replaces the address, record malformed',
      act: 'edit',
      target: 'cmp_bot',
      url: 'https://hooks.example.test/replaced',
      answer: ({ status }) => ({ status, json: { companion: { id: 'cmp_bot', name: 7 }, message: sentinel } }),
      text: [made],
      listed: () => expect(row(page, 'cmp_bot').locator('[data-companion-webhook]')).toHaveText(/\/replaced$/),
    },
    {
      name: 'token rotation, token empty',
      act: 'rotate-token',
      answer: ({ status, json }) => ({
        status,
        json: { companion: json.companion, bearer_token: '', message: sentinel },
      }),
      text: [made, lostToken],
    },
    {
      name: 'webhook secret rotation, body not JSON',
      act: 'rotate-webhook',
      answer: ({ status }) => ({ ...notJSON, status }),
      text: [made, lostWebhook],
    },
    {
      name: 'revocation, record missing',
      act: 'revoke',
      answer: ({ status }) => ({ status, json: { message: sentinel } }),
      text: [made],
      listed: () => expect(row(page, 'cmp_bot').locator('[data-companion-status]')).toHaveText('Revoked'),
    },
  ]
  const logs: string[] = []
  page.on('console', (message) => logs.push(message.text()))
  const writes = () => server.requests.filter((request) => request.method !== 'GET').length
  const gets = (path: string) =>
    server.requests.filter((request) => request.method === 'GET' && request.path === path).length
  const resetServer = () => {
    const bot2 = connection('cmp_bot', 'Bot', { webhook_url: 'https://hooks.example.test/a', webhook_configured: true })
    server.connections = [bot2, connection('cmp_plain', 'Plain bot')]
    server.agents = [agent(bot2, 'helper')]
    server.reply = undefined
  }
  // The change is made, then the bad answer goes back.
  const applyThen = (entry: (typeof unreadableRows)[number]) => (request: Recorded) => {
    if (request.method === 'GET') return undefined
    const applied = companionAnswer(server, request.method, request.path, request.body)
    if (!applied) return undefined
    return entry.answer({ status: applied.status ?? 200, json: applied.json as Record<string, unknown> })
  }
  for (const viewport of [
    { width: 375, height: 800 },
    { width: 1280, height: 800 },
  ]) {
    await page.setViewportSize(viewport)
    for (const entry of unreadableRows) {
      const name = `${entry.name} at ${viewport.width}x${viewport.height}`
      resetServer()
      await openWorkspace(page)
      await expect(row(page, 'cmp_bot').locator('[data-companion-agents]')).toHaveText('@helper')
      await page.waitForLoadState('networkidle')
      const acts = writes()
      const listReads = gets(companionsPath)
      const rosterReads = gets(`${companionsPath}/agents`)
      server.reply = applyThen(entry)
      if (entry.act === 'create') {
        await page.getByRole('button', { name: 'Add connection' }).click()
        await page.getByLabel('Name').fill('Unread bot')
        await page.getByLabel('Webhook address').fill(entry.url ?? '')
      } else if (entry.act === 'edit') {
        const target = server.connections.find((item) => item.id === entry.target) as CompanionConnection
        await row(page, target.id)
          .getByRole('button', { name: `Edit ${target.name}` })
          .click()
        await page.getByLabel('Webhook address').fill(entry.url ?? '')
      }
      const dialog = entry.act === 'create' || entry.act === 'edit' ? page.getByRole('form') : await open(entry.act)
      await send(entry.act, dialog)
      const result = page.getByRole('dialog', { name: 'Change complete' })
      await expect(result, name).toBeVisible()
      await expect(result.locator('[data-unreadable-result]'), name).toBeVisible()
      await expect(result.getByRole('heading'), name).toHaveText('Change complete')
      await expect(result.locator('p'), name).toHaveText(entry.text)
      await expect(result.getByRole('button'), name).toHaveText(['Close'])
      // The result takes the place of the act: no form, no other dialog.
      await expect(page.getByRole('dialog'), name).toHaveCount(1)
      await expect(page.getByRole('form'), name).toHaveCount(0)
      await expect(secretDialog(page), name).toHaveCount(0)
      await expect(page.locator('body'), name).not.toContainText(sentinel)
      // Both the list and the roster are read again.
      await expect.poll(() => gets(companionsPath), name).toBeGreaterThan(listReads)
      await expect.poll(() => gets(`${companionsPath}/agents`), name).toBeGreaterThan(rosterReads)
      if (entry.listed) await entry.listed()
      // The new list, a revoked record included, leaves the result open.
      await expect(result.locator('p'), name).toHaveText(entry.text)
      await result.getByRole('button', { name: 'Close' }).click()
      await expect(page.getByRole('dialog'), name).toHaveCount(0)
      await page.waitForLoadState('networkidle')
      // One write, never a second one.
      expect(writes(), name).toBe(acts + 1)
      await expectNoSecretKept(page, server)
      for (const value of [...server.issued, sentinel])
        expect(
          logs.some((line) => line.includes(value)),
          name,
        ).toBe(false)
    }

    // An unreadable answer that arrives after a switch to another workspace
    // opens no dialog there. Forward is the switch: the route change waits
    // for the answer, and the answer belongs to the workspace left behind.
    const name = `workspace switch at ${viewport.width}x${viewport.height}`
    resetServer()
    server.otherWorkspace = true
    await openWorkspace(page)
    const menu = page.getByRole('button', { name: 'Open navigation' })
    if (await menu.isVisible()) await menu.click()
    await page.getByRole('button', { name: 'Switch to Other' }).click()
    await expect(page).toHaveURL(/\/w\/other/)
    await page.evaluate(() => history.back())
    await expect(page).toHaveURL(/\/w\/demo\/workspace$/)
    await expect(row(page, 'cmp_bot')).toBeVisible()
    await page.waitForLoadState('networkidle')
    const acts = writes()
    let release: () => void = () => {}
    const held = new Promise<void>((resolve) => {
      release = resolve
    })
    server.reply = async (request) => {
      if (request.method === 'GET') return undefined
      await held
      return notJSON
    }
    const confirm = await open('rotate-token')
    await send('rotate-token', confirm)
    await expect(confirm.getByRole('button', { name: 'Rotating' }), name).toBeDisabled()
    await page.evaluate(() => history.forward())
    release()
    await expect(page, name).toHaveURL(/\/w\/other/)
    await page.waitForLoadState('networkidle')
    await expect(page.getByRole('dialog'), name).toHaveCount(0)
    await expect(page.locator('[data-unreadable-result]'), name).toHaveCount(0)
    expect(writes(), name).toBe(acts + 1)
    // The change stream of Other fails on this fake server and reconnects on
    // a timer. Leave Other before the fake server stops answering for it, so
    // a late reconnect cannot reach the server as an unexpected request.
    await openWorkspace(page)
    server.otherWorkspace = false
    server.foreign = []
  }
  resetServer()
  await page.setViewportSize({ width: 1280, height: 720 })
  await openWorkspace(page)

  // The client counts code points: 120 emoji (240 UTF-16 units) pass, 121 fail.
  const emoji = '\u{1F680}'
  const limits = [
    { name: emoji.repeat(121), url: '', error: 'Use at most 120 characters in the name.' },
    {
      name: 'Long URL',
      url: `https://h.test/${'u'.repeat(2049 - 15)}`,
      error: 'Use at most 2,048 characters in the webhook address.',
    },
    { name: `  ${emoji.repeat(120)}  `, url: `https://h.test/${'u'.repeat(2048 - 15)}`, error: '' },
  ]
  server.reply = undefined
  for (const entry of limits) {
    await page.getByRole('button', { name: 'Add connection' }).click()
    const form = page.getByRole('form', { name: 'Add a companion connection' })
    await form.getByLabel('Name').fill(entry.name)
    await form.getByLabel('Webhook address').fill(entry.url)
    await form.getByRole('button', { name: 'Add connection' }).click()
    if (entry.error) {
      await expect(form.locator('[data-field-error]')).toHaveText(entry.error)
      await form.getByRole('button', { name: 'Cancel' }).click()
    } else {
      await expect(secretDialog(page)).toBeVisible()
      expect(companionRequests(server, 'POST').at(-1)?.body).toMatchObject({ name: emoji.repeat(120) })
      await secretDialog(page).getByRole('button', { name: 'Done' }).click()
    }
  }

  // HTTP 401 (plain text) and the concealed workspace answer read the
  // identity again and hide the card, even while the identity still grants.
  for (const reply of [{ status: 401, body: 'unauthorized' }, refusal(404, 'workspace_not_found')] as Reply[]) {
    await page.goto('/w/demo/workspace')
    await expect(card(page)).toBeVisible()
    const reads = server.identityReads
    server.reply = (request) => (request.method === 'GET' ? undefined : reply)
    const dialog = await open('edit')
    await send('edit', dialog)
    await expect(page.getByRole('dialog')).toHaveCount(0)
    await expect(card(page)).toHaveCount(0)
    await expect.poll(() => server.identityReads).toBeGreaterThan(reads)
  }

  // A refused read hides the card once. When the capability goes and comes
  // back, the old refusals in the cache do not hide it again.
  server.reply = undefined
  await page.goto('/w/demo/workspace')
  await expect(row(page, 'cmp_bot')).toBeVisible()
  // Both reads are refused: the roster read first, then the list read after
  // the card is hidden. Each cached refusal applies once.
  let rosterRefused: () => void = () => {}
  const rosterAnswered = new Promise<void>((resolve) => {
    rosterRefused = resolve
  })
  server.reply = async (request) => {
    if (request.method !== 'GET') return undefined
    if (request.path === `${companionsPath}/agents`) {
      rosterRefused()
      return { status: 401, body: 'unauthorized' }
    }
    if (request.path !== companionsPath) return undefined
    await rosterAnswered
    await expect(card(page)).toHaveCount(0)
    return { status: 401, body: 'unauthorized' }
  }
  const listRefused = page.waitForResponse(
    (response) => new URL(response.url()).pathname === companionsPath && response.status() === 401,
  )
  await card(page).getByRole('button', { name: 'Refresh companion connections' }).click()
  await listRefused
  await expect(card(page)).toHaveCount(0)
  server.role = 'viewer'
  await invalidate(page, ['caller-identity', workspace])
  await expect(page.getByRole('tab', { name: 'General' })).toHaveCount(0)
  server.role = 'operator'
  server.reply = undefined
  // The card stays after its new reads succeed, not only for one render.
  const relisted = page.waitForResponse(
    (response) => new URL(response.url()).pathname === companionsPath && response.status() === 200,
  )
  await invalidate(page, ['caller-identity', workspace])
  await relisted
  await expect(row(page, 'cmp_bot')).toBeVisible()
  await expect(card(page).getByRole('alert')).toHaveCount(0)
  await page.waitForLoadState('networkidle')
  await expect(row(page, 'cmp_bot')).toBeVisible()
  expect(server.unexpected).toEqual([])
})

test('keeps one-time values through Escape and outside clicks until Done', async ({ page }) => {
  test.setTimeout(90_000)
  const server = await mockServer(page)
  const inDialog = () =>
    secretDialog(page).evaluate((node) =>
      (node.closest('[role="dialog"]') as HTMLElement).contains(document.activeElement),
    )
  // Escape and a click outside the panel leave the same value, its Copy
  // control, and keyboard focus inside the dialog.
  const expectKept = async (name: string, value: string) => {
    const shown = secretDialog(page).locator('[data-secret-value="Bearer token"]')
    await expect(shown, name).toHaveText(value)
    // Focus is checked at once, before a Tab could hide a lost focus.
    expect(await inDialog(), name).toBe(true)
    for (let step = 0; step < 6; step++) await page.keyboard.press('Tab')
    expect(await inDialog(), `${name}, Tab`).toBe(true)
    for (let step = 0; step < 6; step++) await page.keyboard.press('Shift+Tab')
    expect(await inDialog(), `${name}, Shift+Tab`).toBe(true)
    await secretDialog(page).getByRole('button', { name: 'Copy bearer token' }).click()
    expect(await page.evaluate(() => navigator.clipboard.readText()), name).toBe(value)
    await page.evaluate(() => navigator.clipboard.writeText(''))
  }
  for (const viewport of [
    { width: 375, height: 800 },
    { width: 1280, height: 800 },
  ]) {
    const size = `${viewport.width}x${viewport.height}`
    server.connections = [
      connection('cmp_bot', 'Bot', { webhook_url: 'https://hooks.example.test/a', webhook_configured: true }),
    ]
    server.reply = undefined
    await page.setViewportSize(viewport)
    // An entry before the page, so a step back is a route change.
    await page.goto('/w/demo/workspace?from=start')
    await expect(card(page)).toBeVisible()
    const menu = page.getByRole('button', { name: 'Open navigation' })
    if (await menu.isVisible()) await menu.click()
    await page.getByRole('link', { name: 'Workspace' }).click()
    await expect(page).toHaveURL(/\/w\/demo\/workspace$/)
    await expect(card(page)).toBeVisible()

    await row(page, 'cmp_bot').getByRole('button', { name: 'Rotate token of Bot' }).click()
    const answered = page.waitForResponse((response) => response.url().endsWith('/rotate-token'))
    await page.getByRole('dialog').getByRole('button', { name: 'Rotate token' }).click()
    await answered
    const value = server.issued.at(-1) as string
    const shown = secretDialog(page).locator('[data-secret-value="Bearer token"]')
    await expect(shown).toHaveText(value)
    // A list read that succeeds, then one that fails, keeps the value.
    const reads = companionRequests(server, 'GET').length
    await invalidate(page, ['companions', workspace])
    await expect.poll(() => companionRequests(server, 'GET').length).toBeGreaterThan(reads)
    await expect(shown, size).toHaveText(value)
    server.reply = (request) =>
      request.method === 'GET' ? { status: 500, json: { error: 'internal_error' } } : undefined
    await invalidate(page, ['companions', workspace])
    await expect(card(page).getByRole('alert').first()).toBeVisible()
    await expect(shown, size).toHaveText(value)
    server.reply = undefined

    // While the values show, Escape and a click outside change nothing.
    await page.keyboard.press('Escape')
    await expectKept(`Escape at ${size}`, value)
    await page.mouse.click(5, 5)
    await expectKept(`click outside at ${size}`, value)

    // On the leave question, Escape and a click outside mean Stay.
    const leave = page.getByRole('dialog', { name: 'Leave this page' })
    for (const [name, stay] of [
      ['Escape on the leave question', () => page.keyboard.press('Escape')],
      ['click outside on the leave question', () => page.mouse.click(5, 5)],
    ] as Array<[string, () => Promise<void>]>) {
      await page.evaluate(() => history.back())
      await expect(leave, name).toBeVisible()
      await stay()
      await expect(leave, name).toHaveCount(0)
      await expect(page, name).toHaveURL(/\/w\/demo\/workspace$/)
      await expectKept(`${name} at ${size}`, value)
    }

    // Done erases the values, and a later read does not bring them back.
    await secretDialog(page).getByRole('button', { name: 'Done' }).click()
    await expect(secretDialog(page), size).toHaveCount(0)
    await invalidate(page, ['companions', workspace])
    await expect(card(page).getByRole('alert')).toHaveCount(0)
    await expect(secretDialog(page), size).toHaveCount(0)
    await expectNoSecretKept(page, server)
  }
  expect(server.unexpected).toEqual([])
})

test('a route change asks first, and a lost capability keeps only the secret already shown', async ({ page }) => {
  const plain = connection('cmp_plain', 'Plain bot')
  const hooked = connection('cmp_hooked', 'Hooked bot', {
    webhook_url: 'https://hooks.example.test/a',
    webhook_configured: true,
  })
  const server = await mockServer(page, { connections: [plain, hooked] })
  const origins: Array<{ origin: string; act: () => Promise<void> }> = [
    {
      origin: 'create',
      act: async () => {
        await page.getByRole('button', { name: 'Add connection' }).click()
        await page.getByLabel('Name').fill(`New ${server.connections.length}`)
        await page.getByRole('form').getByRole('button', { name: 'Add connection' }).click()
      },
    },
    {
      origin: 'token',
      act: async () => {
        await row(page, 'cmp_hooked').getByRole('button', { name: 'Rotate token of Hooked bot' }).click()
        await page.getByRole('dialog').getByRole('button', { name: 'Rotate token' }).click()
      },
    },
    {
      origin: 'webhook',
      act: async () => {
        await row(page, 'cmp_hooked').getByRole('button', { name: 'Rotate webhook secret of Hooked bot' }).click()
        await page.getByRole('dialog').getByRole('button', { name: 'Rotate webhook secret' }).click()
      },
    },
    {
      origin: 'edit',
      act: async () => {
        await row(page, 'cmp_plain').getByRole('button', { name: 'Edit Plain bot' }).click()
        await page.getByLabel('Webhook address').fill('https://hooks.example.test/first')
        await page.getByRole('button', { name: 'Save changes' }).click()
      },
    },
  ]
  // A route change with a secret on the screen asks first. Stay keeps the
  // secret and the address; Leave erases it and goes.
  await page.goto('/w/demo/workspace?from=start')
  await page.getByRole('link', { name: 'Workspace' }).click()
  await expect(page).toHaveURL(/\/w\/demo\/workspace$/)
  await expect(card(page)).toBeVisible()
  await origins[1].act()
  await expect(secretDialog(page)).toBeVisible()
  await page.evaluate(() => history.back())
  const leave = page.getByRole('dialog', { name: 'Leave this page' })
  await leave.getByRole('button', { name: 'Stay on this page' }).click()
  await expect(page).toHaveURL(/\/w\/demo\/workspace$/)
  await expect(secretDialog(page)).toBeVisible()
  await page.evaluate(() => history.back())
  await leave.getByRole('button', { name: 'Leave and erase the values' }).click()
  await expect(page).toHaveURL(/from=start/)
  await expect(secretDialog(page)).toHaveCount(0)
  // The page scroll lock ends with the dialog.
  expect(await page.evaluate(() => document.body.style.overflow)).not.toBe('hidden')

  // A route change during a request waits for the answer, then asks.
  await page.getByRole('link', { name: 'Workspace' }).click()
  let release: () => void = () => {}
  const held = new Promise<void>((resolve) => {
    release = resolve
  })
  server.reply = async (request) => {
    if (request.method === 'GET') return undefined
    await held
    return undefined
  }
  await row(page, 'cmp_hooked').getByRole('button', { name: 'Rotate token of Hooked bot' }).click()
  await page.getByRole('dialog').getByRole('button', { name: 'Rotate token' }).click()
  await expect(page.getByRole('dialog').getByRole('button', { name: 'Rotating' })).toBeDisabled()
  await page.keyboard.press('Escape')
  await expect(page.getByRole('dialog').getByRole('status')).toHaveText(
    'Wait for Conveyor to answer before you close this dialog.',
  )
  await page.evaluate(() => history.back())
  // The page stays while the request waits for its answer.
  await expect(page.getByRole('dialog').getByRole('button', { name: 'Rotating' })).toBeVisible()
  await expect(leave).toHaveCount(0)
  release()
  await expect(leave).toBeVisible()
  await leave.getByRole('button', { name: 'Leave and erase the values' }).click()
  await expect(page).toHaveURL(/from=start/)
  expect(await page.evaluate(() => document.body.style.overflow)).not.toBe('hidden')
  server.reply = undefined

  // For every origin, a lost capability or a failed identity read hides the
  // card and every control behind the dialog. Copy and Done still work, and
  // the value never returns, also after the capability returns.
  for (const [index, entry] of origins.entries()) {
    server.role = 'operator'
    server.identityFails = false
    await page.goto('/w/demo/workspace')
    await expect(card(page)).toBeVisible()
    await entry.act()
    const dialog = secretDialog(page)
    await expect(dialog, entry.origin).toHaveAttribute('data-secret-dialog', entry.origin)
    const value = server.issued.at(-1) as string
    if (index % 2 === 0) server.role = 'viewer'
    else server.identityFails = true
    await invalidate(page, ['caller-identity', workspace])
    await expect(card(page), entry.origin).toHaveCount(0)
    await expect(page.getByRole('button', { name: 'Add connection' })).toHaveCount(0)
    await expect(dialog.locator('[data-secret-value]').last()).toHaveText(value)
    await dialog
      .getByRole('button', { name: /^Copy / })
      .last()
      .click()
    expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(value)
    const reads = companionRequests(server).length
    await dialog.getByRole('button', { name: 'Done' }).click()
    await expect(dialog).toHaveCount(0)
    server.role = 'operator'
    server.identityFails = false
    await invalidate(page, ['caller-identity', workspace])
    await expect(card(page), entry.origin).toBeVisible()
    await expect(secretDialog(page)).toHaveCount(0)
    await page.evaluate(() => navigator.clipboard.writeText(''))
    expect(companionRequests(server).length).toBeGreaterThanOrEqual(reads)
  }
  await expectNoSecretKept(page, server)
  expect(server.unexpected).toEqual([])
})

test('every dialog fits and keeps its controls reachable at 375 x 480 and 1280 x 800', async ({ page }) => {
  const longName = 'L'.repeat(120)
  const longURL = `https://hooks.example.test/${'x'.repeat(2000)}`
  const bot = connection('cmp_bot', longName, { webhook_url: longURL, webhook_configured: true })
  const server = await mockServer(page, { connections: [bot] })
  for (const viewport of [
    { width: 375, height: 480 },
    { width: 1280, height: 800 },
  ]) {
    await page.setViewportSize(viewport)
    await openWorkspace(page)
    await noHorizontalOverflow(page)

    const add = page.getByRole('button', { name: 'Add connection' })
    await add.click()
    let dialog = page.getByRole('dialog')
    await page.getByLabel('Name').fill(longName)
    await noHorizontalOverflow(page)
    // Tab and Shift-Tab stay inside the dialog.
    for (let step = 0; step < 25; step++) await page.keyboard.press('Tab')
    expect(await dialog.evaluate((node) => node.contains(document.activeElement))).toBe(true)
    for (let step = 0; step < 5; step++) await page.keyboard.press('Shift+Tab')
    expect(await dialog.evaluate((node) => node.contains(document.activeElement))).toBe(true)
    for (const name of ['Add connection', 'Cancel'])
      await expectReachable(page, dialog, dialog.getByRole('button', { name, exact: true }))
    await page.keyboard.press('Escape')
    await expect(dialog).toHaveCount(0)
    await expect(add).toBeFocused()

    await row(page, 'cmp_bot')
      .getByRole('button', { name: `Edit ${longName}` })
      .click()
    dialog = page.getByRole('dialog')
    await noHorizontalOverflow(page)
    for (const name of ['Save changes', 'Cancel'])
      await expectReachable(page, dialog, dialog.getByRole('button', { name, exact: true }))
    await expectReachable(page, dialog, dialog.getByLabel('Owner'))
    await page.keyboard.press('Escape')

    for (const [button, action] of [
      [`Revoke ${longName}`, 'Revoke'],
      [`Rotate token of ${longName}`, 'Rotate token'],
    ]) {
      await row(page, 'cmp_bot').getByRole('button', { name: button }).click()
      dialog = page.getByRole('dialog')
      await noHorizontalOverflow(page)
      for (const name of [action, 'Cancel'])
        await expectReachable(page, dialog, dialog.getByRole('button', { name, exact: true }))
      if (action === 'Revoke') await page.keyboard.press('Escape')
    }
    await dialog.getByRole('button', { name: 'Rotate token', exact: true }).click()
    dialog = secretDialog(page)
    await expect(dialog).toBeVisible()
    await noHorizontalOverflow(page)
    for (const name of ['Copy bearer token', 'Done'])
      await expectReachable(page, dialog, dialog.getByRole('button', { name, exact: true }))
    await dialog.getByRole('button', { name: 'Done' }).click()
  }
  expect(server.unexpected).toEqual([])
})

test('the built dashboard renders the card and creates a connection', { tag: '@built-dashboard' }, async ({ page }) => {
  const server = await mockServer(page, { connections: [connection('cmp_bot', 'Bot')] })
  await openWorkspace(page)
  await expect(row(page, 'cmp_bot')).toContainText('Bot')
  await page.getByRole('button', { name: 'Add connection' }).click()
  await page.getByLabel('Name').fill('Built bot')
  const answered = page.waitForResponse((response) => response.request().method() === 'POST')
  await page.getByRole('form').getByRole('button', { name: 'Add connection' }).click()
  await answered
  await expect(secretDialog(page).locator('[data-secret-value="Bearer token"]')).toHaveText(
    server.issued.at(-1) as string,
  )
  await secretDialog(page).getByRole('button', { name: 'Done' }).click()
  await expect(secretDialog(page)).toHaveCount(0)
  await expect(row(page, 'cmp_2')).toContainText('Built bot')
  expect(server.unexpected).toEqual([])
})

// The visual check (AGENTS.md, UI changes). It runs only when
// CONVEYOR_VISUAL_CHECK_DIR names a directory outside the checkout, so CI
// skips it and no screenshot reaches the repository. Every value is
// synthetic.
test.describe('visual check', () => {
  const outputDir = process.env.CONVEYOR_VISUAL_CHECK_DIR
  test.skip(!outputDir, 'set CONVEYOR_VISUAL_CHECK_DIR to capture the visual check')

  async function capture(page: Page, name: string, width: number, height: number) {
    const dir = outputDir as string
    mkdirSync(dir, { recursive: true })
    await page.evaluate(() =>
      Promise.all(document.getAnimations().map((animation) => animation.finished.catch(() => undefined))),
    )
    await noHorizontalOverflow(page)
    await page.screenshot({ path: join(dir, `companions-${name}-${width}x${height}.png`), fullPage: height !== 480 })
  }

  test('companions card, dialogs, refusals, secret display, and unreadable result', async ({ page }) => {
    test.setTimeout(180_000)
    const bot = connection('cmp_bot', 'Release bot', {
      capabilities: ['forum_participate', 'claim_work'],
      allowed_stages: ['implement', 'review'],
      subscribed_event_types: ['work_order.claimable', 'gate.resolved'],
      webhook_url: 'https://hooks.example.test/release',
      webhook_configured: true,
      last_delivery_http_status: 204,
      last_delivery_at: '2026-12-11T10:00:00Z',
    })
    const failing = connection('cmp_failing', 'Night shift', {
      webhook_url: 'https://hooks.example.test/night',
      webhook_configured: true,
      last_delivery_error_class: 'timeout',
      last_delivery_at: '2026-12-11T11:00:00Z',
    })
    const revoked = connection('cmp_revoked', 'Old bot', { status: 'revoked', revoked_at: '2026-12-10T09:00:00Z' })
    const server = await mockServer(page, {
      connections: [bot, failing, revoked],
      agents: [agent(bot, 'builder'), agent(bot, 'reviewer')],
    })
    for (const [width, height] of [
      [375, 800],
      [375, 480],
      [1280, 800],
    ]) {
      await page.setViewportSize({ width, height })
      // An entry before the page, so a step back is a route change.
      await page.goto('/w/demo/workspace?from=visual')
      await expect(card(page)).toBeVisible()
      const menu = page.getByRole('button', { name: 'Open navigation' })
      if (await menu.isVisible()) await menu.click()
      await page.getByRole('link', { name: 'Workspace' }).click()
      await expect(page).toHaveURL(/\/w\/demo\/workspace$/)
      await expect(card(page)).toBeVisible()
      if (height !== 480) {
        await card(page)
          .getByRole('heading', { name: 'Companions' })
          .evaluate((node) => node.scrollIntoView({ block: 'start' }))
        await capture(page, 'list', width, height)
      }
      await page.getByRole('button', { name: 'Add connection' }).click()
      await capture(page, 'create', width, height)
      server.reply = (request) =>
        request.method === 'POST'
          ? {
              status: 422,
              json: {
                error: 'validation_failed',
                message: 'A request field is not valid.',
                fields: [
                  {
                    field: 'webhook_url',
                    message: 'webhook signing encryption is not configured',
                    code: 'signing_key_unavailable',
                  },
                ],
              },
            }
          : undefined
      await page.getByLabel('Name').fill('New bot')
      await page.getByLabel('Webhook address').fill('https://hooks.example.test/new')
      await page.getByRole('form').getByRole('button', { name: 'Add connection' }).click()
      await expect(page.locator('[data-field-error]')).toBeVisible()
      await expect(page.locator('[data-field-error]')).toHaveText(/webhook signing is not set up/)
      await page.locator('[data-field-error]').scrollIntoViewIfNeeded()
      await capture(page, 'create-refusal', width, height)
      server.reply = undefined
      await page.getByRole('button', { name: 'Cancel' }).click()
      await row(page, 'cmp_bot').getByRole('button', { name: 'Edit Release bot' }).click()
      await capture(page, 'edit', width, height)
      await page.keyboard.press('Escape')
      await row(page, 'cmp_bot').getByRole('button', { name: 'Revoke Release bot' }).click()
      await capture(page, 'revoke', width, height)
      await page.keyboard.press('Escape')
      await row(page, 'cmp_bot').getByRole('button', { name: 'Rotate webhook secret of Release bot' }).click()
      await capture(page, 'rotate', width, height)
      await page.getByRole('dialog').getByRole('button', { name: 'Rotate webhook secret' }).click()
      await expect(secretDialog(page)).toBeVisible()
      await capture(page, 'secret-rotation', width, height)
      await secretDialog(page).getByRole('button', { name: 'Done' }).click()
      await page.getByRole('button', { name: 'Add connection' }).click()
      await page.getByLabel('Name').fill(`Hook bot ${width}x${height}`)
      await page.getByLabel('Webhook address').fill('https://hooks.example.test/hook')
      await page.getByRole('form').getByRole('button', { name: 'Add connection' }).click()
      await expect(secretDialog(page)).toBeVisible()
      await capture(page, 'secret-create', width, height)
      // Escape and a click outside keep the values and the focus.
      await page.keyboard.press('Escape')
      await page.mouse.click(5, 5)
      await expect(secretDialog(page)).toBeVisible()
      await expectReachable(page, secretDialog(page), secretDialog(page).getByRole('button', { name: 'Done' }))
      await capture(page, 'secret-kept', width, height)
      await page.evaluate(() => history.back())
      const leave = page.getByRole('dialog', { name: 'Leave this page' })
      await expect(leave).toBeVisible()
      await capture(page, 'secret-leave', width, height)
      await leave.getByRole('button', { name: 'Stay on this page' }).click()
      await secretDialog(page).getByRole('button', { name: 'Done' }).click()
      // Conveyor makes the connection, and the card cannot read the answer.
      server.reply = (request) => {
        if (request.method === 'GET') return undefined
        const applied = companionAnswer(server, request.method, request.path, request.body)
        return applied ? { status: applied.status ?? 200, body: '{not json' } : undefined
      }
      await page.getByRole('button', { name: 'Add connection' }).click()
      await page.getByLabel('Name').fill(`Lost bot ${width}x${height}`)
      await page.getByLabel('Webhook address').fill('https://hooks.example.test/lost')
      await page.getByRole('form').getByRole('button', { name: 'Add connection' }).click()
      const result = page.getByRole('dialog', { name: 'Change complete' })
      await expect(result).toBeVisible()
      await expectReachable(page, result, result.getByRole('button', { name: 'Close' }))
      await capture(page, 'unreadable-result', width, height)
      server.reply = undefined
      await result.getByRole('button', { name: 'Close' }).click()
    }
    expect(server.unexpected).toEqual([])
  })
})
