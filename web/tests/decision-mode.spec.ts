// The decision mode section of the Workspace, crate and full task pages. A fake
// server answers in the shape internal/httpapi/decision_modes.go writes and
// resolves the levels itself, because the dashboard only shows what it is served.
// The Go handler tests prove the server and its permissions.
import { mkdirSync } from 'node:fs'
import { join } from 'node:path'
import { expect, type Page } from '@playwright/test'
import type { QueryClient } from '@tanstack/react-query'
import type { DecisionMode, DecisionModeLevel, DecisionModeSetting, TaskApprovalDefaults } from '../src/lib/api'
import type { CrateDetail, Decision } from '../src/lib/types'
import { withLine } from './crate-line-fixtures'
import { boundedView, type CompleteActivity, test } from './helpers/bounded-detail'
import { callerIdentity } from './helpers/caller-identity'
import { serveNextActionsFromActivity } from './helpers/next-action-stub'

const createdAt = '2026-12-01T09:00:00Z'
const taskId = '261201-aaaaaa'
const crateId = 'crate-261201-bbbbbb'

const pages: Record<DecisionModeLevel, string> = {
  workspace: '/w/demo/workspace',
  crate: `/w/demo/crates/${crateId}`,
  task: `/w/demo/tasks/${taskId}/full`,
}

const configDocument = {
  workspace: 'demo',
  max_bounces: 3,
  work_order_queue_timeout: '24h',
  stage_timeouts: { spec: '30m', implement: '4h', review: '1h' },
  review: { seats: [{}] },
  execution: { default_plan_state: 'needed', merge_approval: true },
  repos: [{ name: 'app', url: 'https://github.com/acme/app.git', github: 'acme/app', base: 'main' }],
  monitor: { enabled: false, repositories: [], poll_interval: '1m', startup_window: '24h' },
}

const crate: CrateDetail = {
  id: crateId,
  name: 'Checkout release',
  target_date: null,
  branch: null,
  state: 'open',
  shipped: false,
  created_by: 'usr_operator',
  created_at: createdAt,
  closed_at: null,
  open_task_count: 0,
  merged_task_count: 0,
  total_task_count: 0,
  reply_link: null,
  requirements: [],
  undeclared_requirements: [],
  tasks: [],
}

const insight = withLine({
  tasks: [],
  branches: [],
  whereabouts: [],
  progress: {
    daily: [],
    forecast: null,
    weekly: [],
    delivered: 0,
    total: 0,
    open: 0,
    throughput_per_week: 0,
    median_cycle_seconds: null,
    status_mix: { delivered: 0, closed: 0, open: [] },
  },
  first_review: { approved: 0, reviewed: 0 },
  forecast_days_before_target: null,
  span: { start: createdAt, end: createdAt },
})

const activity: CompleteActivity = {
  task: {
    id: taskId,
    workspace: 'demo',
    source: 'operator',
    title: 'Add a retry to the payment step',
    body: 'The payment step tries again after a lost connection.',
    class: 'feature',
    level: 'task',
    plan_state: 'not_required',
    merge_approval: true,
    policy_version: 1,
    policy_contract: {
      max_bounces: 3,
      stage_timeouts: { spec: '30m', implement: '4h', review: '1h' },
      review: { seats: [{}] },
      refresh_review: 'delta',
    },
    repo: 'app',
    base_branch: 'main',
    branch: `conveyor/task-${taskId}`,
    state: 'running',
    next_stage: 'implement',
    context: {},
    created_at: createdAt,
  },
  events: [],
  work_orders: [],
  jobs: [],
  interventions: [],
  attachments: [],
  verification_evidence: [],
  summaries: {},
}

type Choices = Record<DecisionModeLevel, DecisionMode | null>

// The workspace of this file asks for both approvals in Ask and keeps the
// Auto and Product-only defaults, which leave both off.
function defaultsOf(mode: DecisionMode): TaskApprovalDefaults {
  return mode === 'ask'
    ? { plan_state: 'needed', merge_approval: true }
    : { plan_state: 'not_required', merge_approval: false }
}

