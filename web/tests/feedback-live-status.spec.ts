// Live status on task detail and the crate page, and the deployment reports
// line of the GitHub App card (req-production-feedback AC-2.2, AC-3.2, AC-3.4,
// AC-3.6, AC-11.1; component-production-feedback invariants 12, 16 to 18, 22,
// and 23; component-web-dashboard invariant 15). A fake server answers in the
// shapes internal/httpapi writes: `environments` on `GET /v1/tasks/{id}` for a
// merged task only, `environments` and merged members' `live_in` on the crate
// read, the environment rows of `GET /v1/environments`, and
// `deployment_reports` on the GitHub App read. The page derives no status,
// count, or time. Every value is synthetic.
import { mkdirSync } from 'node:fs'
import { join } from 'node:path'
import { expect, type Page, type Route } from '@playwright/test'
import type {
  CrateDetail,
  CrateEnvironmentLine,
  CrateInsight,
  CrateTask,
  DeploymentReportsState,
  EnvironmentRow,
  TaskEnvironmentStatus,
} from '../src/lib/types'
import { test } from './helpers/bounded-detail'
import { callerIdentity } from './helpers/caller-identity'
import { mockSettingsPage, openSettingsRow, settingsGitHubApp } from './helpers/settings'

const createdAt = '2026-11-01T09:00:00Z'

// A row with `listening` undefined leaves the field out of the answer, as an
// answer that states no listening state would.
function row(id: string, name: string, listening: boolean | undefined, lastSignalAt: string | null): EnvironmentRow {
  const value: EnvironmentRow = {
    id,
    name,
    tracked_branches: { conveyor: 'main' },
    github_environments: [name],
    version_rule: null,
    timing_window_minutes: 60,
    archived: false,
    created_by: 'usr_operator',
    created_at: createdAt,
    keys: [],
    listening,
    last_signal_at: lastSignalAt,
    newest_unresolved: null,
  }
  if (listening === undefined) delete value.listening
  return value
}

const environmentRows = [
  row('env-production', 'production', true, '2026-11-26T09:58:00Z'),
  row('env-staging', 'staging', false, '2026-11-25T18:00:00Z'),
  row('env-qa', 'qa', false, null),
  row('env-preview', 'preview', true, '2026-11-26T09:50:00Z'),
  // The edge row states no listening state.
  row('env-edge', 'edge', undefined, '2026-11-26T09:40:00Z'),
]

function status(
  id: string,
  name: string,
  value: TaskEnvironmentStatus['status'],
  overrides: Partial<TaskEnvironmentStatus> = {},
): TaskEnvironmentStatus {
  return {
    environment: { id, name },
    status: value,
    services: [],
    live_since: null,
    on_tracked_branch: false,
    as_of: '2026-11-26T09:58:00Z',
    ...overrides,
  }
}

// Each of the four statuses, and Not live yet both with and without the merge
// on a tracked branch.
const taskStatuses: TaskEnvironmentStatus[] = [
  status('env-production', 'production', 'live', {
    services: ['api', 'worker'],
    live_since: '2026-11-25T14:00:00Z',
    on_tracked_branch: true,
  }),
  status('env-staging', 'staging', 'not_live_yet', { on_tracked_branch: true, as_of: '2026-11-25T18:00:00Z' }),
  status('env-preview', 'preview', 'not_live_yet', { on_tracked_branch: false, as_of: '2026-11-26T09:50:00Z' }),
  status('env-qa', 'qa', 'no_longer_live', { services: null, as_of: '2026-11-24T10:00:00Z' }),
  status('env-edge', 'edge', 'unknown', { as_of: null }),
]

const nextAction = {
  label: 'Finished',
  actor: 'none',
  kind: 'terminal',
  judgment: false,
  summary: 'This task is finished.',
  deadline: null,
}

function activity(id: string, state: string) {
  return {
    task: {
      id,
      workspace: 'demo',
      title: state === 'merged' ? 'Send invoices by email' : 'Add refunds',
      body: 'Send each invoice by email.',
      repo: 'conveyor',
      base_branch: 'main',
      state,
      branch: `conveyor/task-${id}`,
      created_at: createdAt,
    },
    jobs: [],
    events: [],
    interventions: [],
    work_orders: [],
    reviews: [],
    latest_stage: 'implement',
    next_action: nextAction,
    checkout_available: false,
    checkout_guidance: '',
    needs_attention: false,
  }
}

function crateTask(id: string, title: string, state: CrateTask['state'], liveIn?: string[]): CrateTask {
  return {
    id,
    title,
    state,
    branch: `conveyor/task-${id}`,
    pull_request: null,
    next_action: { label: state === 'merged' ? 'Finished' : 'Agent working', actor: 'agent', kind: 'working' },
    ...(liveIn ? { live_in: liveIn } : {}),
  } as CrateTask
}

const crateLines: CrateEnvironmentLine[] = [
  {
    environment: { id: 'env-production', name: 'production' },
    live_task_count: 1,
    merged_task_count: 2,
    newest_live_at: '2026-11-25T14:00:00Z',
    listening: true,
    last_signal_at: '2026-11-26T09:57:00Z',
    as_of: '2026-11-26T09:58:00Z',
  },
  {
    environment: { id: 'env-staging', name: 'staging' },
    live_task_count: 0,
    merged_task_count: 2,
    newest_live_at: null,
    listening: false,
    last_signal_at: '2026-11-25T18:00:00Z',
    as_of: '2026-11-25T18:00:00Z',
  },
]

