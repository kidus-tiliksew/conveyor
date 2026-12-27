import { expect, type Locator, type Page } from '@playwright/test'
import {
  buildModel,
  completeTaskMap,
  DONE,
  type GraphTask,
  labelOf,
  type TaskGraphModel,
  walk,
} from '../src/components/board/map/graph-model'
import type {
  NextActionCompact,
  TaskMapHiddenDependency,
  TaskMapItem,
  TaskMapRequirement,
  TaskMapResponse,
} from '../src/lib/types'
import { fulfillBoardLanes, isBoardLanePath } from './helpers/board-lanes'
import { test } from './helpers/bounded-detail'
import { callerIdentity } from './helpers/caller-identity'
import { waitForSheetSettled } from './helpers/sheet'

// The Board map (req-board-map v3; req-operator-next-action AC-1.7, AC-3.4,
// AC-6.1; component-web-task-surfaces, Board map). GET /v1/task-map is mocked
// in the shape internal/httpapi/task_map.go serves, so every assertion reads
// the rendering of the server's stated next actions, relations, and labels; the
// map derives no actor, kind, or reason and prints no label of its own
// (DEC-276).

const at = '2026-10-18T09:00:00Z'

function action(label: string, actor: NextActionCompact['actor'], kind: string, judgment = false): NextActionCompact {
  return { label, actor, kind, judgment, summary: `Server summary: ${label}.`, deadline: null }
}

const working = action('Agent working', 'agent', 'working')
const queued = action('Queued for an agent', 'agent', 'queued')
const blocked = action('Blocked by a dependency', 'dependency', 'blocked')
const planGate = action('Plan approval', 'operator', 'plan_approval', true)
const mergeGate = action('Merge approval', 'operator', 'merge_approval', true)
const proposal = action('Agent question', 'operator', 'agent_question', true)
const question = action('Agent question', 'operator', 'agent_question', true)
const unsatisfiable = action('Dependency closed', 'operator', 'dependency_unsatisfiable', true)
const merging = action('Merging', 'factory', 'merging')
const jobFailure = action('Job failed', 'operator', 'job_failure')
const finished = action('Finished', 'none', 'terminal')

const titles: Record<string, string> = {
  'req-alpha': 'Alpha delivery',
  'req-beta': 'Beta review',
  'req-gamma': 'Gamma decisions',
  'req-delta': 'Delta follow-up',
}

function task(
  id: string,
  title: string,
  next: NextActionCompact,
  {
    state = 'running',
    repo = 'conveyor',
    depends = [],
    blocking = [],
    closedBlockers = [],
    reqs = [],
  }: {
    state?: TaskMapItem['state']
    repo?: string
    depends?: string[]
    blocking?: string[]
    closedBlockers?: string[]
    reqs?: string[]
  } = {},
): TaskMapItem {
  return {
    id,
    title,
    repo,
    state,
    last_event_at: at,
    next_action: next,
    depends_on: depends,
    blocking_task_ids: blocking,
    unsatisfiable_task_ids: closedBlockers,
    requirements: reqs.map((req) => ({ id: req, title: titles[req] ?? req })),
  }
}

// Four requirement clusters and the open work that serves no requirement:
// - alpha holds two tasks blocked by another task;
// - beta holds one, plus two gates and the tie-broken t1;
// - gamma holds three judgments and the factory's merge;
// - delta is served only by m1, whose neighbours home it in alpha, so delta
//   has no group.
// Lifecycle states deliberately disagree with the stated actions.
const openTasks: TaskMapItem[] = [
  task('a1', 'Wire the alpha form', blocked, {
    state: 'running',
    depends: ['a2'],
    blocking: ['a2'],
    reqs: ['req-alpha'],
  }),
  task('a2', 'Build the alpha store', working, { state: 'queued', depends: ['f1'], reqs: ['req-alpha'] }),
  task('a3', 'Document the alpha store', blocked, {
    state: 'queued',
    depends: ['a2'],
    blocking: ['a2'],
    reqs: ['req-alpha'],
  }),
  task('m1', 'Plan the delta follow-up', queued, {
    depends: ['a2'],
    blocking: ['a2'],
    reqs: ['req-alpha', 'req-delta'],
  }),
  task('b1', 'Review the beta flow', blocked, { depends: ['a2'], blocking: ['a2'], reqs: ['req-beta'] }),
  task('b2', 'Plan the beta export', planGate, { state: 'awaiting_human', reqs: ['req-beta'] }),
  task('b3', 'Merge the beta import', mergeGate, { state: 'awaiting_human', reqs: ['req-beta'] }),
  task('t1', 'Shared beta and gamma groundwork', queued, { state: 'queued', reqs: ['req-beta', 'req-gamma'] }),
  task('g1', 'Confirm the gamma design', proposal, { reqs: ['req-gamma'] }),
  task('g2', 'Answer the gamma question', question, { reqs: ['req-gamma'] }),
  task('g3', 'Replace the closed gamma prerequisite', unsatisfiable, {
    depends: ['c1'],
    blocking: ['c1'],
    closedBlockers: ['c1'],
    reqs: ['req-gamma'],
  }),
  task('g4', 'Land the gamma copy', merging, { state: 'approved', reqs: ['req-gamma'] }),
  task('n1', 'Tidy the web build', queued, { repo: 'web', state: 'queued' }),
  task('o1', 'Rerun the failed check', jobFailure, { state: 'awaiting_human' }),
]

// The finished prerequisites the default read returns because open tasks
// depend on them, and one more finished task only include_finished returns.
const finishedPrerequisites: TaskMapItem[] = [
  task('f1', 'Lay the alpha foundation', finished, { state: 'merged', reqs: ['req-alpha'] }),
  task('c1', 'Abandoned gamma prerequisite', finished, { state: 'closed', reqs: ['req-gamma'] }),
]
const finishedOnly = task('f2', 'Ship the first alpha slice', finished, { state: 'merged', reqs: ['req-alpha'] })

const requirements: TaskMapRequirement[] = [
  { id: 'req-alpha', title: titles['req-alpha'], open_task_count: 4, merged_task_count: 1, total_task_count: 5 },
  { id: 'req-beta', title: titles['req-beta'], open_task_count: 4, merged_task_count: 4, total_task_count: 8 },
  { id: 'req-delta', title: titles['req-delta'], open_task_count: 1, merged_task_count: 1, total_task_count: 2 },
  { id: 'req-gamma', title: titles['req-gamma'], open_task_count: 5, merged_task_count: 0, total_task_count: 5 },
]

interface MapRead {
  repositories: string[]
  includeFinished: boolean
}

type MapServer = (read: MapRead) => TaskMapResponse

// The words internal/store/task_map.go serves, in its order.
const servedWords: Pick<TaskMapResponse, 'status_labels' | 'legend_groups'> = {
  status_labels: [
    { id: 'blocked', label: 'Blocked' },
    { id: 'plan_gate', label: 'Plan gate' },
    { id: 'merge_gate', label: 'Merge gate' },
    { id: 'needs_you', label: 'Needs you' },
    { id: 'running', label: 'Running' },
    { id: 'ready', label: 'Ready' },
    { id: 'parked', label: 'Parked' },
  ],
  legend_groups: [
    { id: 'needs_you', label: 'Needs you', status: 'needs_you' },
    { id: 'working', label: 'Working', status: 'running' },
    { id: 'queued', label: 'Queued', status: 'ready' },
    { id: 'blocked', label: 'Blocked', status: 'blocked' },
    { id: 'finished', label: 'Finished', status: 'merged' },
  ],
}

// The server's entry for each dependency an answer names and does not carry.
function hiddenDependencies(tasks: TaskMapItem[], all: TaskMapItem[]): TaskMapHiddenDependency[] {
  const carried = new Set(tasks.map((item) => item.id))
  const named = new Set(tasks.flatMap((item) => item.depends_on))
  return all
    .filter((item) => named.has(item.id) && !carried.has(item.id))
    .sort((a, b) => (a.id < b.id ? -1 : 1))
    .map(({ id, title, state }) => ({
      id,
      title,
      state,
      label: state === 'merged' ? 'Merged' : state === 'closed' ? 'Closed' : 'Hidden by the repository filter',
    }))
}

function serveTasks(open: TaskMapItem[], { repositories, includeFinished }: MapRead): TaskMapResponse {
  const all = [...open, ...finishedPrerequisites, finishedOnly]
  const tasks = all.filter(
    (item) =>
      (includeFinished || item !== finishedOnly) && (repositories.length === 0 || repositories.includes(item.repo)),
  )
  return { tasks, requirements, hidden_dependencies: hiddenDependencies(tasks, all), ...servedWords }
}

const defaultServer: MapServer = (read) => serveTasks(openTasks, read)

// A server whose web task n1 waits on a2 in the other repository, and whose
// words the page does not hold: only a page that prints the served ones shows
// them.
const distinctServer: MapServer = (read) => {
  const waiting = task('n1', 'Tidy the web build', queued, {
    repo: 'web',
    state: 'queued',
    depends: ['a2'],
    blocking: ['a2'],
  })
  const map = serveTasks(
    openTasks.map((item) => (item.id === 'n1' ? waiting : item)),
    read,
  )
  return {
    ...map,
    hidden_dependencies: map.hidden_dependencies.map((entry) =>
      entry.id === 'a2' ? { ...entry, label: 'Outside slice' } : entry,
    ),
    status_labels: map.status_labels.map((entry) =>
      entry.id === 'blocked' ? { ...entry, label: 'Awaiting input' } : entry,
    ),
    legend_groups: map.legend_groups.map((entry) =>
      entry.id === 'working' ? { ...entry, label: 'In motion' } : entry,
    ),
  }
}

