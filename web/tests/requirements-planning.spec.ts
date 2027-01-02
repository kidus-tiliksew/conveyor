import { type BrowserContext, expect, type Locator, type Page, type Route, test } from '@playwright/test'
import type { QueryClient } from '@tanstack/react-query'
import { fulfillBoardLanes, isBoardLanePath } from './helpers/board-lanes'
import { callerIdentity } from './helpers/caller-identity'
import { noInsightDocuments } from './helpers/requirement-impact'
import { waitForSheetSettled } from './helpers/sheet'

const requirement = {
  requirement: {
    id: 'req-retries',
    slug: 'retry-behavior',
    title: 'Retry behavior',
    statement_high_water_mark: 1,
    workspace: 'demo',
    created_at: '2026-07-30T10:00:00Z',
    updated_at: '2026-07-30T10:00:00Z',
  },
  pending_versions: [
    {
      requirement_id: 'req-retries',
      version: 1,
      content:
        'Keep retries bounded.\n\n```mermaid\nflowchart LR\n  Attempt --> Limit\n```\n\n```mermaid\nthis is deliberately malformed requirement mermaid\n```\n\n```conveyor:requirements\n- id: REQ-1\n  statement: Retries stop after a finite limit.\n```',
      statements: [{ id: 'REQ-1', statement: 'Retries stop after a finite limit.' }],
      origin: 'chat',
      origin_session_id: 'session-requirement',
      confirmed: false,
      workspace: 'demo',
      created_at: '2026-07-30T10:05:00Z',
    },
  ],
  serving_blueprints: [
    {
      task: {
        id: 'blueprint-task',
        title: 'Ship bounded retries',
        state: 'awaiting_human',
      },
      spec: { version: 1, approved: false },
    },
  ],
  planning_sessions: [
    {
      id: 'session-requirement',
      title: 'Plan retry behavior',
      status: 'finalized',
      produced_requirement_id: 'req-retries',
      model: 'gpt-plan',
      effort: 'high',
      exploration_output_tokens: 12000,
      primary_repo: 'conveyor',
      pinned_revisions: { conveyor: '0123456789abcdef' },
      workspace: 'demo',
      created_at: '2026-07-30T10:00:00Z',
      updated_at: '2026-07-30T10:05:00Z',
      finalized_at: '2026-07-30T10:05:00Z',
    },
  ],
  artifacts: [],
  staleness: {
    delivery_after_intent: true,
    deliveries: [
      {
        signal_id: 'signal-blueprint',
        task_id: 'blueprint-task',
        delivery_event_id: 42,
        event_kind: 'merge.reconciled',
        label: 'Blueprint delivery',
        url: 'https://example.test/pull/42',
        at: '2026-07-30T10:05:00Z',
        pinned_version: 1,
        current_version: 2,
        needs_attention: true,
        reasons: ['merged outside factory review'],
      },
      {
        signal_id: 'signal-routine',
        task_id: 'routine-delivery',
        delivery_event_id: 41,
        event_kind: 'merge.confirmed',
        label: 'Routine delivery',
        at: '2026-07-30T09:05:00Z',
        needs_attention: false,
        reasons: [],
      },
    ],
    active_drift: [],
  },
  migrated_seed: false,
  confirmation_eligible: true,
}

// Requirement activity comes from the events route, never the detail
// (component-web-document-surfaces invariant 8).
const requirementEvents = [
  {
    id: 1,
    task_id: '',
    kind: 'requirement.version_proposed',
    actor_id: 'planner',
    actor_role: 'system',
    payload: {} as Record<string, unknown>,
    at: '2026-07-30T10:05:00Z',
  },
]

function documentEventPage(
  events: Array<{ id: number }>,
  options: { total?: number; offset?: number; snapshot?: number } = {},
) {
  return {
    events,
    total: options.total ?? events.length,
    limit: 50,
    offset: options.offset ?? 0,
    snapshot_id: options.snapshot ?? Math.max(0, ...events.map((event) => event.id)),
  }
}

function summarizeRequirement(view: {
  requirement: Record<string, unknown>
  current_version?: Record<string, unknown>
  pending_versions?: unknown[]
  serving_tasks?: unknown[]
  staleness?: {
    delivery_after_intent?: boolean
    partial_evaluation?: boolean
    deliveries?: Array<Record<string, unknown> & { needs_attention: boolean }>
    active_drift?: unknown[]
  }
  confirmation_eligible?: boolean
}) {
  return {
    requirement: view.requirement,
    current_version: view.current_version
      ? {
          requirement_id: view.current_version.requirement_id,
          version: view.current_version.version,
          origin: view.current_version.origin,
          confirmed: view.current_version.confirmed,
          confirmed_by: view.current_version.confirmed_by,
          confirmed_at: view.current_version.confirmed_at,
          created_at: view.current_version.created_at,
        }
      : undefined,
    pending_version_count: view.pending_versions?.length ?? 0,
    serving_tasks: view.serving_tasks ?? [],
    staleness: {
      delivery_after_intent: view.staleness?.delivery_after_intent ?? false,
      partial_evaluation: view.staleness?.partial_evaluation ?? false,
      deliveries: view.staleness?.deliveries ?? [],
      active_drift: view.staleness?.active_drift ?? [],
    },
    confirmation_eligible: view.confirmation_eligible,
  }
}

const planningConfig = {
  version: 1,
  document: {
    workspace: 'demo',
    max_bounces: 3,
    work_order_queue_timeout: '24h',
    stage_timeouts: { spec: '30m', implement: '4h', review: '1h' },
    review: { seats: [{}] },
    execution: {
      default_plan_state: 'needed',
      merge_approval: true,
      implement_concurrency: 1,
      review_concurrency: 1,
      first_activity_timeout: '2m',
    },
    repos: [
      {
        name: 'conveyor',
        url: 'https://github.com/kidus-tiliksew/conveyor',
        github: 'kidus-tiliksew/conveyor',
        base: 'main',
      },
      {
        name: 'companion',
        url: 'https://github.com/example/companion',
        github: 'example/companion',
        base: 'main',
      },
    ],
  },
}

async function initShell(page: Page) {
  await page.addInitScript(() => {
    localStorage.setItem('conveyor-workspace', 'demo')
  })
}

async function expectStructuralCorrection(page: Page, text: string) {
  const correction = page.getByText(text)
  await expect(correction).toBeVisible()
  const row = correction.locator('xpath=../../..')
  await expect(row).toHaveClass(/justify-center/)
  await expect(row.locator('svg')).toHaveCount(0)
}

function shellResponse(route: Route) {
  const path = new URL(route.request().url()).pathname
  if (path === '/v1/workspaces')
    return route.fulfill({
      json: [{ id: 'demo', name: 'Demo', config_version: 1 }],
    })
  if (path === '/v1/me')
    return route.fulfill({ json: callerIdentity({ id: 'usr_operator', role: 'operator' }, route.request()) })
  if (path === '/v1/workspace/config') return route.fulfill({ json: planningConfig })
  if (path === '/v1/workspace') return route.fulfill({ json: { workspace: 'demo', repos: ['conveyor'] } })
  if (isBoardLanePath(path)) return fulfillBoardLanes(route)
}

test('requirements renders a document tree, one attention surface, and confirms from the canvas', async ({ page }) => {
  await initShell(page)
  let confirmed = false
  let releaseDetail: () => void = () => {}
  const detailReady = new Promise<void>((resolve) => {
    releaseDetail = resolve
  })
  await page.route('**/v1/**', async (route) => {
    const shell = shellResponse(route)
    if (shell) return await shell
    const url = new URL(route.request().url())
    if (url.pathname === '/v1/requirements') return route.fulfill({ json: [summarizeRequirement(requirement)] })
    if (url.pathname === '/v1/requirements/req-retries') {
      await detailReady
      return route.fulfill({ json: requirement })
    }
    if (url.pathname === '/v1/requirements/req-retries/events')
      return route.fulfill({ json: documentEventPage(requirementEvents) })
    if (url.pathname === '/v1/requirements/req-retries/versions')
      return route.fulfill({ json: requirement.pending_versions })
    if (url.pathname === '/v1/requirements/req-retries/versions/1/confirm') {
      confirmed = true
      return route.fulfill({
        json: {
          requirement: requirement.requirement,
          version: requirement.pending_versions[0],
        },
      })
    }
    if (url.pathname === '/v1/planning-sessions') return route.fulfill({ json: [] })
    return route.fulfill({ json: [] })
  })

  await page.goto('/w/demo/requirements')
  await expect(page.getByRole('heading', { level: 1, name: 'Requirements' })).toBeVisible()
  await expect(page.getByText('Loading requirement…')).toBeVisible()
  releaseDetail()

  // AC-2.1: the tree groups the corpus beside the canvas, and the selected
  // document is the hero.
  const tree = page.getByRole('navigation', { name: 'Document tree' })
  await expect(tree.getByRole('heading', { name: 'Product overviews' })).toBeVisible()
  await expect(tree.getByRole('heading', { name: 'Requirements' })).toBeVisible()
  await expect(tree.getByRole('button', { name: /Retry behavior/ })).toHaveAttribute('aria-current', 'true')
  const canvas = page.getByRole('region', { name: 'Requirement document' })
  await expect(canvas.getByRole('heading', { name: 'Retry behavior' })).toBeVisible()
  await expect(canvas.locator('[data-mermaid] svg')).toBeVisible()
  await expect(canvas.locator('code.language-mermaid')).toContainText(
    'this is deliberately malformed requirement mermaid',
  )
  await expect(page.getByText('Feature tree')).toHaveCount(0)

  // AC-1.3: suspect staleness names its causal delivery and plain-language
  // reason; the pending version remains inside the one attention surface.
  const attention = page.getByRole('region', { name: 'Needs your attention' })
  await expect(attention).toContainText('Blueprint delivery may have moved past the confirmed intent')
  await expect(attention.getByTitle(/Blueprint delivery delivered/)).toContainText('merged outside factory review')
  await expect(attention).toContainText('Served v1 · current at delivery v2')
  await expect(attention.getByRole('link', { name: 'Inspect task' })).toHaveAttribute(
    'href',
    '/w/demo/tasks/blueprint-task',
  )
  await expect(attention.getByRole('link', { name: /Open PR/ })).toHaveAttribute('href', 'https://example.test/pull/42')
  await expect(attention.getByRole('button', { name: 'File a task' })).toBeVisible()
  const stalenessItem = attention
    .getByText('Blueprint delivery may have moved past the confirmed intent')
    .locator('xpath=ancestor::li')
  await expect(stalenessItem.getByRole('button', { name: 'Dismiss' })).toBeVisible()
  await expect(attention).toContainText('Version 1 is waiting for you')

  // AC-1.2: a routine factory-reviewed delivery remains visible as neutral
  // activity and is absent from the attention surface.
  await page.getByRole('tab', { name: 'history', exact: true }).click()
  const deliveryActivity = page.getByRole('region', { name: 'Delivery activity' })
  await expect(deliveryActivity.getByRole('link', { name: 'Routine delivery' })).toHaveAttribute(
    'href',
    '/w/demo/tasks/routine-delivery',
  )
  await expect(attention).not.toContainText('Routine delivery')

  // Detailed signal labels and actions remain confined to the canvas; the
  // approved tree affordance carries only a compact aggregate.
  await expect(page.getByText('Needs confirmation')).toHaveCount(0)
  await expect(page.getByText('Revision pending')).toHaveCount(0)
  await expect(page.getByText('Code ahead of intent')).toHaveCount(0)
  await expect(page.getByRole('region', { name: 'Requirement alignment' })).toHaveCount(0)
  await expect(tree.getByText('confirmation')).toHaveCount(0)
  await page.getByRole('button', { name: 'Review changes · v1', exact: true }).click()
  await expect(attention.getByRole('button', { name: 'Revise', exact: true })).toBeVisible()
  // AC-2.2: the assistant column is withdrawn from this surface.
  await expect(page.getByRole('complementary', { name: 'Planning assistant' })).toHaveCount(0)
  for (const action of ['Draft', 'Q&A', 'Plan work', 'New requirement']) {
    await expect(page.getByRole('button', { name: action })).toHaveCount(0)
  }

  await page.getByRole('tab', { name: 'history', exact: true }).click()
  await expect(page.getByRole('link', { name: /Ship bounded retries/ })).toHaveAttribute(
    'href',
    '/w/demo/blueprints/blueprint-task',
  )
  await expect(page.getByText('gpt-plan · high')).toBeVisible()
  await expect(page.getByText('12,000 tokens/call')).toBeVisible()
  await expect(page.getByText('conveyor@0123456789ab')).toBeVisible()
  // The canvas offers the explorer rather than an inline graph card: one
  // rendering of lineage, opened on demand.
  await expect(page.getByRole('button', { name: 'Knowledge explorer' })).toBeVisible()
  await expect(page.getByRole('heading', { name: 'Intent to delivery' })).toHaveCount(0)

  await page.getByRole('button', { name: 'Review changes · v1', exact: true }).click()
  await attention.getByRole('button', { name: 'Confirm version 1' }).click()
  await expect.poll(() => confirmed).toBe(true)
  await expect(page).toHaveURL(/\/requirements/)
})

