import { type Browser, expect, type Locator, type Page, type Request, type Route, test } from '@playwright/test'
import {
  type BoardLaneRead,
  type BoardLaneRows,
  boardLaneRead,
  fulfillBoardLanes,
  isBoardLanePath,
} from './helpers/board-lanes'
import { callerIdentity } from './helpers/caller-identity'
import { installQueryClientProbe, withQueryClient } from './helpers/query-client'
import { controlWorkspaceChanges } from './helpers/workspace-changes'

// Board filter option lists (task 261206-c8e22e; component-web-task-surfaces;
// req-operator-next-action AC-6.13). The requirement and System Design lists
// load only once the Filters menu has opened on this mount, or while a filter
// in that list is active. The closed default Board reads neither. Every
// "no request" assertion waits first on a positive signal: an activity read,
// or the activity read that the change stream's `ready` refresh sends.

const at = '2026-12-01T09:00:00Z'

type Workspace = 'demo' | 'other'

const requirementLists: Record<Workspace, unknown[]> = {
  demo: [
    { requirement: { id: 'req-alpha', title: 'Alpha intake rules' }, current_version: 2 },
    { requirement: { id: 'req-beta', title: 'Beta review gates' }, current_version: 1 },
    // A requirement with no confirmed version is no filter option.
    { requirement: { id: 'req-draft', title: 'Draft requirement' }, current_version: null },
  ],
  other: [{ requirement: { id: 'req-other', title: 'Other workspace requirement' }, current_version: 1 }],
}
const designLists: Record<Workspace, unknown[]> = {
  demo: [
    { document: { id: 'design-api', title: 'HTTP API design' }, current_version: 3 },
    { document: { id: 'design-web', title: 'Web dashboard design' }, current_version: 1 },
  ],
  other: [{ document: { id: 'design-other', title: 'Other workspace design' }, current_version: 1 }],
}

function card(workspace: Workspace, id: string, title: string, label: string, created: string) {
  return {
    task: { id, workspace, title, repo: 'conveyor', branch: `conveyor/${id}`, state: 'running', created_at: created },
    latest_stage: 'implement',
    last_event_at: at,
    needs_attention: false,
    next_action: {
      label,
      actor: 'agent',
      kind: 'working',
      judgment: false,
      summary: `${label} summary.`,
      deadline: null,
    },
  }
}

const cards: Record<Workspace, ReturnType<typeof card>[]> = {
  demo: [
    card('demo', 'task-newer', 'Newer demo task', 'Server label newer', '2026-12-02T09:00:00Z'),
    card('demo', 'task-older', 'Older demo task', 'Server label older', '2026-12-01T09:00:00Z'),
  ],
  other: [card('other', 'task-other', 'Other workspace task', 'Server label other', at)],
}

// A long column in server order: one minute apart, newest first, from 001.
// minute sets how old the first card is, so two columns can interleave.
function column(prefix: string, count: number, workspace: Workspace = 'demo', minute = 0) {
  const newest = Date.parse('2026-12-01T09:00:00Z')
  return Array.from({ length: count }, (_, index) => {
    const id = `${prefix}${String(index + 1).padStart(3, '0')}`
    return card(workspace, id, `Task ${id}`, 'Working', new Date(newest - (minute + index) * 60_000).toISOString())
  })
}

const ids = (rows: ReturnType<typeof column>) => rows.map((row) => row.task.id)

// The served lists and every request the Board sent, by workspace.
type BoardServer = {
  sent: Array<{ path: string; workspace: string; params: URLSearchParams }>
  failRequirements: boolean
  // The rows of each column, as the spec placed them. A spec changes them to
  // stand for a write.
  rows: Record<Workspace, BoardLaneRows>
  // The tag of the next answers, or undefined for answers without one.
  etag: string | undefined
  // Every Board read in the order it started, and the ones the page cancelled.
  reads: BoardLaneRead[]
  cancelled: string[]
  // The Board reads that run now and the most that ever ran at once.
  running: number
  peak: number
  // Answers a Board read itself when it returns true, after any hold.
  answer?: (read: BoardLaneRead, route: Route) => Promise<boolean>
}

// A Board read in short: the column, or 'all', with its limit and offset.
const inShort = (read: BoardLaneRead) =>
  read.offset === null ? `${read.lane || 'all'} ${read.limit}` : `${read.lane} ${read.limit} from ${read.offset}`

// A promise that the test settles itself, so a wait ends by an act and not by time.
function gate() {
  let open = () => {}
  const opened = new Promise<void>((resolve) => {
    open = resolve
  })
  return { opened, open }
}

function workspaceOf(request: Request) {
  return new URL(request.url()).searchParams.get('workspace_id') ?? request.headers()['x-workspace-id'] ?? ''
}

async function mockBoard(page: Page, saved: Partial<Record<Workspace, Record<string, unknown>>> = {}) {
  const server: BoardServer = {
    sent: [],
    failRequirements: false,
    rows: { demo: { implement: cards.demo }, other: { implement: cards.other } },
    etag: undefined,
    reads: [],
    cancelled: [],
    running: 0,
    peak: 0,
  }
  page.on('requestfailed', (request) => {
    if (isBoardLanePath(new URL(request.url()).pathname)) server.cancelled.push(inShort(boardLaneRead(request)))
  })
  await page.addInitScript((filters) => {
    localStorage.setItem('conveyor-workspace', 'demo')
    for (const [workspace, filter] of Object.entries(filters)) {
      localStorage.setItem(`conveyor-task-filters:board:${workspace}`, JSON.stringify(filter))
    }
  }, saved)
  await page.route('**/v1/**', async (route) => {
    const request = route.request()
    const url = new URL(request.url())
    const workspace = workspaceOf(request)
    server.sent.push({ path: url.pathname, workspace, params: url.searchParams })
    const listed = workspace === 'other' ? 'other' : 'demo'
    switch (url.pathname) {
      case '/v1/workspaces':
        return route.fulfill({
          json: [
            { id: 'demo', name: 'Demo' },
            { id: 'other', name: 'Other' },
          ],
        })
      case '/v1/me':
        return route.fulfill({
          json: callerIdentity({ id: 'operator', email: 'operator@example.test', role: 'operator' }, request),
        })
      case '/v1/workspace':
        return route.fulfill({ json: { workspace, repos: [] } })
      case '/v1/pending-proposals':
        return route.fulfill({ json: { items: [], attention: { total: 0, task_count: 0, pending_proposal_count: 0 } } })
      case '/v1/requirements':
        if (server.failRequirements) return route.fulfill({ status: 500, json: { error: 'internal', message: 'x' } })
        return route.fulfill({ json: requirementLists[listed] })
      case '/v1/system-designs':
        return route.fulfill({ json: designLists[listed] })
    }
    if (isBoardLanePath(url.pathname)) {
      const read = boardLaneRead(request)
      server.reads.push(read)
      server.running++
      server.peak = Math.max(server.peak, server.running)
      try {
        if (await server.answer?.(read, route)) return
        await fulfillBoardLanes(route, server.rows[listed], server.etag)
      } finally {
        server.running--
      }
      return
    }
    if (url.pathname === `/v1/workspaces/${listed}/members`) {
      return route.fulfill({
        json: [
          {
            user_id: `usr_${listed}`,
            email: `${listed}@example.test`,
            display_name: `${listed} member`,
            role: 'operator',
          },
        ],
      })
    }
    return route.fulfill({ json: [] })
  })
  const count = (path: string, workspace: Workspace) =>
    server.sent.filter((entry) => entry.path === path && entry.workspace === workspace).length
  return {
    server,
    // The requirement (R) and System Design (D) list reads of one workspace.
    lists: (workspace: Workspace) => ({
      R: count('/v1/requirements', workspace),
      D: count('/v1/system-designs', workspace),
    }),
    activity: (workspace: Workspace) => count('/v1/board/lanes', workspace),
    members: (workspace: Workspace) =>
      server.sent.filter((entry) => entry.path === `/v1/workspaces/${workspace}/members`).length,
    lastActivity: (workspace: Workspace) =>
      server.sent.filter((entry) => entry.path === '/v1/board/lanes' && entry.workspace === workspace).at(-1)?.params,
  }
}