function crate(environments: CrateEnvironmentLine[], liveIn: boolean): CrateDetail {
  return {
    id: 'crate-billing',
    name: 'Billing v2',
    target_date: null,
    state: 'open',
    shipped: false,
    created_by: 'usr_operator',
    created_at: createdAt,
    closed_at: null,
    open_task_count: 1,
    merged_task_count: 2,
    total_task_count: 3,
    requirements: [],
    undeclared_requirements: [],
    tasks: [
      crateTask('261120-a01', 'Send invoices by email', 'merged', liveIn ? ['production'] : []),
      crateTask('261120-b02', 'Store invoice numbers', 'merged', []),
      crateTask('261120-c03', 'Add refunds', 'running'),
    ],
    environments,
    reply_link: null,
  }
}

// The crate test and the visual check: a partial line, a none-live line
// whose watcher is not listening and that has an open report, and an all-live
// line. Each merged member's `live_in` matches the counts.
const stripLines: CrateEnvironmentLine[] = [
  crateLines[0],
  { ...crateLines[1], open_report_count: 1 },
  {
    environment: { id: 'env-preview', name: 'preview' },
    live_task_count: 2,
    merged_task_count: 2,
    newest_live_at: '2026-11-26T08:00:00Z',
    listening: true,
    last_signal_at: '2026-11-26T09:50:00Z',
    as_of: '2026-11-26T09:50:00Z',
  },
]

function stripCrate(): CrateDetail {
  const detail = crate(stripLines, true)
  const liveIn: Record<string, string[]> = { '261120-a01': ['production', 'preview'], '261120-b02': ['preview'] }
  return {
    ...detail,
    tasks: detail.tasks.map((task) => (liveIn[task.id] ? { ...task, live_in: liveIn[task.id] } : task)),
  }
}

// A crate with one merged task: one line with a not-listening watcher and no
// signal, and one line whose answer states no listening state.
function singleCrate(): CrateDetail {
  const detail = crate(
    [
      {
        environment: { id: 'env-qa', name: 'qa' },
        live_task_count: 1,
        merged_task_count: 1,
        newest_live_at: '2026-11-24T10:00:00Z',
        listening: false,
        last_signal_at: null,
        as_of: '2026-11-24T10:00:00Z',
      },
      {
        environment: { id: 'env-edge', name: 'edge' },
        live_task_count: 0,
        merged_task_count: 1,
        newest_live_at: null,
        last_signal_at: '2026-11-26T09:40:00Z',
        as_of: '2026-11-26T09:40:00Z',
      },
    ],
    false,
  )
  return {
    ...detail,
    merged_task_count: 1,
    total_task_count: 1,
    open_task_count: 0,
    tasks: [crateTask('261120-a01', 'Send invoices by email', 'merged', ['qa'])],
  }
}

function insight(detail: CrateDetail): CrateInsight {
  const start = '2026-11-10T09:00:00Z'
  return {
    tasks: detail.tasks.map((task) => ({
      id: task.id,
      phase: task.state === 'merged' ? 'merged' : 'building',
      station: task.state === 'merged' ? 'crate' : 'build',
      base_branch: 'main',
      created_at: start,
      pull_request_opened_at: [],
      changes_requested_at: [],
      review_rounds: 0,
      merged_at: null,
      closed_at: null,
      depends_on: [],
      wait_depth: 0,
      waited_on_by: [],
    })),
    branches: ['main'],
    whereabouts: [],
    progress: {
      daily: [],
      forecast: null,
      weekly: [],
      delivered: 2,
      total: 3,
      open: 1,
      throughput_per_week: 0,
      median_cycle_seconds: null,
      status_mix: { delivered: 2, closed: 0, open: [] },
    },
    first_review: { approved: 0, reviewed: 0 },
    forecast_days_before_target: null,
    replay: { start, end: '2026-11-26T10:00:00Z', steps: [] },
  } as unknown as CrateInsight
}

interface Options {
  statuses?: TaskEnvironmentStatus[]
  // The served environments_pending of the task read. Undefined leaves the
  // field out.
  taskPending?: boolean
  crate?: CrateDetail
}

async function mockServer(page: Page, options: Options = {}) {
  const state = {
    statuses: options.statuses ?? taskStatuses,
    taskPending: options.taskPending,
    rows: environmentRows.map((item) => ({ ...item })),
    crate: options.crate ?? crate(crateLines, true),
    failCrate: false,
    failTask: false,
    gets: [] as string[],
  }
  await page.addInitScript(() => {
    localStorage.setItem('conveyor-workspace', 'demo')
    localStorage.setItem('conveyor-theme', 'light')
    localStorage.setItem('conveyor-task-activity-view', 'timeline')
  })
  await page.route('**/v1/**', async (route: Route) => {
    const request = route.request()
    const url = new URL(request.url())
    const path = url.pathname
    if (request.method() === 'GET') state.gets.push(`${path}${url.search}`)
    if (path === '/v1/workspaces') return route.fulfill({ json: [{ id: 'demo', name: 'Demo' }] })
    if (path === '/v1/me')
      return route.fulfill({ json: callerIdentity({ id: 'usr_operator', role: 'operator' }, request) })
    if (path === '/v1/workspace')
      return route.fulfill({
        json: { workspace: 'demo', database: 'postgres', max_bounces: 2, repos: [{ name: 'conveyor', base: 'main' }] },
      })
    if (path === '/v1/environments') return route.fulfill({ json: state.rows })
    const taskRead = path.match(/^\/v1\/tasks\/([^/]+)(?:\/(activity|next-action))?$/)
    if (taskRead) {
      const id = decodeURIComponent(taskRead[1])
      const taskState = id.startsWith('running') || id === '261120-c03' ? 'running' : 'merged'
      if (taskRead[2] === 'next-action') return route.fulfill({ json: { ...nextAction, choices: [], details: {} } })
      if (taskRead[2] === 'activity') return route.fulfill({ json: activity(id, taskState) })
      // GET /v1/tasks/{id}: a merged task always carries `environments`, []
      // when no environment is relevant; any other task has no field.
      const item = activity(id, taskState).task
      if (taskState !== 'merged') return route.fulfill({ json: item })
      if (state.failTask) return route.fulfill({ status: 500, json: { error: 'internal error' } })
      const pending = state.taskPending === undefined ? {} : { environments_pending: state.taskPending }
      return route.fulfill({ json: { ...item, environments: state.statuses, ...pending } })
    }
    if (path === '/v1/crates/crate-billing') {
      if (state.failCrate) return route.fulfill({ status: 500, json: { error: 'internal error' } })
      return route.fulfill({ json: state.crate })
    }
    if (path === '/v1/crates/crate-billing/insight') return route.fulfill({ json: insight(state.crate) })
    if (path === '/v1/crates/crate-billing/activity') return route.fulfill({ json: { events: [] } })
    if (path === '/v1/crates/crate-billing/briefing')
      return route.fulfill({ json: { briefing: null, fingerprint: 'none', can_generate: false } })
    if (path === '/v1/pending-proposals')
      return route.fulfill({ json: { items: [], attention: { total: 0, task_count: 0, pending_proposal_count: 0 } } })
    return route.fulfill({ json: [] })
  })
  return state
}

