import { type Browser, expect, type Locator, type Page, type Request, test } from '@playwright/test'
import { callerIdentity } from './helpers/caller-identity'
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

// The served lists and every request the Board sent, by workspace.
type BoardServer = {
  sent: Array<{ path: string; workspace: string; params: URLSearchParams }>
  failRequirements: boolean
}

function workspaceOf(request: Request) {
  return new URL(request.url()).searchParams.get('workspace_id') ?? request.headers()['x-workspace-id'] ?? ''
}

async function mockBoard(page: Page, saved: Partial<Record<Workspace, Record<string, unknown>>> = {}) {
  const server: BoardServer = { sent: [], failRequirements: false }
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
      case '/v1/activity':
        return route.fulfill({
          json: cards[listed],
          headers: {
            'X-Conveyor-Total': String(cards[listed].length),
            'X-Conveyor-Limit': '100',
            'X-Conveyor-Offset': '0',
          },
        })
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
    activity: (workspace: Workspace) => count('/v1/activity', workspace),
    members: (workspace: Workspace) =>
      server.sent.filter((entry) => entry.path === `/v1/workspaces/${workspace}/members`).length,
    lastActivity: (workspace: Workspace) =>
      server.sent.filter((entry) => entry.path === '/v1/activity' && entry.workspace === workspace).at(-1)?.params,
  }
}

type Board = Awaited<ReturnType<typeof mockBoard>>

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
  return { context, page, changes, board: await mockBoard(page, saved) }
}

const selectedTitles = (list: Locator) => list.locator('[role="option"][aria-selected="true"]')

test('saved and arriving filters keep their IDs and titles', async ({ browser, baseURL }) => {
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
})

test('workspace switch and ready preserve activity', async ({ browser, baseURL }) => {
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