type Board = Awaited<ReturnType<typeof mockBoard>>

const laneOf = (page: Page, name: string) => page.getByRole('region', { name, exact: true })
const moreIn = (page: Page, name: string) => laneOf(page, name).getByRole('button')
const laneIds = (page: Page, name: string) =>
  laneOf(page, name)
    .locator('a[href*="/tasks/"]')
    .evaluateAll((links) => links.map((link) => link.getAttribute('href')?.split('/').pop()))
const reads = (board: Board) => board.server.reads.map(inShort)

// The one Board entry of a workspace: how its read stands, and its data.
function boardEntries(page: Page, workspace: Workspace) {
  return withQueryClient(
    page,
    (client, id) =>
      client
        .getQueryCache()
        .getAll()
        .filter((query) => query.queryKey[0] === 'activity' && query.queryKey[1] === id)
        .map(({ state }) => ({
          fetching: (state as unknown as { fetchStatus: string }).fetchStatus === 'fetching',
          data: JSON.stringify(state.data),
        })),
    workspace,
  )
}

// Waits until the Board sent count reads and its last pass has settled, so a
// check that no further read follows covers every read the pass could send.
async function settledAt(page: Page, board: Board, count: number) {
  await expect.poll(() => board.server.reads.length).toBeGreaterThanOrEqual(count)
  await expect.poll(async () => (await boardEntries(page, 'demo')).map((entry) => entry.fetching)).toEqual([false])
  expect(board.server.reads).toHaveLength(count)
}

// Holds column pages after the browser has read and decoded them, which is
// later than any cancelled request can reach.
async function holdDecodedPages(page: Page) {
  await page.addInitScript(() => {
    const target = window as unknown as { __decoded: number; __releaseDecoded: () => void }
    target.__decoded = 0
    const released = new Promise<void>((resolve) => {
      target.__releaseDecoded = resolve
    })
    const json = Response.prototype.json
    Response.prototype.json = async function () {
      const body = await json.call(this)
      if (new URL(this.url).pathname.startsWith('/v1/board/lanes/')) {
        target.__decoded++
        await released
      }
      return body
    }
  })
  type Held = { __decoded: number; __releaseDecoded: () => void }
  return {
    decoded: () => page.evaluate(() => (window as unknown as Held).__decoded),
    // Returns after the page has run what follows the held reply.
    release: () =>
      page.evaluate(async () => {
        ;(window as unknown as Held).__releaseDecoded()
        await new Promise((resolve) => setTimeout(resolve))
      }),
  }
}

const filtersButton = (page: Page) => page.getByRole('button', { name: 'Filters', exact: true })
const cardShown = (page: Page, title: string) =>
  expect(page.getByRole('link', { name: new RegExp(`^${title}`) })).toBeVisible()

// Waits for the activity read that the change stream's `ready` sends, so
// the list counts that follow cover every request the refresh could send.
async function readyRefresh(board: Board, changes: Awaited<ReturnType<typeof controlWorkspaceChanges>>, ws: Workspace) {
  const before = board.activity(ws)
  await changes.ready()
  await expect.poll(() => board.activity(ws)).toBeGreaterThan(before)
}

async function openCategory(page: Page, name: 'Requirement' | 'System Design') {
  if ((await filtersButton(page).getAttribute('aria-expanded')) !== 'true') await filtersButton(page).click()
  await page.getByRole('tab', { name, exact: true }).click()
  return page.getByRole('listbox', { name })
}