test('a partial staleness read asks for attention and flags no delivery', async ({ context }) => {
  // A confirmed requirement with no proposal, no suspect delivery, and no
  // drift. Only the completeness of the lineage read differs between the two
  // pages, and each page reads its own mocked state.
  for (const partial of [true, false]) {
    const page = await context.newPage()
    await initShell(page)
    const view = {
      ...requirement,
      requirement: { ...requirement.requirement, current_version: 1 },
      current_version: {
        ...requirement.pending_versions[0],
        confirmed: true,
        confirmed_by: 'usr_operator',
        confirmed_at: '2026-07-30T10:10:00Z',
      },
      pending_versions: [],
      serving_blueprints: [],
      planning_sessions: [],
      staleness: { delivery_after_intent: false, partial_evaluation: partial, deliveries: [], active_drift: [] },
    }
    await page.route('**/v1/**', async (route) => {
      const shell = shellResponse(route)
      if (shell) return await shell
      const url = new URL(route.request().url())
      if (url.pathname === '/v1/requirements') return route.fulfill({ json: [summarizeRequirement(view)] })
      if (url.pathname === '/v1/requirements/req-retries') return route.fulfill({ json: view })
      if (url.pathname === '/v1/requirements/req-retries/insights/documents')
        return route.fulfill({ json: noInsightDocuments })
      if (url.pathname === '/v1/requirements/req-retries/versions')
        return route.fulfill({ json: [view.current_version] })
      if (url.pathname === '/v1/requirements/req-retries/events')
        return route.fulfill({ json: documentEventPage(requirementEvents) })
      return route.fulfill({ json: [] })
    })
    await page.goto('/w/demo/requirements')
    const canvas = page.getByRole('region', { name: 'Requirement document' })
    await expect(canvas.getByRole('heading', { name: 'Retry behavior' })).toBeVisible()
    const attention = page.getByRole('region', { name: 'Needs your attention' })
    if (partial) {
      // A truncated lineage walk cannot show that the page is aligned, so it
      // asks for attention in place of the empty state.
      await expect(attention).toContainText('Staleness could only be partially evaluated')
      await expect(attention).toContainText(
        'The bounded delivery lineage was truncated, so newer delivery may not be reflected here.',
      )
      await expect(attention).not.toContainText('Nothing needs your attention')
      // The partial result flags no delivery, so no delivery control appears.
      await expect(attention).not.toContainText('may have moved past the confirmed intent')
      for (const name of ['File a task', 'Dismiss'])
        await expect(attention.getByRole('button', { name })).toHaveCount(0)
      await expect(attention.getByRole('link', { name: 'Inspect task' })).toHaveCount(0)
      await expect(attention.getByRole('link', { name: /Open PR/ })).toHaveCount(0)
    } else {
      await expect(attention).toContainText('Nothing needs your attention on this document.')
      await expect(attention).not.toContainText('Staleness could only be partially evaluated')
    }
    await page.close()
  }
})

test('requirements archive and restore from the canvas while preserving archived deep links', async ({ page }) => {
  await initShell(page)
  let archived = false
  let archiveCalls = 0
  let restoreCalls = 0
  const archivedAt = '2026-09-02T18:00:00Z'
  const view = () => ({
    ...requirement,
    requirement: {
      ...requirement.requirement,
      archived,
      archived_by: archived ? 'Operator One' : undefined,
      archived_at: archived ? archivedAt : undefined,
    },
  })

  await page.route('**/v1/**', async (route) => {
    const handled = shellResponse(route)
    if (handled) return await handled
    const request = route.request()
    const url = new URL(request.url())
    if (url.pathname === '/v1/requirements') {
      if (url.searchParams.has('include_archived')) expect(url.searchParams.get('include_archived')).toBe('true')
      return route.fulfill({ json: [summarizeRequirement(view())] })
    }
    if (url.pathname === '/v1/requirements/req-retries') return route.fulfill({ json: view() })
    if (url.pathname === '/v1/requirements/req-retries/versions')
      return route.fulfill({ json: requirement.pending_versions })
    if (url.pathname === '/v1/requirements/req-retries/archive' && request.method() === 'POST') {
      archived = true
      archiveCalls++
      return route.fulfill({ json: view().requirement })
    }
    if (url.pathname === '/v1/requirements/req-retries/restore' && request.method() === 'POST') {
      archived = false
      restoreCalls++
      return route.fulfill({ json: view().requirement })
    }
    return route.fulfill({ json: [] })
  })

  await page.goto('/w/demo/requirements?requirement=req-retries')
  await page.getByRole('button', { name: 'Archive' }).click()
  await page.getByRole('dialog', { name: 'Archive Retry behavior' }).getByRole('button', { name: 'Archive' }).click()
  await expect.poll(() => archiveCalls).toBe(1)
  await expect(page.getByText('This requirement is archived.')).toBeVisible()
  const archivedGroup = page.getByRole('navigation', { name: 'Document tree' }).locator('details')
  await expect(archivedGroup).not.toHaveAttribute('open', '')
  await archivedGroup.locator('summary').click()
  await expect(archivedGroup.getByRole('button', { name: 'Retry behavior' })).toBeVisible()
  await expect(page.getByText('Archived', { exact: true }).last()).toHaveAttribute(
    'title',
    /Archived by Operator One on/,
  )
  await expect(page).toHaveURL(/requirement=req-retries/)
  await expect(page.getByRole('button', { name: /Confirm version/ })).toHaveCount(0)
  await page.getByRole('button', { name: 'Restore' }).click()
  await expect.poll(() => restoreCalls).toBe(1)
  await expect(page.getByRole('button', { name: 'Archive' })).toBeVisible()
  await expect(page.getByText('This requirement is archived.')).toHaveCount(0)
  await expect(page.getByRole('navigation', { name: 'Document tree' }).locator('details')).toHaveCount(0)
})

test('requirements proposes an attributed drift amendment inline and keeps the drift open', async ({ page }) => {
  await initShell(page)
  const confirmedVersion = {
    ...requirement.pending_versions[0],
    confirmed: true,
    origin: 'operator',
  }
  const drift = {
    id: 'requirement-drift-1',
    workspace_id: 'demo',
    repository: 'conveyor',
    kind: 'external_pr_merge',
    source_url: 'https://example.test/pr/51',
    task_id: '260810-drift',
    requirement_id: 'req-retries',
    matching_paths: ['internal/retry/retry.go'],
    detected_at: '2026-08-10T12:00:00Z',
  }
  const amendment = {
    ...confirmedVersion,
    version: 2,
    content: 'Keep retries bounded and record delivery drift.',
    statements: [{ id: 'REQ-1', statement: 'Retries stop after a finite limit and record delivery drift.' }],
    origin: 'drift_amendment',
    origin_session_id: undefined,
    confirmed: false,
    created_at: '2026-08-10T12:01:00Z',
  }
  let resolved = false
  let resolution: Record<string, string> | undefined
  const view = () => ({
    ...requirement,
    current_version: confirmedVersion,
    pending_versions: resolved ? [amendment] : [],
    // requirements_amended proposes the amendment and leaves the drift open
    // until the operator confirms that version (DEC-46).
    staleness: {
      delivery_after_intent: false,
      active_drift: [drift],
    },
  })
  await page.route('**/v1/**', async (route) => {
    const shell = shellResponse(route)
    if (shell) return await shell
    const request = route.request()
    const url = new URL(request.url())
    if (url.pathname === '/v1/requirements') return route.fulfill({ json: [summarizeRequirement(view())] })
    if (url.pathname === '/v1/requirements/req-retries') return route.fulfill({ json: view() })
    if (url.pathname === '/v1/requirements/req-retries/versions')
      return route.fulfill({ json: resolved ? [confirmedVersion, amendment] : [confirmedVersion] })
    if (url.pathname === '/v1/monitor/drift/requirement-drift-1/resolve') {
      resolution = request.postDataJSON() as Record<string, string>
      resolved = true
      return route.fulfill({ json: drift })
    }
    return route.fulfill({ json: [] })
  })

  await page.goto('/w/demo/requirements?requirement=req-retries')
  const attention = page.getByRole('region', { name: 'Needs your attention' })
  const form = attention.getByRole('form', { name: 'Resolve drift requirement-drift-1' })
  const outcomes = form.getByLabel('Resolution outcome for requirement-drift-1')
  await expect(outcomes.getByRole('option', { name: 'Design document updated' })).toHaveCount(0)
  await outcomes.selectOption('requirements_amended')
  await expect(form.getByLabel('Confirmed requirement for requirement-drift-1')).toHaveCount(0)
  await form.getByRole('button', { name: 'Resolve' }).click()

  await expect.poll(() => resolution).toEqual({ outcome: 'requirements_amended', requirement_id: 'req-retries' })
  await expect(attention).toContainText('Version 2 is waiting for you')
  await expect(attention).toContainText('Code changed in conveyor without reaching this document')
  await expect(attention).toContainText('Written from a delivery change')
})

