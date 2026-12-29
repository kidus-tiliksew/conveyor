import { expect, type Page, type Request, type TestInfo, test } from '@playwright/test'
import { decisionHeadline, writtenSummary } from '../src/components/decisions/decision-model'
import type { Decision } from '../src/lib/types'
import { fulfillBoardLanes, isBoardLanePath } from './helpers/board-lanes'
import { callerIdentity } from './helpers/caller-identity'

// The Decisions surface and each decision's page
// (req-document-operating-surfaces REQ-7, REQ-8, AC-4.2, REQ-3;
// component-web-decision-surfaces). Every /v1 read is mocked, so these specs
// prove presentation and request composition, not server behaviour.

type DecisionFixture = Record<string, unknown> & { id: string }

const entry = (document_id: string, document_tier: string, status: string) => ({
  decision_id: 'DEC-7',
  superseded_decision_id: 'DEC-4',
  document_id,
  document_tier,
  status,
  detected_by: 'decision.confirmed',
  detected_at: '2026-10-20T10:00:00Z',
})

function demoDecisions(sweepStatus = { alpha: 'open', beta: 'open' }): DecisionFixture[] {
  return [
    {
      id: 'DEC-1',
      statement: 'Run every stage in one process.',
      context: 'The first factory ran on one host.',
      alternatives_rejected: 'Separate services: too much to operate.',
      status: 'superseded',
      origin: 'operator',
      superseded_by: 'DEC-4',
      confirmed_by: 'user:founder',
      confirmed_at: '2026-08-01T09:00:00Z',
      dismissed_at: '0001-01-01T00:00:00Z',
      sweep: { clean: true, entries: [] },
      workspace: 'demo',
      created_at: '2026-08-01T08:00:00Z',
    },
    {
      id: 'DEC-4',
      statement: 'Split the control plane from the workers.',
      context: 'Workers moved to operator machines.',
      alternatives_rejected: 'Keep one process: it cannot reach operator machines.',
      status: 'superseded',
      origin: 'operator',
      supersedes: 'DEC-1',
      superseded_by: 'DEC-7',
      confirmed_by: 'user:founder',
      confirmed_at: '2026-09-01T09:00:00Z',
      sweep: { clean: true, entries: [{ ...entry('req-old', 'requirement', 'auto_cleared'), decision_id: 'DEC-4' }] },
      workspace: 'demo',
      created_at: '2026-09-01T08:00:00Z',
    },
    {
      id: 'DEC-7',
      statement:
        '(1) The control plane owns every durable transition. (2) Workers claim orders through leases. (3) A lost lease returns the order to the queue.',
      context: 'Restates DEC-4 with explicit lease ownership.',
      alternatives_rejected:
        'Workers writing state directly: two writers race. Keeping DEC-4 as written: it named no lease owner. It also left recovery implicit.',
      status: 'confirmed',
      origin: 'implementation_deliberation',
      origin_task_id: '261020-abc123',
      supersedes: 'DEC-4',
      confirmed_by: 'user:operator',
      confirmed_at: '2026-10-20T09:00:00Z',
      dismissed_at: '0001-01-01T00:00:00Z',
      sweep: {
        clean: false,
        entries: [
          entry('req-alpha', 'requirement', sweepStatus.alpha),
          entry('design-beta', 'system_design', sweepStatus.beta),
          entry('ref-overview', 'reference_document', 'auto_cleared'),
        ],
      },
      workspace: 'demo',
      created_at: '2026-10-20T08:00:00Z',
    },
    {
      id: 'DEC-9',
      statement: 'Keep the queue oldest first.\n\n1. A retry keeps its place.\n2. No field reorders work.',
      context: 'Lease renewal must never reorder work.',
      alternatives_rejected: 'A priority field.',
      status: 'confirmed',
      origin: 'operator',
      confirmed_by: 'user:operator',
      confirmed_at: '2026-10-21T09:00:00Z',
      sweep: { clean: true, entries: [] },
      workspace: 'demo',
      created_at: '2026-10-21T08:00:00Z',
    },
    {
      id: 'DEC-12',
      statement: 'Add a per-task autonomy ladder.',
      context: 'Proposed during planning.',
      alternatives_rejected: '',
      status: 'dismissed',
      origin: 'planning_session',
      dismissed_by: 'user:operator',
      dismissed_at: '2026-10-22T09:00:00Z',
      sweep: { clean: true, entries: [] },
      workspace: 'demo',
      created_at: '2026-10-22T08:00:00Z',
    },
    {
      id: 'DEC-40',
      // Starts with (1) but skips (2): one paragraph, not clauses (AC-8.2).
      statement: '(1) Publish the bundle with the web change. (3) Never split it.',
      context: 'The bundle is build output.',
      alternatives_rejected: 'Untracking the bundle.\nBuilding it only in CI.',
      status: 'confirmed',
      origin: 'operator',
      confirmed_by: 'user:operator',
      confirmed_at: '2026-10-23T09:00:00Z',
      sweep: { clean: true, entries: [] },
      workspace: 'demo',
      created_at: '2026-10-23T08:00:00Z',
    },
    {
      id: 'DEC-50',
      statement: 'Add a Decisions page.',
      context: 'Operators cannot find decision records.',
      alternatives_rejected: 'Keep the System Design card.',
      status: 'proposed',
      origin: 'operator',
      sweep: { clean: true, entries: [] },
      workspace: 'demo',
      created_at: '2026-10-29T08:00:00Z',
    },
  ]
}

const demoCitations = {
  items: [
    { decision_id: 'DEC-7', tier: 'requirement', document_id: 'req-alpha', title: 'Alpha requirement', version: 3 },
    { decision_id: 'DEC-7', tier: 'system_design', document_id: 'design-beta', title: 'Beta design', version: 5 },
    { decision_id: 'DEC-40', tier: 'system_design', document_id: 'design-beta', title: 'Beta design', version: 5 },
  ],
}

const otherDecisions: DecisionFixture[] = [
  {
    id: 'DEC-100',
    statement: 'Other workspace choice.',
    context: 'Belongs to Other.',
    alternatives_rejected: '',
    status: 'confirmed',
    origin: 'operator',
    confirmed_at: '2026-10-24T09:00:00Z',
    sweep: { clean: true, entries: [] },
    workspace: 'other',
    created_at: '2026-10-24T08:00:00Z',
  },
]