test('the default Board defers both lists until Filters opens', async ({ page }) => {
  const changes = await controlWorkspaceChanges(page)
  const board = await mockBoard(page)
  await page.goto('/w/demo')
  await cardShown(page, 'Newer demo task')
  // Mount and the ready refresh: never opened, no list filter.
  await readyRefresh(board, changes, 'demo')
  expect(board.lists('demo')).toEqual({ R: 0, D: 0 })

  // The first open starts both reads, and the full option sets render.
  await filtersButton(page).click()
  await expect.poll(() => board.lists('demo')).toEqual({ R: 1, D: 1 })
  const requirements = await openCategory(page, 'Requirement')
  await expect(requirements.getByRole('option')).toHaveText([
    'Any requirement',
    'Alpha intake rules',
    'Beta review gates',
  ])
  const designs = await openCategory(page, 'System Design')
  await expect(designs.getByRole('option')).toHaveText(['Any system design', 'HTTP API design', 'Web dashboard design'])

  // Each selection state while open, then closed after open: a selection,
  // the ready refresh, the close, the ready refresh again, and the next
  // reopen send no list read. A selection filters activity by ID.
  const states: Array<{
    toggle: [category: 'Requirement' | 'System Design', title: string]
    ids: [string[], string[]]
  }> = [
    { toggle: ['System Design', 'Web dashboard design'], ids: [[], ['design-web']] },
    { toggle: ['Requirement', 'Alpha intake rules'], ids: [['req-alpha'], ['design-web']] },
    { toggle: ['System Design', 'Web dashboard design'], ids: [['req-alpha'], []] },
    { toggle: ['Requirement', 'Alpha intake rules'], ids: [[], []] },
  ]
  for (const state of states) {
    const list = await openCategory(page, state.toggle[0])
    await list.getByRole('option', { name: state.toggle[1] }).click()
    // The badge counts the active lists. A return to the default filter
    // can reuse its cached activity read, so the ready refresh is the read
    // that carries the selection.
    const active = state.ids.filter((ids) => ids.length > 0).length
    if (active > 0) await expect(page.getByTestId('filter-count')).toHaveText(String(active))
    else await expect(page.getByTestId('filter-count')).toHaveCount(0)
    await readyRefresh(board, changes, 'demo')
    expect(board.lastActivity('demo')?.getAll('serves_requirement') ?? []).toEqual(state.ids[0])
    expect(board.lastActivity('demo')?.getAll('governing_design') ?? []).toEqual(state.ids[1])
    await page.keyboard.press('Escape')
    await expect(filtersButton(page)).toHaveAttribute('aria-expanded', 'false')
    await readyRefresh(board, changes, 'demo')
    expect(board.lists('demo')).toEqual({ R: 1, D: 1 })
  }
  const reopened = await openCategory(page, 'Requirement')
  await expect(reopened.getByRole('option', { name: 'Alpha intake rules' })).toBeVisible()
  await page.keyboard.press('Escape')

  // A later address filter after the first open sends no list read either.
  await page.evaluate(() => {
    history.pushState(history.state, '', '/w/demo?serves_requirement=req-beta&governing_design=design-api')
    dispatchEvent(new PopStateEvent('popstate', { state: history.state }))
  })
  await expect.poll(() => board.lastActivity('demo')?.getAll('governing_design')).toEqual(['design-api'])
  await readyRefresh(board, changes, 'demo')
  expect(board.lists('demo')).toEqual({ R: 1, D: 1 })
})

// One Board in its own browser context, so its saved filters are the only
// ones stored and its query cache starts cold.
async function openBoard(
  browser: Browser,
  baseURL: string | undefined,
  saved: Partial<Record<Workspace, Record<string, unknown>>>,
) {
  const context = await browser.newContext({ baseURL })
  const page = await context.newPage()
  const changes = await controlWorkspaceChanges(page)
  await installQueryClientProbe(page)
  return { context, page, changes, board: await mockBoard(page, saved) }
}

const selectedTitles = (list: Locator) => list.locator('[role="option"][aria-selected="true"]')