test('finalize immediately reveals a complete bundle preview, approval, and created tasks', async ({ page }) => {
  await initShell(page)
  let finalized = false
  let approved = false
  let bundleReads = 0
  const session = () => ({
    id: 'session-bundle',
    title: finalized ? 'Ship safe retries' : 'Planning delivery · bundle',
    status: finalized ? ('finalized' as const) : ('active' as const),
    goal: 'bundle' as const,
    produced_bundle_id: finalized ? 'bundle-1' : undefined,
    workspace: 'demo',
    created_at: '2026-08-06T10:00:00Z',
    updated_at: '2026-08-06T10:05:00Z',
  })
  const bundle = () => ({
    id: 'bundle-1',
    session_id: 'session-bundle',
    title: 'Ship safe retries',
    status: approved ? ('approved' as const) : ('pending' as const),
    documents: [{ kind: 'requirement', id: 'req-retries', version: 2, title: 'Retry behavior' }],
    tasks: [
      {
        member_id: 'task-a',
        created_task_id: approved ? 'task-created' : '',
        title: 'Implement bounded retries',
        body: 'Keep retries finite and visible.',
        repo: 'conveyor',
        depends_on: ['task-prerequisite'],
        context: { requirement_ids: ['req-retries'], system_design_ids: ['design-runtime'] },
      },
    ],
    workspace: 'demo',
    created_at: '2026-08-06T10:05:00Z',
  })
  await page.route('**/v1/**', async (route) => {
    const url = new URL(route.request().url())
    expect(url.searchParams.get('workspace_id') ?? 'demo').toBe('demo')
    if (url.pathname !== '/v1/workspaces') expect(route.request().headers().authorization).toBeUndefined()
    if (url.pathname === '/v1/workspaces')
      return route.fulfill({ json: [{ id: 'demo', name: 'Demo', config_version: 1 }] })
    if (url.pathname === '/v1/me')
      return route.fulfill({ json: callerIdentity({ id: 'usr_operator', role: 'operator' }, route.request()) })
    if (url.pathname === '/v1/workspace/config') return route.fulfill({ json: planningConfig })
    if (url.pathname === '/v1/workspace') return route.fulfill({ json: { workspace: 'demo', repos: ['conveyor'] } })
    if (url.pathname === '/v1/requirements' || url.pathname === '/v1/blueprints') return route.fulfill({ json: [] })
    if (url.pathname === '/v1/planning-sessions') return route.fulfill({ json: [session()] })
    if (url.pathname === '/v1/planning-sessions/session-bundle') return route.fulfill({ json: session() })
    if (url.pathname === '/v1/planning-sessions/session-bundle/messages' && route.request().method() === 'GET')
      return route.fulfill({ json: [] })
    if (url.pathname === '/v1/planning-sessions/session-bundle/messages') {
      finalized = true
      return route.fulfill({
        status: 200,
        headers: { 'Content-Type': 'text/event-stream' },
        body: 'data: {"type":"tool-output-available","toolCallId":"call-1","toolName":"finalize_bundle"}\n\n',
      })
    }
    if (url.pathname === '/v1/planning-bundles') {
      bundleReads++
      return route.fulfill({ json: finalized ? [bundle()] : [] })
    }
    if (url.pathname === '/v1/planning-bundles/bundle-1/approve') {
      approved = true
      return route.fulfill({ json: bundle() })
    }
    if (isBoardLanePath(url.pathname))
      return fulfillBoardLanes(route, {
        triage: approved
          ? [
              {
                task: {
                  id: 'task-created',
                  workspace: 'demo',
                  source: 'planning:session-bundle',
                  title: 'Implement bounded retries',
                  body: 'Keep retries finite and visible.',
                  class: 'feature',
                  repo: 'conveyor',
                  base_branch: 'main',
                  branch: 'conveyor/task-created',
                  state: 'queued',
                  next_stage: 'triage',
                  plan_state: 'needed',
                  merge_approval: false,
                  policy_version: 1,
                  setup: 'default',
                  setup_contract: {},
                  created_at: '2026-08-06T10:06:00Z',
                },
                latest_stage: 'triage',
                last_event_at: '2026-08-06T10:06:00Z',
                needs_attention: false,
              },
            ]
          : [],
      })
    return route.fulfill({ json: [] })
  })

  await page.goto('/w/demo/planning')
  await page.getByLabel('Planning message').fill('Finalize this delivery bundle.')
  await page.getByRole('button', { name: 'Send' }).click()
  const preview = page.getByRole('region', { name: 'Planning bundle preview' })
  await expect(preview).toBeVisible()
  await expect(preview.getByText('Retry behavior')).toBeVisible()
  await expect(preview.getByText('Implement bounded retries')).toBeVisible()
  await expect(preview.getByText(/depends on: task-prerequisite/)).toBeVisible()
  await expect(preview.getByText(/req-retries, design-runtime/)).toBeVisible()
  await expect.poll(() => bundleReads).toBeGreaterThan(1)
  await preview.getByRole('button', { name: 'Approve task set' }).click()
  await expect.poll(() => approved).toBe(true)
  await page.getByRole('navigation', { name: 'Primary' }).getByRole('link', { name: 'Tasks', exact: true }).click()
  await expect(page.getByText('Implement bounded retries')).toBeVisible()
})

test('a viewer can read planning and a pending bundle without mutation affordances', async ({ page }) => {
  await initShell(page)
  let mutationRequests = 0
  const readOnlySession = {
    id: 'session-viewer',
    title: 'Review safe retries',
    status: 'active' as const,
    goal: 'bundle' as const,
    produced_bundle_id: 'bundle-viewer',
    workspace: 'demo',
    created_at: '2026-08-06T10:00:00Z',
    updated_at: '2026-08-06T10:05:00Z',
  }
  await page.route('**/v1/**', async (route) => {
    const request = route.request()
    const path = new URL(request.url()).pathname
    if (request.method() !== 'GET') mutationRequests++
    if (path === '/v1/workspaces') return route.fulfill({ json: [{ id: 'demo', name: 'Demo' }] })
    if (path === '/v1/me')
      return route.fulfill({ json: callerIdentity({ id: 'usr_viewer', role: 'viewer' }, route.request()) })
    if (path === '/v1/workspace') return route.fulfill({ json: { workspace: 'demo', repos: ['conveyor'] } })
    if (path === '/v1/workspace/config') return route.fulfill({ json: planningConfig })
    if (isBoardLanePath(path)) return fulfillBoardLanes(route)
    if (path === '/v1/planning-sessions') return route.fulfill({ json: [readOnlySession] })
    if (path === '/v1/planning-sessions/session-viewer') return route.fulfill({ json: readOnlySession })
    if (path === '/v1/planning-sessions/session-viewer/messages')
      return route.fulfill({
        json: [
          {
            session_id: 'session-viewer',
            seq: 1,
            role: 'assistant',
            content: 'Readable plan',
            workspace: 'demo',
            created_at: '2026-08-06T10:01:00Z',
          },
        ],
      })
    if (path === '/v1/planning-bundles')
      return route.fulfill({
        json: [
          {
            id: 'bundle-viewer',
            session_id: 'session-viewer',
            title: 'Safe retry delivery',
            status: 'pending',
            documents: [{ kind: 'requirement', id: 'req-retries', version: 2, title: 'Retry behavior' }],
            tasks: [
              {
                member_id: 'task-a',
                title: 'Implement retries',
                body: 'Keep retries finite.',
                repo: 'conveyor',
                depends_on: [],
                context: {},
              },
            ],
            workspace: 'demo',
            created_at: '2026-08-06T10:05:00Z',
          },
        ],
      })
    return route.fulfill({ json: [] })
  })

  await page.goto('/w/demo/planning')
  await expect(page.getByRole('heading', { name: 'Planning' })).toBeVisible()
  await expect(page.getByText('Readable plan')).toBeVisible()
  const preview = page.getByRole('region', { name: 'Planning bundle preview' })
  await expect(preview.getByText('Safe retry delivery')).toBeVisible()
  await expect(page.getByRole('button', { name: 'New session' })).toHaveCount(0)
  await expect(page.getByRole('button', { name: 'Abandon' })).toHaveCount(0)
  await expect(page.getByLabel('Planning message')).toHaveCount(0)
  await expect(preview.getByRole('button', { name: 'Reject' })).toHaveCount(0)
  await expect(preview.getByRole('button', { name: 'Approve task set' })).toHaveCount(0)
  expect(mutationRequests).toBe(0)
})

