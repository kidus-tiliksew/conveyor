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
    return route.fulfill({ json: [] })
  })
  return seen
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
  await page.goto('/?view=map&arrangement=dependencies')
  for (const item of [...openTasks, ...finishedPrerequisites]) await expect(node(page, item.id)).toHaveCount(1)
  await expect(node(page, 'f2')).toHaveCount(0)
  const x = async (id: string) => (await node(page, id).boundingBox())?.x ?? Number.NaN
  expect(await x('f1')).toBeLessThan(await x('a2'))
  expect(await x('a2')).toBeLessThan(await x('a1'))
  expect(await x('c1')).toBeLessThan(await x('g3'))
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
  await page.route(
    '**/v1/workspaces/demo/changes',
    (route) => route.fulfill({ contentType: 'text/event-stream', body: 'event: activity\ndata: {}\n\n' }),
    { times: 1 },
  )
  server = without('status_labels')
  await page.evaluate(() => window.dispatchEvent(new Event('online')))
  const notice = page.getByRole('status').filter({ hasText: 'Could not refresh the map' })
  await expect(notice).toBeVisible()
  await expect(group(page, 'req-alpha')).toBeVisible()
  server = defaultServer
  await notice.getByRole('button', { name: 'Retry' }).click()
  await expect(notice).toHaveCount(0)
  await expect(group(page, 'req-alpha')).toBeVisible()
})

// Serves the ELK worker script with a wrapper that fails every real layout
// while the worker's `failLayouts` flag is set; the warm-up layout passes. An
// `elk-error` worker answers with an ELK error. A `worker-error` worker
// throws, which is a dying worker, and only the first fetch is wrapped, so
// the fresh worker Retry starts lays the map out. Every response is
// uncached, so a fresh worker fetches the script again.
async function serveLayoutWorker(page: Page, how: 'elk-error' | 'worker-error') {
  const served = { fetched: 0 }
  // The worker script itself, not Vite's module that exports its URL.
  const script = (url: URL) => url.pathname.endsWith('/elk-worker.min.js') && url.search === ''
  await page.route(script, async (route) => {
    served.fetched++
    const response = await route.fetch()
    const source = await response.text()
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
    return route.fulfill({
      response,
      body: how === 'elk-error' || served.fetched === 1 ? source + wrapper : source,
      headers: { ...response.headers(), 'cache-control': 'no-store' },
    })
  })
  return served
}

// The live layout worker's flag; the page has one ELK worker at a time.
async function setLayoutsFailing(page: Page, failing: boolean) {
  const workers = page.workers().filter((worker) => worker.url().endsWith('/elk-worker.min.js'))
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
