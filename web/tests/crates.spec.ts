// The crates list, the crate page, and task creation from a crate
// (req-crates REQ-3, REQ-5; component-crates invariants 17 to 19). A fake
// server serves the crate rows and crate reads in the shapes
// internal/httpapi/crates.go writes; the dashboard derives none of the
// counts, the shipped flag, or the next action labels.
import { expect, type Page, type Route, type TestInfo } from '@playwright/test'
import type {
  Crate,
  CrateActivityEvent,
  CrateBriefing,
  CrateBriefingView,
  CrateDetail,
  CrateInsight,
  CrateInsightDependency,
  CrateInsightTask,
  CrateListRow,
  CratePhase,
  CrateStation,
  CrateTask,
} from '../src/lib/types'
import { isBoardLanePath } from './helpers/board-lanes'
import { distinctWords, servedLine, withLine } from './crate-line-fixtures'
import { test } from './helpers/bounded-detail'
import { callerIdentity } from './helpers/caller-identity'

const createdAt = '2026-10-01T09:00:00Z'

// A calendar date `days` from the viewer's today, as the server writes a
// target date (YYYY-MM-DD).
function dateFromToday(days: number) {
  const date = new Date()
  date.setDate(date.getDate() + days)
  const month = String(date.getMonth() + 1).padStart(2, '0')
  const day = String(date.getDate()).padStart(2, '0')
  return `${date.getFullYear()}-${month}-${day}`
}

function crateRow(overrides: Partial<Crate> & Pick<Crate, 'id' | 'name'>): Crate {
  return {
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
    ...overrides,
  }
}

// The served order of the open list: soonest target date first, then crates
// with no date, then name (AC-5.1). Names are chosen so that no client-side
// sort by name or count could reproduce it.
const openCrates: Crate[] = [
  crateRow({
    id: 'crate-zeta',
    name: 'Zeta rollout',
    target_date: dateFromToday(3),
    open_task_count: 1,
    merged_task_count: 0,
    total_task_count: 1,
  }),
  crateRow({
    id: 'crate-billing',
    name: 'Billing v2',
    target_date: dateFromToday(12),
    branch: 'release',
    open_task_count: 2,
    merged_task_count: 3,
    total_task_count: 5,
  }),
  crateRow({ id: 'crate-alpha', name: 'Alpha cleanup', open_task_count: 4, merged_task_count: 1, total_task_count: 6 }),
]

const closedCrates: Crate[] = [
  crateRow({
    id: 'crate-closed',
    name: 'Spring migration',
    state: 'closed',
    target_date: '2026-03-01',
    closed_at: '2026-03-04T12:00:00Z',
    open_task_count: 0,
    merged_task_count: 2,
    total_task_count: 3,
  }),
]

const uncratedTasks = [
  {
    id: '261201-indie1',
    title: 'Fix the login timeout',
    state: 'queued',
    branch: 'conveyor/task-261201-indie1',
  },
  {
    id: '261201-indie2',
    title: 'Tidy the settings copy',
    state: 'running',
    branch: 'conveyor/task-261201-indie2',
  },
]

// No count or percentage reads as row text at rest: the row's rendered text
// (innerText, which leaves out hidden text) holds none.
const countText = /\d+\s*(open|merged|total)\b|%/

const nextActionVerbatim = 'Waiting on review seat 2 of 3 (served text)'

const billing: CrateDetail = {
  ...openCrates[1],
  reply_link: null,
  requirements: [
    { id: 'req-billing', title: 'Customers pay by invoice', task_count: 2 },
    { id: 'req-refunds', title: 'Operators issue refunds', task_count: 0 },
  ],
  undeclared_requirements: [{ id: 'req-audit', title: 'Every money movement is audited', task_count: 1 }],
  tasks: [
    {
      id: '261101-aaaaaa',
      title: 'Send invoices by email',
      state: 'running',
      branch: 'conveyor/task-261101-aaaaaa',
      pull_request: { number: 412, url: 'https://github.com/acme/app/pull/412', repository: 'acme/app' },
      next_action: {
        label: nextActionVerbatim,
        actor: 'agent',
        kind: 'working',
        judgment: false,
        summary: 'An agent is reviewing.',
        deadline: null,
      },
    },
    {
      id: '261101-bbbbbb',
      title: 'Record invoice payments',
      state: 'merged',
      branch: 'conveyor/task-261101-bbbbbb',
      pull_request: { number: 398, url: 'https://github.com/acme/app/pull/398', repository: 'acme/app' },
      next_action: {
        label: 'Merged',
        actor: 'none',
        kind: 'terminal',
        judgment: false,
        summary: 'The task merged.',
        deadline: null,
      },
    },
  ],
}

// A member row whose next action label is the one the server states for a
// task in that state.
function member(id: string, title: string, state: CrateTask['state'], label: string): CrateTask {
  const done = state === 'merged' || state === 'closed'
  return {
    id,
    title,
    state,
    branch: `conveyor/task-${id}`,
    pull_request:
      state === 'closed'
        ? null
        : { number: Number.parseInt(id.slice(-3), 16), url: `https://github.com/acme/app/pull/${id}` },
    next_action: {
      label,
      actor: done ? 'none' : 'agent',
      kind: done ? 'terminal' : 'working',
      judgment: false,
      summary: label,
      deadline: null,
    },
  }
}

const shipped: CrateDetail = {
  ...crateRow({
    id: 'crate-shipped',
    name: 'Onboarding refresh',
    target_date: dateFromToday(-2),
    shipped: true,
    open_task_count: 0,
    merged_task_count: 2,
    total_task_count: 3,
  }),
  reply_link: null,
  requirements: [{ id: 'req-onboarding', title: 'New users finish setup in one visit', task_count: 2 }],
  undeclared_requirements: [],
  tasks: [
    member('261020-a01', 'Shorten the welcome checklist', 'merged', 'Merged'),
    member('261020-a02', 'Remember the setup step a user reached', 'merged', 'Merged'),
    member('261020-a03', 'Send a setup reminder email', 'closed', 'Closed'),
  ],
}

// An open crate whose consolidation task merged while another task is open.
const consolidated: CrateDetail = {
  ...crateRow({
    id: 'crate-consolidated',
    name: 'Checkout release',
    branch: 'crate/checkout',
    shipped: true,
    consolidation_task_id: '261020-d02',
    open_task_count: 1,
    merged_task_count: 1,
    total_task_count: 2,
  }),
  reply_link: null,
  requirements: [],
  undeclared_requirements: [],
  tasks: [
    member('261020-d01', 'Add a retry to the payment step', 'running', 'Agent working'),
    member('261020-d02', 'Merge the checkout branch', 'merged', 'Merged'),
  ],
}

const closed: CrateDetail = {
  ...closedCrates[0],
  reply_link: null,
  requirements: [],
  undeclared_requirements: [],
  tasks: [
    member('260210-b01', 'Move tasks to the new schema', 'merged', 'Merged'),
    member('260210-b02', 'Backfill task events', 'merged', 'Merged'),
    member('260210-b03', 'Drop the old task table', 'closed', 'Closed'),
  ],
}

const undated: CrateDetail = {
  ...openCrates[2],
  reply_link: null,
  requirements: [],
  undeclared_requirements: [],
  tasks: [
    member('261110-c01', 'Remove the retired shim flags', 'running', 'Agent working'),
    member('261110-c02', 'Delete unused board styles', 'queued', 'Queued'),
    member('261110-c03', 'Drop the legacy task list route', 'queued', 'Queued'),
    member('261110-c04', 'Rename stale test fixtures', 'running', 'Agent working'),
    member('261110-c05', 'Remove the old map prototype', 'merged', 'Merged'),
    member('261110-c06', 'Retire the planning bundle page', 'closed', 'Closed'),
  ],
}

// A closed crate that never had a target date.
const closedUndated: CrateDetail = {
  ...crateRow({
    id: 'crate-closed-undated',
    name: 'Old experiments',
    state: 'closed',
    closed_at: '2026-02-10T12:00:00Z',
    open_task_count: 0,
    merged_task_count: 0,
    total_task_count: 0,
  }),
  reply_link: null,
  requirements: [],
  undeclared_requirements: [],
  tasks: [],
}

// Newest first, as the server pages them (AC-5.5).
const billingActivity: CrateActivityEvent[] = [
  {
    id: 30,
    kind: 'pull_request.opened',
    at: '2026-11-18T10:00:00Z',
    actor_id: 'usr_agent',
    actor_role: 'executor',
    task_id: '261101-aaaaaa',
    task_title: 'Send invoices by email',
    pull_request: { number: 412, url: 'https://github.com/acme/app/pull/412', repository: 'acme/app' },
  },
  {
    id: 25,
    kind: 'review.round_completed',
    at: '2026-11-17T12:00:00Z',
    actor_id: 'usr_reviewer',
    actor_role: 'executor',
    task_id: '261101-aaaaaa',
    task_title: 'Send invoices by email',
    verdict: 'changes_requested',
  },
  {
    id: 20,
    kind: 'merge.confirmed',
    at: '2026-11-17T10:00:00Z',
    actor_id: 'usr_operator',
    actor_role: 'operator',
    task_id: '261101-bbbbbb',
    task_title: 'Record invoice payments',
  },
  {
    id: 10,
    kind: 'task.crate_set',
    at: '2026-11-10T10:00:00Z',
    actor_id: 'usr_operator',
    actor_role: 'operator',
    task_id: '261101-aaaaaa',
    task_title: 'Send invoices by email',
  },
]

// An open crate with a task at every station, in the served order of
// component-crates invariant 28: the judgments first, then the agent's work,
// then the other open tasks, then merged, then closed. Neither an ID sort
// nor a title sort reproduces it, and it holds more than five tasks.
function judged(id: string, title: string, kind: string, label: string): CrateTask {
  return {
    id,
    title,
    state: 'awaiting_human',
    branch: `conveyor/task-${id}`,
    pull_request: null,
    next_action: { label, actor: 'operator', kind, judgment: true, summary: label, deadline: null },
  }
}

const lineCrate: CrateDetail = {
  ...crateRow({
    id: 'crate-line',
    name: 'Search relaunch',
    target_date: dateFromToday(20),
    open_task_count: 6,
    merged_task_count: 1,
    total_task_count: 8,
  }),
  reply_link: null,
  requirements: [{ id: 'req-search', title: 'Shoppers find products by name', task_count: 8 }],
  undeclared_requirements: [],
  tasks: [
    judged(
      '261115-f07',
      'Approve the ranking change for merge',
      'merge_approval',
      'Merge approval waits on you (served)',
    ),
    judged('261115-a03', 'Approve the plan for synonym search', 'plan_approval', 'Plan approval waits on you (served)'),
    member('261115-c11', 'Index product reviews', 'running', 'Agent building (served)'),
    member('261115-b02', 'Score results by freshness', 'running', 'Agent reviewing (served)'),
    member('261115-e05', 'Add search analytics events', 'queued', 'Waiting for an agent (served)'),
    {
      ...member('261115-d09', 'Show spelling suggestions', 'queued', 'Blocked by another task (served)'),
      pull_request: null,
      next_action: {
        label: 'Blocked by another task (served)',
        actor: 'dependency',
        kind: 'blocked',
        judgment: false,
        summary: 'Blocked',
        deadline: null,
      },
    },
    member('261115-a01', 'Drop the legacy search index', 'merged', 'Merged'),
    member('261115-g04', 'Try a second ranking model', 'closed', 'Closed'),
  ],
}

// A readable task that belongs to no crate, for a `task` search value that
// names a task outside the crate's member list.
const outsideTask = { id: '261115-zzz', title: 'Tidy the release notes' }

// An open crate with no member task.
const emptyCrate: CrateDetail = {
  ...crateRow({ id: 'crate-empty', name: 'Next quarter' }),
  reply_link: null,
  requirements: [],
  undeclared_requirements: [],
  tasks: [],
}

// The insight view as internal/crateinsight writes it (component-crates,
// Insight view): times in RFC 3339 UTC, empty lists as [], and absent times
// as null.
const lineNow = '2026-11-19T12:00:00Z'

function insightTask(
  id: string,
  phase: CratePhase,
  station: CrateStation,
  createdAt: string,
  extra: Partial<CrateInsightTask> = {},
): CrateInsightTask {
  return {
    id,
    phase,
    station,
    base_branch: 'main',
    created_at: createdAt,
    pull_request_opened_at: [],
    changes_requested_at: [],
    review_rounds: 0,
    merged_at: null,
    closed_at: null,
    depends_on: [],
    wait_depth: 0,
    waited_on_by: [],
    ...extra,
  }
}

