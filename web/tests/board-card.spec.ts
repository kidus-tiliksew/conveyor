import { join } from 'node:path'
import { expect, type Locator, type Page, type Route, type TestInfo, test } from '@playwright/test'
import type { TaskFlow, TaskFlowStage, TaskFlowStatus } from '../src/lib/types'
import {
  type BoardLaneName,
  type BoardLaneRead,
  boardLaneNames,
  boardLaneRead,
  fulfillBoardLanes,
  isBoardLanePath,
} from './helpers/board-lanes'
import { callerIdentity } from './helpers/caller-identity'
import { installQueryClientProbe, withQueryClient } from './helpers/query-client'

// The Board card (req-operator-next-action AC-3.1 to AC-3.5;
// component-next-action invariants 28, 30, 39; component-web-task-surfaces).
// Activity items carry the server's compact next action; every assertion
// checks that the card prints the server's label verbatim, tones its status
// mark from the server's actor and kind, and keeps the summary and blockers
// behind hover and focus. The stage stripe is opt-in and off by default.

const at = '2026-10-15T09:00:00Z'

function card(
  id: string,
  title: string,
  stage: string,
  nextAction: Record<string, unknown> | undefined,
  extra: Record<string, unknown> = {},
  task: Record<string, unknown> = {},
  // The column that the server puts the card in. The fixture states it, and
  // the mock never sends it as a field of the card.
  lane = stage as BoardLaneName,
) {
  return {
    lane,
    task: {
      id,
      workspace: 'demo',
      title,
      repo: 'conveyor',
      branch: `conveyor/${id}`,
      state: 'running',
      created_at: at,
      ...task,
    },
    latest_stage: stage,
    last_event_at: at,
    needs_attention: nextAction?.actor === 'operator',
    next_action: nextAction,
    ...extra,
  }
}

const proposal = {
  label: 'Agent question',
  actor: 'operator',
  kind: 'agent_question',
  judgment: true,
  summary: 'Server summary: an agent question is waiting for a decision.',
  deadline: null,
}
const working = {
  label: 'Working',
  actor: 'agent',
  kind: 'working',
  judgment: false,
  summary: 'Server summary: an agent is working on this task.',
  deadline: null,
}
const merging = {
  label: 'Merging',
  actor: 'factory',
  kind: 'merging',
  judgment: false,
  summary: 'Server summary: Conveyor is merging the approved branch.',
  deadline: null,
}
const queued = {
  label: 'Queued',
  actor: 'agent',
  kind: 'queued',
  judgment: false,
  summary: 'Server summary: an order is waiting to be claimed.',
  deadline: null,
}
const blocked = {
  label: 'Blocked',
  actor: 'dependency',
  kind: 'blocked',
  judgment: false,
  summary: 'Server summary: this task is waiting on another task.',
  deadline: null,
}
const stalled = {
  label: 'Stalled',
  actor: 'operator',
  kind: 'stalled',
  judgment: false,
  summary: 'Server summary: the latest order cannot be claimed.',
  deadline: null,
}
const agentQuestion = {
  label: 'Cited revisions need a decision',
  actor: 'operator',
  kind: 'agent_question',
  judgment: true,
  summary:
    'The agent asks you to confirm or dismiss proposed revisions to cited documents, then recover the order with direction.',
  deadline: null,
}

const planApproval = {
  label: 'Plan approval',
  actor: 'operator',
  kind: 'plan_approval',
  judgment: true,
  summary: 'Server summary: the plan is waiting for your approval.',
  deadline: null,
}

// In the order the server sends a column: these share one creation time, so by
// ID.
const items = [
  card(
    'task-blocked',
    'Wire the timeline attempt',
    'implement',
    blocked,
    {},
    {
      blocking_task_ids: ['task-working', 'task-queued'],
      dependencies: [
        { id: 'task-working', title: 'Build the opt-in stripe', state: 'running' },
        { id: 'task-queued', title: 'Paginate lineage reads', state: 'running' },
      ],
    },
  ),
  // A deliberate checkpoint release also matches the stalled row, so the
  // activity item carries its release message (component-web-task-surfaces,
  // Board and Tasks list).
  card('task-checkpoint', 'Fix checkpoint presentation', 'implement', agentQuestion, {
    stalled: { needed: true, reason: 'retry suppressed', last_failure: 'operator checkpoint reached' },
  }),
  card('task-checkpoint-forge', 'Publish the checkpoint comment', 'implement', agentQuestion, {
    stalled: { needed: true, reason: 'retry suppressed', last_failure: 'operator checkpoint reached' },
    forge_failure: { surface: 'pull request comment', detail: 'GitHub refused the comment', category: 'forge' },
  }),
  card('task-failed', 'Recover the stalled order', 'implement', stalled, {
    stalled: { last_failure: 'claim refused: no live claimant' },
  }),
  card('task-merging', 'Ship touch tooltips', 'merge', merging, {}, { state: 'approved' }),
  card('task-proposal', 'Confirm the dashboard proposal', 'spec', proposal),
  card('task-queued', 'Paginate lineage reads', 'implement', queued),
  card(
    'task-unsatisfiable',
    'Retire the stage chart',
    'implement',
    blocked,
    { stalled: { blocking_task_ids: ['task-gone'], unsatisfiable_edge: true } },
    { dependencies: [{ id: 'task-gone', title: 'Abandoned prerequisite', state: 'closed' }] },
  ),
  card(
    'task-working',
    'Build the opt-in stripe',
    'implement',
    working,
    {},
    { assignee: { user_id: 'usr_kt', display_name: 'Kidus Tiliksew' } },
  ),
]

// The fixture carries the whole wire contract; the stripe reads only id, gate,
// gate_label, gate_status, gate_status_label, status, and status_label, and
// ignores the detail chart's fields. As on the server, the gate's mark is set
// on the spec and merge rows, also when the gate is off, and is independent of
// the row's status (component-next-action invariant 28).
function stage(
  id: TaskFlowStage['id'],
  status: TaskFlowStage['status'],
  gate: TaskFlowStage['gate'] = null,
  gateStatus: TaskFlowStatus = gate ? 'upcoming' : 'off',
) {
  const gated = id === 'spec' || id === 'merge'
  return {
    id,
    label: `Server ${id} node`,
    gate,
    gate_label: gated ? `Server ${id} gate` : '',
    gate_status: gated ? gateStatus : null,
    gate_status_label: gated ? `Server ${gateStatus} gate label` : '',
    gate_status_text: gated ? `Server ${gateStatus} gate sentence.` : '',
    status,
    description: `Server description of ${id}.`,
    status_label: `Server ${status} label`,
    status_text: `Server sentence: ${id} is ${status}.`,
    missed_check_in: '',
    traversed: status !== 'upcoming' && status !== 'off',
    gate_traversed: false,
    attempts: [],
    current_attempt: null,
  } satisfies TaskFlowStage
}

function flowFor(taskId: string): TaskFlow {
  const proposalWaiting = taskId === 'task-proposal'
  return {
    stages: proposalWaiting
      ? [
          stage('triage', 'done'),
          stage('spec', 'needs_operator', 'plan_approval'),
          stage('implement', 'upcoming'),
          stage('verify', 'off'),
          stage('review', 'upcoming'),
          stage('merge', 'upcoming', 'merge_approval'),
        ]
      : [
          stage('triage', 'done'),
          stage('spec', 'done', 'plan_approval', 'done'),
          stage('implement', 'in_progress'),
          stage('verify', 'off'),
          stage('review', 'waiting'),
          stage('merge', 'upcoming'),
        ],
    loops: [],
    side: { blocked_by: [], retrying: null, parked: false, closed: false, agent_question: false, labels: {} },
    current_stage: proposalWaiting ? 'spec' : 'implement',
    as_of: '2026-10-16T08:00:00Z',
    display: {
      legend: [],
      side_labels: { blocked_by: 'b', retrying: 'r', parked: 'p', closed: 'c', agent_question: 'q' },
      skipped_label: 'skipped',
      plan_bypass_label: 'bypass',
      from_any_step_label: 'any',
    },
    next_action: { label: 'x', actor: 'agent', kind: 'working', summary: 'x' },
    raw: { state: 'running', next_stage: 'implement', recovery_stage: '', gate_kind: '', order_ids: [] },
  }
}

