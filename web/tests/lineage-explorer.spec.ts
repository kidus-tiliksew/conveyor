import { type Browser, expect, type Locator, type Page, type Route, test } from '@playwright/test'
import {
  countText,
  furtherOutText,
  idleRead,
  isPending,
  listRows,
  nextRead,
  orderItems,
  orderResultText,
  orderStageText,
  ordersText,
  orderTime,
  partialText,
  type ReadEvent,
  type ReadKind,
  type ReadState,
  readText,
  relatedSections,
  rowDestination,
  rowDetail,
  rowState,
  rowTitle,
  versionText,
} from '../src/components/lineage/related'
import type {
  LineageNode,
  LineageNodeStatus,
  LineageNodeType,
  RelatedGroup,
  RelatedItem,
  RelatedLineage,
} from '../src/lib/types'
import { callerIdentity } from './helpers/caller-identity'
import { waitForSheetSettled } from './helpers/sheet'

// The Knowledge explorer over the related read
// (req-document-operating-surfaces REQ-3; component-web-document-surfaces
// invariants 30 to 37). Every /v1 read is mocked with the shape that
// internal/httpapi/lineage_related.go returns, so these specs prove
// presentation and request composition, not server behavior.

// ---- Fixtures ----------------------------------------------------------------

const node = (type: LineageNodeType, id: string, label = id, status?: LineageNodeStatus): LineageNode => ({
  type,
  id,
  label,
  ...(status ? { status } : {}),
})
const taskNode = (id: string, label: string, state?: string) => node('task', id, label, state ? { state } : undefined)
const design = (id: string, label: string, current = 1) =>
  node('system_design', id, label, { current_version: current, archived: false })
const requirement = (id: string, label: string, current = 1) =>
  node('requirement', id, label, { current_version: current, archived: false })
const decision = (id: string, statement: string, state = 'confirmed') => node('decision', id, statement, { state })
const item = (related: LineageNode, rest: Partial<RelatedItem> = {}): RelatedItem => ({
  node: related,
  linked_at: '2026-12-14T09:30:00Z',
  ...rest,
})
const group = (relation: string, items: RelatedItem[], rest: Partial<RelatedGroup> = {}): RelatedGroup => ({
  relation,
  total: items.length,
  total_capped: false,
  items,
  ...rest,
})
const order = (
  owner: LineageNode,
  suffix: string,
  stage: string,
  state: string,
  linked_at: string,
  verdict?: [outcome: string, round: number, seat: number],
): RelatedItem => ({
  node: node('work_order', `${owner.id}-${suffix}`, `${stage} work order for ${owner.id}`, { state }),
  linked_at,
  owner,
  stage,
  ...(verdict ? { verdict: { outcome: verdict[0], review_round: verdict[1], review_seat: verdict[2] } } : {}),
})

const crates = requirement('req-crates', 'Crates', 9)
const cratesDesign = design('component-crates', 'Crates: records, membership, reads, and the crate pages', 16)
const gitDesign = design(
  'component-git-delivery',
  'Git delivery, worktrees, and the GitHub REST boundary: credentials, branches, and submitted heads',
  41,
)
const dec155 = decision(
  'DEC-155',
  '(1) A crate is a workspace record that groups tasks for tracking, reporting, and optional branch isolation. (2) A crate changes no queue position.',
)
const dec164 = decision(
  'DEC-164',
  '(1) Workspaces may opt in to automatic crate branch generation through the boolean workspace configuration key `auto_crate_branch`, which defaults to `false`.',
)

const running = taskNode(
  '261215-306e4e',
  'Phase 5.4: fail-closed clean-rebase checks and strictly-BEHIND crate PR branch updates',
  'running',
)
const runningRead: RelatedLineage = {
  root: running,
  limit: 50,
  groups: [
    group('depends_on', [
      item(
        taskNode('261203-7f6cfa', 'Add no_crate task filter and Crates UI branch/Independent tab support', 'merged'),
      ),
    ]),
    group('needed_by', [
      item(
        taskNode('261118-67fa7c', 'Dashboard crates list, crate page, and create-from-crate flow with tests', 'merged'),
      ),
      item(
        taskNode(
          '261215-5d4382',
          'Phase 5.5 BYOA usage telemetry: cache tokens, optional cost_usd, resolved_model, and report_usage across stores, MCP, REST, and CLI',
          'awaiting_human',
        ),
      ),
      item(taskNode('261215-lost', '261215-lost')),
      item(taskNode('261215-380a4b', 'Phase 5.1 throughput: batch plan approval and plan review seats', 'queued')),
    ]),
    group('requirements', [item(crates, { version: 8 })]),
    group('designs', [item(gitDesign, { version: 41 }), item(cratesDesign, { version: 15 })]),
    group('pull_requests', [
      item(node('pull_request', 'kidus-tiliksew/conveyor#1871', 'Pull request kidus-tiliksew/conveyor#1871')),
    ]),
    group('plan', [item(node('blueprint', running.id, running.label, { state: 'approved' }), { version: 2 })]),
    group('work_orders', [
      order(running, 'implement-3', 'implement', 'claimed', '2026-12-15T09:13:00Z'),
      order(running, 'review-2', 'review', 'completed', '2026-12-15T08:40:00Z', ['changes_requested', 2, 1]),
      order(running, 'implement-2', 'implement', 'completed', '2026-12-15T07:55:00Z'),
      order(running, 'review-1', 'review', 'completed', '2026-12-15T07:20:00Z', ['changes_requested', 1, 1]),
      order(running, 'implement-1', 'implement', 'completed', '2026-12-15T06:10:00Z'),
      order(running, 'risk-1', 'risk', 'completed', '2026-12-15T06:02:00Z'),
      order(running, 'spec-1', 'spec', 'completed', '2026-12-15T05:40:00Z'),
    ]),
    group('evidence', [item(node('evidence', 'artifact-log', 'clean-rebase-refusal-attempt-1.log.txt'))]),
    group('origins', [
      item(
        node('planning_bundle', 'bundle-5', 'Phase 5: throughput, crate branches, and usage', { state: 'approved' }),
        {
          owner: node('planning_session', 'session-5', 'Phase 5 planning', { state: 'closed' }),
        },
      ),
    ]),
    group('indirect_decisions', [
      item(dec164, { through: [crates, cratesDesign] }),
      item(dec155, { through: [crates] }),
      item(decision('DEC-84', 'A session records a gate decision only on direct instruction.', 'superseded'), {
        through: [gitDesign],
      }),
    ]),
    group(
      'sibling_tasks',
      [
        item(taskNode('261121-5c3fd5', 'Replace crates list task-count bar with a completion pie', 'merged')),
        // The server never lists the displayed record. The panel leaves it out too.
        item(running),
        item(taskNode('261119-c5db0a', 'CI-1: Add crate insight read and GET /v1/crates/{id}/insight', 'parked')),
      ],
      { total: 13, through: crates },
    ),
  ],
}