function emptyProgress(): CrateInsight['progress'] {
  return {
    daily: [],
    forecast: null,
    weekly: [],
    delivered: 0,
    total: 0,
    open: 0,
    throughput_per_week: 0,
    median_cycle_seconds: null,
    status_mix: { delivered: 0, closed: 0, open: [] },
  }
}

const lineInsight = withLine({
  tasks: [
    insightTask('261115-f07', 'needs_you', 'gate', '2026-11-13T10:00:00Z', { base_branch: 'develop' }),
    insightTask('261115-a03', 'needs_you', 'plan', '2026-11-14T09:00:00Z'),
    insightTask('261115-c11', 'building', 'build', '2026-11-11T09:00:00Z'),
    insightTask('261115-b02', 'review', 'review', '2026-11-12T09:00:00Z', {
      pull_request_opened_at: ['2026-11-17T10:00:00Z'],
    }),
    insightTask('261115-e05', 'queued', 'intake', '2026-11-17T09:00:00Z'),
    insightTask('261115-d09', 'blocked', 'intake', '2026-11-16T09:00:00Z'),
    insightTask('261115-a01', 'merged', 'crate', '2026-11-10T09:00:00Z', {
      pull_request_opened_at: ['2026-11-11T10:00:00Z'],
      review_rounds: 1,
      merged_at: '2026-11-13T09:00:00Z',
    }),
    insightTask('261115-g04', 'closed', 'aside', '2026-11-15T09:00:00Z', { closed_at: '2026-11-16T10:00:00Z' }),
  ],
  branches: ['main', 'develop'],
  whereabouts: [
    { key: 'not_started', branch: null, task_ids: ['261115-e05', '261115-d09'] },
    {
      key: 'task_branch',
      branch: null,
      task_ids: ['261115-f07', '261115-a03', '261115-c11', '261115-b02'],
    },
    { key: 'merged', branch: 'main', task_ids: ['261115-a01'] },
  ],
  progress: { ...emptyProgress(), delivered: 1, total: 7, open: 6 },
  first_review: { approved: 1, reviewed: 1 },
  forecast_days_before_target: null,
  span: { start: '2026-11-10T09:00:00Z', end: lineNow },
})

// A plain insight view for a crate whose test does not look at the line:
// each member at the place its state suggests.
function plainInsight(crate: CrateDetail): CrateInsight {
  const place = (task: CrateTask): [CratePhase, CrateStation] =>
    task.state === 'merged'
      ? ['merged', 'crate']
      : task.state === 'closed'
        ? ['closed', 'aside']
        : task.state === 'awaiting_human'
          ? ['needs_you', 'gate']
          : task.state === 'running'
            ? ['building', 'build']
            : ['queued', 'intake']
  const start = '2026-11-01T09:00:00Z'
  return withLine({
    tasks: crate.tasks.map((task) => insightTask(task.id, ...place(task), start)),
    branches: crate.tasks.length ? ['main'] : [],
    whereabouts: [],
    progress: emptyProgress(),
    first_review: { approved: 0, reviewed: 0 },
    forecast_days_before_target: null,
    span: { start: crate.tasks.length ? start : lineNow, end: lineNow },
  })
}

// A crate whose members depend on each other, as internal/crateinsight
// serves the dependency values (component-crates invariant 38): a chain of
// three members with the first merged (price index, then basket price, then
// basket total), a dependency outside the crate, a member that closed
// without merging, and a sibling that waits on the same member. Every
// waiting flag, depth, and reverse list is the server's.
const deps = {
  index: '261120-a01',
  price: '261120-b02',
  total: '261120-c03',
  history: '261120-d04',
  coupon: '261120-e05',
  tax: '261120-f06',
  exporter: '261120-x07',
  keys: '261101-out1',
  legacy: '261101-out2',
}

const depsCrate: CrateDetail = {
  ...crateRow({
    id: 'crate-deps',
    name: 'Checkout rebuild',
    open_task_count: 4,
    merged_task_count: 2,
    total_task_count: 7,
  }),
  reply_link: null,
  requirements: [],
  undeclared_requirements: [],
  tasks: [
    member(deps.price, 'Price the basket', 'running', 'Agent building (served)'),
    member(deps.total, 'Show the basket total', 'running', 'Agent reviewing (served)'),
    member(deps.history, 'Export the order history', 'running', 'Agent reviewing (served)'),
    {
      ...member(deps.coupon, 'Apply the coupon rules', 'queued', 'Blocked by another task (served)'),
      next_action: {
        label: 'Blocked by another task (served)',
        actor: 'dependency',
        kind: 'blocked',
        judgment: false,
        summary: 'Blocked',
        deadline: null,
      },
    },
    member(deps.index, 'Add the price index', 'merged', 'Merged'),
    member(deps.tax, 'Load the tax tables', 'merged', 'Merged'),
    member(deps.exporter, 'Try the old exporter', 'closed', 'Closed'),
  ],
}

function dependency(
  id: string,
  title: string,
  state: CrateInsightDependency['state'],
  member: boolean,
  waiting: boolean,
): CrateInsightDependency {
  return { id, title, state, member, waiting }
}

const depsInsight = withLine({
  tasks: [
    insightTask(deps.price, 'building', 'build', '2026-11-12T09:00:00Z', {
      depends_on: [
        dependency(deps.legacy, 'Retire the v1 API', 'closed', false, true),
        dependency(deps.index, 'Add the price index', 'merged', true, false),
      ],
      waited_on_by: [deps.total, deps.coupon],
    }),
    insightTask(deps.total, 'review', 'review', '2026-11-13T09:00:00Z', {
      pull_request_opened_at: ['2026-11-17T10:00:00Z'],
      depends_on: [
        dependency(deps.keys, 'Rotate the API keys', 'running', false, true),
        dependency(deps.price, 'Price the basket', 'running', true, true),
      ],
      wait_depth: 1,
    }),
    insightTask(deps.history, 'review', 'review', '2026-11-11T09:00:00Z', {
      pull_request_opened_at: ['2026-11-17T12:00:00Z'],
      depends_on: [dependency(deps.exporter, 'Try the old exporter', 'closed', true, true)],
      wait_depth: 1,
    }),
    // Created after the price index merged, so that merge is no mark on
    // its line.
    insightTask(deps.coupon, 'blocked', 'build', '2026-11-15T09:00:00Z', {
      depends_on: [
        dependency(deps.index, 'Add the price index', 'merged', true, false),
        dependency(deps.price, 'Price the basket', 'running', true, true),
      ],
      wait_depth: 1,
    }),
    // Merged before the tax tables it names, so that later merge is no mark
    // on its line.
    insightTask(deps.index, 'merged', 'crate', '2026-11-10T09:00:00Z', {
      merged_at: '2026-11-14T09:00:00Z',
      review_rounds: 1,
      depends_on: [dependency(deps.tax, 'Load the tax tables', 'merged', true, false)],
    }),
    insightTask(deps.tax, 'merged', 'crate', '2026-11-10T12:00:00Z', {
      merged_at: '2026-11-16T09:00:00Z',
      review_rounds: 1,
    }),
    insightTask(deps.exporter, 'closed', 'aside', '2026-11-11T12:00:00Z', {
      closed_at: '2026-11-13T09:00:00Z',
      waited_on_by: [deps.history],
    }),
  ],
  branches: ['main'],
  whereabouts: [
    { key: 'task_branch', branch: null, task_ids: [deps.price, deps.total, deps.history, deps.coupon] },
    { key: 'merged', branch: 'main', task_ids: [deps.index, deps.tax] },
  ],
  progress: { ...emptyProgress(), delivered: 2, total: 6, open: 4 },
  first_review: { approved: 2, reviewed: 2 },
  forecast_days_before_target: null,
  span: { start: '2026-11-10T09:00:00Z', end: lineNow },
  files: { build: [[deps.price, deps.coupon]] },
})

type Role = 'viewer' | 'maintainer' | 'operator'

const memberNextAction = {
  label: 'Agent working',
  actor: 'agent',
  kind: 'working',
  judgment: false,
  summary: 'The agent is working.',
  deadline: null,
}

// The stored briefing as internal/httpapi/crate_briefing.go writes it. The
// page shows none of `model`, `generated_at`, or `generated_by`. It is
// generated as the fixture is built, so an opening finds it fresh and
// requests none (DEC-231 rule 3).
function storedBriefing(overrides: Partial<CrateBriefing> = {}): CrateBriefing {
  return {
    headline: 'Two tasks wait on a person before the crate can ship.',
    account: 'One task merged this week. Review moves slowly, and the ranking change waits on a merge approval.',
    look_first: [],
    model: 'served-model-name',
    generated_at: new Date().toISOString(),
    generated_by: 'usr_operator',
    current: true,
    ...overrides,
  }
}

// The headline the fake list serves for a row that states no briefing.
const listHeadline = 'The crate moves as planned.'

// What the fake server answers to one briefing POST, when a spec sets it.
type BriefingReply = { status: number; json?: unknown; body?: string; contentType?: string }