// The workspace roster the assignee filter offers (AC-3.2).
const boardMembers = [
  {
    workspace_id: 'demo',
    user_id: 'usr_kt',
    display_name: 'Kidus Tiliksew',
    email: 'kt@example.test',
    role: 'operator',
    created_at: at,
  },
]

async function mockBoard(
  page: Page,
  {
    stageProgress,
    stream,
    flow: flowOverride,
    cards = items,
    capabilities,
    assignable = { status: 200, json: { companions: [] } },
    boardAnswer,
  }: {
    stageProgress?: string
    stream?: () => Promise<string | null>
    flow?: (taskId: string) => TaskFlow
    cards?: typeof items
    // The caller's served capabilities; the operator role's list by default.
    capabilities?: string[]
    // The answer to GET /v1/workspaces/demo/companions/assignable.
    assignable?: { status: number; json: unknown }
    // Answers a Board read itself when it returns true, after any hold.
    boardAnswer?: (read: BoardLaneRead, route: Route) => Promise<boolean>
  } = {},
) {
  const counts = {
    flow: 0,
    detail: 0,
    flowTasks: new Set<string>(),
    // Every Board read, in the order the page sent them.
    boardReads: [] as BoardLaneRead[],
    assignableReads: 0,
  }
  await page.addInitScript((value) => {
    localStorage.setItem('conveyor-workspace', 'demo')
    if (value !== undefined) localStorage.setItem('conveyor-show-stage-progress', value)
  }, stageProgress)
  await page.route('**/v1/**', async (route) => {
    const url = new URL(route.request().url())
    const path = url.pathname
    if (path === '/v1/workspaces') return route.fulfill({ json: [{ id: 'demo', name: 'Demo' }] })
    if (path === '/v1/me')
      return route.fulfill({
        json: callerIdentity(
          { id: 'operator', email: 'operator@example.test', role: 'operator', capabilities },
          route.request(),
        ),
      })
    if (path === '/v1/workspaces/demo/members') return route.fulfill({ json: boardMembers })
    if (path === '/v1/workspaces/demo/companions/assignable') {
      counts.assignableReads++
      return route.fulfill({ status: assignable.status, json: assignable.json })
    }
    if (path === '/v1/workspace') return route.fulfill({ json: { workspace: 'demo', repos: [] } })
    if (path === '/v1/pending-proposals')
      return route.fulfill({ json: { items: [], attention: { total: 0, task_count: 0, pending_proposal_count: 0 } } })
    const flow = path.match(/^\/v1\/tasks\/([^/]+)\/flow$/)
    if (flow) {
      counts.flow++
      counts.flowTasks.add(flow[1])
      return route.fulfill({ json: { flow: (flowOverride ?? flowFor)(flow[1]) } })
    }
    const action = path.match(/^\/v1\/tasks\/([^/]+)\/next-action$/)
    if (action) {
      const item = cards.find((candidate) => candidate.task.id === action[1])
      return route.fulfill({ json: { ...item?.next_action, choices: [], details: {} } })
    }
    const detail = path.match(/^\/v1\/tasks\/([^/]+)\/activity$/)
    if (detail) {
      counts.detail++
      const item = cards.find((candidate) => candidate.task.id === detail[1])
      return route.fulfill({
        json: {
          ...item,
          jobs: [],
          events: [],
          work_orders: [],
          reviews: [],
          interventions: [],
          attachments: [],
          plan: { state: 'pending', version: 1 },
        },
      })
    }
    if (path.endsWith('/stream')) {
      const body = stream ? await stream() : null
      if (body !== null) return route.fulfill({ contentType: 'text/event-stream', body })
      return route.fulfill({ status: 204 })
    }
    if (isBoardLanePath(path)) {
      const read = boardLaneRead(route.request())
      counts.boardReads.push(read)
      if (await boardAnswer?.(read, route)) return
      const q = read.params.get('q') ?? ''
      const assignee = read.params.get('assignee')
      const matching = cards.filter((item) => {
        const held = item.task.assignee as { user_id?: string; companion_id?: string } | undefined
        const assigned =
          !assignee ||
          (assignee === 'unassigned' ? !held : held?.user_id === assignee || held?.companion_id === assignee)
        return assigned && (!q || item.task.id.includes(q) || item.task.title.includes(q))
      })
      const rows = Object.fromEntries(
        boardLaneNames.map((name) => [
          name,
          matching.filter((item) => item.lane === name).map(({ lane: _, ...row }) => row),
        ]),
      )
      return fulfillBoardLanes(route, rows)
    }
    return route.fulfill({ json: [] })
  })
  return counts
}

// The latest Board read, as the parts that the filter tests check.
function lastRead(counts: { boardReads: BoardLaneRead[] }) {
  const read = counts.boardReads.at(-1)
  return read && { lane: read.lane, assignee: read.params.get('assignee'), limit: read.limit, offset: read.offset }
}

// Cards the way the server sends a long column: one minute apart, newest first
// from 11:59, numbered from 01.
function numberedCards(
  prefix: string,
  count: number,
  lane: BoardLaneName,
  action: (index: number) => Record<string, unknown> = () => working,
  task: Record<string, unknown> = {},
) {
  const newest = Date.parse('2026-12-24T11:59:00Z')
  return Array.from({ length: count }, (_, index) => {
    const id = `${prefix}${String(index + 1).padStart(2, '0')}`
    const created = new Date(newest - index * 60_000).toISOString()
    return card(id, `Task ${id}`, lane, action(index), { last_event_at: created }, { created_at: created, ...task })
  })
}

const idsFrom = (prefix: string, from: number, to: number) =>
  Array.from({ length: to - from + 1 }, (_, index) => `${prefix}${String(from + index).padStart(2, '0')}`)

// A promise that the test settles itself, so a wait ends by an act and not by time.
function gate() {
  let open = () => {}
  const opened = new Promise<void>((resolve) => {
    open = resolve
  })
  return { opened, open }
}

const laneOf = (page: Page, name: string) => page.getByRole('region', { name, exact: true })
const laneIds = (lane: Locator) =>
  lane
    .locator('a[href*="/tasks/"]')
    .evaluateAll((links) => links.map((link) => link.getAttribute('href')?.split('/').pop()))

const cardFor = (page: Page, title: string) => page.getByRole('link', { name: new RegExp(`^${title}`) })

test('a card leads with the server label behind a status mark, and keeps the summary behind hover and focus', async ({
  page,
}) => {
  await mockBoard(page)
  await page.goto('/')
  const operator = cardFor(page, 'Confirm the dashboard proposal')
  await expect(operator.locator('[data-next-action-label]')).toHaveText('Agent question')
  await expect(operator.locator('[data-status-mark]')).toHaveAttribute('data-status-mark', 'operator')
  // The card face prints no summary sentence, task ID, repository hue, or actor word.
  const summary = operator.locator('[data-next-action-summary]')
  await expect(summary).toHaveCSS('opacity', '0')
  await expect(operator).not.toContainText('task-proposal')
  await expect(operator.getByText('operator', { exact: true })).toHaveCount(0)
  await expect(operator.locator('[title="conveyor"]')).toHaveCount(0)
  // The summary is the card's description and opens on hover and on focus.
  await expect(operator).toHaveAccessibleDescription(proposal.summary)
  await operator.hover()
  await expect(summary).toHaveCSS('opacity', '1')
  await page.mouse.move(0, 0)
  await expect(summary).toHaveCSS('opacity', '0')
  await operator.focus()
  await expect(summary).toHaveCSS('opacity', '1')
})