function decision(id: string, fields: Partial<Decision>): Decision {
  return {
    id,
    statement: `${id} states the whole rule for engineers.`,
    context: '',
    alternatives_rejected: '',
    status: 'proposed',
    origin: 'implementation_deliberation',
    author_kind: 'factory',
    owner_kind: 'factory',
    lifecycle: 'pending',
    sweep: { clean: true, entries: [] },
    workspace: 'demo',
    created_at: createdAt,
    ...fields,
  }
}

// A maintainer who also holds confirm_documents: the person can change a mode
// but cannot manage the workspace.
const confirmerCapabilities = [
  'claim_work',
  'confirm_documents',
  'create_tasks',
  'manage_reference_documents',
  'operate_gates',
  'propose_documents',
  'recover_work',
  'request_changes',
  'set_assignee',
  'view_workspace',
]

type Role = 'viewer' | 'operator' | 'confirmer'

async function mockServer(page: Page, role: Role, initial: Partial<Choices> = {}) {
  const state = {
    // The caller's role can change, and the identity read can fail, when the
    // page reads the identity again.
    role,
    failIdentity: false,
    choices: { workspace: null, crate: null, task: null, ...initial } as Choices,
    writes: [] as { path: string; body: unknown; proof: string | undefined }[],
    failReads: false,
    // Holds each write until it settles, then answers with a failure if set.
    hold: undefined as Promise<void> | undefined,
    failWrites: false,
    decisions: [] as Decision[],
    failDecisions: false,
    // The origin_task_id of each decision list read, or null for an unfiltered read.
    decisionFilters: [] as (string | null)[],
  }
  const served = (level: DecisionModeLevel): DecisionModeSetting => {
    const above: DecisionModeLevel[] = {
      task: ['task', 'crate', 'workspace'],
      crate: ['crate', 'workspace'],
      workspace: ['workspace'],
    }[level] as DecisionModeLevel[]
    const source = above.find((candidate) => state.choices[candidate])
    return {
      mode: state.choices[level],
      effective_mode: (source && state.choices[source]) ?? 'ask',
      source: source ?? 'default',
      ...(level === 'task' ? {} : { task_defaults: defaultsOf((source && state.choices[source]) ?? 'ask') }),
    }
  }
  await serveNextActionsFromActivity(page)
  await page.addInitScript(() => localStorage.setItem('conveyor-workspace', 'demo'))
  await page.route('**/v1/**', async (route) => {
    const request = route.request()
    const url = new URL(request.url())
    const path = url.pathname
    const level = /^\/v1\/(workspace|crate|task)s\/[^/]+\/decision-mode$/.exec(path)?.[1] as
      | DecisionModeLevel
      | undefined
    if (level && request.method() === 'PUT') {
      const body = request.postDataJSON() as { mode: DecisionMode | null }
      state.writes.push({ path, body, proof: request.headers()['x-conveyor-csrf'] })
      await state.hold
      if (state.failWrites) return route.fulfill({ status: 500, body: 'internal server error' })
      state.choices[level] = body.mode
      return route.fulfill({ json: served(level) })
    }
    if (level) {
      return state.failReads
        ? route.fulfill({ status: 500, body: 'internal server error' })
        : route.fulfill({ json: served(level) })
    }
    if (path === '/v1/decisions') {
      // Like the server, origin_task_id narrows the rows and the total.
      const originTaskId = url.searchParams.get('origin_task_id')
      state.decisionFilters.push(originTaskId)
      const rows =
        originTaskId === null ? state.decisions : state.decisions.filter((d) => d.origin_task_id === originTaskId)
      return state.failDecisions
        ? route.fulfill({ status: 500, body: 'internal server error' })
        : route.fulfill({ json: rows, headers: { 'X-Conveyor-Total': String(rows.length) } })
    }
    if (path === '/v1/me' && state.failIdentity) return route.fulfill({ status: 500, body: 'internal server error' })
    if (path === '/v1/me')
      return route.fulfill({
        json: callerIdentity(
          state.role === 'confirmer'
            ? { id: 'usr_confirmer', role: 'maintainer', capabilities: confirmerCapabilities }
            : { id: `usr_${state.role}`, role: state.role },
          request,
        ),
      })
    if (path === '/v1/workspaces') return route.fulfill({ json: [{ id: 'demo', name: 'Demo' }] })
    if (path === '/v1/workspace')
      return route.fulfill({
        json: { workspace: 'demo', max_bounces: 3, database: 'postgres', repos: configDocument.repos },
      })
    if (path === '/v1/workspace/config') return route.fulfill({ json: { document: configDocument, version: 1 } })
    if (path.endsWith('/verification-kits')) return route.fulfill({ json: { repositories: [] } })
    if (path.endsWith('/verification-kits/proposals'))
      return route.fulfill({ json: { items: [], total: 0, limit: 25, offset: 0 } })
    if (path.endsWith('/companions')) return route.fulfill({ json: { companions: [] } })
    if (path.endsWith('/companions/agents')) return route.fulfill({ json: { agents: [] } })
    if (path === `/v1/crates/${crateId}`) return route.fulfill({ json: crate })
    if (path === `/v1/crates/${crateId}/insight`) return route.fulfill({ json: insight })
    if (path === `/v1/crates/${crateId}/activity`) return route.fulfill({ json: { events: [] } })
    if (path === `/v1/crates/${crateId}/briefing`)
      return route.fulfill({ json: { briefing: null, fingerprint: '', can_generate: false } })
    if (path === `/v1/tasks/${taskId}/activity`) return route.fulfill({ json: boundedView(activity) })
    if (path === `/v1/tasks/${taskId}/subscription`)
      return route.fulfill({ json: { task_id: taskId, status: 'unsubscribed' } })
    if (path.endsWith('/events/stream')) return route.fulfill({ status: 204 })
    return route.fulfill({ json: [] })
  })
  return state
}

