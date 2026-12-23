// The Monitor page's observation and drift cards (component-monitor-drift;
// DEC-197). `GET /v1/monitor` serves one page of observations newest first
// with the workspace total, and one page of open drift oldest first with the
// whole count. The page asks for the default page, shows the first 20
// observations in served order, and counts the served total. The drift card
// joins the pages a person asks for. The fake server is reports-fixtures.ts,
// which answers in the shapes internal/httpapi writes.
import { expect, type Page, test } from '@playwright/test'
import type { MonitorObservation, MonitorStatus, RepositoryDrift } from '../src/lib/types'
import { gate, mockReportServer, monitorHeaders, monitorStatus, now, type Server } from './reports-fixtures'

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
    // Both open drift records fit the first page, and both show.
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

// A server that pages the open drift of each workspace as internal/httpapi
// does: the same limit and offset bounds, oldest first, with the whole count.
// It takes over the monitor routes of mockReportServer. An offset in `fail`
// answers 500, a gate in `hold` keeps that offset's answer back, and `whole`
// is an older server that ignores the page.
interface DriftServer {
  drift: Record<string, RepositoryDrift[]>
  fail: Set<number>
  hold: Map<number, Promise<void>>
  whole: boolean
  // One entry for each read: its workspace and offset.
  reads: string[]
}

async function serveDrift(page: Page, count: number): Promise<DriftServer> {
  const server: DriftServer = {
    drift: { demo: driftList(0, count), other: driftList(500, 620) },
    fail: new Set(),
    hold: new Map(),
    whole: false,
    reads: [],
  }
  await page.route(/\/v1\/monitor(\/|\?|$)/, async (route) => {
    const url = new URL(route.request().url())
    const workspace = url.searchParams.get('workspace_id') ?? ''
    const resolved = url.pathname.match(/^\/v1\/monitor\/drift\/(.+)\/resolve$/)
    if (resolved) {
      const record = server.drift[workspace].find((item) => item.id === resolved[1])
      server.drift[workspace] = server.drift[workspace].filter((item) => item !== record)
      return route.fulfill({ json: record })
    }
    // The first read names no page, and each later one names both values.
    const params = url.searchParams
    expect([params.get('limit'), params.has('offset')]).toEqual(params.has('offset') ? ['50', true] : [null, false])
    const offset = Number(params.get('offset') ?? 0)
    server.reads.push(`${workspace} ${offset}`)
    await server.hold.get(offset)
    if (server.fail.has(offset)) return route.fulfill({ status: 500, json: { message: 'internal server error' } })
    const all = server.drift[workspace]
    const status = monitorStatus({
      workspace_id: workspace,
      drift: server.whole ? all : all.slice(offset, offset + 50),
      drift_count: all.length,
      oldest_drift_age: 90 * 60 * 1_000_000_000,
    })
    return route.fulfill({ json: status, headers: monitorHeaders(status, 50, offset) })
  })
  return server
}

// The records drift-<from> to drift-<to - 1>, oldest first.
function driftList(from: number, to: number) {
  return Array.from({ length: to - from }, (_, index) => {
    const id = `drift-${String(from + index).padStart(3, '0')}`
    return drift(id, 2_000 - from - index)
  })
}

type DriftControl = 'Load more' | 'Loading…' | 'Try again' | 'none'