const merged = taskNode(
  '261213-f44f81',
  'SingleStore: fix duplicate merge bypass from concurrent task completions via lock-coherent state',
  'merged',
)
const persistence = design(
  'component-persistence',
  'Persistence: backend contract, schema, migrations, and event ledger',
  119,
)
const mergedRead: RelatedLineage = {
  root: merged,
  limit: 50,
  groups: [
    group('needed_by', [
      item(
        taskNode(
          '261213-7b721a',
          'SingleStore task commands decide from stale task rows; add terminal-claim-style locked reads and a regression test',
          'queued',
        ),
      ),
    ]),
    group('succeeds', [
      item(taskNode('261109-244503', 'Investigate post-merge failure in SingleStore integration tests', 'closed')),
    ]),
    group('requirements', [
      item(requirement('req-delivery-and-forge', 'GitHub delivery and forge identity', 17), { version: 17 }),
    ]),
    group('designs', [
      item(persistence, { version: 118 }),
      item(design('component-submission-merge', 'Submission, approval consistency, and merge', 26), { version: 26 }),
    ]),
    group('pull_requests', [
      item(node('pull_request', 'kidus-tiliksew/conveyor#1852', 'Pull request kidus-tiliksew/conveyor#1852')),
    ]),
    group('merged_ranges', [
      item(
        node(
          'commit_range',
          'kidus-tiliksew/conveyor@6ac86f09c248313f6a0640d171b6624643a124f5..bb4bc0d1a0f2c9f8840f3cf2a6d0c0a6e6a2b111',
          'Commit range kidus-tiliksew/conveyor@6ac86f09c248313f6a0640d171b6624643a124f5..bb4bc0d1a0f2c9f8840f3cf2a6d0c0a6e6a2b111',
        ),
      ),
    ]),
    group('plan', [item(node('blueprint', merged.id, merged.label, { state: 'approved' }), { version: 1 })]),
    group('work_orders', [
      order(merged, 'review-3', 'review', 'completed', '2026-12-13T17:40:00Z', ['approve', 3, 1]),
      order(merged, 'implement-3', 'implement', 'completed', '2026-12-13T16:05:00Z'),
      order(merged, 'review-2', 'review', 'completed', '2026-12-13T15:30:00Z', ['changes_requested', 2, 1]),
      order(merged, 'implement-2', 'implement', 'completed', '2026-12-13T13:15:00Z'),
      order(merged, 'review-1', 'review', 'completed', '2026-12-13T12:45:00Z', ['changes_requested', 1, 1]),
      order(merged, 'implement-1', 'implement', 'completed', '2026-12-13T10:20:00Z'),
      order(merged, 'risk-1', 'risk', 'completed', '2026-12-13T10:05:00Z'),
      order(merged, 'spec-1', 'spec', 'completed', '2026-12-13T09:30:00Z'),
    ]),
    group('evidence', [
      item(node('evidence', 'artifact-manifest', 'singlestore-duplicate-merge-conformance-manifest.json')),
      item(node('evidence', 'artifact-run', 'singlestore-duplicate-merge-conformance.log.txt')),
    ]),
    group('indirect_decisions', [
      item(decision('DEC-9', '(1) The memory store serves tests and single-process trials only.'), {
        through: [persistence],
      }),
    ]),
    group(
      'sibling_tasks',
      [item(taskNode('261102-31b2fa', 'Per-call-site database read accounting with pool-stats logging', 'merged'))],
      { total: 64, through: requirement('req-delivery-and-forge', 'GitHub delivery and forge identity', 17) },
    ),
  ],
}

const servingTitles = [
  'Show crate briefing headlines on the crates list and generate briefings after task joins',
  'Add event_shard_key pruning and kind-first filtering to events_columnstore window queries in SingleStore store',
  'CI-1: Add crate insight read, pure computation, and GET /v1/crates/{id}/insight route',
  'Add crate storage, REST routes, task intake, and task filter for Conveyor task crates (CR-1)',
  'Dashboard crates list, crate page, and create-from-crate flow with navigation and tests',
  'Refuse a consolidation branch that a second crate also has',
  'Replace crates list task-count bar and counts with completion pie and hover percentage',
]
// Served newest first: the two tasks that still run are the fourth and the
// ninth, the third has no stored row, and the fifth records no version.
const servingStates: Record<number, string | undefined> = { 2: undefined, 3: 'running', 8: 'awaiting_human' }
const servingRead: RelatedLineage = {
  root: crates,
  limit: 50,
  groups: [
    group(
      'tasks',
      Array.from({ length: 50 }, (_, index) => {
        const id = `2612${String(50 - index).padStart(2, '0')}-crate`
        const state = index in servingStates ? servingStates[index] : index === 6 ? 'closed' : 'merged'
        const label = state ? servingTitles[index % servingTitles.length] : id
        return item(taskNode(id, label, state), index === 4 ? {} : { version: index < 5 ? 9 : 8 })
      }),
      { total: 87 },
    ),
    group('decisions', [
      item(dec164),
      item(dec155),
      item(decision('DEC-125', '(1) The task list keeps one queue order for a workspace.', 'superseded')),
    ]),
    group('sources', [
      item(node('reference_document', 'roadmap', 'Roadmap', { current_version: 31 }), { version: 28 }),
    ]),
    group('origins', [
      item(node('planning_session', 'session-crates', 'Plan crates and the crate pages', { state: 'closed' })),
    ]),
  ],
}

const designRead: RelatedLineage = {
  root: cratesDesign,
  limit: 50,
  groups: [
    group('tasks', [
      item(running, { version: 16 }),
      item(taskNode('261203-7f6cfa', servingTitles[5], 'merged'), { version: 16 }),
      item(taskNode('261121-f68cce', servingTitles[0], 'merged'), { version: 14 }),
      item(taskNode('261119-c5db0a', servingTitles[2], 'merged'), { version: 12 }),
      item(taskNode('261118-a66632', servingTitles[3], 'merged'), { version: 9 }),
      item(taskNode('261118-67fa7c', servingTitles[4], 'closed'), { version: 9 }),
      item(taskNode('261117-aa1c02', servingTitles[6], 'merged'), { version: 7 }),
    ]),
    group('decisions', [item(dec164), item(dec155)]),
    group(
      'paths',
      [
        'internal/crates/**',
        'web/src/components/crate/**',
        'web/src/pages/crate.tsx',
        'internal/store/postgres/migrations/queries/crate_membership_and_requirement_links.sql',
      ].map((path) => item(node('repository_path', `conveyor:${path}`), { owner: cratesDesign })),
    ),
    group('origins', [
      item(node('planning_session', 'session-crates', 'Plan crates and the crate pages', { state: 'closed' })),
    ]),
  ],
}