// Reads name their workspace in the query, so a count compares the path only.
const pathOf = (read: string) => read.split('?')[0]
const taskReads = (state: { gets: string[] }, id: string) =>
  state.gets.filter((read) => pathOf(read) === `/v1/tasks/${id}`).length
const crateReads = (state: { gets: string[] }) =>
  state.gets.filter((read) => pathOf(read) === '/v1/crates/crate-billing').length

async function expectTaskLines(page: Page) {
  const section = page.getByRole('region', { name: 'Live status' })
  await expect(section).toBeVisible()
  const line = (id: string) => section.locator(`[data-live-environment="${id}"]`)
  await expect(section.locator('[data-live-environment]')).toHaveCount(5)

  await expect(line('env-production')).toHaveAttribute('data-live-status', 'live')
  await expect(line('env-production')).toContainText('production')
  await expect(line('env-production')).toContainText('Live')
  await expect(line('env-production')).toContainText('Runs in api, worker.')
  await expect(line('env-production').locator('time').first()).toHaveAttribute('datetime', '2026-11-25T14:00:00Z')
  await expect(line('env-production').locator('[data-live-as-of] time')).toHaveAttribute(
    'datetime',
    '2026-11-26T09:58:00Z',
  )
  await expect(line('env-production').locator('[data-watcher-state]')).toHaveCount(0)

  await expect(line('env-staging')).toContainText('Not live yet')
  await expect(line('env-staging')).toContainText('A tracked branch has the merge.')
  // A line for an environment with no watcher says so, with its last signal.
  await expect(line('env-staging').locator('[data-watcher-state="not-listening"]')).toContainText(
    'No watcher is listening.',
  )
  await expect(line('env-staging').locator('[data-watcher-state] time')).toHaveAttribute(
    'datetime',
    '2026-11-25T18:00:00Z',
  )

  await expect(line('env-preview')).toContainText('Not live yet')
  await expect(line('env-preview')).toContainText('No tracked branch has the merge yet.')

  await expect(line('env-qa')).toContainText('No longer live')
  await expect(line('env-qa')).toContainText('A past deploy had this task. No service runs it now.')
  await expect(line('env-qa').locator('[data-watcher-state="not-listening"]')).toContainText(
    'No watcher is listening. No signal has arrived.',
  )

  await expect(line('env-edge')).toContainText('Unknown')
  await expect(line('env-edge')).toContainText('The repository history does not have the merge commit.')
  await expect(line('env-edge').locator('[data-live-as-of]')).toHaveCount(0)
  // A row without a listening state shows no watcher state, where the
  // explicit false of staging and qa shows the no-watcher message.
  await expect(line('env-edge').locator('[data-watcher-state]')).toHaveCount(0)
  await expect(line('env-edge')).not.toContainText('No watcher is listening.')

  // No line offers a delivery or gate control (req-production-feedback
  // AC-11.1).
  await expect(section.getByRole('button')).toHaveCount(0)
}

test('a merged task shows one status line per environment in the sheet and on the full page', async ({ page }) => {
  await mockServer(page)
  await page.goto('/w/demo/tasks/261120-a01')
  await expect(page.getByRole('dialog')).toBeVisible()
  await expectTaskLines(page)

  await page.goto('/w/demo/tasks/261120-a01/full')
  await expect(page.getByRole('heading', { name: 'Send invoices by email', level: 1 })).toBeVisible()
  await expectTaskLines(page)
})

test('a task that is not merged reads no live status and shows none', async ({ page }) => {
  const state = await mockServer(page)
  await page.goto('/w/demo/tasks/running-1/full')
  await expect(page.getByRole('heading', { name: 'Add refunds', level: 1 })).toBeVisible()
  await expect(page.getByRole('region', { name: 'Live status' })).toHaveCount(0)
  expect(taskReads(state, 'running-1')).toBe(0)
  expect(state.gets.some((path) => path.startsWith('/v1/environments'))).toBe(false)
})