test('status marks follow the server actor and kind, with a recorded failure first', async ({ page }) => {
  await mockBoard(page)
  await page.goto('/')
  const tones: [string, string, string][] = [
    ['Confirm the dashboard proposal', 'operator', 'Agent question'],
    ['Build the opt-in stripe', 'working', 'Working'],
    ['Ship touch tooltips', 'merging', 'Merging'],
    ['Paginate lineage reads', 'waiting', 'Queued'],
    ['Wire the timeline attempt', 'waiting', 'Blocked'],
    // An operator kind with a recorded failure reads as the failure.
    ['Recover the stalled order', 'failure', 'Stalled'],
  ]
  for (const [title, tone, label] of tones) {
    const item = cardFor(page, title)
    await expect(item.locator('[data-status-mark]')).toHaveAttribute('data-status-mark', tone)
    await expect(item.locator('[data-next-action-label]')).toHaveText(label)
  }
  // A card prints no failure text: the failure mark and the label's colour are
  // its only sign of the stall (component-web-task-surfaces invariant 3).
  const failed = cardFor(page, 'Recover the stalled order')
  await expect(failed.locator('[data-next-action-label]')).toHaveClass(/text-failure/)
  await expect(failed.locator('.text-failure')).toHaveCount(1)
  await expect(failed).not.toContainText('claim refused: no live claimant')
  // An assigned card shows the assignee's initials, so the label keeps its room.
  const assigned = cardFor(page, 'Build the opt-in stripe')
  await expect(assigned.getByRole('button', { name: /Kidus Tiliksew/ })).toContainText('KT')
  const label = assigned.locator('[data-next-action-label]')
  expect(await label.evaluate((element) => element.scrollWidth <= element.clientWidth)).toBe(true)
})

test('an agent-question checkpoint card reads as the operator question, not a failure', async ({ page }) => {
  await mockBoard(page)
  await page.goto('/')
  const checkpoint = cardFor(page, 'Fix checkpoint presentation')
  await expect(checkpoint.locator('[data-next-action-label]')).toHaveText(agentQuestion.label)
  await expect(checkpoint.locator('[data-status-mark]')).toHaveAttribute('data-status-mark', 'operator')
  await expect(checkpoint.locator('[data-next-action-label]')).toHaveClass(/text-attention/)
  await expect(checkpoint).not.toContainText('operator checkpoint reached')
  await expect(checkpoint.locator('.text-failure')).toHaveCount(0)
  await expect(checkpoint).toHaveAccessibleDescription(agentQuestion.summary)
  // A forge failure on the same task still sets the failure mark, and the card
  // prints none of its text (component-web-task-surfaces invariant 3).
  const forge = cardFor(page, 'Publish the checkpoint comment')
  await expect(forge.locator('[data-status-mark]')).toHaveAttribute('data-status-mark', 'failure')
  await expect(forge.locator('[data-next-action-label]')).toHaveText(agentQuestion.label)
  await expect(forge.locator('[data-next-action-label]')).toHaveClass(/text-failure/)
  await expect(forge.locator('.text-failure')).toHaveCount(1)
  for (const text of ['GitHub refused the comment', 'pull request comment', 'forge']) {
    await expect(forge).not.toContainText(text)
  }
  await expect(forge).not.toContainText('operator checkpoint reached')

  // The visual check (AGENTS.md): set CONVEYOR_SCREENSHOT_DIR to a directory
  // outside the checkout to capture the board at a phone and a desktop width.
  // Ordinary runs and CI leave it unset and capture nothing.
  const screenshotDir = process.env.CONVEYOR_SCREENSHOT_DIR
  if (screenshotDir) {
    for (const width of [375, 1280]) {
      await page.setViewportSize({ width, height: 900 })
      await cardFor(page, 'Recover the stalled order').scrollIntoViewIfNeeded()
      await forge.scrollIntoViewIfNeeded()
      await page.screenshot({ path: `${screenshotDir}/board-failure-cards-${width}.png`, animations: 'disabled' })
    }
  }
})

test('an operator card is not tinted; only the mark and the label carry the colour', async ({ page }) => {
  await mockBoard(page)
  await page.goto('/')
  const operator = cardFor(page, 'Confirm the dashboard proposal')
  const calm = cardFor(page, 'Paginate lineage reads')
  const background = await calm.evaluate((element) => getComputedStyle(element).backgroundColor)
  await expect(operator).toHaveCSS('background-color', background)
  await expect(operator).toHaveCSS(
    'border-color',
    await calm.evaluate((element) => getComputedStyle(element).borderColor),
  )
})

test('a selected card keeps the primary border', async ({ page }) => {
  await mockBoard(page)
  await page.goto('/')
  const calm = cardFor(page, 'Paginate lineage reads')
  const resting = await calm.evaluate((element) => getComputedStyle(element).borderColor)
  await page.route('**/v1/tasks/task-queued/**', (route) => route.fulfill({ status: 404, json: {} }))
  await calm.click()
  await expect(calm).not.toHaveCSS('border-color', resting)
  await page.unrouteAll({ behavior: 'ignoreErrors' })

  // Previous and Next follow the loaded cards, column by column, and send no
  // Board request.
  const counts = await mockBoard(page, {
    cards: [
      ...numberedCards('P', 45, 'spec'),
      ...numberedCards('I', 2, 'implement'),
      ...numberedCards('C', 31, 'done', () => ({ ...working, kind: 'terminal' }), { state: 'merged' }),
    ],
  })
  const moreInPlan = 'Choose Show more in Plan to see more tasks there.'
  const moreInCompleted = 'Choose Show more in Completed to see more tasks there.'
  const last = 'This is the last task on the loaded board.'
  const outside = 'This task is not on the loaded board.'
  const sheet = page.getByRole('dialog', { name: 'Task detail' })
  const neighbour = (label: string) => sheet.getByRole('link', { name: label, exact: true })
  const expectOrder = async (previous: string | undefined, next: string | undefined, note: string) => {
    if (note) await expect(sheet.getByRole('note')).toHaveText(note)
    else await expect(sheet.getByRole('note')).toHaveCount(0)
    for (const [label, id] of [
      ['Previous task', previous],
      ['Next task', next],
    ] as const) {
      if (id) await expect(neighbour(label)).toHaveAttribute('href', `/w/demo/tasks/${id}`)
      else await expect(sheet.getByRole('button', { name: label, exact: true })).toBeDisabled()
    }
  }
  await page.goto('/w/demo/tasks/P30')
  await expect(sheet.getByRole('heading', { name: 'Task P30' })).toBeVisible()
  // The end of the loaded Plan cards leads to the first Implement card.
  await expect(neighbour('Next task')).toHaveAttribute('href', '/w/demo/tasks/I01')
  await expectOrder('P29', 'I01', moreInPlan)
  // The one read that opened the Board proves that the log records reads.
  expect(counts.boardReads).toHaveLength(1)
  await neighbour('Next task').click()
  await expect(sheet.getByRole('heading', { name: 'Task I01' })).toBeVisible()
  await expectOrder('P30', 'I02', '')
  await neighbour('Next task').click()
  await expect(sheet.getByRole('heading', { name: 'Task I02' })).toBeVisible()
  await expectOrder('I01', 'C01', '')
  await neighbour('Previous task').click()
  await neighbour('Previous task').click()
  await expect(sheet.getByRole('heading', { name: 'Task P30' })).toBeVisible()
  await expectOrder('P29', 'I01', moreInPlan)
  expect(counts.boardReads).toHaveLength(1)

  for (const [id, previous, next, note] of [
    ['C30', 'C29', undefined, `${moreInCompleted} ${last}`],
    ['P31', undefined, undefined, outside],
    ['P01', undefined, 'P02', ''],
  ] as const) {
    await page.goto(`/w/demo/tasks/${id}`)
    await expect(sheet.getByRole('heading', { name: `Task ${id}` })).toBeVisible()
    await expectOrder(previous, next, note)
  }
  // With every column complete, only the end of the Board has a note.
  await sheet.getByRole('button', { name: 'Close' }).click()
  await laneOf(page, 'Completed').getByRole('button').click()
  await expect(laneOf(page, 'Completed').locator('a[href$="/C31"]')).toBeFocused()
  await page.keyboard.press('Enter')
  await expect(sheet.getByRole('heading', { name: 'Task C31' })).toBeVisible()
  await expectOrder('C30', undefined, last)
})