test('planning restores durable messages, tool markers, and streams a new turn', async ({ page }) => {
  await initShell(page)
  await page.addInitScript(() => {
    const originalFetch = window.fetch.bind(window)
    window.fetch = async (input, init) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
      if (url.includes('/v1/planning-sessions/session-retries/messages') && init?.method === 'POST') {
        ;(window as Window & { __planningPosted?: string }).__planningPosted = String(init.body ?? '')
        const encoder = new TextEncoder()
        const stream = new ReadableStream<Uint8Array>({
          start(controller) {
            controller.enqueue(
              encoder.encode(
                [
                  'data: {"type":"start"}',
                  '',
                  'data: {"type":"text-delta","delta":"Drafting the requirement."}',
                  '',
                  'data: {"type":"system-correction","text":"Live correction row","detail":"live correction detail"}',
                  '',
                  'data: {"type":"text-delta","delta":" Continuing safely."}',
                  '',
                ].join('\n'),
              ),
            )
            window.setTimeout(() => {
              controller.enqueue(encoder.encode('data: {"type":"finish"}\n\ndata: [DONE]\n\n'))
              controller.close()
            }, 1_500)
          },
        })
        return new Response(stream, {
          status: 200,
          headers: {
            'Content-Type': 'text/event-stream',
            'X-Vercel-AI-UI-Message-Stream': 'v1',
          },
        })
      }
      return originalFetch(input, init)
    }
  })
  const session = {
    id: 'session-retries',
    title: 'Plan retry behavior',
    status: 'active',
    model: 'gpt-plan',
    effort: 'high',
    exploration_output_tokens: 12000,
    primary_repo: 'conveyor',
    pinned_revisions: { conveyor: '0123456789abcdef' },
    workspace: 'demo',
    created_at: '2026-07-30T10:00:00Z',
    updated_at: '2026-07-30T10:10:00Z',
  }
  const messages = [
    {
      session_id: session.id,
      seq: 1,
      role: 'user',
      content: 'Plan bounded retries.',
      workspace: 'demo',
      created_at: '2026-07-30T10:01:00Z',
    },
    {
      session_id: session.id,
      seq: 2,
      role: 'assistant',
      content: 'I found the approved queue contract.',
      parts: [
        {
          type: 'tool-input-available',
          toolName: 'read_approved_spec',
          toolCallId: 'call-1',
          input: { task_id: 'task-1' },
        },
      ],
      workspace: 'demo',
      created_at: '2026-07-30T10:02:00Z',
    },
    {
      session_id: session.id,
      seq: 3,
      role: 'tool',
      content: '',
      parts: [
        {
          type: 'tool-output-available',
          toolCallId: 'call-1',
          output: { title: 'Queue contract' },
        },
      ],
      workspace: 'demo',
      created_at: '2026-07-30T10:02:01Z',
    },
    {
      session_id: session.id,
      seq: 4,
      role: 'system',
      content: 'planning_step parse detail',
      parts: [
        {
          type: 'system-correction',
          text: "The assistant's response needed correction — retrying.",
          detail: 'planning_step parse detail',
        },
      ],
      workspace: 'demo',
      created_at: '2026-07-30T10:02:02Z',
    },
    {
      session_id: session.id,
      seq: 5,
      role: 'assistant',
      content: '',
      parts: [
        {
          type: 'tool-input-available',
          toolName: 'finalize_blueprint',
          toolCallId: 'call-corrected',
        },
        {
          type: 'tool-input-available',
          toolName: 'read_artifact',
          toolCallId: 'call-deferred',
        },
        {
          type: 'tool-input-available',
          toolName: 'read_requirement',
          toolCallId: 'call-failed',
        },
        {
          type: 'tool-input-available',
          toolName: 'read_cancelled',
          toolCallId: 'call-cancelled',
        },
      ],
      workspace: 'demo',
      created_at: '2026-07-30T10:02:03Z',
    },
    {
      session_id: session.id,
      seq: 6,
      role: 'tool',
      content: '',
      parts: [
        {
          type: 'tool-output-error',
          toolCallId: 'call-corrected',
          output: { status: 'invalid' },
        },
        {
          type: 'tool-output-error',
          toolCallId: 'call-deferred',
          output: { status: 'deferred' },
        },
        {
          type: 'tool-output-error',
          toolCallId: 'call-failed',
          output: { status: 'failed' },
        },
        {
          type: 'tool-output-error',
          toolCallId: 'call-cancelled',
          output: { status: 'cancelled' },
        },
      ],
      workspace: 'demo',
      created_at: '2026-07-30T10:02:04Z',
    },
  ]
  await page.route('**/v1/**', async (route) => {
    const shell = shellResponse(route)
    if (shell) return await shell
    const url = new URL(route.request().url())
    if (url.pathname === '/v1/requirements') return route.fulfill({ json: [] })
    if (url.pathname === '/v1/planning-sessions') return route.fulfill({ json: [session] })
    if (url.pathname === `/v1/planning-sessions/${session.id}/messages` && route.request().method() === 'GET') {
      return route.fulfill({ json: messages })
    }
    if (url.pathname === `/v1/planning-sessions/${session.id}/messages`) {
      return route.fulfill({
        status: 200,
        headers: {
          'Content-Type': 'text/event-stream',
          'X-Vercel-AI-UI-Message-Stream': 'v1',
        },
        body: [
          'data: {"type":"start"}',
          '',
          'data: {"type":"text-delta","delta":"Drafting the requirement."}',
          '',
          'data: {"type":"system-correction","text":"Live correction row","detail":"live correction detail"}',
          '',
          'data: {"type":"text-delta","delta":" Continuing safely."}',
          '',
          'data: {"type":"finish"}',
          '',
          'data: [DONE]',
          '',
          '',
        ].join('\n'),
      })
    }
    return route.fulfill({ json: [] })
  })

  await page.goto('/w/demo/planning')
  await expect(page.getByText('Plan bounded retries.')).toBeVisible()
  await expect(page.getByText('I found the approved queue contract.')).toBeVisible()
  await expect(page.getByText('read_approved_spec')).toBeVisible()
  await expectStructuralCorrection(page, "The assistant's response needed correction — retrying.")
  await page.getByText('Technical details').click()
  await expect(page.getByText('planning_step parse detail')).toBeVisible()
  await expect(page.getByText('finalize_blueprint corrected')).toBeVisible()
  await expect(page.getByText('read_artifact deferred')).toBeVisible()
  await expect(page.getByText('read_requirement failed')).toBeVisible()
  await expect(page.getByText('read_cancelled cancelled')).toBeVisible()
  await expect(page.getByLabel('read_approved_spec: complete')).toHaveCount(1)
  await expect(page.getByText(/Queue contract/)).toHaveCount(0)
  await expect(page.getByText('gpt-plan · high')).toBeVisible()
  await expect(page.getByText('12,000 tokens/call')).toBeVisible()
  await expect(page.getByText('conveyor@0123456789ab')).toBeVisible()

  await page.getByLabel('Planning message').fill('Draft a requirement with stable statements.')
  await page.getByRole('button', { name: 'Send' }).click()
  await expectStructuralCorrection(page, 'Live correction row')
  await expect
    .poll(() =>
      page.evaluate(
        () => JSON.parse((window as Window & { __planningPosted?: string }).__planningPosted ?? '{}').message?.content,
      ),
    )
    .toBe('Draft a requirement with stable statements.')
})

test('Planning reads every history page', async ({ page }) => {
  await initShell(page)
  const at = (minutes: number) => new Date(Date.UTC(2026, 11, 1, 9, 0) - minutes * 60_000).toISOString()
  // The server answers at most 100 records here, although the page asks for
  // 200. The session with a chat and a bundle is on the second page of 150.
  const sessions = Array.from({ length: 150 }, (_, index) => ({
    id: `session-${index + 1}`,
    title: `History session ${index + 1}`,
    status: 'active',
    goal: 'bundle',
    produced_bundle_id: index === 119 ? 'bundle-3' : undefined,
    workspace: 'demo',
    created_at: at(index),
    updated_at: at(index),
  }))
  const messages = Array.from({ length: 5 }, (_, index) => ({
    session_id: 'session-120',
    seq: index + 1,
    role: index % 2 ? 'assistant' : 'user',
    content: `History message ${index + 1}`,
    workspace: 'demo',
    created_at: at(-index),
  }))
  const bundles = [1, 2, 3].map((number) => ({
    id: `bundle-${number}`,
    session_id: 'session-120',
    title: `History bundle ${number}`,
    status: 'pending',
    documents: [{ kind: 'requirement', id: 'req-retries', version: 1, title: 'Retry behavior' }],
    tasks: [{ member_id: 'one', title: 'History task', body: 'Fixture.', repo: 'conveyor' }],
    workspace: 'demo',
    created_at: at(number),
  }))
  const requests: Record<string, string[]> = {}
  const answerPage = (route: Route, rows: unknown[], size: number) => {
    const url = new URL(route.request().url())
    const offset = Number(url.searchParams.get('offset') ?? 0)
    const limit = Number(url.searchParams.get('limit') ?? 100)
    requests[url.pathname] = [
      ...(requests[url.pathname] ?? []),
      `${url.searchParams.get('limit')},${url.searchParams.get('offset')}`,
    ]
    return route.fulfill({
      json: rows.slice(offset, offset + Math.min(limit, size)),
      headers: { 'X-Conveyor-Total': String(rows.length) },
    })
  }
  await page.route('**/v1/**', async (route) => {
    const shell = shellResponse(route)
    if (shell) return await shell
    const path = new URL(route.request().url()).pathname
    if (path === '/v1/planning-sessions') return answerPage(route, sessions, 100)
    if (path === '/v1/planning-bundles') return answerPage(route, bundles, 2)
    if (path === '/v1/planning-sessions/session-120/messages') return answerPage(route, messages, 3)
    if (path === '/v1/planning-sessions/session-120') return route.fulfill({ json: sessions[119] })
    if (path === '/v1/pending-proposals')
      return route.fulfill({
        json: {
          items: [],
          attention: { task_count: 2, pending_proposal_count: 101, operator_decisions: 104, total: 104 },
        },
      })
    return route.fulfill({ json: [] })
  })

  await page.goto('/w/demo/planning?session=session-120')
  const titles = page.locator('aside button strong').filter({ hasText: 'History session' })
  await expect(titles).toHaveText(sessions.map((session) => session.title))
  expect(new Set(await titles.allTextContents()).size).toBe(150)
  await expect(page.getByRole('region', { name: 'Planning bundle preview' })).toContainText('History bundle 3')
  await expect(page.getByText(/^History message \d$/)).toHaveText(messages.map((message) => message.content))
  // Each page starts after the rows received, not after the rows asked for.
  expect(requests['/v1/planning-sessions'].slice(0, 2)).toEqual(['200,0', '200,100'])
  expect(requests['/v1/planning-bundles'].slice(0, 2)).toEqual(['200,0', '200,2'])
  expect(requests['/v1/planning-sessions/session-120/messages'].slice(0, 2)).toEqual(['200,0', '200,3'])
  // The badge states the whole count of decisions, and no item list holds it.
  await expect(page.getByRole('navigation', { name: 'Primary' }).getByRole('link', { name: /^Inbox/ })).toContainText(
    '104',
  )
})

test('requirements deep-link exact versions, render statements, diff pending intent, and guard confirmation', async ({
  page,
}) => {
  await initShell(page)
  const confirmed = {
    ...requirement.pending_versions[0],
    version: 1,
    confirmed: true,
    confirmed_at: '2026-07-30T10:06:00Z',
    content: 'Keep retries bounded.\n\n```conveyor:requirements\n- id: REQ-1\n  statement: Retries stop.\n```',
    statements: [{ id: 'REQ-1', statement: 'Retries stop.' }],
  }
  const pending2 = {
    ...requirement.pending_versions[0],
    version: 2,
    origin: 'operator',
    origin_session_id: undefined,
    content:
      'Keep retries bounded and observable.\n\n```conveyor:requirements\n- id: REQ-1\n  statement: Retries stop after a finite limit.\n  acceptance_criteria:\n    - id: AC-1.1\n      statement: The record shows the limit.\n```',
    statements: [
      {
        id: 'REQ-1',
        statement: 'Retries stop after a finite limit.',
        acceptance_criteria: [{ id: 'AC-1.1', statement: 'The record shows the limit.' }],
      },
    ],
  }
  const pending3 = {
    ...pending2,
    version: 3,
    origin: 'drift_amendment',
    origin_session_id: undefined,
    origin_drift_id: 'drift-1',
  }
  const view = {
    ...requirement,
    current_version: confirmed,
    pending_versions: [pending2, pending3],
    migrated_seed: false,
    confirmation_eligible: true,
  }
  let ifMatch = ''
  let confirmedVersion = 0
  await page.route('**/v1/**', async (route) => {
    const shell = shellResponse(route)
    if (shell) return await shell
    const url = new URL(route.request().url())
    if (url.pathname === '/v1/requirements') return route.fulfill({ json: [summarizeRequirement(view)] })
    if (url.pathname === '/v1/requirements/req-retries') return route.fulfill({ json: view })
    if (url.pathname === '/v1/requirements/req-retries/insights/documents')
      return route.fulfill({ json: noInsightDocuments })
    if (url.pathname === '/v1/requirements/req-retries/versions')
      return route.fulfill({ json: [confirmed, pending2, pending3] })
    if (url.pathname === '/v1/requirements/req-retries/events')
      return route.fulfill({ json: documentEventPage(requirementEvents) })
    const confirmation = /\/versions\/(\d+)\/confirm$/.exec(url.pathname)
    if (confirmation) {
      confirmedVersion = Number(confirmation[1])
      ifMatch = route.request().headers()['if-match'] ?? ''
      return route.fulfill({
        json: { requirement: view.requirement, version: pending2 },
      })
    }
    return route.fulfill({ json: [] })
  })

  await page.goto('/w/demo/requirements?requirement=req-retries&tab=changes&target=2')
  await expect(page.getByLabel('Target version', { exact: true })).toHaveValue('2')
  await expect(page.getByLabel('Base version', { exact: true })).toHaveValue('1')
  await expect(page.getByText('Written by an operator').first()).toBeVisible()
  const diff = page.getByRole('region', { name: 'Version comparison', exact: true })
  await expect(diff.locator('ins').filter({ hasText: 'and observable' })).toBeVisible()
  await page.getByRole('tab', { name: 'document', exact: true }).click()
  const statements = page.getByRole('region', { name: 'Requirement statements' })
  await expect(statements.getByRole('link', { name: 'Link to REQ-1' })).toBeVisible()
  const statement = statements
    .getByRole('listitem')
    .filter({ has: page.getByRole('link', { name: 'Link to REQ-1', exact: true }) })
    .getByRole('paragraph')
    .filter({ hasText: /^Retries stop after a finite limit\.$/ })
  await expect(statement).toBeVisible()
  // The statement fills its card's measure instead of balancing its lines (REQ-2 AC-2.1).
  await expect(statement).not.toHaveCSS('text-wrap', /\bbalance\b/)
  await expect(statements.getByRole('heading', { name: 'Acceptance criteria', exact: true })).toBeVisible()
  const criterionLink = statements.getByRole('link', { name: 'Link to AC-1.1', exact: true })
  await expect(criterionLink).toHaveText('AC-1.1')
  await expect(criterionLink).toHaveAttribute('href', '#ac-1.1')
  await expect(statements.locator('[id="ac-1.1"]')).toBeVisible()
  await expect(page.getByText('conveyor:requirements')).toHaveCount(0)
  await page.getByRole('tab', { name: 'history', exact: true }).click()
  await page.getByRole('button', { name: 'Compare version 2', exact: true }).click()
  const attention = page.getByRole('region', { name: 'Needs your attention' })
  await expect(attention.getByRole('button', { name: /^Confirm version/ })).toHaveCount(1)
  await attention.getByRole('button', { name: 'Confirm version 2' }).click()
  await page.getByRole('dialog').getByRole('button', { name: 'Confirm version 2' }).click()
  await expect.poll(() => confirmedVersion).toBe(2)
  expect(ifMatch).toBe('"1"')
})