async function mockMap(page: Page, server: MapServer = defaultServer) {
  const seen = { reads: [] as MapRead[], taskOperations: 0 }
  await page.addInitScript(() => localStorage.setItem('conveyor-workspace', 'demo'))
  await page.route('**/v1/**', async (route) => {
    const url = new URL(route.request().url())
    const path = url.pathname
    if (path === '/v1/workspaces') return route.fulfill({ json: [{ id: 'demo', name: 'Demo' }] })
    if (path === '/v1/me')
      return route.fulfill({
        json: callerIdentity({ id: 'operator', email: 'operator@example.test', role: 'operator' }, route.request()),
      })
    if (path === '/v1/workspace')
      return route.fulfill({
        json: { workspace: 'demo', repos: [{ name: 'conveyor' }, { name: 'web' }] },
      })
    if (path === '/v1/pending-proposals')
      return route.fulfill({ json: { items: [], attention: { total: 0, task_count: 0, pending_proposal_count: 0 } } })
    if (path === '/v1/task-operations') {
      seen.taskOperations++
      return route.fulfill({ json: [] })
    }
    if (path === '/v1/task-map') {
      expect(url.searchParams.get('workspace_id')).toBe('demo')
      const read = {
        repositories: url.searchParams.getAll('repository'),
        includeFinished: url.searchParams.get('include_finished') === 'true',
      }
      seen.reads.push(read)
      return route.fulfill({ json: server(read) })
    }
    const next = path.match(/^\/v1\/tasks\/([^/]+)\/next-action$/)
    if (next) {
      const item = openTasks.find((candidate) => candidate.id === next[1])
      return route.fulfill({ json: { ...item?.next_action, choices: [], details: {} } })
    }
    const detail = path.match(/^\/v1\/tasks\/([^/]+)\/activity$/)
    if (detail) {
      const item = openTasks.find((candidate) => candidate.id === detail[1])
      return route.fulfill({
        json: {
          task: {
            id: detail[1],
            workspace: 'demo',
            title: item?.title ?? detail[1],
            repo: item?.repo ?? 'conveyor',
            branch: `conveyor/${detail[1]}`,
            state: item?.state ?? 'running',
            created_at: at,
          },
          last_event_at: at,
          needs_attention: false,
          next_action: item?.next_action,
          jobs: [],
          events: [],
          work_orders: [],
          reviews: [],
          interventions: [],
          attachments: [],
          plan: { state: 'approved', version: 1 },
        },
      })
    }
    if (path.endsWith('/stream')) return route.fulfill({ status: 204 })
    if (isBoardLanePath(path)) return fulfillBoardLanes(route)
    return route.fulfill({ json: [] })
  })
  return seen
}

// The change stream reports a task change, so the open map reads again.
async function refreshMap(page: Page) {
  await page.route(
    '**/v1/workspaces/demo/changes',
    (route) => route.fulfill({ contentType: 'text/event-stream', body: 'event: activity\ndata: {}\n\n' }),
    { times: 1 },
  )
  await page.evaluate(() => window.dispatchEvent(new Event('online')))
}

const group = (page: Page, id: string) => page.getByTestId(`rf__node-frame:${id}`)
const groups = (page: Page) => page.locator('.react-flow__node-frame')
const node = (page: Page, id: string) => page.getByTestId(`rf__node-${id}`)
const edge = (page: Page, id: string) => page.getByTestId(`rf__edge-${id}`)
const taskNodes = (page: Page) => page.locator('.react-flow__node-task')
const panel = (page: Page) => page.locator('aside.w-80')

async function zoom(page: Page) {
  return page
    .locator('.react-flow__viewport')
    .evaluate((element) => new DOMMatrixReadOnly(getComputedStyle(element).transform).a)
}

// Cards print their status text from the zoom where full cards draw. A new
// layout first frames itself with a 400 ms fit, which would undo an earlier
// zoom, so zooming starts once the camera has settled and repeats until the
// zoom holds.
async function zoomToCards(page: Page) {
  await expect(taskNodes(page).first()).toBeVisible()
  await waitForCamera(taskNodes(page).first())
  await expect
    .poll(
      async () => {
        const current = await zoom(page)
        if (current < 0.62) await page.locator('.react-flow__controls-zoomin').click()
        return current
      },
      { intervals: [250], timeout: 15_000 },
    )
    .toBeGreaterThanOrEqual(0.62)
}

async function viewport(page: Page) {
  return page.locator('.react-flow__viewport').evaluate((element) => (element as HTMLElement).style.transform)
}

// The order groups read in on screen: by row, then by column. Each row's
// frames share their top edge, whatever their heights.
async function groupOrder(page: Page) {
  await expect(groups(page).first()).toBeVisible()
  const boxes = await groups(page).evaluateAll((elements) =>
    elements.map((element) => {
      const box = element.getBoundingClientRect()
      return { id: element.getAttribute('data-id') ?? '', x: Math.round(box.x), y: Math.round(box.y) }
    }),
  )
  return boxes.sort((a, b) => a.y - b.y || a.x - b.x).map((box) => box.id.slice('frame:'.length))
}

// A group's header selects its requirement; the tasks sit below the header.
async function clickHeader(page: Page, id: string) {
  const box = await group(page, id).boundingBox()
  if (!box) throw new Error(`no ${id} group`)
  await page.mouse.click(box.x + box.width / 2, box.y + 4)
}

async function openGroup(page: Page, id: string) {
  await clickHeader(page, id)
  await expect(page).toHaveURL(new RegExp(`scope=${id}`))
  await expect(page.getByTestId(`rf__node-doc:${id}`)).toBeVisible()
}

async function waitForCamera(locator: Locator) {
  // A camera flight starts within a frame or two and lasts 450 to 650 ms;
  // read positions once two reads 300 ms apart agree.
  let previous = ''
  await expect
    .poll(
      async () => {
        const current = JSON.stringify(await locator.boundingBox())
        const settled = current === previous
        previous = current
        return settled
      },
      { intervals: [300] },
    )
    .toBe(true)
}

// Every group lies inside the map pane (req-board-map AC-1.9).
async function expectEveryGroupInPane(page: Page) {
  await waitForCamera(groups(page).first())
  const pane = await page.locator('.react-flow').boundingBox()
  if (!pane) throw new Error('no map pane')
  const boxes = await groups(page).evaluateAll((elements) =>
    elements.map((element) => {
      const box = element.getBoundingClientRect()
      return { id: element.getAttribute('data-id'), left: box.left, top: box.top, right: box.right, bottom: box.bottom }
    }),
  )
  expect(boxes.length).toBeGreaterThan(0)
  for (const box of boxes) {
    expect(box.left, `${box.id} left`).toBeGreaterThanOrEqual(pane.x - 1)
    expect(box.top, `${box.id} top`).toBeGreaterThanOrEqual(pane.y - 1)
    expect(box.right, `${box.id} right`).toBeLessThanOrEqual(pane.x + pane.width + 1)
    expect(box.bottom, `${box.id} bottom`).toBeLessThanOrEqual(pane.y + pane.height + 1)
  }
}

// Serves the ELK worker script with a wrapper after it. Every response is
// uncached, so a fresh worker fetches the script again.
async function wrapLayoutWorker(page: Page, wrapper: (fetched: number) => string) {
  const served = { fetched: 0 }
  // The worker script itself, not Vite's module that exports its URL.
  const script = (url: URL) => url.pathname.endsWith('/elk-worker.min.js') && url.search === ''
  await page.route(script, async (route) => {
    served.fetched++
    const response = await route.fetch()
    return route.fulfill({
      response,
      body: (await response.text()) + wrapper(served.fetched),
      headers: { ...response.headers(), 'cache-control': 'no-store' },
    })
  })
  return served
}

const layoutWorkers = (page: Page) => page.workers().filter((worker) => worker.url().endsWith('/elk-worker.min.js'))

interface LayoutBox {
  id: string
  x: number
  y: number
  width: number
  height: number
  layoutOptions?: Record<string, string>
  children?: LayoutBox[]
}

interface LayoutLog {
  requests: Array<{ id: number; graph: LayoutBox }>
  replies: Array<{ id: number; graph: LayoutBox }>
}

// Records every layout the page asks the worker for, except the warm-up, and
// every answer as it leaves the worker. `shift` moves the groups of an answer,
// so a page that places them again loses the move. `drop` leaves the last
// group out.
async function recordLayouts(page: Page) {
  const answer = { shift: { x: 0, y: 0 }, drop: false }
  await wrapLayoutWorker(
    page,
    () => `
;(() => {
  const { shift, drop } = ${JSON.stringify(answer)}
  const dispatch = self.onmessage
  const post = self.postMessage.bind(self)
  const asked = new Set()
  self.layouts = { requests: [], replies: [] }
  self.onmessage = (event) => {
    const { id, cmd, graph } = event.data
    if (cmd === 'layout' && graph.id !== 'warm') {
      asked.add(id)
      self.layouts.requests.push(structuredClone({ id, graph }))
    }
    dispatch.call(self, event)
  }
  self.postMessage = (message) => {
    if (!asked.has(message.id) || !message.data) return post(message)
    const graph = structuredClone(message.data)
    for (const child of graph.children) {
      child.x += shift.x
      child.y += shift.y
    }
    if (drop) graph.children.pop()
    self.layouts.replies.push({ id: message.id, graph })
    post({ id: message.id, data: graph })
  }
  // Lays a graph out in this worker without an answer to the page.
  self.probe = (graph) => {
    const toPage = self.postMessage
    let reply
    self.postMessage = (message) => {
      reply = message
    }
    dispatch.call(self, { data: { id: 'probe', cmd: 'layout', graph } })
    self.postMessage = toPage
    return reply.data
  }
})()`,
  )
  return answer
}

async function layoutLog(page: Page) {
  let log: LayoutLog | undefined
  await expect
    .poll(async () => {
      const [worker] = layoutWorkers(page)
      log = await worker?.evaluate(() => (self as unknown as { layouts?: LayoutLog }).layouts)
      return log?.replies.length ?? 0
    })
    .toBeGreaterThan(0)
  return log as LayoutLog
}