interface Served {
  requests: Array<{ path: string; workspace: string | null }>
  dismissals: number
  releaseOther?: () => void
}

async function serve(
  page: Page,
  options: { role?: string; holdOther?: boolean; dismissFailsFirst?: boolean; extra?: DecisionFixture[] } = {},
): Promise<Served> {
  const served: Served = { requests: [], dismissals: 0 }
  let sweep = { alpha: 'open', beta: 'open' }
  const otherGate = options.holdOther
    ? new Promise<void>((resolve) => {
        served.releaseOther = resolve
      })
    : Promise.resolve()
  await page.addInitScript(() => localStorage.setItem('conveyor-workspace', 'demo'))
  await page.route('**/v1/**', async (route) => {
    const request: Request = route.request()
    const url = new URL(request.url())
    const workspace = url.searchParams.get('workspace_id') ?? request.headers()['x-workspace-id'] ?? null
    served.requests.push({ path: url.pathname, workspace })
    if (url.pathname === '/v1/workspaces')
      return route.fulfill({
        json: [
          { id: 'demo', name: 'Demo' },
          { id: 'other', name: 'Other' },
        ],
      })
    if (url.pathname === '/v1/me')
      return route.fulfill({ json: callerIdentity({ id: 'usr_operator', role: options.role ?? 'operator' }, request) })
    if (url.pathname === '/v1/workspace') return route.fulfill({ json: { workspace, repos: ['conveyor'] } })
    if (url.pathname === '/v1/decisions') {
      if (workspace === 'other') {
        await otherGate
        return route.fulfill({ json: otherDecisions })
      }
      return route.fulfill({ json: [...demoDecisions(sweep), ...(options.extra ?? [])] })
    }
    if (url.pathname === '/v1/decision-citations')
      return route.fulfill({ json: workspace === 'other' ? { items: [] } : demoCitations })
    if (url.pathname === '/v1/decisions/DEC-7/sweep/requirement/req-alpha/dismiss') {
      expect(request.method()).toBe('POST')
      expect(workspace).toBe('demo')
      served.dismissals++
      if (options.dismissFailsFirst && served.dismissals === 1)
        return route.fulfill({ status: 409, json: { message: 'This flag changed; refresh and try again.' } })
      sweep = { ...sweep, alpha: 'dismissed' }
      return route.fulfill({ json: { ...entry('req-alpha', 'requirement', 'dismissed') } })
    }
    if (url.pathname === '/v1/system-designs') return route.fulfill({ json: [] })
    if (isBoardLanePath(url.pathname)) return fulfillBoardLanes(route)
    return route.fulfill({ json: [] })
  })
  return served
}

const rows = (page: Page) => page.getByRole('list', { name: 'Decisions' }).getByRole('listitem')
// One row, matched by its exact DEC-n badge, so DEC-4 never matches DEC-40.
const row = (page: Page, id: string) => rows(page).filter({ has: page.getByText(id, { exact: true }) })
const rowIds = (page: Page) =>
  rows(page).evaluateAll((items) => items.map((item) => item.querySelector('.font-mono')?.textContent?.trim()))

test('primary navigation places Decisions directly after System Design and opens the surface (AC-4.2)', async ({
  page,
}) => {
  await serve(page)
  await page.goto('/w/demo/')
  const nav = page.getByRole('navigation', { name: 'Primary' })
  // evaluateAll reads the DOM once without waiting, so wait for the rendered
  // entry first. Every entry renders in the same commit, which makes the one
  // read below see the whole order.
  await expect(nav.getByRole('link', { name: 'System Design', exact: true })).toBeVisible()
  const labels = await nav.locator('a').evaluateAll((links) => links.map((link) => link.textContent?.trim()))
  const position = labels.indexOf('System Design')
  expect(labels[position + 1]).toBe('Decisions')
  const entryLink = nav.getByRole('link', { name: 'Decisions', exact: true })
  await expect(entryLink).toHaveAttribute('href', '/w/demo/decisions')
  await entryLink.click()
  await expect(page).toHaveURL(/\/w\/demo\/decisions$/)
  await expect(page.getByRole('heading', { name: 'Decisions', level: 1 })).toBeVisible()
  await expect(entryLink).toHaveAttribute('aria-current', 'page')
})