const section = (page: Page) => page.getByRole('region', { name: 'Decision mode' })
const line = (page: Page) => section(page).getByRole('button', { name: /^Decision mode/ })
const factRows = (page: Page) => section(page).locator('dl > div')

// Reads the caller's identity again, as a later page event would.
async function refreshIdentity(page: Page) {
  await page.evaluate(() =>
    (window as unknown as { __conveyorQueryClient: QueryClient }).__conveyorQueryClient.invalidateQueries({
      queryKey: ['caller-identity'],
    }),
  )
}

async function openPolicyTab(page: Page) {
  await page.getByRole('tab', { name: 'Policy' }).click()
  await expect(page.getByRole('tab', { name: 'Policy' })).toHaveAttribute('aria-selected', 'true')
}

test('each page shows the served mode and its source, and a viewer or a lost permission gets no control', async ({
  page,
}) => {
  const state = await mockServer(page, 'viewer')
  await page.goto(pages.workspace)
  await expect(section(page)).toContainText('Ask')
  await expect(section(page)).toContainText('Default')
  // A member reads the mode below the workspace summary.
  const headings = await page.locator('main').getByRole('heading').allTextContents()
  expect(headings.indexOf('demo')).toBeGreaterThan(-1)
  expect(headings.indexOf('Decision mode')).toBe(headings.indexOf('demo') + 1)
  // Ask: a person decides all three, and no text says an agent can choose.
  await expect(factRows(page)).toHaveText([
    'Routine engineeringA person decides',
    'ArchitectureA person decides',
    'Product, cost, data access, acts nobody can undoA person decides',
  ])
  await expect(section(page)).not.toContainText('Conveyor decides')
  await expect(section(page)).not.toContainText(/agents can (make|record)/i)
  await expect(section(page).getByRole('radio')).toHaveCount(0)

  state.choices.workspace = 'product_only'
  await page.goto(pages.crate)
  await expect(line(page)).toHaveAttribute('aria-expanded', 'false')
  await expect(line(page)).toContainText('Product-only')
  await expect(line(page)).toContainText('From the workspace')
  await expect(factRows(page)).toHaveCount(0)
  await line(page).click()
  await expect(factRows(page)).toHaveText([
    'Routine engineeringConveyor decides',
    'ArchitectureConveyor decides',
    'Product, cost, data access, acts nobody can undoA person decides',
  ])

  state.choices.crate = 'auto'
  await page.goto(pages.task)
  await expect(line(page)).toContainText('Auto')
  await expect(line(page)).toContainText('From the crate')
  await line(page).click()
  await expect(line(page)).toHaveAttribute('aria-expanded', 'true')
  await expect(factRows(page)).toHaveText([
    'Routine engineeringConveyor decides',
    'ArchitectureA person decides',
    'Product, cost, data access, acts nobody can undoA person decides',
  ])
  await expect(section(page).getByRole('radio')).toHaveCount(0)
  await expect(section(page).getByRole('button')).toHaveCount(1)

  // A person with an unsaved choice loses the permission, or its read fails.
  // The card drops the choice and shows only the effective mode and its facts.
  // The workspace case is a member who can confirm decisions but not manage the
  // workspace, so the same card stays on the page.
  state.choices = { workspace: 'auto', crate: null, task: null }
  const cases: Array<{ level: 'workspace' | 'crate' | 'task'; role: Role; loss: 'failed read' | 'viewer' }> = [
    { level: 'workspace', role: 'confirmer', loss: 'failed read' },
    { level: 'workspace', role: 'confirmer', loss: 'viewer' },
    { level: 'task', role: 'operator', loss: 'failed read' },
    { level: 'task', role: 'operator', loss: 'viewer' },
    { level: 'crate', role: 'operator', loss: 'failed read' },
    { level: 'crate', role: 'operator', loss: 'viewer' },
  ]
  for (const { level, role, loss } of cases) {
    const name = `${level}, ${loss}`
    state.role = role
    state.failIdentity = false
    await page.goto(pages[level])
    if (level !== 'workspace') await line(page).click()
    await section(page).getByRole('radio', { name: 'Product-only' }).check()
    await expect(section(page).getByRole('button', { name: 'Save mode' }), name).toBeVisible()
    await expect(factRows(page).nth(1), name).toHaveText('ArchitectureConveyor decides')

    if (loss === 'viewer') state.role = 'viewer'
    else state.failIdentity = true
    await refreshIdentity(page)
    await expect(section(page).getByRole('radio'), name).toHaveCount(0)
    await expect(section(page).getByRole('button', { name: 'Save mode' }), name).toHaveCount(0)
    await expect(section(page).getByRole('button', { name: 'Cancel' }), name).toHaveCount(0)
    await expect(section(page), name).not.toContainText('You must adopt or dismiss')
    await expect(factRows(page), name).toHaveText([
      'Routine engineeringConveyor decides',
      'ArchitectureA person decides',
      'Product, cost, data access, acts nobody can undoA person decides',
    ])
    await expect(section(page).locator('[data-effective-mode="auto"]'), name).toBeVisible()

    // The permission comes back, and the dropped choice does not.
    state.role = role
    state.failIdentity = false
    await refreshIdentity(page)
    await expect(
      section(page).getByRole('radio', { name: level === 'workspace' ? 'Auto' : 'Inherit' }),
      name,
    ).toBeChecked()
    await expect(section(page).getByRole('button', { name: 'Save mode' }), name).toHaveCount(0)
  }
  expect(state.writes).toEqual([])
})