test('the dependency mark names every blocker on hover and focus, and reads attention for a closed blocker', async ({
  page,
}) => {
  await mockBoard(page)
  await page.goto('/')
  const waiting = cardFor(page, 'Wire the timeline attempt')
  const mark = waiting.locator('[data-dependency-mark="waiting"]')
  await expect(mark).toBeVisible()
  const tip = mark.locator('[role="tooltip"]')
  await expect(tip).toHaveCSS('opacity', '0')
  await mark.hover()
  await expect(tip).toHaveCSS('opacity', '1')
  await expect(tip).toContainText('Build the opt-in stripe')
  await expect(tip).toContainText('Paginate lineage reads')
  // The card's summary steps aside while the dependency tooltip is open.
  await expect(waiting.locator('[data-next-action-summary]')).toHaveCSS('opacity', '0')
  await page.mouse.move(0, 0)
  await waiting.focus()
  await expect(tip).toHaveCSS('opacity', '1')
  // No chip is left behind, and a task without blockers carries no mark.
  await expect(waiting.getByText('Waiting on dependencies')).toHaveCount(0)
  await expect(cardFor(page, 'Paginate lineage reads').locator('[data-dependency-mark]')).toHaveCount(0)

  const closed = cardFor(page, 'Retire the stage chart').locator('[data-dependency-mark="unsatisfiable"]')
  await expect(closed).toHaveAttribute('aria-label', 'Needs attention: Abandoned prerequisite closed without merging')
  await expect(closed).toHaveClass(/text-attention/)
})

// Opened from the Board, a task that only waits on other tasks shows no
// next-action card and no summary: its status and its dependency list state
// the wait. A dependency closed without merging reads as needing attention in
// the header and the list, and the list keeps its unlink control
// (req-operator-next-action AC-7.1; component-next-action invariant 33;
// component-web-task-surfaces invariants 76 and 77).
test('a blocked task sheet lists its dependencies instead of a next-action card', async ({ page }) => {
  await mockBoard(page)
  await page.goto('/')
  await cardFor(page, 'Wire the timeline attempt').click()
  const sheet = page.getByRole('dialog', { name: 'Task detail' })
  const dependencies = sheet.getByRole('region', { name: 'Depends on' })
  await expect(dependencies.locator('[data-dependency-summary]')).toHaveText('2 waiting')
  await expect(dependencies.getByRole('link')).toHaveText(['Build the opt-in stripe', 'Paginate lineage reads'])
  await expect(dependencies.getByRole('link', { name: 'Build the opt-in stripe · Waiting' })).toBeVisible()
  await expect(sheet.getByRole('region', { name: 'Next action' })).toHaveCount(0)
  await expect(sheet.getByText(blocked.summary)).toHaveCount(0)
  await expect(sheet.getByText('Waiting on dependencies')).toHaveCount(0)
  await expect(sheet.getByRole('button', { name: /^Unlink dependency/ })).toHaveCount(0)

  await page.goto('/w/demo/tasks/task-unsatisfiable')
  const closed = page.getByRole('dialog', { name: 'Task detail' })
  await expect(closed.getByText('Dependency needs attention', { exact: true }).first()).toBeVisible()
  const list = closed.getByRole('region', { name: 'Depends on' })
  await expect(list.locator('[data-dependency-summary]')).toHaveText('1 needs attention')
  await expect(list.getByRole('link', { name: 'Abandoned prerequisite · Needs attention' })).toBeVisible()
  await expect(closed.getByRole('region', { name: 'Next action' })).toHaveCount(0)
  await list.getByRole('button', { name: 'Unlink dependency Abandoned prerequisite' }).click()
  await expect(page.getByRole('dialog', { name: 'Unlink dependency' })).toBeVisible()
})

test('Board search still matches a task ID', async ({ page }) => {
  const counts = await mockBoard(page)
  await page.goto('/')
  await page.getByRole('searchbox', { name: 'Search tasks' }).fill('task-merging')
  await expect.poll(() => counts.boardReads.at(-1)?.params.get('q')).toBe('task-merging')
  await expect(cardFor(page, 'Ship touch tooltips')).toBeVisible()
  await expect(cardFor(page, 'Paginate lineage reads')).toHaveCount(0)
})

test('with stage progress off, no card mounts a stripe and the Board sends no flow request', async ({ page }) => {
  const counts = await mockBoard(page)
  await page.goto('/')
  await expect(cardFor(page, 'Build the opt-in stripe')).toBeVisible()
  await expect(page.locator('[data-stage-stripe]')).toHaveCount(0)
  await page.waitForTimeout(300)
  expect(counts.flow).toBe(0)
})

test('a malformed stored preference reads as off', async ({ page }) => {
  const counts = await mockBoard(page, { stageProgress: 'yes please' })
  await page.goto('/')
  await expect(cardFor(page, 'Build the opt-in stripe')).toBeVisible()
  await expect(page.locator('[data-stage-stripe]')).toHaveCount(0)
  expect(counts.flow).toBe(0)
})

test('with stage progress on, visible cards draw every served status and policy-kept gate', async ({ page }) => {
  const counts = await mockBoard(page, { stageProgress: 'true' })
  await page.goto('/')
  const gated = cardFor(page, 'Confirm the dashboard proposal')
  await expect(gated.locator('[data-stage]')).toHaveCount(6)
  await expect(gated.getByRole('img', { name: 'Server spec node — Server needs_operator label' })).toHaveAttribute(
    'data-status',
    'needs_operator',
  )
  // An operator question holds the Plan stage without being the gate's decision.
  await expect(gated.getByRole('img', { name: 'Server spec gate — Server upcoming gate label' })).toHaveAttribute(
    'data-gate-state',
    'upcoming',
  )
  await expect(gated.getByRole('img', { name: 'Server merge gate — Server upcoming gate label' })).toBeVisible()
  await expect(gated.locator('[data-stage="verify"]')).toHaveAttribute('data-status', 'off')

  // The stripe reads its flow once the card scrolls into view.
  const running = cardFor(page, 'Build the opt-in stripe')
  expect(counts.flowTasks.has('task-working')).toBe(false)
  await running.scrollIntoViewIfNeeded()
  await expect(running.getByRole('img', { name: 'Server spec gate — Server done gate label' })).toHaveAttribute(
    'data-gate-state',
    'done',
  )
  await expect(running.locator('[data-stage="implement"]')).toHaveAttribute('data-status', 'in_progress')
  await expect(running.locator('[data-stage="review"]')).toHaveAttribute('data-status', 'waiting')
  // A policy that turned the merge gate off sends no gate, so none is drawn.
  await expect(running.locator('[data-gate="merge_approval"]')).toHaveCount(0)
  // The in-progress segment is wider than a finished one.
  const [done, active] = await Promise.all([
    running.locator('[data-stage="triage"]').boundingBox(),
    running.locator('[data-stage="implement"]').boundingBox(),
  ])
  expect(active?.width ?? 0).toBeGreaterThan(done?.width ?? 0)
  expect(counts.flow).toBeGreaterThan(0)
})