test('the list orders by DEC-n, filters by state with counts, and shows each row meta line (AC-7.1, AC-7.2)', async ({
  page,
}, testInfo) => {
  await serve(page)
  await page.goto('/w/demo/decisions')
  const filters = page.getByRole('group', { name: 'Filter decisions' })
  await expect(filters.getByRole('button', { name: /In force/ })).toHaveAttribute('aria-pressed', 'true')
  await expect(filters.getByRole('button', { name: /In force/ })).toHaveText('In force3')
  await expect(filters.getByRole('button', { name: /Superseded/ })).toHaveText('Superseded2')
  await expect(filters.getByRole('button', { name: /Dismissed/ })).toHaveText('Dismissed1')
  await expect(filters.getByRole('button', { name: /All/ })).toHaveText('All7')

  // In force is the default: confirmed decisions, highest DEC-n first.
  await expect.poll(() => rowIds(page)).toEqual(['DEC-40', 'DEC-9', 'DEC-7'])
  const dec7 = row(page, 'DEC-7')
  await expect(dec7.getByRole('link')).toHaveAttribute('href', '/w/demo/decisions/DEC-7')
  // A clause-numbered statement shows clause (1) and states the clause count.
  await expect(dec7).toContainText('(1) The control plane owns every durable transition.')
  await expect(dec7).not.toContainText('Workers claim orders through leases.')
  await expect(dec7).toContainText('3 clauses')
  await expect(dec7).toContainText('Cited by 2')
  await expect(dec7).toContainText('Replaces DEC-4')
  await expect(dec7).toContainText('2 still cite DEC-4')
  await expect(dec7.locator('time')).toHaveAttribute('datetime', '2026-10-20T09:00:00Z')
  await expect(row(page, 'DEC-9')).toContainText('Cited by 0')
  // A Markdown-numbered statement shows its opening paragraph without the rules.
  await expect(row(page, 'DEC-9').locator('[data-decision-preview]')).toHaveText('Keep the queue oldest first.')
  // The Playwright report carries both images for the reviewer.
  for (const [width, height] of [
    [375, 812],
    [1280, 900],
  ]) {
    await page.setViewportSize({ width, height })
    await testInfo.attach(`decisions-summary-${width}.png`, {
      body: await page.screenshot({ animations: 'disabled' }),
      contentType: 'image/png',
    })
  }

  await filters.getByRole('button', { name: /Superseded/ }).click()
  await expect(page).toHaveURL(/filter=superseded/)
  await expect.poll(() => rowIds(page)).toEqual(['DEC-4', 'DEC-1'])
  const dec4 = row(page, 'DEC-4')
  await expect(dec4).toContainText('Replaces DEC-1')
  await expect(dec4).toContainText('Replaced by DEC-7')
  await expect(dec4).toContainText('Superseded')

  await filters.getByRole('button', { name: /Dismissed/ }).click()
  await expect.poll(() => rowIds(page)).toEqual(['DEC-12'])
  await expect(rows(page).first().locator('time')).toHaveAttribute('datetime', '2026-10-22T09:00:00Z')

  await filters.getByRole('button', { name: /All/ }).click()
  await expect.poll(() => rowIds(page)).toEqual(['DEC-50', 'DEC-40', 'DEC-12', 'DEC-9', 'DEC-7', 'DEC-4', 'DEC-1'])
  await expect(row(page, 'DEC-50')).toContainText('Proposed')

  // The filter lives in the address, so a reload restores it.
  await page.reload()
  await expect(filters.getByRole('button', { name: /All/ })).toHaveAttribute('aria-pressed', 'true')
})

test('the headline is the first clause or the opening paragraph, and a list-only statement stays whole', () => {
  const cases: Array<[string, string]> = [
    ['Keep one queue.', 'Keep one queue.'],
    ['  Keep one queue.\n\n1. First.\n2. Second.\n', 'Keep one queue.'],
    ['Keep one\nqueue.\n1) First.', 'Keep one queue.'],
    ['Keep one queue.\r\n\r\n- First.', 'Keep one queue.'],
    ['Keep one queue.\n \nMore prose.', 'Keep one queue.'],
    ['(1) First clause. (2) Second clause.', 'First clause.'],
    ['(1) First. (3) Third.', '(1) First. (3) Third.'],
    ['1. First.\n2. Second.', '1. First.\n2. Second.'],
  ]
  for (const [statement, headline] of cases) expect(decisionHeadline(statement), statement).toBe(headline)
})

test('search matches DEC-n, statement, or context inside the chosen filter, ignoring case (AC-7.3)', async ({
  page,
}) => {
  await serve(page)
  await page.goto('/w/demo/decisions')
  const search = page.getByRole('textbox', { name: 'Search decisions' })
  await search.fill('LEASE RENEWAL')
  await expect.poll(() => rowIds(page)).toEqual(['DEC-9'])
  // A rule that the row leaves out still matches.
  await search.fill('retry keeps its place')
  await expect.poll(() => rowIds(page)).toEqual(['DEC-9'])
  await search.fill('dec-40')
  await expect.poll(() => rowIds(page)).toEqual(['DEC-40'])
  await search.fill('durable TRANSITION')
  await expect.poll(() => rowIds(page)).toEqual(['DEC-7'])
  // The search applies inside the filter: DEC-7 is not superseded.
  await page
    .getByRole('group', { name: 'Filter decisions' })
    .getByRole('button', { name: /Superseded/ })
    .click()
  await expect(page.getByText('No decisions match.')).toBeVisible()
  await search.fill('workers')
  await expect.poll(() => rowIds(page)).toEqual(['DEC-4'])
})

test('a decision page shows its record, clauses, chain, alternatives, and citing documents (AC-8.1 to AC-8.3, AC-8.5, REQ-3)', async ({
  page,
}) => {
  await serve(page)
  await page.goto('/w/demo/decisions/DEC-7')
  await expect(page.getByRole('heading', { name: 'DEC-7', level: 1 })).toBeVisible()
  await expect(page.getByText('In force', { exact: true })).toBeVisible()
  await expect(page.getByText('Confirmed by an operator on')).toBeVisible()
  await expect(page.getByText('Proposed while implementing a task')).toBeVisible()
  await expect(page.getByRole('link', { name: '261020-abc123' })).toHaveAttribute(
    'href',
    '/w/demo/tasks/261020-abc123/full',
  )
  await expect(
    page.getByRole('navigation', { name: 'Breadcrumb' }).getByRole('link', { name: 'Decisions' }),
  ).toHaveAttribute('href', '/w/demo/decisions')

  const clauses = page.getByRole('region', { name: 'Statement' }).getByRole('listitem')
  await expect(clauses).toHaveCount(3)
  await expect(clauses.nth(0)).toHaveText('(1)The control plane owns every durable transition.')
  await expect(clauses.nth(2)).toHaveText('(3)A lost lease returns the order to the queue.')

  const chain = page.getByRole('region', { name: 'Version chain' })
  await expect(chain.getByRole('listitem')).toHaveText(['DEC-1', 'DEC-4', 'DEC-7'])
  await expect(chain.getByText('DEC-7')).toHaveAttribute('aria-current', 'page')
  await expect(chain.getByRole('link', { name: 'DEC-7' })).toHaveCount(0)
  await expect(chain.getByRole('link', { name: 'DEC-1' })).toHaveAttribute('href', '/w/demo/decisions/DEC-1')

  await expect(page.getByRole('region', { name: 'Why' })).toContainText('Restates DEC-4 with explicit lease ownership.')
  const alternatives = page.getByRole('region', { name: 'Alternatives rejected' }).getByRole('listitem')
  await expect(alternatives).toHaveText([
    'Workers writing state directly: two writers race.',
    'Keeping DEC-4 as written: it named no lease owner. It also left recovery implicit.',
  ])

  const cited = page.getByRole('region', { name: 'Cited by' })
  await expect(cited.getByRole('list', { name: 'Citing Requirements' })).toContainText('REQ')
  await expect(cited.getByRole('link', { name: 'Alpha requirement' })).toHaveAttribute(
    'href',
    '/w/demo/requirements?requirement=req-alpha',
  )
  await expect(cited.getByRole('list', { name: 'Citing System Design' })).toContainText('SD')
  await expect(cited.getByRole('link', { name: 'Beta design' })).toHaveAttribute(
    'href',
    '/w/demo/system-design?document=design-beta',
  )

  // The decision detail offers the lineage explorer (REQ-3).
  await expect(page.getByRole('button', { name: 'Knowledge explorer' })).toBeVisible()
})