test.describe('the Monitor drift card', () => {
  test('loads and refreshes open drift pages', async ({ page }) => {
    test.setTimeout(120_000)
    await page.clock.install({ time: now })
    await mockReportServer(page)
    const server = await serveDrift(page, 103)
    const card = page.locator('[data-monitor-drift]')
    const button = (name: string) => card.getByRole('button', { name, exact: true })
    const outcome = (id: string) => page.getByLabel(`Resolution outcome for ${id}`)
    const requirement = (id: string) => page.getByLabel(`Confirmed requirement for ${id}`)
    const ids = (records: RepositoryDrift[]) => records.map((item) => item.id)
    // expect.poll with short waits, because every answer is local.
    const soon = <T>(read: () => T | Promise<T>, message?: string) =>
      expect.poll(read, { message, intervals: [20, 50, 100] })
    const shown = () =>
      card
        .locator('[data-drift-row] form')
        .evaluateAll((forms) => forms.map((form) => form.getAttribute('aria-label')?.replace('Resolve drift ', '')))
    // The rows in order, the badge, and the one control of the card.
    const expectCard = async (name: string, rows: string[], badge: number, control: DriftControl) => {
      await soon(shown, name).toEqual(rows)
      await expect(card.locator('[data-drift-total]'), name).toHaveText(String(badge))
      for (const label of ['Load more', 'Loading…', 'Try again'] as const)
        await expect(button(label), `${name}: ${label}`).toHaveCount(label === control ? 1 : 0)
      if (control === 'Loading…') await expect(button(control), name).toBeDisabled()
      await expect(card.getByText('Some changes did not load.'), name).toHaveCount(control === 'Try again' ? 1 : 0)
    }
    // Opens the page anew with this many records, and asks for the pages.
    const open = async (count: number, pages: number, whole = false) => {
      server.drift.demo = driftList(0, count)
      server.fail.clear()
      server.hold.clear()
      server.whole = whole
      server.reads = []
      await page.goto('/w/demo/monitor')
      await soon(async () => (await shown()).length).toBe(whole ? count : Math.min(50, count))
      for (let asked = 1; asked < pages; asked++) {
        await button('Load more').click()
        await soon(async () => (await shown()).length).toBe(Math.min(50 * (asked + 1), count))
      }
    }
    // Runs the clock once no monitor read is out: a poll skips a page whose
    // earlier read has not returned.
    const tick = async (time: number) => {
      await page.waitForFunction(
        () =>
          (
            window as unknown as { __conveyorQueryClient: { isFetching(filter: object): number } }
          ).__conveyorQueryClient.isFetching({ queryKey: ['monitor'] }) === 0,
        undefined,
        { polling: 20 },
      )
      await page.clock.runFor(time)
    }
    // Runs one 15-second poll and expects it to read these offsets. `retry`
    // runs the clock past the one retry of a failed read.
    const poll = async (offsets: number[], retry = false) => {
      server.reads = []
      await tick(15_000)
      if (retry) await page.clock.runFor(2_000)
      await soon(readOffsets).toEqual(offsets)
    }
    const readOffsets = () => [...new Set(server.reads.map((read) => Number(read.split(' ')[1])))].sort((a, b) => a - b)

    await test.step('a press loads one page, and drafts survive a load and a poll', async () => {
      await open(103, 1)
      const all = ids(server.drift.demo)
      await expectCard('first page', all.slice(0, 50), 103, 'Load more')
      expect(server.reads).toEqual(['demo 0'])
      await outcome('drift-005').selectOption('requirements_amended')
      await requirement('drift-005').selectOption('req-context')

      const held = gate()
      server.hold.set(50, held.promise)
      await button('Load more').click()
      await expectCard('first page, press', all.slice(0, 50), 103, 'Loading…')
      // A press while the page loads asks for nothing.
      await button('Loading…').click({ force: true })
      await soon(() => server.reads).toEqual(['demo 0', 'demo 50'])
      held.open()
      server.hold.clear()
      await expectCard('second page', all.slice(0, 100), 103, 'Load more')
      expect(server.reads).toEqual(['demo 0', 'demo 50'])

      await outcome('drift-060').selectOption('change_reverted')
      const last = gate()
      server.hold.set(100, last.promise)
      await button('Load more').click()
      await expectCard('second page, press', all.slice(0, 100), 103, 'Loading…')
      last.open()
      server.hold.clear()
      await expectCard('every page', all, 103, 'none')
      const drafts = async () => {
        await expect(outcome('drift-005')).toHaveValue('requirements_amended')
        await expect(requirement('drift-005')).toHaveValue('req-context')
        await expect(outcome('drift-060')).toHaveValue('change_reverted')
      }
      await drafts()
      await poll([0, 50, 100])
      await expectCard('every page after a poll', all, 103, 'none')
      await drafts()
    })

    // Each column of the plan's state table: the pages asked for, and whether
    // they held every record before a new one arrived.
    for (const column of [
      { name: 'first', count: 103, pages: 1, offsets: [0], grown: 'Load more', later: null },
      { name: 'two', count: 103, pages: 2, offsets: [0, 50], grown: 'Load more', later: 'drift-070' },
      { name: 'all', count: 100, pages: 2, offsets: [0, 50], grown: 'Load more', later: 'drift-070' },
    ] as const) {
      await test.step(`${column.name}: a poll, a new row, and closed rows`, async () => {
        await open(column.count, column.pages)
        const control: DriftControl = column.name === 'all' ? 'none' : 'Load more'
        const asked = column.pages * 50
        const joined = () => ids(server.drift.demo).slice(0, asked)
        await expectCard('opened', joined(), column.count, control)
        await poll([...column.offsets])
        await expectCard('same poll', joined(), column.count, control)

        server.drift.demo.push(...driftList(column.count, column.count + 1))
        await poll([...column.offsets])
        await expectCard('new row', joined(), column.count + 1, column.grown)

        // A resolution reads every asked page again, and the row stays until
        // the reads return.
        const before = joined()
        const held = gate()
        for (const offset of column.offsets) server.hold.set(offset, held.promise)
        server.reads = []
        await card
          .getByRole('form', { name: 'Resolve drift drift-000' })
          .getByRole('button', { name: 'Resolve' })
          .click()
        await soon(readOffsets, 'reads after the resolution').toEqual([...column.offsets])
        await expect(card.getByRole('button', { name: 'Resolving…' })).toBeVisible()
        expect(await shown()).toEqual(before)
        held.open()
        server.hold.clear()
        await expectCard('first row closed', joined(), column.count, control)
        expect(joined()).not.toContain('drift-000')

        if (column.later) expect(joined()).toContain(column.later)
        const closed = column.later ?? `drift-${column.count - 1}`
        server.drift.demo = server.drift.demo.filter((item) => item.id !== closed)
        await poll([...column.offsets])
        await expectCard('later row closed', joined(), column.count - 1, control)
      })
    }

    await test.step('a failed later page keeps the rows, and Try again reads only that page', async () => {
      await open(103, 1)
      const all = ids(server.drift.demo)
      server.fail.add(50)
      await button('Load more').click()
      await page.clock.runFor(2_000)
      await expectCard('first, later page fails', all.slice(0, 50), 103, 'Try again')
      server.fail.clear()
      await button('Try again').click()
      await expectCard('second page after a retry', all.slice(0, 100), 103, 'Load more')

      server.fail.add(100)
      await button('Load more').click()
      await page.clock.runFor(2_000)
      await expectCard('two, later page fails', all.slice(0, 100), 103, 'Try again')
      server.fail.clear()
      server.reads = []
      await button('Try again').click()
      await expectCard('every page after a retry', all, 103, 'none')
      expect(server.reads).toEqual(['demo 100'])

      server.fail.add(50)
      await poll([0, 50, 100], true)
      await expectCard('all, later page fails', all, 103, 'Try again')
      server.fail.clear()
      server.reads = []
      await button('Try again').click()
      await expectCard('all after a retry', all, 103, 'none')
      expect(server.reads).toEqual(['demo 50'])
    })

    await test.step('a failed first page keeps the page error and adds no control', async () => {
      const pageError = page.getByText('Internal server error.')
      for (const [pages, control] of [
        [1, 'Load more'],
        [2, 'Load more'],
        [3, 'none'],
      ] as const) {
        await open(103, pages)
        const all = ids(server.drift.demo)
        server.fail.add(0)
        await poll([0, 50, 100].slice(0, pages), 2_000)
        await expect(pageError).toBeVisible()
        await expectCard(`first read fails at ${pages}`, all.slice(0, 50 * pages), 103, control)
        server.fail.clear()
        await poll([0, 50, 100].slice(0, pages))
        await expect(pageError).toHaveCount(0)
      }
      // A cold failure shows no row and no control until a read succeeds.
      server.fail.add(0)
      await page.goto('/w/demo/monitor')
      await page.clock.runFor(2_000)
      await expect(pageError).toBeVisible()
      await expectCard('cold first read fails', [], 0, 'none')
      server.fail.clear()
      await poll([0])
      await expectCard('cold recovery', ids(server.drift.demo).slice(0, 50), 103, 'Load more')
    })

    await test.step('a list that moves between reads shows each row once and repairs itself', async () => {
      // An older record arrives after the first page: the second page serves
      // drift-049 again.
      await open(103, 1)
      const all = ids(server.drift.demo)
      server.drift.demo.unshift(drift('drift-old', 3_000))
      await button('Load more').click()
      await expectCard('overlap', all.slice(0, 99), 103, 'Load more')
      await poll([0, 50])
      await expectCard('overlap repaired', ['drift-old', ...all.slice(0, 99)], 104, 'Load more')

      // A record closes after the first page: no page serves drift-050, and
      // no page is left to ask for.
      await open(103, 1)
      server.drift.demo = server.drift.demo.filter((item) => item.id !== 'drift-010')
      await button('Load more').click()
      await expectCard('gap, two pages', [...all.slice(0, 50), ...all.slice(51, 101)], 103, 'Load more')
      await button('Load more').click()
      await expectCard('gap, every page', [...all.slice(0, 50), ...all.slice(51)], 103, 'none')
      await poll([0, 50, 100])
      await expectCard('gap repaired', ids(server.drift.demo), 102, 'none')
    })

    await test.step('a page past the count is not read until the list grows again', async () => {
      await open(103, 3)
      server.drift.demo = driftList(0, 80)
      await tick(15_000)
      await expectCard('shrunk', ids(server.drift.demo), 80, 'none')
      // The second poll starts once the first one's reads have returned, so
      // the log holds every read of the first.
      server.reads = []
      await tick(15_000)
      await tick(15_000)
      await soon(() => server.reads.filter((read) => read === 'demo 50').length).toBe(2)
      expect(readOffsets()).toEqual([0, 50])
      server.drift.demo = driftList(0, 103)
      await poll([0, 50, 100])
      await expectCard('grown again', ids(server.drift.demo), 103, 'none')
    })

    await test.step('a workspace switch starts again at the first page', async () => {
      const visit = (workspace: string) =>
        page.evaluate((id) => window.history.pushState({}, '', `/w/${id}/monitor`), workspace)
      for (const pages of [1, 2, 3]) {
        await open(103, pages)
        const held = gate()
        server.hold.set(0, held.promise)
        server.reads = []
        await visit('other')
        await expect(page).toHaveURL(/\/w\/other\/monitor$/)
        await soon(() => server.reads).toContain('other 0')
        await expectCard(`switch at ${pages}, cold`, [], 0, 'none')
        held.open()
        server.hold.clear()
        const other = ids(server.drift.other)
        await expectCard(`switch at ${pages}`, other.slice(0, 50), 120, 'Load more')
        expect(server.reads.filter((read) => read.startsWith('other'))).toEqual(['other 0'])
        await button('Load more').click()
        await expectCard(`switch at ${pages}, press`, other.slice(0, 100), 120, 'Load more')
      }
    })

    await test.step('an older server that returns every record shows no control', async () => {
      await open(120, 1, true)
      await expectCard('older server', ids(server.drift.demo), 120, 'none')
      await poll([0])
      await expectCard('older server after a poll', ids(server.drift.demo), 120, 'none')
    })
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

        // The drift card with each control: load more, loading, and a failure.
        const drifting = await serveDrift(page, 103)
        const control = page
          .locator('[data-monitor-drift]')
          .getByRole('button', { name: /^(Load more|Loading…|Try again)$/ })
        const shoot = async (state: string) => {
          await control.scrollIntoViewIfNeeded()
          await page.screenshot({ path: `${screenshotDir}/monitor-drift-${state}-${name}.png`, animations: 'disabled' })
        }
        await page.setViewportSize({ width, height: 700 })
        await page.goto('/w/demo/monitor')
        await expect(control).toHaveText('Load more')
        await shoot('control')
        const held = gate()
        drifting.hold.set(50, held.promise)
        await control.click()
        await expect(control).toHaveText('Loading…')
        await shoot('pending')
        drifting.fail.add(50)
        held.open()
        await expect(control).toHaveText('Try again')
        await shoot('error')
        await context.close()
      })
    }
  })
})