test('the Graph switch writes view=map, and the address restores arrangement, requirement, and task', async ({
  page,
}) => {
  await mockMap(page)
  await page.goto('/')
  // Kanban stays the default and is never written to the address.
  await expect(page.getByRole('button', { name: 'Kanban' })).toHaveAttribute('aria-pressed', 'true')
  await page.getByRole('button', { name: 'Graph' }).click()
  await expect(page).toHaveURL(/view=map/)
  await expect(page.getByRole('button', { name: 'Graph' })).toHaveAttribute('aria-pressed', 'true')
  await expect(group(page, 'req-alpha')).toBeVisible()

  await page.getByRole('button', { name: 'Dependencies' }).click()
  await expect(page).toHaveURL(/arrangement=dependencies/)
  await expect(node(page, 'a1')).toBeVisible()
  await page.reload()
  await expect(page.getByRole('button', { name: 'Dependencies' })).toHaveAttribute('aria-pressed', 'true')
  await expect(node(page, 'a1')).toBeVisible()

  // A shared link names the requirement and the task.
  await page.goto('/?view=map&arrangement=requirements&scope=req-alpha&focus=a1')
  await expect(page.getByRole('heading', { name: 'Alpha delivery' })).toBeVisible()
  await expect(panel(page).getByRole('heading', { name: 'Wire the alpha form' })).toBeVisible()
  await expect(node(page, 'a1')).toBeInViewport()

  // An unknown arrangement is dropped, and leaving the map clears its fields.
  await page.goto('/?view=map&arrangement=designs')
  await expect(page.getByRole('button', { name: 'Requirements' })).toHaveAttribute('aria-pressed', 'true')
  await page.getByRole('button', { name: 'Kanban' }).click()
  await expect(page).not.toHaveURL(/view=/)
  await expect(page).not.toHaveURL(/arrangement|scope|focus/)
})

test('the map opens on every group in urgency order, each with its tasks, hub, and edges, and no tile', async ({
  page,
}) => {
  await mockMap(page)
  await page.goto('/?view=map')
  // Delta is served only by m1, whose home is alpha, so it has no group
  // (req-board-map AC-1.2). Alpha holds two blocked tasks and beta one; gamma
  // holds three judgments (AC-1.3).
  expect(await groupOrder(page)).toEqual(['req-alpha', 'req-beta', 'req-gamma', '__none'])
  await expect(group(page, 'req-delta')).toHaveCount(0)
  // Too large to fit at a zoom where cards read, the map opens on its most
  // urgent band of groups at a readable zoom, and Whole map shows the rest.
  await waitForCamera(groups(page).first())
  expect(await zoom(page)).toBeGreaterThanOrEqual(0.7)
  await expect(group(page, 'req-alpha')).toBeInViewport()
  await page.getByRole('button', { name: 'Whole map' }).click()
  await expectEveryGroupInPane(page)

  // Each header shows the title, a blocked mark or else a judgment mark, and
  // the open count; each hub shows the server's merged/total (AC-1.3).
  const alpha = group(page, 'req-alpha')
  await expect(alpha).toContainText('Alpha delivery')
  await expect(alpha).toContainText('4 open')
  await expect(alpha.locator('.bg-failure')).toHaveCount(1)
  await expect(group(page, 'req-beta').locator('.bg-failure')).toHaveCount(1)
  const gamma = group(page, 'req-gamma')
  await expect(gamma).toContainText('4 open')
  await expect(gamma.locator('.bg-failure')).toHaveCount(0)
  await expect(gamma.locator('.bg-attention-dot')).toHaveCount(1)
  await expect(group(page, '__none')).toContainText('No requirement')
  await expect(group(page, '__none')).toContainText('2 open')
  await expect(page.getByTestId('rf__node-doc:req-alpha')).toContainText('1/5 delivered')
  await expect(page.getByTestId('rf__node-doc:req-beta')).toContainText('4/8 delivered')
  await expect(page.getByTestId('rf__node-doc:req-gamma')).toContainText('0/5 delivered')

  // Zoomed out, every group keeps its tasks, hub, and edges, and no summary
  // tile or progress ring replaces it (AC-1.8): at the opening zoom, below the
  // former 0.3 tile threshold, and at dot zoom.
  const everything = async () => {
    await expect(taskNodes(page)).toHaveCount(openTasks.length)
    await expect(page.locator('.react-flow__node-hub')).toHaveCount(3)
    await expect(edge(page, 'a2->a1')).toHaveCount(1)
    await expect(edge(page, 'a1=>doc:req-alpha')).toHaveCount(1)
    await expect(page.locator('.react-flow__node-tile')).toHaveCount(0)
    await expect(page.getByText(/\d+% delivered/)).toHaveCount(0)
  }
  await everything()
  while ((await zoom(page)) >= 0.25) await page.locator('.react-flow__controls-zoomout').click()
  await expect.poll(() => zoom(page)).toBeLessThan(0.25)
  await everything()

  // Whole map frames every group again.
  await page.mouse.move(300, 300)
  await page.mouse.wheel(0, -1200)
  await page.getByRole('button', { name: 'Whole map' }).click()
  await expectEveryGroupInPane(page)
})

test('selecting a requirement flies to its single-home group, flowing into the requirement at a readable zoom', async ({
  page,
}) => {
  await mockMap(page)
  await page.goto('/?view=map')
  await expect(groups(page).first()).toBeVisible()
  await openGroup(page, 'req-alpha')
  for (const id of ['a1', 'a2', 'a3', 'm1']) await expect(node(page, id)).toBeInViewport()
  await waitForCamera(node(page, 'a1'))
  expect(await zoom(page)).toBeGreaterThanOrEqual(0.38)
  await expect(node(page, 'a1')).toContainText('Wire the alpha form')
  // The tasks flow down into the requirement's node.
  const hub = await page.getByTestId('rf__node-doc:req-alpha').boundingBox()
  const leaf = await node(page, 'a1').boundingBox()
  expect(hub && leaf && hub.y > leaf.y).toBe(true)
  // The hub prints merged/total compactly below card zoom and in words above it.
  await expect(page.getByTestId('rf__node-doc:req-alpha')).toContainText(/1(\/| of )5 delivered/)

  // Every open task has exactly one home: t1 ties beta and gamma on
  // neighbours and goes to beta, the requirement fewer open tasks serve; m1
  // follows its neighbours to alpha rather than delta.
  await expect(node(page, 't1')).toHaveCount(1)
  await expect(node(page, 'm1')).toHaveCount(1)
  const beta = await page.getByTestId('rf__node-frame:req-beta').boundingBox()
  const t1 = await node(page, 't1').boundingBox()
  expect(beta && t1 && t1.x >= beta.x && t1.x <= beta.x + beta.width && t1.y >= beta.y).toBe(true)
  // The merged prerequisite stays hidden while Finished is off.
  await expect(node(page, 'f1')).toHaveCount(0)

  // Clicking the selected group again, from a zoomed-out whole map, flies
  // there again.
  await page.getByRole('button', { name: 'Whole map' }).click()
  await expectEveryGroupInPane(page)
  while ((await zoom(page)) >= 0.3) await page.locator('.react-flow__controls-zoomout').click()
  await expect.poll(() => zoom(page)).toBeLessThan(0.3)
  await clickHeader(page, 'req-alpha')
  await expect(page).toHaveURL(/scope=req-alpha/)
  await waitForCamera(node(page, 'a1'))
  expect(await zoom(page)).toBeGreaterThanOrEqual(0.38)
  for (const id of ['a1', 'a2', 'a3', 'm1']) await expect(node(page, id)).toBeInViewport()
})

test('task nodes print the stated label with a mark from the stated actor, and waiting is a separate mark', async ({
  page,
}) => {
  let server = defaultServer
  await mockMap(page, (read) => server(read))
  await page.goto('/?view=map&scope=req-alpha')
  await expect(node(page, 'a1')).toBeVisible()
  await page.goto('/?view=map&arrangement=dependencies')
  await zoomToCards(page)
  const label = (id: string, text: string) => node(page, id).getByText(text, { exact: true })
  // Each tone follows actor and judgment, never the lifecycle state.
  await expect(label('a1', 'Blocked by a dependency')).toHaveClass(/text-failure/)
  await expect(label('a2', 'Agent working')).toHaveClass(/text-primary/)
  await expect(label('n1', 'Queued for an agent')).toHaveClass(/text-positive/)
  await expect(label('b2', 'Plan approval')).toHaveClass(/text-attention/)
  await expect(label('g1', 'Agent question')).toHaveClass(/text-attention/)
  await expect(label('g4', 'Merging')).toHaveClass(/text-muted/)
  // A mechanical operator step without judgment is not a decision.
  await expect(label('o1', 'Job failed')).toHaveClass(/text-muted/)

  // m1 is queued for an agent and waits on a2: the dependency mark sits
  // beside the stated status rather than replacing it (AC-2.2).
  await expect(label('m1', 'Queued for an agent')).toHaveClass(/text-positive/)
  const mark = node(page, 'm1').locator('[data-dependency-mark]')
  await expect(mark).toHaveAttribute('data-dependency-mark', 'waiting')
  await expect(mark).toHaveAttribute('aria-label', 'Waiting for Build the alpha store')
  const closed = node(page, 'g3').locator('[data-dependency-mark]')
  await expect(closed).toHaveAttribute('data-dependency-mark', 'unsatisfiable')
  await expect(closed).toHaveAttribute(
    'aria-label',
    'Needs attention: Abandoned gamma prerequisite closed without merging',
  )
  await expect(node(page, 'a2').locator('[data-dependency-mark]')).toHaveCount(0)

  // Every node counts the open tasks that depend on it, zero included.
  await expect(node(page, 'a2')).toContainText('→4')
  await expect(node(page, 'a1')).not.toContainText('→')
  await expect(node(page, 'f1')).toContainText('→5')

  // The legend's detail counts by the stated label.
  await page.getByRole('button', { name: 'Status details' }).click()
  await expect(page.getByRole('button', { name: '3 Blocked by a dependency' })).toBeVisible()
  await expect(page.getByRole('button', { name: '1 Job failed' })).toBeVisible()

  // The map prints the server's words, not its own: a hidden dependency's
  // label, then a requirement's status summary, then a legend group.
  server = distinctServer
  await page.goto('/?view=map&arrangement=dependencies&focus=n1')
  await page.getByRole('combobox', { name: 'Repository' }).selectOption('web')
  await expect(panel(page).getByRole('button', { name: /Build the alpha store/ })).toContainText('a2 · Outside slice')
  await page.getByRole('combobox', { name: 'Repository' }).selectOption('')
  await expect(node(page, 'a1')).toBeVisible()
  await page.goto('/?view=map&scope=req-alpha')
  await zoomToCards(page)
  const summary = page.getByTestId('rf__node-doc:req-alpha')
  await expect(summary.getByTitle('Awaiting input', { exact: true })).toHaveText('2')
  await expect(summary.getByTitle('Running', { exact: true })).toHaveText('1')
  await expect(summary.getByTitle('Blocked', { exact: true })).toHaveCount(0)
  for (const arrangement of ['Requirements', 'Dependencies']) {
    await page.getByRole('button', { name: arrangement }).click()
    await expect(taskNodes(page).first()).toBeVisible()
    const legend = page.getByRole('button', { name: /^\d+\s*In motion$/ })
    await expect(legend).toContainText('In motion')
    await expect(legend).toHaveAttribute('title', 'Highlight In motion')
    await expect(page.getByTitle('Highlight Queued', { exact: true })).toBeVisible()
    await expect(page.getByTitle('Highlight Working', { exact: true })).toHaveCount(0)
  }
})

