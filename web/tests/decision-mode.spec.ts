// The decision mode section of the Workspace, crate and full task pages. A fake
// server answers in the shape internal/httpapi/decision_modes.go writes and
// resolves the levels itself, because the dashboard only shows what it is served.
// The Go handler tests prove the server and its permissions.
import { mkdirSync } from 'node:fs'
import { join } from 'node:path'
import { expect, type Page } from '@playwright/test'
import type { DecisionMode, DecisionModeLevel, DecisionModeSetting } from '../src/lib/api'
import type { CrateDetail } from '../src/lib/types'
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

async function mockServer(page: Page, role: 'viewer' | 'operator', initial: Partial<Choices> = {}) {
  const state = {
    choices: { workspace: null, crate: null, task: null, ...initial } as Choices,
    writes: [] as { path: string; body: unknown; proof: string | undefined }[],
    failReads: false,
    // Holds each write until it settles, then answers with a failure if set.
    hold: undefined as Promise<void> | undefined,
    failWrites: false,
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
    if (path === '/v1/me') return route.fulfill({ json: callerIdentity({ id: `usr_${role}`, role }, request) })
    if (path === '/v1/workspaces') return route.fulfill({ json: [{ id: 'demo', name: 'Demo' }] })
    if (path === '/v1/workspace')
      return route.fulfill({
        json: { workspace: 'demo', max_bounces: 3, database: 'postgres', repos: configDocument.repos },
      })
    if (path === '/v1/workspace/config') return route.fulfill({ json: { document: configDocument, version: 1 } })
    if (path.endsWith('/verification-kits')) return route.fulfill({ json: { repositories: [] } })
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

test('each page shows the served mode and its source, and a viewer gets no control', async ({ page }) => {
  const state = await mockServer(page, 'viewer')
  await page.goto(pages.workspace)
  await expect(section(page)).toContainText('Ask')
  await expect(section(page)).toContainText('Nobody set a mode, so the default applies.')
  await expect(section(page)).toContainText('Conveyor saves this choice but does not act on it yet.')

  state.choices.workspace = 'product_only'
  await page.goto(pages.crate)
  await expect(section(page)).toContainText('Product-only')
  await expect(section(page)).toContainText('Set on the workspace.')

  state.choices.crate = 'auto'
  await page.goto(pages.task)
  await expect(section(page)).toContainText('Auto')
  await expect(section(page)).toContainText('Set on the crate of this task.')
  await expect(section(page).getByRole('button')).toHaveCount(0)
  await expect(section(page).getByRole('radio')).toHaveCount(0)
})

test('a person who can confirm decisions sets a mode once and then returns to the parent mode', async ({ page }) => {
  const state = await mockServer(page, 'operator', { workspace: 'auto' })
  await page.goto(pages.task)
  const card = section(page)
  await card.getByRole('button', { name: 'Change' }).click()
  await expect(card.getByRole('radio')).toHaveCount(4)
  await expect(card.getByRole('radio', { name: 'Use the mode of its crate or workspace' })).toBeChecked()
  await expect(card.getByRole('button', { name: 'Save mode' })).toBeDisabled()

  let release = () => {}
  state.hold = new Promise((resolve) => {
    release = resolve
  })
  await card.getByRole('radio', { name: 'Ask' }).check()
  await card.getByRole('button', { name: 'Save mode' }).click()
  // The save is on its way, so nothing here can send it again.
  await expect(card.getByRole('button', { name: 'Saving' })).toBeDisabled()
  await expect(card.getByRole('radio', { name: 'Ask' })).toBeDisabled()
  release()
  await expect(card).toContainText('Set on this task.')
  await expect(card.getByRole('radio')).toHaveCount(0)

  await card.getByRole('button', { name: 'Change' }).click()
  await card.getByRole('radio', { name: 'Use the mode of its crate or workspace' }).check()
  await card.getByRole('button', { name: 'Save mode' }).click()
  await expect(card).toContainText('Set on the workspace.')
  const path = `/v1/tasks/${taskId}/decision-mode`
  expect(state.writes).toEqual([
    { path, body: { mode: 'ask' }, proof: '1' },
    { path, body: { mode: null }, proof: '1' },
  ])
})

test('a workspace offers three modes, and its save leaves the settings form alone', async ({ page }) => {
  const state = await mockServer(page, 'operator')
  await page.goto(pages.workspace)
  const card = section(page)
  await card.getByRole('button', { name: 'Change' }).click()
  await expect(card.getByRole('radio')).toHaveCount(3)
  await expect(card.getByRole('radio', { name: 'Ask' })).toBeChecked()
  await card.getByRole('radio', { name: 'Product-only' }).check()
  await expect(page.getByText('Unsaved changes')).toHaveCount(0)
  await card.getByRole('button', { name: 'Save mode' }).click()
  await expect(card).toContainText('Set on this workspace.')
  expect(state.writes).toEqual([
    { path: '/v1/workspaces/demo/decision-mode', body: { mode: 'product_only' }, proof: '1' },
  ])
})

test('a failed save keeps the confirmed mode, and a failed read offers another try', async ({ page }) => {
  const state = await mockServer(page, 'operator', { crate: 'auto' })
  state.failWrites = true
  await page.goto(pages.crate)
  const card = section(page)
  await card.getByRole('button', { name: 'Change' }).click()
  await card.getByRole('radio', { name: 'Product-only' }).check()
  await card.getByRole('button', { name: 'Save mode' }).click()
  await expect(card.getByRole('alert')).toContainText('Conveyor did not confirm the change.')
  await expect(card.locator('[data-effective-mode="auto"]')).toContainText('Set on this crate.')
  await card.getByRole('button', { name: 'Cancel' }).click()
  await expect(card.getByRole('alert')).toHaveCount(0)

  state.failReads = true
  await page.reload()
  await expect(card).toContainText('The decision mode did not load.', { timeout: 20_000 })
  state.failReads = false
  await card.getByRole('button', { name: 'Try again' }).click()
  await expect(card).toContainText('Set on this crate.')
})

// The screenshots go to the Playwright report, which CI keeps as an artifact.
test('decision mode screenshots at 375 px and 1280 px', async ({ page }, testInfo) => {
  await mockServer(page, 'operator', { workspace: 'auto', crate: 'product_only' })
  const dir = process.env.CONVEYOR_VISUAL_CHECK_DIR
  if (dir) mkdirSync(dir, { recursive: true })
  const attach = async (name: string) => {
    const body = await page.screenshot({ animations: 'disabled', ...(dir ? { path: join(dir, name) } : {}) })
    await testInfo.attach(name, { body, contentType: 'image/png' })
  }
  for (const [level, path] of Object.entries(pages)) {
    for (const width of [375, 1280]) {
      await page.setViewportSize({ width, height: 900 })
      await page.goto(path)
      const card = section(page)
      await expect(card.getByRole('button', { name: 'Change' })).toBeVisible()
      await card.scrollIntoViewIfNeeded()
      await attach(`decision-mode-${level}-${width}.png`)
      await card.getByRole('button', { name: 'Change' }).click()
      await card.getByRole('radio', { name: 'Ask' }).check()
      await card.getByRole('button', { name: 'Save mode' }).scrollIntoViewIfNeeded()
      await attach(`decision-mode-${level}-${width}-edit.png`)
      // No part of the page is wider than the screen.
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width)
    }
  }
})