test('saved and arriving filters keep their IDs and titles', async ({ browser, baseURL }) => {
  test.setTimeout(120_000)
  // Each case: the saved filter, an optional address filter on arrival, the
  // reads expected with the menu closed, the activity IDs, and the selected
  // titles shown once the menu opens.
  const cases: Array<{
    name: string
    saved: Record<string, unknown>
    address?: string
    closed: { R: number; D: number }
    // The active filter count on the trigger badge.
    count: string
    activity: { serves_requirement: string[]; governing_design: string[] }
    titles: { Requirement: string[]; 'System Design': string[] }
  }> = [
    {
      name: 'saved requirement only',
      saved: { updated: '30d', requirements: ['req-beta'] },
      closed: { R: 1, D: 0 },
      count: '1',
      activity: { serves_requirement: ['req-beta'], governing_design: [] },
      titles: { Requirement: ['Beta review gates'], 'System Design': [] },
    },
    {
      name: 'saved design only',
      saved: { updated: '30d', designs: ['design-api'] },
      closed: { R: 0, D: 1 },
      count: '1',
      activity: { serves_requirement: [], governing_design: ['design-api'] },
      titles: { Requirement: [], 'System Design': ['HTTP API design'] },
    },
    {
      name: 'saved requirement and design',
      saved: { updated: '30d', requirements: ['req-alpha'], designs: ['design-web'] },
      closed: { R: 1, D: 1 },
      count: '2',
      activity: { serves_requirement: ['req-alpha'], governing_design: ['design-web'] },
      titles: { Requirement: ['Alpha intake rules'], 'System Design': ['Web dashboard design'] },
    },
    {
      // The address filter replaces the saved one, so the saved design list
      // is never read.
      name: 'arriving requirement replaces a saved design',
      saved: { updated: '30d', designs: ['design-api'] },
      address: '?serves_requirement=req-alpha',
      closed: { R: 1, D: 0 },
      // An address filter starts from the empty filter, so its Updated
      // window also differs from the Board's default.
      count: '2',
      activity: { serves_requirement: ['req-alpha'], governing_design: [] },
      titles: { Requirement: ['Alpha intake rules'], 'System Design': [] },
    },
  ]
  for (const item of cases) {
    await test.step(item.name, async () => {
      const { context, page, changes, board } = await openBoard(browser, baseURL, { demo: item.saved })
      await page.goto(`/w/demo${item.address ?? ''}`)
      // The read of all columns names no offset. The server refuses one, so the
      // log is checked before the cards.
      await expect.poll(() => board.server.reads.length).toBeGreaterThan(0)
      expect(board.server.reads.map((read) => read.offset)).toContain(null)
      expect(board.server.reads.filter((read) => read.offset !== null)).toEqual([])
      await cardShown(page, 'Newer demo task')
      await expect
        .poll(() => board.lastActivity('demo')?.getAll('serves_requirement'))
        .toEqual(item.activity.serves_requirement)
      expect(board.lastActivity('demo')?.getAll('governing_design')).toEqual(item.activity.governing_design)
      await expect.poll(() => board.lists('demo')).toEqual(item.closed)
      await readyRefresh(board, changes, 'demo')
      expect(board.lists('demo')).toEqual(item.closed)
      await expect(page.getByTestId('filter-count')).toHaveText(item.count)
      // Opening the menu reads the list not read yet and shows each
      // selected option's title.
      for (const category of ['Requirement', 'System Design'] as const) {
        const list = await openCategory(page, category)
        await expect(selectedTitles(list)).toHaveText(
          item.titles[category].length > 0 ? item.titles[category] : [`Any ${category.toLowerCase()}`],
        )
      }
      expect(board.lists('demo')).toEqual({ R: 1, D: 1 })
      await context.close()
    })
  }
  // A filter applied in the address later, before the first open, starts
  // the read of each newly active list only.
  const later: Array<{ saved: Record<string, unknown>; address: string; before: { R: number; D: number } }> = [
    { saved: { updated: '30d' }, address: 'governing_design=design-web', before: { R: 0, D: 0 } },
    {
      saved: { updated: '30d', requirements: ['req-beta'] },
      address: 'serves_requirement=req-beta&governing_design=design-web',
      before: { R: 1, D: 0 },
    },
    {
      saved: { updated: '30d', designs: ['design-api'] },
      address: 'serves_requirement=req-alpha&governing_design=design-api',
      before: { R: 0, D: 1 },
    },
    {
      saved: { updated: '30d', requirements: ['req-beta'], designs: ['design-api'] },
      address: 'serves_requirement=req-alpha&governing_design=design-web',
      before: { R: 1, D: 1 },
    },
  ]
  for (const item of later) {
    await test.step(`later address ${item.address}`, async () => {
      const { context, page, board } = await openBoard(browser, baseURL, { demo: item.saved })
      await page.goto('/w/demo')
      await cardShown(page, 'Newer demo task')
      await expect.poll(() => board.lists('demo')).toEqual(item.before)
      await page.evaluate((address) => {
        history.pushState(history.state, '', `/w/demo?${address}`)
        dispatchEvent(new PopStateEvent('popstate', { state: history.state }))
      }, item.address)
      const wanted = new URLSearchParams(item.address)
      await expect
        .poll(() => board.lastActivity('demo')?.getAll('governing_design'))
        .toEqual(wanted.getAll('governing_design'))
      await expect
        .poll(() => board.lists('demo'))
        .toEqual({ R: wanted.has('serves_requirement') ? 1 : item.before.R, D: 1 })
      expect(board.lists('demo')).toEqual({ R: wanted.has('serves_requirement') ? 1 : item.before.R, D: 1 })
      await context.close()
    })
  }

  // A filter change while a column loads more. Both held points must lose: the
  // request on the wire, and the reply that the browser has already decoded.
  for (const held of ['request', 'decoded reply'] as const) {
    await test.step(`filter change with a held ${held}`, async () => {
      const { context, page, board } = await openBoard(browser, baseURL, {
        demo: { updated: '30d', requirements: ['req-beta'] },
      })
      const { server } = board
      const decode = held === 'decoded reply' ? await holdDecodedPages(page) : undefined
      server.rows.demo = { implement: column('B', 75) }
      const page1 = gate()
      const all = gate()
      server.answer = async (read) => {
        const alpha = read.params.getAll('serves_requirement').includes('req-alpha')
        if (alpha && read.lane === '') await all.opened
        else if (read.lane !== '' && !alpha && !decode) await page1.opened
        return false
      }
      await page.goto('/w/demo')
      await cardShown(page, 'Task B001')
      await moreIn(page, 'Implement').click()
      if (decode) await expect.poll(decode.decoded).toBe(1)
      else await expect.poll(() => reads(board)).toEqual(['all 30', 'implement 30 from 30'])
      // A column page carries the same filter as the read of all columns.
      expect(server.reads[1].params.getAll('serves_requirement')).toEqual(['req-beta'])
      const since = server.reads[0].params.get('updated_from')
      expect(since).toMatch(/^\d{4}-\d{2}-\d{2}T/)
      expect(server.reads[1].params.get('updated_from')).toBe(since)

      await openCategory(page, 'Requirement').then((list) =>
        list.getByRole('option', { name: 'Alpha intake rules' }).click(),
      )
      if (!decode) await expect.poll(() => server.cancelled).toEqual(['implement 30 from 30'])
      await expect.poll(() => reads(board).slice(2)).toContain('all 30')
      await page.keyboard.press('Escape')
      await page.keyboard.press('Escape')
      // The old cards stay on screen, and their button sends nothing.
      await cardShown(page, 'Task B001')
      await expect(moreIn(page, 'Implement')).toHaveAttribute('aria-disabled', 'true')
      await expect(moreIn(page, 'Implement')).toHaveText('Show more (45 remaining)')
      server.rows.demo = { implement: column('A', 75) }
      all.open()
      await cardShown(page, 'Task A001')
      const fresh = await boardEntries(page, 'demo')
      // The checks below compare with these entries, so one must hold the new cards.
      expect(fresh.filter((entry) => entry.data?.includes('A001'))).toHaveLength(1)
      page1.open()
      await decode?.release()
      expect(await boardEntries(page, 'demo')).toEqual(fresh)
      expect(await laneIds(page, 'Implement')).toEqual(ids(column('A', 30)))
      await expect(moreIn(page, 'Implement')).toHaveText('Show more (45 remaining)')
      await expect(moreIn(page, 'Implement')).toHaveAttribute('aria-disabled', 'false')
      await expect(laneOf(page, 'Implement').getByRole('alert')).toHaveCount(0)

      // The new filter pages too. A return to the page starts at 30 again.
      await moreIn(page, 'Implement').click()
      await expect.poll(() => laneIds(page, 'Implement')).toEqual(ids(column('A', 60)))
      expect(server.reads.at(-1)?.params.getAll('serves_requirement')).toEqual(['req-alpha', 'req-beta'])
      const before = server.reads.length
      const nav = page.getByRole('navigation', { name: 'Primary' })
      await nav.getByRole('link', { name: 'Decisions', exact: true }).click()
      await expect(page).toHaveURL(/\/decisions/)
      await nav.getByRole('link', { name: 'Tasks', exact: true }).click()
      await cardShown(page, 'Task A001')
      expect(await laneIds(page, 'Implement')).toEqual(ids(column('A', 30)))
      expect(reads(board).slice(before)).toEqual(['all 30'])
      await context.close()
    })
  }

  await test.step('an invalid range sends no Board read', async () => {
    const { context, page, changes, board } = await openBoard(browser, baseURL, {
      demo: { updated: 'custom', updatedFrom: '2026-11-20', updatedTo: '2026-12-01' },
    })
    await page.goto('/w/demo')
    await cardShown(page, 'Newer demo task')
    await readyRefresh(board, changes, 'demo')
    await filtersButton(page).click()
    await page.getByRole('tab', { name: 'Updated', exact: true }).click()
    await page.getByLabel('Updated to').fill('2026-11-01')
    await expect(page.getByText('Choose an end date on or after the start date.')).toBeVisible()
    await cardShown(page, 'Newer demo task')
    const before = board.server.reads.length
    const other = () => board.server.sent.filter((entry) => entry.path === '/v1/pending-proposals').length
    const others = other()
    await changes.ready()
    // The same refresh reads the attention count, so the refresh has run.
    await expect.poll(other).toBeGreaterThan(others)
    expect(board.server.reads).toHaveLength(before)
    await page.getByLabel('Updated to').fill('2026-12-02')
    await expect.poll(() => board.server.reads.length).toBeGreaterThan(before)
    await context.close()
  })
})