// `insights` replaces the served insight view of the crates it names. A spec
// may change it between page loads: the fake server reads it per request.
// `briefings` holds the stored briefing of the crates it names, null for none.
// A crate it leaves out has a current briefing with no task to look at first,
// generated as the fake server starts, so opening its page requests none.
// The fake server reads and writes the object per request, so a spec can
// change it while the page is open. `briefingPost` answers a POST in place of
// the default, which stores a new current briefing generated at the POST.
// `openList` replaces the served open crates list; without it the fake server
// serves `openCrates`. `closedList` does the same for the closed list and
// `closedCrates`. A served row that states no `briefing` carries one
// generated as the list is read. `autoCrateBranch` is the served workspace
// configuration's auto_crate_branch, left out when undefined. The
// configuration read waits for `configHold` and answers 500 while
// `configFail` is set; both are read per request.
async function serveCrates(
  page: Page,
  options: {
    role?: Role
    insight?: 'fail'
    // The insight read answers only once this settles.
    insightHold?: Promise<void>
    insights?: Record<string, CrateInsight>
    // Set to serve GET /v1/crates one page at a time with its count header. Each
    // request adds its state, limit, and offset.
    listPages?: string[]
    openList?: Crate[]
    closedList?: Crate[]
    briefings?: Record<string, CrateBriefing | null>
    briefingPost?: (crateId: string, count: number) => Promise<BriefingReply | undefined> | BriefingReply | undefined
    activity?: Record<string, CrateActivityEvent[]>
    independentTasks?: typeof uncratedTasks
    independentTotal?: number
    independentError?: boolean
    // The workspace change stream answers with one activity frame once this
    // settles; without it the stream read gets the catch-all answer.
    changes?: Promise<void>
    autoCrateBranch?: boolean
    configHold?: Promise<void>
    configFail?: boolean
  } = {},
) {
  const role = options.role ?? 'operator'
  const briefings = options.briefings ?? {}
  const freshBriefing = storedBriefing()
  const briefingGets: string[] = []
  const briefingPosts: string[] = []
  const details: Record<string, CrateDetail> = {
    [billing.id]: structuredClone(billing),
    [shipped.id]: structuredClone(shipped),
    [consolidated.id]: structuredClone(consolidated),
    [closed.id]: structuredClone(closed),
    [undated.id]: structuredClone(undated),
    [closedUndated.id]: structuredClone(closedUndated),
    [lineCrate.id]: structuredClone(lineCrate),
    [emptyCrate.id]: structuredClone(emptyCrate),
    [depsCrate.id]: structuredClone(depsCrate),
  }
  const insightRequests: string[] = []
  const listRequests: string[] = []
  // The reads the Board's task order comes from.
  const boardReads: string[] = []
  const created: Record<string, unknown>[] = []
  const crateCreates: Record<string, unknown>[] = []
  const patched: Record<string, unknown>[] = []
  const independentReads: string[] = []
  const configReads: string[] = []
  await page.addInitScript(() => {
    localStorage.setItem('conveyor-workspace', 'demo')
  })
  await page.route('**/v1/**', async (route: Route) => {
    const request = route.request()
    const url = new URL(request.url())
    const path = url.pathname
    const method = request.method()
    if (path === '/v1/workspaces/demo/changes' && options.changes) {
      await options.changes
      return route.fulfill({ contentType: 'text/event-stream', body: 'event: activity\ndata: {}\n\n' })
    }
    if (path === '/v1/workspaces')
      return route.fulfill({ json: [{ id: 'demo', name: 'Demo', config_version: 1, created_at: createdAt }] })
    if (isBoardLanePath(path)) boardReads.push(`${path}${url.search}`)
    if (path === '/v1/me') return route.fulfill({ json: callerIdentity({ id: `usr_${role}`, role }, request) })
    if (path === '/v1/workspace')
      return route.fulfill({
        json: {
          workspace: 'demo',
          database: 'postgres',
          max_bounces: 2,
          default_plan_state: 'needed',
          repos: [{ name: 'conveyor', base: 'main' }],
        },
      })
    if (path === '/v1/workspace/config' && method === 'GET') {
      configReads.push(path)
      await options.configHold
      if (options.configFail) return route.fulfill({ status: 500, json: { error: 'internal error' } })
      const setting = options.autoCrateBranch === undefined ? {} : { auto_crate_branch: options.autoCrateBranch }
      return route.fulfill({ json: { document: { workspace: 'demo', repos: [], ...setting }, version: 1 } })
    }
    if (path === '/v1/crates' && method === 'GET') {
      const state = url.searchParams.get('state') ?? 'open'
      listRequests.push(state)
      let rows: Crate[] = state === 'closed' ? (options.closedList ?? closedCrates) : (options.openList ?? openCrates)
      const total = rows.length
      if (options.listPages) {
        const [limit, offset] = ['limit', 'offset'].map((name) => Number(url.searchParams.get(name)))
        options.listPages.push(`${state} ${limit} ${offset}`)
        rows = rows.slice(offset, offset + limit)
      }
      // A row that states no briefing carries one generated as the list is
      // read, so the list asks for none (component-crates invariant 35).
      return route.fulfill({
        headers: options.listPages ? { 'X-Conveyor-Total': String(total) } : {},
        json: rows.map(
          (row): CrateListRow => ({
            briefing: { headline: listHeadline, generated_at: new Date().toISOString() },
            ...row,
          }),
        ),
      })
    }
    if (path === '/v1/crates' && method === 'POST') {
      const body = (request.postDataJSON() ?? {}) as Record<string, unknown>
      crateCreates.push(body)
      const createdCrate = crateRow({
        id: 'crate-created',
        name: typeof body.name === 'string' ? body.name : 'Created',
        branch: typeof body.branch === 'string' ? body.branch : null,
      })
      details[createdCrate.id] = {
        ...createdCrate,
        reply_link: null,
        requirements: [],
        undeclared_requirements: [],
        tasks: [],
      }
      return route.fulfill({ status: 201, json: createdCrate })
    }
    const activity = path.match(/^\/v1\/crates\/([^/]+)\/activity$/)
    if (activity) {
      const events = options.activity?.[activity[1]] ?? (activity[1] === billing.id ? billingActivity : [])
      return route.fulfill({ json: { events } })
    }
    const insight = path.match(/^\/v1\/crates\/([^/]+)\/insight$/)
    if (insight) {
      const id = decodeURIComponent(insight[1])
      insightRequests.push(id)
      const crate = details[id]
      if (!crate) return route.fulfill({ status: 404, json: { error: 'crate_not_found', crate_id: id } })
      if (options.insight === 'fail') return route.fulfill({ status: 500, json: { error: 'internal error' } })
      await options.insightHold
      const served =
        options.insights?.[id] ??
        (id === lineCrate.id ? lineInsight : id === depsCrate.id ? depsInsight : plainInsight(crate))
      return route.fulfill({ json: served })
    }
    // The briefing routes of component-crates, Public surfaces.
    const briefing = path.match(/^\/v1\/crates\/([^/]+)\/briefing$/)
    if (briefing) {
      const id = decodeURIComponent(briefing[1])
      // `briefingPost` answers first, so it can answer for a crate that only
      // a list serves.
      let posted = false
      if (method === 'POST') {
        briefingPosts.push(id)
        posted = true
        const reply = await options.briefingPost?.(id, briefingPosts.length)
        if (reply) return route.fulfill(reply)
      }
      const crate = details[id]
      if (!crate) return route.fulfill({ status: 404, json: { error: 'crate_not_found', crate_id: id } })
      const view = (): CrateBriefingView => ({
        briefing: id in briefings ? briefings[id] : freshBriefing,
        fingerprint: 'fingerprint-live',
        can_generate: role !== 'viewer',
      })
      if (posted) {
        if (crate.tasks.length === 0)
          return route.fulfill({ status: 409, json: { error: 'crate_empty', crate_id: id, message: 'Empty.' } })
        briefings[id] = storedBriefing({ headline: 'A new briefing came back from the server.' })
        return route.fulfill({ json: view() })
      }
      briefingGets.push(id)
      return route.fulfill({ json: view() })
    }
    const one = path.match(/^\/v1\/crates\/([^/]+)$/)
    if (one) {
      const crate = details[decodeURIComponent(one[1])]
      if (!crate) return route.fulfill({ status: 404, json: { error: 'crate not found' } })
      if (method === 'PATCH') {
        const body = request.postDataJSON() as Partial<CrateDetail>
        patched.push(body as Record<string, unknown>)
        Object.assign(crate, body)
        return route.fulfill({ json: crate })
      }
      return route.fulfill({ json: crate })
    }
    if (path === '/v1/requirements')
      return route.fulfill({
        json: [
          ['req-billing', 'Customers pay by invoice'],
          ['req-refunds', 'Operators issue refunds'],
          ['req-other', 'Operators see a weekly digest'],
        ].map(([id, title]) => ({
          requirement: { id, title, current_version: 1 },
          current_version: { requirement_id: id, version: 1, confirmed: true },
          pending_versions: [],
          serving_blueprints: [],
          planning_sessions: [],
          artifacts: [],
        })),
      })
    if (path === '/v1/tasks' && method === 'GET') {
      if (url.searchParams.get('no_crate') === 'true') {
        independentReads.push(url.search)
        if (options.independentError) return route.fulfill({ status: 500, json: { error: 'internal error' } })
        const items = options.independentTasks ?? uncratedTasks
        return route.fulfill({
          json: items,
          headers: { 'X-Conveyor-Total': String(options.independentTotal ?? items.length) },
        })
      }
    }
    if (path === '/v1/tasks' && method === 'POST') {
      // The intake form posts multipart data with the task as a JSON part.
      const task = (request.postData() ?? '').match(/name="task"\r\n\r\n(.*)\r\n/)
      created.push(JSON.parse(task?.[1] ?? '{}') as Record<string, unknown>)
      return route.fulfill({
        status: 201,
        json: {
          id: '261119-created',
          workspace: 'demo',
          title: 'Generated title',
          body: '',
          repo: 'conveyor',
          state: 'queued',
          created_at: createdAt,
        },
      })
    }
    // Task detail for any member task, read with the title and crate of the
    // crate that holds it. A task no crate holds reads as Billing v2's first
    // task, except the task outside every crate.
    const taskRead = path.match(/^\/v1\/tasks\/([^/]+)\/(activity|next-action)$/)
    if (taskRead && method === 'GET') {
      const id = decodeURIComponent(taskRead[1])
      if (taskRead[2] === 'next-action')
        return route.fulfill({ json: { ...memberNextAction, choices: [], details: {} } })
      const owner = Object.values(details).find((crate) => crate.tasks.some((task) => task.id === id))
      const outside = id === outsideTask.id
      const holder = outside ? undefined : (owner ?? billing)
      return route.fulfill({
        json: {
          task: {
            id,
            workspace: 'demo',
            title: outside
              ? outsideTask.title
              : (owner?.tasks.find((task) => task.id === id)?.title ?? 'Send invoices by email'),
            body: 'Send each invoice by email.',
            repo: 'conveyor',
            state: 'running',
            branch: `conveyor/task-${id}`,
            created_at: createdAt,
            crate: holder ? { id: holder.id, name: holder.name } : undefined,
          },
          jobs: [],
          events: [],
          interventions: [],
          work_orders: [],
          reviews: [],
          latest_stage: 'implement',
          next_action: memberNextAction,
          checkout_available: false,
          checkout_guidance: '',
          needs_attention: false,
        },
      })
    }
    return route.fulfill({ json: [] })
  })
  return {
    listRequests,
    created,
    crateCreates,
    patched,
    independentReads,
    configReads,
    insightRequests,
    briefingGets,
    briefingPosts,
    boardReads,
  }
}

// No horizontal page scroll: neither the document nor any scroll container
// under `root` is wider than the viewport.
async function expectNoHorizontalScroll(page: Page, root = 'body') {
  const overflow = await page.evaluate((root) => {
    const width = document.documentElement.clientWidth
    const wide: string[] = []
    if (document.documentElement.scrollWidth > width) wide.push('document')
    for (const element of Array.from(document.querySelectorAll<HTMLElement>(`${root} *`))) {
      const style = getComputedStyle(element)
      if (!/(auto|scroll)/.test(style.overflowX)) continue
      // A deliberately scrolling strip, such as a segmented control, is fine.
      // So is the branch map, which scrolls sideways inside its card below
      // 680 px (req-crate-insights REQ-2).
      if (element.closest('fieldset, [data-branch-map-scroll]')) continue
      if (element.scrollWidth > element.clientWidth + 1 && element.clientWidth >= width - 32)
        wide.push(`${element.tagName.toLowerCase()}.${element.className} ${element.scrollWidth}>${element.clientWidth}`)
    }
    return wide
  }, root)
  expect(overflow).toEqual([])
}

test('primary navigation opens the crates list directly after Tasks', async ({ page }) => {
  await serveCrates(page)
  await page.goto('/w/demo/inbox')
  const nav = page.getByRole('navigation', { name: 'Primary' })
  // evaluateAll reads once without waiting; every entry renders in one commit.
  await expect(nav.getByRole('link', { name: 'Crates', exact: true })).toBeVisible()
  const labels = await nav
    .locator('a')
    .evaluateAll((links) => links.map((link) => link.textContent?.replace(/\d+$/, '').trim()))
  expect(labels.slice(0, 2)).toEqual(['Tasks', 'Crates'])
  await nav.getByRole('link', { name: 'Crates', exact: true }).click()
  await expect(page).toHaveURL(/\/w\/demo\/crates$/)
  await expect(page.getByRole('heading', { name: 'Crates', exact: true })).toBeVisible()
  await expect(nav.getByRole('link', { name: 'Crates', exact: true })).toHaveAttribute('aria-current', 'page')
})