const decisionRoot = decision(
  'DEC-7',
  '(1) The control plane owns every durable transition. (2) Workers claim orders through leases.',
)
const decisionRead: RelatedLineage = {
  root: decisionRoot,
  limit: 50,
  groups: [
    group('supersedes', [
      item(decision('DEC-4', '(1) Split the control plane from the workers.', 'superseded')),
      item(decision('DEC-1', '(1) Run every stage in one process on the host that serves the API.', 'superseded')),
    ]),
    group('documents', [
      item(design('component-task-lifecycle', 'Task lifecycle: machines, command plane, intake, and policy', 39), {
        version: 39,
      }),
      item(requirement('req-delegated-execution', 'Delegated execution over MCP', 10), { version: 7 }),
    ]),
    group('verdicts', [
      item(node('verdict', 'review:v3', 'Review verdict v3', { outcome: 'approve', review_round: 3, review_seat: 1 }), {
        owner: merged,
      }),
      item(
        node('verdict', 'review:v2', 'Review verdict v2', {
          outcome: 'changes_requested',
          review_round: 2,
          review_seat: 2,
        }),
        { owner: running },
      ),
      item(node('verdict', 'review:v1', 'Review verdict v1', { outcome: 'approve', review_round: 1, review_seat: 1 })),
    ]),
    group('origins', [item(taskNode('261020-abc123', 'Restate worker leases with explicit ownership', 'merged'))]),
  ],
}

const at = '2026-12-13T09:00:00Z'
const version = (key: string, id: string, number: number, title: string) => ({
  [key]: id,
  version: number,
  content: `# ${title}\n\nThis document states what the factory does and which component owns it.`,
  governs: [],
  statements: [],
  origin: 'operator',
  confirmed: true,
  confirmed_at: at,
  workspace: 'demo',
  created_at: at,
})
const designRecord = (record: LineageNode) => ({
  document: {
    id: record.id,
    slug: record.id,
    title: record.label,
    category: 'Components',
    current_version: record.status?.current_version,
    workspace: 'demo',
    created_at: at,
    updated_at: at,
  },
  current_version: version('document_id', record.id, record.status?.current_version ?? 1, record.label ?? ''),
  versions: [],
  pending_versions: [],
  pending_version_count: 0,
  drift: [],
  drift_count: 0,
})
const requirementRecord = (record: LineageNode) => ({
  requirement: {
    id: record.id,
    slug: record.id,
    title: record.label,
    category: '',
    current_version: record.status?.current_version,
    workspace: 'demo',
    created_at: at,
    updated_at: at,
  },
  current_version: version('requirement_id', record.id, record.status?.current_version ?? 1, record.label ?? ''),
  versions: [],
  pending_versions: [],
  pending_version_count: 0,
  serving_blueprints: [],
  serving_tasks: [],
  planning_sessions: [],
  artifacts: [],
  staleness: { delivery_after_intent: false, partial_evaluation: false, deliveries: [], active_drift: [] },
  confirmation_eligible: false,
})

type Answer = (route: Route, url: URL) => Promise<void> | void

// Serves the shell and the five records' pages. `lineage` answers the related
// and impact reads, and `sent` holds every explorer request.
async function serve(page: Page, lineage: Answer, artifact: Answer = (route) => route.abort()) {
  const sent: string[] = []
  await page.addInitScript(() => localStorage.setItem('conveyor-workspace', 'demo'))
  await page.route('**/v1/**', async (route) => {
    const url = new URL(route.request().url())
    const path = decodeURIComponent(url.pathname)
    if (path.startsWith('/v1/lineage/') || path.startsWith('/v1/artifacts/')) {
      sent.push(`${path}?${url.searchParams}`)
      return await (path.startsWith('/v1/lineage/') ? lineage : artifact)(route, url)
    }
    if (path === '/v1/workspaces') return route.fulfill({ json: [{ id: 'demo', name: 'Demo' }] })
    if (path === '/v1/me')
      return route.fulfill({ json: callerIdentity({ id: 'usr_operator', role: 'operator' }, route.request()) })
    if (path === '/v1/workspace') return route.fulfill({ json: { workspace: 'demo', repos: ['conveyor'] } })
    if (path.endsWith('/events/stream')) return route.fulfill({ status: 204 })
    if (path.endsWith('/events'))
      return route.fulfill({ json: { events: [], total: 0, limit: 50, offset: 0, snapshot_id: 0 } })
    const activity = path.match(/^\/v1\/tasks\/([^/]+)\/activity$/)
    if (activity) {
      const record = [running, merged, ...runningRead.groups[1].items.map((entry) => entry.node)].find(
        (entry) => entry.id === activity[1],
      )
      return route.fulfill({
        json: {
          task: {
            id: activity[1],
            workspace: 'demo',
            source: 'api',
            title: record?.label ?? activity[1],
            body: 'The crate branch must fall behind its base before Conveyor updates it.',
            class: 'feature',
            repo: 'conveyor',
            base_branch: 'main',
            branch: `conveyor/task-${activity[1]}`,
            state: record?.status?.state ?? 'queued',
            next_stage: 'implement',
            plan_state: 'completed',
            created_at: at,
            updated_at: at,
          },
          jobs: [],
          events: [],
          interventions: [],
          work_orders: [],
          pending_plan_revision: null,
        },
      })
    }
    if (path.endsWith('/next-action'))
      return route.fulfill({
        json: {
          task_id: path.split('/')[3],
          kind: 'working',
          actor: 'agent',
          judgment: false,
          label: 'Working',
          summary: 'An agent works on this task.',
          choices: [],
          blocks: [],
          deadline: null,
          as_of: at,
        },
      })
    if (path === '/v1/requirements') return route.fulfill({ json: [requirementRecord(crates)] })
    if (path === `/v1/requirements/${crates.id}`) return route.fulfill({ json: requirementRecord(crates) })
    if (path === '/v1/system-designs') return route.fulfill({ json: [designRecord(cratesDesign)] })
    if (path === `/v1/system-designs/${cratesDesign.id}`) return route.fulfill({ json: designRecord(cratesDesign) })
    if (path === '/v1/decisions')
      return route.fulfill({
        json: [
          {
            id: decisionRoot.id,
            statement: decisionRoot.label,
            context: 'Two writers raced on one task row.',
            alternatives_rejected: '',
            status: 'confirmed',
            origin: 'operator',
            confirmed_by: 'user:operator',
            confirmed_at: at,
            sweep: { clean: true, entries: [] },
            workspace: 'demo',
            created_at: at,
          },
        ],
      })
    if (path === '/v1/decision-citations') return route.fulfill({ json: { items: [] } })
    return route.fulfill({ json: [] })
  })
  return sent
}

async function openExplorer(page: Page, path: string) {
  await page.goto(path)
  await page.getByRole('button', { name: 'Knowledge explorer' }).click()
  return page.getByRole('dialog', { name: 'Knowledge explorer' })
}

const section = (panel: Locator, name: string) => panel.getByRole('region', { name, exact: true })
const rows = (list: Locator) => list.getByRole('listitem')

// ---- Tests -------------------------------------------------------------------