test('workspace switch and ready preserve activity', async ({ browser, baseURL }) => {
  test.setTimeout(120_000)
  // The switch remounts the Board under the destination: its own saved
  // filter decides its reads, and the open state of the old Board does not
  // carry over.
  const destinations: Array<{ saved: Record<string, unknown>; lists: { R: number; D: number }; titles: string[] }> = [
    { saved: { updated: '30d' }, lists: { R: 0, D: 0 }, titles: ['Any system design'] },
    { saved: { updated: '30d', requirements: ['req-other'] }, lists: { R: 1, D: 0 }, titles: ['Any system design'] },
    { saved: { updated: '30d', designs: ['design-other'] }, lists: { R: 0, D: 1 }, titles: ['Other workspace design'] },
    {
      saved: { updated: '30d', requirements: ['req-other'], designs: ['design-other'] },
      lists: { R: 1, D: 1 },
      titles: ['Other workspace design'],
    },
  ]
  for (const destination of destinations) {
    await test.step(JSON.stringify(destination.saved), async () => {
      const { context, page, changes, board } = await openBoard(browser, baseURL, { other: destination.saved })
      await page.goto('/w/demo')
      await expect(page.locator('[data-next-action-label]')).toHaveText(['Server label newer', 'Server label older'])
      await filtersButton(page).click()
      await expect.poll(() => board.lists('demo')).toEqual({ R: 1, D: 1 })
      const demoMembers = board.members('demo')
      expect(demoMembers).toBeGreaterThan(0)

      await page.getByRole('button', { name: 'Switch to Other' }).click()
      await expect(page).toHaveURL(/\/w\/other/)
      await expect(page.locator('[data-next-action-label]')).toHaveText(['Server label other'])
      await expect.poll(() => board.activity('other')).toBeGreaterThan(0)
      await readyRefresh(board, changes, 'other')
      expect(board.lists('other')).toEqual(destination.lists)
      expect(board.lists('demo')).toEqual({ R: 1, D: 1 })
      await expect.poll(() => board.members('other')).toBeGreaterThan(0)
      expect(board.members('demo')).toBe(demoMembers)

      // The menu shows the destination's titles, never the old workspace's.
      const designs = await openCategory(page, 'System Design')
      await expect(selectedTitles(designs)).toHaveText(destination.titles)
      const requirements = await openCategory(page, 'Requirement')
      await expect(requirements.getByRole('option')).toHaveText(['Any requirement', 'Other workspace requirement'])
      await expect(page.getByText('Alpha intake rules')).toHaveCount(0)
      expect(board.lists('other')).toEqual({ R: 1, D: 1 })
      await context.close()
    })
  }

  // A switch while a column loads more drops the old workspace at once.
  for (const held of ['request', 'decoded reply'] as const) {
    await test.step(`workspace switch with a held ${held}`, async () => {
      const { context, page, board } = await openBoard(browser, baseURL, {})
      const { server } = board
      const decode = held === 'decoded reply' ? await holdDecodedPages(page) : undefined
      server.rows = { demo: { implement: column('D', 75) }, other: { implement: column('O', 45, 'other') } }
      const page1 = gate()
      const all = gate()
      server.answer = async (read) => {
        if (read.workspace === 'other') await all.opened
        else if (read.lane !== '' && !decode) await page1.opened
        return false
      }
      await page.goto('/w/demo')
      await cardShown(page, 'Task D001')
      await moreIn(page, 'Implement').click()
      if (decode) await expect.poll(decode.decoded).toBe(1)
      else await expect.poll(() => reads(board)).toEqual(['all 30', 'implement 30 from 30'])
      await page.getByRole('button', { name: 'Switch to Other' }).click()
      if (!decode) await expect.poll(() => server.cancelled).toEqual(['implement 30 from 30'])
      await expect.poll(() => board.activity('other')).toBe(1)
      await expect(page.locator('a[href*="/tasks/"]')).toHaveCount(0)
      expect(await boardEntries(page, 'demo')).toEqual([])
      all.open()
      await cardShown(page, 'Task O001')
      const fresh = await boardEntries(page, 'other')
      expect(fresh.filter((entry) => entry.data?.includes('O001'))).toHaveLength(1)
      page1.open()
      await decode?.release()
      expect(await boardEntries(page, 'demo')).toEqual([])
      expect(await boardEntries(page, 'other')).toEqual(fresh)
      expect(await laneIds(page, 'Implement')).toEqual(ids(column('O', 30, 'other')))
      await expect(moreIn(page, 'Implement')).toHaveText('Show more (15 remaining)')
      await context.close()
    })
  }
})

