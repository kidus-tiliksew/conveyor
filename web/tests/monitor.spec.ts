// The Monitor page's observation card (component-monitor-drift, Public
// surfaces; DEC-105(4)). `GET /v1/monitor` serves one page of observations
// newest first with the workspace total. The page asks for the default page,
// shows the first 20 rows in served order, and counts the served total. The
// fake server is reports-fixtures.ts, which answers in the shapes
// internal/httpapi writes.
import { expect, type Page, test } from '@playwright/test'
import type { MonitorObservation, MonitorStatus, RepositoryDrift } from '../src/lib/types'
import { monitorHeaders, monitorStatus, mockReportServer, now, type Server } from './reports-fixtures'

function observation(index: number, overrides: Partial<MonitorObservation> = {}): MonitorObservation {
  const id = `commit-${String(index).padStart(4, '0')}`
  const at = new Date(now.getTime() - (5_000 - index) * 60_000).toISOString()
  return {
    workspace_id: 'demo',
    repository: 'conveyor',
    kind: 'direct_push',
    occurrence_id: id,
    source_url: `https://github.com/acme/conveyor/commit/${id}`,
    commit_sha: id,
    state: 'observed',
    deduplicated_count: 0,
    created_at: at,
    updated_at: at,
    ...overrides,
  }
}

function drift(id: string, minutes: number): RepositoryDrift {
  return {
    id,
    workspace_id: 'demo',
    repository: 'conveyor',
    kind: 'direct_push',
    source_url: `https://github.com/acme/conveyor/commit/${id}`,
    commit_sha: `${id}-sha`,
    task_id: `task-${id}`,
    detected_at: new Date(now.getTime() - minutes * 60_000).toISOString(),
  }
}

// The default page of a busy workspace: the newest 50 of 2,172 observations,
// newest first, and two unresolved drift records.
const busy = monitorStatus({
  observations: Array.from({ length: 50 }, (_, offset) =>
    observation(
      2171 - offset,
      offset === 0
        ? {
            task_id: 'task-newest',
            task_outcome: 'created',
            deduplicated_count: 2,
            last_error: 'GitHub answered 502.',
          }
        : {},
    ),
  ),
  observations_total: 2172,
  activity_total: 90_690,
  drift: [drift('drift-old', 90), drift('drift-new', 5)],
  drift_count: 2,
  oldest_drift_age: 90 * 60 * 1_000_000_000,
})

function serve(server: Server, status: MonitorStatus | (() => MonitorStatus | 'fail')) {
  server.monitorAnswer = () => {
    const served = typeof status === 'function' ? status() : status
    if (served === 'fail') return { status: 500, json: { message: 'internal server error' } }
    return { status: 200, json: served, headers: monitorHeaders(served) }
  }
}

const observationCard = (page: Page) => page.locator('[data-monitor-observations]')
const rows = (page: Page) => observationCard(page).locator('[data-observation-row]')