test('a merged task with no relevant environment shows the page as before and reads on no timer', async ({ page }) => {
  await page.clock.install({ time: new Date('2026-11-26T10:00:00Z') })
  const state = await mockServer(page, { statuses: [] })
  await page.goto('/w/demo/tasks/261120-a01/full')
  await expect(page.getByRole('heading', { name: 'Send invoices by email', level: 1 })).toBeVisible()
  await expect.poll(() => taskReads(state, '261120-a01')).toBeGreaterThanOrEqual(1)
  await expect(page.getByRole('region', { name: 'Live status' })).toHaveCount(0)
  await expect(page.getByText('Live status')).toHaveCount(0)
  expect(state.gets.some((path) => path.startsWith('/v1/environments'))).toBe(false)
  const reads = taskReads(state, '261120-a01')
  await page.clock.runFor(130_000)
  expect(taskReads(state, '261120-a01')).toBe(reads)
})

test('task live status reads again every 60 seconds and stops when the sheet closes', async ({ page }) => {
  await page.clock.install({ time: new Date('2026-11-26T10:00:00Z') })
  const state = await mockServer(page)
  await page.goto('/w/demo/tasks/261120-a01')
  await expectTaskLines(page)
  await page.clock.runFor(1_000)
  const base = taskReads(state, '261120-a01')
  const rows = state.gets.filter((path) => path.startsWith('/v1/environments')).length
  expect(base).toBeGreaterThanOrEqual(1)

  state.statuses = taskStatuses.map((item) =>
    item.environment.id === 'env-staging'
      ? { ...item, status: 'live', services: ['api'], live_since: '2026-11-26T10:00:20Z' }
      : item,
  )
  await page.clock.runFor(57_000)
  expect(taskReads(state, '261120-a01')).toBe(base)
  await page.clock.runFor(3_000)
  await expect.poll(() => taskReads(state, '261120-a01')).toBe(base + 1)
  await expect.poll(() => state.gets.filter((path) => path.startsWith('/v1/environments')).length).toBe(rows + 1)
  await expect(page.locator('[data-live-environment="env-staging"]')).toHaveAttribute('data-live-status', 'live')
  await expect(page.locator('[data-live-environment="env-staging"]')).toContainText('Runs in api.')

  // Closing the sheet ends both timed reads.
  await page.getByRole('button', { name: 'Close panel' }).click()
  await expect(page.getByRole('region', { name: 'Live status' })).toHaveCount(0)
  const after = state.gets.length
  await page.clock.runFor(180_000)
  expect(state.gets.slice(after).filter((read) => pathOf(read) === '/v1/tasks/261120-a01')).toHaveLength(0)
  expect(state.gets.slice(after).filter((path) => path.startsWith('/v1/environments'))).toHaveLength(0)
})

test('the crate page shows a line per environment and where each merged task is live', async ({ page }) => {
  const state = await mockServer(page, { crate: stripCrate() })
  await page.goto('/w/demo/crates/crate-billing')
  const section = page.getByRole('region', { name: 'Live status' })
  await expect(section).toBeVisible()
  const line = (id: string) => section.locator(`[data-crate-live-environment="${id}"]`)

  // Each count pill shows its shorthand to the eye and one full sentence to
  // a screen reader. The shorthand is hidden from the accessibility tree, so
  // the snapshot catches a missing or a repeated sentence. Each row of the
  // table names the served lines it belongs to and the pill's tone.
  const strip = ['env-production', 'env-staging', 'env-preview']
  const single = ['env-qa', 'env-edge']
  const counts = [
    {
      served: strip,
      id: 'env-production',
      tone: /bg-raised/,
      shown: '1 of 2 live',
      spoken: '1 of 2 merged tasks is live.',
    },
    {
      served: strip,
      id: 'env-staging',
      tone: /bg-raised/,
      shown: '0 of 2 live',
      spoken: '0 of 2 merged tasks are live.',
    },
    {
      served: strip,
      id: 'env-preview',
      tone: /bg-positive-soft/,
      shown: 'All 2 live',
      spoken: '2 of 2 merged tasks are live.',
    },
    {
      served: single,
      id: 'env-qa',
      tone: /bg-positive-soft/,
      shown: '1 of 1 live',
      spoken: '1 of 1 merged task is live.',
    },
    { served: single, id: 'env-edge', tone: /bg-raised/, shown: '0 of 1 live', spoken: '0 of 1 merged task are live.' },
  ]
  const expectCounts = async (served: string[]) => {
    // One row per served line, in served order.
    await expect
      .poll(() =>
        section
          .locator('[data-crate-live-environment]')
          .evaluateAll((items) => items.map((item) => item.getAttribute('data-crate-live-environment'))),
      )
      .toEqual(served)
    for (const row of counts.filter((item) => item.served === served)) {
      const pill = line(row.id).locator('[data-crate-live-counts]')
      await expect(pill.locator('[aria-hidden="true"]')).toHaveText(row.shown)
      await expect(pill).toMatchAriaSnapshot(`- text: ${row.spoken}`)
      await expect(pill).toHaveClass(row.tone)
    }
  }
  await expectCounts(strip)

  const production = line('env-production')
  await expect(production).toContainText('production')
  await expect(production).toContainText('Newest went live')
  await expect(production.locator('time').first()).toHaveAttribute('datetime', '2026-11-25T14:00:00Z')
  // A listening environment shows the served positive state and its served
  // last signal in the short phrase, with a positive dot
  // (req-production-feedback AC-3.4).
  await expect(production.locator('[data-watcher-state="listening"]')).toHaveText(
    /^Watcher listening · last signal .+\.$/,
  )
  await expect(production.locator('[data-watcher-state] time')).toHaveAttribute('datetime', '2026-11-26T09:57:00Z')
  await expect(production.locator('.bg-positive')).toHaveCount(1)
  await expect(production.locator('[data-live-as-of] time')).toHaveAttribute('datetime', '2026-11-26T09:58:00Z')
  await expect(production.locator('[data-crate-live-reports]')).toHaveCount(0)

  const staging = line('env-staging')
  await expect(staging).toContainText('No task is live here yet.')
  await expect(staging.locator('[data-watcher-state="not-listening"]')).toHaveText(
    /^No watcher is listening\. Last signal .+\.$/,
  )
  await expect(staging.locator('[data-watcher-state] time')).toHaveAttribute('datetime', '2026-11-25T18:00:00Z')
  await expect(staging.locator('.bg-attention-dot')).toHaveCount(1)
  await expect(staging.locator('[data-crate-live-reports]')).toHaveText('1 open report.')
  await expect(staging.locator('[data-live-as-of] time')).toHaveAttribute('datetime', '2026-11-25T18:00:00Z')

  await expect(line('env-preview').locator('[data-live-as-of] time')).toHaveAttribute(
    'datetime',
    '2026-11-26T09:50:00Z',
  )

  // Each merged row names the served environments; a running row has none.
  await expect(page.locator('[data-crate-task="261120-a01"] [data-task-live-in]')).toHaveText(
    'Live in production, preview',
  )
  await expect(page.locator('[data-crate-task="261120-b02"] [data-task-live-in]')).toHaveText('Live in preview')
  await expect(page.locator('[data-crate-task="261120-c03"] [data-task-live-in]')).toHaveCount(0)

  // One merged task: a watcher that is not listening and has no signal, and a
  // line without a listening state, which shows no watcher text and no dot
  // (req-production-feedback AC-2.2).
  state.crate = singleCrate()
  await page.reload()
  await expectCounts(single)
  await expect(line('env-qa').locator('[data-watcher-state="not-listening"]')).toHaveText(
    'No watcher is listening. No signal has arrived.',
  )
  await expect(line('env-qa').locator('[data-watcher-state] time')).toHaveCount(0)
  await expect(line('env-edge').locator('[data-watcher-state]')).toHaveCount(0)
  await expect(line('env-edge').locator('.rounded-full[aria-hidden="true"]')).toHaveCount(0)
  await expect(line('env-edge').locator('[data-live-as-of] time')).toHaveAttribute('datetime', '2026-11-26T09:40:00Z')
})