// Opened columns stay open and correct while the workspace changes. Each case has
// its own page. The Board sends one read at a time in every case.
// case: req-operator-next-action REQ-6
test('Expanded columns follow workspace changes', async ({ browser, baseURL }) => {
  test.setTimeout(180_000)
  const openLanes = async (rows: BoardLaneRows, etag?: string) => {
    const opened = await openBoard(browser, baseURL, {})
    opened.board.server.rows.demo = rows
    opened.board.server.etag = etag
    await opened.page.goto('/w/demo')
    await expect(opened.page.locator('[data-lane-total]')).toHaveCount(7)
    const { board, page } = opened
    return {
      ...opened,
      server: board.server,
      // Opens one more page of a column and waits for its cards.
      open: async (name: string, shown: number) => {
        await moreIn(page, name).click()
        await expect.poll(async () => (await laneIds(page, name)).length).toBe(shown)
      },
      close: async () => {
        expect(board.server.peak).toBe(1)
        await opened.context.close()
      },
    }
  }
  const warning = (page: Page) => page.getByText('Could not update tasks. You still see the last update.')
  const place = (rows: ReturnType<typeof column>, index: number, row: ReturnType<typeof card>) => [
    ...rows.slice(0, index),
    row,
    ...rows.slice(index),
  ]

  await test.step('one read refreshes columns at different depths, and a moved card shows once', async () => {
    const plan = column('P', 75)
    const implement = column('I', 75)
    const { page, changes, board, server, open, close } = await openLanes({ spec: plan, implement })
    await open('Plan', 60)
    await open('Plan', 75)
    await open('Implement', 60)
    await settledAt(page, board, 4)

    // A new task takes the top, one task finishes, and the column shrinks.
    const created = card('demo', 'P000', 'Task P000', 'Working', '2026-12-01T10:00:00Z')
    const planNow = [created, ...plan.slice(1, 62)]
    server.rows.demo = { spec: planNow, implement, done: [plan[0]] }
    await changes.activity('P000')
    await expect.poll(() => reads(board)[4]).toBe('all 90')
    await cardShown(page, 'Task P000')
    expect(await laneIds(page, 'Plan')).toEqual(ids(planNow))
    expect(await laneIds(page, 'Implement')).toEqual(ids(implement.slice(0, 60)))
    expect(await laneIds(page, 'Completed')).toEqual(['P001'])
    await expect(moreIn(page, 'Plan')).toHaveCount(0)
    await settledAt(page, board, 5)

    // A task moves to the other opened column, at its place in the order.
    const moved = plan[9]
    const planLeft = planNow.filter((row) => row !== moved)
    const implementNow = place(implement, 10, moved)
    server.rows.demo = { spec: planLeft, implement: implementNow, done: [plan[0]] }
    await changes.activity(moved.task.id)
    await expect(laneOf(page, 'Plan').locator('[data-lane-total]')).toHaveText('61')
    expect(await laneIds(page, 'Plan')).toEqual(ids(planLeft))
    expect(await laneIds(page, 'Implement')).toEqual(ids(implementNow.slice(0, 60)))
    await expect(page.locator(`a[href$="/${moved.task.id}"]`)).toHaveCount(1)
    await expect(moreIn(page, 'Implement')).toHaveText('Show more (16 remaining)')
    await settledAt(page, board, 6)
    expect(reads(board)[5]).toBe('all 90')

    // An empty column says so, and no longer needs its old depth.
    server.rows.demo = { implement: implementNow }
    await changes.activity('P000')
    await expect(laneOf(page, 'Plan').getByText('No tasks')).toBeVisible()
    await expect(page.locator('[data-lane-total]')).toHaveText(['0', '0', '76', '0', '0', '0', '0'])
    await settledAt(page, board, 7)
    await changes.activity('P000')
    await settledAt(page, board, 8)
    expect(reads(board)[7]).toBe('all 60')
    await close()
  })

  await test.step('the tag goes out only for the same read, and only when the last answer had one', async () => {
    const { page, changes, board, server, open, close } = await openLanes({ spec: column('P', 45) }, '"one"')
    const tags = () => server.reads.map((read) => read.tag)
    await changes.activity('P001')
    await settledAt(page, board, 2)
    // The second answer was "not modified", and the Board is the same.
    expect(tags()).toEqual([undefined, '"one"'])
    expect(await laneIds(page, 'Plan')).toEqual(ids(column('P', 30)))
    await expect(warning(page)).toHaveCount(0)

    // An answer without a tag clears the stored one.
    const renamed = column('P', 45)
    renamed[0].task.title = 'Renamed task'
    server.rows.demo = { spec: renamed }
    server.etag = undefined
    await changes.activity('P001')
    await cardShown(page, 'Renamed task')
    await settledAt(page, board, 3)
    server.etag = '"two"'
    await changes.activity('P001')
    await settledAt(page, board, 4)
    await changes.activity('P001')
    await settledAt(page, board, 5)
    expect(tags().slice(2)).toEqual(['"one"', undefined, '"two"'])

    // A new connection and a return to the window read in full.
    await changes.ready()
    await settledAt(page, board, 6)
    await page.evaluate(() => window.dispatchEvent(new Event('focus')))
    await settledAt(page, board, 7)
    expect(tags().slice(5)).toEqual([undefined, undefined])

    // Another limit is another read, so the tag waits for the next one.
    await open('Plan', 45)
    await changes.activity('P001')
    await settledAt(page, board, 9)
    await changes.activity('P001')
    await settledAt(page, board, 10)
    expect(reads(board).slice(7)).toEqual(['spec 30 from 30', 'all 60', 'all 60'])
    expect(tags().slice(7)).toEqual([undefined, undefined, '"two"'])
    await close()
  })

  await test.step('a connect during a cold read is followed by another cold read', async () => {
    const { page, changes, board, server, close } = await openLanes({ spec: column('P', 3) }, '"one"')
    let hold = gate()
    server.answer = async () => {
      await hold.opened
      return false
    }
    const tags = () => server.reads.map((read) => read.tag)
    // Every stream refresh also reads the attention count, right after it asks
    // for the Board. So a new count read proves that the refresh was asked for.
    const attention = () => server.sent.filter((entry) => entry.path === '/v1/pending-proposals').length
    const refreshAsked = async (send: () => Promise<void>) => {
      const before = attention()
      await send()
      await expect.poll(attention).toBeGreaterThan(before)
    }
    await changes.ready()
    await expect.poll(() => server.reads.length).toBe(2)
    await refreshAsked(changes.ready)
    expect(server.reads).toHaveLength(2)
    hold.open()
    await settledAt(page, board, 3)
    expect(tags()).toEqual([undefined, undefined, undefined])

    // An ordinary change during a cold read gets one read, which can send the
    // tag of the answer before it.
    hold = gate()
    await changes.ready()
    await expect.poll(() => server.reads.length).toBe(4)
    await refreshAsked(() => changes.activity('P001'))
    hold.open()
    await settledAt(page, board, 5)
    expect(tags().slice(3)).toEqual([undefined, '"one"'])

    // A return to the window during a cold read adds nothing. The same event
    // reads the Board when no read runs.
    hold = gate()
    await changes.ready()
    await expect.poll(() => server.reads.length).toBe(6)
    const focus = () => page.evaluate(() => window.dispatchEvent(new Event('focus')))
    await focus()
    hold.open()
    await settledAt(page, board, 6)
    await focus()
    await settledAt(page, board, 7)
    expect(tags().slice(5)).toEqual([undefined, undefined])
    await close()
  })

  // The button can leave the page through a refresh. The focus then goes to the
  // column's name, unless the person moved it.
  for (const { name, press, moves } of [
    { name: 'a press waits and the focus is on the button', press: true, moves: false },
    { name: 'a press waits and the person moved the focus', press: true, moves: true },
    { name: 'no press waits and the focus is on the button', press: false, moves: false },
  ]) {
    await test.step(`a refresh completes a column while ${name}`, async () => {
      const { page, changes, board, server, close } = await openLanes({ spec: column('P', 75) })
      const hold = gate()
      server.answer = async () => {
        await hold.opened
        return false
      }
      server.rows.demo = { spec: column('P', 30) }
      await changes.activity('P031')
      await expect.poll(() => reads(board)).toEqual(['all 30', 'all 30'])
      const more = moreIn(page, 'Plan')
      const search = page.getByRole('searchbox', { name: 'Search tasks' })
      await more.focus()
      if (press) {
        await page.keyboard.press('Enter')
        await expect(more).toHaveText('Loading…')
      }
      if (moves) await search.focus()
      else await expect(more).toBeFocused()
      hold.open()
      await expect(more).toHaveCount(0)
      await expect(moves ? search : laneOf(page, 'Plan').getByRole('heading', { name: 'Plan' })).toBeFocused()
      await settledAt(page, board, 2)
      expect(reads(board)).toEqual(['all 30', 'all 30'])
      expect(await laneIds(page, 'Plan')).toEqual(ids(column('P', 30)))
      await close()
    })
  }

  await test.step('a refresh and a Show more wait for each other', async () => {
    const { page, changes, board, server, close } = await openLanes({ spec: column('P', 75) })
    let hold = gate()
    server.answer = async () => {
      await hold.opened
      return false
    }
    const fetching = async () => (await boardEntries(page, 'demo')).map((entry) => entry.fetching)
    await moreIn(page, 'Plan').click()
    await expect.poll(() => reads(board)).toEqual(['all 30', 'spec 30 from 30'])
    await changes.activity('P001')
    // The refresh has started and stands in the queue behind the held page.
    await expect.poll(fetching).toEqual([true])
    expect(reads(board)).toEqual(['all 30', 'spec 30 from 30'])
    hold.open()
    await settledAt(page, board, 3)
    expect(reads(board)[2]).toBe('all 60')
    expect(await laneIds(page, 'Plan')).toEqual(ids(column('P', 60)))

    hold = gate()
    await changes.activity('P001')
    await expect.poll(() => reads(board).slice(3)).toEqual(['all 60'])
    await moreIn(page, 'Plan').click()
    await expect(moreIn(page, 'Plan')).toHaveText('Loading…')
    expect(reads(board).slice(3)).toEqual(['all 60'])
    hold.open()
    await expect.poll(async () => (await laneIds(page, 'Plan')).length).toBe(75)
    await settledAt(page, board, 5)
    expect(reads(board)[4]).toBe('spec 30 from 60')
    await close()
  })

  await test.step('a change that arrives during the first load gets a read of its own', async () => {
    const { context, page, changes, board } = await openBoard(browser, baseURL, {})
    const { server } = board
    server.rows.demo = { spec: column('P', 3) }
    const hold = gate()
    server.answer = async (_, route) => {
      if (server.reads.length !== 1) return false
      await hold.opened
      // This answer was made before the change below.
      await fulfillBoardLanes(route, { spec: column('P', 3) })
      return true
    }
    await page.goto('/w/demo')
    await expect.poll(() => server.reads.length).toBe(1)
    const attention = () => server.sent.filter((entry) => entry.path === '/v1/pending-proposals').length
    const before = attention()
    server.rows.demo = { spec: column('P', 4) }
    await changes.ready()
    // The same refresh reads the attention count, so the refresh has begun.
    await expect.poll(attention).toBeGreaterThan(before)
    expect(server.reads).toHaveLength(1)
    hold.open()
    await cardShown(page, 'Task P004')
    await settledAt(page, board, 2)
    expect(server.peak).toBe(1)
    await context.close()
  })

  await test.step('failures keep the cards and end with the next good read', async () => {
    const { page, changes, board, server, close } = await openLanes({ spec: column('P', 75) })
    let failing = true
    server.answer = async (_, route) => {
      if (failing) await route.fulfill({ status: 500, body: 'internal error' })
      return failing
    }
    // A refresh fails once and is not repeated.
    await changes.activity('P001')
    await expect(warning(page)).toBeVisible()
    await settledAt(page, board, 2)
    expect(await laneIds(page, 'Plan')).toEqual(ids(column('P', 30)))
    // A page fails, and the next good refresh clears both messages.
    await moreIn(page, 'Plan').click()
    const alert = laneOf(page, 'Plan').getByRole('alert')
    await expect(alert).toHaveText('Could not load more tasks. Choose Show more to try again.')
    failing = false
    await changes.activity('P001')
    await expect(warning(page)).toHaveCount(0)
    await expect(alert).toHaveCount(0)
    await settledAt(page, board, 4)
    expect(reads(board)[3]).toBe('all 30')
    // After a failed refresh, a good page also repeats that refresh.
    failing = true
    await changes.activity('P001')
    await expect(warning(page)).toBeVisible()
    failing = false
    await moreIn(page, 'Plan').click()
    await expect(warning(page)).toHaveCount(0)
    await settledAt(page, board, 7)
    expect(reads(board).slice(5)).toEqual(['spec 30 from 30', 'all 60'])
    expect(await laneIds(page, 'Plan')).toEqual(ids(column('P', 60)))
    await close()
  })

  await test.step('a column past the largest page reads its rest, and crossed reads repair once', async () => {
    const plan = column('P', 215)
    // As old as the cards at the end of the opened part of Plan.
    const implement = column('I', 5, 'demo', 202)
    const { page, changes, board, server, open, close } = await openLanes({ spec: plan, implement }, '"deep"')
    for (const shown of [60, 90, 120, 150, 180, 210]) await open('Plan', shown)
    plan[0].task.title = 'Renamed task'
    await changes.activity('P001')
    await cardShown(page, 'Renamed task')
    expect(await laneIds(page, 'Plan')).toEqual(ids(plan.slice(0, 210)))
    await settledAt(page, board, 9)
    expect(reads(board).slice(7)).toEqual(['all 200', 'spec 10 from 200'])

    // A task moves into the rest of the column between the two reads. Both
    // answers hold it, and the Board shows it once while the repair waits.
    const moved = implement[2]
    const planNow = place(plan, 204, moved)
    const repair = gate()
    server.answer = async () => {
      if (server.reads.length === 11) {
        server.rows.demo = { spec: planNow, implement: implement.filter((row) => row !== moved) }
        server.etag = '"moved"'
      }
      if (server.reads.length === 12) await repair.opened
      return false
    }
    await changes.activity(moved.task.id)
    await expect.poll(() => server.reads.length).toBe(12)
    const copies = page.locator(`a[href$="/${moved.task.id}"]`)
    await expect(laneOf(page, 'Plan').locator(`a[href$="/${moved.task.id}"]`)).toHaveCount(1)
    await expect(copies).toHaveCount(1)
    // The repair is crossed too, and no third pass follows it.
    const planLast = place(planNow, 206, implement[3])
    server.answer = async () => {
      if (server.reads.length === 13) {
        server.rows.demo = { spec: planLast, implement: [implement[0], implement[1], implement[4]] }
        server.etag = '"again"'
      }
      return false
    }
    repair.open()
    await settledAt(page, board, 13)
    expect(reads(board).slice(9)).toEqual(['all 200', 'spec 10 from 200', 'all 200', 'spec 10 from 200'])
    // The repair reads in full, and a page of one column never carries a tag.
    expect(server.reads.slice(9).map((read) => read.tag)).toEqual(['"deep"', undefined, undefined, undefined])
    await changes.activity('P001')
    await settledAt(page, board, 15)
    expect(await laneIds(page, 'Plan')).toEqual(ids(planLast.slice(0, 210)))
    expect(await laneIds(page, 'Implement')).toEqual(['I001', 'I002', 'I005'])

    // The rest fails after a new first answer, so the old tag is gone.
    server.etag = '"later"'
    server.answer = async (read, route) => {
      if (read.lane !== '') await route.fulfill({ status: 500, body: 'internal error' })
      return read.lane !== ''
    }
    await changes.activity('P001')
    await expect(warning(page)).toBeVisible()
    await settledAt(page, board, 17)
    expect(await laneIds(page, 'Plan')).toEqual(ids(planLast.slice(0, 210)))
    server.answer = undefined
    await changes.activity('P001')
    await expect(warning(page)).toHaveCount(0)
    await settledAt(page, board, 19)
    expect(server.reads[17].tag).toBeUndefined()

    // The reads are crossed again, and this time the repair fails. The Board
    // keeps the newest rows that it read, each task once, and says so. The next
    // refresh reads in full.
    const planNext = place(planLast, 202, implement[0])
    server.answer = async (_, route) => {
      if (server.reads.length === 21) {
        server.rows.demo = { spec: planNext, implement: [implement[1], implement[4]] }
        server.etag = '"next"'
      }
      if (server.reads.length !== 22) return false
      await route.fulfill({ status: 500, body: 'internal error' })
      return true
    }
    await changes.activity('I001')
    await expect(warning(page)).toBeVisible()
    await settledAt(page, board, 22)
    expect(await laneIds(page, 'Plan')).toEqual(ids(planNext.slice(0, 210)))
    await expect(page.locator('a[href$="/I001"]')).toHaveCount(1)
    await changes.activity('I001')
    await expect(warning(page)).toHaveCount(0)
    await settledAt(page, board, 24)
    expect(server.reads[22].tag).toBeUndefined()
    expect(await laneIds(page, 'Implement')).toEqual(['I002', 'I005'])
    await close()
  })

  await test.step('a page that a write crossed is repaired with one refresh', async () => {
    const plan = column('P', 75)
    const { page, board, server, close } = await openLanes({ spec: plan })
    // A task arrives at the top, and the Board has not heard of it.
    const created = card('demo', 'P000', 'Task P000', 'Working', '2026-12-01T10:00:00Z')
    server.rows.demo = { spec: [created, ...plan] }
    await moreIn(page, 'Plan').click()
    await cardShown(page, 'Task P000')
    await settledAt(page, board, 3)
    expect(reads(board)).toEqual(['all 30', 'spec 30 from 30', 'all 60'])
    expect(await laneIds(page, 'Plan')).toEqual(['P000', ...ids(plan.slice(0, 59))])
    // The column shrank to what is loaded: nothing arrives, the button goes,
    // and the focus moves to the column's name.
    server.rows.demo = { spec: plan.slice(0, 40) }
    const repair = gate()
    server.answer = async (read) => {
      if (read.lane === '') await repair.opened
      return false
    }
    await moreIn(page, 'Plan').click()
    await expect(laneOf(page, 'Plan').getByRole('status')).toHaveText('Plan: no more tasks.')
    await expect(moreIn(page, 'Plan')).toHaveCount(0)
    await expect(laneOf(page, 'Plan').getByRole('heading', { name: 'Plan' })).toBeFocused()
    repair.open()
    await settledAt(page, board, 5)
    expect(reads(board).slice(3)).toEqual(['spec 30 from 60', 'all 60'])
    expect(await laneIds(page, 'Plan')).toEqual(ids(plan.slice(0, 40)))
    await close()
  })
})