test('a superseded decision says it no longer governs and links its successor and the newest decision (AC-8.4)', async ({
  page,
}) => {
  await serve(page)
  await page.goto('/w/demo/decisions/DEC-1')
  const banner = page.getByRole('region', { name: 'No longer governs' })
  await expect(banner).toContainText('DEC-1 no longer governs. DEC-4 replaced it.')
  await expect(banner.getByRole('link', { name: 'DEC-4' })).toHaveAttribute('href', '/w/demo/decisions/DEC-4')
  await expect(banner).toContainText('The newest decision in its chain is DEC-7.')
  await expect(banner.getByRole('link', { name: 'DEC-7' })).toHaveAttribute('href', '/w/demo/decisions/DEC-7')
  await expect(page.getByRole('region', { name: 'Version chain' }).getByText('DEC-1')).toHaveAttribute(
    'aria-current',
    'page',
  )
  await banner.getByRole('link', { name: 'DEC-4' }).click()
  await expect(page).toHaveURL(/\/w\/demo\/decisions\/DEC-4$/)
  await expect(page.getByRole('heading', { name: 'DEC-4', level: 1 })).toBeVisible()
})

test('a proposed decision waits for an operator and links its Inbox item (AC-8.7)', async ({ page }) => {
  await serve(page)
  await page.goto('/w/demo/decisions/DEC-50')
  const waiting = page.getByRole('region', { name: 'Waiting for an operator' })
  await expect(waiting).toContainText('DEC-50 waits for an operator decision.')
  const href = await waiting.getByRole('link', { name: 'Open it in the Inbox' }).getAttribute('href')
  const target = new URL(href ?? '', 'http://dashboard.test')
  expect(target.pathname).toBe('/w/demo/inbox')
  expect(target.searchParams.get('band')).toBe('decisions')
  expect(target.searchParams.get('selected')).toBe('decision:DEC-50')
  await expect(page.getByRole('button', { name: /^(Confirm|Dismiss)$/ })).toHaveCount(0)
})

test('a caller who may confirm documents dismisses an open flag, and a refusal stays beside it (AC-8.6)', async ({
  page,
}) => {
  const served = await serve(page, { dismissFailsFirst: true })
  await page.goto('/w/demo/decisions/DEC-7')
  const cleanup = page.getByRole('region', { name: 'Cleanup after replacing DEC-4' })
  const open = cleanup.getByRole('list', { name: 'Documents still citing DEC-4' })
  await expect(open.getByRole('listitem')).toHaveCount(2)
  await expect(open.getByRole('link', { name: 'req-alpha' })).toHaveAttribute(
    'href',
    '/w/demo/requirements?requirement=req-alpha',
  )
  await expect(open.getByRole('link', { name: 'design-beta' })).toHaveAttribute(
    'href',
    '/w/demo/system-design?document=design-beta',
  )
  const alpha = open.getByRole('listitem').filter({ hasText: 'req-alpha' })
  await expect(alpha).toContainText('Requirement')
  await expect(alpha).toContainText('Open')
  await alpha.getByRole('button', { name: 'Dismiss' }).click()
  await expect(alpha).toContainText('This flag changed; refresh and try again.')
  await alpha.getByRole('button', { name: 'Dismiss' }).click()
  await expect.poll(() => served.dismissals).toBe(2)
  await expect(open.getByRole('listitem')).toHaveCount(1)
  await expect(cleanup.getByText('2 cleared')).toBeVisible()
  await cleanup.getByText('2 cleared').click()
  const cleared = cleanup.getByRole('list', { name: 'Cleared flags for DEC-4' })
  await expect(cleared.getByRole('link', { name: 'ref-overview' })).toHaveAttribute(
    'href',
    '/w/demo/requirements#reference-ref-overview-v0',
  )
  await expect(cleared.getByRole('listitem').filter({ hasText: 'req-alpha' })).toContainText('Dismissed')
  await expect(cleared.getByRole('button', { name: 'Dismiss' })).toHaveCount(0)
})

test('an unknown DEC-n says the workspace has no such decision and links the surface (AC-8.8)', async ({ page }) => {
  await serve(page)
  await page.goto('/w/demo/decisions/DEC-999')
  const missing = page.getByRole('region', { name: 'Decision not found' })
  await expect(missing).toContainText('This workspace has no decision DEC-999.')
  await expect(missing.getByRole('link', { name: 'Open Decisions' })).toHaveAttribute('href', '/w/demo/decisions')
})

test('both reads name the address workspace and show no data from another workspace', async ({ page }) => {
  const served = await serve(page, { holdOther: true })
  await page.goto('/w/demo/decisions')
  await expect.poll(() => rowIds(page)).toEqual(['DEC-40', 'DEC-9', 'DEC-7'])
  for (const path of ['/v1/decisions', '/v1/decision-citations'])
    expect(served.requests.filter((request) => request.path === path).map((request) => request.workspace)).toEqual(
      expect.arrayContaining(['demo']),
    )

  await page.goto('/w/other/decisions')
  // While Other's list is still loading, nothing from Demo renders.
  await expect(page.getByRole('status', { name: 'Loading decisions' })).toBeVisible()
  await expect(page.getByText('DEC-7')).toHaveCount(0)
  served.releaseOther?.()
  await expect.poll(() => rowIds(page)).toEqual(['DEC-100'])
  await expect(page.getByText('DEC-40')).toHaveCount(0)
  const otherReads = served.requests.filter(
    (request) =>
      (request.path === '/v1/decisions' || request.path === '/v1/decision-citations') && request.workspace === 'other',
  )
  expect(new Set(otherReads.map((request) => request.path))).toEqual(
    new Set(['/v1/decisions', '/v1/decision-citations']),
  )

  // A decision page reads the workspace its address names.
  await page.goto('/w/other/decisions/DEC-7')
  await expect(page.getByRole('region', { name: 'Decision not found' })).toBeVisible()
})