test('a failed timed crate read keeps the page and its open dialog', async ({ page }) => {
  await page.clock.install({ time: new Date('2026-11-26T10:00:00Z') })
  const state = await mockServer(page)
  await page.goto('/w/demo/crates/crate-billing')
  await expect(page.getByRole('region', { name: 'Live status' })).toBeVisible()
  await page.getByRole('button', { name: 'Crate actions' }).click()
  await page.getByRole('menuitem', { name: 'Edit crate' }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog).toBeVisible()
  const base = crateReads(state)
  state.failCrate = true
  // The timed read and the dashboard's one retry both fail. fastForward
  // reaches the 60-second read without running every animation frame of the
  // line's scene in between. Each failed answer arrives in real time, so the
  // poll waits between the short clock steps that cover the retry backoff.
  await page.clock.fastForward(60_000)
  await expect
    .poll(
      async () => {
        await page.clock.runFor(1_000)
        return crateReads(state)
      },
      { timeout: 20_000 },
    )
    .toBeGreaterThanOrEqual(base + 2)
  await page.clock.runFor(1_000)
  await expect(page.getByText('This crate did not load')).toHaveCount(0)
  await expect(dialog).toBeVisible()
  await expect(page.getByRole('region', { name: 'Live status' })).toBeVisible()
})

test('a crate with no environment shows the page as before and reads on no timer', async ({ page }) => {
  await page.clock.install({ time: new Date('2026-11-26T10:00:00Z') })
  const state = await mockServer(page, { crate: crate([], false) })
  await page.goto('/w/demo/crates/crate-billing')
  await expect(page.locator('[data-crate-task="261120-a01"]')).toBeVisible()
  await expect(page.getByRole('region', { name: 'Live status' })).toHaveCount(0)
  await expect(page.locator('[data-task-live-in]')).toHaveCount(0)
  await page.clock.runFor(1_000)
  const reads = crateReads(state)
  await page.clock.runFor(130_000)
  expect(crateReads(state)).toBe(reads)
})

// The pending reads (component-production-feedback invariant 23;
// req-production-feedback AC-3.2). While an answer carries
// environments_pending true, the page reads again after 10 seconds, at most
// six times in a row. These cases pause the browser clock before the page
// starts. Only the driver below moves it, so no wait in real time decides how
// many reads the page sends.

// The browser probe records each timer that the live-status refresh hook arms,
// with its delay and the clock times it was armed, fired, or cleared. It also
// records each GET of a watched read path with its clock time at dispatch.
interface RefreshTimer {
  id: number
  delay: number
  armedAt: number
  firedAt?: number
  clearedAt?: number
}

interface Probe {
  now: number
  clockFirst: boolean
  timers: RefreshTimer[]
  reads: { path: string; at: number }[]
}