test('filter list failure keeps the selection', async ({ page }) => {
  const board = await mockBoard(page, { demo: { updated: '30d', requirements: ['req-beta'] } })
  board.server.failRequirements = true
  await page.goto('/w/demo')
  await cardShown(page, 'Newer demo task')
  // The eligible read fails and retries once; the selected ID still filters.
  await expect.poll(() => board.lists('demo').R).toBe(2)
  expect(board.lastActivity('demo')?.getAll('serves_requirement')).toEqual(['req-beta'])
  await expect(page.getByTestId('filter-count')).toHaveText('1')
  const failed = await openCategory(page, 'Requirement')
  await expect(failed.getByRole('option')).toHaveText(['Any requirement'])
  await expect(page.getByText('No matches found.')).toBeVisible()

  // Recovery through the existing focus refetch keeps the selection.
  board.server.failRequirements = false
  await page.evaluate(() => {
    window.dispatchEvent(new Event('visibilitychange'))
    window.dispatchEvent(new Event('focus'))
  })
  await expect(selectedTitles(failed)).toHaveText(['Beta review gates'])
  expect(board.lastActivity('demo')?.getAll('serves_requirement')).toEqual(['req-beta'])
  await expect(page.getByTestId('filter-count')).toHaveText('1')
})

// Screenshots for the pull request: set CONVEYOR_SCREENSHOT_DIR to a
// directory outside the checkout, such as $CONVEYOR_TASK_CACHE/tmp. They are
// never committed.
const screenshotDir = process.env.CONVEYOR_SCREENSHOT_DIR