// The shape the server returns for a decision that a planning session or a task
// recorded for the factory.
const factoryDecision = (id: string, change: Record<string, unknown> = {}): DecisionFixture => ({
  id,
  statement: `Store every retry of ${id} in the event log.\n\n1. A retry keeps its place.`,
  context: 'Retries were lost on restart.',
  alternatives_rejected: 'A second table.',
  status: 'confirmed',
  origin: 'implementation_deliberation',
  origin_task_id: '261228-abc123',
  confirmed_at: '2026-12-20T09:00:00Z',
  kind: 'standard',
  summary: 'Conveyor remembers each retry after a restart.',
  requirement_ids: ['req-alpha'],
  governs: [
    { repository: 'conveyor', paths: ['internal/queue/**', 'internal/eventlog/a-very-long-folder-name/**/retry_*.go'] },
  ],
  author_kind: 'factory',
  owner_kind: 'factory',
  lifecycle: 'active',
  sweep: { clean: true, entries: [] },
  workspace: 'demo',
  created_at: '2026-12-20T08:00:00Z',
  ...change,
})
const pendingFactory = { status: 'proposed', lifecycle: 'pending', confirmed_at: '0001-01-01T00:00:00Z' }

async function capture(page: Page, testInfo: TestInfo, name: string) {
  for (const [width, height] of [
    [375, 812],
    [1280, 900],
  ]) {
    await page.setViewportSize({ width, height })
    const path = testInfo.outputPath(`${name}-${width}.png`)
    await page.screenshot({ path, animations: 'disabled' })
    await testInfo.attach(`${name}-${width}.png`, { path, contentType: 'image/png' })
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth)
    expect(overflow, `${name} at ${width} px`).toBeLessThanOrEqual(0)
  }
}

test('the list and the page show who wrote and owns a decision, its effect, and what it governs', async ({
  page,
}, testInfo) => {
  await serve(page, { extra: [factoryDecision('DEC-60'), factoryDecision('DEC-61', pendingFactory)] })
  await page.goto('/w/demo/decisions?filter=all')
  const scoped = row(page, 'DEC-60')
  await expect(scoped.locator('[data-decision-preview]')).toHaveText('Conveyor remembers each retry after a restart.')
  await expect(scoped).toContainText('Written and owned by the factory')
  await expect(scoped).toContainText('In force now')
  await expect(scoped).toContainText('Governs req-alpha, conveyor: internal/queue/** and 1 more')
  await expect(row(page, 'DEC-61')).toContainText('Not in force until its task merges')
  // An older record has a human author and names nothing that it governs, and
  // that differs from a decision that no document cites.
  const older = row(page, 'DEC-9')
  await expect(older).toContainText('Written and owned by a person')
  await expect(older).toContainText('Names no requirement or path')
  await expect(older).toContainText('Cited by 0')
  // Only the decision that a person can confirm waits in the Inbox.
  await expect(page.getByText('1 proposed decision waits for an operator.')).toBeVisible()
  await capture(page, testInfo, 'decisions-list')
  const search = page.getByRole('textbox', { name: 'Search decisions' })
  for (const query of ['remembers EACH retry', 'req-alpha', 'internal/queue']) {
    await search.fill(query)
    await expect.poll(() => rowIds(page), query).toEqual(['DEC-61', 'DEC-60'])
  }

  await page.goto('/w/demo/decisions/DEC-60')
  const facts = page.getByRole('region', { name: 'Authorship and scope' })
  await expect(facts.getByRole('definition')).toHaveText([
    'The factory',
    'The factory',
    'In force now',
    'req-alphaPaths in conveyorinternal/queue/**internal/eventlog/a-very-long-folder-name/**/retry_*.go',
  ])
  await expect(facts.getByRole('link', { name: 'req-alpha' })).toHaveAttribute(
    'href',
    '/w/demo/requirements?requirement=req-alpha',
  )
  await expect(page.locator('[data-decision-summary]')).toHaveText('Conveyor remembers each retry after a restart.')
  await capture(page, testInfo, 'decision-factory')

  await page.goto('/w/demo/decisions/DEC-9')
  await expect(facts.getByRole('definition')).toHaveText([
    'A person',
    'A person',
    'In force now',
    'This decision names no requirement or code path.',
  ])
  await expect(page.locator('[data-decision-summary]')).toHaveText('Keep the queue oldest first.')
  await expect(page.getByRole('region', { name: 'Adoption' })).toHaveCount(0)
  await capture(page, testInfo, 'decision-older')

  // The server fills a missing summary with the start of the statement.
  const cases: Array<[string, string | undefined, string | undefined]> = [
    ['Keep one queue.\n\n1. First.', 'Keep one queue. 1. First.', undefined],
    ['Keep one queue for all work.', 'Keep one queue…', undefined],
    ['Keep one queue.', '  ', undefined],
    ['Keep one queue.', undefined, undefined],
    ['Keep one queue.', 'All work waits in one line.', 'All work waits in one line.'],
  ]
  for (const [statement, summary, want] of cases)
    expect(writtenSummary({ statement, summary } as Decision), `${statement} ${summary}`).toBe(want)
})