test('selecting a task traces both directions, dims the rest, draws its cross-cluster edges, and opens the panel', async ({
  page,
}) => {
  await mockMap(page)
  await page.goto('/?view=map&scope=req-beta')
  await expect(node(page, 'b1')).toBeVisible()
  // b1 waits on a2 in alpha: that edge is not drawn until b1 is selected.
  await expect(edge(page, 'a2->b1')).toHaveCount(0)
  await node(page, 'b1').click()
  await expect(page).toHaveURL(/focus=b1/)
  await expect(edge(page, 'a2->b1')).toHaveCount(1)
  await expect(node(page, 'b2').locator(':scope > div')).toHaveClass(/opacity-20/)

  await page.goto('/?view=map&scope=req-alpha&focus=a2')
  await expect(node(page, 'a2').locator(':scope > div')).toHaveClass(/ring-foreground/)
  // Upstream and downstream take two treatments, and both animate.
  const upstream = edge(page, 'f1->a2')
  const downstream = edge(page, 'a2->a1')
  await page.getByRole('button', { name: 'Finished', exact: true }).click()
  await expect(upstream.locator('path').first()).toHaveAttribute('style', /var\(--color-primary\)/)
  await expect(downstream.locator('path').first()).toHaveAttribute('style', /var\(--color-attention-dot\)/)
  await expect(downstream).toHaveClass(/animated/)
  await expect(upstream).toHaveClass(/animated/)
  // Its cross-cluster dependent b1 is drawn while a2 is selected.
  await expect(edge(page, 'a2->b1')).toHaveCount(1)

  // The panel: the stated action, direct relations with their labels, the
  // open upstream count, and the served requirements.
  await page.goto('/?view=map&scope=req-alpha&focus=a1')
  const aside = panel(page)
  await expect(aside.getByRole('heading', { name: 'Wire the alpha form' })).toBeVisible()
  await expect(aside).toContainText('Blocked by a dependency.')
  await expect(aside).toContainText('Server summary: Blocked by a dependency.')
  await expect(aside.locator('[data-dependency-mark]')).toHaveAttribute(
    'aria-label',
    'Waiting for Build the alpha store',
  )
  await expect(aside).toContainText('Waits on · 1 open of 2 upstream')
  await expect(aside).toContainText('Unblocks · 0 open downstream')
  await expect(aside.getByRole('button', { name: /Build the alpha store/ })).toContainText('a2 · Agent working')
  await expect(aside.getByRole('button', { name: 'Alpha delivery' })).toBeVisible()
  await expect(aside).not.toContainText('Planning can proceed')
  // A listed task is selectable in place.
  await aside.getByRole('button', { name: /Build the alpha store/ }).click()
  await expect(page).toHaveURL(/focus=a2/)
  await expect(aside).toContainText('Unblocks · 4 open downstream')
  await expect(aside.getByRole('button', { name: /Wire the alpha form/ })).toContainText('a1 · Blocked by a dependency')
})

test('search by title or ID selects the first match and moves to it', async ({ page }) => {
  await mockMap(page)
  await page.goto('/?view=map')
  await expect(group(page, 'req-alpha')).toBeVisible()
  const find = page.getByRole('textbox', { name: 'Find a task' })
  await find.fill('gamma question')
  await find.press('Enter')
  await expect(page).toHaveURL(/focus=g2/)
  await expect(panel(page).getByRole('heading', { name: 'Answer the gamma question' })).toBeVisible()
  await expect(node(page, 'g2')).toBeInViewport()
  await find.fill('b3')
  await find.press('Enter')
  await expect(page).toHaveURL(/focus=b3/)
  await expect(node(page, 'b3')).toBeInViewport()
})

test('the dependency arrangement lays every open task and its finished prerequisites out by depth', async ({
  page,
}) => {
  await mockMap(page)
  await recordLayouts(page)
  await page.goto('/?view=map&arrangement=dependencies')
  for (const item of [...openTasks, ...finishedPrerequisites]) await expect(node(page, item.id)).toHaveCount(1)
  await expect(node(page, 'f2')).toHaveCount(0)
  // This arrangement asks for its own layout, left to right.
  const { requests } = await layoutLog(page)
  const directions = requests.map(({ graph }) => graph.layoutOptions?.['elk.direction'])
  expect(new Set(directions)).toEqual(new Set(['RIGHT']))
  const x = async (id: string) => (await node(page, id).boundingBox())?.x ?? Number.NaN
  expect(await x('f1')).toBeLessThan(await x('a2'))
  expect(await x('a2')).toBeLessThan(await x('a1'))
  expect(await x('c1')).toBeLessThan(await x('g3'))
})

// One chain of tasks for each requirement, with `blocked` of them blocked, and
// `unlinked` tasks that serve no requirement. The read names the unlinked tasks
// first and the requirements in reverse, and no list is in ID order, so only
// the page's own order puts the most blocked group first.
function chainsAndCards(blockedCounts: Record<string, number>, unlinked: number): TaskMapResponse {
  const chains = Object.entries(blockedCounts).map(([req, count]) =>
    Array.from({ length: count + 1 }, (_, index) => {
      const waits = index === 0 ? [] : [`${req}-${index - 1}`]
      return task(`${req}-${index}`, `Step ${index} of ${req}`, index === 0 ? working : blocked, {
        depends: waits,
        blocking: waits,
        reqs: [req],
      })
    }),
  )
  const cards = Array.from({ length: unlinked }, (_, index) => {
    const id = `u${String((index * 38 + 20) % 61).padStart(2, '0')}`
    return task(id, `Unlinked task ${id}`, queued, { state: 'queued' })
  })
  return {
    tasks: [...cards, ...chains.reverse().flat()],
    requirements: Object.entries(blockedCounts).map(([id, count]) => ({
      id,
      title: id,
      open_task_count: count + 1,
      merged_task_count: 0,
      total_task_count: count + 1,
    })),
    hidden_dependencies: [],
    ...servedWords,
  }
}

// Where the page draws each node, in the map's own coordinates.
async function drawn(page: Page) {
  const nodes = await page.locator('.react-flow__node').evaluateAll((elements) =>
    elements.map((element) => {
      const { m41, m42 } = new DOMMatrixReadOnly((element as HTMLElement).style.transform)
      return [element.getAttribute('data-id') ?? '', { x: Math.round(m41 * 100), y: Math.round(m42 * 100) }] as const
    }),
  )
  return Object.fromEntries(nodes)
}

// Where an answer puts each group, card, and hub, in the same coordinates.
function answered(graph: LayoutBox) {
  const at = (id: string, x: number, y: number) => [id, { x: Math.round(x * 100), y: Math.round(y * 100) }] as const
  return Object.fromEntries(
    (graph.children ?? []).flatMap((frame) => [
      at(frame.id, frame.x, frame.y),
      ...(frame.children ?? []).map((child) => at(child.id, frame.x + child.x, frame.y + child.y)),
    ]),
  )
}

const firstRow = (boxes: LayoutBox[]) => {
  const top = Math.min(...boxes.map((box) => box.y))
  return boxes.filter((box) => box.y === top).map((box) => box.id)
}

// Every box follows the ones before it, in reading order, and the least gap
// between any two is at least `gap`.
function expectRowsInOrder(boxes: LayoutBox[], gap: number, name: string) {
  const outOfOrder: string[] = []
  let least = Number.POSITIVE_INFINITY
  boxes.forEach((box, index) => {
    for (const later of boxes.slice(index + 1)) {
      const across = later.x - box.x - box.width
      const down = later.y - box.y - box.height
      if (!(later.y > box.y || (later.y === box.y && across >= 0))) outOfOrder.push(`${box.id} before ${later.id}`)
      least = Math.min(least, Math.max(across, down, box.x - later.x - later.width))
    }
  })
  expect(outOfOrder, `${name}: order`).toEqual([])
  expect(least, `${name}: least gap`).toBeGreaterThanOrEqual(gap)
}