test('a running task groups its related records by relationship (AC-3.1, AC-3.3, AC-3.4, AC-3.6)', async ({
  page,
  browser,
}) => {
  checkValues()
  let artifact: Answer = (route) => route.fulfill({ status: 503, json: { error: 'artifact store is offline' } })
  const sent = await serve(
    page,
    (route) => route.fulfill({ json: runningRead }),
    (route, url) => artifact(route, url),
  )
  await page.goto(`/w/demo/tasks/${running.id}/full`)
  const trigger = page.getByRole('button', { name: 'Knowledge explorer' })
  await expect(trigger).toBeVisible()
  expect(sent).toEqual([])
  await trigger.click()
  const panel = page.getByRole('dialog', { name: 'Knowledge explorer' })
  await expect(panel.getByRole('heading', { level: 3 })).toHaveText([
    'Waiting on this',
    'Depends on',
    'Serves',
    'Governed by',
    'Delivery',
    'Evidence',
    'Came from',
    'Further out',
  ])
  expect(sent).toEqual([`/v1/lineage/task/${running.id}/related?limit=50&workspace_id=demo`])

  // Unfinished work comes first with a badge, then the served order. A task
  // with no stored row shows its ID and says that its state is missing.
  const waiting = section(panel, 'Waiting on this')
  await expect(waiting.locator('[data-count]')).toHaveText('4 tasks')
  await expect(rows(waiting)).toHaveText([
    /^Phase 5\.5 .*Awaiting human$/,
    /^Phase 5\.1 .*Queued$/,
    /^Dashboard crates list.*Merged$/,
    /^261215-loststate not returned$/,
  ])
  await expect(waiting.locator('[data-state]')).toHaveText(['Merged', 'state not returned'])

  // The displayed task is no row of its own. Its plan and orders lead to it.
  await expect(panel.getByRole('list', { name: 'Waiting on this' }).getByText(running.label ?? '')).toHaveCount(0)
  for (const [name, href] of [
    [/^Phase 5\.5/, '/w/demo/tasks/261215-5d4382/full'],
    [/^Crates v8, current v9$/, '/w/demo/requirements?requirement=req-crates&target=8'],
    [/^Git delivery.*v41$/, '/w/demo/system-design?document=component-git-delivery'],
    [/^Crates: records.*v15, current v16$/, '/w/demo/system-design?document=component-crates&target=15'],
    [/^kidus-tiliksew\/conveyor#1871/, 'https://github.com/kidus-tiliksew/conveyor/pull/1871'],
    [/^Phase 5\.4.*v2 Approved$/, `/w/demo/blueprints/${running.id}`],
    [/^Phase 5: throughput/, '/w/demo/planning?session=session-5'],
  ] as const)
    await expect(panel.getByRole('link', { name })).toHaveAttribute('href', href)
  await expect(panel.getByRole('link', { name: /^kidus-tiliksew\/conveyor#1871/ })).toHaveAttribute(
    'rel',
    'noopener noreferrer',
  )

  // One line for the orders names the newest result, and opens oldest first.
  const line = panel.getByRole('button', { name: /^7 work orders, 2 reviews/ })
  await expect(line).toHaveText('7 work orders, 2 reviewsIn progress')
  await expect(line).toHaveAttribute('aria-expanded', 'false')
  await line.click()
  const orders = rows(panel.getByRole('list', { name: 'Work orders, oldest first' }))
  await expect(orders).toHaveText([
    /^PlanCompleted/,
    /^Risk checkCompleted/,
    /^ImplementCompleted/,
    /^ReviewChanges requestedRound 1, seat 1 · /,
    /^ImplementCompleted/,
    /^ReviewChanges requestedRound 2, seat 1 · /,
    /^ImplementIn progress/,
  ])
  await expect(orders.first().locator('time')).toHaveAttribute('datetime', '2026-12-15T05:40:00Z')
  await expect(orders.first().getByRole('link')).toHaveAttribute('href', `/w/demo/tasks/${running.id}/full`)

  // Further out comes last, collapsed, and names what each list came through.
  const further = section(panel, 'Further out')
  await expect(further.getByRole('button')).toHaveText([
    '3 decisions behind those documents: Crates (requirement), Crates (System Design), Git delivery, worktrees, and the GitHub REST boundary',
    '12 other tasks also serve Crates',
  ])
  await further.getByRole('button', { name: /^3 decisions/ }).click()
  await expect(rows(further)).toHaveText([
    /^DEC-164 Workspaces may opt in.*Cited by Crates \(requirement\), Crates \(System Design\)In force$/,
    /^DEC-155 A crate is a workspace record.*Cited by CratesIn force$/,
    /^DEC-84 A session records.*Cited by Git delivery.*Superseded$/,
  ])
  await expect(further.getByRole('link', { name: /^DEC-164/ })).toHaveAttribute('href', '/w/demo/decisions/DEC-164')
  await further.getByRole('button', { name: /^3 decisions/ }).click()
  await further.getByRole('button', { name: /^12 other/ }).click()
  await expect(rows(further)).toHaveText([/Parked$/, /Merged$/])
  await expect(further).toContainText('This list shows 2 of 12 tasks.')
  expect(sent).toHaveLength(1)

  // A failed download says so in its own row and leaves every list as it was.
  const evidence = section(panel, 'Evidence')
  const download = evidence.getByRole('button', { name: /clean-rebase-refusal/ })
  await download.click()
  await expect(evidence.getByRole('alert')).toHaveText('artifact store is offline')
  await expect(panel.getByRole('heading', { level: 3 })).toHaveCount(8)
  await expect(download).toBeFocused()
  expect(sent.slice(1)).toEqual(['/v1/artifacts/artifact-log?workspace_id=demo'])

  // A download that is still pending when the panel closes saves no file.
  let release = () => {}
  artifact = async (route) => {
    await new Promise<void>((resolve) => {
      release = resolve
    })
    await route.fulfill({ body: 'late' }).catch(() => {})
  }
  let saved = 0
  page.on('download', () => saved++)
  await download.click()
  await expect(download).toContainText('Downloading…')
  await expect(download).toBeDisabled()
  await page.keyboard.press('Escape')
  await expect(panel).toHaveCount(0)
  await expect(trigger).toBeFocused()
  release()
  artifact = (route) => route.fulfill({ body: 'log', contentType: 'application/octet-stream' })
  await trigger.click()
  const finished = page.waitForEvent('download')
  await panel.getByRole('button', { name: /clean-rebase-refusal/ }).click()
  expect((await finished).suggestedFilename()).toBe('artifact-log')
  expect(saved).toBe(1)

  await captureScreens(browser)
})

test('a requirement lists its tasks with versions, a partial total, and an impact read on demand (AC-3.4, AC-3.6)', async ({
  browser,
}) => {
  // A phone with a coarse pointer, so the same run proves the touch heights.
  const context = await browser.newContext({ viewport: { width: 375, height: 812 }, hasTouch: true, isMobile: true })
  const page = await context.newPage()
  const impactItem = {
    version: 7,
    version_status: 'superseded',
    relation: 'serves',
    task: taskNode('261118-a66632', servingTitles[3]),
    task_state: 'merged',
    created_by_event_id: 41,
  }
  const impacts = [
    { status: 503, json: { error: 'impact read is offline' } },
    { json: { items: [impactItem], total: 3, truncated: true, exhaustion_reasons: ['merged_ranges'] } },
    { json: { items: [], total: 0, truncated: false } },
  ]
  const sent = await serve(page, (route, url) =>
    route.fulfill(url.pathname.endsWith('/impact') ? (impacts.shift() ?? { status: 500 }) : { json: servingRead }),
  )
  const panel = await openExplorer(page, `/w/demo/requirements?requirement=${crates.id}`)
  const tasks = section(panel, 'Tasks that serve it')
  const list = panel.getByRole('list', { name: 'Tasks that serve it' })
  await expect(tasks.locator('[data-count]')).toHaveText('87 tasks')
  await expect(rows(list)).toHaveText([
    /v9Running$/,
    /v8Awaiting human$/,
    /v9Merged$/,
    /v9Merged$/,
    /^261248-cratev9state not returned$/,
    /[^v\d]Merged$/,
  ])
  await expect(tasks).not.toContainText('This list shows')
  await tasks.getByRole('button', { name: 'Show 44 more' }).click()
  await expect(rows(list)).toHaveCount(50)
  await expect(tasks).toContainText('This list shows 50 of 87 tasks.')
  await expect(tasks.getByRole('button', { name: 'Show fewer' })).toBeFocused()
  await expect(panel.getByRole('link', { name: /^Roadmap/ })).toHaveAttribute(
    'href',
    '/w/demo/requirements#reference-roadmap-v28',
  )
  const related = `/v1/lineage/requirement/${crates.id}/related?limit=50&workspace_id=demo`
  expect(sent).toEqual([related])

  // The impact read runs only when asked. Its failure leaves the list alone.
  const impact = section(panel, 'Merged on an older version')
  await tasks.getByRole('button', { name: 'Show work merged on an older version' }).click()
  await expect(impact.getByRole('alert')).toHaveText('impact read is offline')
  await expect(rows(list)).toHaveCount(50)
  await impact.getByRole('button', { name: 'Retry' }).click()
  await expect(rows(impact)).toHaveText([/^Add crate storage.*v7 superseded · Merged$/])
  await expect(impact).toContainText('Showing 1 of 3.')
  await expect(impact).toContainText('The impact read was bounded by the merged-range limit.')
  const impactRead = `/v1/lineage/requirement/${crates.id}/impact?outdated=true&limit=100&workspace_id=demo`
  expect(sent).toEqual([related, impactRead, impactRead])

  // Every row and control is at least 44 px high, and nothing scrolls sideways.
  await waitForSheetSettled(panel)
  const short = await panel
    .locator('a, button')
    .evaluateAll((controls) =>
      controls
        .filter((control) => control.getBoundingClientRect().height < 44)
        .map((control) => `${control.textContent} ${control.getBoundingClientRect().height}`),
    )
  expect(short).toEqual([])
  expect(await panel.evaluate((element) => element.scrollWidth <= element.clientWidth)).toBe(true)

  await panel.getByRole('button', { name: 'Close Knowledge explorer' }).click()
  await page.getByRole('button', { name: 'Knowledge explorer' }).click()
  await tasks.getByRole('button', { name: 'Show work merged on an older version' }).click()
  await expect(impact).toContainText('No merged work was built on an older version.')
  await context.close()
  await checkLongWords(browser)
})

test('a failed read keeps its message through Retry, and a late answer changes nothing (AC-3.2)', async ({ page }) => {
  checkReadStates()
  const other = runningRead.groups[1].items[1].node
  const waiting: Array<(answer: Parameters<Route['fulfill']>[0]) => Promise<void>> = []
  const sent = await serve(page, (route) => {
    waiting.push((answer) => route.fulfill(answer).catch(() => {}))
  })
  const answer = async (body: Parameters<Route['fulfill']>[0]) => {
    await expect.poll(() => waiting.length).toBeGreaterThan(0)
    await waiting.shift()?.(body)
  }
  const refocus = () =>
    page.evaluate(() => {
      document.dispatchEvent(new Event('visibilitychange'))
      window.dispatchEvent(new Event('focus'))
      window.dispatchEvent(new Event('online'))
    })
  const empty = { json: { root: running, limit: 50, groups: [] } }
  const panel = await openExplorer(page, `/w/demo/tasks/${running.id}/full`)
  await expect(panel.getByRole('status', { name: 'Loading Knowledge explorer' })).toBeVisible()
  await answer({ status: 500, json: { error: 'lineage store is offline' } })
  await expect(panel.getByRole('alert')).toHaveText('lineage store is offline')
  await refocus()
  expect(sent).toHaveLength(1)

  await panel.getByRole('button', { name: 'Retry' }).click()
  await expect(panel.getByRole('button', { name: 'Retrying…' })).toBeDisabled()
  await expect(panel.getByRole('alert')).toHaveText('lineage store is offline')
  await answer(empty)
  await expect(panel.getByText('Nothing is linked to this record yet.')).toBeVisible()
  await expect(panel.getByRole('alert')).toHaveCount(0)
  // The focused Retry left the page, so focus moved to the panel's heading.
  await expect(panel.getByRole('heading', { name: 'Knowledge explorer' })).toBeFocused()
  await refocus()
  expect(sent).toHaveLength(2)

  // Each opening reads again. A late answer to a closed panel shows nowhere.
  const trigger = page.getByRole('button', { name: 'Knowledge explorer' })
  await page.keyboard.press('Escape')
  await trigger.click()
  await expect.poll(() => waiting.length).toBe(1)
  await page.keyboard.press('Escape')
  await trigger.click()
  await expect.poll(() => waiting.length).toBe(2)
  await answer(empty)
  await expect(panel.getByRole('status', { name: 'Loading Knowledge explorer' })).toBeVisible()
  await answer({ json: runningRead })
  await expect(section(panel, 'Waiting on this')).toBeVisible()
  expect(sent).toHaveLength(4)

  // Another record in the open panel starts over. The first visit loads its
  // page, so the panel goes with it. The second keeps the panel open.
  const openOther = () =>
    section(panel, 'Waiting on this')
      .getByRole('link', { name: /^Phase 5\.5/ })
      .click()
  await openOther()
  await expect(page.getByRole('heading', { level: 1, name: other.label })).toBeVisible()
  await expect(panel).toHaveCount(0)
  await page.goBack()
  await trigger.click()
  await answer({ json: runningRead })
  await openOther()
  await expect(panel.getByRole('status', { name: 'Loading Knowledge explorer' })).toBeVisible()
  await expect(panel.getByRole('heading', { level: 3 })).toHaveCount(0)
  await expect(panel.getByRole('heading', { name: 'Knowledge explorer' })).toBeFocused()
  await answer({ json: { root: other, limit: 50, groups: [group('depends_on', [item(running)])] } })
  await expect(panel.getByRole('heading', { level: 3 })).toHaveText(['Depends on'])
  expect(sent.slice(4)).toEqual([
    `/v1/lineage/task/${running.id}/related?limit=50&workspace_id=demo`,
    `/v1/lineage/task/${other.id}/related?limit=50&workspace_id=demo`,
  ])
})

// ---- Tables ------------------------------------------------------------------

// The state table of the three requests: each state against a late success, a
// late failure, a close, an opening after the close, and another record. A
// close and another record both reset the request.
function checkReadStates() {
  const kinds: Record<ReadKind, string[]> = {
    related: ['Loading Knowledge explorer', 'Loading Knowledge explorer', 'Retry', 'Retrying…', ''],
    impact: ['Show work merged on an older version', 'Reading merged work…', 'Retry', 'Retrying…', ''],
    download: ['Download', 'Downloading…', 'Download', 'Downloading…', 'Download'],
  }
  const ask = { type: 'ask' } as const
  const run = (...events: Array<ReadEvent<string>>) =>
    events.reduce<ReadState<string>>((state, event) => nextRead(state, event), idleRead)
  const failed: ReadEvent<string> = { type: 'failed', attempt: 1, error: 'offline' }
  const states = {
    idle: run(),
    loading: run(ask),
    failed: run(ask, failed),
    retrying: run(ask, failed, ask),
    loaded: run(ask, { type: 'succeeded', attempt: 1, data: 'first' }),
  }
  for (const [kind, text] of Object.entries(kinds) as Array<[ReadKind, string[]]>) {
    Object.entries(states).forEach(([name, state], index) => {
      const row = `${kind} ${name}`
      expect(state.status, row).toBe(name)
      expect(readText[kind][state.status], row).toBe(text[index])
      // An answer to an older request changes nothing.
      const late = state.attempt - 1
      expect(nextRead(state, { type: 'succeeded', attempt: late, data: 'late' }), `${row}, late success`).toBe(state)
      expect(nextRead(state, { type: 'failed', attempt: late, error: 'late' }), `${row}, late failure`).toBe(state)
      // A close or another record clears the answer and the message. The old
      // request's own answer is then late too.
      const closed = nextRead(state, { type: 'reset' })
      expect(closed, `${row}, closed`).toEqual({ status: 'idle', attempt: state.attempt + 1 })
      const own = { attempt: state.attempt }
      expect(nextRead(closed, { type: 'succeeded', ...own, data: 'late' }), `${row}, closed, success`).toBe(closed)
      expect(nextRead(closed, { type: 'failed', ...own, error: 'late' }), `${row}, closed, failure`).toBe(closed)
      // The next opening asks afresh and still ignores the old answer.
      const reopened = nextRead(closed, ask)
      expect(reopened, `${row}, reopened`).toEqual({ status: 'loading', attempt: state.attempt + 2 })
      expect(nextRead(reopened, { type: 'succeeded', ...own, data: 'late' }), `${row}, reopened, late`).toBe(reopened)
      // A second click while a request runs sends nothing.
      if (isPending(state)) expect(nextRead(state, ask), `${row}, asked twice`).toBe(state)
    })
  }
  expect(states.retrying.error).toBe('offline')
}

// Titles, words, counts, order, and destinations, one row for each case.
function checkValues() {
  const none = { type: 'unavailable' }
  const doc = design('d', 'Crates: records: reads', 4)
  const cases: Array<[name: string, actual: unknown, expected: unknown]> = [
    // Titles and fallbacks.
    ['first colon only', rowTitle(doc), { text: 'Crates', rest: ': records: reads', full: 'Crates: records: reads' }],
    ['no colon', rowTitle(design('d', 'Review')), { text: 'Review', full: 'Review' }],
    ['requirement colon', rowTitle(requirement('r', 'A: b')).rest, undefined],
    ['leading clause', rowTitle(decision('DEC-9', '(1) Keep. (2) Go.')).text, 'Keep. (2) Go.'],
    ['later clause', rowTitle(decision('DEC-9', 'Keep (1) all.')).text, 'Keep (1) all.'],
    ['no statement', rowTitle(decision('DEC-9', 'Decision DEC-9')), { id: 'DEC-9', text: '', full: 'DEC-9' }],
    ['blank label', rowTitle(node('evidence', 'artifact-1', '  ')).text, 'artifact-1'],
    ['verdict', rowTitle(node('verdict', 'v', 'Review by Ada', { outcome: 'approve' })).text, 'Approved'],
    ['verdict, no outcome', rowTitle(node('verdict', 'v1', 'Review by Ada')).text, 'v1'],
    [
      'commit IDs',
      rowTitle(node('commit_range', 'r', `Commit range o/r@${'a1'.repeat(20)}..${'b2'.repeat(20)}`)).text,
      'o/r@a1a1a1a1..b2b2b2b2',
    ],
    // Versions.
    ['linked and current', versionText(item(doc, { version: 2 })), 'v2, current v4'],
    ['linked is current', versionText(item(doc, { version: 4 })), 'v4'],
    ['current only', versionText(item(doc)), 'current v4'],
    ['linked only', versionText(item(taskNode('t', 'T', 'merged'), { version: 3 })), 'v3'],
    ['no version', versionText(item(taskNode('t', 'T', 'merged'))), ''],
    // States.
    ['merged is plain', rowState(taskNode('t', 'T', 'merged')), { text: 'Merged' }],
    ['unknown task state', rowState(taskNode('t', 'T', 'on_hold')), { text: 'On hold', badge: 'default' }],
    ['missing task row', rowState(taskNode('t', 't')), { text: 'state not returned' }],
    ['missing document row', rowState(node('requirement', 'r')), { text: 'state not returned' }],
    ['missing decision row', rowState(node('decision', 'DEC-1')), { text: 'state not returned' }],
    ['archived', rowState(node('requirement', 'r', 'R', { archived: true })), { text: 'Archived' }],
    ['a path has no state', rowState(node('repository_path', 'p')), undefined],
    ['verdict detail', rowDetail('verdicts', decisionRead.groups[2].items[0]), `Round 3, seat 1 · ${merged.label}`],
    // Destinations.
    [
      'bundle without session',
      rowDestination(item(node('planning_bundle', 'b'))),
      { ...none, reason: 'The response did not name the planning session.' },
    ],
    [
      'verdict without task',
      rowDestination(item(node('verdict', 'v'))),
      { ...none, reason: 'The response did not name the task.' },
    ],
    [
      'path without document',
      rowDestination(item(node('repository_path', 'p'))),
      { ...none, reason: 'The response did not name the document.' },
    ],
    [
      'path with document',
      rowDestination(item(node('repository_path', 'p'), { owner: doc })),
      { type: 'design', id: 'd', target: undefined },
    ],
    [
      'reference without version',
      rowDestination(item(node('reference_document', 'r'))),
      { ...none, reason: 'The response did not include a reference version.' },
    ],
    [
      'dot segment',
      rowDestination(item(node('pull_request', '../conveyor#1'))),
      { ...none, reason: 'The GitHub address is invalid.' },
    ],
    [
      'bad range',
      rowDestination(item(node('commit_range', 'o/r@main..dev'))),
      { ...none, reason: 'The GitHub address is invalid.' },
    ],
    [
      'range',
      rowDestination(item(node('commit_range', 'o/r@aaaaaaa..bbbbbbb'))),
      { type: 'external', href: 'https://github.com/o/r/compare/aaaaaaa...bbbbbbb' },
    ],
    ['blank ID', rowDestination(item(node('task', ' '))), { ...none, reason: 'The record has no valid ID.' }],
    ['not a DEC-n', rowDestination(item(node('decision', 'x'))), { ...none, reason: 'The record has no valid ID.' }],
  ]
  // Counts.
  const tasks = (shown: number, total = shown, total_capped = false) =>
    group(
      'tasks',
      Array.from({ length: shown }, (_, index) => item(taskNode(`t${index}`, 'T', 'merged'))),
      {
        total,
        total_capped,
      },
    )
  // The rows and the control are those of the list before it is opened.
  const closed = (list: RelatedGroup) => [listRows(list, false).rows.length, listRows(list, false).control]
  for (const [list, count, partial, shown, control] of [
    [tasks(1), '1 task', '', 1, ''],
    [tasks(6), '6 tasks', '', 6, ''],
    [tasks(7), '7 tasks', '', 6, 'Show 1 more'],
    [tasks(9), '9 tasks', '', 6, 'Show 3 more'],
    [tasks(50, 87), '87 tasks', 'This list shows 50 of 87 tasks.', 6, 'Show 44 more'],
    [tasks(50, 87, true), 'at least 87 tasks', 'This list shows 50 of at least 87 tasks.', 6, 'Show 44 more'],
    [tasks(4, 4, true), 'at least 4 tasks', '', 4, ''],
  ] as const)
    cases.push([
      `count ${count}`,
      [countText(list), partialText(list), ...closed(list)],
      [count, partial, shown, control],
    ])
  cases.push([
    'seven, opened',
    [listRows(tasks(7), true).rows.length, listRows(tasks(7), true).control],
    [7, 'Show fewer'],
  ])
  // Work orders.
  const owner = taskNode('t', 'T', 'running')
  const when = '2026-12-01T10:00:00Z'
  for (const [stage, state, verdict, label, result] of [
    ['spec', 'completed', undefined, 'Plan', 'Completed'],
    ['risk', 'timed_out', undefined, 'Risk check', 'Timed out'],
    ['verify', 'stale', undefined, 'Verify', 'Out of date'],
    ['implement', 'submitted', undefined, 'Implement', 'Submitted'],
    ['deploy', 'cancelled', undefined, 'Deploy', 'Cancelled'],
    ['review', 'completed', 'approved', 'Review', 'Approved'],
    ['review', 'completed', 'needs_operator', 'Review', 'Needs operator'],
    ['review', 'claimed', 'approve', 'Review', 'In progress'],
    ['review', 'queued', undefined, 'Review', 'Queued'],
  ] as const) {
    const entry = order(owner, 'o', stage, state, when, verdict ? [verdict, 1, 1] : undefined)
    cases.push([`order ${stage} ${state}`, [orderStageText(entry), orderResultText(entry)], [label, result]])
  }
  const lostOrder = item(node('work_order', 't-lost-1'), { owner })
  const orders = mergedRead.groups.find((entry) => entry.relation === 'work_orders') ?? group('work_orders', [])
  const openNewest = group('work_orders', [order(owner, 'r2', 'review', 'queued', when), ...orders.items])
  cases.push(
    ['order without row', [orderStageText(lostOrder), orderResultText(lostOrder)], ['t-lost-1', 'Result not returned']],
    ['order without time', orderTime({ ...lostOrder, linked_at: '0001-01-01T00:00:00Z' }), undefined],
    ['orders line', [ordersText(orders), orderResultText(orders.items[0])], ['8 work orders, 3 reviews', 'Approved']],
    ['open newest order', orderResultText(openNewest.items[0]), 'Queued'],
    ['one order', ordersText(group('work_orders', [order(owner, 'i', 'implement', 'claimed', when)])), '1 work order'],
    ['partial orders', ordersText({ ...orders, total: 87 }), '87 work orders, 3 reviews in the 8 shown'],
    [
      'capped orders',
      ordersText({ ...orders, total: 87, total_capped: true }),
      'At least 87 work orders, 3 reviews in the 8 shown',
    ],
  )
  // Further out.
  const sibling = (total: number, total_capped = false) => ({
    ...tasks(1, total, total_capped),
    relation: 'sibling_tasks',
    through: crates,
  })
  cases.push(
    ['siblings', furtherOutText(sibling(12), running).text, '12 other tasks also serve Crates'],
    ['one sibling', furtherOutText(sibling(1), running).text, '1 other task also serves Crates'],
    ['capped siblings', furtherOutText(sibling(12, true), running).text, 'At least 12 other tasks also serve Crates'],
    ['verdicts', furtherOutText(decisionRead.groups[2], decisionRoot).text, '3 verdicts cite or flag DEC-7'],
  )
  // Sections: headings by root, repeated siblings, unknown relations, and the root.
  const headings = (root: LineageNode, ...groups: RelatedGroup[]) =>
    relatedSections(root, groups).map((entry) => [entry.heading, entry.groups.length])
  cases.push(
    ['running root', headings(running, group('needed_by', [item(merged)])), [['Waiting on this', 1]]],
    ['merged root', headings(merged, group('needed_by', [item(running)])), [['Built on by', 1]]],
    ['closed root', headings(taskNode('c', 'C', 'closed'), group('needed_by', [item(running)])), [['Built on by', 1]]],
    ['design tasks', headings(cratesDesign, tasks(1)), [['Tasks it governs', 1]]],
    ['two siblings', headings(running, sibling(3), { ...sibling(4), through: undefined }), [['Further out', 2]]],
    ['unknown relation', headings(running, group('consulted', [item(merged)])), []],
    ['only the root', headings(running, group('sibling_tasks', [item(running)])), []],
    ['root not counted', relatedSections(running, runningRead.groups).at(-1)?.groups[1].total, 12],
    [
      'unfinished first',
      orderItems(runningRead.groups[1].items).map((entry) => entry.node.status?.state),
      ['awaiting_human', 'queued', 'merged', undefined],
    ],
  )
  for (const [name, actual, expected] of cases) expect(actual, name).toEqual(expected)
}

// Every place of the panel that prints text from a record or from the server,
// with one 80-letter word in it at 375 px, before and after its list opens.
// The inner element scrolls, so its width is the one that counts. Headings and
// the sentences about a missing destination are fixed text, and a count holds
// only a number, so those rows take the longest value they can show.
async function checkLongWords(browser: Browser) {
  const shots = process.env.CONVEYOR_SCREENSHOT_DIR
  const word = 'W'.repeat(80)
  const most = Number.MAX_SAFE_INTEGER
  const when = '2026-12-01T10:00:00Z'
  const short = taskNode('t-short', 'Short', 'merged')
  const through = requirement('req-long', word)
  const seven = Array.from({ length: 7 }, (_, index) => item(taskNode(`t${index}`, `Task ${index}`, 'merged')))
  const impactOf = (rest: object) => ({
    json: {
      items: [{ version: 7, relation: 'serves', task: short, task_state: 'merged', created_by_event_id: 1, ...rest }],
      total: 1,
      truncated: false,
    },
  })
  const offline = { status: 503, json: { error: word } }
  interface Place {
    groups?: RelatedGroup[]
    root?: LineageNode
    related?: Parameters<Route['fulfill']>[0]
    other?: Parameters<Route['fulfill']>[0]
    open?: RegExp
    shows: string | RegExp
  }
  const impact = { root: crates, groups: [group('tasks', [item(short)])], open: /^Show work merged/ }
  const places: Record<string, Place> = {
    'section-count': {
      groups: [group('needed_by', seven, { total: most, total_capped: true })],
      open: /^Show 1 more$/,
      shows: `This list shows 7 of at least ${most} tasks.`,
    },
    'row-title': { groups: [group('needed_by', [item(taskNode('t', word, 'merged'))])], shows: word },
    'row-state-badge': {
      groups: [group('needed_by', [item(taskNode('t', 'Short', word), { version: 8 })])],
      shows: `v8${word}`,
    },
    'row-state-plain': {
      groups: [group('plan', [item(node('blueprint', 't', 'Short', { state: word }), { version: 2 })])],
      shows: `v2${word}`,
    },
    'row-detail-document': {
      groups: [group('indirect_decisions', [item(decision('DEC-1', 'Short.'), { through: [through] })])],
      open: /^1 decision behind/,
      shows: `Cited by ${word}`,
    },
    'row-detail-task': {
      root: decisionRoot,
      groups: [
        group('verdicts', [
          item(node('verdict', 'v', 'v', { outcome: 'approve', review_round: 1 }), { owner: taskNode('t', word) }),
        ]),
      ],
      open: /^1 verdict/,
      shows: `Round 1 · ${word}`,
    },
    'disclosure-line': {
      groups: [group('sibling_tasks', [item(short)], { through })],
      open: /^1 other task/,
      shows: `1 other task also serves ${word}`,
    },
    'work-order-result': {
      groups: [group('work_orders', [order(running, 'o', 'review', word, when)])],
      open: /^1 work order/,
      shows: `Review${word}`,
    },
    'work-order-stage': {
      groups: [group('work_orders', [order(running, 'o', word, 'completed', when)])],
      open: /^1 work order/,
      shows: `${word}Completed`,
    },
    'evidence-name': { groups: [group('evidence', [item(node('evidence', 'a', word))])], shows: word },
    'evidence-error': {
      groups: [group('evidence', [item(node('evidence', 'a', 'run.log'))])],
      other: offline,
      open: /^run\.log/,
      shows: word,
    },
    'read-failure': { related: offline, shows: word },
    'impact-failure': { ...impact, other: offline, shows: word },
    'impact-title': { ...impact, other: impactOf({ task: taskNode('t', word) }), shows: word },
    'impact-version-status': { ...impact, other: impactOf({ version_status: word }), shows: `v7 ${word}` },
    'impact-task-state': { ...impact, other: impactOf({ task_state: word }), shows: ` · ${word}` },
    'impact-reason': {
      ...impact,
      other: { json: { items: [], total: 0, truncated: true, exhaustion_reasons: [word] } },
      shows: `bounded by ${word}.`,
    },
    'no-destination': {
      groups: [group('origins', [item(node('planning_bundle', 'b', 'Short'))])],
      shows: 'The response did not name the planning session.',
    },
  }
  let place: Place = { shows: '' }
  const context = await browser.newContext({ viewport: { width: 375, height: 812 } })
  const page = await context.newPage()
  await serve(
    page,
    (route, url) =>
      route.fulfill(
        url.pathname.endsWith('/impact')
          ? place.other
          : (place.related ?? { json: { root: place.root ?? running, limit: 50, groups: place.groups } }),
      ),
    (route) => route.fulfill(place.other),
  )
  await page.goto(`/w/demo/tasks/${running.id}/full`)
  const panel = page.getByRole('dialog', { name: 'Knowledge explorer' })
  const scroller = panel.locator('div.overflow-y-auto').first()
  // Only a title may stop after two lines. Any other text shows in full.
  const cut = () =>
    scroller.evaluate((element) =>
      [...element.querySelectorAll('*')].some(
        (part) =>
          part.clientWidth > 1 &&
          part.scrollHeight > part.clientHeight &&
          getComputedStyle(part).overflowY === 'hidden',
      ),
    )
  const cutPlaces: string[] = []
  const beyond = () => scroller.evaluate((element) => element.scrollWidth - element.clientWidth)
  const wide: Record<string, number[]> = {}
  for (const [name, entry] of Object.entries(places)) {
    place = entry
    await page.getByRole('button', { name: 'Knowledge explorer' }).click()
    await expect(scroller.locator('h3, [role=alert]').first(), name).toBeVisible()
    const widths = [await beyond()]
    // Seven returned tasks show six rows and one control until the list opens.
    if (name === 'section-count')
      await expect(rows(panel.getByRole('list', { name: 'Waiting on this' }))).toHaveCount(6)
    if (entry.open) await panel.getByRole('button', { name: entry.open }).click()
    await expect(scroller, name).toContainText(entry.shows)
    if (entry.open) widths.push(await beyond())
    if (widths.some((width) => width > 0)) wide[name] = widths
    if (await cut()) cutPlaces.push(name)
    if (shots) {
      await waitForSheetSettled(panel)
      await page.screenshot({ path: `${shots}/long-word-${name}-375-light.png`, animations: 'disabled' })
    }
    await page.keyboard.press('Escape')
    await expect(panel).toHaveCount(0)
  }
  expect(wide, 'places that scroll sideways, in px before and after opening').toEqual({})
  expect(cutPlaces, 'places that cut a long word').toEqual(['row-title', 'evidence-name', 'impact-title'])
  await context.close()
}

// ---- Screenshots ---------------------------------------------------------------

// With CONVEYOR_SCREENSHOT_DIR set, the panel is captured on the five records
// at both widths in both themes (AGENTS.md, UI changes get a visual check).
async function captureScreens(browser: Browser) {
  const shots = process.env.CONVEYOR_SCREENSHOT_DIR
  if (!shots) return
  test.setTimeout(300_000)
  const records: Array<[name: string, path: string, read: RelatedLineage, open: RegExp[]]> = [
    ['running-task', `/w/demo/tasks/${running.id}/full`, runningRead, []],
    ['merged-task', `/w/demo/tasks/${merged.id}/full`, mergedRead, [/^8 work orders/]],
    ['requirement', `/w/demo/requirements?requirement=${crates.id}`, servingRead, []],
    ['system-design', `/w/demo/system-design?document=${cratesDesign.id}`, designRead, []],
    ['decision', `/w/demo/decisions/${decisionRoot.id}`, decisionRead, [/^3 verdicts/]],
  ]
  for (const [name, path, read, open] of records)
    for (const [width, height] of [
      [375, 812],
      [1280, 900],
    ])
      for (const theme of ['light', 'dark']) {
        const context = await browser.newContext({ viewport: { width, height } })
        const page = await context.newPage()
        await page.addInitScript((choice) => localStorage.setItem('conveyor-theme', choice), theme)
        await serve(page, (route) => route.fulfill({ json: read }))
        const panel = await openExplorer(page, path)
        await expect(panel.getByRole('heading', { level: 3 }).first()).toBeVisible()
        for (const line of open) await panel.getByRole('button', { name: line }).click()
        await waitForSheetSettled(panel)
        // The panel scrolls inside the page, so the viewport grows until the
        // whole list fits in one image.
        const scroller = panel.locator('div.overflow-y-auto').first()
        const hidden = await scroller.evaluate((element) => element.scrollHeight - element.clientHeight)
        if (hidden > 0) await page.setViewportSize({ width, height: height + hidden })
        await page.mouse.move(0, 0)
        await page.screenshot({ path: `${shots}/${name}-${width}-${theme}.png`, animations: 'disabled' })
        await context.close()
      }
}