test('both task views show the decisions of the task in plain words and ask for nothing', async ({ page }) => {
  const state = await mockServer(page, 'operator', { workspace: 'product_only' })
  state.decisions = [
    decision('DEC-7', { origin_task_id: taskId, summary: 'A lost payment is tried again three times.' }),
    decision('DEC-8', { origin_task_id: 'another-task', summary: 'Another task chose this.' }),
    decision('DEC-9', {
      origin_task_id: taskId,
      status: 'confirmed',
      lifecycle: 'active',
      summary: 'Each try has its own record.',
    }),
  ]
  const list = page.getByRole('region', { name: 'Engineering decisions' })
  for (const view of [pages.task, pages.task.replace('/full', '')]) {
    state.decisionFilters = []
    await page.goto(view)
    await expect(list.getByRole('listitem')).toHaveCount(2)
    await expect(list.getByRole('listitem').first()).toContainText('Each try has its own record.In force now')
    await expect(list).toContainText('A lost payment is tried again three times.Not in force until its task merges')
    await expect(list).not.toContainText('Another task chose this.')
    await expect(list.getByRole('link', { name: 'Read decision DEC-7' })).toHaveAttribute(
      'href',
      '/w/demo/decisions/DEC-7',
    )
    await expect(list.getByRole('button')).toHaveCount(0)
    await expect(page.getByRole('button', { name: /^(Approve|Confirm|Merge)/ })).toHaveCount(0)
    // The task view asks the server for its own decisions and never reads the
    // whole workspace list.
    expect(state.decisionFilters.length).toBeGreaterThan(0)
    expect(state.decisionFilters.every((filter) => filter === taskId)).toBe(true)
  }

  state.failDecisions = true
  await page.reload()
  await expect(list).toContainText('The decisions of this task did not load.', { timeout: 20_000 })
  state.failDecisions = false
  await list.getByRole('button', { name: 'Try again' }).click()
  await expect(list.getByRole('listitem')).toHaveCount(2)
})