// Visual record for the pull request: a requirement statement that spans
// several lines, with a criterion beneath it, at 375 px and a desktop width.
// The task scratch directory named by CONVEYOR_SCREENSHOT_DIR keeps a local
// copy, and the Playwright report carries each attachment.
for (const width of [375, 1280]) {
  test(`a multi-line requirement statement screenshot at ${width} px`, async ({ page }, testInfo) => {
    const statement =
      'When a delivery attempt fails with a retryable error, the system shall schedule another attempt after a growing delay, record the failed attempt with its cause, and stop after the workspace retry limit so that an operator can see why the delivery ended.'
    const criterion =
      'When an attempt fails and the workspace retry limit is not reached, the system shall show the next attempt time, the number of attempts that remain, and the recorded cause of the failure on the delivery record before the next attempt starts.'
    const confirmed = {
      ...requirement.pending_versions[0],
      confirmed: true,
      confirmed_at: '2026-07-30T10:06:00Z',
      content: 'Keep retries bounded.',
      statements: [
        { id: 'REQ-1', statement, acceptance_criteria: [{ id: 'AC-1.1', statement: criterion }] },
        {
          id: 'REQ-12',
          statement: 'An operator can read every recorded attempt.',
          acceptance_criteria: [
            { id: 'AC-12.9', statement: 'The record lists each attempt in order.' },
            { id: 'AC-12.10', statement: criterion },
          ],
        },
      ],
    }
    const view = { ...requirement, current_version: confirmed, pending_versions: [], migrated_seed: false }
    await page.setViewportSize({ width, height: 900 })
    await initShell(page)
    await page.route('**/v1/**', async (route) => {
      const shell = shellResponse(route)
      if (shell) return await shell
      const url = new URL(route.request().url())
      if (url.pathname === '/v1/requirements') return route.fulfill({ json: [summarizeRequirement(view)] })
      if (url.pathname === '/v1/requirements/req-retries') return route.fulfill({ json: view })
      if (url.pathname === '/v1/requirements/req-retries/versions') return route.fulfill({ json: [confirmed] })
      if (url.pathname === '/v1/requirements/req-retries/events')
        return route.fulfill({ json: documentEventPage(requirementEvents) })
      return route.fulfill({ json: [] })
    })

    await page.goto('/w/demo/requirements?requirement=req-retries')
    const statements = page.getByRole('region', { name: 'Requirement statements' })
    await expect(statements.getByText(statement, { exact: true })).toBeVisible()
    await expect(statements.getByText(criterion, { exact: true })).toHaveCount(2)
    await expect(statements.getByRole('heading', { name: 'Acceptance criteria', exact: true })).toHaveCount(2)
    // A long identifier stays whole on one line beside its text.
    const longLabel = statements.getByRole('link', { name: 'Link to AC-12.10', exact: true })
    await expect(longLabel).toHaveText('AC-12.10')
    expect(await longLabel.evaluate((element) => element.scrollWidth - element.clientWidth)).toBe(0)
    expect((await longLabel.boundingBox())?.height).toBe(20)
    await page.evaluate(() => document.fonts.ready)
    await statements.evaluate((element) => element.scrollIntoView({ block: 'center' }))
    expect(await page.evaluate(() => document.documentElement.scrollWidth - innerWidth)).toBe(0)
    const shots = process.env.CONVEYOR_SCREENSHOT_DIR
    const file = `requirement-statement-${width}.png`
    const image = await page.screenshot({ path: shots ? `${shots}/${file}` : undefined })
    await testInfo.attach(file, { body: image, contentType: 'image/png' })
    await longLabel.focus()
    await page.keyboard.press('Enter')
    await expect(page).toHaveURL(/#ac-12\.10$/)
    await expect(page.locator('[id="ac-12.10"]')).toBeInViewport()
  })
}

test('requirement confirmation explains superseded versions separately from If-Match races', async ({ context }) => {
  // Each row opens its own page over fresh mocked state.
  test.setTimeout(120_000)
  for (const row of confirmRows) await test.step(row.name, () => runConfirmRow(context, row))
})

// What a requirement page does when a person confirms a version, one row per
// case. `served` holds the versions of the mocked document at the start. A
// confirm that the mock accepts changes them as the server does.
interface ServedVersions {
  current: number
  pending: number[]
  retired?: number[]
  archived?: boolean
}

interface ConfirmRow {
  name: string
  served: ServedVersions
  run: (at: ConfirmStage) => Promise<void>
}

const confirmConflicts = {
  superseded: {
    error: 'requirement_version_superseded',
    shown: 'This requirement version was superseded by a newer confirmed version and can no longer be confirmed.',
  },
  changed: {
    error: 'requirement_current_version_mismatch',
    shown: 'This requirement changed while you were reviewing it. Refresh and choose the version again.',
  },
  archived: {
    error: 'requirement_archived',
    shown: 'This requirement is archived. Restore it before confirming a version.',
  },
}

const permanence = 'These versions will stay in history. You can never confirm them.'

function confirmView({ current, pending, retired = [], archived = false }: ServedVersions) {
  const version = (number: number) => ({
    ...requirement.pending_versions[0],
    version: number,
    confirmed: number === current,
    retired: retired.includes(number),
  })
  return {
    view: {
      ...requirement,
      requirement: { ...requirement.requirement, current_version: current, archived },
      current_version: version(current),
      pending_versions: pending.map(version),
      staleness: { delivery_after_intent: false, deliveries: [], active_drift: [] },
    },
    versions: [current, ...retired, ...pending].sort((left, right) => left - right).map(version),
  }
}

function heldUntilReleased() {
  let release = () => {}
  const held = new Promise<void>((resolve) => {
    release = resolve
  })
  return { held, release }
}

class ConfirmStage {
  readonly dialog: Locator
  readonly attention: Locator
  readonly posts: { address: string; ifMatch?: string; proof: boolean; body: unknown }[] = []
  // Each read of the document and each confirm, in the order of the answers.
  readonly log: string[] = []
  refusal?: { error: string; shown: string }
  holdConfirm?: Promise<void>
  holdRead?: Promise<void>
  failReads = false
  candidates: { id: string; title: string }[] = []
  constructor(
    readonly page: Page,
    public served: ServedVersions,
  ) {
    this.dialog = page.getByRole('dialog')
    this.attention = page.getByRole('region', { name: 'Needs your attention' })
  }

  async route() {
    // Every dialog that enters the page, also one that leaves at once.
    await this.page.addInitScript(() => {
      const seen: string[] = []
      Object.assign(window, { seenDialogs: seen })
      new MutationObserver((records) => {
        for (const node of records.flatMap((record) => [...record.addedNodes])) {
          if (!(node instanceof Element)) continue
          const dialog = node.matches('[role="dialog"]') ? node : node.querySelector('[role="dialog"]')
          if (dialog) seen.push(dialog.getAttribute('aria-label') ?? '')
        }
      }).observe(document, { childList: true, subtree: true })
    })
    await this.page.route('**/v1/**', async (route) => {
      const shell = shellResponse(route)
      if (shell) return await shell
      const request = route.request()
      const url = new URL(request.url())
      if (url.pathname === '/v1/requirements')
        return route.fulfill({ json: [summarizeRequirement(confirmView(this.served).view)] })
      if (url.pathname === '/v1/requirements/req-retries') {
        await this.holdRead
        this.log.push(this.failReads ? 'failed read' : 'read')
        if (this.failReads) return route.fulfill({ status: 503, json: { message: 'The document store is busy.' } })
        return route.fulfill({ json: confirmView(this.served).view })
      }
      if (url.pathname === '/v1/requirements/req-retries/versions')
        return route.fulfill({ json: confirmView(this.served).versions })
      if (url.pathname === '/v1/requirements/req-retries/checkpoint-context-candidates') {
        this.log.push('candidates')
        return route.fulfill({ json: this.candidates })
      }
      if (url.pathname === '/v1/requirements/req-retries/events') return route.fulfill({ json: documentEventPage([]) })
      const target = Number(/^\/v1\/requirements\/req-retries\/versions\/(\d+)\/confirm$/.exec(url.pathname)?.[1])
      if (target && request.method() === 'POST') {
        this.posts.push({
          address: url.pathname + url.search,
          ifMatch: request.headers()['if-match'],
          proof: Boolean(request.headers()['x-conveyor-csrf']),
          body: request.postDataJSON(),
        })
        await this.holdConfirm
        this.log.push(`confirm ${target}`)
        if (this.refusal)
          return route.fulfill({ status: 409, json: { error: this.refusal.error, message: 'the server refused' } })
        const { pending, retired = [] } = this.served
        this.served = {
          current: target,
          pending: pending.filter((version) => version > target),
          retired: [...retired, ...pending.filter((version) => version < target)],
        }
        const { view } = confirmView(this.served)
        return route.fulfill({ json: { requirement: view.requirement, version: view.current_version } })
      }
      return route.fulfill({ json: [] })
    })
  }

  confirm(version: number) {
    return this.attention.getByRole('button', { name: `Confirm version ${version}`, exact: true })
  }
  get send() {
    return this.dialog.getByRole('button', { name: /^Confirm/ })
  }
  get note() {
    return this.dialog.getByRole('textbox', { name: 'Why are you dismissing earlier versions?' })
  }
  get heading() {
    return this.page.getByRole('heading', { name: 'Retry behavior' })
  }
  dialogs() {
    return this.page.evaluate(() => (window as unknown as { seenDialogs: string[] }).seenDialogs)
  }

  sent(version: number, ifMatch: number, note?: string) {
    return {
      address: `/v1/requirements/req-retries/versions/${version}/confirm?workspace_id=demo`,
      ifMatch: `"${ifMatch}"`,
      proof: true,
      body: note === undefined ? null : { note },
    }
  }

  // Opens the dialog and checks all it says before anything is sent.
  async open(version: number, lower: number[]) {
    const before = { posts: [...this.posts], log: [...this.log] }
    await this.confirm(version).click()
    await expect(this.dialog, 'a dialog asks before anything is sent').toHaveAccessibleName(
      `Confirm version ${version} of Retry behavior`,
    )
    await expect(this.dialog.getByRole('heading', { name: `Confirm version ${version}?` })).toBeVisible()
    await expect(this.dialog.getByText('Retry behavior', { exact: true })).toBeVisible()
    await expect(this.dialog.getByRole('listitem')).toHaveText(lower.map((dismissed) => `Version ${dismissed}`))
    await expect(this.dialog.getByText(permanence, { exact: true })).toBeVisible()
    await expect(this.note).toHaveValue('')
    await expect(this.send).toBeEnabled()
    expect({ posts: this.posts, log: this.log }, 'the dialog opens before anything is sent').toEqual(before)
  }

  // The dialog after a refusal: the reason, and Close as the only control.
  async expectRefused(version: number, message: string) {
    await expect(this.dialog.getByRole('alert')).toHaveText(message)
    await expect(this.dialog.getByRole('alert')).toBeFocused()
    await expect(this.dialog.getByRole('heading')).toHaveText(`Version ${version} was not confirmed`)
    await expect(this.dialog.getByText('Retry behavior', { exact: true })).toBeVisible()
    await expect(this.dialog.getByRole('listitem')).toHaveCount(0)
    await expect(this.dialog.getByRole('textbox')).toHaveCount(0)
    await expect(this.dialog.getByRole('button')).toHaveText(['Close'])
  }

  async refresh() {
    await this.page.evaluate(() =>
      (window as unknown as { __conveyorQueryClient: QueryClient }).__conveyorQueryClient.invalidateQueries({
        queryKey: ['requirement', 'demo'],
      }),
    )
  }
}

async function runConfirmRow(context: BrowserContext, row: ConfirmRow) {
  const page = await context.newPage()
  try {
    await initShell(page)
    const stage = new ConfirmStage(page, row.served)
    await stage.route()
    await page.goto('/w/demo/requirements?requirement=req-retries')
    await expect(stage.confirm(row.served.pending[0])).toBeEnabled()
    await row.run(stage)
  } finally {
    await page.close()
  }
}

const confirmRows: ConfirmRow[] = [
  {
    name: 'a superseded version with nothing below it: refused at once, with no dialog',
    served: { current: 1, pending: [2, 3] },
    run: async (at) => {
      const { attention, page } = at
      // On a phone the message must be on screen too.
      await page.setViewportSize({ width: 375, height: 812 })
      const reload = heldUntilReleased()
      at.refusal = confirmConflicts.superseded
      const sending = heldUntilReleased()
      at.holdConfirm = sending.held
      at.log.length = 0
      await at.confirm(2).dblclick()
      await expect(attention.getByRole('button', { name: 'Confirming…' })).toBeDisabled()
      for (const other of ['Confirm version 3', 'Revise', 'Dismiss'])
        for (const control of await attention.getByRole('button', { name: other, exact: true }).all())
          await expect(control, `${other} waits for the confirm`).toBeDisabled()
      at.holdRead = reload.held
      at.served = { current: 4, pending: [5, 6], retired: [2, 3] }
      sending.release()
      await expect(attention).toContainText(
        'This requirement version was superseded by a newer confirmed version and can no longer be confirmed.',
      )
      await expect(at.confirm(3), 'nothing acts before the document is read again').toBeDisabled()
      reload.release()
      // The reload removes the row of the refused version, not its message.
      await expect(at.confirm(6)).toBeEnabled()
      await expect(attention).not.toContainText('Version 2 is waiting for you')
      const message = page.getByRole('alert').filter({ hasText: confirmConflicts.superseded.shown })
      await expect(message).toBeInViewport()
      await expect(message).toBeFocused()
      expect(at.log).toEqual(['confirm 2', 'read'])
      expect(at.posts).toEqual([at.sent(2, 1)])
      expect(await at.dialogs(), 'a confirm that dismisses nothing opens no dialog').toEqual([])
      at.refusal = undefined
      at.holdConfirm = undefined
      await at.open(6, [5])
      await expect(message, 'a new act removes the old message').toHaveCount(0)
      await at.send.click()
      await expect(at.dialog).toHaveCount(0)
      expect(at.posts).toEqual([at.sent(2, 1), at.sent(6, 4)])
      expect(await at.dialogs()).toEqual(['Confirm version 6 of Retry behavior'])
    },
  },
  {
    name: 'an If-Match race: the reason, one reload, and the new versions in the next dialog, also when the reload fails',
    served: { current: 1, pending: [2, 3] },
    run: async (at) => {
      at.log.length = 0
      at.refusal = confirmConflicts.changed
      const sending = heldUntilReleased()
      at.holdConfirm = sending.held
      await at.open(3, [2])
      await at.note.fill('Out of date.')
      await at.send.dblclick()
      await expect(at.send).toHaveText('Confirming…')
      await expect(at.send).toBeDisabled()
      await expect(at.dialog.getByRole('button', { name: 'Cancel' })).toBeDisabled()
      await at.page.keyboard.press('Escape')
      await at.page.mouse.click(4, 4)
      await expect(at.note, 'the dialog stays while the confirm runs').toHaveValue('Out of date.')
      at.served = { current: 2, pending: [3, 4] }
      sending.release()
      await at.expectRefused(3, confirmConflicts.changed.shown)
      await expect(at.confirm(4)).toBeAttached()
      expect(at.log).toEqual(['confirm 3', 'read'])
      expect(at.posts).toEqual([at.sent(3, 1, 'Out of date.')])
      await at.dialog.getByRole('button', { name: 'Close' }).click()
      await expect(at.dialog).toHaveCount(0)
      await expect(at.confirm(3)).toBeFocused()
      at.holdConfirm = undefined
      await at.open(4, [3])
      expect(at.posts, 'nothing sent the refused confirm again').toHaveLength(1)

      // The next refusal cannot read the document again. The reason stays, and
      // nothing acts until a read succeeds. A phone shows all of it.
      await at.page.setViewportSize({ width: 375, height: 812 })
      at.failReads = true
      at.served = { current: 3, pending: [4, 5] }
      at.log.length = 0
      await at.send.click()
      await at.expectRefused(4, confirmConflicts.changed.shown)
      const refresh = at.page.getByRole('button', { name: 'Refresh', exact: true, includeHidden: true })
      await expect(refresh).toHaveCount(1)
      await at.expectRefused(4, confirmConflicts.changed.shown)
      await at.dialog.getByRole('button', { name: 'Close' }).click()
      const failure = at.page.getByRole('alert').filter({ hasText: 'The document store is busy.' })
      await expect(failure).toBeInViewport()
      await expect(at.heading).toBeFocused()
      await expect(at.page.getByRole('button', { name: /^Confirm version/ })).toHaveCount(0)
      at.failReads = false
      at.refusal = undefined
      const again = heldUntilReleased()
      at.holdRead = again.held
      await refresh.click()
      await expect(refresh, 'the failure stays while the next read runs').toHaveAttribute('aria-disabled', 'true')
      await expect(failure).toBeVisible()
      again.release()
      await expect(failure).toHaveCount(0)
      expect(at.log).toEqual(['confirm 4', 'failed read', 'failed read', 'read'])

      // A pasted note of 2,001 characters keeps 2,000, and an emoji counts once.
      await at.open(5, [4])
      const kept = `${'a'.repeat(1999)}\u{1F600}`
      await at.note.focus()
      await at.page.evaluate((text) => document.execCommand('insertText', false, text), `${kept}x`)
      await expect(at.dialog.getByText('2000 / 2000 characters')).toBeVisible()
      await expect(at.note).toHaveValue(kept)
      await at.send.click()
      await expect(at.dialog).toHaveCount(0)
      await expect(at.attention).toContainText('Nothing needs your attention')
      expect(at.posts).toEqual([at.sent(3, 1, 'Out of date.'), at.sent(4, 2), at.sent(5, 3, kept)])
      expect(await at.dialogs()).toEqual([3, 4, 5].map((version) => `Confirm version ${version} of Retry behavior`))
    },
  },
  {
    name: 'a confirm that dismisses an earlier version: the note, then the attach offer',
    served: { current: 1, pending: [2, 3] },
    run: async (at) => {
      at.candidates = [{ id: 'paused-task', title: 'Paused at a checkpoint' }]
      await at.page.getByRole('tab', { name: 'history', exact: true }).click()
      await expect(at.page.getByRole('region', { name: 'Version history' })).toBeVisible()
      await at.page.getByRole('tab', { name: 'document', exact: true }).click()
      await expect(at.confirm(3)).toBeEnabled()
      at.log.length = 0
      for (const way of ['Cancel', 'Close', 'Escape']) {
        await at.open(3, [2])
        await at.note.fill('Never sent.')
        if (way === 'Cancel') await at.dialog.getByRole('button', { name: 'Cancel' }).click()
        else if (way === 'Close') await at.page.mouse.click(4, 4)
        else await at.page.keyboard.press('Escape')
        await expect(at.dialog).toHaveCount(0)
        expect(at.posts, `${way} sends nothing`).toEqual([])
        await expect(at.confirm(3), way).toBeFocused()
      }
      expect({ posts: at.posts, log: at.log }, 'leaving the dialog sends and reads nothing').toEqual({
        posts: [],
        log: [],
      })
      await at.open(3, [2])
      const shots = process.env.CONVEYOR_SCREENSHOT_DIR
      await at.note.fill('  Version 3 covers the same change.\n\nSee the review.  ')
      if (shots)
        for (const [width, height] of [
          [375, 812],
          [1280, 900],
        ]) {
          await at.page.setViewportSize({ width, height })
          await at.page.screenshot({ path: `${shots}/confirm-requirement-${width}.png`, animations: 'disabled' })
        }
      await at.send.click()
      const offer = at.page.getByRole('dialog', { name: 'Attach confirmed requirement' })
      await expect(offer).toContainText('Paused at a checkpoint')
      expect(at.posts).toEqual([at.sent(3, 1, 'Version 3 covers the same change.\n\nSee the review.')])
      await expect.poll(() => [...at.log].sort()).toEqual(['candidates', 'confirm 3', 'read'])
      expect(at.served).toEqual({ current: 3, pending: [], retired: [2] })
      // The offer ends with its view and does not come back with it.
      const seen = await at.dialogs()
      expect(seen.at(-1)).toBe('Attach confirmed requirement')
      await at.page.goBack()
      await expect(at.page.getByRole('region', { name: 'Version history' })).toBeVisible()
      await expect(offer).toHaveCount(0)
      await at.page.goForward()
      await expect(at.page.getByRole('region', { name: 'Requirement statements' })).toBeVisible()
      expect(await at.dialogs()).toEqual(seen)
    },
  },
  {
    name: 'every earlier version that waits is listed, and a dismissed one is not; a blank note is no note',
    served: { current: 1, pending: [3, 4, 5], retired: [2] },
    run: async (at) => {
      await at.open(5, [3, 4])
      await at.dialog.getByRole('button', { name: 'Cancel' }).click()
      await at.open(4, [3])
      await at.note.fill(' \t\n\u00a0 ')
      await at.send.click()
      await expect(at.dialog).toHaveCount(0)
      await expect(at.confirm(5)).toBeEnabled()
      expect(at.posts).toEqual([at.sent(4, 1)])
      // Nothing earlier waits now: one confirm, with no dialog and no note.
      const seen = await at.dialogs()
      expect(seen).toHaveLength(2)
      await at.confirm(5).click()
      await expect(at.attention).toContainText('Nothing needs your attention')
      expect(at.posts).toEqual([at.sent(4, 1), at.sent(5, 4)])
      expect(await at.dialogs()).toEqual(seen)
      expect(at.served).toEqual({ current: 5, pending: [], retired: [2, 3] })
    },
  },
  {
    name: 'another person acts while the dialog is open: it closes, or the server refuses',
    served: { current: 1, pending: [2, 3] },
    run: async (at) => {
      await at.open(3, [2])
      await at.note.fill('Still here.')
      at.log.length = 0
      await at.refresh()
      expect(at.log).toEqual(['read'])
      await expect(at.note, 'a reload with the same versions keeps the note').toHaveValue('Still here.')
      at.served = { current: 1, pending: [2, 3, 4] }
      await at.refresh()
      await expect(at.dialog, 'an uploaded version changes the set').toHaveCount(0)
      expect(at.posts).toEqual([])
      await at.open(4, [2, 3])
      at.served = { ...at.served, archived: true }
      at.refusal = confirmConflicts.archived
      await at.send.click()
      await at.expectRefused(4, confirmConflicts.archived.shown)
      await expect(at.page.getByText('This requirement is archived.', { exact: true })).toBeAttached()
      await at.expectRefused(4, confirmConflicts.archived.shown)
      await at.dialog.getByRole('button', { name: 'Close' }).click()
      await expect(at.heading).toBeFocused()
      await expect(at.page.getByRole('button', { name: /^Confirm version/ })).toHaveCount(0)
      expect(at.posts).toEqual([at.sent(4, 1)])
    },
  },
]

test('requirements and planning render fetch failures instead of indefinite loading', async ({ page }) => {
  await initShell(page)
  await page.route('**/v1/**', async (route) => {
    const shell = shellResponse(route)
    if (shell) return await shell
    const path = new URL(route.request().url()).pathname
    if (path === '/v1/requirements')
      return route.fulfill({
        status: 500,
        body: 'Requirement service is unavailable.',
      })
    if (path === '/v1/planning-sessions')
      return route.fulfill({
        status: 500,
        body: 'Planning history is unavailable.',
      })
    return route.fulfill({ json: [] })
  })
  await page.goto('/w/demo/requirements')
  await expect(page.getByText('Requirement service is unavailable.')).toBeVisible()
  await page.goto('/w/demo/planning')
  await expect(page.getByText('Planning history is unavailable.')).toBeVisible()
  await expect(page.getByText('Restoring sessions…')).toHaveCount(0)
})

const zeroTime = '0001-01-01T00:00:00Z'
const overviewDeletedAt = '2026-08-03T14:25:00Z'

// overviewRow is one row of the overview list. It was created and updated on
// other days than it was deleted, so a page that shows the wrong time fails.
function overviewRow(id: string, name: string, version: number, deletedAt = zeroTime) {
  return {
    id,
    workspace: 'demo',
    name,
    current_version: version,
    deleted_at: deletedAt,
    created_at: '2026-07-01T08:05:00Z',
    updated_at: '2026-07-02T09:15:00Z',
    deleted: deletedAt !== zeroTime,
  }
}

const overviewSections = [
  '',
  'First section.',
  'Second section.',
  'Third section.',
  'Fourth section.',
  'Fifth section.',
]

function overviewVersions(id: string, count: number) {
  return Array.from({ length: count }, (_, index) => ({
    document_id: id,
    version: index + 1,
    filename: 'overview.md',
    content_type: 'text/markdown',
    content: `# Overview\n\nKeep this line.\n\n${overviewSections[index + 1]}`,
    supersedes_version: index || undefined,
    workspace: 'demo',
    created_by: 'user:usr_operator',
    created_at: '2026-07-02T09:15:00Z',
  }))
}

// readAgain asks for one list again, as a later read of the page does. The page
// has no timer for it, so the test names the moment.
async function readAgain(page: Page, list: 'reference-documents' | 'requirements') {
  await page.evaluate(
    (family) =>
      (window as unknown as { __conveyorQueryClient: QueryClient }).__conveyorQueryClient.invalidateQueries({
        queryKey: [family, 'demo'],
      }),
    list,
  )
}

test('reference documents upload safely, load history on demand, compare both sides, and confirm deletion', async ({
  page,
}) => {
  // One journey reads two full pages of overviews several times, and each step
  // waits for its own answer, so a loaded machine needs more than the default.
  test.setTimeout(90_000)
  await initShell(page)
  let rows = [overviewRow('ref-overview', 'Product overview', 3)]
  let requirements: (typeof requirement)[] = []
  let listFailure = ''
  let uploadAnswer: { status: number; body: string } | undefined
  let heldUpload: PromiseWithResolvers<void> | undefined
  const listReads: { query: string; authorization: string }[] = []
  const versionReads: { id: string; authorization: string }[] = []
  const uploads: string[] = []
  const deletes: string[] = []
  const newer = (id: string, deletedAt?: string) => {
    rows = rows.map((row) => (row.id === id ? overviewRow(id, row.name, row.current_version + 1, deletedAt) : row))
  }
  // Somebody uploaded one more version just before the delete, so the read that
  // reports the delete also reports a higher current version.
  const deleted = (id: string) => newer(id, overviewDeletedAt)
  await page.route('**/v1/**', async (route) => {
    const shell = shellResponse(route)
    if (shell) return await shell
    const url = new URL(route.request().url())
    const method = route.request().method()
    const authorization = route.request().headers().authorization ?? ''
    const [, id, versions] = /^\/v1\/reference-documents(?:\/([^/]+))?(\/versions)?$/.exec(url.pathname) ?? []
    if (url.pathname.startsWith('/v1/reference-documents')) expect(url.searchParams.get('workspace_id')).toBe('demo')
    if (url.pathname === '/v1/reference-documents' && method === 'GET') {
      listReads.push({ query: url.search, authorization })
      if (listFailure) return route.fulfill({ status: 500, body: listFailure })
      const offset = Number(url.searchParams.get('offset'))
      return route.fulfill({
        headers: { 'X-Conveyor-Total': String(rows.length) },
        json: rows.slice(offset, offset + Number(url.searchParams.get('limit'))),
      })
    }
    if (method === 'POST' && (url.pathname === '/v1/reference-documents' || versions)) {
      uploads.push(url.pathname)
      // The server refuses a body that is not a form, so the mock does too.
      const contentType = route.request().headers()['content-type'] ?? ''
      const boundary = /^multipart\/form-data; *boundary=(\S+)$/.exec(contentType)?.[1]
      const body = route.request().postData() ?? ''
      if (!boundary || !body.startsWith(`--${boundary}\r\n`) || !body.includes('name="file"'))
        return route.fulfill({ status: 400, body: `The upload is not form data: ${contentType}` })
      await heldUpload?.promise
      if (id && !uploadAnswer) newer(id)
      return route.fulfill(uploadAnswer ?? { status: 201, json: {} })
    }
    if (versions) {
      versionReads.push({ id, authorization })
      const count = rows.find((row) => row.id === id)?.current_version ?? 0
      return route.fulfill({ json: overviewVersions(id, count) })
    }
    if (id && method === 'DELETE') {
      deletes.push(id)
      deleted(id)
      if (id === 'ref-overview') {
        // The name is free again after the delete, so another overview takes it.
        // Enough rows stand before both that they arrive on the second page.
        const early = Array.from({ length: 200 }, (_, index) => {
          const number = String(index + 1).padStart(3, '0')
          return overviewRow(
            `ref-early-${number}`,
            `Early note ${number}`,
            1,
            index === 1 ? overviewDeletedAt : zeroTime,
          )
        })
        rows = [...early, ...rows, overviewRow('ref-namesake', 'Product overview', 3)]
      }
      return route.fulfill({ status: 204 })
    }
    if (url.pathname === '/v1/requirements') return route.fulfill({ json: requirements.map(summarizeRequirement) })
    if (url.pathname === '/v1/requirements/req-retries') return route.fulfill({ json: requirements[0] })
    if (url.pathname === '/v1/requirements/req-retries/versions')
      return route.fulfill({ json: requirements[0].pending_versions })
    return route.fulfill({ json: [] })
  })

  await page.goto('/w/demo/requirements')
  // AC-2.1: product overviews are their own group in the tree, and opening one
  // makes it the canvas — the version history it needs loads only then.
  const tree = page.getByRole('navigation', { name: 'Document tree' })
  const group = (name: string) =>
    tree.locator('section').filter({ has: page.getByRole('heading', { level: 2, name, exact: true }) })
  const live = group('Product overviews')
  const deletedGroup = group('Deleted overviews')
  const hint = tree.getByText('Add a product overview, personas, or a glossary.')
  const canvas = (id: string, version: number) => page.locator(`article[id="reference-${id}-v${version}"]`)
  const prose = (article: ReturnType<typeof canvas>, text: string) =>
    article.getByRole('paragraph').filter({ hasText: text })
  const fileActions = (article: ReturnType<typeof canvas>) =>
    article.locator('input[type=file]').or(article.getByRole('button', { name: 'Delete', includeHidden: true }))
  const heading = page.getByRole('heading', { level: 2, name: 'Product overview', exact: true })
  const picker = page.getByLabel('Read version')

  await expect(live.getByRole('button', { name: 'Product overview' })).toBeVisible()
  expect(listReads.length).toBeGreaterThan(0)
  expect(new Set(listReads.map((read) => read.query))).toEqual(
    new Set(['?include_deleted=true&workspace_id=demo&limit=200&offset=0']),
  )
  expect(new Set(listReads.map((read) => read.authorization))).toEqual(new Set(['']))
  await expect(hint).toHaveCount(0)
  await expect(deletedGroup).toHaveCount(0)
  expect(versionReads).toEqual([])

  const addInput = tree.locator('label').filter({ hasText: 'Add Markdown' }).locator('input[type=file]')
  await addInput.setInputFiles({ name: 'new.md', mimeType: 'application/octet-stream', buffer: Buffer.from('# New') })
  await expect.poll(() => uploads).toEqual(['/v1/reference-documents'])
  await expect(addInput).toBeEnabled()
  await expect(page.getByText('The upload is not form data')).toHaveCount(0)
  const uploadShots = process.env.CONVEYOR_VISUAL_CHECK_DIR
  if (uploadShots) {
    const size = page.viewportSize()
    await page.setViewportSize({ width: 1366, height: 900 })
    await page.screenshot({ path: `${uploadShots}/overview-uploaded-1366.png` })
    // A phone keeps the document tree in a drawer.
    await page.setViewportSize({ width: 375, height: 900 })
    await page.getByRole('button', { name: 'Documents' }).click()
    await waitForSheetSettled(page.getByRole('dialog', { name: 'Document tree' }))
    await page.screenshot({ path: `${uploadShots}/overview-uploaded-375.png` })
    await page.getByRole('button', { name: 'Close document list' }).click()
    if (size) await page.setViewportSize(size)
  }
  uploadAnswer = { status: 400, body: 'reference document content is not Markdown' }
  await expect(addInput).toBeEnabled()
  await addInput.setInputFiles({ name: 'bad.pdf', mimeType: 'application/pdf', buffer: Buffer.from('%PDF-1.7') })
  await expect(page.getByText('reference document content is not Markdown')).toBeVisible()
  uploadAnswer = undefined

  await live.getByRole('button', { name: 'Product overview' }).click()
  await expect.poll(() => versionReads.length).toBeGreaterThan(0)
  expect(new Set(versionReads.map((read) => read.id))).toEqual(new Set(['ref-overview']))
  expect(new Set(versionReads.map((read) => read.authorization))).toEqual(new Set(['']))
  await expect(heading).toBeVisible()
  await picker.selectOption('1')
  await expect(page.getByText('First section.')).toBeVisible()
  await picker.selectOption('3')
  // The open comparison shows the removed and the added text.
  const comparisonWith = (article: ReturnType<typeof canvas>, prior: number) =>
    article.locator('details').filter({ hasText: `Compared with v${prior}` })
  const openComparison = (article: ReturnType<typeof canvas>, prior: number) =>
    comparisonWith(article, prior).getByText(`Compared with v${prior}`).click()
  const expectComparison = async (article: ReturnType<typeof canvas>, prior: number) => {
    const texts = comparisonWith(article, prior).locator('span')
    await expect(texts.filter({ hasText: overviewSections[prior] })).toBeVisible()
    await expect(texts.filter({ hasText: overviewSections[prior + 1] })).toBeVisible()
  }
  // The version on screen stays chosen with its text and its comparison, and
  // the picker offers every version up to the newest.
  const expectChosen = async (id: string, version: number, newest: number) => {
    const article = canvas(id, version)
    await expect(picker.locator('option')).toHaveText(
      Array.from({ length: newest }, (_, index) => `v${newest - index} · overview.md`),
    )
    await expect(picker).toHaveValue(String(version))
    await expect(prose(article, overviewSections[version])).toBeVisible()
    await expectComparison(article, version - 1)
    await expect(fileActions(article)).toHaveCount(0)
  }
  await openComparison(canvas('ref-overview', 3), 2)
  await expectComparison(canvas('ref-overview', 3), 2)

  await picker.selectOption('2')
  await expect(fileActions(canvas('ref-overview', 2))).toHaveCount(2)
  const readsBeforeDelete = listReads.length
  let prompt = ''
  page.once('dialog', async (dialog) => {
    prompt = dialog.message()
    await dialog.accept()
  })
  await canvas('ref-overview', 2).getByRole('button', { name: 'Delete' }).click()
  await expect.poll(() => deletes).toEqual(['ref-overview'])
  expect(prompt).toBe('Delete Product overview? It will leave the active list. You can still read its saved versions.')
  await expect
    .poll(() => listReads.slice(readsBeforeDelete).map((read) => read.query))
    .toEqual([0, 200].map((offset) => `?include_deleted=true&workspace_id=demo&limit=200&offset=${offset}`))

  // The deleted overview moves to its own group with the time it was deleted.
  // The canvas, the chosen version, and the keyboard stay with it.
  const deletedTime = `Deleted ${await page.evaluate(
    (at) => new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'short' }).format(new Date(at)),
    overviewDeletedAt,
  )}`
  await expect(tree.getByRole('heading', { level: 2 })).toHaveText([
    'Product overviews',
    'Deleted overviews',
    'Requirements',
  ])
  await expect(deletedGroup.getByRole('button')).toHaveText([
    `Early note 002${deletedTime}`,
    `Product overview${deletedTime}`,
  ])
  const liveNames = await live.getByRole('button').allTextContents()
  expect(liveNames).toHaveLength(200)
  expect([liveNames[0], liveNames[1], liveNames[199]]).toEqual(['Early note 001', 'Early note 003', 'Product overview'])
  await expect(canvas('ref-overview', 2).getByText(deletedTime)).toBeVisible()
  await expect(heading).toBeFocused()
  await expectChosen('ref-overview', 2, 4)

  // The live overview with the same name keeps its actions, and a re-upload
  // there reaches that overview and opens the new version.
  await live.getByRole('button', { name: 'Product overview' }).click()
  const uploadTarget = canvas('ref-namesake', 3)
  const namesake = canvas('ref-namesake', 4)
  await expect(fileActions(uploadTarget)).toHaveCount(2)
  await expect(uploadTarget.getByText(deletedTime)).toHaveCount(0)
  await uploadTarget
    .locator('input[type=file]')
    .setInputFiles({ name: 'again.md', mimeType: 'text/markdown', buffer: Buffer.from('# Again') })
  await expect.poll(() => uploads.at(-1)).toBe('/v1/reference-documents/ref-namesake/versions')
  await expect(prose(namesake, 'Fourth section.')).toBeVisible()
  await expect(namesake.locator('input[type=file]')).toBeEnabled()

  await deletedGroup.getByRole('button', { name: 'Product overview' }).click()
  await expect(prose(canvas('ref-overview', 4), 'Fourth section.')).toBeVisible()
  await picker.selectOption('2')
  const reopened = canvas('ref-overview', 2)
  await expect(prose(reopened, 'Second section.')).toBeVisible()
  await openComparison(reopened, 1)
  await expectComparison(reopened, 1)
  await expect(reopened.getByText(deletedTime)).toBeVisible()
  await expect(fileActions(reopened)).toHaveCount(0)

  // When the list cannot be read after a delete, the page offers to read it
  // again. It offers no second delete.
  await live.getByRole('button', { name: 'Product overview' }).click()
  await openComparison(namesake, 3)
  listFailure = 'The overview list is unavailable.'
  page.once('dialog', (dialog) => dialog.accept())
  await namesake.getByRole('button', { name: 'Delete' }).click()
  await expect(namesake.getByRole('alert')).toContainText(`Could not load product overviews: ${listFailure}`)
  await expect(fileActions(namesake)).toHaveCount(2)
  for (const action of await fileActions(namesake).all()) await expect(action).toBeDisabled()
  listFailure = ''
  await namesake.getByRole('button', { name: 'Try again' }).click()
  await expect(namesake.getByText(deletedTime)).toBeVisible()
  await expect(namesake.getByRole('alert')).toHaveCount(0)
  await expect(heading).toBeFocused()
  await expectChosen('ref-namesake', 4, 5)
  expect(deletes).toEqual(['ref-overview', 'ref-namesake'])

  // The hint speaks about live overviews, so deleted ones do not hide it.
  await expect(live.getByRole('button').first()).toBeVisible()
  await expect(hint).toHaveCount(0)
  rows = rows.filter((row) => row.deleted)
  await readAgain(page, 'reference-documents')
  await expect(hint).toBeVisible()
  await expect(deletedGroup.getByRole('button')).toHaveCount(3)

  // A proposal written from a deleted overview names its source and opens the
  // exact version that it was written from.
  requirements = [
    {
      ...requirement,
      pending_versions: requirement.pending_versions.map((version) => ({
        ...version,
        derived_from: {
          document_id: 'ref-overview',
          version: 2,
          section_anchor: 'overview',
          target_id: 'req-retries',
        },
      })),
    },
  ]
  await readAgain(page, 'requirements')
  await tree.getByRole('button', { name: 'Retry behavior' }).click()
  const source = page.getByRole('link', { name: 'Product overview · version 2' })
  await expect(source).toBeVisible()
  await source.click()
  await expect(prose(reopened, 'Second section.')).toBeVisible()
  // A link without a version opens the current one, and a link to a version
  // that does not exist says so.
  await page.evaluate(() => {
    window.location.hash = 'reference-ref-overview-v9'
  })
  await expect(page.getByText('Version 9 is unavailable for this overview.')).toBeVisible()
  await expect(page.getByText('Keep this line.')).toHaveCount(0)
  await page.evaluate(() => {
    window.location.hash = 'reference-ref-overview-v0'
  })
  await expect(prose(canvas('ref-overview', 4), 'Fourth section.')).toBeVisible()

  // Somebody else deletes the open overview. The next read of the list takes
  // the actions away and leaves the chosen version open, whether the person
  // picked it or it opened by default. A refused re-upload reads the list too.
  // Focus moves only when the control that held it is gone.
  const refusal = { status: 404, body: 'resource not found: reference document' }
  for (const { id, version, focus, refused } of [
    { id: 'ref-remote-reading', version: 2, focus: 'picker', refused: false },
    { id: 'ref-remote-acting', version: 3, focus: 'Delete', refused: false },
    { id: 'ref-remote-refused', version: 2, focus: 'picker', refused: true },
  ]) {
    rows = [overviewRow(id, 'Remote notes', 3)]
    await readAgain(page, 'reference-documents')
    await live.getByRole('button', { name: 'Remote notes' }).click()
    await expect(prose(canvas(id, 3), 'Third section.')).toBeVisible()
    if (version !== 3) await picker.selectOption(String(version))
    const remote = canvas(id, version)
    await openComparison(remote, version - 1)
    await expect(fileActions(remote)).toHaveCount(2)
    const control = focus === 'picker' ? picker : remote.getByRole('button', { name: 'Delete' })
    await control.focus()
    await expect(control).toBeFocused()
    deleted(id)
    if (refused) {
      uploadAnswer = refusal
      await remote
        .locator('input[type=file]')
        .setInputFiles({ name: 'late.md', mimeType: 'text/markdown', buffer: Buffer.from('# Late') })
      await expect.poll(() => uploads.at(-1)).toBe(`/v1/reference-documents/${id}/versions`)
      await expect(remote.getByRole('alert')).toHaveText(refusal.body)
      uploadAnswer = undefined
    } else await readAgain(page, 'reference-documents')
    await expect(remote.getByText(deletedTime)).toBeVisible()
    await expectChosen(id, version, 4)
    await expect(
      focus === 'picker' ? picker : page.getByRole('heading', { level: 2, name: 'Remote notes', exact: true }),
    ).toBeFocused()
  }

  // The same delete arrives while a re-upload is under way and another overview
  // is open. The refusal shows beside its own overview only, and the page sends
  // nothing in its place.
  rows = [overviewRow('ref-held', 'Held notes', 2), overviewRow('ref-other', 'Other notes', 3)]
  await readAgain(page, 'reference-documents')
  await live.getByRole('button', { name: 'Held notes' }).click()
  const held = canvas('ref-held', 2)
  await expect(fileActions(held)).toHaveCount(2)
  heldUpload = Promise.withResolvers<void>()
  uploadAnswer = refusal
  const uploadsBefore = uploads.length
  await held
    .locator('input[type=file]')
    .setInputFiles({ name: 'late.md', mimeType: 'text/markdown', buffer: Buffer.from('# Late') })
  await expect.poll(() => uploads.slice(uploadsBefore)).toEqual(['/v1/reference-documents/ref-held/versions'])
  await live.getByRole('button', { name: 'Other notes' }).click()
  const other = canvas('ref-other', 1)
  // A link opens the version that it names on a live overview too.
  await page.evaluate(() => {
    window.location.hash = 'reference-ref-other-v1'
  })
  await expect(prose(other, 'First section.')).toBeVisible()
  await expect(other.locator('input[type=file]')).toBeDisabled()
  deleted('ref-held')
  heldUpload.resolve()
  await expect(deletedGroup.getByRole('button', { name: 'Held notes' })).toBeVisible()
  await expect(other.locator('input[type=file]')).toBeEnabled()
  await expect(fileActions(other)).toHaveCount(2)
  await expect(page.getByText(refusal.body)).toHaveCount(0)
  // Opening it again starts at its current version.
  await deletedGroup.getByRole('button', { name: 'Held notes' }).click()
  const heldDeleted = canvas('ref-held', 3)
  await expect(heldDeleted.getByRole('alert')).toHaveText(refusal.body)
  await expect(prose(heldDeleted, 'Third section.')).toBeVisible()
  await expect(fileActions(heldDeleted)).toHaveCount(0)
  expect(uploads.slice(uploadsBefore)).toEqual(['/v1/reference-documents/ref-held/versions'])
})