test('the layout worker places every group and card in one answer, and the page draws them there', async ({ page }) => {
  // Five page loads, each with a new worker.
  test.setTimeout(60_000)
  await page.addInitScript(() => {
    const started = { count: 0 }
    const Original = window.Worker
    window.Worker = class extends Original {
      constructor(url: string | URL, options?: WorkerOptions) {
        super(url, options)
        if (String(url).includes('elk-worker')) started.count++
      }
    }
    Object.assign(window, { layoutWorkersStarted: started })
  })
  const workersStarted = () =>
    page.evaluate(() => (window as unknown as { layoutWorkersStarted: { count: number } }).layoutWorkersStarted.count)
  let map = chainsAndCards({ 'req-alpha': 2 }, 5)
  await mockMap(page, () => map)
  const answer = await recordLayouts(page)

  // The Board starts no layout worker until Graph asks for the map.
  await page.goto('/')
  await expect(page.getByRole('button', { name: 'Kanban' })).toHaveAttribute('aria-pressed', 'true')
  await expect(page.getByRole('button', { name: 'Graph' })).toBeEnabled()
  expect(await workersStarted()).toBe(0)
  await page.getByRole('button', { name: 'Graph' }).click()
  await expect.poll(workersStarted).toBe(1)

  // One answer holds both groups, the most blocked first, and every position.
  const first = await layoutLog(page)
  const [mixed] = first.replies
  expect(mixed.graph.children?.map(({ id }) => id)).toEqual(['frame:req-alpha', 'frame:__none'])
  for (const frame of mixed.graph.children ?? []) {
    expect(frame.children?.length, frame.id).toBeGreaterThan(0)
    for (const box of [frame, ...(frame.children ?? [])])
      expect([box.x, box.y, box.width, box.height].every(Number.isFinite), box.id).toBe(true)
  }
  await expect(groups(page)).toHaveCount(2)
  const settled = await layoutLog(page)
  expect(settled.requests, 'one layout request').toHaveLength(1)
  expect(settled.replies.map(({ id }) => id)).toEqual(settled.requests.map(({ id }) => id))

  // An answer moved in the worker is drawn where it was moved to: nothing on
  // the page places a group or a card again.
  answer.shift = { x: 37, y: 19 }
  await page.goto('/?view=map')
  await expect(groups(page)).toHaveCount(2)
  const [moved] = (await layoutLog(page)).replies
  const movedTo = await drawn(page)
  expect(movedTo['frame:req-alpha']).toEqual({ x: 6100, y: 4300 })
  expect(movedTo).toEqual(answered(moved.graph))
  expect((await layoutLog(page)).requests, 'one layout request').toHaveLength(1)
  answer.shift = { x: 0, y: 0 }

  // The groups pack toward the canvas's shape, in order and 96 px apart.
  const root = first.requests[0].graph.layoutOptions ?? {}
  expect(root).toMatchObject({ 'elk.algorithm': 'rectpacking', 'elk.aspectRatio': '1.7' })
  expect(mixed.graph.children?.[0]).toMatchObject({ x: 24, y: 24 })
  expectRowsInOrder(mixed.graph.children ?? [], 96, 'one chain and five cards')
  // A requirement's tasks still flow down into its hub.
  const flow = ['req-alpha-0', 'req-alpha-1', 'req-alpha-2', 'doc:req-alpha'].map(
    (id) => mixed.graph.children?.[0].children?.find((child) => child.id === id)?.y ?? Number.NaN,
  )
  expect(flow, 'the chain flows down into its hub').toEqual([...flow].sort((a, b) => a - b))

  // Four unlinked cards keep the layered layout. More wrap into a grid, in the
  // served order: count, columns, frame width, frame height. A
  // task change makes the open map read again, and each count adds cards, so
  // all of them show only once the new layout does.
  const cardsOf = (graph: LayoutBox) => graph.children?.find((frame) => frame.id === 'frame:__none')
  for (const [count, columns, width, height] of [
    [4, 0, 0, 0],
    [5, 3, 892, 282],
    [6, 3, 892, 282],
    [9, 4, 1174, 380],
    [12, 5, 1456, 380],
    [25, 6, 1738, 576],
    [60, 10, 2866, 674],
  ]) {
    map = chainsAndCards({ 'req-alpha': 2 }, count)
    if (count === 4) await page.goto('/?view=map')
    else await refreshMap(page)
    await expect(taskNodes(page)).toHaveCount(count + 3)
    const log = await layoutLog(page)
    const [request, reply] = [log.requests.at(-1)?.graph, log.replies.at(-1)?.graph]
    if (!request || !reply) throw new Error('no layout')
    const name = `${count} cards`
    expect(cardsOf(request)?.layoutOptions?.['elk.algorithm'], name).toBe(columns === 0 ? 'layered' : 'rectpacking')
    expect(await drawn(page), name).toEqual(answered(reply))
    if (columns === 0) continue
    const grid = cardsOf(reply)
    expect(
      grid?.children?.map(({ id, x, y }) => ({ id, x, y })),
      name,
    ).toEqual(
      map.tasks.slice(0, count).map(({ id }, index) => ({
        id,
        x: 32 + 282 * (index % columns),
        y: 72 + 98 * Math.floor(index / columns),
      })),
    )
    expect(grid, name).toMatchObject({ width, height })
  }

  // With several rows of groups, the first row holds the most blocked ones,
  // and the map opens on it.
  map = chainsAndCards({ 'req-1': 6, 'req-2': 5, 'req-3': 4, 'req-4': 3, 'req-5': 2, 'req-6': 1 }, 12)
  await page.goto('/?view=map')
  const urgency = ['req-1', 'req-2', 'req-3', 'req-4', 'req-5', 'req-6', '__none']
  expect(await groupOrder(page)).toEqual(urgency)
  const rows = (await layoutLog(page)).replies[0].graph.children ?? []
  expectRowsInOrder(rows, 96, 'seven groups')
  const top = firstRow(rows)
  expect(top.length).toBeGreaterThan(1)
  expect(top.length).toBeLessThan(rows.length)
  expect(top).toEqual(urgency.slice(0, top.length).map((id) => `frame:${id}`))
  await waitForCamera(groups(page).first())
  await expect(group(page, 'req-1')).toBeInViewport()

  // Frames of mixed sizes under the options the page sent: order, sizes, and
  // gaps hold exactly, and the shape stays near the canvas's.
  const widths = [560, 892, 610, 1174, 650]
  const heights = [552, 320, 812, 418, 656, 250, 962]
  for (const count of [1, 2, 7, 30, 80]) {
    const children = Array.from({ length: count }, (_, index) => ({
      id: `${index}`,
      width: widths[index % widths.length],
      height: heights[index % heights.length],
    }))
    const packed = await layoutWorkers(page)[0].evaluate(
      (graph) => (self as unknown as { probe: (graph: unknown) => LayoutBox }).probe(graph),
      { id: 'mixed', layoutOptions: root, children },
    )
    const boxes = packed.children ?? []
    expect(boxes.map(({ id, width, height }) => ({ id, width, height }))).toEqual(children)
    expectRowsInOrder(boxes, 96, `${count} mixed frames`)
    if (count < 7) continue
    const shape =
      (Math.max(...boxes.map((box) => box.x + box.width)) - 24) /
      (Math.max(...boxes.map((box) => box.y + box.height)) - 24)
    expect(shape, `${count} mixed frames`).toBeGreaterThan(1.2)
    expect(shape, `${count} mixed frames`).toBeLessThan(2.4)
  }

  // An answer that leaves a group out is a failed layout, never a partial map.
  answer.drop = true
  await page.goto('/?view=map')
  await expect(page.getByRole('alert').filter({ hasText: 'Could not lay out the map' })).toBeVisible()
  await expect(groups(page)).toHaveCount(0)
})

test('repository and Finished filters travel to the one map read in both arrangements', async ({ page }) => {
  let server = defaultServer
  const seen = await mockMap(page, (read) => server(read))
  await page.goto('/?view=map')
  await expect(group(page, 'req-alpha')).toBeVisible()
  expect(seen.reads.at(-1)).toEqual({ repositories: [], includeFinished: false })

  // Finished on: finished tasks join clusters with open work, and never make
  // a finished-only group.
  await page.getByRole('button', { name: 'Finished', exact: true }).click()
  await expect.poll(() => seen.reads.at(-1)).toEqual({ repositories: [], includeFinished: true })
  expect(await groupOrder(page)).toEqual(['req-alpha', 'req-beta', 'req-gamma', '__none'])
  await openGroup(page, 'req-alpha')
  await expect(node(page, 'f2')).toHaveCount(1)
  await expect(node(page, 'f1')).toHaveCount(1)
  await page.getByRole('button', { name: 'Finished', exact: true }).click()
  await expect(node(page, 'f2')).toHaveCount(0)

  await page.getByRole('button', { name: 'Dependencies' }).click()
  await page.getByRole('combobox', { name: 'Repository' }).selectOption('web')
  await expect.poll(() => seen.reads.at(-1)).toEqual({ repositories: ['web'], includeFinished: false })
  await expect(node(page, 'n1')).toBeVisible()
  await expect(node(page, 'a1')).toHaveCount(0)
  await page.getByRole('button', { name: 'Finished', exact: true }).click()
  await expect.poll(() => seen.reads.at(-1)).toEqual({ repositories: ['web'], includeFinished: true })
  await page.getByRole('button', { name: 'Requirements' }).click()
  await expect(group(page, '__none')).toBeVisible()
  await expect(group(page, 'req-alpha')).toHaveCount(0)
  expect(seen.taskOperations).toBe(0)

  // A dependency the filter hides keeps its place in the panel, with the
  // title and label the server states for it, in both arrangements.
  server = distinctServer
  for (const arrangement of ['requirements', 'dependencies']) {
    await page.goto(`/?view=map&arrangement=${arrangement}&focus=n1`)
    const upstream = panel(page).getByRole('button', { name: /Build the alpha store/ })
    await expect(upstream).toContainText('a2 · Agent working')
    await page.getByRole('combobox', { name: 'Repository' }).selectOption('web')
    await expect(upstream).toContainText('a2 · Outside slice')
    await expect(node(page, 'n1')).toBeVisible()
    await expect(node(page, 'a2')).toHaveCount(0)
  }
})