test('a gate reads as needing the operator only when the served gate mark says so', async ({ page }) => {
  // Each row carries what the flow projection serves for that stop: every one
  // holds the Plan row at needs_operator, and only the gate's own decision
  // sets the gate's mark (req-operator-next-action AC-7.5, AC-7.7;
  // component-next-action invariant 28).
  const atPlan = {
    question: { action: agentQuestion, state: 'running', gateKind: '', gate: 'upcoming', agentQuestion: true },
    approval: {
      action: planApproval,
      state: 'awaiting_human',
      gateKind: 'plan_approval',
      gate: 'needs_operator',
      agentQuestion: false,
    },
    masked: {
      action: agentQuestion,
      state: 'awaiting_human',
      gateKind: 'plan_approval',
      gate: 'waiting',
      agentQuestion: true,
    },
  } as const
  const flow = (taskId: string): TaskFlow => {
    const stop = atPlan[taskId as keyof typeof atPlan]
    const base = flowFor('task-proposal')
    return {
      ...base,
      stages: [
        stage('triage', 'done'),
        stage('spec', 'needs_operator', 'plan_approval', stop.gate),
        stage('implement', 'upcoming'),
        stage('verify', 'off'),
        stage('review', 'upcoming'),
        stage('merge', 'upcoming', 'merge_approval'),
      ],
      side: { ...base.side, agent_question: stop.agentQuestion },
      current_stage: 'spec',
      next_action: stop.action,
      raw: { ...base.raw, state: stop.state, next_stage: 'spec', gate_kind: stop.gateKind },
    }
  }
  await mockBoard(page, {
    stageProgress: 'true',
    flow,
    cards: [
      card('question', 'Answer the planning question', 'spec', agentQuestion),
      card('approval', 'Approve the stripe plan', 'spec', planApproval, {}, { state: 'awaiting_human' }),
      card('masked', 'Answer the question at the gate', 'spec', agentQuestion, {}, { state: 'awaiting_human' }),
    ],
  })
  await page.goto('/')

  const question = cardFor(page, 'Answer the planning question')
  await expect(question.locator('[data-stage="spec"]')).toHaveAttribute('data-status', 'needs_operator')
  const questionGate = question.getByRole('img', { name: 'Server spec gate — Server upcoming gate label' })
  await expect(questionGate).toHaveAttribute('data-gate-state', 'upcoming')
  await expect(questionGate).not.toHaveClass(/bg-attention-dot/)
  await expect(question.locator('[data-gate-state="needs_operator"]')).toHaveCount(0)

  const approval = cardFor(page, 'Approve the stripe plan')
  await expect(approval.locator('[data-stage="spec"]')).toHaveAttribute('data-status', 'needs_operator')
  const approvalGate = approval.getByRole('img', { name: 'Server spec gate — Server needs_operator gate label' })
  await expect(approvalGate).toHaveAttribute('data-gate-state', 'needs_operator')
  await expect(approvalGate).toHaveClass(/bg-attention-dot/)
  // The other gate keeps its own served mark.
  await expect(approval.locator('[data-gate="merge_approval"]')).toHaveAttribute('data-gate-state', 'upcoming')

  // An agent question leading a gate the task entered reads as the served
  // waiting mark, still not as the gate's decision.
  const masked = cardFor(page, 'Answer the question at the gate')
  const maskedGate = masked.getByRole('img', { name: 'Server spec gate — Server waiting gate label' })
  await expect(maskedGate).toHaveAttribute('data-gate-state', 'waiting')
  await expect(maskedGate).not.toHaveClass(/bg-attention-dot/)
})

// The flow serves a merge held by its checks as needs_operator named "Merge",
// with the merge gate off, and names the merge "Merged" only once it is done.
// The stripe prints both rows as served (req-operator-next-action AC-3.2,
// AC-7.7; component-next-action invariants 28, 30).
test('the stripe prints a held merge and a finished merge as the flow serves them', async ({ page }) => {
  const checkHold = {
    label: 'Checks hold the merge',
    actor: 'operator',
    kind: 'check_hold',
    judgment: true,
    summary: 'A failed check holds the merge of the approved head: e2e (failed).',
    deadline: null,
  }
  const terminal = {
    label: 'Merged',
    actor: 'none',
    kind: 'terminal',
    judgment: false,
    summary: 'Merged.',
    deadline: null,
  }
  const servedMerge = (taskId: string): TaskFlowStage =>
    taskId === 'held'
      ? {
          ...stage('merge', 'needs_operator', null, 'off'),
          label: 'Merge',
          status_label: 'Needs you',
          status_text:
            'Merge is held because a check failed on the approved head; the next action says what to decide.',
          gate_status_label: 'Off for this task',
        }
      : {
          ...stage('merge', 'done', null, 'off'),
          label: 'Merged',
          status_label: 'Done',
          gate_status_label: 'Off for this task',
        }
  await mockBoard(page, {
    stageProgress: 'true',
    flow: (taskId) => {
      const base = flowFor('task-merging')
      return {
        ...base,
        stages: [
          stage('triage', 'done'),
          stage('spec', 'done', 'plan_approval', 'done'),
          stage('implement', 'done'),
          stage('verify', 'off'),
          stage('review', 'done'),
          servedMerge(taskId),
        ],
        current_stage: taskId === 'held' ? 'merge' : null,
      }
    },
    cards: [
      card('held', 'Hold the merge on a failed check', 'merge', checkHold, {}, { state: 'approved' }),
      card('merged', 'Finish the merge', 'merge', terminal, {}, { state: 'merged' }, 'done'),
    ],
  })
  await page.goto('/')

  // The stripe reads its flow once its card scrolls into view.
  const held = cardFor(page, 'Hold the merge on a failed check')
  await held.scrollIntoViewIfNeeded()
  const heldMerge = held.locator('[data-stage="merge"]')
  await expect(heldMerge).toHaveAttribute('data-status', 'needs_operator')
  await expect(heldMerge).toHaveAccessibleName('Merge — Needs you')
  // The merge gate is off by policy, so the stripe draws no gate and no
  // operator mark for the hold.
  await expect(held.locator('[data-gate="merge_approval"]')).toHaveCount(0)
  await expect(held.locator('[data-gate-state="needs_operator"]')).toHaveCount(0)

  const merged = cardFor(page, 'Finish the merge')
  await merged.scrollIntoViewIfNeeded()
  const mergedMerge = merged.locator('[data-stage="merge"]')
  await expect(mergedMerge).toHaveAttribute('data-status', 'done')
  await expect(mergedMerge).toHaveAccessibleName('Merged — Done')
})

test('turning stage progress off unmounts every stripe and stops flow reads', async ({ page }) => {
  const counts = await mockBoard(page, { stageProgress: 'true' })
  await page.goto('/')
  await expect(page.locator('[data-stage-stripe]').first()).toBeVisible()
  await expect.poll(() => counts.flow).toBeGreaterThan(0)
  // Another tab turns it off: the storage event reaches this page.
  await page.evaluate(() => {
    localStorage.setItem('conveyor-show-stage-progress', 'false')
    window.dispatchEvent(new StorageEvent('storage', { key: 'conveyor-show-stage-progress', newValue: 'false' }))
  })
  await expect(page.locator('[data-stage-stripe]')).toHaveCount(0)
  // An activity refresh would refetch a mounted stripe's flow; none is mounted.
  const reads = counts.flow
  await page.waitForTimeout(1000)
  expect(counts.flow).toBe(reads)
})

// The stripe refreshes when the open task's detail does (useTaskFlow), so it
// never disagrees with the timeline beside it.
test('a detail refresh refreshes an opted-in card stripe', async ({ page }) => {
  let released = false
  let release = () => {}
  const frame = new Promise<void>((resolve) => {
    release = () => {
      released = true
      resolve()
    }
  })
  const counts = await mockBoard(page, {
    stageProgress: 'true',
    flow: (taskId) => {
      const flow = flowFor(taskId)
      if (!released || taskId !== 'task-proposal') return flow
      return { ...flow, stages: flow.stages.map((row) => (row.id === 'spec' ? { ...row, status: 'done' } : row)) }
    },
    stream: async () => {
      if (released) return null
      await frame
      return 'event: activity\ndata: {}\n\n'
    },
  })
  await page.goto('/w/demo/tasks/task-proposal')
  // The open sheet makes the Board behind it inert, so the card is found by its link.
  const stripe = page.locator('a[href="/w/demo/tasks/task-proposal"] [data-stage="spec"]')
  await expect(stripe).toHaveAttribute('data-status', 'needs_operator')
  const detailReads = counts.detail
  release()
  await expect.poll(() => counts.detail).toBeGreaterThan(detailReads)
  await expect(stripe).toHaveAttribute('data-status', 'done')
})

// The light and the dark theme, one test each.
// The visual check (AGENTS.md): every run attaches the image to its report,
// which CI uploads, and a run with CONVEYOR_SCREENSHOT_DIR set also saves it
// there.
async function attachVisualCheck(page: Page, testInfo: TestInfo, target: Locator, name: string) {
  await page.evaluate(() => document.fonts.ready)
  await target.scrollIntoViewIfNeeded()
  const dir = process.env.CONVEYOR_SCREENSHOT_DIR
  const body = await target.screenshot({ animations: 'disabled', ...(dir ? { path: join(dir, name) } : {}) })
  await testInfo.attach(name, { body, contentType: 'image/png' })
}

