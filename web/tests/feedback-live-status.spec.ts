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
  EnvironmentPreview,
  EnvironmentRow,
  TaskEnvironmentStatus,
} from '../src/lib/types'
import { safePreviewURL } from '../src/lib/preview-url'
import { fulfillBoardLanes, isBoardLanePath } from './helpers/board-lanes'
import { withLine } from './crate-line-fixtures'
import { test } from './helpers/bounded-detail'
import { callerIdentity } from './helpers/caller-identity'
import { captureWidths } from './helpers/visual-check'
import { mockSettingsPage, openSettingsRow, settingsGitHubApp, settingsRowHeader } from './helpers/settings'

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
    preview_url: '',
    auto_fix_enabled: false,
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
  return withLine({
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
    span: { start, end: '2026-11-26T10:00:00Z' },
  } as unknown as CrateInsight)
}

interface Options {
  statuses?: TaskEnvironmentStatus[]
  // The served environments_pending of the task read. Undefined leaves the
  // field out.
  taskPending?: boolean
  // The served environment_previews of the task read, in any task state.
  previews?: EnvironmentPreview[]
  crate?: CrateDetail
}

async function mockServer(page: Page, options: Options = {}) {
  const state = {
    statuses: options.statuses ?? taskStatuses,
    taskPending: options.taskPending,
    previews: options.previews,
    taskStates: {} as Record<string, string>,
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
      const taskState = state.taskStates[id] ?? (id.startsWith('running') || id === '261120-c03' ? 'running' : 'merged')
      if (taskRead[2] === 'next-action') return route.fulfill({ json: { ...nextAction, choices: [], details: {} } })
      if (taskRead[2] === 'activity') return route.fulfill({ json: activity(id, taskState) })
      // GET /v1/tasks/{id}: a merged task always carries `environments`, []
      // when no environment is relevant; any other task has no field.
      const previews = state.previews ? { environment_previews: state.previews } : {}
      const item = { ...activity(id, taskState).task, ...previews }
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
    if (isBoardLanePath(path)) return fulfillBoardLanes(route)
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

const previews: EnvironmentPreview[] = [
  { id: 'env-staging', name: 'staging', preview_url: 'https://staging.example.test/app' },
  { id: 'env-unsafe', name: 'unsafe', preview_url: 'https://ada:hunter2@unsafe.example.test' },
]

// One safe link that opens apart from this page, and no part of the unsafe one.
async function expectPreviewLinks(page: Page) {
  const section = page.getByRole('region', { name: 'Preview links' })
  await expect(section.getByRole('link')).toHaveCount(1)
  const link = section.getByRole('link', { name: 'Open the preview link of staging in a new tab' })
  await expect(link).toHaveAttribute('href', 'https://staging.example.test/app')
  await expect(link).toHaveAttribute('target', '_blank')
  await expect(link).toHaveAttribute('rel', 'noopener noreferrer')
  await expect(link).toHaveAttribute('referrerpolicy', 'no-referrer')
  await expect(section).toContainText('A preview link does not show that a change is live there.')
  expect(await page.content()).not.toContain('hunter2')
}

test('a task shows its preview links before it merges, with no live status and no timer', async ({ page }) => {
  await page.clock.install({ time: new Date('2026-11-26T10:00:00Z') })
  const state = await mockServer(page, { previews })
  await page.goto('/w/demo/tasks/running-1/full')
  await expect(page.getByRole('heading', { name: 'Add refunds', level: 1 })).toBeVisible()
  await expectPreviewLinks(page)
  await expect(page.getByRole('region', { name: 'Live status' })).toHaveCount(0)
  expect(state.gets.some((path) => path.startsWith('/v1/environments'))).toBe(false)
  const reads = taskReads(state, 'running-1')
  await page.clock.runFor(130_000)
  expect(taskReads(state, 'running-1')).toBe(reads)
  await captureWidths(page, 'preview-links-task', page.getByRole('region', { name: 'Preview links' }))

  // A merged task shows both parts. A task with no link shows no new part.
  await page.goto('/w/demo/tasks/261120-a01/full')
  await expectTaskLines(page)
  await expectPreviewLinks(page)
  await captureWidths(page, 'preview-links-merged-task', page.getByRole('region', { name: 'Preview links' }))
  state.previews = undefined
  await page.goto('/w/demo/tasks/running-1/full')
  await expect(page.getByRole('heading', { name: 'Add refunds', level: 1 })).toBeVisible()
  await expect(page.getByRole('region', { name: 'Preview links' })).toHaveCount(0)
})

test('a crate shows preview links while no member task is merged', async ({ page }) => {
  const open = crate([], false)
  await mockServer(page, {
    crate: {
      ...open,
      merged_task_count: 0,
      total_task_count: 1,
      tasks: open.tasks.filter((task) => task.state !== 'merged'),
      environment_previews: previews,
    },
  })
  await page.goto('/w/demo/crates/crate-billing')
  await expectPreviewLinks(page)
  await expect(page.locator('[data-crate-live-status]')).toHaveCount(0)
  await captureWidths(page, 'preview-links-crate', page.getByRole('region', { name: 'Preview links' }))
})

// The page repeats the server's rules on the raw text of a link.
test('the preview link check passes plain links and refuses each unsafe form', () => {
  const token = `aB3${'dE4f'.repeat(6)}`
  const passes = [
    'https://staging.example.test',
    'http://localhost:3000/app',
    'https://10.0.0.7:8443/',
    'https://[2001:db8::1]/app',
    'https://token.example.test/',
    'https://staging.example.test/password/reset',
    'https://staging.example.test/caf%C3%A9%20menu',
  ]
  const refused = [
    '',
    undefined,
    'javascript:alert(1)',
    'data:text/html,x',
    '//staging.example.test',
    'ftp://staging.example.test',
    'https:staging.example.test',
    'https:///staging.example.test',
    'https://ada:pw@staging.example.test',
    'https://ada@staging.example.test',
    'https://staging.example.test/?token=x',
    'https://staging.example.test/#x',
    'https://staging.example.test/a;b=c',
    'https://staging.example.test\\@evil.test',
    'https://staging.example.test/a b',
    'https://staging.example.test/\n',
    'https://stagíng.example.test/',
    'https://staging.example.test/%2e%2e/x',
    'https://staging.example.test/%2',
    'https://staging.example.test/%FF',
    'https://staging.example.test/../x',
    'https://0x7f.1/',
    'https://127.1/',
    'https://staging.example.test:0/',
    'https://staging.example.test:/',
    'https://staging.example.test/token/abc',
    'https://staging.example.test/password/reset/abc',
    'https://staging.example.test/secret:abc',
    `https://staging.example.test/${token}`,
    'https://staging.example.test/cv_env_synthetic-0123456789abcdef',
    `https://staging.example.test/${'a'.repeat(2048)}`,
  ]
  for (const link of passes) expect(safePreviewURL(link), String(link)).toBe(link)
  for (const link of refused) expect(safePreviewURL(link), String(link)).toBe('')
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

test('the crate page header shows an entry per environment that opens its details, and where each merged task is live', async ({
  page,
}) => {
  // The clock lets the refresh below run without a 60-second wait in real time.
  await page.clock.install({ time: new Date('2026-11-26T10:00:00Z') })
  const state = await mockServer(page, { crate: stripCrate() })
  await page.goto('/w/demo/crates/crate-billing')
  const section = page.getByRole('region', { name: 'Live status' })
  await expect(section).toBeVisible()
  const entry = (id: string) => section.locator(`[data-crate-live-environment="${id}"]`)
  // The entries sit in the page header, and the page body has no live-status
  // lines (DEC-154(1); component-crates invariant 33).
  await expect(page.locator('header [data-crate-live-environment]')).toHaveCount(3)
  await expect(page.locator('[data-crate-scroll] [data-crate-live-environment]')).toHaveCount(0)

  // One row per served line. Entries that state no watcher or open reports
  // come first, then the others, each group in served order
  // (component-production-feedback invariant 22). Each row states the
  // entry's accessible name, its chip text, and its details. A null time is
  // a row that reads the given text, and `asOf` null means no as-of row.
  const strip = ['env-staging', 'env-production', 'env-preview']
  const single = ['env-qa', 'env-edge']
  type Detail = { text: string | RegExp; time?: string }
  const entries: Array<{
    served: string[]
    id: string
    name: string
    counts: string
    attention: boolean
    allLive: boolean
    dot: boolean
    watcher: string | null
    reports: string | null
    details: { live: string; newest: Detail; watcher?: string; lastSignal?: Detail; reports: string }
    asOf: { label: string; time: string } | null
  }> = [
    {
      served: strip,
      id: 'env-staging',
      name: 'staging. 0 of 2 merged tasks are live. No watcher is listening. 1 open report.',
      counts: '0/2 live',
      attention: true,
      allLive: false,
      dot: false,
      watcher: 'No watcher',
      reports: '1 open report',
      details: {
        live: '0 of 2 merged tasks are live.',
        newest: { text: 'No task is live here yet.' },
        watcher: 'No watcher is listening.',
        lastSignal: { text: /.+/, time: '2026-11-25T18:00:00Z' },
        reports: '1 open report.',
      },
      // The as-of time equals the last signal, so it shows once.
      asOf: null,
    },
    {
      served: strip,
      id: 'env-production',
      name: 'production. 1 of 2 merged tasks is live. A watcher is listening.',
      counts: '1/2 live',
      attention: false,
      allLive: false,
      dot: true,
      watcher: null,
      reports: null,
      details: {
        live: '1 of 2 merged tasks is live.',
        newest: { text: /^Newest went live .+\.$/, time: '2026-11-25T14:00:00Z' },
        watcher: 'A watcher is listening.',
        lastSignal: { text: /.+/, time: '2026-11-26T09:57:00Z' },
        reports: 'No open reports.',
      },
      asOf: { label: 'Deployment report', time: '2026-11-26T09:58:00Z' },
    },
    {
      served: strip,
      id: 'env-preview',
      name: 'preview. 2 of 2 merged tasks are live. A watcher is listening.',
      counts: '2/2 live',
      attention: false,
      allLive: true,
      dot: true,
      watcher: null,
      reports: null,
      details: {
        live: '2 of 2 merged tasks are live.',
        newest: { text: /^Newest went live .+\.$/, time: '2026-11-26T08:00:00Z' },
        watcher: 'A watcher is listening.',
        lastSignal: { text: /.+/, time: '2026-11-26T09:50:00Z' },
        reports: 'No open reports.',
      },
      asOf: null,
    },
    {
      served: single,
      id: 'env-qa',
      name: 'qa. 1 of 1 merged task is live. No watcher is listening.',
      counts: '1/1 live',
      attention: true,
      allLive: true,
      dot: false,
      watcher: 'No watcher',
      reports: null,
      details: {
        live: '1 of 1 merged task is live.',
        newest: { text: /^Newest went live .+\.$/, time: '2026-11-24T10:00:00Z' },
        watcher: 'No watcher is listening.',
        lastSignal: { text: 'No signal has arrived.' },
        reports: 'No open reports.',
      },
      // No signal has arrived, so the as-of time is a deployment report.
      asOf: { label: 'Deployment report', time: '2026-11-24T10:00:00Z' },
    },
    {
      // A line without a listening state shows no watcher words, no dot, and
      // no Watcher or Last signal row (req-production-feedback AC-2.2).
      served: single,
      id: 'env-edge',
      name: 'edge. 0 of 1 merged task are live.',
      counts: '0/1 live',
      attention: false,
      allLive: false,
      dot: false,
      watcher: null,
      reports: null,
      details: {
        live: '0 of 1 merged task are live.',
        newest: { text: 'No task is live here yet.' },
        reports: 'No open reports.',
      },
      // With no listening state, the as-of time shows as "As of" even when it
      // equals the last signal.
      asOf: { label: 'As of', time: '2026-11-26T09:40:00Z' },
    },
  ]
  const panelOf = (id: string) => page.locator(`[data-crate-live-details="${id}"]`)
  const expectRow = async (panel: ReturnType<typeof panelOf>, name: string, label: string, detail: Detail) => {
    const item = panel.locator(`[data-crate-live-detail="${name}"]`)
    await expect(item.locator('dt')).toHaveText(label)
    await expect(item.locator('dd')).toHaveText(detail.text)
    if (detail.time) {
      await expect(item.locator('dd time')).toHaveAttribute('datetime', detail.time)
      await expect(item.locator('dd time')).toHaveAttribute('title', /.+/)
    } else await expect(item.locator('time')).toHaveCount(0)
  }
  const expectEntries = async (served: string[]) => {
    await expect
      .poll(() =>
        section
          .locator('[data-crate-live-environment]')
          .evaluateAll((items) => items.map((item) => item.getAttribute('data-crate-live-environment'))),
      )
      .toEqual(served)
    for (const row of entries.filter((item) => item.served === served)) {
      const chip = entry(row.id)
      await expect(chip).toHaveAccessibleName(row.name)
      await expect(chip).toHaveAttribute('aria-expanded', 'false')
      await expect(chip).toHaveAttribute('aria-controls', /.+/)
      await expect(chip.locator('[data-crate-live-counts]')).toHaveText(row.counts)
      await expect(chip.locator('[data-crate-live-counts]')).toHaveClass(/tabular-nums/)
      await expect(chip).toHaveClass(row.attention ? /bg-attention-soft/ : /bg-card/)
      await expect(chip.locator('[data-live-ring]')).toHaveClass(row.allLive ? /text-positive/ : /text-muted/)
      await expect(chip.locator('[data-watcher-state="listening"]')).toHaveCount(row.dot ? 1 : 0)
      if (row.watcher) await expect(chip.locator('[data-watcher-state="not-listening"]')).toHaveText(row.watcher)
      else await expect(chip.locator('[data-watcher-state="not-listening"]')).toHaveCount(0)
      if (row.reports) await expect(chip.locator('[data-crate-live-reports]')).toHaveText(row.reports)
      else await expect(chip.locator('[data-crate-live-reports]')).toHaveCount(0)
      // Times show only in the details (DEC-154(2)).
      await expect(chip.locator('time')).toHaveCount(0)
    }
    // Closed entries show no details.
    await expect(page.locator('[data-crate-live-details]')).toHaveCount(0)
  }
  const expectDetails = async (id: string) => {
    const row = entries.find((item) => item.id === id)
    if (!row) throw new Error(`no row for ${id}`)
    const chip = entry(id)
    const panel = panelOf(id)
    await expect(chip).toHaveAttribute('aria-expanded', 'true')
    await expect(page.locator('[data-crate-live-details]')).toHaveCount(1)
    const dialog = page.locator(`[id="${await chip.getAttribute('aria-controls')}"]`)
    await expect(dialog).toHaveAttribute('role', 'dialog')
    await expect(dialog.locator('[data-crate-live-details]')).toHaveAttribute('data-crate-live-details', id)
    await expectRow(panel, 'live', 'Live', { text: row.details.live })
    await expectRow(panel, 'newest', 'Newest', row.details.newest)
    if (row.details.watcher) {
      await expectRow(panel, 'watcher', 'Watcher', { text: row.details.watcher })
      await expect(panel.locator('[data-crate-live-detail="watcher"] dd')).toHaveClass(
        row.details.watcher.startsWith('No') ? /text-attention/ : /text-foreground/,
      )
    } else await expect(panel.locator('[data-crate-live-detail="watcher"]')).toHaveCount(0)
    if (row.details.lastSignal) await expectRow(panel, 'last-signal', 'Last signal', row.details.lastSignal)
    else await expect(panel.locator('[data-crate-live-detail="last-signal"]')).toHaveCount(0)
    await expectRow(panel, 'reports', 'Reports', { text: row.details.reports })
    await expect(panel.locator('[data-crate-live-detail="reports"] dd')).toHaveClass(
      row.details.reports.startsWith('No') ? /text-foreground/ : /text-attention/,
    )
    if (row.asOf) {
      await expect(panel.locator('[data-live-as-of]')).toHaveCount(1)
      await expectRow(panel, 'as-of', row.asOf.label, { text: /.+/, time: row.asOf.time })
    } else await expect(panel.locator('[data-live-as-of]')).toHaveCount(0)
  }

  await expectEntries(strip)

  // Keyboard: Enter opens an entry and moves focus to its details, and Escape
  // closes them and returns focus to the entry.
  await entry('env-staging').focus()
  await page.keyboard.press('Enter')
  await expectDetails('env-staging')
  await expect(page.getByRole('dialog', { name: 'Live status in staging' })).toBeFocused()
  await page.keyboard.press('Escape')
  await expect(page.locator('[data-crate-live-details]')).toHaveCount(0)
  await expect(entry('env-staging')).toHaveAttribute('aria-expanded', 'false')
  await expect(entry('env-staging')).toBeFocused()

  // Space opens an entry, and activating it again closes it with focus on it.
  await entry('env-production').focus()
  await page.keyboard.press('Space')
  await expectDetails('env-production')
  await entry('env-production').click()
  await expect(page.locator('[data-crate-live-details]')).toHaveCount(0)
  await expect(entry('env-production')).toBeFocused()

  // Pointer: a click opens an entry, a click on another entry switches to its
  // details, and a click outside closes them and returns focus to the entry.
  await entry('env-preview').click()
  await expectDetails('env-preview')
  await entry('env-staging').click()
  await expectDetails('env-staging')
  await expect(entry('env-preview')).toHaveAttribute('aria-expanded', 'false')
  await expect(page.getByRole('dialog', { name: 'Live status in staging' })).toBeFocused()
  await page.locator('[data-crate-title]').click()
  await expect(page.locator('[data-crate-live-details]')).toHaveCount(0)
  await expect(entry('env-staging')).toBeFocused()

  // A refresh that reorders the entries keeps open details under their entry.
  // Preview gains an open report and moves before production, whose details
  // stay open, so the panel must follow production to its new place.
  await entry('env-production').click()
  await expectDetails('env-production')
  const productionPanel = page.getByRole('dialog', { name: 'Live status in production' })
  const anchorOffset = async () => {
    const chip = await entry('env-production').boundingBox()
    const panel = await productionPanel.boundingBox()
    const viewport = await page.evaluate(() => document.documentElement.clientWidth)
    if (!chip || !panel) return null
    const left = Math.max(8, Math.min(chip.x, viewport - panel.width - 8))
    return { left: Math.round(panel.x - left), top: Math.round(panel.y - (chip.y + chip.height)) }
  }
  await expect.poll(anchorOffset).toEqual({ left: 0, top: 6 })
  const before = await entry('env-production').boundingBox()
  const reads = crateReads(state)
  state.crate = {
    ...stripCrate(),
    environments: stripLines.map((line) =>
      line.environment.id === 'env-preview' ? { ...line, open_report_count: 1 } : line,
    ),
  }
  await page.clock.fastForward(60_000)
  await expect.poll(() => crateReads(state)).toBeGreaterThan(reads)
  await expect
    .poll(() =>
      section
        .locator('[data-crate-live-environment]')
        .evaluateAll((items) => items.map((item) => item.getAttribute('data-crate-live-environment'))),
    )
    .toEqual(['env-staging', 'env-preview', 'env-production'])
  await expect(productionPanel).toBeVisible()
  const after = await entry('env-production').boundingBox()
  expect(after?.x).not.toBe(before?.x)
  await expect.poll(anchorOffset).toEqual({ left: 0, top: 6 })
  await page.keyboard.press('Escape')
  await expect(page.locator('[data-crate-live-details]')).toHaveCount(0)

  // Each merged row names the served environments; a running row has none.
  await expect(page.locator('[data-crate-task="261120-a01"] [data-task-live-in]')).toHaveText(
    'Live in production, preview',
  )
  await expect(page.locator('[data-crate-task="261120-b02"] [data-task-live-in]')).toHaveText('Live in preview')
  await expect(page.locator('[data-crate-task="261120-c03"] [data-task-live-in]')).toHaveCount(0)

  // One merged task: a watcher that is not listening and has no signal, and a
  // line without a listening state.
  state.crate = singleCrate()
  await page.reload()
  await expectEntries(single)
  await entry('env-qa').click()
  await expectDetails('env-qa')
  await page.keyboard.press('Escape')
  await entry('env-edge').focus()
  await page.keyboard.press('Enter')
  await expectDetails('env-edge')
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
  event_unknown: [
    'Deployment reports: not confirmed. The App has read access to Deployments. Conveyor has not yet seen which events this installation sends.',
  ],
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
      const strip = page.getByRole('region', { name: 'Live status' })
      await expect(strip).toBeVisible()
      // The entries sit in the header: on a row of their own under the title
      // and the actions at 375 px, and before Stats in the title row at a
      // desktop width. The page never scrolls sideways, and no entry is cut
      // off at the top or bottom.
      const stats = page.locator('[data-crate-stats]')
      const stripBox = await strip.boundingBox()
      const statsBox = await stats.boundingBox()
      const titleBox = await page.locator('header h1').boundingBox()
      if (!stripBox || !statsBox || !titleBox) throw new Error('the header did not render')
      if (width < 1024) {
        expect(stripBox.y).toBeGreaterThanOrEqual(statsBox.y + statsBox.height - 4)
        expect(Math.abs(titleBox.y + titleBox.height / 2 - (statsBox.y + statsBox.height / 2))).toBeLessThan(8)
      } else {
        expect(Math.abs(stripBox.y + stripBox.height / 2 - (statsBox.y + statsBox.height / 2))).toBeLessThan(8)
        expect(stripBox.x + stripBox.width).toBeLessThanOrEqual(statsBox.x)
      }
      for (const chip of await strip.locator('[data-crate-live-environment]').all()) {
        const box = await chip.boundingBox()
        if (!box) throw new Error('an entry did not render')
        expect(box.y).toBeGreaterThanOrEqual(stripBox.y)
        expect(box.y + box.height).toBeLessThanOrEqual(stripBox.y + stripBox.height)
      }
      const overflow = () =>
        page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)
      expect(await overflow()).toBeLessThanOrEqual(0)
      await capture(page, 'crate-live-status', width)
      // The last entry's details, after the strip scrolls to it, stay inside
      // the viewport.
      const last = strip.locator('[data-crate-live-environment]').last()
      await last.scrollIntoViewIfNeeded()
      await last.click()
      const panel = page.getByRole('dialog', { name: /^Live status in / })
      await expect(panel).toBeVisible()
      const panelBox = await panel.boundingBox()
      if (!panelBox) throw new Error('the details did not render')
      expect(panelBox.x).toBeGreaterThanOrEqual(0)
      expect(panelBox.x + panelBox.width).toBeLessThanOrEqual(width)
      expect(panelBox.y + panelBox.height).toBeLessThanOrEqual(900)
      expect(await overflow()).toBeLessThanOrEqual(0)
      await capture(page, 'crate-live-status-open', width)
      await page.keyboard.press('Escape')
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
      for (const served of Object.keys(deploymentReportsText) as DeploymentReportsState[]) {
        state.githubApp = { ...settingsGitHubApp, deployment_reports: served }
        await page.goto('/w/demo/settings')
        // The Settings page scrolls inside itself, so the open row is captured
        // as an element.
        const region = await openSettingsRow(page, 'GitHub App')
        await region.locator('[data-deployment-reports]').scrollIntoViewIfNeeded()
        await capture(page, `github-app-deployment-reports-${served}`, width)
        await region.screenshot({ path: join(outputDir as string, `github-app-card-${served}-${width}.png`) })
      }
      // An installation without an account name still reads as installed.
      state.githubApp = { ...settingsGitHubApp, installation_account: '', deployment_reports: 'event_unknown' }
      await page.goto('/w/demo/settings')
      const header = settingsRowHeader(page, 'GitHub App')
      await expect(header).toContainText('Installed. Account name not available.')
      await header.scrollIntoViewIfNeeded()
      await capture(page, 'github-app-row-nameless', width)
      const nameless = await openSettingsRow(page, 'GitHub App')
      await nameless.screenshot({ path: join(outputDir as string, `github-app-card-nameless-${width}.png`) })
    })
  }
})