test('a person who can confirm decisions sets a mode once and then returns to the parent mode', async ({ page }) => {
  const state = await mockServer(page, 'operator', { workspace: 'auto' })
  await page.goto(pages.task)
  const card = section(page)
  await expect(card.getByRole('radio')).toHaveCount(0)
  await line(page).click()
  await expect(card.getByRole('radio')).toHaveCount(4)
  await expect(card.getByRole('radio', { name: 'Inherit' })).toBeChecked()
  await expect(card.getByRole('button', { name: 'Save mode' })).toHaveCount(0)

  let release = () => {}
  state.hold = new Promise((resolve) => {
    release = resolve
  })
  // Ask allows less than Auto, so the footer says what that asks of a person.
  await card.getByRole('radio', { name: 'Ask' }).check()
  await expect(card).toContainText('You must adopt or dismiss each waiting choice that goes beyond this mode.')
  await expect(factRows(page).first()).toHaveText('Routine engineeringA person decides')
  expect(state.writes).toEqual([])
  await card.getByRole('button', { name: 'Save mode' }).click()
  // The save is on its way, so nothing here can send it again.
  await expect(card.getByRole('button', { name: 'Saving' })).toBeDisabled()
  await expect(card.getByRole('radio', { name: 'Ask' })).toBeDisabled()
  // Closing and reopening the line keeps the save and its choice.
  await line(page).click()
  await expect(card.getByRole('radio')).toHaveCount(0)
  await line(page).click()
  await expect(card.getByRole('radio', { name: 'Ask' })).toBeChecked()
  await expect(card.getByRole('radio', { name: 'Ask' })).toBeDisabled()
  await expect(card.getByRole('button', { name: 'Saving' })).toBeDisabled()
  await expect(card.getByRole('button', { name: 'Cancel' })).toBeDisabled()
  expect(state.writes).toHaveLength(1)
  release()
  await expect(line(page)).toContainText('Set here')
  await expect(card.getByRole('button', { name: 'Save mode' })).toHaveCount(0)
  await expect(card.getByRole('radio', { name: 'Ask' })).toBeChecked()
  expect(state.writes).toHaveLength(1)

  // A refusal that comes while the line is closed shows when it opens again.
  state.hold = new Promise((resolve) => {
    release = resolve
  })
  state.failWrites = true
  await card.getByRole('radio', { name: 'Product-only' }).check()
  await card.getByRole('button', { name: 'Save mode' }).click()
  await expect(card.getByRole('button', { name: 'Saving' })).toBeDisabled()
  await line(page).click()
  await expect(card.getByRole('radio')).toHaveCount(0)
  release()
  await expect.poll(() => state.writes.length).toBe(2)
  await line(page).click()
  await expect(card.getByRole('alert')).toContainText('Conveyor did not confirm the change.')
  await expect(card.getByRole('radio', { name: 'Product-only' })).toBeChecked()
  await expect(card.locator('[data-effective-mode="ask"]')).toContainText('Set here')
  await card.getByRole('button', { name: 'Cancel' }).click()
  await expect(card.getByRole('alert')).toHaveCount(0)
  await expect(card.getByRole('radio', { name: 'Ask' })).toBeChecked()
  state.failWrites = false
  state.hold = undefined

  // The read does not say which mode the crate or workspace would give.
  await card.getByRole('radio', { name: 'Inherit' }).check()
  await expect(card).toContainText('Uses the mode of the crate or workspace')
  await expect(factRows(page)).toHaveCount(0)
  await expect(card).not.toContainText('You must adopt or dismiss')
  await card.getByRole('button', { name: 'Save mode' }).click()
  await expect(line(page)).toContainText('From the workspace')
  await expect(factRows(page)).toHaveCount(3)
  const path = `/v1/tasks/${taskId}/decision-mode`
  expect(state.writes).toEqual([
    { path, body: { mode: 'ask' }, proof: '1' },
    { path, body: { mode: 'product_only' }, proof: '1' },
    { path, body: { mode: null }, proof: '1' },
  ])
})