const relayName = 'Nightly release relay for the payments service'
const relayLabel = `${relayName} (Companion connection)`
const savedFilterKey = 'conveyor-task-filters:board:demo'

// A card assigned to a Companion connection shows the connection's name with
// the Companion mark on a line of its own, and the assignee filter offers the
// members and, for a caller with set_assignee, the connections. A caller
// without set_assignee keeps a saved or linked connection value without any
// connection read (component-web-task-surfaces invariant 36; DEC-173(4)).
test('a Companion assignee shows on the card and the assignee filter sends members and connections', async ({
  page,
}, testInfo) => {
  test.setTimeout(90_000)
  const cards = [
    card(
      'task-relay',
      'Rotate the payment keys',
      'implement',
      working,
      {},
      { assignee: { companion_id: 'cmp_relay', name: relayName }, created_at: '2026-10-15T11:00:00Z' },
    ),
    // The server keeps the ID of a connection whose row is gone and omits its
    // empty name.
    card(
      'task-relay-gone',
      'Retire the old relay',
      'implement',
      working,
      {},
      { assignee: { companion_id: 'cmp_gone' }, created_at: '2026-10-15T10:00:00Z' },
    ),
    ...items,
    // More tasks than the column shows first, so it has a second page.
    ...Array.from({ length: 30 }, (_, index) =>
      card(`task-zz-${10 + index}`, `More work ${index}`, 'implement', queued),
    ),
  ]
  const relayRows = { companions: [{ id: 'cmp_relay', name: relayName }] }
  // The test changes this answer between opens of the filter.
  const assignable: { status: number; json: unknown } = { status: 500, json: { error: 'internal error' } }
  await installQueryClientProbe(page)
  const counts = await mockBoard(page, { cards, assignable })
  await page.goto('/')
  const relay = cardFor(page, 'Rotate the payment keys')
  const chip = relay.getByRole('button', { name: `Assigned to ${relayLabel}` })
  await expect(chip).toHaveText(relayLabel)
  await expect(chip).toHaveAttribute('title', `Assigned to ${relayLabel}`)
  await expect(relay.locator('[data-next-action-label]')).toHaveText('Working')
  // The member card keeps its initials in the status row.
  await expect(cardFor(page, 'Build the opt-in stripe').getByRole('button', { name: /Kidus Tiliksew/ })).toContainText(
    'KT',
  )
  for (const width of [1280, 375]) {
    await page.setViewportSize({ width, height: 900 })
    await relay.scrollIntoViewIfNeeded()
    // The long name wraps inside the card: nothing overflows, and the status
    // and time keep their row above the chip.
    expect(await relay.evaluate((element) => element.scrollWidth <= element.clientWidth), `${width} px`).toBe(true)
    const [cardBox, chipBox, labelBox] = [
      await relay.boundingBox(),
      await chip.boundingBox(),
      await relay.locator('[data-next-action-label]').boundingBox(),
    ]
    expect(chipBox && cardBox && chipBox.x + chipBox.width <= cardBox.x + cardBox.width, `${width} px`).toBe(true)
    expect(chipBox && labelBox && chipBox.y >= labelBox.y + labelBox.height, `${width} px`).toBe(true)
    await attachVisualCheck(page, testInfo, relay, `board-card-companion-${width}.png`)
    // A connection without a name keeps the Companion mark and never shows
    // its ID.
    const gone = cardFor(page, 'Retire the old relay')
    const goneChip = gone.getByRole('button', { name: 'Assigned to a Companion connection', exact: true })
    await expect(goneChip, `${width} px`).toHaveText('Companion connection')
    await expect(goneChip, `${width} px`).toHaveAttribute('title', 'Assigned to a Companion connection')
    await expect(goneChip.locator('svg'), `${width} px`).toHaveCount(1)
    await expect(gone, `${width} px`).not.toContainText('cmp_gone')
    expect(await gone.evaluate((element) => element.scrollWidth <= element.clientWidth), `${width} px`).toBe(true)
    await attachVisualCheck(page, testInfo, gone, `board-card-companion-id-only-${width}.png`)
  }
  await page.setViewportSize({ width: 1280, height: 900 })

  // The closed filter reads no connections. With a second page open in one
  // column, each assignee choice sends its ID as it is and returns every column
  // to its first page.
  expect(counts.assignableReads).toBe(0)
  await page.getByRole('button', { name: /^Show more .*, Implement$/ }).click()
  await expect.poll(() => lastRead(counts)).toEqual({ lane: 'implement', assignee: null, limit: 30, offset: '30' })
  await expect(cardFor(page, 'More work 29')).toBeAttached()
  const openAssigneeFilter = async () => {
    await page.getByRole('button', { name: 'Filters', exact: true }).click()
    await page.getByRole('tab', { name: /Assignee/ }).click()
  }
  const options = page.getByRole('listbox', { name: 'Assignee' }).getByRole('option')
  // The first read fails: the filter offers the members alone.
  await openAssigneeFilter()
  await expect.poll(() => counts.assignableReads).toBeGreaterThan(0)
  await expect(options).toHaveText(['Any assignee', 'Unassigned', 'Kidus Tiliksew'])
  await page.keyboard.press('Escape')
  // The next open reads again and offers the connection that read returns.
  assignable.status = 200
  assignable.json = relayRows
  let readsBefore = counts.assignableReads
  await openAssigneeFilter()
  await expect.poll(() => counts.assignableReads).toBeGreaterThan(readsBefore)
  await expect(options).toHaveText(['Any assignee', 'Unassigned', 'Kidus Tiliksew', relayLabel])
  await expect(page.getByText('Assignee filter active')).toHaveCount(0)
  for (const choice of [
    { option: relayLabel, assignee: 'cmp_relay', shown: ['Rotate the payment keys'] },
    { option: 'Kidus Tiliksew', assignee: 'usr_kt', shown: ['Build the opt-in stripe'] },
    { option: 'Unassigned', assignee: 'unassigned', shown: ['Confirm the dashboard proposal'] },
  ]) {
    await page.getByRole('option', { name: choice.option, exact: true }).click()
    await expect
      .poll(() => lastRead(counts), choice.option)
      .toEqual({ lane: '', assignee: choice.assignee, limit: 30, offset: null })
    await expect(page.getByRole('option', { name: choice.option, exact: true })).toHaveAttribute(
      'aria-selected',
      'true',
    )
    for (const title of choice.shown) await expect(cardFor(page, title), choice.option).toBeVisible()
  }
  // Any assignee drops the value. The unfiltered columns were opened further
  // above, so the Board reads their first pages again, with no assignee.
  const readsAtReset = counts.boardReads.length
  await page.getByRole('option', { name: 'Any assignee', exact: true }).click()
  await expect(page.getByRole('option', { name: 'Any assignee', exact: true })).toHaveAttribute('aria-selected', 'true')
  for (const title of ['Rotate the payment keys', 'Build the opt-in stripe', 'Confirm the dashboard proposal']) {
    await expect(cardFor(page, title), 'Any assignee').toBeVisible()
  }
  await expect.poll(() => counts.boardReads.length).toBeGreaterThan(readsAtReset)
  expect(lastRead(counts)).toEqual({ lane: '', assignee: null, limit: 30, offset: null })
  expect(counts.boardReads.slice(readsAtReset).filter((read) => read.params.has('assignee'))).toEqual([])
  await page.getByRole('option', { name: relayLabel, exact: true }).click()
  await expect(cardFor(page, 'Rotate the payment keys')).toBeVisible()
  await expect(cardFor(page, 'Build the opt-in stripe')).toHaveCount(0)
  await attachVisualCheck(page, testInfo, page.locator('[data-filter-panel]'), 'board-assignee-filter-1280.png')
  await page.keyboard.press('Escape')
  // With the connection filter active, each open reads again: a failed read
  // leaves the value active with no option, and the next open recovers it.
  assignable.status = 500
  assignable.json = { error: 'internal error' }
  readsBefore = counts.assignableReads
  await openAssigneeFilter()
  await expect.poll(() => counts.assignableReads).toBeGreaterThan(readsBefore)
  await expect(options).toHaveText(['Any assignee', 'Unassigned', 'Kidus Tiliksew'])
  await expect(page.getByRole('status').filter({ hasText: 'Assignee filter active' })).toBeVisible()
  await page.keyboard.press('Escape')
  // The value stays applied: the Board still shows only the connection's task.
  await expect(cardFor(page, 'Rotate the payment keys')).toBeVisible()
  await expect(cardFor(page, 'Build the opt-in stripe')).toHaveCount(0)
  assignable.status = 200
  assignable.json = relayRows
  readsBefore = counts.assignableReads
  await page.setViewportSize({ width: 375, height: 900 })
  await openAssigneeFilter()
  await expect.poll(() => counts.assignableReads).toBeGreaterThan(readsBefore)
  await expect(page.getByRole('option', { name: relayLabel, exact: true })).toHaveAttribute('aria-selected', 'true')
  await expect(page.getByText('Assignee filter active')).toHaveCount(0)
  await attachVisualCheck(page, testInfo, page.locator('[data-filter-panel]'), 'board-assignee-filter-375.png')
  await page.keyboard.press('Escape')
  await page.setViewportSize({ width: 1280, height: 900 })

  // The caller loses set_assignee while the connection list is still cached:
  // the filter offers no connection from that cache.
  await mockBoard(page, {
    cards,
    capabilities: ['view_workspace', 'claim_work', 'request_changes'],
    assignable: { status: 200, json: { companions: [{ id: 'cmp_relay', name: relayName }] } },
  })
  const cached = await withQueryClient(
    page,
    async (client) => {
      const real = client as unknown as {
        invalidateQueries(filter: { queryKey: readonly unknown[] }): Promise<void>
        getQueryData(key: readonly unknown[]): unknown
      }
      await real.invalidateQueries({ queryKey: ['caller-identity'] })
      return real.getQueryData(['assignable-companions', 'demo'])
    },
    null,
  )
  expect(cached).toEqual([{ id: 'cmp_relay', name: relayName }])
  await page.getByRole('button', { name: 'Filters', exact: true }).click()
  await page.getByRole('tab', { name: /Assignee/ }).click()
  await expect(options).toHaveText(['Any assignee', 'Unassigned', 'Kidus Tiliksew'])
  await expect(page.getByRole('status').filter({ hasText: 'Assignee filter active' })).toBeVisible()
  await page.keyboard.press('Escape')

  // A fresh page for the same caller: a saved connection value and then a
  // linked one stay active, are sent unchanged, and read no connection list.
  // The linked value matches no card, not even the ID-only one, so every lane
  // is empty.
  const lanes = page.locator('section[data-lane]')
  const boardCards = lanes.locator('a[href*="/tasks/"]')
  for (const scenario of [
    { name: 'saved', value: 'cmp_relay', titles: ['Rotate the payment keys'] },
    { name: 'linked', value: 'cmp_unmatched', titles: [] as string[] },
  ]) {
    const fresh = await mockBoard(page, {
      cards,
      capabilities: ['view_workspace', 'claim_work', 'request_changes'],
      assignable: { status: 200, json: { companions: [{ id: 'cmp_relay', name: relayName }] } },
    })
    if (scenario.name === 'saved') {
      await page.evaluate(
        ([key, value]) => localStorage.setItem(key, JSON.stringify({ assignee: value })),
        [savedFilterKey, scenario.value],
      )
      await page.reload()
    } else {
      await page.evaluate((key) => localStorage.removeItem(key), savedFilterKey)
      await page.goto(`/?assignee=${scenario.value}`)
    }
    await expect
      .poll(() => lastRead(fresh), scenario.name)
      .toEqual({ lane: '', assignee: scenario.value, limit: 30, offset: null })
    // The filtered result has rendered: the Board shows exactly these cards,
    // and with none, every lane says it has no matching task.
    await expect(lanes.first(), scenario.name).toBeVisible()
    await expect(boardCards, scenario.name).toHaveCount(scenario.titles.length)
    for (const title of scenario.titles) await expect(cardFor(page, title), scenario.name).toBeVisible()
    if (scenario.titles.length === 0) {
      const laneCount = await lanes.count()
      expect(laneCount, scenario.name).toBeGreaterThan(0)
      await expect(lanes.filter({ hasText: 'No matching tasks' }), scenario.name).toHaveCount(laneCount)
    }
    await page.getByRole('button', { name: 'Filters', exact: true }).click()
    await page.getByRole('tab', { name: /Assignee/ }).click()
    await expect(page.getByRole('status').filter({ hasText: 'Assignee filter active' }), scenario.name).toBeVisible()
    await expect(options, scenario.name).toHaveText(['Any assignee', 'Unassigned', 'Kidus Tiliksew'])
    await expect(
      page.getByRole('listbox', { name: 'Assignee' }).getByRole('option', { selected: true }),
      scenario.name,
    ).toHaveCount(0)
    await expect(page.locator('[data-filter-panel]'), scenario.name).not.toContainText(scenario.value)
    await page.getByRole('option', { name: 'Any assignee', exact: true }).click()
    await expect
      .poll(() => lastRead(fresh), scenario.name)
      .toEqual({ lane: '', assignee: null, limit: 30, offset: null })
    await expect(page.getByText('Assignee filter active'), scenario.name).toHaveCount(0)
    await page.keyboard.press('Escape')
    expect(fresh.assignableReads, scenario.name).toBe(0)
  }
})