// AC-5.1: the order the server returns, each open crate's name, target date,
// and completion pie with no count text; closed crates only on request.
test('crates list keeps the served order and shows closed crates only on request', async ({ page }) => {
  // 201 open crates fill one page of 200 and one more row (DEC-197 rule 5).
  const more = Array.from({ length: 198 }, (_, n) => crateRow({ id: `crate-more-${n}`, name: `More ${n}` }))
  const listPages: string[] = []
  const { independentReads, crateCreates } = await serveCrates(page, {
    independentTotal: 150,
    openList: [...openCrates, ...more],
    listPages,
  })
  await page.goto('/w/demo/crates')

  const open = page.getByRole('list', { name: 'Open crates' })
  await expect(open.locator('[data-crate-name]')).toHaveText([
    'Zeta rollout',
    'Billing v2',
    'Alpha cleanup',
    ...more.map((crate) => crate.name),
  ])
  const row = open.locator('[data-crate-row="crate-billing"]')
  await expect(row.getByRole('img', { name: '60% done · 3 of 5 merged', exact: true })).toBeVisible()
  await expect(row.locator('[data-count]')).toHaveCount(0)
  await expect(row).not.toContainText(countText, { useInnerText: true })
  await expect(row.locator('[data-target-date]:visible')).toHaveCount(1)
  await expect(row.getByText('12 days left').first()).toBeAttached()
  await expect(open.locator('[data-crate-row="crate-alpha"]').getByText('No target date').first()).toBeAttached()
  await expect(page.getByText('Spring migration')).toHaveCount(0)
  expect(listPages).toEqual(['open 200 0', 'open 200 200'])

  await page.getByRole('group', { name: 'Crate state' }).getByRole('button', { name: 'Independent' }).click()
  await expect(page).toHaveURL(/show=independent/)
  expect(independentReads.some((search) => search.includes('no_crate=true'))).toBe(true)
  const independent = page.getByRole('list', { name: 'Independent tasks' })
  await expect(independent.getByRole('link', { name: /Fix the login timeout/ })).toHaveAttribute(
    'href',
    '/w/demo/tasks/261201-indie1',
  )
  await expect(independent.getByRole('link', { name: /Tidy the settings copy/ })).toHaveAttribute(
    'href',
    '/w/demo/tasks/261201-indie2',
  )
  await expect(independent).toContainText('Queued')
  await expect(independent).toContainText('Running')
  await expect(independent).toContainText('conveyor/task-261201-indie1')
  await expect(page.getByText('Soonest target date first')).toHaveCount(0)
  await expect(page.getByText('Only the newest 100 show.')).toBeVisible()
  expect(listPages).toEqual(['open 200 0', 'open 200 200'])

  await page.getByRole('group', { name: 'Crate state' }).getByRole('button', { name: 'Closed' }).click()
  await expect(page).toHaveURL(/show=closed/)
  const closedList = page.getByRole('list', { name: 'Closed crates' })
  await expect(closedList.locator('[data-crate-name]')).toHaveText(['Spring migration'])
  expect(listPages).toEqual(['open 200 0', 'open 200 200', 'closed 200 0'])

  await closedList.getByRole('link').first().click()
  await expect(page).toHaveURL(/\/w\/demo\/crates\/crate-closed$/)

  await page.goto('/w/demo/crates')
  await page.getByRole('button', { name: 'New crate' }).click()
  const create = page.getByRole('dialog', { name: 'New crate' })
  await create.getByRole('textbox', { name: 'Crate name' }).fill('Wave')
  await create.getByRole('textbox', { name: 'Branch' }).fill('release')
  await create.getByRole('button', { name: 'Create crate' }).click()
  await expect.poll(() => crateCreates.length).toBe(1)
  expect(crateCreates[0].branch).toBe('release')

  // The file and blueprint readers, through the module the pages import. One
  // file has two owners, which the first page separates, and the server without
  // a count sends its whole list at once.
  const files = Array.from({ length: 201 }, (_, n) => ({
    id: `file-${Math.min(n, 199)}`,
    role: 'task_context',
    task_id: n === 200 ? 'task-b' : 'task-a',
  }))
  const blueprints = Array.from({ length: 201 }, (_, n) => ({ task: { id: `anchor-${n}` } }))
  const reads: string[] = []
  let counted = true
  await page.route(/\/v1\/(artifacts|blueprints)\?/, (route) => {
    const url = new URL(route.request().url())
    reads.push(`${url.pathname}${url.search}`)
    const rows: unknown[] = url.pathname === '/v1/artifacts' ? files : blueprints
    if (!counted) return route.fulfill({ json: rows })
    const [limit, offset] = ['limit', 'offset'].map((name) => Number(url.searchParams.get(name)))
    return route.fulfill({
      headers: { 'X-Conveyor-Total': String(rows.length) },
      json: rows.slice(offset, offset + limit),
    })
  })
  const readAll = () =>
    page.evaluate(async (path) => {
      const api = await import(/* @vite-ignore */ path)
      return [await api.fetchArtifacts('demo'), await api.fetchBlueprints('demo')]
    }, '/src/lib/api.ts')
  expect(await readAll()).toEqual([files, blueprints])
  expect(reads).toEqual(
    ['artifacts', 'blueprints'].flatMap((list) =>
      [0, 200].map((offset) => `/v1/${list}?workspace_id=demo&limit=200&offset=${offset}`),
    ),
  )
  counted = false
  reads.length = 0
  expect(await readAll()).toEqual([files, blueprints])
  expect(reads).toHaveLength(2)
})

test('Independent tab shows a failed read with retry and an empty list, and refreshes on a workspace change', async ({
  page,
}) => {
  const change = Promise.withResolvers<void>()
  const options = {
    independentError: true,
    independentTasks: [] as typeof uncratedTasks,
    changes: change.promise,
  }
  await serveCrates(page, options)
  await page.goto('/w/demo/crates?show=independent')
  await expect(page.getByRole('heading', { name: 'Independent tasks did not load' })).toBeVisible()
  options.independentError = false
  await page.getByRole('button', { name: 'Try again' }).click()
  await expect(page.getByRole('heading', { name: 'No independent tasks' })).toBeVisible()
  // A task leaves its crate: the next workspace change refreshes the view.
  options.independentTasks = uncratedTasks
  change.resolve()
  const independent = page.getByRole('list', { name: 'Independent tasks' })
  await expect(independent.getByRole('link', { name: /Fix the login timeout/ })).toBeVisible()
})

// Screenshots for the pull request: set CONVEYOR_SCREENSHOT_DIR to a
// directory outside the checkout. The Independent view, the crate header
// with a branch, the crate form with the Branch field, and the New crate
// form with auto_crate_branch on in its Auto, Override, and Cleared modes, at
// 375 px and at a desktop width (req-crates AC-7.4, AC-7.7, AC-9.2).
test('crates branch and Independent screenshots', async ({ page }, testInfo) => {
  test.skip(!process.env.CONVEYOR_SCREENSHOT_DIR, 'CONVEYOR_SCREENSHOT_DIR is not set')
  await serveCrates(page, { independentTotal: 150, autoCrateBranch: true })
  for (const width of [375, 1280]) {
    await page.setViewportSize({ width, height: 900 })
    await page.goto('/w/demo/crates?show=independent')
    await expect(page.getByRole('list', { name: 'Independent tasks' })).toBeVisible()
    await shootSweep(page, testInfo, `crates-independent-${width}.png`)
    await page.goto('/w/demo/crates/crate-billing')
    await expect(page.locator('[data-crate-branch]')).toHaveText('release')
    // The header capture shows the drawn line and its foot.
    await expect(page.locator('[data-station-sign="build"]')).toBeVisible()
    await shootSweep(page, testInfo, `crate-header-branch-${width}.png`)
    await page.getByRole('button', { name: 'Crate actions' }).click()
    await page.getByRole('menuitem', { name: 'Edit crate' }).click()
    await expect(
      page.getByRole('dialog', { name: 'Edit crate' }).getByRole('textbox', { name: 'Branch' }),
    ).toBeVisible()
    await shootSweep(page, testInfo, `crate-form-branch-${width}.png`)
    await page.goto('/w/demo/crates/crate-consolidated')
    await expect(page.locator('[data-shipped-statement]')).toBeVisible()
    await shootSweep(page, testInfo, `crate-consolidated-${width}.png`)
    await page.goto('/w/demo/crates')
    await page.getByRole('button', { name: 'New crate' }).click()
    const create = page.getByRole('dialog', { name: 'New crate' })
    // The dialog and its scrim fade in; each capture waits for the end. A
    // cancelled transition counts as ended.
    const settled = () =>
      create.evaluate((dialog) =>
        Promise.all(
          (dialog.parentElement ?? dialog)
            .getAnimations({ subtree: true })
            .filter((animation) => animation.effect?.getTiming().iterations !== Infinity)
            .map((animation) => animation.finished.catch(() => undefined)),
        ),
      )
    await create.getByRole('textbox', { name: 'Crate name' }).fill('Billing v2')
    await expect(create.getByRole('textbox', { name: 'Branch' })).toHaveValue('crate/billing-v2')
    await settled()
    await shootSweep(page, testInfo, `crate-new-auto-${width}.png`)
    await create.getByRole('textbox', { name: 'Branch' }).fill('release/custom')
    await settled()
    await shootSweep(page, testInfo, `crate-new-override-${width}.png`)
    await create.getByRole('button', { name: 'Clear', exact: true }).click()
    await expect(create.getByRole('textbox', { name: 'Branch' })).toHaveValue('')
    await settled()
    await shootSweep(page, testInfo, `crate-new-cleared-${width}.png`)
  }
})