// watchPendingReads installs the probe. Call it after page.clock.install, so
// the probe wraps the fake timers. The probe records every timer whose direct
// caller is the refresh hook module, whatever its delay. A timer that a
// refresh callback starts deeper in TanStack Query has another direct caller.
async function watchPendingReads(page: Page, readPaths: string[]) {
  await page.addInitScript((paths: string[]) => {
    type Timer = { id: number; delay: number; armedAt: number; firedAt?: number; clearedAt?: number }
    const holder = window as unknown as {
      __liveStatusProbe?: { clockFirst: boolean; timers: Timer[]; reads: { path: string; at: number }[] }
    }
    if (holder.__liveStatusProbe) return
    const probe = {
      clockFirst: (Date as unknown as { isFake?: boolean }).isFake === true,
      timers: [] as Timer[],
      reads: [] as { path: string; at: number }[],
    }
    holder.__liveStatusProbe = probe
    const byId = new Map<number, Timer>()
    const innerSet = window.setTimeout
    const innerClear = window.clearTimeout
    const probeSet = (handler: TimerHandler, delay?: number, ...args: unknown[]) => {
      // Stack line 0 is the message, line 1 is probeSet, and line 2 is the
      // direct caller.
      const caller = (new Error().stack ?? '').split('\n')[2] ?? ''
      if (typeof handler !== 'function' || !caller.includes('use-live-status-refresh'))
        return innerSet.call(window, handler, delay, ...args)
      const timer: Timer = { id: probe.timers.length, delay: delay ?? 0, armedAt: Date.now() }
      probe.timers.push(timer)
      const id = innerSet.call(
        window,
        (...values: unknown[]) => {
          timer.firedAt = Date.now()
          handler(...values)
        },
        delay,
        ...args,
      )
      byId.set(id, timer)
      return id
    }
    window.setTimeout = probeSet as typeof window.setTimeout
    window.clearTimeout = ((id?: number) => {
      const timer = id === undefined ? undefined : byId.get(id)
      if (timer && timer.firedAt === undefined && timer.clearedAt === undefined) timer.clearedAt = Date.now()
      innerClear.call(window, id)
    }) as typeof window.clearTimeout
    const innerFetch = window.fetch
    window.fetch = (input: RequestInfo | URL, init?: RequestInit) => {
      const request = input instanceof Request ? input : undefined
      const url = new URL(request ? request.url : String(input), window.location.href)
      const method = (init?.method ?? request?.method ?? 'GET').toUpperCase()
      if (method === 'GET' && paths.includes(url.pathname)) probe.reads.push({ path: url.pathname, at: Date.now() })
      return innerFetch.call(window, input, init)
    }
  }, readPaths)
}

async function readProbe(page: Page): Promise<Probe> {
  return page.evaluate(() => {
    const probe = (window as unknown as { __liveStatusProbe: Omit<Probe, 'now'> }).__liveStatusProbe
    return { now: Date.now(), clockFirst: probe.clockFirst, timers: probe.timers, reads: probe.reads }
  })
}

// liveTimer returns the one refresh timer that is armed and has neither fired
// nor been cleared.
function liveTimer(probe: Probe) {
  const live = probe.timers.filter((timer) => timer.firedAt === undefined && timer.clearedAt === undefined)
  expect(live.length).toBeLessThanOrEqual(1)
  return live[0]
}

type MockState = Awaited<ReturnType<typeof mockServer>>

interface Surface {
  name: string
  path: string
  readPath: string
  reads: (state: MockState) => number
  serve: (state: MockState, shown: boolean, pending: boolean | undefined) => void
  lines: (page: Page) => ReturnType<Page['locator']>
  leave: (page: Page) => Promise<void>
}

const pendingTaskLine = status('env-production', 'production', 'live', {
  services: ['api'],
  live_since: '2026-11-26T10:00:05Z',
  as_of: '2026-11-26T10:00:05Z',
})

const surfaces: Surface[] = [
  {
    name: 'task',
    path: '/w/demo/tasks/261120-a01',
    readPath: '/v1/tasks/261120-a01',
    reads: (state) => taskReads(state, '261120-a01'),
    serve: (state, shown, pending) => {
      state.statuses = shown ? [pendingTaskLine] : []
      state.taskPending = pending
    },
    lines: (page) => page.locator('[data-live-environment]'),
    leave: async (page) => {
      await page.getByRole('button', { name: 'Close panel' }).click()
      await expect(page.getByRole('dialog')).toHaveCount(0)
    },
  },
  {
    name: 'crate',
    path: '/w/demo/crates/crate-billing',
    readPath: '/v1/crates/crate-billing',
    reads: crateReads,
    serve: (state, shown, pending) => {
      const detail = crate(shown ? [crateLines[0]] : [], shown)
      state.crate = pending === undefined ? detail : { ...detail, environments_pending: pending }
    },
    lines: (page) => page.locator('[data-crate-live-environment]'),
    leave: async (page) => {
      await page.getByRole('link', { name: 'Crates' }).first().click()
      await expect(page).toHaveURL(/\/w\/demo\/crates$/)
    },
  },
]

// pauseForPendingReads installs the clock, pauses it before the page starts,
// and installs the probe for every surface's read path. The pause target is
// 60 seconds after the install time, so setup latency does not pass it. No
// page has started yet, so no timer is due before it.
async function pauseForPendingReads(page: Page) {
  await page.clock.install({ time: new Date('2026-11-26T09:59:00Z') })
  await page.clock.pauseAt(new Date('2026-11-26T10:00:00Z'))
  await watchPendingReads(
    page,
    surfaces.map((surface) => surface.readPath),
  )
}

// The clock ledger of one open surface. Splits count from the clock time at
// which the live refresh timer was armed, so the 1 ms ticks that settle spends
// before that time never shift a split. Each step checks that the clock stands
// at the ledger's time.
interface PendingReads {
  page: Page
  surface: Surface
  state: MockState
  anchor: number
  split: number
}

// One settle may spend at most this many 1 ms ticks. The bound keeps settle
// far from the 10-second delay.
const settleTickLimit = 400

const surfaceReads = (probe: Probe, surface: Surface) => probe.reads.filter((read) => read.path === surface.readPath)