// The Board has more tasks than one page in two columns. Each column loads on
// its own, a failed load keeps every card, and a phone and a desktop show the
// same states. With CONVEYOR_SCREENSHOT_DIR set, each state is captured.
// case: req-operator-next-action REQ-6
test('Columns load more and recover independently', async ({ browser, baseURL }) => {
  test.setTimeout(120_000)
  const plan = numberedCards('P', 75, 'spec', (index) => (index < 2 ? planApproval : working))
  // Two tasks of the second page share a creation time, so the ID orders them.
  plan[40].task.created_at = plan[39].task.created_at
  const cards = [
    ...plan,
    ...numberedCards('I', 1, 'implement'),
    ...numberedCards('C', 75, 'done', () => ({ ...working, kind: 'terminal', label: 'Merged' }), { state: 'merged' }),
  ]
  const screenshots = process.env.CONVEYOR_SCREENSHOT_DIR
  for (const size of [
    { width: 375, height: 812 },
    { width: 1280, height: 900 },
  ]) {
    await test.step(`${size.width} px`, async () => {
      const context = await browser.newContext({ baseURL, viewport: size })
      const page = await context.newPage()
      await page.clock.setFixedTime('2026-12-24T12:00:00Z')
      // The answer to the next column page: held, then failed or served.
      let next = { hold: gate(), fail: false }
      const counts = await mockBoard(page, {
        cards,
        boardAnswer: async (read, route) => {
          if (read.lane === '') return false
          const { hold, fail } = next
          await hold.opened
          if (fail) await route.fulfill({ status: 500, body: 'internal error' })
          return fail
        },
      })
      const pages = () => counts.boardReads.filter((read) => read.lane !== '').map((read) => [read.lane, read.offset])
      const shot = async (name: string) => {
        if (screenshots) {
          await page.screenshot({ path: join(screenshots, `board-columns-${name}-${size.width}.png`) })
        }
      }
      await page.goto('/')

      const lane = laneOf(page, 'Plan')
      const completed = laneOf(page, 'Completed')
      await expect(lane.getByRole('link', { name: /^Task P01/ })).toBeVisible()
      const names = await page.locator('section[data-lane]').evaluateAll((lanes) => lanes.map((el) => el.ariaLabel))
      expect(names).toEqual(['Triage', 'Plan', 'Implement', 'Verify', 'Review', 'Merge', 'Completed'])
      await expect(page.getByRole('navigation', { name: 'Task pages' })).toHaveCount(0)
      await expect(page.getByText('more completed')).toHaveCount(0)
      expect(counts.boardReads.map(({ lane, limit, offset }) => ({ lane, limit, offset }))).toEqual([
        { lane: '', limit: 30, offset: null },
      ])

      // The header states the server's count, and the badge says that it covers
      // only the loaded cards.
      await expect(page.locator('[data-lane-total]')).toHaveText(['0', '75', '1', '0', '0', '0', '75'])
      expect(await laneIds(lane)).toEqual([...idsFrom('P', 1, 30)])
      expect(await laneIds(completed)).toEqual(idsFrom('C', 1, 30))
      const waiting = lane.locator('[data-operator-count]')
      const partly = (shown: number) => `2 of the ${shown} tasks shown wait for a person. Open the Inbox.`
      await expect(waiting).toHaveText('2')
      await expect(waiting).toHaveAccessibleName(partly(30))
      await expect(waiting).toHaveAttribute('title', partly(30))

      // At the end of the scroll the button is in view, below the last card.
      const more = lane.getByRole('button')
      const scrollToEnd = async (last: string) => {
        await page.mouse.move(0, 0)
        await lane.evaluate((el) => el.scrollIntoView({ block: 'nearest', inline: 'center' }))
        await lane.locator('> div').evaluate((scroller) => scroller.scrollTo({ top: scroller.scrollHeight }))
        const [cardBox, buttonBox, laneBox] = [
          await lane.locator(`a[href$="/${last}"]`).boundingBox(),
          await more.boundingBox(),
          await lane.boundingBox(),
        ]
        if (!cardBox || !buttonBox || !laneBox) throw new Error('the end of the column is not rendered')
        expect(buttonBox.y).toBeGreaterThanOrEqual(cardBox.y + cardBox.height)
        expect(buttonBox.y + buttonBox.height).toBeLessThanOrEqual(laneBox.y + laneBox.height)
        expect(buttonBox.x).toBeGreaterThanOrEqual(0)
        expect(buttonBox.x + buttonBox.width).toBeLessThanOrEqual(size.width)
        expect(await lane.evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true)
      }
      await expect(more).toHaveText('Show more (45 remaining)')
      await expect(more).toHaveAccessibleName('Show more (45 remaining), Plan')
      await scrollToEnd('P30')
      await shot('1-first')

      // Two presses in one turn send one request.
      const others = ['Triage', 'Implement', 'Verify', 'Review', 'Merge', 'Completed'].map((name) => laneOf(page, name))
      const contents = (lanes: Locator[]) => Promise.all(lanes.map((other) => other.innerHTML()))
      const before = await contents(others)
      const firstPage = await lane.locator('a[href*="/tasks/"]').allInnerTexts()
      next.fail = true
      await more.focus()
      await more.evaluate((button: HTMLButtonElement) => {
        button.click()
        button.click()
      })
      await expect(more).toHaveText('Loading…')
      await expect(more).toHaveAccessibleName('Loading… Plan')
      await expect(more).toHaveAttribute('aria-disabled', 'true')
      await expect.poll(pages).toEqual([['spec', '30']])
      await scrollToEnd('P30')
      await shot('2-loading')

      // The failure keeps every card and the focus, and offers another try.
      next.hold.open()
      await expect(lane.getByRole('alert')).toHaveText('Could not load more tasks. Choose Show more to try again.')
      expect(await lane.locator('a[href*="/tasks/"]').allInnerTexts()).toEqual(firstPage)
      await expect(more).toHaveText('Show more (45 remaining)')
      await expect(more).toHaveAttribute('aria-disabled', 'false')
      await expect(more).toBeFocused()
      expect(await contents(others)).toEqual(before)
      await expect(page.getByText('Could not update tasks.')).toHaveCount(0)
      await scrollToEnd('P30')
      await shot('3-failed')

      next = { hold: gate(), fail: false }
      await page.keyboard.press('Enter')
      await expect(more).toHaveText('Loading…')
      await expect(lane.getByRole('alert')).toHaveCount(0)
      next.hold.open()
      await expect(lane.getByRole('status')).toHaveText('Plan: 30 more tasks. 60 of 75 tasks shown.')
      expect(await laneIds(lane)).toEqual(idsFrom('P', 1, 60))
      // The failed page and its retry: the double press sent no extra request.
      expect(pages()).toEqual([
        ['spec', '30'],
        ['spec', '30'],
      ])
      await expect(lane.locator('a[href$="/P31"]')).toBeFocused()
      await expect(waiting).toHaveAccessibleName(partly(60))
      await expect(more).toHaveText('Show more (15 remaining)')
      expect(await contents(others)).toEqual(before)
      await scrollToEnd('P60')
      await shot('4-more')

      // The last page removes the button, and the focus moves to its first card.
      await more.focus()
      await page.keyboard.press('Enter')
      await expect(lane.getByRole('status')).toHaveText('Plan: 15 more tasks. 75 of 75 tasks shown.')
      expect(await laneIds(lane)).toEqual(idsFrom('P', 1, 75))
      await expect(more).toHaveCount(0)
      await expect(lane.locator('a[href$="/P61"]')).toBeFocused()
      await expect(waiting).toHaveAccessibleName('2 waiting on an operator — open the Inbox')
      await expect(waiting).not.toHaveAttribute('title')

      // Finished work pages too. A person who moved on keeps the focus.
      next = { hold: gate(), fail: false }
      const search = page.getByRole('searchbox', { name: 'Search tasks' })
      await completed.getByRole('button').click()
      await expect(completed.getByRole('button')).toHaveText('Loading…')
      await search.focus()
      next.hold.open()
      await expect(completed.getByRole('status')).toHaveText('Completed: 30 more tasks. 60 of 75 tasks shown.')
      expect(await laneIds(completed)).toEqual(idsFrom('C', 1, 60))
      await expect(search).toBeFocused()
      await expect(page.locator('[data-lane-total]')).toHaveText(['0', '75', '1', '0', '0', '0', '75'])
      expect(pages()).toEqual([
        ['spec', '30'],
        ['spec', '30'],
        ['spec', '60'],
        ['done', '30'],
      ])
      await context.close()
    })
  }

  await test.step('a Board that cannot open offers Retry', async () => {
    const context = await browser.newContext({ baseURL })
    const page = await context.newPage()
    let failing = true
    const counts = await mockBoard(page, {
      cards,
      boardAnswer: async (_, route) => {
        if (failing) await route.fulfill({ status: 500, body: 'internal error' })
        return failing
      },
    })
    await page.goto('/')
    await expect(page.getByRole('button', { name: 'Try again' })).toBeVisible()
    await expect(page.getByRole('heading', { name: 'Could not load tasks' })).toBeVisible()
    // The first read and its one automatic retry.
    expect(counts.boardReads).toHaveLength(2)
    failing = false
    await page.getByRole('button', { name: 'Try again' }).click()
    await expect(cardFor(page, 'Task P01')).toBeVisible()
    expect(counts.boardReads).toHaveLength(3)
    await context.close()
  })
})