// req-crates AC-7.6, AC-7.7; component-crates invariant 43: with
// auto_crate_branch on, the New crate dialog previews the generated branch
// from the name and omits branch, sends an override as typed and trimmed,
// and sends null after a clear. A pending, failed, or off configuration keeps
// the plain optional field and never sends null, and the edit form is
// unchanged. The slug table is the server's in internal/store/crates_test.go,
// less the collision suffix and ID fallback cases.
test('the New crate dialog previews, overrides, and clears the generated crate branch', async ({ page }) => {
  test.setTimeout(120_000)
  const options: NonNullable<Parameters<typeof serveCrates>[1]> = { autoCrateBranch: true }
  const { crateCreates, patched, configReads } = await serveCrates(page, options)
  const dialog = page.getByRole('dialog', { name: 'New crate' })
  const nameBox = dialog.getByRole('textbox', { name: 'Crate name' })
  const branchBox = dialog.getByRole('textbox', { name: 'Branch' })
  const hint = dialog.locator('[data-branch-hint]')
  const clear = dialog.getByRole('button', { name: 'Clear', exact: true })
  const restore = dialog.getByRole('button', { name: 'Use generated branch' })
  const optional = 'Optional. Member task pull requests target this branch instead of the repository base branch.'
  const hints = {
    auto: 'The server chooses the final branch. You can change or clear it.',
    override: 'Member task pull requests target this branch instead of the repository base branch.',
    cleared: 'Member task pull requests target the repository base branch.',
    pending: `${optional} Workspace configuration is not available yet.`,
    failed: `${optional} Workspace configuration is unavailable.`,
    off: optional,
  }
  const open = async () => {
    await page.goto('/w/demo/crates')
    await page.getByRole('button', { name: 'New crate' }).click()
    await expect(dialog).toBeVisible()
  }
  // Submits and returns the request body, or confirms that no request left.
  const submit = async () => {
    const before = crateCreates.length
    await dialog.getByRole('button', { name: 'Create crate' }).click()
    await expect.poll(() => crateCreates.length).toBe(before + 1)
    return crateCreates[before]
  }
  const refused = async () => {
    const before = crateCreates.length
    await nameBox.fill('')
    await expect(dialog.getByRole('button', { name: 'Create crate' })).toBeDisabled()
    await nameBox.press('Enter')
    expect(crateCreates.length).toBe(before)
  }

  // Auto: the live preview follows the name.
  await open()
  await expect(hint).toHaveText(hints.auto)
  await expect(branchBox).toHaveValue('')
  await expect(branchBox).toHaveAttribute('placeholder', 'crate/<auto>')
  await expect(restore).toBeDisabled()
  for (const [name, branch] of [
    ['Billing v2', 'crate/billing-v2'],
    ['Spring release', 'crate/spring-release'],
    ['  Spring release  ', 'crate/spring-release'],
    ['Billing V2 Q3', 'crate/billing-v2-q3'],
    ['Billing -- v2!!! (Q3)', 'crate/billing-v2-q3'],
    ['--[Wave]--', 'crate/wave'],
    ['feature/wave.2', 'crate/feature-wave-2'],
    ['snake_case_name', 'crate/snake-case-name'],
    ['Café Ünïon', 'crate/caf-n-on'],
    ['a'.repeat(60), `crate/${'a'.repeat(60)}`],
    ['ab'.repeat(40), `crate/${'ab'.repeat(30)}`],
    [`${'a'.repeat(59)} bcd`, `crate/${'a'.repeat(59)}`],
    ['', ''],
    ['   ', ''],
    ['!!! ???', ''],
    ['日本語', ''],
  ]) {
    await nameBox.fill(name)
    await expect(branchBox, name).toHaveValue(branch)
    await expect(hint).toHaveText(hints.auto)
  }
  await nameBox.fill('Billing v2')
  await refused()
  await expect(hint).toHaveText(hints.auto)
  await nameBox.fill('Billing v2')
  await expect(branchBox).toHaveValue('crate/billing-v2')
  const auto = await submit()
  expect(auto.name).toBe('Billing v2')
  expect(Object.hasOwn(auto, 'branch')).toBe(false)

  // Override: typed text stays when the name changes, and a refused submit
  // keeps it. Restore-auto returns to the preview of the current name.
  await open()
  await nameBox.fill('Billing v2')
  await branchBox.fill('  release/custom  ')
  await expect(hint).toHaveText(hints.override)
  await nameBox.fill('Billing v3')
  await expect(branchBox).toHaveValue('  release/custom  ')
  await refused()
  await expect(branchBox).toHaveValue('  release/custom  ')
  await nameBox.fill('Billing v3')
  await restore.click()
  await expect(branchBox).toHaveValue('crate/billing-v3')
  await expect(hint).toHaveText(hints.auto)
  await branchBox.fill('release/custom')
  expect((await submit()).branch).toBe('release/custom')

  // Cleared: Clear from Auto and from Override, and an emptied field, send
  // null. Name edits and a refused submit keep the field empty.
  for (const clearFrom of ['auto', 'override', 'emptied']) {
    await open()
    await nameBox.fill('Billing v2')
    if (clearFrom === 'override') await branchBox.fill('release/custom')
    if (clearFrom === 'emptied') await branchBox.fill('')
    else await clear.click()
    await expect(branchBox, clearFrom).toHaveValue('')
    await expect(hint).toHaveText(hints.cleared)
    await expect(clear).toBeDisabled()
    await expect(restore).toBeEnabled()
    await nameBox.fill('Billing v4')
    await expect(branchBox).toHaveValue('')
    await refused()
    await nameBox.fill('Billing v4')
    await expect(hint).toHaveText(hints.cleared)
    expect((await submit()).branch, clearFrom).toBeNull()
  }
  await open()
  await nameBox.fill('Billing v2')
  await clear.click()
  await restore.click()
  await expect(branchBox).toHaveValue('crate/billing-v2')
  expect(Object.hasOwn(await submit(), 'branch')).toBe(false)

  // A closed dialog opens again in Auto with no name.
  await open()
  await nameBox.fill('Billing v2')
  await branchBox.fill('release/custom')
  await dialog.getByRole('button', { name: 'Cancel' }).click()
  await page.getByRole('button', { name: 'New crate' }).click()
  await expect(nameBox).toHaveValue('')
  await expect(branchBox).toHaveValue('')
  await expect(hint).toHaveText(hints.auto)

  // A late configuration: Name-only intent becomes Auto, typed text becomes
  // Override, an emptied field becomes Cleared, and off keeps the text.
  for (const { intent, on, value, mode } of [
    { intent: 'name', on: true, value: 'crate/billing-v2', mode: 'auto' },
    { intent: 'text', on: true, value: 'release/x', mode: 'override' },
    { intent: 'empty', on: true, value: '', mode: 'cleared' },
    { intent: 'text', on: false, value: 'release/x', mode: 'off' },
  ] as const) {
    const hold = Promise.withResolvers<void>()
    options.configHold = hold.promise
    options.autoCrateBranch = on
    await open()
    await expect(hint).toHaveText(hints.pending)
    await expect(clear).toHaveCount(0)
    await expect(restore).toHaveCount(0)
    await nameBox.fill('Billing v2')
    await expect(branchBox).toHaveValue('')
    if (intent !== 'name') await branchBox.fill('release/x')
    if (intent === 'empty') await branchBox.fill('')
    hold.resolve()
    await expect(hint, `${intent} ${on}`).toHaveText(hints[mode])
    await expect(branchBox).toHaveValue(value)
  }
  options.configHold = undefined

  // Pending, failed, and off configurations omit an empty branch and send
  // typed text trimmed. None of them sends null or a preview.
  for (const mode of ['pending', 'failed', 'off'] as const) {
    for (const typed of ['', '  release/x  ']) {
      const hold = Promise.withResolvers<void>()
      options.configHold = mode === 'pending' ? hold.promise : undefined
      options.configFail = mode === 'failed'
      options.autoCrateBranch = mode !== 'off'
      await open()
      await nameBox.fill('Billing v2')
      await branchBox.fill(typed)
      await expect(hint, mode).toHaveText(hints[mode])
      await expect(branchBox).toHaveValue(typed)
      await expect(clear).toHaveCount(0)
      await nameBox.fill('Billing v5')
      await expect(branchBox).toHaveValue(typed)
      const body = await submit()
      if (typed) expect(body.branch, mode).toBe('release/x')
      else expect(Object.hasOwn(body, 'branch'), mode).toBe(false)
      hold.resolve()
    }
  }
  options.configFail = false

  // Plan v3: once a read served auto_crate_branch on, a failed background
  // refetch keeps Cleared and Override, so a Clear still sends null and an
  // override its trimmed text. The clock moves past the 60 s staleTime, and a
  // visibility change starts the refetch, which fails with its one retry.
  options.autoCrateBranch = true
  for (const { act, hintText, expected } of [
    { act: 'clear', hintText: hints.cleared, expected: null },
    { act: 'override', hintText: hints.override, expected: 'release/custom' },
  ] as const) {
    options.configFail = false
    await open()
    await nameBox.fill('Billing v2')
    await expect(branchBox).toHaveValue('crate/billing-v2')
    if (act === 'clear') await clear.click()
    else await branchBox.fill('  release/custom  ')
    await expect(hint).toHaveText(hintText)
    const reads = configReads.length
    options.configFail = true
    await page.clock.setFixedTime((await page.evaluate(() => Date.now())) + 120_000)
    await page.evaluate(() => window.dispatchEvent(new Event('visibilitychange')))
    await expect.poll(() => configReads.length, act).toBe(reads + 2)
    // Let the failed result render before the checks.
    await page.evaluate(
      () =>
        new Promise<void>((resolve) => {
          let frames = 5
          const step = () => (--frames ? requestAnimationFrame(step) : resolve())
          requestAnimationFrame(step)
        }),
    )
    await expect(hint, act).toHaveText(hintText)
    expect((await submit()).branch, act).toBe(expected)
  }
  options.configFail = false

  // The edit form reads no configuration and sends branch only when changed.
  const reads = configReads.length
  for (const [value, expected] of [
    ['release', undefined],
    ['', null],
  ] as const) {
    await page.goto('/w/demo/crates/crate-billing')
    await page.getByRole('button', { name: 'Crate actions' }).click()
    await page.getByRole('menuitem', { name: 'Edit crate' }).click()
    const edit = page.getByRole('dialog', { name: 'Edit crate' })
    await expect(edit.getByRole('button', { name: 'Use generated branch' })).toHaveCount(0)
    await expect(edit.locator('[data-branch-hint]')).toHaveText(optional)
    await edit.getByRole('textbox', { name: 'Branch' }).fill(value)
    const before = patched.length
    await edit.getByRole('button', { name: 'Save changes' }).click()
    await expect.poll(() => patched.length).toBe(before + 1)
    if (expected === undefined) expect(Object.hasOwn(patched[before], 'branch')).toBe(false)
    else expect(patched[before].branch).toBeNull()
  }
  expect(configReads.length).toBe(reads)
})