// settle waits until ready holds. The page handles a served answer through
// TanStack Query notifications on zero-delay timers, so between checks settle
// moves the paused clock by 1 ms. A tick never reaches the due time of a live
// refresh timer, and a wait in real time never moves the clock.
async function settle(read: PendingReads, ready: (probe: Probe) => Promise<boolean> | boolean) {
  for (let ticks = 0; ; ticks++) {
    const probe = await readProbe(read.page)
    expect(probe.clockFirst).toBe(true)
    if (await ready(probe)) return probe
    expect(ticks, 'settle spent its tick limit').toBeLessThan(settleTickLimit)
    const timer = liveTimer(probe)
    if (timer) expect(probe.now + 1).toBeLessThan(timer.armedAt + timer.delay)
    await new Promise((resolve) => setTimeout(resolve, 25))
    await read.page.clock.runFor(1)
  }
}

// armedAfter is true when a refresh timer is live and was armed at or after
// the newest read of the surface, so the page has handled that read's answer.
function armedAfter(probe: Probe, surface: Surface) {
  const timer = liveTimer(probe)
  const newest = surfaceReads(probe, surface).at(-1)
  return timer !== undefined && newest !== undefined && timer.armedAt >= newest.at
}

// anchorAt starts the splits of the next steps at the live timer's arm time.
function anchorAt(read: PendingReads, probe: Probe) {
  read.anchor = liveTimer(probe)?.armedAt ?? probe.now
  read.split = 0
}

// openSurface opens the surface on the paused clock and waits until its first
// answer arms a refresh timer.
async function openSurface(page: Page, surface: Surface, state: MockState): Promise<PendingReads> {
  const read: PendingReads = { page, surface, state, anchor: 0, split: 0 }
  await page.goto(surface.path)
  const probe = await settle(read, (current) => armedAfter(current, surface))
  expect(surfaceReads(probe, surface)).toHaveLength(1)
  expect(surface.reads(state)).toBe(1)
  anchorAt(read, probe)
  return read
}

// step moves the paused clock to the next split and checks the reads that
// the move caused. A step with no read ends before the live timer is due, and
// the dispatch log after the move shows no new read. A step with one read
// ends at the live timer's due time, so the split sum equals the timer's
// delay. It then waits for the answer: by default until the page arms its next
// timer, or until `handled` holds when the answer arms no timer.
async function step(read: PendingReads, ms: number, reads: 0 | 1, handled?: (page: Page) => Promise<boolean>) {
  const { page, surface, state } = read
  const before = await readProbe(page)
  const routed = surface.reads(state)
  const dispatched = surfaceReads(before, surface).length
  const timer = liveTimer(before)
  read.split += ms
  const target = read.anchor + read.split
  expect(target).toBeGreaterThanOrEqual(before.now)
  if (reads === 0) {
    if (timer) expect(target).toBeLessThan(timer.armedAt + timer.delay)
    await page.clock.fastForward(target - before.now)
    const after = await readProbe(page)
    expect(after.now).toBe(target)
    expect(surfaceReads(after, surface)).toHaveLength(dispatched)
    if (timer) expect(liveTimer(after)).toEqual(timer)
    expect(surface.reads(state)).toBe(routed)
    return
  }
  expect(timer, 'a read step needs a live refresh timer').toBeDefined()
  const due = (timer as RefreshTimer).armedAt + (timer as RefreshTimer).delay
  expect(read.split).toBe((timer as RefreshTimer).delay)
  await page.clock.fastForward(target - before.now)
  const after = await settle(read, async (probe) => {
    if (surfaceReads(probe, surface).length < dispatched + 1) return false
    return handled ? handled(page) : armedAfter(probe, surface)
  })
  const sent = surfaceReads(after, surface)
  expect(sent).toHaveLength(dispatched + 1)
  expect(sent.at(-1)?.at).toBe(due)
  expect(after.timers.find((item) => item.id === timer?.id)?.firedAt).toBe(due)
  expect(surface.reads(state)).toBe(routed + 1)
  if (handled) expect(liveTimer(after)).toBeUndefined()
  anchorAt(read, after)
}

// One pending-read case: the task page shows a line that arrives on the
// second read.
test('the task page shows a line that arrives on the second read without reopening', async ({ page }) => {
  const surface = surfaces[0]
  await pauseForPendingReads(page)
  const state = await mockServer(page)
  surface.serve(state, false, true)
  const read = await openSurface(page, surface, state)
  await expect(page.getByRole('region', { name: 'Live status' })).toHaveCount(0)

  surface.serve(state, true, false)
  await step(read, 9_000, 0)
  await step(read, 1_000, 1)
  await expect(surface.lines(page)).toHaveCount(1)
  await expect(surface.lines(page).first()).toContainText('production')

  // The answer is not pending and shows a line, so the 60-second rule
  // applies again.
  await step(read, 50_000, 0)
  await step(read, 10_000, 1)

  // A pending answer from a 60-second read starts no new 10-second reads, and
  // an empty answer arms no timer. Leaving the page then reads nothing.
  surface.serve(state, false, true)
  await step(read, 60_000, 1, async (current) => (await surface.lines(current).count()) === 0)
  await surface.leave(page)
  await step(read, 130_000, 0)
})

const deploymentReportsText: Record<DeploymentReportsState, string[]> = {
  on: ['Deployment reports: on. GitHub sends deployment reports to Conveyor.'],
  missing_permission: [
    'The App does not have read access to Deployments.',
    'The App owner must give the App read access to Deployments on GitHub.',
  ],
  missing_event: [
    'The App does not subscribe to the Deployment status event.',
    'The App owner must subscribe the App to the Deployment status event on GitHub.',
  ],
  missing_permission_and_event: [
    'The App does not have read access to Deployments and does not subscribe to the Deployment status event.',
    'The App owner must give the App read access to Deployments and subscribe it to the Deployment status event on GitHub.',
  ],
}