test('a workspace manager changes the mode in the Policy tab, apart from the settings draft', async ({ page }) => {
  const state = await mockServer(page, 'operator')
  await page.goto(pages.workspace)
  await expect(page.getByRole('tab', { name: 'General' })).toHaveAttribute('aria-selected', 'true')
  await expect(section(page)).toHaveCount(0)
  await openPolicyTab(page)
  const card = section(page)
  await expect(page.getByRole('tabpanel').getByRole('heading').first()).toHaveText('Decision mode')
  await expect(card.getByRole('radio')).toHaveCount(3)
  await expect(card.getByRole('radio', { name: 'Ask' })).toBeChecked()
  await expect(card.getByRole('button', { name: 'Save mode' })).toHaveCount(0)

  // A choice shows its facts at once and saves nothing until Save mode.
  await card.getByRole('radio', { name: 'Product-only' }).check()
  await expect(factRows(page).nth(1)).toHaveText('ArchitectureConveyor decides')
  await expect(card).not.toContainText('You must adopt or dismiss')
  await expect(page.getByText('Unsaved changes')).toHaveCount(0)
  await card.getByRole('button', { name: 'Cancel' }).click()
  await expect(card.getByRole('radio', { name: 'Ask' })).toBeChecked()
  await expect(card.getByRole('button', { name: 'Save mode' })).toHaveCount(0)
  // Choosing the saved mode again closes the footer too.
  await card.getByRole('radio', { name: 'Auto' }).check()
  await expect(card.getByRole('button', { name: 'Save mode' })).toBeVisible()
  await card.getByRole('radio', { name: 'Ask' }).check()
  await expect(card.getByRole('button', { name: 'Save mode' })).toHaveCount(0)
  expect(state.writes).toEqual([])

  await card.getByRole('radio', { name: 'Product-only' }).check()
  await card.getByRole('button', { name: 'Save mode' }).click()
  await expect(card).toContainText('Set here')
  await expect(card.getByRole('button', { name: 'Save mode' })).toHaveCount(0)
  expect(state.writes).toEqual([
    { path: '/v1/workspaces/demo/decision-mode', body: { mode: 'product_only' }, proof: '1' },
  ])
  // The mode's column of the approval grid has the stronger text, and the
  // other two columns stay faint.
  const columns = page.getByRole('heading', { name: 'New tasks wait for' }).locator('xpath=..').locator('span')
  await expect(columns).toHaveText(['Ask', 'Auto', 'Product-only'])
  await expect(columns.nth(2)).toHaveClass(/text-foreground/)
  await expect(columns.nth(2)).toHaveAttribute('aria-current', 'true')
  for (const index of [0, 1]) await expect(columns.nth(index)).toHaveClass(/text-faint/)
})

test('a member who can confirm decisions but not manage the workspace changes the mode below the summary', async ({
  page,
}) => {
  const state = await mockServer(page, 'confirmer', { workspace: 'auto' })
  await page.goto(pages.workspace)
  const card = section(page)
  await expect(card).toContainText('Set here')
  await expect(page.getByRole('tab', { name: 'Policy' })).toHaveCount(0)
  const headings = await page.locator('main').getByRole('heading').allTextContents()
  expect(headings.indexOf('demo')).toBeGreaterThan(-1)
  expect(headings.indexOf('Decision mode')).toBe(headings.indexOf('demo') + 1)
  await expect(card.getByRole('radio', { name: 'Auto' })).toBeChecked()
  await card.getByRole('radio', { name: 'Ask' }).check()
  await expect(card).toContainText('You must adopt or dismiss each waiting choice that goes beyond this mode.')
  await card.getByRole('button', { name: 'Save mode' }).click()
  await expect(card.getByRole('button', { name: 'Save mode' })).toHaveCount(0)
  expect(state.writes).toEqual([{ path: '/v1/workspaces/demo/decision-mode', body: { mode: 'ask' }, proof: '1' }])
})