// AC-5.2 to AC-5.5 on one open crate with tasks.
test('crate page shows the header, requirements with the uncovered mark, verbatim next actions, and activity', async ({
  page,
}) => {
  const { patched } = await serveCrates(page)
  await page.goto('/w/demo/crates/crate-billing')

  const hero = page.getByRole('region', { name: 'Crate summary' })
  await expect(hero.getByRole('heading', { level: 1 })).toHaveText('Billing v2')
  await expect(page.locator('[data-crate-branch]')).toHaveText('release')
  await expect(hero.locator('[data-stat="merged"]')).toHaveText('3')
  await expect(hero.locator('[data-stat="total"]')).toHaveText('5')
  await expect(hero.locator('[data-stat="open"]')).toHaveText('2')
  await expect(hero.locator('p').first()).toHaveText(/^3 of 5 merged\s*·\s*,\s*2 open\s*60%$/)
  await expect(hero.getByText('Target date', { exact: true })).toBeVisible()
  await expect(hero.getByText('12 days left')).toBeVisible()
  // The merged share of the served counts.
  await expect(hero.locator('[data-merged-share]')).toHaveText('60%')
  await expect(hero.locator('[data-shipped-statement]')).toHaveCount(0)

  // Declared requirements with their task counts and the uncovered mark, and
  // the undeclared requirement apart (AC-5.4).
  const declared = page.getByRole('list', { name: 'Declared requirements' })
  await expect(declared.locator('[data-requirement="req-billing"]')).toContainText('2 tasks')
  await expect(declared.locator('[data-requirement="req-billing"] [data-uncovered-mark]')).toHaveCount(0)
  await expect(declared.locator('[data-requirement="req-refunds"] [data-uncovered-mark]')).toHaveText('Uncovered')
  await expect(page.getByText('1 declared requirement has no task yet.')).toBeVisible()
  const undeclared = page.getByRole('list', { name: 'Undeclared requirements' })
  await expect(undeclared.locator('[data-requirement]')).toHaveCount(1)
  await expect(undeclared.locator('[data-requirement="req-audit"]')).toContainText('1 task')
  await expect(undeclared.locator('[data-uncovered-mark]')).toHaveCount(0)

  // Member rows print the served label verbatim, the state, the branch, and
  // the pull request, and open the task (AC-5.3).
  const member = page.locator('[data-crate-task="261101-aaaaaa"]')
  await expect(member.locator('[data-next-action-label]')).toHaveText(nextActionVerbatim)
  await expect(member.locator('[data-task-state]')).toHaveAttribute('data-task-state', 'running')
  await expect(member.locator('[data-task-branch]')).toHaveText('conveyor/task-261101-aaaaaa')
  await expect(member.getByRole('link', { name: '#412' })).toHaveAttribute(
    'href',
    'https://github.com/acme/app/pull/412',
  )
  await expect(page.locator('[data-crate-task="261101-bbbbbb"] [data-next-action-label]')).toHaveText('Merged')

  // Activity newest first, with the pull request entry linked (AC-5.5).
  const activity = page.getByRole('region', { name: 'Activity' })
  await expect(activity.locator('[data-activity-kind]')).toHaveCount(4)
  expect(
    await activity
      .locator('[data-activity-kind]')
      .evaluateAll((items) => items.map((item) => item.dataset.activityKind)),
  ).toEqual(['pull_request.opened', 'review.round_completed', 'merge.confirmed', 'task.crate_set'])
  // The served verdict value reads as plain text.
  await expect(activity.locator('[data-activity-kind="review.round_completed"]')).toContainText(
    'Review finished: changes requested',
  )
  await expect(activity.getByRole('link', { name: /Pull request #412 opened/ })).toHaveAttribute(
    'href',
    'https://github.com/acme/app/pull/412',
  )

  // A member row opens the task's detail in the sheet over the crate page
  // (AC-5.8).
  await member.locator('[data-task-row]').click()
  await expect(page).toHaveURL(/\/w\/demo\/crates\/crate-billing\?task=261101-aaaaaa$/)
  await expect(page.getByRole('dialog', { name: 'Task detail' })).toBeVisible()
  await expect(hero).toBeVisible()

  await page.getByRole('button', { name: 'Close panel' }).click()
  await page.getByRole('button', { name: 'Crate actions' }).click()
  await page.getByRole('menuitem', { name: 'Edit crate' }).click()
  const edit = page.getByRole('dialog', { name: 'Edit crate' })
  await expect(edit.getByRole('textbox', { name: 'Branch' })).toHaveValue('release')
  await edit.getByRole('textbox', { name: 'Branch' }).fill('')
  await edit.getByRole('button', { name: 'Save changes' }).click()
  await expect.poll(() => patched.length).toBe(1)
  expect(patched[0].branch).toBeNull()

  await page.goto('/w/demo/crates/crate-alpha')
  await expect(page.locator('[data-crate-title]')).toHaveText('Alpha cleanup')
  await expect(page.locator('[data-crate-branch]')).toHaveCount(0)

  // The shipped statement names the rule that decided it (AC-5.2).
  for (const [id, statement] of [
    ['crate-shipped', 'Shipped. Every task in this crate is merged or closed.'],
    ['crate-consolidated', 'Shipped. The consolidation task is merged.'],
  ]) {
    await page.goto(`/w/demo/crates/${id}`)
    await expect(hero.locator('[data-shipped-statement]')).toHaveText(statement)
  }

  // Each opening requests a briefing when none is stored or the stored one is
  // more than 30 minutes old, whatever `current` says (DEC-231 rule 3). The
  // server still decides whether the model runs, so a request for unchanged
  // input gets a 409 and the page keeps the stored text.
  const openedAt = Date.parse(lineNow)
  const oldHeadline = 'The stored briefing from the last visit.'
  const oldAccount = 'One task waits on a review.'
  const newHeadline = 'A new briefing came back from the server.'
  const unchanged: BriefingReply = {
    status: 409,
    json: {
      error: 'crate_briefing_current',
      crate_id: billing.id,
      message: 'The stored briefing is current. Nothing changed.',
    },
  }
  const openings: Array<{
    name: string
    stored: { current: boolean; minutes: number } | null
    posts: string[]
    reply?: BriefingReply
    headline: string
  }> = [
    { name: 'none stored', stored: null, posts: [billing.id], headline: newHeadline },
    {
      name: 'current, 31 minutes old',
      stored: { current: true, minutes: 31 },
      posts: [billing.id],
      reply: unchanged,
      headline: oldHeadline,
    },
    {
      name: 'out of date, 31 minutes old',
      stored: { current: false, minutes: 31 },
      posts: [billing.id],
      headline: newHeadline,
    },
    { name: 'current, 5 minutes old', stored: { current: true, minutes: 5 }, posts: [], headline: oldHeadline },
  ]
  for (const { name, stored, posts, reply, headline } of openings) {
    const opened = await page.context().newPage()
    try {
      await opened.clock.setFixedTime(openedAt)
      const answer = Promise.withResolvers<void>()
      const server = await serveCrates(opened, {
        briefings: {
          [billing.id]:
            stored &&
            storedBriefing({
              headline: oldHeadline,
              account: oldAccount,
              generated_at: new Date(openedAt - stored.minutes * 60_000).toISOString(),
              current: stored.current,
            }),
        },
        briefingPost: async () => {
          await answer.promise
          return reply
        },
      })
      const answered = (method: string, path: string) =>
        opened.waitForResponse(
          (response) =>
            response.ok() && response.request().method() === method && new URL(response.url()).pathname === path,
        )
      const briefingPath = `/v1/crates/${billing.id}/briefing`
      await Promise.all([
        answered('GET', '/v1/me'),
        answered('GET', briefingPath),
        opened.goto(`/w/demo/crates/${billing.id}`),
      ])
      const section = opened.locator('[data-crate-briefing]')
      const shownHeadline = section.locator('[data-briefing-headline]')
      if (stored) {
        await expect(shownHeadline, name).toHaveText(oldHeadline)
        await expect(section.locator('[data-briefing-account]'), name).toHaveText(oldAccount)
        await expect(section.getByRole('button', { name: 'Regenerate' }), name).toBeVisible()
      }
      if (posts.length > 0) {
        await expect.poll(() => server.briefingPosts, name).toEqual(posts)
        // The request is held, so the old text and the busy status show together.
        await expect(section.getByRole('status'), name).toBeVisible()
        if (stored) await expect(shownHeadline, name).toHaveText(oldHeadline)
        const reread = answered('GET', briefingPath)
        answer.resolve()
        await reread
      } else {
        // Two frames let the first read render and its effect run. The read
        // after them reaches the fake server behind any request of that effect.
        await opened.evaluate(async (path) => {
          for (let frame = 0; frame < 2; frame++) await new Promise((resolve) => requestAnimationFrame(resolve))
          await fetch(path)
        }, `/v1/crates/${billing.id}/activity`)
      }
      expect(server.briefingPosts, name).toEqual(posts)
      // The outcome: the request ends with no notice, and the page makes no
      // second one after it reads the briefing again. A notice shows once the
      // busy status is gone, so that check comes first.
      await expect(shownHeadline, name).toHaveText(headline)
      if (headline === oldHeadline)
        await expect(section.locator('[data-briefing-account]'), name).toHaveText(oldAccount)
      await expect(section.getByRole('status'), name).toHaveCount(0)
      await expect(section.getByRole('alert'), `${name}: no briefing alert`).toHaveCount(0)
      expect(server.briefingPosts, name).toEqual(posts)
    } finally {
      await opened.close()
    }
  }
})

// AC-3.1 and AC-3.2: the form names the crate, lists its declared
// requirements first, preselects none, and sends crate_id with only the
// picked requirement_ids.
test('a task created from a crate sends crate_id and only the selected requirements', async ({ page }) => {
  const { created } = await serveCrates(page)
  await page.goto('/w/demo/crates/crate-billing')
  await page.getByRole('link', { name: 'New task' }).click()
  await expect(page).toHaveURL(/create=true/)
  await expect(page).toHaveURL(/crate=crate-billing/)

  const sheet = page.getByRole('dialog', { name: 'New task' })
  const notice = sheet.getByRole('region', { name: 'Crate' })
  await expect(notice.locator('[data-intake-crate-name]')).toHaveText('Billing v2')
  const declared = notice.getByRole('list', { name: 'Requirements the crate declares' })
  await expect(declared.getByRole('button')).toHaveCount(2)
  for (const chip of await declared.getByRole('button').all())
    await expect(chip).toHaveAttribute('aria-pressed', 'false')

  await sheet.getByRole('combobox', { name: 'Search context' }).click()
  const listbox = sheet.getByRole('listbox', { name: 'Context' })
  const groups = listbox.getByRole('group')
  await expect(groups.first()).toHaveAttribute('aria-label', 'Declared by Billing v2')
  await expect(listbox.getByRole('group', { name: 'Declared by Billing v2' }).getByRole('option')).toHaveCount(2)
  await expect(listbox.getByRole('option', { selected: true })).toHaveCount(0)
  // The other requirements group leaves out the declared ones.
  const other = listbox.getByRole('group', { name: 'Other requirements' })
  await expect(other.getByRole('option')).toHaveCount(1)
  await expect(other.getByRole('option', { name: /Operators see a weekly digest/ })).toBeVisible()
  await page.keyboard.press('Escape')

  await declared.getByRole('button', { name: /Operators issue refunds/ }).click()
  await expect(declared.getByRole('button', { name: /Operators issue refunds/ })).toHaveAttribute(
    'aria-pressed',
    'true',
  )
  await sheet.getByRole('textbox', { name: 'Task description' }).fill('Let operators refund an invoice')
  await sheet.getByRole('button', { name: 'Create task' }).click()

  await expect.poll(() => created.length).toBe(1)
  expect(created[0].crate_id).toBe('crate-billing')
  expect(created[0].requirement_ids).toEqual(['req-refunds'])
})

// The insight read fails apart from the crate read: the header facts and
// every other part still render, with a way to try the line again.
// So does an answer without the line's served values, as from a server that
// does not serve them yet: the page neither counts nor names by itself.
test('a failed insight read keeps the rest of the page', async ({ page }) => {
  const options: Parameters<typeof serveCrates>[1] = { insight: 'fail', insights: {} }
  const { insightRequests } = await serveCrates(page, options)
  await page.goto('/w/demo/crates/crate-billing')
  const hero = page.getByRole('region', { name: 'Crate summary' })
  await expect(hero.locator('[data-line-error]')).toContainText('The line of stations did not load.')
  // The page prints the contract layer's message (component-web-dashboard
  // invariant 13).
  await expect(hero.locator('[data-line-error]')).toContainText('internal error')
  await expect(hero.locator('[data-stat="merged"]')).toHaveText('3')
  await expect(page.locator('[data-crate-task]')).toHaveCount(2)
  await expect(page.getByRole('region', { name: 'Activity' }).locator('[data-activity-kind]')).toHaveCount(4)
  const retry = async (served: CrateInsight) => {
    const before = insightRequests.length
    options.insight = undefined
    options.insights = { [billing.id]: served }
    await hero.getByRole('button', { name: 'Try again' }).click()
    await expect.poll(() => insightRequests.length).toBeGreaterThan(before)
    await expect(hero.locator('[data-stat="merged"]')).toHaveText('3')
  }
  const { line: _line, ...old } = plainInsight(billing)
  await retry(old as CrateInsight)
  // The rest of the page reads the old answer, and the line asks again.
  await expect(page.locator('[data-branch-map] [data-branch-task]')).toHaveCount(2)
  await expect(hero.locator('[data-line-error]')).toHaveText(/^The line of stations did not load\.\s*Try again$/)
  await expect(hero.locator('[data-line-counts], [data-station-sign], [data-line-legend]')).toHaveCount(0)

  await retry(plainInsight(billing))
  await expect(hero.locator('[data-line-counts] li')).toHaveCount(6)
  await expect(hero.locator('[data-line-error]')).toHaveCount(0)
})

// component-crates v4, Verification: the crates list and a crate page render at
// 375 px and at a desktop width without a horizontal page scroll.
for (const width of [375, 1280]) {
  test(`the crates list and a crate page render without horizontal scroll at ${width} px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 900 })
    await serveCrates(page)
    await page.goto('/w/demo/crates')
    await expect(page.locator('[data-crate-row]')).toHaveCount(3)
    await expectNoHorizontalScroll(page)

    await page.goto('/w/demo/crates/crate-billing')
    await expect(page.locator('[data-crate-task]')).toHaveCount(2)
    await expect(page.getByRole('region', { name: 'Activity' }).locator('[data-activity-kind]')).toHaveCount(4)
    await expectNoHorizontalScroll(page)
  })
}

// The task detail sheet over the crate page (req-crates AC-5.8;
// component-crates invariant 37; component-web-task-surfaces invariants 32
// and 39). The line crate serves its members in an order no sort
// reproduces, and holds more than five so the member list can expand.
const lineTitle = (id: string) => lineCrate.tasks.find((task) => task.id === id)?.title ?? id

// Newest first, for two members of the line crate.
const lineActivity: CrateActivityEvent[] = [
  {
    id: 41,
    kind: 'task.crate_set',
    at: '2026-11-18T09:00:00Z',
    actor_id: 'usr_operator',
    actor_role: 'operator',
    task_id: '261115-d09',
    task_title: 'Show spelling suggestions',
  },
  {
    id: 40,
    kind: 'merge.confirmed',
    at: '2026-11-13T09:00:00Z',
    actor_id: 'usr_operator',
    actor_role: 'operator',
    task_id: '261115-a01',
    task_title: 'Drop the legacy search index',
  },
]

const taskSheet = (page: Page) => page.getByRole('dialog', { name: 'Task detail' })

// The sheet shows the task's title as the body's heading.
async function expectSheetTask(page: Page, id: string) {
  await expect(page).toHaveURL(new RegExp(`/w/demo/crates/crate-line\\?task=${id}$`))
  await expect(taskSheet(page).getByRole('heading', { level: 2 }).first()).toHaveText(lineTitle(id))
}

// The crate page stays open with no sheet and no `task` value.
async function expectCrateOnly(page: Page) {
  await expect(page).toHaveURL(/\/w\/demo\/crates\/crate-line$/)
  await expect(taskSheet(page)).toHaveCount(0)
}

// A briefing the page still wants after its one attempt failed, so a remount
// of the crate page would post again (component-crates invariant 35).
const failingBriefing = {
  briefings: { [lineCrate.id]: null },
  briefingPost: () => ({ status: 500, json: { error: 'internal error' } }),
  activity: { [lineCrate.id]: lineActivity },
}

test('a crate task opens in the task sheet over the crate page, which stays mounted', async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 800 })
  const server = await serveCrates(page, failingBriefing)
  await page.goto('/w/demo/crates/crate-line')
  await expect.poll(() => server.briefingPosts.length).toBe(1)
  await expect(page.locator('[data-crate-task]')).toHaveCount(5)
  await page.locator('[data-crate-tasks-toggle]').click()
  await expect(page.locator('[data-crate-task]')).toHaveCount(8)

  // Mark the page's own DOM and scroll it, so a remount would show. A click
  // scrolls its target into view, so each step reads the scroll position
  // after the sheet opens and expects the same position after it closes.
  const scroller = page.locator('[data-crate-scroll]')
  await page.locator('[data-crate-main]').evaluate((element) => {
    element.dataset.probe = 'kept'
  })
  await scroller.evaluate((element) => {
    element.scrollTop = 240
  })
  const scrollTop = () => scroller.evaluate((element) => element.scrollTop)
  expect(await scrollTop()).toBe(240)
  const expectCrateKept = async (top: number) => {
    expect(top).toBeGreaterThan(0)
    await expect(page.locator('[data-crate-main]')).toHaveAttribute('data-probe', 'kept')
    expect(await scrollTop()).toBe(top)
    await expect(page.locator('[data-crate-tasks-toggle]')).toHaveAttribute('aria-expanded', 'true')
    await expect(page.locator('[data-crate-task]')).toHaveCount(8)
  }

  // The member list opens the sheet, and Previous and Next step through the
  // served member order on the crate page.
  await page.locator('[data-crate-task="261115-b02"] [data-task-row]').click()
  await expectSheetTask(page, '261115-b02')
  let top = await scrollTop()
  const sheet = taskSheet(page)
  await expect(sheet.getByRole('note')).toHaveCount(0)
  await sheet.getByRole('button', { name: 'Next task' }).click()
  await expectSheetTask(page, '261115-e05')
  await sheet.getByRole('button', { name: 'Previous task' }).click()
  await expectSheetTask(page, '261115-b02')
  await sheet.getByRole('button', { name: 'Previous task' }).click()
  await expectSheetTask(page, '261115-c11')
  await expectCrateKept(top)

  // The Close button clears `task` and keeps the crate page.
  await sheet.getByRole('button', { name: 'Close panel' }).click()
  await expectCrateOnly(page)
  await expectCrateKept(top)

  // The activity feed opens the sheet, and Escape closes it.
  const activity = page.getByRole('region', { name: 'Activity' })
  await activity.getByRole('link', { name: 'Show spelling suggestions' }).click()
  await expectSheetTask(page, '261115-d09')
  top = await scrollTop()
  await page.keyboard.press('Escape')
  await expectCrateOnly(page)
  await expectCrateKept(top)

  // The branch map opens the sheet from the keyboard (its lines overlap, so
  // a pointer can land on a neighbour), and the scrim closes it.
  const map = page.getByRole('region', { name: 'Where the work is' })
  await map.getByRole('button', { name: /^Index product reviews:/ }).focus()
  await page.keyboard.press('Enter')
  await expectSheetTask(page, '261115-c11')
  top = await scrollTop()
  await page.mouse.click(20, 400)
  await expectCrateOnly(page)
  await expectCrateKept(top)

  // No Board activity read, and no second briefing post.
  await page.waitForTimeout(300)
  expect(server.boardReads).toEqual([])
  expect(server.briefingPosts).toEqual([lineCrate.id])
})

// Dependencies between member tasks on the crate page (req-crate-insights
// REQ-6; component-crates invariants 33, 38, and 39; DEC-151). The fake
// server serves every dependency value, and the page prints them.
const memberRow = (page: Page, id: string) => page.locator(`[data-crate-task="${id}"]`)
const branchLine = (page: Page, id: string) => page.locator(`[data-branch-task="${id}"]`)

// The task reads the page makes. The dependency display reads none.
function recordTaskReads(page: Page) {
  const reads: string[] = []
  page.on('request', (request) => {
    const path = new URL(request.url()).pathname
    if (path.startsWith('/v1/tasks/')) reads.push(path)
  })
  return reads
}

test('a member row names what it waits on, marks outside and unmerged tasks, and counts its waiters', async ({
  page,
}) => {
  let release = () => {}
  const insightHold = new Promise<void>((resolve) => {
    release = resolve
  })
  const server = await serveCrates(page, { insightHold })
  const taskReads = recordTaskReads(page)
  await page.goto('/w/demo/crates/crate-deps')
  await expect(memberRow(page, deps.price)).toBeVisible()
  // Until the insight view answers, no row shows a dependency line.
  await expect(page.locator('[data-crate-task] [data-dependency-details]')).toHaveCount(0)
  release()
  await expect(memberRow(page, deps.total).locator('[data-waits-on]')).toHaveCount(2)
  expect(server.insightRequests).toEqual([depsCrate.id])

  // The served entries in the served order, with their marks.
  const total = memberRow(page, deps.total)
  await expect(total.locator('[data-waits-on]')).toHaveText([
    'Waits on Rotate the API keys (outside this crate)',
    'Waits on Price the basket',
  ])
  await expect(total.locator(`[data-waits-on="${deps.keys}"]`)).toHaveAttribute('data-outside', 'true')
  await expect(total.locator(`[data-waits-on="${deps.keys}"] button`)).toHaveCount(0)
  await expect(total.locator(`[data-waits-on="${deps.price}"] button`)).toHaveCount(1)
  await expect(total.locator('[data-waited-on-by]')).toHaveCount(0)

  const price = memberRow(page, deps.price)
  await expect(price.locator('[data-waits-on]')).toHaveText([
    'Waits on Retire the v1 API (outside this crate, closed without merging)',
  ])
  await expect(price.locator('[data-waited-on-by]')).toHaveText('2 tasks wait on this')

  await expect(memberRow(page, deps.history).locator('[data-waits-on]')).toHaveText([
    'Waits on Try the old exporter (closed without merging)',
  ])
  // A merged entry is no line, and a merged member with no waiter has none.
  await expect(memberRow(page, deps.coupon).locator('[data-waits-on]')).toHaveText(['Waits on Price the basket'])
  await expect(memberRow(page, deps.index).locator('[data-dependency-details]')).toHaveCount(0)
  await page.getByRole('button', { name: /Show all 7 tasks/ }).click()
  await expect(memberRow(page, deps.exporter).locator('[data-waited-on-by]')).toHaveText('1 task waits on this')
  // The task facts stay in each row.
  await expect(memberRow(page, deps.price).locator('[data-task-branch]')).toHaveText(`conveyor/task-${deps.price}`)
  expect(taskReads).toEqual([])

  // A member line opens that task in the sheet over the crate page.
  await total.locator(`[data-waits-on="${deps.price}"] button`).click()
  await expect(page).toHaveURL(new RegExp(`/w/demo/crates/crate-deps\\?task=${deps.price}$`))
  await expect(taskSheet(page).getByRole('heading', { level: 2 }).first()).toHaveText('Price the basket')
  await expect(memberRow(page, deps.total)).toBeVisible()
  expect(server.insightRequests).toEqual([depsCrate.id])
})

test('a crate with no dependency shows no dependency mark or legend entry', async ({ page }) => {
  await serveCrates(page)
  await page.goto('/w/demo/crates/crate-line')
  const map = page.locator('[data-branch-map]')
  await expect(map.locator('[data-branch-task]')).toHaveCount(8)
  await expect(map.locator('[data-dependency-link], [data-dependency-merge]')).toHaveCount(0)
  await expect(map.locator('[data-legend="waits"], [data-legend="dependency-merged"]')).toHaveCount(0)
  await expect(page.locator('[data-dependency-details]')).toHaveCount(0)
})

// The line's link and card (req-crate-insights AC-6.5; DEC-151(3), (4)).
// The scene draws on demand under reduced motion, so every block stands at
// its place in the frame each change draws. The scene renders only while it
// is on screen, so the window is tall enough to hold the line and the task
// list together.
const lineLinks = (page: Page) => page.locator('[data-line-scene] [data-line-link]')

// The start and end points of a link's projected curve.
async function linkEnds(page: Page, key: string) {
  const path = page.locator(`[data-line-link="${key}"] [data-line-link-path]`)
  await expect(path).toHaveAttribute('d', /^M[\d.-]+,[\d.-]+ C/)
  const d = (await path.getAttribute('d')) ?? ''
  const numbers = (d.match(/-?\d+(\.\d+)?/g) ?? []).map(Number)
  return { start: { x: numbers[0], y: numbers[1] }, end: { x: numbers[6], y: numbers[7] } }
}

// A task that waits on 20 tasks outside the crate and on the basket price.
// Its line card is taller than the scene on a 375 px screen.
const manyWaits = Array.from({ length: 20 }, (_, index) => {
  const number = String(index + 1).padStart(2, '0')
  return dependency(`261101-s${number}`, `Step ${number}`, 'running', false, true)
})
const manyWaitsInsight: CrateInsight = {
  ...depsInsight,
  tasks: depsInsight.tasks.map((task) =>
    task.id === deps.total
      ? { ...task, depends_on: [...manyWaits, dependency(deps.price, 'Price the basket', 'running', true, true)] }
      : task,
  ),
}

// The same answer with station and legend words that the page holds nowhere.
const worded = (insight: CrateInsight): CrateInsight => ({
  ...insight,
  line: servedLine(insight.tasks, { build: [[deps.price, deps.coupon]] }, distinctWords),
})
const distinctNames = distinctWords.stations.map(([, label]) => label)
const depsCounts = [0, 0, 2, 2, 0, 2]

// Where a block stands on the page: the top of the block where a link ends,
// read from the link that the row's emphasis draws, and then a few pixels
// into the block. The emphasis clears again before the pointer moves.
async function blockUnder(page: Page, id: string, linkKey: string) {
  await memberRow(page, id).dispatchEvent('mouseover')
  const ends = await linkEnds(page, linkKey)
  const overlay = await page.locator('[data-line-links]').boundingBox()
  await memberRow(page, id).dispatchEvent('mouseout')
  await expect(lineLinks(page)).toHaveCount(0)
  return { x: (overlay?.x ?? 0) + ends.end.x, y: (overlay?.y ?? 0) + ends.end.y + 12 }
}

// Both boxes inside the crate page's scroll area and the window.
// The whole box inside the crate page's scroll area and the window, and,
// when `clip` names a scroll area of its own, inside that one sideways.
async function expectSeen(page: Page, locator: ReturnType<Page['locator']>, clip?: ReturnType<Page['locator']>) {
  const box = await locator.boundingBox()
  const port = await page.locator('[data-crate-scroll]').boundingBox()
  const window = page.viewportSize()
  expect(box && port && window).toBeTruthy()
  if (!box || !port || !window) return
  expect(box.y).toBeGreaterThanOrEqual(Math.max(port.y, 0) - 0.5)
  expect(box.y + box.height).toBeLessThanOrEqual(Math.min(port.y + port.height, window.height) + 0.5)
  let left = Math.max(port.x, 0)
  let right = Math.min(port.x + port.width, window.width)
  const inner = clip ? await clip.boundingBox() : null
  if (inner) {
    left = Math.max(left, inner.x)
    right = Math.min(right, inner.x + inner.width)
  }
  expect(box.x).toBeGreaterThanOrEqual(left - 0.5)
  expect(box.x + box.width).toBeLessThanOrEqual(right + 0.5)
}

// The rule for both cards, swept over the room a person can see (req-crate-
// insights AC-6.1): while a task is emphasized, its card renders, its whole
// box lies inside the visible area, its first waiting title is in view, and
// a real pointer and the keyboard reach its last title. The card covers
// neither the point the pointer rests on nor, on the line, the curve, and a
// press on the block still opens the task. Each case gives the crate page's
// scroll area a height, scrolls the page so the task stands at a share of
// that area, and then uses real pointer input only. One case runs at 375 px
// and one at 1280 px (component-crates, Verification), each in the shortest
// scroll area of 60 px with the task near the middle.
const sweep: Array<{ width: number; height: number; place: string; share: number }> = [
  { width: 375, height: 60, place: 'middle', share: 0.5 },
  { width: 1280, height: 60, place: 'middle', share: 0.5 },
]

// A visual record of the tightest cases for the pull request.
async function shootSweep(page: Page, testInfo: TestInfo, name: string) {
  await page.evaluate(() => document.fonts.ready)
  const image = await page.screenshot()
  await testInfo.attach(name, { body: image, contentType: 'image/png' })
  const shots = process.env.CONVEYOR_SCREENSHOT_DIR
  if (shots) {
    const { writeFile } = await import('node:fs/promises')
    await writeFile(`${shots}/${name}`, image)
  }
}

// Gives the scroll area `height` px and scrolls it so that the page point
// `y`, read while the page was not scrolled, stands at `share` of that
// height. Returns how far the page scrolled.
async function standAt(page: Page, width: number, height: number, share: number, y: number) {
  const scroller = page.locator('[data-crate-scroll]')
  const port = await scroller.boundingBox()
  if (!port) throw new Error('no scroll area')
  await page.setViewportSize({ width, height: Math.round(port.y + height) })
  const wanted = Math.round(y - (port.y + height * share))
  await scroller.evaluate((element, value) => {
    element.scrollTop = value
  }, wanted)
  return scroller.evaluate((element) => element.scrollTop)
}

// The card that renders for the pointed task, and its first title in view.
// The point the pointer rests on stays uncovered.
async function expectCardAt(
  page: Page,
  card: ReturnType<Page['locator']>,
  box: ReturnType<Page['locator']>,
  pointer: { x: number; y: number },
  clip?: ReturnType<Page['locator']>,
) {
  await expect(card).toBeVisible()
  const titles = card.locator('[data-waits-on]')
  await expect(titles).toHaveCount(21)
  // The first title in view, whole, or, when it is taller than the card,
  // as much of it as the card's height holds, from its start.
  const share = await titles.first().evaluate((line) => {
    const scroll = (line.closest('[data-line-card] > div') ?? line.closest('[data-branch-card]')) as HTMLElement
    return Math.min(1, scroll.clientHeight / line.getBoundingClientRect().height)
  })
  await expect(titles.first()).toBeInViewport({ ratio: Math.min(0.99, share - 0.01) })
  await expectSeen(page, box, clip)
  const covered = await card.evaluate((element, point) => {
    const hit = document.elementFromPoint(point.x, point.y)
    return hit !== null && element.contains(hit)
  }, pointer)
  expect(covered, 'the card covers the point the pointer rests on').toBe(false)
}

// The pointer moves onto the card and wheels it to its last title, and the
// card stays whole inside the visible area.
async function wheelToLast(
  page: Page,
  card: ReturnType<Page['locator']>,
  box: ReturnType<Page['locator']>,
  clip?: ReturnType<Page['locator']>,
) {
  const titles = card.locator('[data-waits-on]')
  const cardBox = await box.boundingBox()
  if (!cardBox) throw new Error('no card box')
  await page.mouse.move(cardBox.x + cardBox.width / 2, cardBox.y + cardBox.height / 2, { steps: 8 })
  await expect(card).toBeVisible()
  // A wheel scrolls smoothly, so each step waits until the card stops.
  const settle = async () => {
    let before = -1
    for (let tries = 0; tries < 40; tries += 1) {
      const now = await box.evaluate((element) => {
        const scroll = (element.matches('[data-line-card] > div') ? element : element) as HTMLElement
        return scroll.scrollTop
      })
      if (now === before) return
      before = now
      await page.waitForTimeout(50)
    }
  }
  await page.mouse.wheel(0, 4000)
  await settle()
  await expect(titles.last()).toHaveText('Waits on Price the basket')
  // Text after the list, such as the branch, can follow the last title, so
  // the person wheels back by the part of the last title the card's content
  // box cuts, until it shows whole or, when it is taller than that box, fills
  // it.
  const shown = () =>
    titles.last().evaluate((line) => {
      const box = line.getBoundingClientRect()
      const scroll = (line.closest('[data-line-card] > div') ?? line.closest('[data-branch-card]')) as HTMLElement
      const style = getComputedStyle(scroll)
      const top = scroll.getBoundingClientRect().top + scroll.clientTop + Number.parseFloat(style.paddingTop)
      const room = scroll.clientHeight - Number.parseFloat(style.paddingTop) - Number.parseFloat(style.paddingBottom)
      const foot = top + room
      const fits = box.height <= room
      const back = fits ? Math.min(0, box.top - top) : Math.min(0, box.bottom - foot)
      const on = fits ? Math.max(0, box.bottom - foot) : Math.max(0, box.top - top)
      return {
        seen: Math.min(box.bottom, foot) - Math.max(box.top, top),
        want: Math.min(box.height, room) - 1,
        share: Math.min(1, room / box.height),
        move: back < 0 ? Math.floor(back) : Math.ceil(on),
      }
    })
  for (let step = 0; step < 6; step += 1) {
    const now = await shown()
    if (now.seen >= now.want || now.move === 0) break
    await page.mouse.wheel(0, now.move)
    await settle()
  }
  const last = await shown()
  expect(last.seen).toBeGreaterThanOrEqual(last.want)
  const lastShare = last.share
  await expect(titles.last()).toBeInViewport({ ratio: Math.min(0.99, lastShare - 0.01) })
  await expectSeen(page, box, clip)
  return cardBox
}

for (const { width, height, place, share } of sweep) {
  test(`at ${width} px a pointer on a block reads its tall line card in a ${height} px scroll area, task near the ${place}`, async ({
    page,
  }, testInfo) => {
    await page.setViewportSize({ width, height: 900 })
    await page.emulateMedia({ reducedMotion: 'reduce' })
    await serveCrates(page, { insights: { [depsCrate.id]: worded(manyWaitsInsight) } })
    await page.goto('/w/demo/crates/crate-deps')
    await expect(page.locator('[data-station-sign="build"]')).toBeVisible()

    // The signs, the list for assistive technology, and the legend show the
    // served words and counts, the signs with the short names on a narrow
    // screen (DEC-227(3)).
    const names = width < 768 ? ['Dk', 'Sk', 'Fg', 'In', 'End', 'Ld'] : distinctNames
    await expect(page.locator('[data-station-sign]')).toHaveText(names.map((name, at) => `${name}${depsCounts[at]}`))
    await expect(page.locator('[data-line-counts] li')).toHaveText(
      distinctNames.map((name, at) => `${name}: ${depsCounts[at]}`),
    )
    await expect(page.locator('[data-line-legend] [data-phase]')).toHaveText([
      'Craft',
      'Checking',
      'Held back',
      'Home',
      'Dropped',
    ])

    // The emphasized task draws the link to the one member it waits on, and
    // no other task's link (DEC-232(3)).
    await memberRow(page, deps.total).dispatchEvent('mouseover')
    const drawn = () => lineLinks(page).evaluateAll((links) => links.map((link) => link.getAttribute('data-line-link')))
    await expect.poll(drawn).toEqual([`${deps.price}>${deps.total}`])
    await memberRow(page, deps.total).dispatchEvent('mouseout')
    await expect(lineLinks(page)).toHaveCount(0)

    const block = await blockUnder(page, deps.total, `${deps.price}>${deps.total}`)
    const scrolled = await standAt(page, width, height, share, block.y)
    const pointer = { x: block.x, y: block.y - scrolled }
    await page.mouse.move(pointer.x, pointer.y)
    const card = page.locator(`[data-line-card="${deps.total}"]`)
    const box = card.locator(':scope > div')
    await expectCardAt(page, card, box, pointer)

    // The card covers no part of the link to the basket price.
    const curve = await page.locator('[data-line-link-path]').boundingBox()
    const cardBox = await box.boundingBox()
    expect(curve && cardBox).toBeTruthy()
    if (curve && cardBox)
      expect(
        curve.x + curve.width <= cardBox.x + 0.5 ||
          cardBox.x + cardBox.width <= curve.x + 0.5 ||
          curve.y + curve.height <= cardBox.y + 0.5 ||
          cardBox.y + cardBox.height <= curve.y + 0.5,
        `curve ${JSON.stringify(curve)} card ${JSON.stringify(cardBox)}`,
      ).toBe(true)
    if (height <= 76 && place === 'middle')
      await shootSweep(page, testInfo, `crate-deps-line-sweep-${height}-${place}-${width}.png`)

    await wheelToLast(page, card, box)

    // Back on the block, a press still opens the task.
    await page.mouse.move(pointer.x, pointer.y, { steps: 8 })
    await page.mouse.click(pointer.x, pointer.y)
    await expect(page).toHaveURL(new RegExp(`/w/demo/crates/crate-deps\\?task=${deps.total}$`))
  })

  test(`at ${width} px a pointer on a branch map line reads its tall card in a ${height} px scroll area, task near the ${place}`, async ({
    page,
  }, testInfo) => {
    await page.setViewportSize({ width, height: 900 })
    await serveCrates(page, { insights: { [depsCrate.id]: manyWaitsInsight } })
    await page.goto('/w/demo/crates/crate-deps')
    const label = branchLine(page, deps.total).locator('[data-open-label]')
    await expect(label).toHaveCount(1)
    const start = await label.boundingBox()
    if (!start) throw new Error('no label')
    await standAt(page, width, height, share, start.y + start.height / 2)
    const seen = await label.boundingBox()
    if (!seen) throw new Error('no label')
    const pointer = { x: seen.x + Math.min(seen.width / 2, 40), y: seen.y + seen.height / 2 }
    await page.mouse.move(pointer.x, pointer.y)
    const card = page.locator(`[data-branch-card="${deps.total}"]`)
    const clip = page.locator('[data-branch-map-scroll]')
    await expectCardAt(page, card, card, pointer, clip)
    if (height <= 76 && place === 'middle')
      await shootSweep(page, testInfo, `crate-deps-map-sweep-${height}-${place}-${width}.png`)
    await wheelToLast(page, card, card, clip)
  })
}

// The keyboard: focus on a branch map line shows its card under the same
// rule, and the line's keys scroll the card to its last title while the
// focus stays on the line.
test('at 375 px keyboard focus on a branch map line reads its tall card in a 60 px scroll area', async ({ page }) => {
  const height = 60
  await page.setViewportSize({ width: 375, height: 900 })
  await serveCrates(page, { insights: { [depsCrate.id]: manyWaitsInsight } })
  await page.goto('/w/demo/crates/crate-deps')
  await expect(branchLine(page, deps.total)).toHaveCount(1)
  const port = await page.locator('[data-crate-scroll]').boundingBox()
  if (!port) throw new Error('no scroll area')
  await page.setViewportSize({ width: 375, height: Math.round(port.y + height) })
  // Keyboard use from the start, so the focus below is keyboard focus.
  await page.keyboard.press('Tab')
  await branchLine(page, deps.total).focus()
  const card = page.locator(`[data-branch-card="${deps.total}"]`)
  const clip = page.locator('[data-branch-map-scroll]')
  await expect(card).toBeVisible()
  const titles = card.locator('[data-waits-on]')
  await expect(titles.first()).toBeInViewport({ ratio: 0.99 })
  await expectSeen(page, card, clip)
  await page.keyboard.press('End')
  await expect(titles.last()).toBeInViewport({ ratio: 0.99 })
  await expectSeen(page, card, clip)
  await expect(branchLine(page, deps.total)).toBeFocused()
})

test('at 1280 x 900 keyboard focus on a branch map line shows both cards of its task and its keys reach their last titles', async ({
  page,
}) => {
  await page.setViewportSize({ width: 1280, height: 900 })
  await page.emulateMedia({ reducedMotion: 'reduce' })
  await serveCrates(page, { insights: { [depsCrate.id]: manyWaitsInsight } })
  await page.goto('/w/demo/crates/crate-deps')
  await expect(page.locator('[data-station-sign="build"]')).toBeVisible()
  // The line offers no control that shows an earlier moment (DEC-161(1)).
  await expect(page.locator('[data-replay]')).toHaveCount(0)
  await page.keyboard.press('Tab')
  await branchLine(page, deps.total).focus()
  const lineCard = page.locator(`[data-line-card="${deps.total}"]`)
  const mapCard = page.locator(`[data-branch-card="${deps.total}"]`)
  await expect(lineCard).toBeVisible()
  await expect(mapCard).toBeVisible()
  await expectSeen(page, lineCard.locator(':scope > div'))
  await expectSeen(page, mapCard, page.locator('[data-branch-map-scroll]'))
  await page.keyboard.press('End')
  for (const card of [lineCard, mapCard])
    await expect(card.locator('[data-waits-on]').last()).toBeInViewport({ ratio: 0.99 })
  await expect(branchLine(page, deps.total)).toBeFocused()
})

test('the line draws no link when the browser cannot draw the scene', async ({ page }) => {
  await page.addInitScript(() => {
    // Every WebGL context request answers null, as in a browser without it.
    const original = HTMLCanvasElement.prototype.getContext
    Object.defineProperty(HTMLCanvasElement.prototype, 'getContext', {
      value(this: HTMLCanvasElement, type: string, ...rest: unknown[]) {
        return type.startsWith('webgl') ? null : Reflect.apply(original, this, [type, ...rest])
      },
    })
  })
  await serveCrates(page, { insights: { [depsCrate.id]: worded(depsInsight) } })
  await page.goto('/w/demo/crates/crate-deps')
  await expect(page.locator('[data-line-mode="text"]')).toBeVisible()
  // The text names every station and states its count, both as served
  // (req-crate-insights AC-1.5; DEC-227(3)).
  await expect(page.locator('[data-line-counts] li')).toHaveText(
    distinctNames.map((name, at) => `${name}: ${depsCounts[at]}`),
  )
  await expect(page.locator('[data-line-counts]').getByText('Forge', { exact: true })).toBeVisible()
  await memberRow(page, deps.total).hover()
  await expect(memberRow(page, deps.total)).toHaveAttribute('data-emphasized', 'true')
  await expect(memberRow(page, deps.total).locator('[data-waits-on]')).toHaveCount(2)
  await expect(page.locator('[data-line-links], [data-line-link], [data-line-legend]')).toHaveCount(0)
})