test('a person adopts a pending factory decision, and the factory stays its author', async ({ page }, testInfo) => {
  let decision = factoryDecision('DEC-61', pendingFactory)
  let release = () => {}
  const answered = new Promise<void>((resolve) => {
    release = resolve
  })
  let posts = 0
  await serve(page, { extra: [] })
  await page.route(
    (url) => url.pathname === '/v1/decisions',
    (route) => route.fulfill({ json: [...demoDecisions(), decision] }),
  )
  await page.route('**/v1/decisions/DEC-61/adopt*', async (route) => {
    posts++
    expect(route.request().method()).toBe('POST')
    expect(new URL(route.request().url()).searchParams.get('workspace_id')).toBe('demo')
    if (posts === 1) return route.fulfill({ status: 409, json: { message: 'The decision changed. Try again.' } })
    await answered
    decision = { ...decision, owner_kind: 'human', adopted_by: 'user:usr_operator', adopted_at: '2026-12-29T09:00:00Z' }
    return route.fulfill({ json: decision })
  })
  await page.goto('/w/demo/decisions/DEC-61')
  const adoption = page.getByRole('region', { name: 'Adoption' })
  const facts = page.getByRole('region', { name: 'Authorship and scope' })
  await expect(adoption).toContainText('It takes effect only when its task merges.')
  await expect(page.getByRole('region', { name: 'Waiting for its task' })).toBeVisible()
  await expect(page.getByRole('region', { name: 'Waiting for an operator' })).toHaveCount(0)
  await capture(page, testInfo, 'adoption-offered')

  await adoption.getByRole('button', { name: 'Adopt decision' }).click()
  await expect(adoption.getByRole('alert')).toHaveText('The decision changed. Try again.')
  await expect(facts.getByRole('definition').nth(1)).toHaveText('The factory')
  await capture(page, testInfo, 'adoption-refused')

  await adoption.getByRole('button', { name: 'Adopt decision' }).click()
  await expect(adoption.getByRole('button', { name: 'Adopting…' })).toBeDisabled()
  release()
  await expect(adoption.getByRole('status')).toHaveText('A person owns this decision now.')
  await expect(adoption.getByRole('button')).toHaveCount(0)
  expect(posts).toBe(2)
  const adopted = async () => {
    await expect(facts.getByRole('definition').nth(0)).toHaveText('The factory')
    await expect(facts.getByRole('definition').nth(1)).toContainText('A personAdopted from the factory by')
    await expect(facts.locator('time')).toHaveAttribute('datetime', '2026-12-29T09:00:00Z')
    await expect(facts.getByRole('definition').nth(2)).toHaveText('Not in force until its task merges')
  }
  await adopted()
  await capture(page, testInfo, 'adoption-done')
  await page.reload()
  await adopted()
  await expect(adoption).toHaveCount(0)
})

test('adoption is hidden without the right and after a decision lapses, and a late refusal stays visible', async ({
  page,
}) => {
  const lapsed = { status: 'dismissed', lifecycle: 'lapsed', dismissed_at: '2026-12-28T09:00:00Z' }
  const extra = [factoryDecision('DEC-60'), factoryDecision('DEC-62', lapsed)]
  await serve(page, { role: 'maintainer', extra })
  const adoption = page.getByRole('region', { name: 'Adoption' })
  const facts = page.getByRole('region', { name: 'Authorship and scope' })
  await page.goto('/w/demo/decisions/DEC-60')
  await expect(facts).toBeVisible()
  await expect(adoption).toHaveCount(0)

  await page.unrouteAll({ behavior: 'ignoreErrors' })
  await serve(page, { extra })
  await page.goto('/w/demo/decisions/DEC-62')
  await expect(facts).toContainText('Not in force')
  await expect(page.getByRole('button', { name: 'Knowledge explorer' })).toBeVisible()
  await expect(adoption).toHaveCount(0)

  // Someone dismisses the decision after this page read it.
  await page.goto('/w/demo/decisions/DEC-60')
  await expect(adoption.getByRole('button', { name: 'Adopt decision' })).toBeVisible()
  await page.route('**/v1/decisions/DEC-60/adopt*', (route) => {
    extra[0] = factoryDecision('DEC-60', lapsed)
    return route.fulfill({ status: 409, json: { message: 'decision DEC-60 has lapsed' } })
  })
  await adoption.getByRole('button', { name: 'Adopt decision' }).click()
  await expect(facts).toContainText('Not in force')
  await expect(adoption.getByRole('alert')).toHaveText('decision DEC-60 has lapsed')
  await expect(adoption.getByRole('button')).toHaveCount(0)
})