async function expectCardsInTheme(page: Page, theme: 'light' | 'dark') {
  await page.addInitScript((value) => localStorage.setItem('conveyor-theme', value), theme)
  await mockBoard(page)
  await page.goto('/')
  await expect(page.locator('html')).toHaveAttribute('data-theme', theme)
  const operator = cardFor(page, 'Confirm the dashboard proposal')
  await expect(operator.locator('[data-status-mark="operator"]')).toBeVisible()
  await expect(operator.locator('[data-next-action-label]')).toHaveClass(/text-attention/)
}

test('cards render in the light theme', async ({ page }) => {
  await expectCardsInTheme(page, 'light')
})

test('cards render in the dark theme', async ({ page }) => {
  await expectCardsInTheme(page, 'dark')
})

test.describe('at 390 px', () => {
  test.use({ viewport: { width: 390, height: 844 } })

  test('a card fits its lane without horizontal overflow', async ({ page }) => {
    await mockBoard(page, { stageProgress: 'true' })
    await page.goto('/')
    const item = cardFor(page, 'Wire the timeline attempt')
    await expect(item).toBeVisible()
    const [scroll, client] = await item.evaluate((element) => [element.scrollWidth, element.clientWidth])
    expect(scroll).toBeLessThanOrEqual(client)
  })
})