test('a failed save keeps the confirmed mode, and a failed read offers another try', async ({ page }) => {
  const state = await mockServer(page, 'operator', { crate: 'auto' })
  state.failWrites = true
  await page.goto(pages.crate)
  const card = section(page)
  await line(page).click()
  await card.getByRole('radio', { name: 'Product-only' }).check()
  await card.getByRole('button', { name: 'Save mode' }).click()
  await expect(card.getByRole('alert')).toContainText('Conveyor did not confirm the change.')
  await expect(card.locator('[data-effective-mode="auto"]')).toContainText('Set here')
  await card.getByRole('button', { name: 'Cancel' }).click()
  await expect(card.getByRole('alert')).toHaveCount(0)
  await expect(card.getByRole('radio', { name: 'Auto' })).toBeChecked()

  state.failReads = true
  await page.reload()
  await expect(card).toContainText('The decision mode did not load.', { timeout: 20_000 })
  state.failReads = false
  await card.getByRole('button', { name: 'Try again' }).click()
  await expect(line(page)).toContainText('Set here')
})

// The screenshots go to the Playwright report, which CI keeps as an artifact,
// in the light and the dark theme. With CONVEYOR_VISUAL_CHECK_DIR set, the
// test also saves them there for the visual check.
test('decision mode screenshots at 320, 375 and 1280 px', async ({ page }, testInfo) => {
  test.setTimeout(180_000)
  const dir = process.env.CONVEYOR_VISUAL_CHECK_DIR
  if (dir) mkdirSync(dir, { recursive: true })
  let prefix = ''
  const attach = async (name: string) => {
    const file = `${prefix}${name}.png`
    // A pointer left over a control would show its hover state.
    await page.mouse.move(0, 0)
    const body = await page.screenshot({ animations: 'disabled', ...(dir ? { path: join(dir, file) } : {}) })
    await testInfo.attach(file, { body, contentType: 'image/png' })
  }
  // No part of the page is wider than the screen.
  const fits = async (width: number) =>
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width)
  for (const theme of ['light', 'dark'] as const) {
    await page.emulateMedia({ colorScheme: theme })
    for (const width of [320, 375, 1280]) {
      prefix = `${theme}-${width}-`
      await page.unrouteAll({ behavior: 'wait' })
      await mockServer(page, 'operator', { crate: 'product_only' })
      // A tall screen holds the whole Policy tab in one image.
      await page.setViewportSize({ width, height: width === 1280 ? 1800 : 2300 })
      await page.goto(pages.workspace)
      await openPolicyTab(page)
      await page.getByRole('radiogroup', { name: 'Risk mode' }).getByRole('radio', { name: 'Enforce' }).check()
      await expect(page.getByRole('table', { name: 'Risk tier requirements' })).toBeVisible()
      await page.evaluate(() => document.fonts.ready)
      await attach('policy-ask-enforce')
      await fits(width)
      await page.setViewportSize({ width, height: 900 })
      await section(page).getByRole('radio', { name: 'Product-only' }).check()
      await expect(section(page).getByRole('button', { name: 'Save mode' })).toBeVisible()
      await attach('decision-mode-unsaved')
      await fits(width)

      for (const level of ['task', 'crate'] as const) {
        await page.goto(pages[level])
        await line(page).scrollIntoViewIfNeeded()
        await attach(`${level}-line-closed`)
        await line(page).click()
        await section(page).getByRole('radio', { name: 'Auto' }).check()
        await section(page).getByRole('button', { name: 'Save mode' }).scrollIntoViewIfNeeded()
        await attach(`${level}-line-open`)
        await fits(width)
      }

      await page.unrouteAll({ behavior: 'wait' })
      await mockServer(page, 'viewer', { workspace: 'auto' })
      await page.goto(pages.workspace)
      await section(page).scrollIntoViewIfNeeded()
      await expect(section(page)).toContainText('Set here')
      await attach('member-view')
      await fits(width)
    }
  }
})