test.describe('screenshots of the Board filter states', () => {
  test.skip(!screenshotDir, 'CONVEYOR_SCREENSHOT_DIR is not set')
  test('renders the closed Board and the opened lists at 375 px and 1280 px', async ({ browser, baseURL }) => {
    test.setTimeout(120_000)
    for (const width of [375, 1280]) {
      await test.step(`${width} px`, async () => {
        const context = await browser.newContext({ baseURL, viewport: { width, height: 900 } })
        const page = await context.newPage()
        const board = await mockBoard(page, { demo: { updated: '30d', requirements: ['req-beta'] } })
        const shot = (name: string) =>
          page.screenshot({ path: `${screenshotDir}/${name}-${width}.png`, fullPage: true, animations: 'disabled' })
        await page.goto('/w/demo')
        await cardShown(page, 'Newer demo task')
        await expect.poll(() => board.lists('demo')).toEqual({ R: 1, D: 0 })
        await shot('board-filters-closed')
        const requirements = await openCategory(page, 'Requirement')
        await expect(selectedTitles(requirements)).toHaveText(['Beta review gates'])
        await shot('board-filters-requirement')
        const designs = await openCategory(page, 'System Design')
        await expect(designs.getByRole('option', { name: 'HTTP API design' })).toBeVisible()
        await shot('board-filters-design')
        await context.close()
      })
    }
  })
})