// The server answers a list request without a page with its first 100 records,
// so the dashboard reads every page (component-http-api).
test('CorpusWindow keeps every document', async ({ page }) => {
  await serve(page)
  const count = 201
  const numbers = Array.from({ length: count }, (_, index) => index + 1)
  // The last row belongs to another document and repeats a version number, so a
  // reader that keys on the number alone loses it.
  const version = (parent: string, id: string) => [
    ...numbers.map((n) => ({ [parent]: id, version: n, content: `${n}` })),
    { [parent]: `${id}-other`, version: 1, content: 'other' },
  ]
  const lists: Record<string, unknown[]> = {
    '/v1/decisions': numbers.map((n) => ({
      id: `DEC-${n}`,
      statement: `Choice ${n}.`,
      context: 'Window.',
      alternatives_rejected: '',
      status: 'confirmed',
      origin: 'operator',
      confirmed_at: '2026-10-24T09:00:00Z',
      sweep: { clean: true, entries: [] },
      workspace: 'demo',
      created_at: '2026-10-24T08:00:00Z',
    })),
    '/v1/requirements': numbers.map((n) => ({ requirement: { id: `req-${n}` } })),
    '/v1/system-designs': numbers.map((n) => ({ document: { id: `design-${n}` } })),
    '/v1/reference-documents': numbers.map((n) => ({ id: `ref-${n}`, deleted: n % 2 === 0 })),
    '/v1/requirements/req-window/versions': version('requirement_id', 'req-window'),
    '/v1/system-designs/design-window/versions': version('document_id', 'design-window'),
    '/v1/reference-documents/ref-window/versions': version('document_id', 'ref-window'),
  }
  const reads: string[] = []
  await page.route(
    (url) => url.pathname in lists,
    (route) => {
      const url = new URL(route.request().url())
      reads.push(`${url.pathname}${url.search}`)
      const rows = lists[url.pathname]
      const limit = Number(url.searchParams.get('limit') ?? 100)
      const offset = Number(url.searchParams.get('offset') ?? 0)
      return route.fulfill({
        headers: { 'X-Conveyor-Total': String(rows.length) },
        json: rows.slice(offset, offset + limit),
      })
    },
  )
  await page.goto('/w/demo/decisions')
  await expect.poll(() => rowIds(page)).toEqual(numbers.map((n) => `DEC-${n}`).reverse())
  // The development build cancels its first read and starts again, so the first
  // page can be asked for twice.
  expect([...new Set(reads)]).toEqual([
    '/v1/decisions?workspace_id=demo&limit=200&offset=0',
    '/v1/decisions?workspace_id=demo&limit=200&offset=200',
  ])

  // Each reader of the dashboard, through the module the pages import.
  reads.length = 0
  const modulePath = '/src/lib/api.ts'
  const served = await page.evaluate(async (path) => {
    const api = await import(/* @vite-ignore */ path)
    return [
      await api.fetchDecisions('demo'),
      await api.fetchRequirements('demo', { includeArchived: true }),
      await api.fetchSystemDesigns('demo', { includeArchived: true }),
      await api.fetchReferenceDocuments('demo'),
      await api.fetchRequirementVersions('req-window', 'demo'),
      await api.fetchSystemDesignVersions('demo', 'design-window'),
      await api.fetchReferenceDocumentVersions('demo', 'ref-window'),
    ]
  }, modulePath)
  const paths = [
    '/v1/decisions?',
    '/v1/requirements?include_archived=true&',
    '/v1/system-designs?include_archived=true&',
    '/v1/reference-documents?include_deleted=true&',
    '/v1/requirements/req-window/versions?',
    '/v1/system-designs/design-window/versions?',
    '/v1/reference-documents/ref-window/versions?',
  ]
  expect(served).toEqual(paths.map((path) => lists[path.slice(0, path.indexOf('?'))]))
  expect(reads).toEqual(
    paths.flatMap((path) => [0, 200].map((offset) => `${path}workspace_id=demo&limit=200&offset=${offset}`)),
  )

  // The stop rule, one scripted list per row. A row is a document letter with
  // a version number, and total is the count header.
  type Answer = { rows?: string[]; total?: string; status?: number; body?: string }
  const range = (from: number, to: number) => numbers.slice(from - 1, to).map((n) => `a${n}`)
  const table: { name: string; answers: Answer[]; offsets: number[]; want?: string[]; limit?: number }[] = [
    {
      name: 'two full pages',
      answers: [
        { rows: range(1, 200), total: '201' },
        { rows: range(201, 201), total: '201' },
      ],
      offsets: [0, 200],
      want: range(1, 201),
    },
    { name: 'no count, short', answers: [{ rows: ['a1', 'b1'] }], offsets: [0], want: ['a1', 'b1'] },
    { name: 'no count, whole list', answers: [{ rows: range(1, 201) }], offsets: [0], want: range(1, 201) },
    { name: 'no count, one full page', answers: [{ rows: range(1, 200) }], offsets: [0], want: range(1, 200) },
    {
      name: 'server ignores the page',
      answers: [{ rows: range(1, 201), total: '201' }],
      offsets: [0],
      want: range(1, 201),
    },
    {
      name: 'smaller pages with a repeat',
      answers: [
        { rows: ['a1', 'b1'], total: '4' },
        { rows: ['b1', 'c1'], total: '4' },
        { rows: ['d1'], total: '4' },
      ],
      offsets: [0, 2, 4],
      want: ['a1', 'b1', 'c1', 'd1'],
    },
    {
      name: 'only repeats',
      answers: [
        { rows: ['a1', 'b1'], total: '4' },
        { rows: ['a1', 'b1'], total: '4' },
      ],
      offsets: [0, 2],
      want: ['a1', 'b1'],
    },
    {
      name: 'empty page before the count',
      answers: [
        { rows: ['a1', 'b1'], total: '4' },
        { rows: [], total: '4' },
      ],
      offsets: [0, 2],
      want: ['a1', 'b1'],
    },
    {
      name: 'list shrinks to an empty page',
      answers: [
        { rows: range(1, 200), total: '201' },
        { rows: [], total: '150' },
      ],
      offsets: [0, 200],
      want: range(1, 200),
    },
    {
      name: 'list shrinks below the records held',
      answers: [
        { rows: ['a1'], total: '4' },
        { rows: ['b1'], total: '2' },
      ],
      offsets: [0, 1],
      want: ['a1', 'b1'],
    },
    {
      name: 'list grows',
      answers: [
        { rows: ['a1'], total: '2' },
        { rows: ['b1'], total: '3' },
        { rows: ['c1'], total: '3' },
      ],
      offsets: [0, 1, 2],
      want: ['a1', 'b1', 'c1'],
    },
    {
      name: 'equal version numbers',
      answers: [
        { rows: ['a1', 'b1'], total: '3' },
        { rows: ['a2'], total: '3' },
      ],
      offsets: [0, 2],
      want: ['a1', 'b1', 'a2'],
    },
    { name: 'later page fails', answers: [{ rows: ['a1'], total: '2' }, { status: 500 }], offsets: [0, 1] },
    { name: 'later page is no JSON', answers: [{ rows: ['a1'], total: '2' }, { body: '[{' }], offsets: [0, 1] },
    { name: 'count is no number', answers: [{ rows: ['a1'], total: 'many' }], offsets: [0] },
    { name: 'count is negative', answers: [{ rows: ['a1'], total: '-1' }], offsets: [0] },
    {
      name: 'growth at the request limit',
      answers: [
        { rows: ['a1'], total: '2' },
        { rows: ['b1'], total: '3' },
      ],
      offsets: [0, 1],
      limit: 2,
    },
    {
      name: 'end at the request limit',
      answers: [
        { rows: ['a1'], total: '2' },
        { rows: ['b1'], total: '2' },
      ],
      offsets: [0, 1],
      want: ['a1', 'b1'],
      limit: 2,
    },
  ]
  const offsets: number[][] = table.map(() => [])
  await page.route('**/v1/corpus-window/**', (route) => {
    const url = new URL(route.request().url())
    const index = Number(url.pathname.split('/').pop())
    expect(url.searchParams.get('limit')).toBe('200')
    offsets[index].push(Number(url.searchParams.get('offset')))
    const answer = table[index].answers[offsets[index].length - 1]
    if (!answer) return route.fulfill({ status: 418, body: 'no scripted answer' })
    return route.fulfill({
      status: answer.status ?? 200,
      headers: answer.total === undefined ? {} : { 'X-Conveyor-Total': answer.total },
      body: answer.body ?? JSON.stringify((answer.rows ?? []).map((id) => ({ document: id[0], version: id.slice(1) }))),
    })
  })
  const results = await page.evaluate(
    async ({ path, limits }) => {
      const api = await import(/* @vite-ignore */ path)
      type Row = { document: string; version: string }
      const key = (row: Row) => row.document + row.version
      const read = (index: number, limit: number | null, signal?: AbortSignal) =>
        api
          .readCorpusPages(`/v1/corpus-window/${index}`, key, signal, limit ?? undefined)
          .then((rows: Row[]) => rows.map(key))
          .catch((error: Error) => `failed: ${error.name}`)
      const cancelled = new AbortController()
      cancelled.abort()
      return {
        rows: await Promise.all(limits.map((limit, index) => read(index, limit))),
        cancelled: await read(0, null, cancelled.signal),
      }
    },
    { path: modulePath, limits: table.map((row) => row.limit ?? null) },
  )
  for (const [index, row] of table.entries()) {
    expect(offsets[index], row.name).toEqual(row.offsets)
    if (row.want) expect(results.rows[index], row.name).toEqual(row.want)
    else expect(String(results.rows[index]), row.name).toMatch(/^failed: /)
  }
  expect(results.cancelled).toBe('failed: AbortError')
})