test('the requirement filter hides tasks only while the menu shows its requirement', async ({ page }) => {
  let server = defaultServer
  await mockMap(page, (read) => server(read))
  const reads = await holdMapReads(page)
  await page.goto('/?view=map&arrangement=dependencies')
  const menu = page.getByRole('combobox', { name: 'Requirement', exact: true })
  const repository = page.getByRole('combobox', { name: 'Repository' })
  const shown = menu.locator('option:checked')
  await expect(node(page, 'n1')).toHaveCount(1)
  await menu.selectOption('req-alpha')
  await expect(node(page, 'n1')).toHaveCount(0)
  await expect(node(page, 'a1')).toHaveCount(1)
  await expect(shown).toHaveText(/^Alpha delivery/)

  // The choice stays on while the other repository's tasks load: n1 is in that
  // repository and does not serve the requirement, so nothing shows yet. Once
  // the tasks arrive without the requirement, the menu and the map drop it.
  reads.hold = true
  await repository.selectOption('web')
  await expect.poll(() => reads.waiting()).toBeGreaterThan(0)
  await expect(shown).toHaveText(/^Alpha delivery/)
  await expect(page.getByText('No tasks match these filters.')).toBeVisible()
  await expect(node(page, 'n1')).toHaveCount(0)
  reads.release()
  await expect(node(page, 'n1')).toHaveCount(1)
  await expect(shown).toHaveText('All requirements')
  await expect(node(page, 'a1')).toHaveCount(0)

  // The menu still reads "All requirements" while finished tasks load for the
  // same repository, so the map hides nothing yet.
  reads.hold = true
  await page.getByRole('button', { name: 'Finished', exact: true }).click()
  await expect.poll(() => reads.waiting()).toBeGreaterThan(0)
  await expect(shown).toHaveText('All requirements')
  await expect(node(page, 'n1')).toHaveCount(1)
  reads.release()
  await page.getByRole('button', { name: 'Finished', exact: true }).click()

  // The requirement's return shows in the menu and on the map together.
  await repository.selectOption('')
  await expect(node(page, 'a1')).toHaveCount(1)
  await expect(shown).toHaveText(/^Alpha delivery/)
  await expect(node(page, 'n1')).toHaveCount(0)

  // New data for the same repositories can drop the requirement too.
  server = (read) =>
    serveTasks(
      openTasks.map((item) => ({
        ...item,
        requirements: item.requirements.filter((entry) => entry.id !== 'req-alpha'),
      })),
      read,
    )
  await refreshMap(page)
  await expect(shown).toHaveText('All requirements')
  await expect(node(page, 'n1')).toHaveCount(1)
  await expect(node(page, 'a1')).toHaveCount(1)

  // Pictures for the visual check of a changed screen, kept outside the
  // checkout. They come last, because a new width moves the camera.
  const shots = process.env.CONVEYOR_VISUAL_CHECK_DIR
  if (!shots) return
  const save = async (name: string) => {
    for (const width of [375, 1366]) {
      await page.setViewportSize({ width, height: 900 })
      await waitForCamera(taskNodes(page).first())
      await page.screenshot({ path: `${shots}/map-filter-${name}-${width}.png` })
    }
  }
  await save('gone')
  server = defaultServer
  await refreshMap(page)
  await expect(shown).toHaveText(/^Alpha delivery/)
  await save('chosen')
})

test('opening a task shows the Board sheet over the map, and closing it returns to the same position', async ({
  page,
}) => {
  await mockMap(page)
  await page.goto('/?view=map&scope=req-alpha&focus=a1')
  await expect(node(page, 'a1')).toBeVisible()
  await waitForCamera(node(page, 'a1'))
  await panel(page).getByRole('button', { name: 'Open task' }).click()
  await expect(page).toHaveURL(/\/tasks\/a1\?.*view=map/)
  const sheet = page.getByRole('dialog')
  await waitForSheetSettled(sheet)
  await expect(sheet).toContainText('Wire the alpha form')
  const before = await viewport(page)
  await page.keyboard.press('Escape')
  await expect(sheet).toHaveCount(0)
  await expect(page).toHaveURL(/scope=req-alpha/)
  await expect(page).toHaveURL(/focus=a1/)
  expect(await viewport(page)).toBe(before)
  await expect(panel(page).getByRole('heading', { name: 'Wire the alpha form' })).toBeVisible()

  // Double-click opens the same sheet. The event is sent on its own: the
  // panel's open and close reflow the canvas between a scripted
  // double-click's two presses.
  // A double-click's second click leaves the selection alone.
  await node(page, 'a3').dispatchEvent('click', { detail: 2 })
  await expect(page).toHaveURL(/focus=a1/)
  await node(page, 'a3').dispatchEvent('dblclick')
  await expect(page).toHaveURL(/\/tasks\/a3\?/)
  await waitForSheetSettled(page.getByRole('dialog'))

  // Kanban gives the sheet its neighbours. The map does not, even while the
  // columns that Kanban loaded are still in the cache.
  await page.route('**/v1/board/lanes*', (route) =>
    fulfillBoardLanes(route, {
      implement: ['a1', 'a3'].map((id) => ({
        task: { id, workspace: 'demo', title: `Card ${id}`, state: 'running', created_at: '2026-11-01T09:00:00Z' },
        latest_stage: 'implement',
        last_event_at: '2026-11-01T09:00:00Z',
        needs_attention: false,
      })),
    }),
  )
  await page.goto('/')
  await page.getByRole('link', { name: /^Card a1/ }).click()
  await expect(sheet.getByRole('link', { name: 'Next task' })).toHaveAttribute('href', /\/tasks\/a3$/)
  await page.keyboard.press('Escape')
  await expect(sheet).toHaveCount(0)
  await page.getByRole('button', { name: 'Graph' }).click()
  await expect(node(page, 'a1')).toBeVisible()
  await node(page, 'a1').dispatchEvent('dblclick')
  await expect(sheet.getByRole('button', { name: 'Previous task' })).toBeDisabled()
  await expect(sheet.getByRole('button', { name: 'Next task' })).toBeDisabled()
  await expect(sheet.getByRole('note')).toHaveCount(0)
})

test('500 open and 2,000 finished tasks show their groups, tasks, and edges within two seconds of the read', {
  tag: '@built-dashboard',
}, async ({ page }) => {
  // This bound runs in the built-dashboard project: it times the committed
  // production bundle users get, as the operator decided for task
  // 261031-66d10d (component-verification-strategy, Playwright).
  test.setTimeout(60_000)
  const kinds = [working, queued, blocked, planGate, merging]
  const open: TaskMapItem[] = []
  const done: TaskMapItem[] = []
  for (let index = 0; index < 2000; index++)
    done.push(task(`f${index}`, `Finished ${index}`, finished, { state: 'merged', reqs: [`req-${index % 25}`] }))
  for (let index = 0; index < 500; index++) {
    const upstream = index >= 25 ? [`o${index - 25}`] : []
    const next = kinds[index % kinds.length]
    open.push(
      task(`o${index}`, `Open task ${index}`, next, {
        depends: [...upstream, ...[0, 1, 2, 3].map((offset) => `f${index * 4 + offset}`)],
        blocking: next === blocked ? upstream : [],
        reqs: [`req-${index % 25}`],
      }),
    )
  }
  const entries = Array.from({ length: 25 }, (_, index) => ({
    id: `req-${index}`,
    title: `Requirement ${index}`,
    open_task_count: 20,
    merged_task_count: 80,
    total_task_count: 100,
  }))
  await mockMap(page, () => ({
    tasks: [...open, ...done],
    requirements: entries,
    hidden_dependencies: [],
    ...servedWords,
  }))
  // AC-3.2 bounds the time from the completed data read to the rendered map,
  // so the window holds only the dashboard's own work. The fetch wrapper
  // passes the original response through and stamps the read when the
  // dashboard's own parse of that body resolves; the harness neither parses
  // nor re-serializes it. The render observer starts with the page, so no
  // Playwright round trip falls inside the window. Every group, hub, and
  // default-visible open task node, with the edges between them, renders
  // before the timer stops (AC-1.8). Each requirement's twenty tasks form one
  // chain into its hub: 19 dependency edges and one delivery edge per group.
  await page.addInitScript(() => {
    const timing = window as unknown as { mapReadAt?: number; mapRenderedAt?: number }
    const original = window.fetch
    window.fetch = async (...args) => {
      const response = await original(...args)
      const url = String(args[0] instanceof Request ? args[0].url : args[0])
      if (url.includes('/v1/task-map') && response.ok) {
        const parse = response.json.bind(response)
        response.json = async () => {
          const body = await parse()
          timing.mapReadAt ??= performance.now()
          return body
        }
      }
      return response
    }
    const count = (selector: string) => document.querySelectorAll(selector).length
    const tick = () => {
      if (
        timing.mapReadAt !== undefined &&
        count('.react-flow__node-frame') >= 25 &&
        count('.react-flow__node-hub') >= 25 &&
        count('.react-flow__node-task') >= 500 &&
        count('.react-flow__edge') >= 500
      )
        timing.mapRenderedAt = performance.now()
      else requestAnimationFrame(tick)
    }
    requestAnimationFrame(tick)
  })
  // A local acceptance run can emulate a slower CPU with Chrome DevTools
  // Protocol throttling, for example BOARD_MAP_CPU_THROTTLE=4; CI leaves it
  // unset. Throttling slows the page's main thread, not the ELK worker.
  const throttle = Number(process.env.BOARD_MAP_CPU_THROTTLE ?? 1)
  if (throttle > 1)
    await (await page.context().newCDPSession(page)).send('Emulation.setCPUThrottlingRate', { rate: throttle })
  await page.goto('/?view=map')
  await page.waitForFunction(() => (window as unknown as { mapRenderedAt?: number }).mapRenderedAt !== undefined)
  const { readAt, renderedAt } = await page.evaluate(() => {
    const timing = window as unknown as { mapReadAt: number; mapRenderedAt: number }
    return { readAt: timing.mapReadAt, renderedAt: timing.mapRenderedAt }
  })
  expect(readAt).toBeGreaterThan(0)
  const elapsed = renderedAt - readAt
  test.info().annotations.push({
    type: 'groups, tasks, and edges after read (ms)',
    description: String(Math.round(elapsed)),
  })
  expect(elapsed).toBeLessThanOrEqual(2000)
  await expect(groups(page)).toHaveCount(25)
  await expect(page.locator('.react-flow__node-hub')).toHaveCount(25)
  await expect(taskNodes(page)).toHaveCount(500)
  await expect(page.locator('.react-flow__edge')).toHaveCount(500)
  await expect(edge(page, 'o0->o25')).toHaveCount(1)
  await expect(edge(page, 'o475=>doc:req-0')).toHaveCount(1)
  await expect(page.locator('.react-flow__node-tile')).toHaveCount(0)
})

// Fails every map read while `failing` is set; otherwise the mocked server
// answers.
async function failMapReads(page: Page) {
  const control = { failing: false, failed: 0 }
  await page.route('**/v1/task-map**', (route) => {
    if (!control.failing) return route.fallback()
    control.failed++
    return route.fulfill({ status: 503, json: { error: 'the task map is unavailable' } })
  })
  return control
}