// The first state and one failure state of the deployment reports line, read
// in turn by one test.
test('the GitHub App card states deployment reports when the read serves on or a missing permission and event', async ({
  page,
}) => {
  const state = await mockSettingsPage(page)
  for (const served of ['on', 'missing_permission_and_event'] as const) {
    state.githubApp = { ...settingsGitHubApp, deployment_reports: served }
    await page.goto('/w/demo/settings')
    const region = await openSettingsRow(page, 'GitHub App')
    const line = region.locator(`[data-deployment-reports="${served}"]`)
    await expect(line).toBeVisible()
    for (const text of deploymentReportsText[served]) await expect(line).toContainText(text)
    if (served !== 'on')
      await expect(line).toContainText('Then an owner of the installation account must approve the change')
  }
})

test('the GitHub App card shows no deployment reports line when the read omits it', async ({ page }) => {
  const state = await mockSettingsPage(page)
  state.githubApp = { ...settingsGitHubApp, installation_account: '' }
  await page.goto('/w/demo/settings')
  const region = await openSettingsRow(page, 'GitHub App')
  await expect(region.getByText('Not installed yet.')).toBeVisible()
  await expect(region.locator('[data-deployment-reports]')).toHaveCount(0)
  await expect(region.getByText('Deployment reports')).toHaveCount(0)
})

// The visual check of the task sheet, the full task page, the crate page, and
// the GitHub App card at 375 px and at a desktop width (AGENTS.md, UI
// changes). It runs only when CONVEYOR_VISUAL_CHECK_DIR names a directory
// outside the checkout, so ordinary runs and CI skip it and no screenshot
// reaches the repository.
test.describe('visual check', () => {
  const outputDir = process.env.CONVEYOR_VISUAL_CHECK_DIR
  test.skip(!outputDir, 'set CONVEYOR_VISUAL_CHECK_DIR to capture the visual check')

  async function capture(page: Page, name: string, width: number) {
    const dir = outputDir as string
    mkdirSync(dir, { recursive: true })
    await page.evaluate(() =>
      Promise.all(
        document
          .getAnimations()
          .filter((animation) => animation.effect?.getComputedTiming().iterations !== Number.POSITIVE_INFINITY)
          .map((animation) => animation.finished.catch(() => undefined)),
      ),
    )
    await page.screenshot({ path: join(dir, `${name}-${width}.png`), fullPage: true })
  }

  for (const width of [375, 1280]) {
    test(`task, crate, and GitHub App surfaces at ${width} px`, async ({ page }) => {
      await page.setViewportSize({ width, height: 900 })
      await mockServer(page, { crate: stripCrate() })
      await page.goto('/w/demo/tasks/261120-a01')
      await expect(page.getByRole('region', { name: 'Live status' })).toBeVisible()
      await page.getByRole('region', { name: 'Live status' }).scrollIntoViewIfNeeded()
      await capture(page, 'task-sheet-live-status', width)

      await page.goto('/w/demo/tasks/261120-a01/full')
      await expect(page.getByRole('region', { name: 'Live status' })).toBeVisible()
      await capture(page, 'task-full-live-status', width)

      await page.goto('/w/demo/crates/crate-billing')
      await expect(page.getByRole('region', { name: 'Live status' })).toBeVisible()
      await capture(page, 'crate-live-status', width)
      // The member rows sit below the first screen, so the task list is
      // captured on its own.
      const tasks = page.locator('#crate-task-list')
      await tasks.scrollIntoViewIfNeeded()
      await tasks.screenshot({ path: join(outputDir as string, `crate-member-live-in-${width}.png`) })
    })

    test(`a status line that arrived on the second read at ${width} px`, async ({ page }) => {
      await page.setViewportSize({ width, height: 900 })
      await pauseForPendingReads(page)
      const state = await mockServer(page)
      for (const surface of surfaces) {
        surface.serve(state, false, true)
        const read = await openSurface(page, surface, state)
        await expect(page.getByRole('region', { name: 'Live status' })).toHaveCount(0)
        surface.serve(state, true, false)
        await step(read, 10_000, 1)
        const region = page.getByRole('region', { name: 'Live status' })
        await expect(surface.lines(page)).toHaveCount(1)
        await region.scrollIntoViewIfNeeded()
        await capture(page, `${surface.name}-second-read-live-status`, width)
      }
    })
  }

  for (const width of [375, 1280]) {
    test(`GitHub App deployment reports at ${width} px`, async ({ page }) => {
      await page.setViewportSize({ width, height: 900 })
      const state = await mockSettingsPage(page)
      state.githubApp = { ...settingsGitHubApp, deployment_reports: 'missing_permission_and_event' }
      await page.goto('/w/demo/settings')
      // The Settings page scrolls inside itself, so the open row is captured
      // as an element.
      let region = await openSettingsRow(page, 'GitHub App')
      await region.locator('[data-deployment-reports]').scrollIntoViewIfNeeded()
      await capture(page, 'github-app-deployment-reports-missing', width)
      await region.screenshot({ path: join(outputDir as string, `github-app-card-missing-${width}.png`) })
      state.githubApp = { ...settingsGitHubApp, deployment_reports: 'on' }
      await page.reload()
      region = await openSettingsRow(page, 'GitHub App')
      await region.locator('[data-deployment-reports]').scrollIntoViewIfNeeded()
      await region.screenshot({ path: join(outputDir as string, `github-app-card-on-${width}.png`) })
    })
  }
})