// The citation list counts one row for each decision and document, and its
// answer wraps the rows in items (component-http-api).
test('Decision citation window shows row 201', async ({ page }) => {
  await serve(page)
  // The first 200 rows are 50 document IDs, each on two decisions and in both
  // tiers. A key without any one of the three fields loses rows. Only row 201
  // cites DEC-40.
  const citations = [
    ...['DEC-4', 'DEC-7'].flatMap((decision_id) =>
      ['requirement', 'system_design'].flatMap((tier) =>
        Array.from({ length: 50 }, (_, index) => ({
          decision_id,
          tier,
          document_id: `doc-${index + 1}`,
          title: `Document ${index + 1}`,
          version: 1,
        })),
      ),
    ),
    { decision_id: 'DEC-40', tier: 'requirement', document_id: 'req-last', title: 'Last document', version: 1 },
  ]
  const reads: string[] = []
  await page.route('**/v1/decision-citations?*', (route) => {
    const url = new URL(route.request().url())
    reads.push(`${url.pathname}${url.search}`)
    const limit = Number(url.searchParams.get('limit') ?? 100)
    const offset = Number(url.searchParams.get('offset') ?? 0)
    return route.fulfill({
      headers: { 'X-Conveyor-Total': String(citations.length) },
      json: { items: citations.slice(offset, offset + limit) },
    })
  })
  await page.goto('/w/demo/decisions/DEC-40')
  // The development build cancels its first read and starts again, so the first
  // page can be asked for twice.
  const pages = [0, 200].map((offset) => `/v1/decision-citations?workspace_id=demo&limit=200&offset=${offset}`)
  await expect.poll(() => [...new Set(reads)]).toEqual(pages)
  const cited = page.getByRole('region', { name: 'Cited by' })
  await expect(cited.getByRole('link', { name: 'Last document' })).toHaveAttribute(
    'href',
    '/w/demo/requirements?requirement=req-last',
  )

  const modulePath = '/src/lib/api.ts'
  const whole = await page.evaluate(async (path) => {
    const api = await import(/* @vite-ignore */ path)
    return api.fetchDecisionCitations('demo')
  }, modulePath)
  expect(whole).toEqual({ items: citations })

  // An answer without its list fails the read, so the page never shows a false
  // empty list. The same scripted fetch then serves the cancelled read: its
  // first page works and its second one waits for the signal.
  const results = await page.evaluate(async (path) => {
    const api = await import(/* @vite-ignore */ path)
    const row = { decision_id: 'DEC-1', tier: 'requirement', document_id: 'req-one', title: 'One', version: 1 }
    const answer = (body: unknown, total: string) =>
      new Response(JSON.stringify(body), { headers: { 'X-Conveyor-Total': total } })
    const original = window.fetch
    const outcome = (read: Promise<unknown>) =>
      read.then(
        (value) => JSON.stringify(value),
        (error: Error) => `failed: ${error.name}`,
      )
    try {
      const envelopes: string[] = []
      for (const body of [{ items: [row] }, {}, { items: null }, { items: {} }, null, [row]]) {
        window.fetch = async () => answer(body, '1')
        envelopes.push(await outcome(api.fetchDecisionCitations('demo')))
      }
      const controller = new AbortController()
      const signals: (AbortSignal | null | undefined)[] = []
      let second = () => {}
      const secondAsked = new Promise<void>((resolve) => {
        second = resolve
      })
      window.fetch = (_, init) => {
        const signal = init?.signal
        signals.push(signal)
        if (signals.length === 1) return Promise.resolve(answer({ items: [row] }, '2'))
        second()
        return new Promise((_, reject) => {
          signal?.addEventListener('abort', () => reject(signal.reason))
        })
      }
      const cancelled = outcome(api.fetchDecisionCitations('demo', controller.signal))
      await secondAsked
      const live = signals.map((signal) => signal === controller.signal && !signal.aborted)
      controller.abort()
      return { envelopes, live, cancelled: live.every(Boolean) ? await cancelled : 'the read has no signal' }
    } finally {
      window.fetch = original
    }
  }, modulePath)
  const one = { decision_id: 'DEC-1', tier: 'requirement', document_id: 'req-one', title: 'One', version: 1 }
  expect(results.envelopes[0]).toBe(JSON.stringify({ items: [one] }))
  expect(results.envelopes.slice(1)).toEqual(Array(5).fill('failed: Error'))
  expect(results.live).toEqual([true, true])
  expect(results.cancelled).toBe('failed: AbortError')
})