test('a failed first read offers Retry, which loads the map', async ({ page }) => {
  // The incomplete answers retry once each before the alert shows.
  test.setTimeout(60_000)
  let server = defaultServer
  const seen = await mockMap(page, (read) => server(read))
  const control = await failMapReads(page)
  control.failing = true
  await page.goto('/?view=map')
  const alert = page.getByRole('alert').filter({ hasText: 'Could not load the map' })
  await expect(alert).toContainText('the task map is unavailable')
  await expect(groups(page)).toHaveCount(0)
  expect(seen.reads).toHaveLength(0)
  control.failing = false
  await alert.getByRole('button', { name: 'Retry' }).click()
  await expect(group(page, 'req-alpha')).toBeVisible()
  await expect(alert).toHaveCount(0)
  expect(seen.reads.length).toBeGreaterThan(0)

  // An answer that lacks something the map prints is a failed read too: an
  // older server's, one with a blank label, and one that names a dependency it
  // does not describe. The map guesses nothing and draws no part of it.
  const without = (field: keyof TaskMapResponse): MapServer => {
    return (read) => ({ ...defaultServer(read), [field]: undefined }) as unknown as TaskMapResponse
  }
  const incomplete: Array<[string, MapServer]> = [
    ['no hidden dependencies', without('hidden_dependencies')],
    ['no status labels', without('status_labels')],
    ['no legend groups', without('legend_groups')],
    [
      'a blank label',
      (read) => ({
        ...defaultServer(read),
        status_labels: servedWords.status_labels.map((entry) => ({ ...entry, label: ' ' })),
      }),
    ],
    [
      'an undescribed dependency',
      (read) => ({ ...defaultServer(read), tasks: openTasks.filter((item) => item.id !== 'a2') }),
    ],
  ]
  for (const [name, answer] of incomplete) {
    server = answer
    await page.goto('/?view=map')
    await expect(alert, name).toContainText('The server sent an incomplete map.')
    await expect(groups(page), name).toHaveCount(0)
    server = defaultServer
    await alert.getByRole('button', { name: 'Retry' }).click()
    await expect(group(page, 'req-alpha'), name).toBeVisible()
    await expect(alert, name).toHaveCount(0)
  }

  // An incomplete refresh keeps the last complete map and says so.
  server = without('status_labels')
  await refreshMap(page)
  const notice = page.getByRole('status').filter({ hasText: 'Could not refresh the map' })
  await expect(notice).toBeVisible()
  await expect(group(page, 'req-alpha')).toBeVisible()
  server = defaultServer
  await notice.getByRole('button', { name: 'Retry' }).click()
  await expect(notice).toHaveCount(0)
  await expect(group(page, 'req-alpha')).toBeVisible()
})

// A map that leaves older finished tasks out: 101 finished tasks of 340 in all
// repositories, and 100 of 120 in web. The finished task f3 depends on an old
// merged task the read left out, which it serves as a hidden dependency.
const omittingServer: MapServer = (read) => {
  const map = serveTasks(openTasks, read)
  if (!read.includeFinished) return map
  const web = read.repositories.includes('web')
  const recent = Array.from({ length: web ? 100 : 97 }, (_, index) =>
    task(`r${index}`, `Recent finished task ${index}`, finished, { state: 'merged', repo: web ? 'web' : 'conveyor' }),
  )
  if (web) return { ...map, tasks: [...map.tasks, ...recent], finished_task_count: 120, finished_tasks_omitted: true }
  const source = task('f3', 'Extend the first alpha slice', finished, { state: 'merged', depends: ['old1'] })
  return {
    ...map,
    tasks: [...map.tasks, source, ...recent],
    hidden_dependencies: [{ id: 'old1', title: 'Draft the alpha idea', state: 'merged', label: 'Merged' }],
    finished_task_count: 340,
    finished_tasks_omitted: true,
  }
}

// Holds every map read while `hold` is set, and counts the ones that wait, so
// a test looks at the page while a read is known to be on its way.
async function holdMapReads(page: Page) {
  const waiting: Array<() => void> = []
  const control = {
    hold: false,
    waiting: () => waiting.length,
    release: () => {
      control.hold = false
      for (const resume of waiting.splice(0)) resume()
    },
  }
  await page.route('**/v1/task-map**', async (route) => {
    if (control.hold) await new Promise<void>((resume) => waiting.push(resume))
    // A read the page gave up while it waited has nobody to answer.
    await route.fallback().catch(() => undefined)
  })
  return control
}

test('Finished reports omitted tasks and keeps their labels', async ({ page }) => {
  test.setTimeout(60_000)
  let server = omittingServer
  await page.setViewportSize({ width: 1440, height: 900 })
  await mockMap(page, (read) => server(read))
  await page.route('**/v1/workspaces', (route) =>
    route.fulfill({
      json: [
        { id: 'demo', name: 'Demo' },
        { id: 'other', name: 'Other' },
      ],
    }),
  )
  // The other workspace holds finished work alone, so its map is empty.
  await page.route('**/v1/task-map?*workspace_id=other*', (route) => {
    const includeFinished = new URL(route.request().url()).searchParams.get('include_finished') === 'true'
    const tasks = Array.from({ length: 100 }, (_, index) =>
      task(`x${index}`, `Other finished task ${index}`, finished, { state: 'closed' }),
    )
    const empty = { tasks: [], requirements: [], hidden_dependencies: [], ...servedWords }
    return route.fulfill({
      json: includeFinished ? { ...empty, tasks, finished_task_count: 150, finished_tasks_omitted: true } : empty,
    })
  })
  const failures = await failMapReads(page)
  const reads = await holdMapReads(page)
  const note = page.getByTestId('board-toolbar').getByRole('status')
  const omitted = (shown: number, total: number) =>
    `Showing ${shown} of ${total} finished tasks. Some older finished tasks are not shown.`
  const toggle = page.getByRole('button', { name: 'Finished', exact: true })
  const repository = page.getByRole('combobox', { name: 'Repository' })
  const find = async (id: string) => {
    const box = page.getByRole('textbox', { name: 'Find a task' })
    await box.fill(id)
    await box.press('Enter')
    await expect(page).toHaveURL(new RegExp(`focus=${id}`))
  }
  const pendingRead = () => expect.poll(reads.waiting).toBeGreaterThan(0)

  await test.step('the note counts the tasks the read returned, and the left-out one is a stub', async () => {
    await page.goto('/?view=map&arrangement=dependencies')
    await expect(node(page, 'a1')).toHaveCount(1)
    await expect(note).toBeEmpty()
    // The first Finished read still shows the previous answer.
    reads.hold = true
    await toggle.click()
    await pendingRead()
    await expect(node(page, 'a1')).toHaveCount(1)
    await expect(note).toBeEmpty()
    reads.release()
    await expect(note).toHaveText(omitted(101, 340))
    await expect(edge(page, 'old1->f3')).toHaveCount(1)
    await find('old1')
    await zoomToCards(page)
    await expect(node(page, 'old1')).toBeVisible()
    await expect(node(page, 'old1')).toContainText('Draft the alpha idea')
    await expect(node(page, 'old1')).toContainText('Merged')
  })

  await test.step('the note stays inside the toolbar at both widths, and the view switch stays on screen', async () => {
    for (const width of [375, 1440]) {
      await page.setViewportSize({ width, height: 900 })
      await expect(note).toHaveText(omitted(101, 340))
      const toolbar = await page.getByTestId('board-toolbar').boundingBox()
      const text = await note.boundingBox()
      const finishedButton = await toggle.boundingBox()
      const mapSwitch = await page.getByRole('button', { name: 'Graph', exact: true }).boundingBox()
      if (!toolbar || !text || !finishedButton || !mapSwitch) throw new Error(`no toolbar at ${width}`)
      for (const [name, box] of Object.entries({ text, finishedButton, mapSwitch })) {
        expect(box.x, `${name} left at ${width}`).toBeGreaterThanOrEqual(0)
        expect(box.x + box.width, `${name} right at ${width}`).toBeLessThanOrEqual(width)
        expect(box.y + box.height, `${name} bottom at ${width}`).toBeLessThanOrEqual(toolbar.y + toolbar.height + 1)
      }
      const overflow = await note.evaluate((element) => element.scrollWidth - element.clientWidth)
      expect(overflow, `note overflow at ${width}`).toBeLessThanOrEqual(0)
      // Beside the button on a desktop, and below it on a phone.
      if (width === 1440) expect(text.x).toBeGreaterThanOrEqual(finishedButton.x + finishedButton.width)
      else expect(text.y).toBeGreaterThanOrEqual(finishedButton.y + finishedButton.height)
      if (process.env.CONVEYOR_SCREENSHOT_DIR) {
        // Selecting the stub again brings it back into the resized canvas.
        await find('f3')
        await find('old1')
        await waitForCamera(node(page, 'old1'))
        await expect(node(page, 'old1')).toBeInViewport({ ratio: 1 })
        await page.screenshot({ path: `${process.env.CONVEYOR_SCREENSHOT_DIR}/finished-note-${width}.png` })
      }
    }
  })

  await test.step('a refresh of the same map keeps the note while it runs and when it fails', async () => {
    server = (read) => ({
      ...omittingServer(read),
      ...(read.repositories.length === 0 && { finished_task_count: 341 }),
    })
    reads.hold = true
    await refreshMap(page)
    await pendingRead()
    await expect(note).toHaveText(omitted(101, 340))
    reads.release()
    await expect(note).toHaveText(omitted(101, 341))
    failures.failing = true
    await refreshMap(page)
    const notice = page.getByRole('status').filter({ hasText: 'Could not refresh the map' })
    await expect(notice).toBeVisible()
    await expect(note).toHaveText(omitted(101, 341))
    failures.failing = false
    await notice.getByRole('button', { name: 'Retry' }).click()
    await expect(notice).toHaveCount(0)
    await expect(note).toHaveText(omitted(101, 341))
  })

  await test.step('another repository starts without the old numbers, and a loaded one has its own', async () => {
    reads.hold = true
    await repository.selectOption('web')
    await pendingRead()
    await expect(note).toBeEmpty()
    reads.release()
    await expect(note).toHaveText(omitted(100, 120))
    // The first map is still cached, so its note shows with every read held.
    reads.hold = true
    await repository.selectOption('')
    await expect(note).toHaveText(omitted(101, 341))
    reads.release()
  })

  await test.step('a map that leaves nothing out, or does not say, has no note', async () => {
    for (const flag of [false, undefined]) {
      server = (read) => ({ ...defaultServer(read), finished_task_count: 3, finished_tasks_omitted: flag })
      await refreshMap(page)
      await expect(note).toBeEmpty()
      await expect(node(page, 'f3')).toHaveCount(0)
      await expect(node(page, 'f2')).toHaveCount(1)
      server = omittingServer
      await refreshMap(page)
      await expect(note).toHaveText(omitted(101, 340))
    }
    await toggle.click()
    await expect(toggle).toHaveAttribute('aria-pressed', 'false')
    await expect(note).toBeEmpty()
    await toggle.click()
    await expect(note).toHaveText(omitted(101, 340))
  })

  await test.step('another workspace shows its own numbers, above an empty map too', async () => {
    reads.hold = true
    // The address changes in place, so the open map moves to the workspace.
    await page.evaluate(() => window.history.pushState({}, '', '/w/other?view=map'))
    await pendingRead()
    await expect(page.getByRole('button', { name: 'Switch to Other' })).toHaveAttribute('aria-current', 'true')
    await expect(page.getByText('finished tasks are not shown')).toHaveCount(0)
    reads.release()
    // The new workspace's map starts with Finished off.
    await expect(toggle).toHaveAttribute('aria-pressed', 'false')
    await expect(note).toBeEmpty()
    await toggle.click()
    await expect(note).toHaveText(omitted(100, 150))
    await expect(taskNodes(page)).toHaveCount(0)
  })

  await test.step('a first Finished read that fails has no map and no note', async () => {
    await page.goto('/w/demo?view=map')
    await expect(group(page, 'req-alpha')).toBeVisible()
    failures.failing = true
    await toggle.click()
    const alert = page.getByRole('alert').filter({ hasText: 'Could not load the map' })
    await expect(alert).toBeVisible()
    await expect(page.getByText('finished tasks are not shown')).toHaveCount(0)
    failures.failing = false
    await alert.getByRole('button', { name: 'Retry' }).click()
    await expect(note).toHaveText(omitted(101, 340))
  })
})