test.describe('the Monitor observation card', () => {
  test('shows the newest 20 served observations and the served total', async ({ page }) => {
    await page.clock.setFixedTime(now)
    const server = await mockReportServer(page)
    serve(server, busy)
    await page.goto('/w/demo/monitor')

    await expect(rows(page)).toHaveCount(20)
    await expect(observationCard(page).locator('[data-observation-total]')).toHaveText('2172')
    // Served order, not reversed: the newest row first, the 20th row last.
    await expect(rows(page).first()).toContainText('conveyor · commit-2171')
    await expect(rows(page).nth(19)).toContainText('conveyor · commit-2152')
    await expect(observationCard(page)).not.toContainText('commit-2151')
    // The first row keeps its outcome, duplicates, task link, and error.
    await expect(rows(page).first()).toContainText('created')
    await expect(rows(page).first()).toContainText('2 duplicates')
    await expect(rows(page).first().getByRole('link', { name: 'Task' })).toHaveAttribute(
      'href',
      '/w/demo/tasks/task-newest',
    )
    await expect(rows(page).first()).toContainText('GitHub answered 502.')
    // Drift is not paged: every served record shows.
    await expect(page.locator('[data-drift-row]')).toHaveCount(2)
    // The poll asks for the default page: no limit and no offset.
    const reads = server.gets.filter((get) => get.startsWith('/v1/monitor?'))
    expect(reads.length).toBeGreaterThan(0)
    for (const read of reads) {
      const params = new URL(read, 'http://dashboard.test').searchParams
      expect([params.has('limit'), params.has('offset')]).toEqual([false, false])
    }
  })

  test('counts the served rows when the total is absent, and shows an empty history', async ({ page }) => {
    await page.clock.setFixedTime(now)
    const server = await mockReportServer(page)
    const cases: Array<{ name: string; status: MonitorStatus; badge: string; shown: string[]; empty: boolean }> = [
      {
        name: 'an older server with no total',
        status: {
          ...monitorStatus({ observations: [observation(3), observation(2), observation(1)] }),
          observations_total: undefined,
        },
        badge: '3',
        shown: ['commit-0003', 'commit-0002', 'commit-0001'],
        empty: false,
      },
      {
        name: 'a served total of zero',
        status: monitorStatus({ observations: [], observations_total: 0 }),
        badge: '0',
        shown: [],
        empty: true,
      },
      {
        name: 'fewer served rows than the cap',
        status: monitorStatus({ observations: [observation(9), observation(8)], observations_total: 2 }),
        badge: '2',
        shown: ['commit-0009', 'commit-0008'],
        empty: false,
      },
    ]
    for (const item of cases) {
      await test.step(item.name, async () => {
        serve(server, item.status)
        await page.goto('/w/demo/monitor')
        await expect(observationCard(page).locator('[data-observation-total]')).toHaveText(item.badge)
        await expect(rows(page)).toHaveCount(item.shown.length)
        for (const [index, id] of item.shown.entries()) await expect(rows(page).nth(index)).toContainText(id)
        await expect(observationCard(page).getByText('No signals observed yet.')).toHaveCount(item.empty ? 1 : 0)
      })
    }
  })

  test('keeps the last served rows and shows the error when a poll fails', async ({ page }) => {
    await page.clock.install({ time: now })
    const server = await mockReportServer(page)
    let fail = false
    serve(server, () => (fail ? 'fail' : busy))
    await page.goto('/w/demo/monitor')
    await expect(rows(page)).toHaveCount(20)

    fail = true
    // The 15-second poll fails, and so does its one retry.
    await page.clock.runFor(16_000)
    await page.clock.runFor(5_000)
    await expect(page.getByText('Internal server error.')).toBeVisible()
    await expect(rows(page)).toHaveCount(20)
    await expect(observationCard(page).locator('[data-observation-total]')).toHaveText('2172')
  })
})

// Screenshots for the pull request: set CONVEYOR_SCREENSHOT_DIR to a
// directory outside the checkout, such as $CONVEYOR_TASK_CACHE/tmp. They are
// never committed.
const screenshotDir = process.env.CONVEYOR_SCREENSHOT_DIR

test.describe('screenshots of the Monitor page', () => {
  test.skip(!screenshotDir, 'CONVEYOR_SCREENSHOT_DIR is not set')
  test('renders the busy Monitor page at 375 px and 1440 px', async ({ browser, baseURL }) => {
    test.setTimeout(120_000)
    // The page scrolls inside its own container, so each viewport is tall
    // enough to hold the whole page down to the last observation row.
    for (const [name, width, height] of [
      ['375', 375, 2400],
      ['desktop', 1440, 1500],
    ] as const) {
      await test.step(`${width} px`, async () => {
        const context = await browser.newContext({ baseURL, viewport: { width, height } })
        const page = await context.newPage()
        await page.clock.setFixedTime(now)
        const server = await mockReportServer(page)
        serve(server, busy)
        await page.goto('/w/demo/monitor')
        await expect(rows(page)).toHaveCount(20)
        await page.screenshot({ path: `${screenshotDir}/monitor-${name}.png`, fullPage: true, animations: 'disabled' })
        await context.close()
      })
    }
  })
})