// Serves the ELK worker script with a wrapper that fails every real layout
// while the worker's `failLayouts` flag is set; the warm-up layout passes. An
// `elk-error` worker answers with an ELK error. A `worker-error` worker
// throws, which is a dying worker, and only the first fetch is wrapped, so
// the fresh worker Retry starts lays the map out.
async function serveLayoutWorker(page: Page, how: 'elk-error' | 'worker-error') {
  const fail =
    how === 'elk-error'
      ? "self.postMessage({ id: message.id, error: { message: 'injected layout failure' } })"
      : "throw new Error('injected worker failure')"
  const wrapper = `
;(() => {
  const dispatch = self.onmessage
  self.failLayouts = true
  self.onmessage = (event) => {
    const message = event.data
    if (self.failLayouts && message && message.cmd === 'layout' && message.graph && message.graph.id !== 'warm') {
      ${fail}
      return
    }
    dispatch.call(self, event)
  }
})()`
  return wrapLayoutWorker(page, (fetched) => (how === 'elk-error' || fetched === 1 ? wrapper : ''))
}

// The live layout worker's flag; the page has one ELK worker at a time.
async function setLayoutsFailing(page: Page, failing: boolean) {
  const workers = layoutWorkers(page)
  expect(workers).toHaveLength(1)
  await workers[0].evaluate((value) => {
    ;(self as unknown as { failLayouts: boolean }).failLayouts = value
  }, failing)
}

test('an ELK error shows the layout alert with Retry in both arrangements, and Retry lays the map out', async ({
  page,
}) => {
  await mockMap(page)
  await serveLayoutWorker(page, 'elk-error')
  await page.goto('/?view=map')
  const alert = page.getByRole('alert').filter({ hasText: 'Could not lay out the map' })
  await expect(alert).toBeVisible()
  await expect(groups(page)).toHaveCount(0)
  await setLayoutsFailing(page, false)
  await alert.getByRole('button', { name: 'Retry' }).click()
  await expect(groups(page)).toHaveCount(4)
  await expect(alert).toHaveCount(0)

  await setLayoutsFailing(page, true)
  await page.getByRole('button', { name: 'Dependencies' }).click()
  await expect(alert).toBeVisible()
  await expect(taskNodes(page)).toHaveCount(0)
  await setLayoutsFailing(page, false)
  await alert.getByRole('button', { name: 'Retry' }).click()
  await expect(node(page, 'a1')).toBeVisible()
  await expect(alert).toHaveCount(0)
})

// The open-downstream counts as the map computed them before: a walk from
// every task (component-web-task-surfaces, Board map Model).
function walkedCounts(model: TaskGraphModel) {
  const counts = new Map<string, number>()
  for (const id of model.tasks.keys()) {
    let open = 0
    for (const downstream of walk(id, 'down', model.tasks, model.dependents)) {
      const status = model.tasks.get(downstream)?.status
      if (status && !DONE.has(status)) open++
    }
    counts.set(id, open)
  }
  return counts
}

test('buildModel keeps its output on a fixture with a diamond, cycles, stubs, and finished tasks', () => {
  const items = [
    // A diamond under a finished root.
    task('r0', 'Finished root', finished, { state: 'merged' }),
    task('d1', 'Diamond root', working, { depends: ['r0'] }),
    task('d2', 'Diamond left', blocked, { depends: ['d1'], blocking: ['d1'] }),
    task('d3', 'Diamond right', blocked, { depends: ['d1', 'd1'], blocking: ['d1'] }),
    task('d4', 'Diamond join', blocked, { depends: ['d2', 'd3'], blocking: ['d2', 'd3'] }),
    // A cycle that feeds the diamond, and a closed task inside it.
    task('c1', 'Cycle one', queued, { depends: ['c2'] }),
    task('c2', 'Cycle two', queued, { depends: ['c3'] }),
    task('c3', 'Cycle closed', finished, { state: 'closed', depends: ['c1'] }),
    task('c4', 'After the cycle', queued, { depends: ['c1', 'd4'] }),
    // A task that depends on itself.
    task('s1', 'Self dependency', queued, { depends: ['s1'] }),
    task('s2', 'After the self dependency', queued, { depends: ['s1'] }),
    // Dependencies the repository filter hid: one still blocking, one merged.
    task('h1', 'Waits on a hidden task', blocked, { depends: ['hidden', 'gone'], blocking: ['hidden'] }),
    task('h2', 'After the hidden wait', queued, { depends: ['h1'] }),
    // Hidden dependencies whose served state the two arrays and the next
    // action contradict: running but not listed as blocking, merged but listed
    // as closed, and closed but listed as only blocking.
    task(
      'h3',
      'Waits on contradicted tasks',
      { ...blocked, blocked_by: [{ task_id: 'late', title: 'Stale title', state: 'queued' }] },
      { depends: ['live', 'late', 'shut', 'blank'], blocking: ['late', 'shut'], closedBlockers: ['late'] },
    ),
  ]
  const hiddenEntries: TaskMapHiddenDependency[] = [
    { id: 'blank', title: '', state: 'queued', label: 'Outside slice' },
    { id: 'gone', title: 'Gone root', state: 'merged', label: 'Landed' },
    { id: 'hidden', title: 'hidden', state: 'queued', label: 'Outside slice' },
    { id: 'late', title: 'Late blocker', state: 'merged', label: 'Landed' },
    { id: 'live', title: 'Live blocker', state: 'running', label: 'Outside slice' },
    { id: 'shut', title: 'Shut blocker', state: 'closed', label: 'Dropped' },
  ]
  const map: TaskMapResponse = {
    tasks: items,
    requirements: [],
    hidden_dependencies: hiddenEntries,
    ...servedWords,
  }
  const model = buildModel(completeTaskMap(map))
  // The walk-based counts, unchanged.
  expect(model.unblocks).toEqual(walkedCounts(model))
  // And spelled out.
  const expected: Record<string, number> = {
    r0: 5,
    d1: 4,
    d2: 2,
    d3: 2,
    d4: 1,
    c1: 3,
    c2: 3,
    c3: 3,
    c4: 0,
    s1: 2,
    s2: 0,
    h1: 1,
    h2: 0,
    h3: 0,
    hidden: 2,
    gone: 2,
    live: 1,
    late: 1,
    shut: 1,
    blank: 1,
  }
  expect(Object.fromEntries(model.unblocks)).toEqual(expected)
  // Dependents keep their order, a repeated dependency included.
  expect(model.dependents.get('d1')).toEqual(['d2', 'd3', 'd3'])
  expect(model.dependents.get('s1')).toEqual(['s1', 's2'])
  // Hidden dependencies stay stubs, with the served title, state, and label.
  const stub = (id: string) => model.tasks.get(id) as GraphTask
  expect([stub('hidden').stub, stub('hidden').status]).toEqual([true, 'parked'])
  expect([stub('gone').stub, stub('gone').status]).toEqual([true, 'merged'])
  expect(model.tasks.get('h1')?.blocking).toEqual([{ id: 'hidden', title: 'hidden', unsatisfiable: false }])
  const stubs = [...model.tasks.values()].filter((entry) => entry.stub)
  expect(stubs.map((entry) => [entry.id, entry.title, entry.state, entry.status, labelOf(entry)])).toEqual([
    ['hidden', 'hidden', 'queued', 'parked', 'Outside slice'],
    ['gone', 'Gone root', 'merged', 'merged', 'Landed'],
    ['live', 'Live blocker', 'running', 'parked', 'Outside slice'],
    ['late', 'Late blocker', 'merged', 'merged', 'Landed'],
    ['shut', 'Shut blocker', 'closed', 'closed', 'Dropped'],
    // Only a blank stored title falls back to the ID.
    ['blank', 'blank', 'queued', 'parked', 'Outside slice'],
  ])
  // The dependency marks still follow the two arrays.
  expect(model.tasks.get('h3')?.blocking).toEqual([
    { id: 'late', title: 'Late blocker', unsatisfiable: true },
    { id: 'shut', title: 'Shut blocker', unsatisfiable: false },
  ])
})
