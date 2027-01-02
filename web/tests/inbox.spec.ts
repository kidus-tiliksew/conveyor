import { type BrowserContext, expect, type Locator, type Page, type Request, type Route } from '@playwright/test'
import { fulfillBoardLanes, isBoardLanePath } from './helpers/board-lanes'
import { installBoundedDetail, test } from './helpers/bounded-detail'
import { callerIdentity } from './helpers/caller-identity'
import { expectNoNextActionOmissions } from './helpers/next-action-omissions'
import { parkedRecoverEffect, startOverEffect } from './helpers/next-action-stub'
import { noInsightDocuments } from './helpers/requirement-impact'
import { controlWorkspaceChanges } from './helpers/workspace-changes'
import { fixStatus, fixTask, report as reportFixture } from './reports-fixtures'
import { captureWidths } from './helpers/visual-check'

// The operator inbox (feature-operator-next-action NA-6; REQ-2) over stubbed
// GET /v1/next-actions, GET /v1/tasks/{id}/next-action and the retired
// pending-proposals projection that still owns the navigation count.

const proposedAt = '2026-10-10T10:00:00Z'
const soon = new Date(Date.now() + 3 * 3_600_000).toISOString()

function task(id: string, title: string, state = 'awaiting_spec_approval') {
  return {
    id,
    workspace: 'demo',
    source: 'cli',
    title,
    body: '',
    class: 'feature',
    level: 'L1',
    repo: 'conveyor',
    base_branch: 'main',
    branch: `conveyor/${id}`,
    state,
    created_at: proposedAt,
  }
}

function choice(id: string, label: string, path: string, allowed = true, method = 'POST') {
  return { id, label, effect: `${label} effect`, method, path, capability: 'operate_tasks', allowed }
}

interface Fixture {
  items: (Record<string, unknown> & { task?: { id: string }; proposal?: { id: string } })[]
  acts?: Record<string, unknown>[]
  actions: Record<string, Record<string, unknown>>
  activity?: Record<string, Record<string, unknown>>
  proposals?: Record<string, unknown>[]
  operatorDecisions?: number
  role?: string
  capabilities?: string[]
  // Document reads by path; a number answers with that status.
  documents?: Record<string, Record<string, unknown> | number>
  workspaces?: { id: string; name: string }[]
  // Served reports by ID, for GET /v1/feedback-reports/{id}; a number
  // answers with that status.
  reports?: Record<string, Record<string, unknown> | number>
}

interface Harness {
  fixture: Fixture
  posts: Request[]
  inboxRequests: string[]
  documentRequests: Request[]
  reportReads: string[]
  badgeReads: number
  // While set, Inbox reads wait for it. Each read answers from the fixture
  // as it is when the read is let through.
  holdInbox?: Promise<void>
  // The number of next Inbox reads that answer 500.
  failInbox?: number
  onPost?: (request: Request, path: string) => Record<string, unknown> | undefined
  // While set, acts and document reads wait for it before they answer.
  holdPosts?: Promise<void>
  holdDocuments?: Promise<void>
}

async function serve(page: Page, fixture: Fixture, onPost?: Harness['onPost']): Promise<Harness> {
  const harness: Harness = {
    fixture,
    posts: [],
    inboxRequests: [],
    documentRequests: [],
    reportReads: [],
    badgeReads: 0,
    onPost,
  }
  await page.addInitScript(() => localStorage.setItem('conveyor-workspace', 'demo'))
  await page.route('**/v1/**', async (route: Route) => {
    const request = route.request()
    const url = new URL(request.url())
    const path = url.pathname
    const f = harness.fixture
    if (path === '/v1/workspaces') return route.fulfill({ json: f.workspaces ?? [{ id: 'demo', name: 'Demo' }] })
    if (path === '/v1/me') {
      const identity = callerIdentity(
        { id: 'usr_operator', role: f.role ?? 'operator', capabilities: f.capabilities },
        route.request(),
      )
      return route.fulfill({ json: identity })
    }
    if (path === '/v1/workspace') return route.fulfill({ json: { workspace: 'demo', repos: ['conveyor'] } })
    if (path === '/v1/next-actions') {
      harness.inboxRequests.push(url.search)
      if (harness.holdInbox) await harness.holdInbox
      if (harness.failInbox) {
        harness.failInbox--
        return route.fulfill({ status: 500, json: { error: 'internal' } }).catch(() => {})
      }
      const band = url.searchParams.get('band')
      const items = band ? f.items.filter((item) => item.band === band) : f.items
      const offset = Number(url.searchParams.get('offset') ?? 0)
      const limit = Number(url.searchParams.get('limit') ?? items.length)
      return route.fulfill({
        json: { items: items.slice(offset, offset + limit), acts: f.acts ?? [] },
        headers: { 'X-Conveyor-Total': String(items.length) },
      })
    }
    if (path === '/v1/pending-proposals') {
      harness.badgeReads++
      const items = f.proposals ?? []
      const decisions = f.operatorDecisions ?? 0
      return route.fulfill({
        json: {
          items,
          attention: { task_count: 9, pending_proposal_count: items.length, operator_decisions: decisions, total: 99 },
        },
      })
    }
    const nextAction = path.match(/^\/v1\/tasks\/([^/]+)\/next-action$/)
    if (nextAction) return route.fulfill({ json: f.actions[decodeURIComponent(nextAction[1])] })
    const activity = path.match(/^\/v1\/tasks\/([^/]+)\/activity$/)
    if (activity) {
      const detail = f.activity?.[decodeURIComponent(activity[1])]
      return detail ? route.fulfill({ json: detail }) : route.fulfill({ status: 404, json: { error: 'not found' } })
    }
    if (path.endsWith('/events/stream')) return route.fulfill({ status: 204, body: '' })
    const reportRead = path.match(/^\/v1\/feedback-reports\/([^/]+)$/)
    if (reportRead && request.method() === 'GET') {
      const id = decodeURIComponent(reportRead[1])
      harness.reportReads.push(id)
      const served = f.reports?.[id]
      if (typeof served === 'number') return route.fulfill({ status: served, json: { error: 'unavailable' } })
      return served
        ? route.fulfill({ json: served })
        : route.fulfill({ status: 404, json: { error: 'report_not_found', message: 'The report was not found.' } })
    }
    if (request.method() === 'GET' && f.documents && path in f.documents) {
      harness.documentRequests.push(request)
      if (harness.holdDocuments) await harness.holdDocuments
      // Read at answer time, so a held read answers with the current fixture.
      const document = f.documents[path]
      if (typeof document === 'number')
        return route.fulfill({ status: document, json: { error: 'unavailable' } }).catch(() => {})
      return route.fulfill({ json: document }).catch(() => {})
    }
    // Nothing names a requirement, unless a fixture says so above.
    if (path.endsWith('/insights/documents')) return route.fulfill({ json: noInsightDocuments })
    if (request.method() !== 'GET') {
      harness.posts.push(request)
      if (harness.holdPosts) await harness.holdPosts
      const body = harness.onPost?.(request, path)
      // `abort` drops the connection: no answer arrives.
      if (body?.abort === true) return route.abort('failed').catch(() => {})
      // A numeric `status` refuses the act with the body's error.
      const status = typeof body?.status === 'number' ? body.status : 200
      return route.fulfill({ status, json: body ?? {} }).catch(() => {})
    }
    if (isBoardLanePath(path)) return fulfillBoardLanes(route)
    return route.fulfill({ json: [] })
  })
  return harness
}

// Decisions deliberately not alphabetical: the dependent-first item leads and
// the null-deadline item trails, as the server orders them.
function decisionsFixture(): Fixture {
  return {
    operatorDecisions: 3,
    items: [
      {
        band: 'decisions',
        task: {
          ...task('T-zeta', 'Zeta plan everyone waits on'),
          context: {
            requirements: [{ id: 'REQ-2', title: 'Reproducible builds', version: 3, archived: false }],
          },
        },
        next_action: {
          kind: 'plan_approval',
          label: 'Approve the plan',
          actor: 'operator',
          judgment: true,
          summary: 'The plan is ready.',
          deadline: soon,
        },
        pull_request: {
          url: 'https://github.com/acme/conveyor/pull/77',
          number: 77,
          repository: 'acme/conveyor',
        },
        serves: ['REQ-2', 'REQ-6'],
        recommendation: 'Approve: the plan covers every criterion.',
        deadline: soon,
      },
      {
        band: 'decisions',
        task: task('T-alpha', 'Alpha agent question', 'running'),
        next_action: {
          kind: 'agent_question',
          label: 'Answer the agent',
          actor: 'operator',
          judgment: true,
          summary: 'The agent stopped.',
          deadline: soon,
        },
      },
      {
        band: 'decisions',
        task: task('T-mid', 'Mid item without a deadline', 'reviewing'),
        next_action: {
          kind: 'review_bounce_limit',
          label: 'Decide after repeated review bounces',
          actor: 'operator',
          judgment: true,
          summary: 'Review bounced three times.',
          deadline: null,
        },
      },
      {
        band: 'blocked',
        task: task('T-wait', 'Waiting on zeta', 'queued'),
        next_action: { kind: 'blocked', label: 'Blocked', actor: 'dependency', judgment: false, summary: 'Blocked.' },
        blockers: [
          { task_id: 'T-zeta', title: 'Zeta plan everyone waits on', state: 'awaiting_spec_approval' },
          { task_id: 'T-done', title: 'Elsewhere dependency', state: 'running' },
        ],
      },
      // The automatic band, interleaved as the server orders it: an item that
      // waits for one act by a person (`actor=operator`, `judgment=false`)
      // carries `no_judgment_needed`; the factory's own work does not.
      // Neither group is alphabetical.
      {
        band: 'automatic',
        task: task('T-auto', 'Zulu redispatch after recovery ran out', 'stalled'),
        next_action: { kind: 'stalled', label: 'Stalled', actor: 'operator', judgment: false, summary: 'Will retry.' },
        no_judgment_needed: true,
      },
      {
        band: 'automatic',
        task: task('T-retry', 'Yankee retry after a lost lease', 'running'),
        next_action: {
          kind: 'stalled',
          label: 'Stalled',
          actor: 'factory',
          judgment: false,
          summary: 'The factory retries it.',
        },
      },
      {
        band: 'automatic',
        task: task('T-bravo', 'Bravo restart after the retry bound', 'stalled'),
        next_action: {
          kind: 'stalled',
          label: 'Stalled',
          actor: 'operator',
          judgment: false,
          summary: 'Restart it once.',
        },
        no_judgment_needed: true,
      },
      {
        band: 'automatic',
        task: task('T-kilo', 'Kilo recovery after a timeout', 'running'),
        next_action: {
          kind: 'stalled',
          label: 'Stalled',
          actor: 'factory',
          judgment: false,
          summary: 'The factory recovers it.',
        },
      },
    ],
    acts: [{ id: 1, task_id: 'T-old', kind: 'redispatch', at: proposedAt, automatic: true, summary: 'Redispatched' }],
    actions: {
      'T-zeta': {
        kind: 'plan_approval',
        label: 'Approve the plan',
        actor: 'operator',
        judgment: true,
        summary: 'The plan is ready.',
        question: 'Does this plan meet the requirement?',
        choices: [
          choice('approve', 'Approve plan', '/v1/tasks/T-zeta/spec/review'),
          choice('reject', 'Reject plan', '/v1/tasks/T-zeta/spec/review', false),
          choice('summon_dragon', 'Summon dragon', '/v1/tasks/T-zeta/dragon'),
        ],
        if_ignored: 'The task waits at the plan gate.',
        deadline: soon,
        details: { gate_kind: 'spec', order_ids: ['wo-zeta-1'] },
      },
      'T-alpha': {
        kind: 'agent_question',
        label: 'Answer the agent',
        actor: 'operator',
        judgment: true,
        summary: 'The agent stopped.',
        question: 'Which cache should it use?',
        choices: [choice('answer', 'Answer', '/v1/work-orders/wo-alpha/recover')],
        current_order: {
          id: 'wo-alpha',
          stage: 'implement',
          state: 'released',
          queue_deadline: null,
          execution_deadline: null,
          lease_expires_at: null,
        },
        deadline: soon,
        details: { checkpoint: 'authority_conflict' },
      },
      'T-mid': {
        kind: 'review_bounce_limit',
        label: 'Decide after repeated review bounces',
        actor: 'operator',
        judgment: true,
        summary: 'Review bounced three times.',
        choices: [],
        deadline: null,
        details: {},
      },
      'T-auto': {
        kind: 'stalled',
        label: 'Stalled',
        actor: 'operator',
        judgment: false,
        summary: 'Will retry.',
        choices: [choice('redispatch', 'Redispatch now', '/v1/tasks/T-auto/redispatch')],
        deadline: null,
        details: {},
      },
      'T-bravo': {
        kind: 'stalled',
        label: 'Stalled',
        actor: 'operator',
        judgment: false,
        summary: 'Restart it once.',
        choices: [choice('redispatch', 'Redispatch now', '/v1/tasks/T-bravo/redispatch')],
        deadline: null,
        details: {},
      },
    },
  }
}

// The review list, whose rows follow server order: the region is named after
// the bands it shows. The detail shows the selection.
const reviewRegion = (page: Page) => page.getByRole('region', { name: /^(Decisions and feedback|Decisions|Feedback)$/ })
const decisionRows = (page: Page) => reviewRegion(page).locator('[data-inbox-row]')
// The whole row item: the selection link plus the meta line beside it.
const rowItems = (page: Page) => reviewRegion(page).locator('[data-inbox-row-item]')
// Each band heading of the review list with its count, in the order shown.
const reviewHeadings = (page: Page) =>
  reviewRegion(page)
    .locator('[data-review-band]')
    .evaluateAll((bands) =>
      bands.map((band) => `${band.querySelector('h2')?.textContent} ${band.querySelectorAll('li').length}`),
    )
const decisionDetail = (page: Page) => page.locator('[data-inbox-detail] [data-inbox-item]')

// Selects the row whose text matches and waits for its detail view.
async function select(page: Page, text: string | RegExp) {
  await decisionRows(page).filter({ hasText: text }).click()
  await expect(decisionDetail(page)).toContainText(text)
  return decisionDetail(page)
}

test('bands render in server order with the decision detail the server states', async ({ page }, testInfo) => {
  const harness = await serve(page, decisionsFixture())
  await page.goto('/w/demo/inbox')

  await expect(decisionRows(page)).toHaveCount(3)
  await expect(decisionRows(page).locator('[data-row-title]')).toHaveText([
    'Zeta plan everyone waits on',
    'Alpha agent question',
    'Mid item without a deadline',
  ])
  // Rows have no choice buttons. The first item starts selected.
  await expect(decisionRows(page).getByRole('button')).toHaveCount(0)
  await expect(decisionRows(page).first()).toHaveAttribute('aria-current', 'true')
  await expect(rowItems(page).nth(1)).not.toContainText('No PR yet')
  // The row names the pull request by number; its tooltip carries the repository.
  await expect(rowItems(page).first().locator('[data-row-pull-request]')).toHaveText('PR #77')
  await expect(rowItems(page).first().locator('[data-row-pull-request]')).toHaveAttribute(
    'title',
    'acme/conveyor PR #77',
  )
  const bands = page.locator(
    'section[aria-label="Decisions and feedback"], section[aria-label="Blocked"], section[aria-label="Automatic"]',
  )
  await expect(bands).toHaveCount(3)
  expect(await bands.evaluateAll((nodes) => nodes.map((node) => node.getAttribute('aria-label')))).toEqual([
    'Decisions and feedback',
    'Blocked',
    'Automatic',
  ])
  // Without a report, no empty Feedback heading shows.
  expect(await reviewHeadings(page)).toEqual(['Decisions 3'])

  // The automatic band splits by the server's flag alone, each group in the
  // server's order: one-act items first, then the factory's own work with the
  // one log. The chip keeps the combined count, and decision urgency is
  // unchanged.
  const automatic = page.getByRole('region', { name: 'Automatic' })
  await expect(automatic.getByRole('heading')).toHaveText([
    'Each item waits for one act by a person',
    'Automatic work 2',
  ])
  const oneAct = automatic.locator('[data-automatic-group="one-act"]')
  const factory = automatic.locator('[data-automatic-group="factory"]')
  await expect(oneAct.locator('[data-inbox-item]')).toHaveText([/^Zulu redispatch/, /^Bravo restart/])
  await expect(factory.locator('[data-inbox-item]')).toHaveText([/^Yankee retry/, /^Kilo recovery/])
  await expect(automatic.locator('[data-acts-log]')).toHaveCount(1)
  await expect(factory.locator('[data-acts-log]')).toHaveCount(1)
  await expect(oneAct.getByRole('button', { name: 'Redispatch now' })).toHaveCount(2)
  for (const button of await oneAct.getByRole('button', { name: 'Redispatch now' }).all())
    await expect(button).toBeEnabled()
  await expect(factory.getByRole('button')).toHaveCount(0)
  await expect(page.locator('[data-band-chip="automatic"]')).toHaveText('Automatic4')
  await expect(page.locator('[data-inbox-summary]')).toHaveText('2 urgent')
  await expect(page.locator('[data-inbox-urgent]')).toBeVisible()

  const card = decisionDetail(page)
  await expect(card.getByText('Approve the plan', { exact: true })).toBeVisible()
  await expect(card.getByRole('link', { name: 'acme/conveyor PR #77' })).toHaveAttribute(
    'href',
    'https://github.com/acme/conveyor/pull/77',
  )
  // Served requirements are chips: the context title when the task carries
  // one, the bare ID otherwise.
  await expect(card.locator('[data-serves="REQ-2"]')).toHaveText('REQ-2Reproducible builds')
  await expect(card.locator('[data-serves="REQ-6"]')).toHaveText('REQ-6')
  // The recommendation is a callout, and the label a pill in its kind's tone.
  await expect(card.locator('[data-recommendation]')).toHaveText(
    'Agent recommendsApprove: the plan covers every criterion.',
  )
  await expect(card.locator('[data-decision-label]')).toHaveAttribute('data-kind-tone', 'gate')
  await expect(card.locator('[data-decision-label]')).not.toHaveClass(/attention/)
  // The deadline is the countdown chip in the head line. The detail prints no
  // actor, question, if-ignored sentence, or identifiers (AC-1.9, AC-2.8;
  // component-next-action invariant 41).
  await expect(card.locator('[data-due]')).toHaveText(/^due in /)
  await expect(card.locator('[data-due]')).toHaveAttribute('title', /\d/)
  await expect(card.locator('[data-context-heading]')).toHaveText('Plan')
  await expectNoNextActionOmissions(card, {
    actor: 'operator',
    sentences: ['Does this plan meet the requirement?', 'The task waits at the plan gate.'],
    identifiers: ['wo-zeta-1'],
  })

  // Disabled choices explain the missing permission or request support.
  await expect(card.getByRole('button', { name: 'Approve plan' })).toBeEnabled()
  await expect(card.getByRole('button', { name: 'Reject plan' })).toBeDisabled()
  await expect(card.getByText('Needs the operate tasks capability.')).toBeVisible()
  await expect(card.getByRole('button', { name: 'Summon dragon' })).toBeDisabled()
  await expect(card.getByText('This page cannot send this choice.')).toBeVisible()

  const alpha = await select(page, 'Alpha agent question')
  await expect(alpha.getByText('No PR yet')).toBeVisible()
  await expect(alpha.locator('[data-context-heading]')).toHaveText('Checkpoint')
  // The null-deadline item states none.
  const mid = await select(page, 'Mid item without a deadline')
  await expect(mid.locator('[data-context-heading]')).toHaveText('Latest review')
  await expect(mid.locator('[data-next-action-deadline]')).toHaveCount(0)

  // A parked decision prints the Recover and Start over effects under its
  // footer row before a click, and each button points at its effect. No title
  // carries a method or route: Close keeps only its effect (AC-1.9, AC-2.1;
  // component-next-action invariants 17, 41). With CONVEYOR_SCREENSHOT_DIR
  // set, the detail is captured at 375 px and at a desktop width.
  const parkedChoice = (id: string, label: string, effect: string, path: string, capability: string) => ({
    id,
    label,
    effect,
    method: 'POST',
    path: `/v1/tasks/T-parked/${path}`,
    capability,
    allowed: true,
  })
  const parkedAction = {
    kind: 'parked',
    label: 'Decide on a parked task',
    actor: 'operator',
    judgment: true,
    summary: 'This task is parked.',
    deadline: null,
  }
  harness.fixture.items.push({
    band: 'decisions',
    task: task('T-parked', 'Parked after triage', 'parked'),
    next_action: parkedAction,
  })
  harness.fixture.actions['T-parked'] = {
    ...parkedAction,
    question: 'Put it back, or close it?',
    if_ignored: 'It stays parked.',
    choices: [
      parkedChoice('recover', 'Recover', parkedRecoverEffect, 'redispatch', 'recover_work'),
      parkedChoice('close', 'Close', 'Closes the task.', 'close', 'operate_gates'),
      parkedChoice('start_over', 'Start over', startOverEffect, 'restart', 'operate_gates'),
    ],
    details: { reason_code: 'triage.park' },
  }
  harness.fixture.activity = {
    'T-parked': {
      task: task('T-parked', 'Parked after triage', 'parked'),
      // The bounded detail folds the park reason from this triage event.
      events: [
        {
          id: 1,
          task_id: 'T-parked',
          kind: 'triage.completed',
          actor_id: 'system',
          actor_role: 'system',
          payload: { route: 'parked', summary: 'The request names no repository to change.' },
          at: proposedAt,
        },
      ],
      jobs: [],
      work_orders: [],
      interventions: [],
    },
  }
  for (const width of [375, 1280]) {
    await page.setViewportSize({ width, height: 900 })
    await page.goto('/w/demo/inbox')
    const parked = await select(page, 'Parked after triage')
    await expect(parked.locator('[data-park-reason]')).toContainText('The request names no repository to change.')
    await expect(parked.locator('[data-choice-effect]')).toHaveText([
      `Recover: ${parkedRecoverEffect}`,
      `Start over: ${startOverEffect}`,
    ])
    await expect(parked.locator('[data-choice="recover"]')).toHaveAccessibleDescription(
      `Recover: ${parkedRecoverEffect}`,
    )
    await expect(parked.locator('[data-choice="start_over"]')).toHaveAccessibleDescription(
      `Start over: ${startOverEffect}`,
    )
    expect(
      await parked
        .locator('[data-choice]')
        .evaluateAll((buttons) => buttons.map((button) => button.getAttribute('title'))),
    ).toEqual([null, 'Closes the task.', null])
    await expectNoNextActionOmissions(parked, {
      actor: 'operator',
      sentences: ['Put it back, or close it?', 'It stays parked.'],
      identifiers: ['/v1/tasks/T-parked', 'POST', 'triage.park'],
    })
    if (process.env.CONVEYOR_SCREENSHOT_DIR) {
      const file = `inbox-parked-${width}.png`
      await testInfo.attach(file, {
        body: await page.screenshot({ path: `${process.env.CONVEYOR_SCREENSHOT_DIR}/${file}` }),
        contentType: 'image/png',
      })
    }
  }
})

test('a choice sends one request as stated, refetches the inbox and the badge, and the item leaves', async ({
  page,
  context,
}) => {
  const fixture = decisionsFixture()
  const harness = await serve(page, fixture, (_request, path) => {
    if (path === '/v1/tasks/T-zeta/spec/review') {
      fixture.items = fixture.items.filter((item) => item.task?.id !== 'T-zeta')
      fixture.operatorDecisions = 2
      fixture.actions['T-zeta'] = {
        kind: 'implementing',
        label: 'Implementing',
        actor: 'agent',
        judgment: false,
        summary: 'An agent is implementing the approved plan.',
        choices: [],
        deadline: null,
        details: {},
      }
    }
    return undefined
  })
  await page.goto('/w/demo/inbox')
  const inbox = page.getByRole('navigation', { name: 'Primary' }).getByRole('link', { name: /Inbox/ })
  await expect(inbox.getByText('3', { exact: true })).toBeVisible()
  const before = harness.inboxRequests.length

  await decisionDetail(page).getByRole('button', { name: 'Approve plan' }).dblclick()
  await expect(decisionRows(page)).toHaveCount(2)
  // The selection moves to the next item (AC-2.10).
  await expect(decisionDetail(page).locator('[data-detail-title]')).toHaveText('Alpha agent question')
  expect(harness.posts).toHaveLength(1)
  const [post] = harness.posts
  expect(post.method()).toBe('POST')
  expect(new URL(post.url()).pathname).toBe('/v1/tasks/T-zeta/spec/review')
  expect(post.headers()['x-conveyor-csrf']).toBe('1')
  await expect.poll(() => harness.inboxRequests.length).toBeGreaterThan(before)
  await expect(inbox.getByText('2', { exact: true })).toBeVisible()

  // The task detail's next-action card reads the same, now-changed state.
  fixture.activity = {
    'T-zeta': {
      task: task('T-zeta', 'Zeta plan everyone waits on', 'running'),
      events: [],
      jobs: [],
      work_orders: [],
      interventions: [],
    },
  }
  await page.goto('/w/demo/tasks/T-zeta')
  await expect(page.getByRole('region', { name: 'Next action' })).toContainText(
    'An agent is implementing the approved plan.',
  )

  // Reject posts to one route at every gate, and its reason code follows the
  // gate that the next action states (req-operator-next-action REQ-2).
  for (const row of [
    { gate: 'plan_revision', id: 'T-revision', reasonCode: 'plan-revision-rejected', note: 'Stop revision' },
    { gate: 'plan_approval', id: 'T-approval', reasonCode: 'rejected', note: 'Stop approval' },
    // A stopped verification summary offers only its own retry, which is sent
    // without typed input and carries one request ID in its body and header.
    { delivery: true as const, id: 'T-delivery' },
  ]) {
    if ('delivery' in row) {
      const retryPage = await context.newPage()
      try {
        await installBoundedDetail(retryPage)
        const title = 'Summary that did not reach the pull request'
        const path = `/v1/tasks/${row.id}/verification/deliveries/retry`
        const stop = {
          kind: 'forge_failure',
          label: 'Verification summary stopped',
          actor: 'operator',
          judgment: true,
          summary:
            'The verification summary did not reach the pull request. GitHub publication could not be verified. Conveyor started 1 extra round, and it failed too.',
          deadline: null,
          blocks: [],
        }
        const retryFixture = decisionsFixture()
        retryFixture.items[0] = { band: 'decisions', task: task(row.id, title, 'running'), next_action: stop }
        retryFixture.actions[row.id] = {
          ...stop,
          question: 'Retry the failed verification summaries?',
          choices: [
            {
              ...choice('retry_delivery', 'Retry summary', path),
              effect: 'Retries every failed verification summary of this task.',
              capability: 'recover_work',
            },
          ],
          if_ignored:
            'The summary stays off the pull request until a person retries it or new evidence replaces it. Nothing else waits for it.',
          details: {
            reason_code: 'verification_delivery_stopped',
            verification_delivery: {
              error_class: 'forge',
              error_message: 'GitHub publication could not be verified.',
              automatic_rounds: 1,
            },
          },
        }
        // Any write removes the item, so a wrong request fails on the checks below.
        const retryHarness = await serve(retryPage, retryFixture, () => {
          retryFixture.items = retryFixture.items.filter((item) => item.task?.id !== row.id)
          retryFixture.operatorDecisions = 2
          return { task_id: row.id, delivery_ids: ['delivery-1'] }
        })
        await retryPage.goto('/w/demo/inbox')
        const badge = retryPage.getByRole('navigation', { name: 'Primary' }).getByRole('link', { name: /Inbox/ })
        await expect(badge.getByText('3', { exact: true })).toBeVisible()
        await expect(decisionRows(retryPage)).toHaveCount(3)
        const detail = decisionDetail(retryPage)
        await expect(detail.locator('[data-detail-title]')).toHaveText(title)
        const retry = detail.getByRole('button', { name: 'Retry summary' })
        await expect(retry).toBeVisible()
        await expect(retry).toBeEnabled()
        const reads = retryHarness.inboxRequests.length

        // The Inbox is read again only after the act has ended, so every
        // request that the click sends is recorded by then.
        const readAgain = retryPage.waitForRequest((request) => new URL(request.url()).pathname === '/v1/next-actions')
        await retry.click()
        await readAgain
        expect(retryHarness.posts).toHaveLength(1)
        const [sent] = retryHarness.posts
        expect(sent.method()).toBe('POST')
        expect(new URL(sent.url()).pathname).toBe(path)
        expect(sent.headers()['x-conveyor-csrf']).toBe('1')
        expect(sent.postDataJSON()).toEqual({
          request_id: expect.stringMatching(/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/),
        })
        expect(sent.headers()['x-idempotency-key']).toBe(sent.postDataJSON().request_id)
        await expect.poll(() => retryHarness.inboxRequests.length).toBeGreaterThan(reads)
        await expect(badge.getByText('2', { exact: true })).toBeVisible()
        await expect(decisionRows(retryPage)).toHaveCount(2)
        await expect(decisionRows(retryPage).filter({ hasText: title })).toHaveCount(0)
        await expect(detail.locator('[data-detail-title]')).toHaveText('Alpha agent question')
        expect(retryHarness.posts).toHaveLength(1)
      } finally {
        await retryPage.close()
      }
      continue
    }
    const rejectPage = await context.newPage()
    try {
      await installBoundedDetail(rejectPage)
      const title = `Reject at ${row.gate}`
      const path = `/v1/tasks/${row.id}/review`
      const nextAction = {
        kind: row.gate,
        label: title,
        actor: 'operator',
        judgment: true,
        summary: 'The plan waits.',
        deadline: soon,
      }
      const rejectFixture = decisionsFixture()
      rejectFixture.items[0] = { band: 'decisions', task: task(row.id, title), next_action: nextAction, deadline: soon }
      rejectFixture.actions[row.id] = {
        ...nextAction,
        choices: [choice('reject', 'Reject', path)],
        details: { gate_kind: row.gate },
      }
      // Any write removes the item, so a wrong path fails on the path check below.
      const rejectHarness = await serve(rejectPage, rejectFixture, () => {
        rejectFixture.items = rejectFixture.items.filter((item) => item.task?.id !== row.id)
        rejectFixture.operatorDecisions = 2
        return undefined
      })
      await rejectPage.goto('/w/demo/inbox')
      const badge = rejectPage.getByRole('navigation', { name: 'Primary' }).getByRole('link', { name: /Inbox/ })
      await expect(badge.getByText('3', { exact: true })).toBeVisible()
      await expect(decisionRows(rejectPage)).toHaveCount(3)
      const detail = decisionDetail(rejectPage)
      await expect(detail.locator('[data-detail-title]')).toHaveText(title)
      const reads = rejectHarness.inboxRequests.length

      await detail.locator('[data-choice="reject"]').click()
      await detail.getByRole('textbox', { name: 'Rejection note' }).fill(`  ${row.note}  `)
      // The composer's own button repeats the choice's label.
      await detail.locator('button:not([data-choice])').getByText('Reject', { exact: true }).click()
      await expect(decisionRows(rejectPage)).toHaveCount(2)
      await expect(detail.locator('[data-detail-title]')).toHaveText('Alpha agent question')
      await expect(badge.getByText('2', { exact: true })).toBeVisible()
      expect(rejectHarness.inboxRequests.length).toBeGreaterThan(reads)

      expect(rejectHarness.posts).toHaveLength(1)
      const [sent] = rejectHarness.posts
      expect(sent.method()).toBe('POST')
      expect(new URL(sent.url()).pathname).toBe(path)
      expect(sent.postDataJSON()).toEqual({ action: 'reject', reason_code: row.reasonCode, comment: row.note })
    } finally {
      await rejectPage.close()
    }
  }
})

const longDecisionSummary =
  'All FunnelFlux repositories are registered in the demo workspace, each with its own verification kit, its own review seats, and a merge gate that the operator decides for every pull request.'
const longDecision = `${longDecisionSummary}\n\n1. Each repository names its own reviewers.\n2. No repository shares a merge gate.`

// Document proposals as the server states them (feature-operator-next-action
// NA-4, NA-5): the stored fields, a read-time age, and the label, question and
// if-ignored copy. `age` overrides the age: null omits it.
function proposalFixture(): Fixture {
  const copy: Record<string, { label: string; question: string }> = {
    requirement: { label: 'Requirement proposal', question: 'Confirm or dismiss this proposed version?' },
    system_design: { label: 'System Design proposal', question: 'Confirm or dismiss this proposed version?' },
    decision: { label: 'Decision proposal', question: 'Confirm or dismiss this proposed decision?' },
  }
  const proposal = (
    id: string,
    title: string,
    tier: string,
    version: number | undefined,
    originTask?: string,
    age: number | null = 3600,
  ) => ({
    band: 'decisions',
    kind: 'document_proposal',
    label: copy[tier]?.label ?? 'Document proposal',
    question: copy[tier]?.question ?? 'Confirm or dismiss the proposal?',
    if_ignored: 'The proposal stays pending.',
    proposal: {
      id,
      title,
      tier,
      ...(version == null ? {} : { version }),
      origin_type: originTask ? 'task' : 'operator',
      ...(originTask ? { origin_id: originTask } : {}),
      proposed_at: proposedAt,
      ...(age == null ? {} : { age_seconds: age }),
    },
  })
  return {
    operatorDecisions: 5,
    items: [
      {
        ...proposal('req-attention', 'Operator attention', 'requirement', 3, 'review-task'),
        sentence: 'Confirming a later one dismisses the earlier ones.',
      },
      // An older server sends no age: the card reads proposed_at instead.
      proposal('design-dashboard', 'Dashboard architecture', 'system_design', 4, 'other-task', null),
      // An unusable age falls back to proposed_at too.
      proposal('DEC-16', longDecision, 'decision', undefined, undefined, -5),
      proposal('req-other', 'Other requirement', 'requirement', 1, 'review-task'),
      // A tier this client does not know is listed read-only.
      proposal('charter-x', 'Unknown tier proposal', 'charter', 1, 'review-task'),
    ],
    actions: {},
  }
}

// The Inbox keeps deciding pending proposals of every tier, with a dialog
// before a version dismissal, and says nothing about a task waiting on one
// (req-260810-23b69f REQ-1, REQ-3, AC-4.3; req-operator-next-action AC-2.6).
test('every proposal tier still confirms and dismisses from the inbox without task wait copy', async ({
  page,
  context,
}, testInfo) => {
  // The held and failed reads below, and the dismissal rows at the end that
  // each open their own page over fresh mocked state, a few seconds each,
  // together need more than the default 30 seconds.
  test.setTimeout(240_000)
  const fixture = proposalFixture()
  fixture.documents = {
    '/v1/requirements/req-attention': versionView('requirement', 'req-attention', 2, 3),
    '/v1/requirements/req-other': versionView('requirement', 'req-other', null, 1),
    '/v1/system-designs/design-dashboard': versionView('system_design', 'design-dashboard', 3, 4),
    '/v1/decisions/DEC-16': {
      id: 'DEC-16',
      statement: longDecision,
      context: 'Each repository ships its own kit.',
      alternatives_rejected: 'One shared kit was rejected: repositories diverge.',
      status: 'proposed',
    },
  }
  const posted: string[] = []
  const harness = await serve(page, fixture, (request, path) => {
    posted.push(`${request.url().includes('dismiss') ? 'dismiss' : 'confirm'} ${path}`)
    const id = path.split('/')[3]
    fixture.items = fixture.items.filter((item) => item.proposal?.id !== id)
    return undefined
  })
  await page.goto('/w/demo/inbox')
  await expect(decisionRows(page)).toHaveCount(5)
  const footer = () => decisionDetail(page).locator('[data-decision-footer]')

  // A proposal's text shows only from a read that succeeded since the person
  // selected it. Text cached from an earlier selection never shows while the
  // read waits or after it fails, so nobody confirms a version from stale text.
  // Each row names the proposal's row, its read, its preview region, text that
  // only the first read served, and text that only the retried read serves.
  const retried = (served: Record<string, unknown>, from: string, to: string) =>
    JSON.parse(JSON.stringify(served).replaceAll(from, to)) as Record<string, unknown>
  for (const row of [
    {
      title: 'Operator attention',
      read: '/v1/requirements/req-attention',
      region: 'Proposed changes',
      first: 'Proposed rule text.',
      fresh: 'Retried rule text.',
    },
    {
      title: 'Dashboard architecture',
      read: '/v1/system-designs/design-dashboard',
      region: 'Proposed changes',
      first: 'Proposed rule text.',
      fresh: 'Retried rule text.',
    },
    {
      title: 'All FunnelFlux repositories',
      read: '/v1/decisions/DEC-16',
      region: 'Proposed decision',
      first: 'Each repository ships its own kit.',
      fresh: 'Retried context for every repository.',
    },
  ]) {
    const documents = fixture.documents!
    const served = documents[row.read] as Record<string, unknown>
    const preview = decisionDetail(page).getByRole('region', { name: row.region })
    await select(page, row.title)
    await expect(preview, row.title).toContainText(row.first)
    await expect(preview).toHaveAttribute('aria-busy', 'false')

    // Another selection, then back to the same proposal while its read waits.
    await select(page, 'Other requirement')
    let release = () => {}
    harness.holdDocuments = new Promise<void>((resolve) => {
      release = resolve
    })
    documents[row.read] = 503
    const reads = harness.documentRequests.length
    try {
      await decisionRows(page).filter({ hasText: row.title }).click()
      await expect
        .poll(() =>
          harness.documentRequests.slice(reads).some((request) => new URL(request.url()).pathname === row.read),
        )
        .toBe(true)
      await expect(preview, row.title).toHaveAttribute('aria-busy', 'true')
      await expect(preview).not.toContainText(row.first)
      await expect(preview.locator('[data-comparison-base]')).toHaveCount(0)
      await expect(preview.getByText('One shared kit was rejected')).toHaveCount(0)
    } finally {
      harness.holdDocuments = undefined
      release()
    }
    // The read fails, and the failure still shows none of the cached text.
    await expect(preview.getByRole('button', { name: 'Retry' }), row.title).toBeVisible()
    await expect(preview).toHaveAttribute('aria-busy', 'false')
    await expect(preview).not.toContainText(row.first)
    await expect(preview.locator('[data-comparison-base]')).toHaveCount(0)
    await expect(preview.getByText('One shared kit was rejected')).toHaveCount(0)

    // A retry that succeeds shows the new answer and none of the earlier one.
    documents[row.read] = retried(served, row.first, row.fresh)
    await preview.getByRole('button', { name: 'Retry' }).click()
    await expect(preview, row.title).toContainText(row.fresh)
    await expect(preview).not.toContainText(row.first)
    documents[row.read] = served
  }

  const requirement = await select(page, 'Operator attention')
  await expect(requirement.locator('[data-proposal-version]')).toHaveText('v3')
  await expect(requirement.locator('[data-proposal-age]')).toHaveText(/ago$/)
  await expect(requirement.getByRole('link', { name: 'Task' })).toHaveAttribute(
    'href',
    '/w/demo/tasks/review-task/full',
  )
  await expect(requirement.getByRole('link', { name: 'View changes →' })).toBeVisible()
  await expect(requirement.getByRole('region', { name: 'Proposed changes' })).toBeVisible()
  await expect(page.locator('body')).not.toContainText(/withheld|withholding|cannot be claimed|waiting on a/i)

  // Canceling a version dismissal sends nothing.
  await footer().getByRole('button', { name: 'Dismiss' }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog).toContainText('Operator attention')
  await expect(dialog).toContainText('Dismiss version 3?')
  await expect(dialog).toContainText('stay in version history, but it cannot be confirmed later')
  const before = harness.posts.length
  await dialog.getByRole('button', { name: 'Cancel' }).click()
  expect(harness.posts.length).toBe(before)
  // A requirement edit shows what it affects before its confirm is sent.
  await footer().getByRole('button', { name: 'Confirm' }).click()
  await expect(dialog.getByRole('region', { name: 'What this edit affects' })).toBeVisible()
  expect(harness.posts.length).toBe(before)
  await dialog.getByRole('button', { name: 'Confirm version 3' }).click()
  await expect(decisionRows(page)).toHaveCount(4)

  await select(page, 'Dashboard architecture')
  await footer().getByRole('button', { name: 'Confirm' }).click()
  await expect(decisionRows(page)).toHaveCount(3)

  // The row and the heading show the decision's summary without its rules, and
  // the body renders the whole statement once.
  const decision = await select(page, 'All FunnelFlux repositories')
  await expect(
    decisionRows(page).filter({ hasText: 'All FunnelFlux repositories' }).locator('[data-row-title]'),
  ).toHaveText(longDecisionSummary)
  await expect(decision.locator('[data-detail-title]')).toHaveText(longDecisionSummary)
  await expect(decision).toHaveAttribute('aria-label', longDecisionSummary)
  await expect(
    decision.getByRole('region', { name: 'Proposed decision' }).locator('ol').getByRole('listitem'),
  ).toHaveText(['Each repository names its own reviewers.', 'No repository shares a merge gate.'])
  await expect(decision.getByText('No repository shares a merge gate.')).toHaveCount(1)
  // The Playwright report carries both images for the reviewer.
  for (const [width, height] of [
    [375, 812],
    [1280, 900],
  ]) {
    await page.setViewportSize({ width, height })
    await testInfo.attach(`inbox-decision-summary-${width}.png`, {
      body: await page.screenshot({ animations: 'disabled' }),
      contentType: 'image/png',
    })
  }
  await expect(decision.getByRole('region', { name: 'Proposed decision' })).toContainText(
    'One shared kit was rejected: repositories diverge.',
  )
  await footer().getByRole('button', { name: 'Confirm' }).click()
  await expect(decisionRows(page)).toHaveCount(2)

  await select(page, 'Other requirement')
  await footer().getByRole('button', { name: 'Dismiss' }).click()
  await page
    .getByRole('dialog')
    .getByRole('button', { name: /Dismiss/ })
    .click()
  await expect(decisionRows(page)).toHaveCount(1)
  expect(posted).toEqual([
    'confirm /v1/requirements/req-attention/versions/3/confirm',
    'confirm /v1/system-designs/design-dashboard/versions/4/confirm',
    'confirm /v1/decisions/DEC-16/confirm',
    'dismiss /v1/requirements/req-other/versions/1/dismiss',
  ])

  for (const row of dismissalRows) await test.step(row.name, () => runDismissalRow(context, row))
})

// What the Inbox does when a person dismisses a proposal, one row per case.
// To add a case, add a row: `id` names the proposal it selects, `served` the
// document's versions, and `run` the steps. Each row starts on its own page
// with the proposal selected and its preview on screen, so every later read of
// the document belongs to the dialog.
const archiveWarning = 'Dismissing this version archives the document.'

const dismissalTargets = {
  'req-attention': {
    title: 'Operator attention',
    key: 'requirement:req-attention:3',
    version: 3,
    read: '/v1/requirements/req-attention',
    dismiss: '/v1/requirements/req-attention/versions/3/dismiss',
  },
  'req-other': {
    title: 'Other requirement',
    key: 'requirement:req-other:1',
    version: 1,
    read: '/v1/requirements/req-other',
    dismiss: '/v1/requirements/req-other/versions/1/dismiss',
  },
  'design-dashboard': {
    title: 'Dashboard architecture',
    key: 'system_design:design-dashboard:4',
    version: 4,
    read: '/v1/system-designs/design-dashboard',
    dismiss: '/v1/system-designs/design-dashboard/versions/4/dismiss',
  },
  'DEC-16': {
    title: longDecisionSummary,
    key: 'decision:DEC-16:0',
    version: 0,
    read: '/v1/decisions/DEC-16',
    dismiss: '/v1/decisions/DEC-16/dismiss',
  },
}
type DismissalTarget = keyof typeof dismissalTargets

interface DismissalRow {
  name: string
  id: DismissalTarget
  served?: { current: number | null; pending: number[] }
  run: (at: DismissalStage) => Promise<void>
}

// The dialog's states, each with every control checked by `expectState`.
type DismissalState =
  | { state: 'reading' }
  | { state: 'ready' | 'sending'; warning: boolean }
  | { state: 'failed'; message: string }
  | { state: 'refused'; warning: boolean; message: string }

let lateAnswers = 0

class DismissalStage {
  readonly dialog: Locator
  readonly footer: Locator
  // Held reads that a row leaves open end with its page.
  readonly held: (() => void)[] = []
  constructor(
    readonly page: Page,
    readonly harness: Harness,
    readonly stream: Awaited<ReturnType<typeof controlWorkspaceChanges>>,
    readonly id: DismissalTarget,
  ) {
    this.dialog = page.getByRole('dialog')
    this.footer = decisionDetail(page).locator('[data-decision-footer]')
  }

  // Serves other versions of the row's document from the next answer on.
  serve(current: number | null, ...pending: number[]) {
    this.harness.fixture.documents ??= {}
    this.harness.fixture.documents[dismissalTargets[this.id].read] = dismissalView(this.id, current, ...pending)
  }

  // Selects a proposal and waits for the text its preview reads.
  async show(id: DismissalTarget) {
    const detail = await select(this.page, dismissalTargets[id].title)
    if (id === 'DEC-16')
      await expect(detail.getByRole('region', { name: 'Proposed decision' })).toContainText('One shared kit')
    else await expect(detail.locator('[data-comparison-base]')).toContainText(`v${dismissalTargets[id].version}`)
  }

  async press(via: 'click' | 'd' = 'click') {
    if (via === 'd') await this.page.keyboard.press('d')
    else await this.footer.getByRole('button', { name: 'Dismiss' }).click()
  }

  // Opens the dialog and returns the one document read that it starts.
  async open(via: 'click' | 'd' = 'click') {
    const reads = this.harness.documentRequests.length
    const acts = this.sent()
    await this.press(via)
    await expect
      .poll(() => this.harness.documentRequests.length, 'opening the dialog reads the document')
      .toBe(reads + 1)
    expect(this.sent(), 'opening the dialog sends no dismissal').toEqual(acts)
    await this.expectTitle()
    const request = this.harness.documentRequests[reads]
    const url = new URL(request.url())
    expect(url.pathname + url.search).toBe(`${dismissalTargets[this.id].read}?workspace_id=demo`)
    return request
  }

  // Opens the dialog with its read held. Later reads answer at once.
  async openHeld() {
    let release = () => {}
    this.harness.holdDocuments = new Promise<void>((resolve) => {
      release = resolve
    })
    const request = await this.open()
    this.harness.holdDocuments = undefined
    this.held.push(release)
    return { request, release }
  }

  // Opens the dialog with a read that the server refuses once.
  async openFailing(message: string) {
    const refused: Request[] = []
    await this.page.route(
      `**${dismissalTargets[this.id].read}?workspace_id=demo`,
      (route) => {
        refused.push(route.request())
        return route.fulfill({ status: 503, json: { error: 'unavailable', message } })
      },
      { times: 1 },
    )
    await this.press()
    await this.expectTitle()
    await expect.poll(() => refused.length).toBe(1)
  }

  // Releases a held read with these versions and waits until the page has
  // parsed the answer and drawn a frame. The answer names itself, so the
  // marker proves that this read arrived, not another one.
  async answerLate(held: { request: Request; release: () => void }, current: number | null, ...pending: number[]) {
    const marker = `Late answer ${++lateAnswers} arrived.`
    this.serve(current, ...pending)
    const path = dismissalTargets[this.id].read
    const late = { ...(this.harness.fixture.documents?.[path] as Record<string, unknown>), late_marker: marker }
    this.harness.fixture.documents = { ...this.harness.fixture.documents, [path]: late }
    held.release()
    await expect(this.page.locator('output[data-late-answer]')).toHaveText(marker)
    await expect(this.page.locator('output[data-late-answer]')).toBeVisible()
    expect(await (await held.request.response())?.json()).toEqual(late)
  }

  async expectTitle() {
    const { version, title } = dismissalTargets[this.id]
    await expect(this.dialog).toHaveAccessibleName(`Dismiss version ${version} of ${title}`)
    await expect(this.dialog).toContainText(`Dismiss version ${version}?`)
    await expect(this.dialog).toContainText('stay in version history, but it cannot be confirmed later')
  }

  get cancel() {
    return this.dialog.getByRole('button', { name: 'Cancel' })
  }
  get dismiss() {
    return this.dialog.getByRole('button', { name: /^Dismiss/ })
  }
  get note() {
    return this.dialog.getByRole('textbox', { name: 'Why are you dismissing this?' })
  }

  async expectState(expected: DismissalState) {
    await this.expectTitle()
    // The state shows first, so the absences below are read in that state.
    const { state } = expected
    const message = 'message' in expected ? expected.message : undefined
    if (message) await expect(this.dialog.locator('p.text-failure')).toHaveText(message)
    if (state === 'sending') {
      await expect(this.cancel).toBeDisabled()
      await expect(this.note).toBeDisabled()
    } else {
      await expect(this.cancel).toBeEnabled()
      await expect(this.note).toBeEditable()
    }
    if (state === 'ready' || state === 'refused') await expect(this.dismiss).toBeEnabled()
    else await expect(this.dismiss).toBeDisabled()
    await expect(this.dismiss).toHaveText(
      state === 'sending' ? 'Dismissing…' : `Dismiss version ${dismissalTargets[this.id].version}`,
    )
    await expect(this.dialog.getByText(archiveWarning, { exact: true }), 'the archive warning').toHaveCount(
      'warning' in expected && expected.warning ? 1 : 0,
    )
    if (!message) await expect(this.dialog.locator('p.text-failure')).toHaveCount(0)
  }

  // Close is the backdrop: a click outside the dialog's panel.
  async leave(way: (typeof dismissalWays)[number]) {
    if (way === 'Cancel') await this.cancel.click()
    else if (way === 'Close') await this.page.mouse.click(4, 4)
    else await this.page.keyboard.press('Escape')
  }

  async expectClosed(after = 'the act') {
    await expect(this.dialog, `no dialog after ${after}`).toHaveCount(0)
    await expect(this.page.getByText(archiveWarning)).toHaveCount(0)
  }

  sent() {
    return this.harness.posts.map((request) => `${request.method()} ${new URL(request.url()).pathname}`)
  }

  // The row's own dismissal is the only act the page ever sent. It ends every
  // row, so an earlier empty list is known to come from a recorder that works.
  async dismissAndExpectOnly(note = '') {
    await this.dismiss.click()
    await this.expectLeft()
    expect(this.sent()).toEqual([`POST ${dismissalTargets[this.id].dismiss}`])
    expect(this.harness.posts[0].postDataJSON()).toEqual(note ? { note } : null)
  }

  get confirm() {
    return this.footer.getByRole('button', { name: 'Confirm', exact: true })
  }
  get send() {
    return this.dialog.getByRole('button', { name: /^Confirm/ })
  }
  get confirmNote() {
    return this.dialog.getByRole('textbox', { name: 'Why are you dismissing earlier versions?' })
  }

  // Presses Confirm and returns the one document read that it starts.
  async check(via: 'click' | 'c' = 'click') {
    const reads = this.harness.documentRequests.length
    const acts = this.sent()
    // The answer to this read opens a dialog that reads the document again.
    // The read stays held until it is counted, so those later reads cannot
    // reach the count first on a slow runner. A caller that holds the read
    // itself keeps its own hold.
    const heldByCaller = this.harness.holdDocuments !== undefined
    let release = () => {}
    if (!heldByCaller)
      this.harness.holdDocuments = new Promise<void>((resolve) => {
        release = resolve
      })
    try {
      if (via === 'c') await this.page.keyboard.press('c')
      else await this.confirm.click()
      await expect.poll(() => this.harness.documentRequests.length, 'Confirm reads the document').toBe(reads + 1)
    } finally {
      if (!heldByCaller) {
        this.harness.holdDocuments = undefined
        release()
      }
    }
    expect(this.sent().slice(0, acts.length)).toEqual(acts)
    const request = this.harness.documentRequests[reads]
    const url = new URL(request.url())
    expect(url.pathname + url.search).toBe(`${dismissalTargets[this.id].read}?workspace_id=demo`)
    return request
  }

  // Presses Confirm with its read held. Later reads answer at once.
  async checkHeld(via: 'click' | 'c' = 'click') {
    let release = () => {}
    this.harness.holdDocuments = new Promise<void>((resolve) => {
      release = resolve
    })
    const request = await this.check(via)
    this.harness.holdDocuments = undefined
    this.held.push(release)
    return { request, release }
  }

  // While the read runs or after it failed, the footer has Cancel alone.
  async expectChecking(message?: string) {
    if (message) await expect(this.footer.getByRole('alert')).toHaveText(message)
    else await expect(this.footer.getByRole('status')).toHaveText('Checking versions…')
    await expect(this.footer.getByRole('button')).toHaveText(['Cancel'])
    await expect(this.dialog).toHaveCount(0)
  }

  // The confirm dialog and all it says, with nothing sent yet.
  async expectWarning(lower: number[], acts: string[] = []) {
    const { version, title } = dismissalTargets[this.id]
    await expect(this.dialog, 'a dialog asks before anything is sent').toHaveAccessibleName(
      `Confirm version ${version} of ${title}`,
    )
    await expect(this.dialog.getByRole('heading', { name: `Confirm version ${version}?` })).toBeVisible()
    await expect(this.dialog.getByText(title, { exact: true })).toBeVisible()
    await expect(this.dialog.getByRole('listitem')).toHaveText(lower.map((dismissed) => `Version ${dismissed}`))
    await expect(
      this.dialog.getByText('These versions will stay in history. You can never confirm them.', { exact: true }),
    ).toBeVisible()
    await expect(this.confirmNote).toHaveValue('')
    await expect(this.send).toBeEnabled()
    expect(this.sent(), 'the dialog opens before anything is sent').toEqual(acts)
  }

  // The dialog after a refusal: the reason, and Close as the only control.
  async expectConfirmRefused(message: string) {
    await expect(this.dialog.getByRole('alert')).toHaveText(message)
    await expect(this.dialog.getByRole('alert')).toBeFocused()
    await expect(this.dialog.getByRole('heading')).toHaveText(
      `Version ${dismissalTargets[this.id].version} was not confirmed`,
    )
    await expect(this.dialog.getByRole('listitem')).toHaveCount(0)
    await expect(this.dialog.getByRole('textbox')).toHaveCount(0)
    await expect(this.dialog.getByRole('button')).toHaveText(['Close'])
  }

  // Every act the page sent, against the confirms it should have sent.
  expectConfirms(...expected: { ifMatch: number; note?: string }[]) {
    const { read, version } = dismissalTargets[this.id]
    expect(
      this.harness.posts.map((request) => ({
        address: request.url().slice(new URL(request.url()).origin.length),
        ifMatch: request.headers()['if-match'],
        proof: Boolean(request.headers()['x-conveyor-csrf']),
        body: request.postDataJSON(),
      })),
    ).toEqual(
      expected.map(({ ifMatch, note }) => ({
        address: `${read}/versions/${version}/confirm?workspace_id=demo`,
        ifMatch: `"${ifMatch}"`,
        proof: true,
        body: note === undefined ? null : { note },
      })),
    )
  }

  // Every dialog that entered the page, also one that left at once.
  dialogs() {
    return this.page.evaluate(() => (window as unknown as { seenDialogs: string[] }).seenDialogs)
  }

  async expectLeft() {
    await expect(this.page.locator(`[data-inbox-row="${dismissalTargets[this.id].key}"]`)).toHaveCount(0)
    await this.expectClosed()
  }
}

function dismissalView(id: DismissalTarget, current: number | null, ...pending: number[]) {
  return versionView(id === 'design-dashboard' ? 'system_design' : 'requirement', id, current, ...pending)
}

async function runDismissalRow(context: BrowserContext, row: DismissalRow) {
  const page = await context.newPage()
  let held: DismissalStage['held'] = []
  try {
    await installBoundedDetail(page)
    const stream = await controlWorkspaceChanges(page)
    // Shows a marker one frame after the page parsed an answer that names
    // itself. The page has then acted on the answer, if it acts at all.
    await page.addInitScript(() => {
      const seen: string[] = []
      Object.assign(window, { seenDialogs: seen })
      new MutationObserver((records) => {
        for (const node of records.flatMap((record) => [...record.addedNodes])) {
          if (!(node instanceof Element)) continue
          const dialog = node.matches('[role="dialog"]') ? node : node.querySelector('[role="dialog"]')
          if (dialog) seen.push(dialog.getAttribute('aria-label') ?? '')
        }
      }).observe(document, { childList: true, subtree: true })
      const parse = Response.prototype.json
      Response.prototype.json = async function (this: Response) {
        const body = await parse.call(this)
        const marker = (body as { late_marker?: unknown } | null)?.late_marker
        if (typeof marker === 'string')
          requestAnimationFrame(() => {
            document.querySelector('output[data-late-answer]')?.remove()
            const output = document.createElement('output')
            output.dataset.lateAnswer = ''
            output.textContent = marker
            output.style.cssText = 'position:fixed;bottom:0;left:0;z-index:99;pointer-events:none'
            document.body.append(output)
          })
        return body
      }
    })
    const fixture = proposalFixture()
    fixture.documents = {
      '/v1/requirements/req-attention': versionView('requirement', 'req-attention', 2, 3),
      '/v1/requirements/req-other': dismissalView('req-other', null, 1),
      '/v1/system-designs/design-dashboard': dismissalView('design-dashboard', 3, 4),
      '/v1/decisions/DEC-16': {
        id: 'DEC-16',
        statement: longDecision,
        context: 'Each repository ships its own kit.',
        alternatives_rejected: 'One shared kit was rejected: repositories diverge.',
        status: 'proposed',
      },
    }
    fixture.workspaces = [
      { id: 'demo', name: 'Demo' },
      { id: 'other', name: 'Other' },
    ]
    const harness = await serve(page, fixture, (_request, path) => {
      const id = path.split('/')[3]
      fixture.items = fixture.items.filter((item) => item.proposal?.id !== id)
      return undefined
    })
    const stage = new DismissalStage(page, harness, stream, row.id)
    held = stage.held
    if (row.served) stage.serve(row.served.current, ...row.served.pending)
    await page.goto('/w/demo/inbox')
    await stage.show(row.id)
    await row.run(stage)
  } finally {
    await page.close()
    for (const release of held) release()
  }
}

const dismissalWays = ['Cancel', 'Close', 'Escape'] as const
const dismissalRefusal = { status: 409, error: 'conflict', message: 'Version 1 is no longer pending.' }

const dismissalRows: DismissalRow[] = [
  {
    name: 'a requirement whose only version is pending: the warning, the note and one request',
    id: 'req-other',
    run: async (at) => {
      for (const way of dismissalWays) {
        await at.open()
        await at.expectState({ state: 'ready', warning: true })
        await at.leave(way)
        await at.expectClosed(way)
      }
      await at.open()
      await at.expectState({ state: 'ready', warning: true })
      const dir = process.env.CONVEYOR_SCREENSHOT_DIR
      if (dir)
        for (const [width, height] of [
          [375, 812],
          [1280, 900],
        ]) {
          await at.page.setViewportSize({ width, height })
          await at.page.screenshot({ path: `${dir}/inbox-dismiss-archives-${width}.png`, animations: 'disabled' })
        }
      expect(at.sent()).toEqual([])
      await at.note.fill('  No longer needed.  ')
      await at.dismissAndExpectOnly('No longer needed.')
    },
  },
  {
    name: 'a System Design whose only version is pending: the warning',
    id: 'design-dashboard',
    served: { current: null, pending: [4] },
    run: async (at) => {
      await at.open()
      await at.expectState({ state: 'ready', warning: true })
      await at.dismissAndExpectOnly()
    },
  },
  {
    name: 'a System Design with a confirmed version: no warning',
    id: 'design-dashboard',
    served: { current: 3, pending: [4] },
    run: async (at) => {
      for (const way of dismissalWays) {
        await at.open()
        await at.expectState({ state: 'ready', warning: false })
        await at.leave(way)
        await at.expectClosed(way)
      }
      await at.open()
      await at.expectState({ state: 'ready', warning: false })
      await at.dismissAndExpectOnly()
    },
  },
  {
    name: 'two pending versions and none confirmed: no warning',
    id: 'req-other',
    served: { current: null, pending: [1, 2] },
    run: async (at) => {
      await at.open()
      await at.expectState({ state: 'ready', warning: false })
      await at.dismissAndExpectOnly()
    },
  },
  {
    name: 'each opening reads the document again, by button and by key',
    id: 'req-other',
    run: async (at) => {
      // The preview read one pending version. The dialog reads two.
      at.serve(null, 1, 2)
      await at.open('d')
      await at.expectState({ state: 'ready', warning: false })
      await at.leave('Cancel')
      await at.expectClosed()
      at.serve(null, 1)
      await at.open('d')
      await at.expectState({ state: 'ready', warning: true })
      await at.leave('Cancel')
      await at.expectClosed()
      at.serve(null, 1, 2)
      await at.open()
      await at.expectState({ state: 'ready', warning: false })
      expect(at.sent()).toEqual([])
      await at.dismissAndExpectOnly()
    },
  },
  {
    name: 'a read that runs: only Dismiss waits for it',
    id: 'req-other',
    run: async (at) => {
      for (const way of dismissalWays) {
        await at.openHeld()
        await at.expectState({ state: 'reading' })
        await at.leave(way)
        await at.expectClosed(way)
      }
      const held = await at.openHeld()
      await at.expectState({ state: 'reading' })
      // The note written during the read stays when the answer arrives.
      await at.note.fill('Written early.')
      expect(at.sent()).toEqual([])
      held.release()
      await at.expectState({ state: 'ready', warning: true })
      await at.dismissAndExpectOnly('Written early.')
    },
  },
  {
    name: 'a failed read: its error, no Dismiss, and a new read on the next opening',
    id: 'req-other',
    run: async (at) => {
      const failed = {
        state: 'failed',
        message: 'The document store is busy. Cancel and open Dismiss again.',
      } as const
      for (const way of dismissalWays) {
        await at.openFailing('The document store is busy')
        await at.expectState(failed)
        await at.leave(way)
        await at.expectClosed(way)
      }
      expect(at.sent()).toEqual([])
      await at.open()
      await at.expectState({ state: 'ready', warning: true })
      await at.dismissAndExpectOnly()
    },
  },
  {
    name: 'a dismissal that is sent, refused, and sent again by the person',
    id: 'req-other',
    run: async (at) => {
      const path = `POST ${dismissalTargets['req-other'].dismiss}`
      const accept = at.harness.onPost
      at.harness.onPost = () => dismissalRefusal
      const refused = { state: 'refused', warning: true, message: dismissalRefusal.message } as const
      for (const [index, way] of dismissalWays.entries()) {
        let release = () => {}
        at.harness.holdPosts = new Promise<void>((resolve) => {
          release = resolve
        })
        await at.open()
        await at.expectState({ state: 'ready', warning: true })
        await at.note.fill('Out of date.')
        await at.dismiss.click()
        await expect.poll(() => at.sent()).toHaveLength(index + 1)
        await at.expectState({ state: 'sending', warning: true })
        await at.leave('Escape')
        await at.leave('Close')
        await at.expectState({ state: 'sending', warning: true })
        release()
        await at.expectState(refused)
        await expect(at.note).toHaveValue('Out of date.')
        // Nothing sent the refused dismissal again.
        expect(at.sent()).toEqual(Array(index + 1).fill(path))
        await at.leave(way)
        await at.expectClosed(way)
      }
      at.harness.holdPosts = undefined
      await at.open()
      await at.expectState({ state: 'ready', warning: true })
      await at.note.fill('Out of date.')
      await at.dismiss.click()
      await at.expectState(refused)
      expect(at.sent()).toEqual(Array(4).fill(path))
      at.harness.onPost = accept
      await at.dismiss.click()
      await at.expectLeft()
      expect(at.sent()).toEqual(Array(5).fill(path))
      for (const request of at.harness.posts) expect(request.postDataJSON()).toEqual({ note: 'Out of date.' })
    },
  },
  {
    name: 'a late answer after Cancel',
    id: 'req-other',
    run: async (at) => {
      const held = await at.openHeld()
      await at.expectState({ state: 'reading' })
      await at.leave('Cancel')
      await at.expectClosed()
      await at.answerLate(held, null, 1)
      await at.expectClosed()
      await expect(decisionDetail(at.page).locator('[data-detail-title]')).toHaveText('Other requirement')
      expect(at.sent()).toEqual([])
      await at.open()
      await at.expectState({ state: 'ready', warning: true })
      await at.dismissAndExpectOnly()
    },
  },
  // The late answer is the opposite of the answer on screen, in both
  // directions: it neither adds a warning nor hides one.
  ...[false, true].map(
    (warning): DismissalRow => ({
      name: `a late answer after a new opening that ${warning ? 'warns' : 'does not warn'}`,
      id: 'req-other',
      run: async (at) => {
        const [shown, late] = warning ? [[1], [1, 2]] : [[1, 2], [1]]
        const held = await at.openHeld()
        await at.expectState({ state: 'reading' })
        await at.leave('Cancel')
        await at.expectClosed()
        at.serve(null, ...shown)
        await at.open()
        await at.expectState({ state: 'ready', warning })
        await at.answerLate(held, null, ...late)
        await at.expectState({ state: 'ready', warning })
        expect(at.sent()).toEqual([])
        await at.dismissAndExpectOnly()
      },
    }),
  ),
  {
    name: 'a late answer after Cancel and another selection',
    id: 'req-other',
    run: async (at) => {
      const held = await at.openHeld()
      await at.expectState({ state: 'reading' })
      await at.leave('Cancel')
      await at.expectClosed()
      await at.show('design-dashboard')
      await at.answerLate(held, null, 1)
      await expectDismissalSelection(at.page, 'design-dashboard')
      await at.expectClosed()
      expect(at.sent()).toEqual([])
      // The selected item still acts, and only it.
      await at.press()
      await expect(at.dialog).toContainText('Dashboard architecture')
      await expect(at.dismiss).toBeEnabled()
      await at.dismiss.click()
      await expect(decisionRows(at.page)).toHaveCount(4)
      expect(at.sent()).toEqual([`POST ${dismissalTargets['design-dashboard'].dismiss}`])
    },
  },
  {
    name: 'a late answer after the item left with its dialog open',
    id: 'req-other',
    run: async (at) => {
      const held = await at.openHeld()
      await at.expectState({ state: 'reading' })
      const { fixture } = at.harness
      fixture.items = fixture.items.filter((item) => item.proposal?.id !== 'req-other')
      await at.stream.ready()
      await at.stream.activity()
      await expect(decisionRows(at.page)).toHaveCount(4)
      await expect(decisionDetail(at.page).locator('[data-detail-title]')).toHaveText('Operator attention')
      await at.expectClosed()
      await at.answerLate(held, null, 1)
      await expect(decisionDetail(at.page).locator('[data-detail-title]')).toHaveText('Operator attention')
      await expect(decisionRows(at.page).first()).toHaveAttribute('aria-current', /.+/)
      await at.expectClosed()
      expect(at.sent()).toEqual([])
      await at.show('design-dashboard')
      await expectDismissalSelection(at.page, 'design-dashboard')
      await at.press()
      await expect(at.dismiss).toBeEnabled()
      await at.dismiss.click()
      await expect(decisionRows(at.page)).toHaveCount(3)
      expect(at.sent()).toEqual([`POST ${dismissalTargets['design-dashboard'].dismiss}`])
    },
  },
  // A decision has no version to archive: Dismiss sends at once.
  ...(['click', 'd'] as const).map(
    (via): DismissalRow => ({
      name: `a decision dismissed by ${via === 'd' ? 'key' : 'button'}: sent at once, with no dialog`,
      id: 'DEC-16',
      run: async (at) => {
        let release = () => {}
        at.harness.holdPosts = new Promise<void>((resolve) => {
          release = resolve
        })
        const reads = at.harness.documentRequests.length
        await at.press(via)
        await expect.poll(() => at.sent()).toEqual([`POST ${dismissalTargets['DEC-16'].dismiss}`])
        await expect(at.footer.getByRole('button', { name: 'Dismissing…' })).toBeDisabled()
        await at.expectClosed()
        expect(at.harness.documentRequests).toHaveLength(reads)
        release()
        await expect(decisionRows(at.page)).toHaveCount(4)
        await at.expectClosed()
        expect(at.sent()).toHaveLength(1)
      },
    }),
  ),
  // The confirm cases. Those that start from one state share one page, and the
  // confirm that the server accepts ends it.
  {
    name: 'a confirm that dismisses an earlier version: its own read, leaving, late answers, and the note',
    id: 'design-dashboard',
    served: { current: 1, pending: [2, 3, 4] },
    run: async (at) => {
      // The preview read three pending versions. The confirm reads two.
      at.serve(2, 3, 4)
      const answer = await (await (await at.check()).response())?.json()
      expect(answer.document.current_version).toBe(2)
      expect(answer.current_version.version, 'the mock gives one current version').toBe(2)
      await at.expectWarning([3])
      const reads = at.harness.documentRequests.length
      await at.leave('Cancel')
      await at.expectClosed()
      expect(at.sent(), 'Cancel sends nothing').toEqual([])
      await expect(at.confirm).toBeFocused()
      for (const way of ['Close', 'Escape'] as const) {
        await at.check()
        await at.expectWarning([3])
        await at.confirmNote.fill('Never sent.')
        await at.leave(way)
        await at.expectClosed(way)
        await expect(at.confirm).toBeFocused()
      }
      expect(at.harness.documentRequests).toHaveLength(reads + 2)
      expect(at.sent()).toEqual([])
      // A read that answers after Cancel neither opens the dialog nor confirms,
      // whichever of the two it would have done.
      const seen = await at.dialogs()
      expect(seen).toHaveLength(3)
      for (const pending of [[3, 4], [4]]) {
        const held = await at.checkHeld()
        await at.expectChecking()
        await at.footer.getByRole('button', { name: 'Cancel' }).click()
        await expect(at.confirm).toBeFocused()
        await at.answerLate(held, 2, ...pending)
        expect(await at.dialogs(), 'a late answer opens no dialog').toEqual(seen)
        expect(at.sent(), 'a late answer confirms nothing').toEqual([])
        await expect(at.confirm).toBeEnabled()
      }
      at.serve(2, 3, 4)
      await at.check()
      await at.expectWarning([3])
      // The Inbox keys are text inside the note.
      await at.confirmNote.pressSequentially(' cdr ')
      await expect(at.confirmNote).toHaveValue(' cdr ')
      await at.confirmNote.fill('  Version 4 covers the same change.  ')
      const dir = process.env.CONVEYOR_SCREENSHOT_DIR
      if (dir)
        for (const [width, height] of [
          [375, 812],
          [1280, 900],
        ]) {
          await at.page.setViewportSize({ width, height })
          await at.page.screenshot({ path: `${dir}/confirm-inbox-${width}.png`, animations: 'disabled' })
        }
      await at.send.click()
      await at.expectLeft()
      at.expectConfirms({ ifMatch: 2, note: 'Version 4 covers the same change.' })
    },
  },
  {
    name: 'a confirm by key whose read runs, fails, or misses the version, and whose confirm is refused',
    id: 'req-attention',
    served: { current: null, pending: [1, 2, 3] },
    run: async (at) => {
      const { read } = dismissalTargets['req-attention']
      const cancel = at.footer.getByRole('button', { name: 'Cancel' })
      const held = await at.checkHeld('c')
      await at.expectChecking()
      const running = at.harness.documentRequests.length
      for (const key of ['c', 'd', 'r']) await at.page.keyboard.press(key)
      await at.expectChecking()
      held.release()
      await at.expectWarning([1, 2])
      expect(at.harness.documentRequests, 'a repeated key reads nothing').toHaveLength(running)
      await at.leave('Cancel')
      await at.expectClosed()

      // A failed read and an answer without the version end in the footer, on
      // the screen of a phone too. The next press reads again.
      await at.page.setViewportSize({ width: 375, height: 812 })
      const refused: Request[] = []
      await at.page.route(
        `**${read}?workspace_id=demo`,
        (route) => {
          refused.push(route.request())
          return route.fulfill({ status: 503, json: { message: 'The document store is busy' } })
        },
        { times: 1 },
      )
      await at.confirm.click()
      await at.expectChecking('The document store is busy. Cancel and choose Confirm again.')
      await expect(at.footer.getByRole('alert')).toBeInViewport()
      expect(refused).toHaveLength(1)
      await cancel.click()
      await expect(at.confirm).toBeFocused()
      at.serve(null, 1, 2)
      await at.check()
      await at.expectChecking('Version 3 is no longer waiting for a decision. Cancel and choose Confirm again.')
      await cancel.click()
      expect(at.sent()).toEqual([])
      at.serve(null, 1, 2, 3)

      // A refusal: the reason, one reload, and no second request.
      const changed = 'This requirement changed while you were reviewing it. Refresh and choose the version again.'
      const path = `POST ${read}/versions/3/confirm`
      const accept = at.harness.onPost
      at.harness.onPost = () => ({ status: 409, error: 'requirement_current_version_mismatch', message: 'stale' })
      let release = () => {}
      at.harness.holdPosts = new Promise<void>((resolve) => {
        release = resolve
      })
      await at.check()
      await at.expectWarning([1, 2])
      await at.confirmNote.fill('Out of date.')
      const reads = at.harness.documentRequests.length
      await at.send.dblclick()
      await expect(at.send).toHaveText('Confirming…')
      await expect(at.send).toBeDisabled()
      await expect(at.cancel).toBeDisabled()
      await at.leave('Escape')
      await at.leave('Close')
      await expect(at.confirmNote).toHaveValue('Out of date.')
      at.serve(1, 2, 3)
      release()
      at.harness.holdPosts = undefined
      await at.expectConfirmRefused(changed)
      await expect.poll(() => at.harness.documentRequests.length, 'the refusal reads the document').toBe(reads + 1)
      await expect(decisionDetail(at.page).locator('[data-comparison-base]')).toContainText('Confirmed v1')
      expect(at.harness.documentRequests, 'the refusal reads the document once').toHaveLength(reads + 1)
      expect(at.sent()).toEqual([path])
      await at.dialog.getByRole('button', { name: 'Close' }).click()
      await at.expectClosed()
      await expect(at.confirm).toBeFocused()

      // The second refusal cannot read the document again.
      await at.check()
      await at.expectWarning([2], [path])
      at.harness.fixture.documents = { ...at.harness.fixture.documents, [read]: 503 }
      await at.send.click()
      await at.expectConfirmRefused(changed)
      await at.dialog.getByRole('button', { name: 'Close' }).click()
      const refresh = at.footer.getByRole('button', { name: 'Refresh' })
      await expect(refresh).toBeInViewport()
      for (const name of ['Confirm', 'Revise', 'Dismiss'])
        await expect(at.footer.getByRole('button', { name, exact: true })).toBeDisabled()
      at.serve(1, 2, 3)
      await refresh.click()
      await expect(at.confirm).toBeEnabled()
      await expect(refresh).toHaveCount(0)
      expect(at.sent()).toEqual([path, path])
      at.harness.onPost = accept
      await at.check()
      await at.expectWarning([2], [path, path])
      await at.confirmNote.fill(' \t\n\u00a0 ')
      await at.send.click()
      await at.expectLeft()
      // A blank note is no note.
      at.expectConfirms({ ifMatch: 0, note: 'Out of date.' }, { ifMatch: 1 }, { ifMatch: 1 })
    },
  },
  {
    name: 'a confirm that dismisses nothing, refused and accepted; then a version that another person settled',
    id: 'design-dashboard',
    served: { current: 3, pending: [4, 5] },
    run: async (at) => {
      // Without a dialog, the reason of a refusal is in the footer of a phone.
      const size = at.page.viewportSize()
      await at.page.setViewportSize({ width: 375, height: 812 })
      const { fixture, inboxRequests, documentRequests } = at.harness
      const accept = at.harness.onPost
      at.harness.onPost = () => ({ status: 409, error: 'system_design_version_conflict', message: 'stale' })
      const before = documentRequests.length
      await at.confirm.click()
      const message = at.footer.getByRole('alert')
      await expect(message).toContainText('This design changed while you were reviewing it.')
      await expect(message).toBeInViewport()
      await expect(message).toBeFocused()
      await expect(at.confirm).toBeEnabled()
      expect(documentRequests).toHaveLength(before + 2)
      expect(at.sent()).toHaveLength(1)
      if (size) await at.page.setViewportSize(size)

      // One read, one request, no dialog, and no other act meanwhile.
      at.harness.onPost = accept
      let release = () => {}
      at.harness.holdPosts = new Promise<void>((resolve) => {
        release = resolve
      })
      await at.check('c')
      await expect.poll(() => at.sent()).toHaveLength(2)
      await expect(at.footer.getByRole('button', { name: 'Confirming…' })).toBeDisabled()
      for (const name of ['Revise', 'Dismiss']) await expect(at.footer.getByRole('button', { name })).toBeDisabled()
      for (const key of ['c', 'd', 'r']) await at.page.keyboard.press(key)
      release()
      at.harness.holdPosts = undefined
      await at.expectLeft()
      at.expectConfirms({ ifMatch: 3 }, { ifMatch: 3 })
      expect(await at.dialogs()).toEqual([])

      // Another person settles a version while its dialog is open. The item
      // leaves the list only after the person closes the refusal.
      at.harness.posts.length = 0
      const settled = new DismissalStage(at.page, at.harness, at.stream, 'req-attention')
      settled.serve(1, 2, 3)
      await settled.show('req-attention')
      await settled.check()
      await settled.expectWarning([2])
      at.harness.onPost = () => {
        fixture.items = fixture.items.filter((item) => item.proposal?.id !== 'req-attention')
        settled.serve(4)
        return { status: 409, error: 'requirement_version_superseded', message: 'stale' }
      }
      const lists = inboxRequests.length
      const reads = documentRequests.length
      await settled.send.click()
      const superseded =
        'This requirement version was superseded by a newer confirmed version and can no longer be confirmed.'
      await settled.expectConfirmRefused(superseded)
      // The document read after the refusal has reached the card, and the card
      // and its dialog are still there.
      await expect(decisionDetail(at.page)).toContainText('Version 3 is no longer pending on this document.')
      expect(documentRequests).toHaveLength(reads + 1)
      await settled.expectConfirmRefused(superseded)
      expect(inboxRequests, 'the list waits for the person').toHaveLength(lists)
      await settled.dialog.getByRole('button', { name: 'Close' }).click()
      await expect(decisionRows(at.page)).toHaveCount(3)
      await settled.expectClosed()
      expect(inboxRequests, 'closing reads the list once').toHaveLength(lists + 1)
      settled.expectConfirms({ ifMatch: 1 })
      // The page's rule for an item that left without an act from here: the
      // first item shows and the address stays.
      await expect(decisionRows(at.page).first()).toHaveAttribute('aria-current', /.+/)
      await expect(decisionDetail(at.page).getByRole('region', { name: 'Proposed decision' })).toBeVisible()
      expect(new URL(at.page.url()).searchParams.get('selected')).toBe(dismissalTargets['req-attention'].key)
    },
  },
  {
    name: 'late answers to a confirm after another selection, after the item left, and after another workspace',
    id: 'design-dashboard',
    served: { current: 1, pending: [4] },
    run: async (at) => {
      const { fixture } = at.harness
      // The proposal selected meanwhile still confirms, and only it.
      let held = await at.checkHeld()
      await at.expectChecking()
      const shown = new DismissalStage(at.page, at.harness, at.stream, 'req-attention')
      await shown.show('req-attention')
      await at.answerLate(held, 1, 4)
      expect(at.sent()).toEqual([])
      await shown.check()
      // It changes confirmed text, so its dialog shows what that affects.
      await shown.send.click()
      await shown.expectLeft()
      shown.expectConfirms({ ifMatch: 2 })

      await at.show('design-dashboard')
      held = await at.checkHeld()
      await at.expectChecking()
      fixture.items = fixture.items.filter((item) => item.proposal?.id !== 'design-dashboard')
      await at.stream.ready()
      await at.stream.activity()
      await expect(decisionRows(at.page)).toHaveCount(3)
      await at.answerLate(held, 1, 4)
      expect(at.sent()).toHaveLength(1)

      const other = new DismissalStage(at.page, at.harness, at.stream, 'req-other')
      await other.show('req-other')
      held = await other.checkHeld()
      await other.expectChecking()
      await at.page.getByRole('navigation', { name: 'Workspaces' }).getByRole('button', { name: 'Other' }).click()
      await expect(at.page).toHaveURL(/\/w\/other\//)
      await other.answerLate(held, null, 1)
      expect(at.sent()).toHaveLength(1)
      expect(await at.dialogs()).toEqual(['Confirm version 3 of Operator attention'])
      for (const release of [...shown.held, ...other.held]) release()
    },
  },
]

// The address, the current row and the detail all name this proposal.
async function expectDismissalSelection(page: Page, id: DismissalTarget) {
  const { key, title } = dismissalTargets[id]
  await expect(decisionDetail(page).locator('[data-detail-title]')).toHaveText(title)
  await expect(page.locator(`[data-inbox-row="${key}"]`)).toHaveAttribute('aria-current', /.+/)
  expect(new URL(page.url()).searchParams.get('selected')).toBe(key)
}

// With no decisions, the header and the automatic band follow what the band
// holds: the header never says that nothing needs you while a one-act item
// waits, a group shows only when it has rows (or, for the factory group,
// acts), and the decisions panel keeps its empty state. Each case reads on a fresh page; the attention count
// matches the zero decisions. With CONVEYOR_SCREENSHOT_DIR set, the mixed case
// is captured at 375 px and at a desktop width.
test('with no decisions the header and the automatic groups follow the band, and the decisions panel shows the empty state', async ({
  context,
}, testInfo) => {
  const full = decisionsFixture()
  const flagged = full.items.filter((item) => item.no_judgment_needed === true)
  const factory = full.items.filter((item) => item.band === 'automatic' && item.no_judgment_needed !== true)
  const blocked = full.items.filter((item) => item.band === 'blocked')
  const acts = full.acts ?? []
  const nothing = 'Nothing needs you right now.'
  const oneActHeader = 'You have work that needs one act.'
  const cases: {
    name: string
    items: Fixture['items']
    acts: Record<string, unknown>[]
    header: string
    headings: string[]
    oneAct: RegExp[]
    factory: RegExp[]
    logs: number
    // Run the visibility checks at every width.
    widths?: boolean
  }[] = [
    {
      name: 'flagged only, no acts',
      items: flagged,
      acts: [],
      header: oneActHeader,
      headings: ['Each item waits for one act by a person'],
      oneAct: [/^Zulu redispatch/, /^Bravo restart/],
      factory: [],
      logs: 0,
    },
    {
      name: 'mixed',
      items: full.items.filter((item) => item.band !== 'decisions'),
      acts,
      header: oneActHeader,
      headings: ['Each item waits for one act by a person', 'Automatic work 2'],
      oneAct: [/^Zulu redispatch/, /^Bravo restart/],
      factory: [/^Yankee retry/, /^Kilo recovery/],
      logs: 1,
      widths: true,
    },
    {
      name: 'factory only',
      items: [...blocked, ...factory],
      acts,
      header: nothing,
      headings: ['Automatic work 2'],
      oneAct: [],
      factory: [/^Yankee retry/, /^Kilo recovery/],
      logs: 1,
    },
    {
      name: 'acts only',
      items: [],
      acts,
      header: nothing,
      headings: ['Automatic work 0'],
      oneAct: [],
      factory: [],
      logs: 1,
    },
    { name: 'empty', items: [], acts: [], header: nothing, headings: [], oneAct: [], factory: [], logs: 0 },
  ]
  for (const entry of cases) {
    await test.step(entry.name, async () => {
      const page = await context.newPage()
      await installBoundedDetail(page)
      const fixture = decisionsFixture()
      fixture.items = entry.items
      fixture.acts = entry.acts
      fixture.operatorDecisions = 0
      await serve(page, fixture)
      await page.goto('/w/demo/inbox')

      // The header is visible, not merely mounted.
      const summary = page.locator('[data-inbox-summary]')
      await expect(summary).toHaveText(entry.header)
      await expect(summary).toBeVisible()
      const empty = page.locator('[data-no-decisions]')
      await expect(empty.locator('p')).toHaveText([
        "You're clear",
        'No decisions or feedback are waiting. Conveyor will put the next one here.',
      ])
      await expect(page.getByRole('region', { name: 'Blocked' })).toHaveCount(
        entry.items.some((item) => item.band === 'blocked') ? 1 : 0,
      )
      const automatic = page.getByRole('region', { name: 'Automatic' })
      await expect(automatic).toHaveCount(entry.headings.length > 0 ? 1 : 0)
      await expect(automatic.getByRole('heading')).toHaveText(entry.headings)
      const oneAct = automatic.locator('[data-automatic-group="one-act"]')
      const factoryGroup = automatic.locator('[data-automatic-group="factory"]')
      await expect(oneAct).toHaveCount(entry.oneAct.length > 0 ? 1 : 0)
      await expect(oneAct.locator('[data-inbox-item]')).toHaveText(entry.oneAct)
      if (entry.oneAct.length > 0) await expect(oneAct).toBeVisible()
      await expect(factoryGroup).toHaveCount(entry.factory.length > 0 || entry.acts.length > 0 ? 1 : 0)
      await expect(factoryGroup.locator('[data-inbox-item]')).toHaveText(entry.factory)
      await expect(page.locator('[data-acts-log]')).toHaveCount(entry.logs)
      await expect(factoryGroup.locator('[data-acts-log]')).toHaveCount(entry.logs)

      // At phone, tablet, and desktop widths the header text, the band
      // chips, and the first group stay visible, and nothing scrolls sideways.
      // With CONVEYOR_SCREENSHOT_DIR set, the page is captured at 375 px and
      // at 1280 px.
      if (entry.widths) {
        const dir = process.env.CONVEYOR_SCREENSHOT_DIR
        const chips = page.getByRole('navigation', { name: 'Inbox bands' })
        for (const width of [375, 768, 1024, 1279, 1280]) {
          const at = `${width} px`
          await page.setViewportSize({ width, height: width === 375 ? 1400 : 900 })
          await expect(summary, at).toBeVisible()
          await expect(summary, at).toHaveText(entry.header)
          const summaryBox = await summary.boundingBox()
          expect(summaryBox && summaryBox.x + summaryBox.width, at).toBeLessThanOrEqual(width)
          await expect(chips, at).toBeVisible()
          for (const chip of await chips.locator('[data-band-chip]').all()) await expect(chip, at).toBeInViewport()
          expect(await chips.evaluate((node) => node.scrollWidth - node.clientWidth), at).toBeLessThanOrEqual(0)
          await oneAct.scrollIntoViewIfNeeded()
          await expect(
            oneAct.getByRole('heading', { name: 'Each item waits for one act by a person' }),
            at,
          ).toBeVisible()
          for (const row of await oneAct.locator('[data-inbox-item]').all()) await expect(row, at).toBeVisible()
          const overflow = await page.evaluate(
            () => document.documentElement.scrollWidth - document.documentElement.clientWidth,
          )
          expect(overflow, at).toBeLessThanOrEqual(0)
          if (dir && (width === 375 || width === 1280)) {
            const file = `inbox-one-act-group-${width}.png`
            await testInfo.attach(file, {
              body: await page.screenshot({ path: `${dir}/${file}` }),
              contentType: 'image/png',
            })
          }
        }
      }
      await page.close()
    })
  }

  // While one of the two review bands has items, no view says that nothing
  // needs the person, and an empty view names the band where something waits.
  await test.step('one band has items', async () => {
    const page = await context.newPage()
    await installBoundedDetail(page)
    const fixture = decisionsFixture()
    const waiting = {
      feedback: [reportItem(servedReport(REPORT_A), '2026-11-27T11:00:00Z')] as Fixture['items'],
      decisions: full.items.filter((item) => item.band === 'decisions'),
    }
    fixture.acts = []
    await serve(page, fixture)
    const summary = page.locator('[data-inbox-summary]')
    const text = page.locator('[data-no-decisions] p')
    const chip = (band: string) => page.locator(`[data-band-chip="${band}"]`)

    fixture.items = waiting.feedback
    await page.goto('/w/demo/inbox?document=req-gone&tier=requirement')
    await expect(text).toHaveText(['Nothing matches this filter', 'Select Show all to see every item.'])
    await expect(summary).toHaveText('Nothing urgent')
    await page.getByRole('link', { name: 'Show all' }).click()
    for (const [band, header] of [
      ['all', 'Nothing urgent'],
      ['feedback', 'No urgent feedback'],
    ]) {
      await chip(band).click()
      await expect(summary).toHaveText(header)
      expect(await reviewHeadings(page)).toEqual(['Feedback 1'])
      await expect(reportDetail(page).locator(`[data-report-card="${REPORT_A}"]`)).toBeVisible()
      await expect(text).toHaveCount(0)
    }
    await chip('decisions').click()
    await expect(text).toHaveText(['No decisions are waiting.', 'Open Feedback to see what waits for you.'])
    await expect(summary).toHaveText('Nothing urgent')

    fixture.items = waiting.decisions
    await page.goto('/w/demo/inbox?band=feedback')
    await expect(text).toHaveText(['No feedback is waiting.', 'Open Decisions to see what waits for you.'])
    await expect(summary).toHaveText('No urgent feedback')
    await page.close()
  })
})

// A document read as the server answers it: the current version as an object
// and as a number on the document, and every pending version.
function versionView(kind: 'requirement' | 'system_design', id: string, current: number | null, ...pending: number[]) {
  const version = (number: number, text: string) => ({
    version: number,
    content: `# ${id}\n\n## Scope\n\nShared paragraph.\n\n## Rules\n\n${text}`,
    statements: [],
    confirmed: number === current,
  })
  const document = { id, title: id, ...(current == null ? {} : { current_version: current }) }
  const head = kind === 'requirement' ? { requirement: document } : { document }
  return {
    ...head,
    ...(current == null ? {} : { current_version: version(current, 'Confirmed rule text.') }),
    pending_versions: pending.map((number) => version(number, 'Proposed rule text.')),
    versions: [],
  }
}

// Inbox prose carries authored or agent-written Markdown
// (req-operator-next-action AC-2.1, AC-2.3, AC-2.8, AC-2.9). Prose renders
// block Markdown, and raw HTML stays inert.

// One fixture whose decisions carry Markdown in every prose field the detail
// renders: the recommendation, a plan file note, the checkpoint question,
// reviewer feedback and the implementer reply, the latest run, and triage.
function markdownProseFixture(): Fixture {
  const fixture = decisionsFixture()
  const zeta = fixture.items[0]
  zeta.recommendation = 'Approve: the plan runs `make test`.\n\n- *First* check\n- Second <b data-raw>check</b>'
  fixture.items.push({
    band: 'decisions',
    task: task('T-run', 'Failed run decision', 'failed'),
    next_action: {
      kind: 'job_failure',
      label: 'Decide after a failed run',
      actor: 'operator',
      judgment: true,
      summary: 'The run failed.',
    },
  })
  fixture.actions['T-run'] = {
    kind: 'job_failure',
    label: 'Decide after a failed run',
    actor: 'operator',
    judgment: true,
    summary: 'The run failed.',
    choices: [choice('retry', 'Retry', '/v1/tasks/T-run/retry')],
    deadline: null,
    details: {},
  }
  const base = (id: string, title: string) => ({
    task: task(id, title),
    events: [],
    jobs: [],
    work_orders: [],
    interventions: [],
  })
  const job = (taskId: string, id: string, stage: string, hour: number, summary: string) => ({
    event: {
      id: hour,
      task_id: taskId,
      job_id: id,
      kind: 'job.summary',
      at: `2026-10-10T1${hour}:30:00Z`,
      payload: { summary },
    },
    job: { id, task_id: taskId, stage, state: 'succeeded', started_at: `2026-10-10T1${hour}:00:00Z`, summary },
  })
  const review = [
    job('T-mid', 'job-impl', 'implement', 0, 'First implementation.'),
    job('T-mid', 'job-review', 'review', 1, 'The `cache_key` is *wrong*.\n\nUse the task ID.'),
    job('T-mid', 'job-impl-2', 'implement', 2, 'Fixed `cache_key`:\n\n1. **Keyed** by task\n2. Tested'),
  ]
  const run = [job('T-run', 'job-run', 'implement', 3, 'The build failed in `go vet`.\n\n- *Fix* the import')]
  fixture.activity = {
    'T-zeta': {
      ...base('T-zeta', 'Zeta plan everyone waits on'),
      spec: {
        task_id: 'T-zeta',
        version: 2,
        content: [
          '## What changes',
          'Plan file notes show *formatted* text.',
          '',
          '## Approach',
          'Render it.',
          '',
          '## Files touched',
          '- `web/a.tsx` — renders `InlineMarkdown` for *titles*',
          '- `web/b.tsx`',
          '',
          '## Ordering',
          '1. Render.',
          '',
          '## Risks',
          '- None.',
          '',
          '## Done criteria',
          '- Tests pass.',
        ].join('\n'),
        acceptance_criteria: [],
        created_at: proposedAt,
      },
    },
    'T-alpha': {
      ...base('T-alpha', 'Alpha agent question'),
      work_orders: [
        {
          id: 'wo-alpha',
          task_id: 'T-alpha',
          job_id: 'job-alpha',
          stage: 'implement',
          state: 'released',
          checkpoint: {
            decision_request: 'Use the `redis` cache?\n\n1. **Keep** it\n2. Drop <b data-raw>it</b>',
            class: 'authority_conflict',
            citations: [],
          },
        },
      ],
    },
    'T-mid': {
      ...base('T-mid', 'Mid item without a deadline'),
      events: review.map((entry) => entry.event),
      jobs: review.map((entry) => entry.job),
    },
    'T-run': {
      ...base('T-run', 'Failed run decision'),
      events: run.map((entry) => entry.event),
      jobs: run.map((entry) => entry.job),
    },
  }
  return fixture
}

async function expectNoMarkdownSource(locator: Locator) {
  const text = await locator.innerText()
  expect(text).not.toContain('`')
  expect(text).not.toContain('**')
  await expect(locator.locator('[data-raw], b')).toHaveCount(0)
}

test('Inbox decision prose renders Markdown in the recommendation, plan notes, checkpoint, and runs', async ({
  page,
}) => {
  const harness = await serve(page, markdownProseFixture())
  await page.goto('/w/demo/inbox')
  const detail = decisionDetail(page)

  // The recommendation renders code, emphasis, and its list.
  const recommendation = detail.locator('[data-recommendation]')
  await expect(recommendation.locator('code')).toHaveText('make test')
  // Raw HTML stays inert: the source prints as text and adds no element.
  await expect(recommendation.locator('li')).toHaveText(['First check', 'Second <b data-raw>check</b>'])
  await expect(recommendation.locator('em')).toHaveText('First')
  await expectNoMarkdownSource(recommendation)

  // A plan file note renders code and emphasis beside its path; a file with
  // no note shows only its path.
  const files = detail.locator('[data-plan-section="Files touched"] li')
  await expect(files).toHaveCount(2)
  await expect(files.nth(0).locator('code')).toHaveText(['web/a.tsx', 'InlineMarkdown'])
  await expect(files.nth(0).locator('em')).toHaveText('titles')
  await expect(files.nth(1)).toHaveText('web/b.tsx')
  await expect(files.nth(1).locator('.markdown')).toHaveCount(0)
  await expectNoMarkdownSource(detail.locator('[data-plan-section="Files touched"]'))

  // The checkpoint question renders as block Markdown.
  await select(page, 'Alpha agent question')
  const checkpoint = detail.getByRole('region', { name: 'Agent checkpoint' })
  await expect(checkpoint.locator('code')).toHaveText('redis')
  await expect(checkpoint.locator('ol > li')).toHaveText(['Keep it', 'Drop <b data-raw>it</b>'])
  await expect(checkpoint.locator('strong')).toHaveText('Keep')
  await expectNoMarkdownSource(checkpoint)

  // A single review's summary and the implementer reply render Markdown.
  await select(page, 'Mid item without a deadline')
  const feedback = detail.getByRole('region', { name: 'Latest reviewer feedback' })
  await expect(feedback.locator('code')).toHaveText('cache_key')
  await expect(feedback.locator('em')).toHaveText('wrong')
  await expect(feedback.locator('p')).toHaveText(['The cache_key is wrong.', 'Use the task ID.'])
  await expectNoMarkdownSource(feedback)
  const reply = detail.getByRole('region', { name: 'Implementer reply' })
  await expect(reply.locator('code')).toHaveText('cache_key')
  await expect(reply.locator('ol > li')).toHaveText(['Keyed by task', 'Tested'])
  await expectNoMarkdownSource(reply)

  // Any other decision's latest run renders Markdown under its stage.
  await select(page, 'Failed run decision')
  await expect(detail.locator('[data-context-heading]')).toHaveText('Latest run')
  const latest = detail.getByRole('region', { name: 'Latest run' })
  await expect(latest.locator('h4')).toHaveText('Implement')
  await expect(latest.locator('code')).toHaveText('go vet')
  await expect(latest.locator('li')).toHaveText('Fix the import')
  await expectNoMarkdownSource(latest)

  // A plan that opens with What changes shows it first. An older plan with
  // only the five sections shows them as before, with no empty card, and a
  // What changes heading later in its text stays inside its section. A plan
  // without the five headings renders whole (req-readable-agent-text AC-2.4).
  const five = ['Approach', 'Files touched', 'Ordering', 'Risks', 'Done criteria']
  const plans: { name: string; content: string; sections: string[]; whatChanges?: string; inside?: string }[] = [
    {
      name: 'new plan',
      content: '## What changes\nApprovers see the change first.\n\n' + fivePlanSections,
      sections: ['What changes', ...five],
      whatChanges: 'Approvers see the change first.',
    },
    { name: 'older plan', content: fivePlanSections, sections: five },
    {
      name: 'older plan with a later What changes heading',
      content: fivePlanSections.replace('## Risks', '## What changes\nNotes.\n\n## Risks'),
      sections: five,
      inside: 'Ordering',
    },
    { name: 'plan without the five headings', content: '## Approach\nOnly an approach.', sections: [] },
  ]
  const zeta = harness.fixture.activity?.['T-zeta'] as { spec: { content: string } }
  for (const plan of plans) {
    zeta.spec.content = plan.content
    await page.reload()
    const shown = await select(page, 'Zeta plan everyone waits on')
    const context = shown.locator('[data-plan-context]')
    await expect(context.locator('[data-plan-section]'), plan.name).toHaveCount(plan.sections.length)
    for (const [index, heading] of plan.sections.entries())
      await expect(context.locator('[data-plan-section]').nth(index), plan.name).toHaveAttribute(
        'data-plan-section',
        heading,
      )
    if (plan.whatChanges)
      await expect(context.locator('[data-plan-section="What changes"]'), plan.name).toHaveText(
        `What changes${plan.whatChanges}`,
      )
    if (plan.inside)
      await expect(context.locator(`[data-plan-section="${plan.inside}"]`), plan.name).toContainText('What changes')
    await expect(context.locator('[data-plan-preamble]'), plan.name).toHaveCount(0)
    if (!plan.sections.length) await expect(context, plan.name).toContainText('Only an approach.')
  }
})

// Screenshots of the Inbox plan for the pull request, with and without the
// opening What changes section. Set CONVEYOR_VISUAL_CHECK_DIR to a directory
// outside the checkout to write them. They are never committed.
const visualCheckDir = process.env.CONVEYOR_VISUAL_CHECK_DIR
test('the Inbox plan shows What changes first at 375 px and 1280 px', async ({ page }) => {
  test.skip(!visualCheckDir, 'set CONVEYOR_VISUAL_CHECK_DIR to capture the visual check')
  const harness = await serve(page, markdownProseFixture())
  const zeta = harness.fixture.activity?.['T-zeta'] as { spec: { content: string } }
  const plans = [
    {
      name: 'what-changes',
      content:
        '## What changes\nWhen you open a new plan, you see what will change for you and what stays the same. Long names such as `request_plan_revision_refusal_message_for_the_operator` wrap.\n\n' +
        fivePlanSections,
    },
    { name: 'five-sections', content: fivePlanSections },
  ]
  for (const width of [375, 1280]) {
    await page.setViewportSize({ width, height: 1000 })
    for (const plan of plans) {
      zeta.spec.content = plan.content
      await page.goto('/w/demo/inbox')
      const context = (await select(page, 'Zeta plan everyone waits on')).locator('[data-plan-context]')
      await expect(context.locator('[data-plan-section="Approach"]')).toBeVisible()
      // Long words and headings wrap inside the plan at every width.
      expect(await context.evaluate((element) => element.scrollWidth <= element.clientWidth)).toBe(true)
      await context.scrollIntoViewIfNeeded()
      await page.screenshot({ path: `${visualCheckDir}/inbox-plan-${plan.name}-${width}.png`, fullPage: true })
    }
  }
})

// The five required sections of a plan, as a plan recorded before What
// changes was required holds them.
const fivePlanSections =
  '## Approach\nRender it.\n\n## Files touched\n- `web/a.tsx`\n\n## Ordering\n1. Render.\n\n## Risks\n- None.\n\n## Done criteria\n- Tests pass.'

// Reports from production in the Inbox (component-feedback-reports v5
// invariants 19, 25, 26; component-next-action invariants 21, 22, 34, 37, 38;
// req-operator-next-action AC-2.8, AC-2.10, AC-2.12;
// feature-production-feedback-listening FR-5). A report item carries the
// served report; the detail renders the shared report card with its acts.
const REPORT_A = 'rpt-261127-a0a0a1'
const REPORT_B = 'rpt-261127-b0b0b2'
const REPORT_C = 'rpt-261127-c0c0c3'
const reportRow = (page: Page, id: string) => page.locator(`[data-inbox-row="${id}"]`)
const reportDetail = (page: Page) => page.locator('[data-inbox-detail] [data-inbox-item="feedback_report"]')

function servedReport(id: string, overrides: Record<string, unknown> = {}) {
  return reportFixture(id, overrides) as unknown as Record<string, unknown>
}

function reportItem(served: Record<string, unknown>, at: string) {
  return { kind: 'feedback_report', band: 'feedback', report: served, last_event_at: at }
}

// Server order: the decisions T-zeta, T-alpha and T-mid, the feedback reports A
// and B, then the other bands.
function reportsFixture(): Fixture {
  const fixture = decisionsFixture()
  const a = servedReport(REPORT_A, {
    summary: 'Checkout request timed out after 30 seconds\nStack: pay.go:214',
    created_at: '2026-11-27T11:00:00Z',
  })
  const b = servedReport(REPORT_B, { kind: 'alert', summary: 'Payment queue depth is above 10,000' })
  const decisions = fixture.items.filter((item) => item.band === 'decisions')
  const rest = fixture.items.filter((item) => item.band !== 'decisions')
  fixture.items = [...decisions, reportItem(a, '2026-11-27T11:00:00Z'), reportItem(b, '2026-11-27T11:30:00Z'), ...rest]
  fixture.operatorDecisions = 5
  fixture.reports = { [REPORT_A]: a, [REPORT_B]: b }
  return fixture
}

// Serves a report in place of the fixture's, in the Inbox item and on its
// own read.
function replaceReport(fixture: Fixture, served: Record<string, unknown>) {
  const id = served.id as string
  fixture.items = fixture.items.map((item) =>
    (item.report as { id?: string } | undefined)?.id === id ? { ...item, report: served } : item,
  )
  fixture.reports = { ...fixture.reports, [id]: served }
}

// Removes a report from the Inbox the server serves, as an act or another
// person's act would, and answers its served report.
function leaveInbox(fixture: Fixture, id: string, change: Record<string, unknown>) {
  fixture.items = fixture.items.filter((item) => (item.report as { id?: string } | undefined)?.id !== id)
  fixture.operatorDecisions = (fixture.operatorDecisions ?? 1) - 1
  const served = { ...(fixture.reports?.[id] as Record<string, unknown>), in_inbox: false, ...change }
  fixture.reports = { ...fixture.reports, [id]: served }
  return served
}

function closedChange(reason: string) {
  return { state: 'closed', closed: { at: '2026-11-27T12:00:00Z', by: 'usr_operator', reason } }
}

async function closeSelectedReport(page: Page, reason = 'Fixed by the last deploy.') {
  const detail = reportDetail(page)
  await detail.getByRole('button', { name: 'Close report' }).click()
  await detail.getByLabel('Reason to close the report').fill(reason)
  await detail.locator('form').getByRole('button', { name: 'Close report' }).click()
}

// Report A holds an older return, so only the served reason tells that it
// was reopened. Report B returned, and its latest entry is from a build
// without the fix, so its card says so beside the past fact
// (component-feedback-reports v7 invariants 19 and 33).
function backInInbox(fixture: Fixture) {
  replaceReport(
    fixture,
    servedReport(REPORT_A, {
      summary: 'Checkout request timed out after 30 seconds\nStack: pay.go:214',
      created_at: '2026-11-27T09:00:00Z',
      reopened_at: '2026-11-27T11:00:00Z',
      fix_task: fixTask,
      fix_status: fixStatus('came_back'),
      came_back_at: '2026-11-27T10:00:00Z',
      in_inbox_since: '2026-11-27T11:00:00Z',
      in_inbox_reason: 'reopened',
    }),
  )
  replaceReport(
    fixture,
    servedReport(REPORT_B, {
      kind: 'alert',
      summary: 'Payment queue depth is above 10,000',
      fix_task: fixTask,
      fix_status: fixStatus('quiet_since_live', { live_since: '2026-11-27T11:45:00Z' }),
      came_back_at: '2026-11-27T11:30:00Z',
      in_inbox_since: '2026-11-27T11:30:00Z',
      in_inbox_reason: 'came_back',
    }),
  )
}

// What one press of the action key did, seen from inside the page: the detail
// buttons it clicked, the dialogs that mounted even for one frame, and the
// mutations that started.
interface KeyPress {
  clicks: string[]
  dialogs: string[]
  sends: string[]
}

type KeyWatch = { press: KeyPress; settled: Promise<KeyPress>; arm: () => void }

async function watchActionKey(page: Page) {
  await page.evaluate(() => {
    const watch = { press: { clicks: [], dialogs: [], sends: [] } } as unknown as KeyWatch
    // The press is over when its keyup arrived and React rendered a frame.
    watch.arm = () => {
      watch.press = { clicks: [], dialogs: [], sends: [] }
      watch.settled = new Promise((resolve) =>
        window.addEventListener(
          'keyup',
          () => requestAnimationFrame(() => requestAnimationFrame(() => resolve(watch.press))),
          { once: true },
        ),
      )
    }
    document.addEventListener(
      'click',
      (event) => {
        const button = event.target instanceof Element ? event.target.closest('[data-inbox-detail] button') : null
        if (button) watch.press.clicks.push(button.textContent?.trim() ?? '')
      },
      true,
    )
    new MutationObserver((records) => {
      for (const node of records.flatMap((record) => [...record.addedNodes])) {
        if (!(node instanceof Element)) continue
        for (const dialog of [node, ...node.querySelectorAll('*')].filter((item) => item.matches('[role="dialog"]')))
          watch.press.dialogs.push(dialog.getAttribute('aria-label') ?? '')
      }
    }).observe(document, { childList: true, subtree: true })
    const send = window.fetch
    window.fetch = (input, init) => {
      const request = input instanceof Request ? input : undefined
      const method = init?.method ?? request?.method ?? 'GET'
      const path = new URL(request?.url ?? String(input), location.href).pathname
      if (method !== 'GET') watch.press.sends.push(`${method} ${path}`)
      return send(input, init)
    }
    Object.assign(window, { keyWatch: watch })
  })
}

async function pressActionKey(page: Page) {
  await page.evaluate(() => (window as unknown as { keyWatch: KeyWatch }).keyWatch.arm())
  await page.keyboard.press('c')
  return page.evaluate(() => (window as unknown as { keyWatch: KeyWatch }).keyWatch.settled)
}

// The buttons that carry the action key and the buttons that show its hint.
const keyedButtons = (detail: Locator) =>
  detail.evaluate((node) => ({
    keyed: [...node.querySelectorAll('[data-shortcut="c"]')].map((button) => button.textContent?.trim()),
    hinted: [...node.querySelectorAll('[data-kbd-hint]')]
      .filter((hint) => hint.getClientRects().length > 0 && hint.textContent?.trim() === 'c')
      .map((hint) => hint.previousElementSibling?.textContent?.trim()),
    mergeFooter: node.querySelector('[data-shortcut-merge]') !== null,
  }))

const actsSent = (harness: Harness) =>
  harness.posts.filter((request) => new URL(request.url()).pathname.startsWith('/v1/feedback-reports/'))

test.describe('reports from production in the Inbox', () => {
  test('a report is one feedback row with its kind, plain first line, age, and why it is back, and its card in the detail', async ({
    page,
  }) => {
    const fixture = reportsFixture()
    await serve(page, fixture)
    await page.goto('/w/demo/inbox')
    await expect(decisionRows(page)).toHaveCount(5)
    const keys = await decisionRows(page).evaluateAll((rows) => rows.map((row) => row.getAttribute('data-inbox-row')))
    expect(keys).toEqual(['T-zeta', 'T-alpha', 'T-mid', REPORT_A, REPORT_B])
    // One list and one detail, with a heading where each band starts.
    expect(await reviewHeadings(page)).toEqual(['Decisions 3', 'Feedback 2'])
    await expect(page.locator('[data-inbox-detail]')).toHaveCount(1)
    await expect(page.getByRole('list', { name: 'Feedback list' }).locator('[data-inbox-row]')).toHaveCount(2)
    const row = reportRow(page, REPORT_A)
    await expect(row.locator('[data-row-kind]')).toHaveText('Production error')
    await expect(reportRow(page, REPORT_B).locator('[data-row-kind]')).toHaveText('Production alert')
    // The title is the first line of the summary, as plain text.
    await expect(row.locator('[data-row-title]')).toHaveText('Checkout request timed out after 30 seconds')
    await expect(row.locator('[data-row-age]')).toHaveAttribute('datetime', '2026-11-27T11:00:00Z')
    await expect(row.locator('[data-row-age]')).not.toHaveText('')
    // A report is not urgent by itself and has no pull request.
    await expect(page.locator(`[data-inbox-row-item="${REPORT_A}"] [data-row-urgent]`)).toHaveCount(0)
    await expect(page.locator(`[data-inbox-row-item="${REPORT_A}"] [data-row-pull-request]`)).toHaveCount(0)

    await row.click()
    await expect(page).toHaveURL(new RegExp(`selected=${REPORT_A}`))
    const detail = reportDetail(page)
    await expect(detail.locator('[data-decision-label]')).toHaveText('Production error')
    await expect(detail.locator('[data-detail-title]')).toHaveText('Checkout request timed out after 30 seconds')
    const card = detail.locator(`[data-report-card="${REPORT_A}"]`)
    await expect(card.locator('[data-report-summary]')).toHaveText(
      'Checkout request timed out after 30 seconds\nStack: pay.go:214',
    )
    await expect(card.locator('[data-report-environment]')).toHaveText('production')
    for (const name of ['Link a task or crate', 'Close report']) {
      await expect(card.getByRole('button', { name })).toBeEnabled()
    }
    await expect(card.locator('[data-report-start-fix-task]')).toBeVisible()

    // Why a report is back, from the served in_inbox_reason alone
    // (component-feedback-reports v7 invariants 19 and 33;
    // req-production-feedback AC-6.5). A new report keeps its text.
    await test.step('a new report states no reason', async () => {
      await expect(row.locator('[data-row-reason]')).toHaveCount(0)
      await expect(reportRow(page, REPORT_B).locator('[data-row-reason]')).toHaveCount(0)
      await expect(detail.locator('[data-report-inbox-reason]')).toHaveCount(0)
    })
    await test.step('a reopened and a returned report state why in the row and the header', async () => {
      backInInbox(fixture)
      await page.goto(`/w/demo/inbox?selected=${REPORT_A}`)
      await expect(reportRow(page, REPORT_A).locator('[data-row-reason]')).toHaveText(
        'A new entry reopened this report.',
      )
      await expect(reportRow(page, REPORT_B).locator('[data-row-reason]')).toHaveText(
        'The watcher saw this problem on a build with the fix.',
      )
      await expect(detail.locator('[data-report-inbox-reason]')).toHaveText('A new entry reopened this report.')
      await reportRow(page, REPORT_B).click()
      await expect(detail.locator('[data-report-inbox-reason]')).toHaveText(
        'The watcher saw this problem on a build with the fix.',
      )
      await expect(detail.locator(`[data-report-card="${REPORT_B}"] [data-report-fix-status]`)).toContainText(
        'Fix status: The latest entry is from a build without the fix. The fix went live',
      )
    })
    await test.step('a pause of the automatic fixes shows beside any reason', async () => {
      const paused = 'Automatic fixes stopped. A person must review this report.'
      const pause = { auto_fix_paused: true, auto_fix_failure_count: 2, in_inbox_since: '2026-11-27T11:00:00Z' }
      replaceReport(fixture, servedReport(REPORT_A, { ...pause, in_inbox_reason: 'auto_fix_paused' }))
      replaceReport(fixture, servedReport(REPORT_B, { ...pause, in_inbox_reason: 'reopened' }))
      await page.goto(`/w/demo/inbox?selected=${REPORT_A}`)
      await expect(reportRow(page, REPORT_A)).toHaveCount(1)
      await expect(reportRow(page, REPORT_A).locator('[data-row-reason]')).toHaveText(paused)
      await expect(reportRow(page, REPORT_B).locator('[data-row-reason]')).toHaveText(
        `A new entry reopened this report. ${paused}`,
      )
      await expect(detail.locator('[data-report-inbox-reason]')).toHaveText(paused)
      await expect(detail.locator('[data-report-auto-fix-paused]')).toContainText('after 2 automatic fixes')
      await expect(card.locator('[data-report-start-fix-task]')).toBeVisible()
      await captureWidths(page, 'report-pause-inbox', detail.locator('[data-report-auto-fix-paused]'))
      await page.goto('/w/demo/inbox')
      await captureWidths(page, 'report-pause-inbox-list', reportRow(page, REPORT_B))
    })
    await test.step('a reason the page does not know, or none, keeps the text', async () => {
      replaceReport(
        fixture,
        servedReport(REPORT_A, { in_inbox_since: '2026-11-27T11:00:00Z', in_inbox_reason: 'snoozed' }),
      )
      const older = servedReport(REPORT_B, { kind: 'alert', summary: 'Payment queue depth is above 10,000' })
      delete older.in_inbox_since
      delete older.in_inbox_reason
      replaceReport(fixture, older)
      await page.goto(`/w/demo/inbox?selected=${REPORT_A}`)
      await expect(reportDetail(page).locator(`[data-report-card="${REPORT_A}"]`)).toBeVisible()
      await expect(page.locator('[data-row-reason]')).toHaveCount(0)
      await expect(detail.locator('[data-report-inbox-reason]')).toHaveCount(0)
      await expect(reportRow(page, REPORT_A)).not.toContainText('snoozed')
      await expect(detail).not.toContainText('snoozed')
    })
  })

  test('the selected report reads again after 10 seconds while its fix status is pending, sharing six reads with pending links', async ({
    page,
  }) => {
    await page.clock.install({ time: new Date('2026-11-27T12:00:00Z') })
    await controlWorkspaceChanges(page)
    const fixture = reportsFixture()
    const harness = await serve(page, fixture)
    const fixPending = { fix_task: fixTask, fix_status: fixStatus('unknown', { reason: 'pending', pending: true }) }
    const fixDone = { fix_task: fixTask, fix_status: fixStatus('not_live_yet', { fix_merged: true }) }
    const set = (change: Record<string, unknown>) =>
      replaceReport(fixture, { ...(fixture.reports?.[REPORT_A] as Record<string, unknown>), ...change })
    const reads = () => harness.reportReads.filter((id) => id === REPORT_A).length
    const pause = () => page.evaluate(() => new Promise((resolve) => setTimeout(resolve, 200)))
    const step = async (ms: number, expected: number) => {
      const before = reads()
      await page.clock.fastForward(ms)
      if (expected > 0) await expect.poll(reads).toBe(before + expected)
      await pause()
      expect(reads()).toBe(before + expected)
    }
    // The Inbox answer seeds the card, so the first read is the Inbox's. The
    // workspace stream stays connecting, so no stream frame reads the report.
    const open = async () => {
      const before = reads()
      await page.goto(`/w/demo/inbox?selected=${REPORT_A}`)
      await expect(reportDetail(page).locator(`[data-report-card="${REPORT_A}"]`)).toBeVisible()
      await pause()
      expect(reads()).toBe(before)
    }
    await test.step('pending fix status and pending links share six reads', async () => {
      set({ ...fixPending, links_pending: false })
      await open()
      await expect(reportDetail(page).locator('[data-report-fix-status]')).toHaveText(
        'Fix status: Conveyor is still checking.',
      )
      await step(10_000, 1)
      // Switching to pending links keeps the count.
      set({ ...fixDone, links_pending: true })
      await step(10_000, 1)
      // Both flags read once in each 10 seconds, not twice.
      set({ ...fixPending, links_pending: true })
      await step(10_000, 1)
      set({ ...fixPending, links_pending: false })
      await step(10_000, 1)
      await step(10_000, 1)
      await step(10_000, 1)
      // After the sixth read the status is still pending, and the next
      // 10 seconds have no read. The 60-second read follows.
      await step(10_000, 0)
      await step(40_000, 0)
      await step(10_000, 1)
      await step(10_000, 0)
    })
    await test.step('the 10-second reads stop early when both flags clear', async () => {
      set({ ...fixPending, links_pending: false })
      await open()
      await step(10_000, 1)
      set({ ...fixDone, links_pending: false })
      await step(10_000, 1)
      await step(10_000, 0)
      await step(40_000, 0)
      await step(10_000, 1)
    })
  })

  test('the address selects a report by its ID and one band, and the chips, keys and Back link follow it', async ({
    page,
  }) => {
    const fixture = reportsFixture()
    const harness = await serve(page, fixture)
    const reportCard = (id: string) => reportDetail(page).locator(`[data-report-card="${id}"]`)
    const selected = () => new URL(page.url()).searchParams.get('selected')
    const chips = page.locator('[data-band-chip]')

    await test.step('while the first read loads, each of the four bands has a placeholder', async () => {
      let release = () => {}
      harness.holdInbox = new Promise<void>((resolve) => {
        release = resolve
      })
      await page.goto(`/w/demo/inbox?selected=${REPORT_B}`)
      await expect(page.locator('[data-band-count-placeholder]')).toHaveCount(4)
      await expect(page.locator('[data-inbox-skeleton]')).toBeVisible()
      harness.holdInbox = undefined
      release()
      await expect(page.locator('[data-band-count-placeholder]')).toHaveCount(0)
    })
    await test.step('a link without a band opens the report, also after a reload', async () => {
      await expect(reportCard(REPORT_B)).toBeVisible()
      await expect(reportRow(page, REPORT_B)).toHaveAttribute('aria-current', /.+/)
      await page.reload()
      await expect(reportCard(REPORT_B)).toBeVisible()
    })
    await test.step('each band shows its own items, and every chip keeps the full count', async () => {
      const urgent = '2 urgent'
      for (const view of [
        { chip: 'all', headings: ['Decisions 3', 'Feedback 2'], header: urgent, sections: 2 },
        { chip: 'decisions', headings: ['Decisions 3'], header: urgent, sections: 0 },
        { chip: 'feedback', headings: ['Feedback 2'], header: 'No urgent feedback', sections: 0 },
        { chip: 'blocked', headings: [], header: urgent, sections: 1 },
        { chip: 'automatic', headings: [], header: urgent, sections: 1 },
      ]) {
        await page.locator(`[data-band-chip="${view.chip}"]`).click()
        await expect(page.locator(`[data-band-chip="${view.chip}"]`), view.chip).toHaveAttribute('aria-current', 'page')
        await expect(chips).toHaveText(['Everything', 'Decisions3', 'Feedback2', 'Waiting1', 'Automatic4'])
        await expect(reviewRegion(page), view.chip).toHaveCount(view.headings.length > 0 ? 1 : 0)
        expect(await reviewHeadings(page), view.chip).toEqual(view.headings)
        await expect(page.locator('[data-inbox-summary]'), view.chip).toHaveText(view.header)
        await expect(page.locator('section[aria-label="Blocked"], section[aria-label="Automatic"]')).toHaveCount(
          view.sections,
        )
      }
      await expect(page.locator('[data-inbox-order]')).toHaveText(
        'Decisions first, then feedback, waiting and automatic work. In each band, blockers first, then nearest deadline',
      )
    })
    await test.step('the keys cross the band boundary in Everything and stop at the ends of the rows shown', async () => {
      const walks: { band: string; start: string; keys: string[]; ends: string[] }[] = [
        {
          band: 'all',
          start: 'T-mid',
          keys: ['j', 'j', 'j', 'k', 'ArrowUp', 'ArrowDown'],
          ends: [REPORT_A, REPORT_B, REPORT_B, REPORT_A, 'T-mid', REPORT_A],
        },
        { band: 'feedback', start: REPORT_A, keys: ['k', 'j', 'j'], ends: [REPORT_A, REPORT_B, REPORT_B] },
        { band: 'decisions', start: 'T-mid', keys: ['j', 'k'], ends: ['T-mid', 'T-alpha'] },
      ]
      for (const walk of walks) {
        await page.locator(`[data-band-chip="${walk.band}"]`).click()
        await reportRow(page, walk.start).click()
        await expect(reportRow(page, walk.start)).toHaveAttribute('aria-current', /.+/)
        for (const [index, key] of walk.keys.entries()) {
          await page.keyboard.press(key)
          await expect.poll(selected, `${walk.band} ${index} ${key}`).toBe(walk.ends[index])
          await expect(reportRow(page, walk.ends[index])).toHaveAttribute('aria-current', /.+/)
        }
        // The last move put the focus on the row it selected.
        await expect(reportRow(page, walk.ends[walk.ends.length - 1])).toBeFocused()
      }
    })
    await test.step('on a phone a link opens the report detail, and Back returns to the list shown', async () => {
      await page.setViewportSize({ width: 375, height: 900 })
      for (const view of [
        { band: 'all', id: REPORT_B, back: 'Back to the Inbox', rows: 5 },
        { band: 'feedback', id: REPORT_B, back: 'Back to feedback', rows: 2 },
        { band: 'decisions', id: 'T-mid', back: 'Back to decisions', rows: 3 },
      ]) {
        const { id } = view
        // The address a notification sends opens the first detail, and a
        // click on the row opens the others.
        if (view.band === 'all') await page.goto(`/w/demo/inbox?selected=${id}`)
        else {
          await page.locator(`[data-band-chip="${view.band}"]`).click()
          await reportRow(page, id).click()
        }
        await expect(decisionDetail(page).locator('[data-detail-title]')).toBeFocused()
        await expect(reportRow(page, id)).toBeHidden()
        const back = page.locator('[data-inbox-back]')
        await expect(back).toHaveText(view.back)
        await back.click()
        await expect(decisionRows(page)).toHaveCount(view.rows)
        await expect(reportRow(page, id)).toBeVisible()
        expect(selected()).toBeNull()
        await expect(page.locator('[data-inbox-detail]')).toBeHidden()
      }
      // Every chip stays in view and nothing scrolls sideways, also with
      // counts of three digits.
      const nav = page.getByRole('navigation', { name: 'Inbox bands' })
      const fits = async () => {
        for (const chip of await chips.all()) await expect(chip).toBeInViewport({ ratio: 1 })
        expect(await nav.evaluate((node) => node.scrollWidth - node.clientWidth)).toBeLessThanOrEqual(0)
        expect(
          await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth),
        ).toBeLessThanOrEqual(0)
      }
      await fits()
      // A report past the first page of the read opens in the same way.
      const mid = fixture.items[2]
      const more = Array.from({ length: 120 }, (_, index) => ({
        ...mid,
        task: task(`T-more-${index}`, `More ${index}`),
      }))
      fixture.items.splice(3, 0, ...more)
      const reads = harness.inboxRequests.length
      await page.goto(`/w/demo/inbox?selected=${REPORT_B}`)
      await expect(reportCard(REPORT_B)).toBeVisible()
      expect(harness.inboxRequests.slice(reads)).toContain('?limit=100&offset=100&workspace_id=demo')
      await expect(chips.nth(1)).toHaveText('Decisions123')
      await fits()
    })
  })

  test('closing the selected report records one act, reads the Inbox and the badge again, and selects the next item', async ({
    page,
  }) => {
    const fixture = reportsFixture()
    const harness = await serve(page, fixture, (_request, path) =>
      path === `/v1/feedback-reports/${REPORT_A}/close`
        ? leaveInbox(fixture, REPORT_A, closedChange('Fixed by the last deploy.'))
        : undefined,
    )
    await page.goto(`/w/demo/inbox?selected=${REPORT_A}`)
    const badge = page.getByRole('navigation', { name: 'Primary' }).getByRole('link', { name: /Inbox/ })
    await expect(badge.getByText('5', { exact: true })).toBeVisible()
    const inboxBefore = harness.inboxRequests.length
    const badgeBefore = harness.badgeReads
    await closeSelectedReport(page)
    // The next item in the server's order.
    await expect(decisionDetail(page).locator('[data-detail-title]')).toHaveText('Payment queue depth is above 10,000')
    await expect(page).toHaveURL(new RegExp(`selected=${REPORT_B}`))
    await expect(reportRow(page, REPORT_A)).toHaveCount(0)
    expect(actsSent(harness).map((request) => `${request.method()} ${new URL(request.url()).pathname}`)).toEqual([
      `POST /v1/feedback-reports/${REPORT_A}/close`,
    ])
    expect(actsSent(harness)[0].postDataJSON()).toEqual({ reason: 'Fixed by the last deploy.' })
    await expect.poll(() => harness.inboxRequests.length).toBeGreaterThan(inboxBefore)
    await expect.poll(() => harness.badgeReads).toBeGreaterThan(badgeBefore)
    await expect(badge.getByText('4', { exact: true })).toBeVisible()
  })

  test('an act on the last item selects the one before it in the list shown', async ({ page }) => {
    const fixture = reportsFixture()
    await serve(page, fixture, (_request, path) => {
      const id = path.match(/^\/v1\/feedback-reports\/([^/]+)\/close$/)?.[1]
      return id ? leaveInbox(fixture, id, closedChange('Done.')) : undefined
    })
    await page.goto(`/w/demo/inbox?selected=${REPORT_B}`)
    await closeSelectedReport(page, 'Done.')
    await expect(page).toHaveURL(new RegExp(`selected=${REPORT_A}`))
    await expect(reportDetail(page).locator(`[data-report-card="${REPORT_A}"]`)).toBeVisible()
    // No report is left, so the one before it is the last decision.
    await closeSelectedReport(page, 'Done.')
    await expect(page).toHaveURL(/selected=T-mid/)
    await expect(decisionDetail(page).locator('[data-detail-title]')).toHaveText('Mid item without a deadline')
    expect(await reviewHeadings(page)).toEqual(['Decisions 3'])

    // The Feedback view never moves to a decision that it does not show.
    const only = reportsFixture().items.filter((item) => item.kind === 'feedback_report')[0]
    fixture.items.splice(3, 0, only)
    fixture.reports = { ...fixture.reports, [REPORT_A]: only.report as Record<string, unknown> }
    await page.goto(`/w/demo/inbox?band=feedback&selected=${REPORT_A}`)
    await closeSelectedReport(page, 'Done.')
    await expect(page.locator('[data-no-decisions]')).toContainText('No feedback is waiting.')
    expect(new URL(page.url()).searchParams.get('selected')).toBeNull()
    await expect(page.locator('[data-band-chip="decisions"]')).toHaveText('Decisions3')
  })

  test('when the last item goes, the Inbox shows the empty state', async ({ page }) => {
    const fixture = reportsFixture()
    fixture.items = fixture.items.filter(
      (item) => item.kind === 'feedback_report' && (item.report as { id: string }).id === REPORT_A,
    )
    fixture.operatorDecisions = 1
    await serve(page, fixture, (_request, path) =>
      path === `/v1/feedback-reports/${REPORT_A}/close`
        ? leaveInbox(fixture, REPORT_A, closedChange('Done.'))
        : undefined,
    )
    await page.goto('/w/demo/inbox')
    await closeSelectedReport(page, 'Done.')
    await expect(page.locator('[data-no-decisions]')).toContainText("You're clear")
    await expect(page.locator('[data-inbox-summary]')).toHaveText('Nothing needs you right now.')
  })

  test('an unknown answer reads the report again, never sends the act again, and resolves nothing', async ({
    page,
  }) => {
    const fixture = reportsFixture()
    const harness = await serve(page, fixture, (_request, path) =>
      path === `/v1/feedback-reports/${REPORT_A}/close` ? { status: 500, error: 'internal' } : undefined,
    )
    await page.goto(`/w/demo/inbox?selected=${REPORT_A}`)
    const readsBefore = harness.reportReads.length
    await closeSelectedReport(page)
    const detail = reportDetail(page)
    await expect(detail.locator('[data-report-act-error]')).toContainText(
      'Conveyor does not know whether it recorded this. Conveyor read the report again.',
    )
    expect(harness.reportReads.length).toBeGreaterThan(readsBefore)
    expect(harness.reportReads.slice(readsBefore).every((id) => id === REPORT_A)).toBe(true)
    await expect(detail.locator(`[data-report-card="${REPORT_A}"]`)).toBeVisible()
    await expect(page).toHaveURL(new RegExp(`selected=${REPORT_A}`))
    expect(actsSent(harness)).toHaveLength(1)
  })

  test('no Inbox key records an act on a selected report', async ({ page }) => {
    const fixture = reportsFixture()
    for (const id of [REPORT_A, REPORT_B]) {
      // A report with a possible link shows every control of an open report.
      replaceReport(
        fixture,
        servedReport(id, {
          links: [
            { id: `lnk-${id}`, state: 'possible', task: { id: 'T-cause', title: 'Cause', crate: null }, evidence: [] },
          ],
        }),
      )
    }
    // Task decisions for the action key, listed after the other decisions and
    // before the reports. Choices stand in the order the server lists them.
    const head = 'feedfacecafebeef00112233445566778899aabb'
    const pull = { url: 'https://github.com/acme/conveyor/pull/88', number: 88, repository: 'acme/conveyor' }
    const mergeable = { merge_readiness: { state: 'MERGEABLE', head_sha: head, number: pull.number, url: pull.url } }
    const dialog = page.getByRole('dialog')
    const cancelDialog = async () => {
      await dialog.getByRole('button', { name: 'Cancel' }).click()
      await expect(dialog).toHaveCount(0)
    }
    interface KeyRow {
      id: string
      title: string
      kind: string
      state: string
      choices: [id: string, label: string, route: string][]
      details?: Record<string, unknown>
      activity: Record<string, unknown>
      // Text that only the loaded context shows.
      loaded: string
      // The button the key takes, or null.
      key: string | null
      press: KeyPress
      // The button act that follows the press, and all requests of the row.
      finish: () => Promise<void>
      requests: string[]
    }
    const rows: KeyRow[] = [
      {
        id: 'T-only-ends',
        title: 'Parked with no way back',
        kind: 'parked',
        state: 'parked',
        choices: [
          ['close', 'Close', 'close'],
          ['start_over', 'Start over', 'restart'],
        ],
        activity: {
          events: [
            {
              id: 1,
              task_id: 'T-only-ends',
              kind: 'triage.completed',
              actor_id: 'system',
              actor_role: 'system',
              payload: { route: 'parked', summary: 'The request names no repository to change.' },
              at: proposedAt,
            },
          ],
        },
        loaded: 'The request names no repository to change.',
        key: null,
        press: { clicks: [], dialogs: [], sends: [] },
        finish: async () => {
          await decisionDetail(page).getByRole('button', { name: 'Start over', exact: true }).click()
          await expect(page.getByRole('dialog', { name: 'Start over' })).toBeVisible()
          await cancelDialog()
        },
        requests: [],
      },
      {
        id: 'T-approve-first',
        title: 'Approval listed before the merge',
        kind: 'merge_approval',
        state: 'awaiting_human',
        choices: [
          ['approve', 'Approve only', 'review'],
          ['merge', 'Merge', 'merge'],
        ],
        activity: mergeable,
        loaded: 'Ready to merge at reviewed head feedfac',
        key: 'Approve only',
        press: { clicks: ['Approve only'], dialogs: [], sends: ['POST /v1/tasks/T-approve-first/review'] },
        finish: async () => {
          await expect(decisionRows(page).filter({ hasText: 'Approval listed before the merge' })).toHaveCount(0)
          expect(harness.posts.at(-1)?.postDataJSON()).toMatchObject({ action: 'approve' })
        },
        requests: ['POST /v1/tasks/T-approve-first/review'],
      },
      {
        id: 'T-merge-first',
        title: 'Merge listed first',
        kind: 'merge_approval',
        state: 'awaiting_human',
        choices: [
          ['merge', 'Merge', 'merge'],
          ['approve', 'Approve only', 'review'],
        ],
        activity: mergeable,
        loaded: 'Ready to merge at reviewed head feedfac',
        key: 'Merge',
        press: { clicks: ['Merge'], dialogs: ['Confirm merge'], sends: [] },
        finish: async () => {
          const confirm = page.getByRole('dialog', { name: 'Confirm merge' })
          await expect(confirm.locator(`[data-confirm-head="${head}"]`)).toBeVisible()
          await expect(confirm.locator('[data-confirm-merge]')).toBeEnabled()
          expect(harness.posts.filter((request) => request.url().includes('/T-merge-first/'))).toHaveLength(0)
          await confirm.locator('[data-confirm-merge]').click()
          await expect(decisionRows(page).filter({ hasText: 'Merge listed first' })).toHaveCount(0)
          await expect(dialog).toHaveCount(0)
        },
        requests: ['POST /v1/tasks/T-merge-first/merge'],
      },
      {
        id: 'T-check-hold',
        title: 'Merge held by a failed check',
        kind: 'check_hold',
        state: 'approved',
        choices: [
          ['merge', 'Merge', 'merge'],
          ['request_changes', 'Request changes…', 'request-changes'],
          ['close', 'Close…', 'close'],
        ],
        details: { checks: [{ name: 'integration-suite', state: 'failure', url: 'https://github.com/acme/run/1' }] },
        activity: mergeable,
        loaded: 'integration-suite',
        key: null,
        press: { clicks: [], dialogs: [], sends: [] },
        finish: async () => {
          await decisionDetail(page).getByRole('button', { name: 'Merge', exact: true }).click()
          const confirm = page.getByRole('dialog', { name: 'Confirm merge' })
          await expect(confirm.locator('[data-confirm-checks]')).toContainText('integration-suite')
          await cancelDialog()
        },
        requests: [],
      },
    ]
    fixture.activity = {}
    for (const row of rows) {
      const action = {
        kind: row.kind,
        label: row.title,
        actor: 'operator',
        judgment: true,
        summary: row.title,
        deadline: null,
      }
      const pullRequest = row.kind === 'parked' ? {} : { pull_request: pull }
      const stated = task(row.id, row.title, row.state)
      const reports = fixture.items.findIndex((item) => item.band === 'feedback')
      fixture.items.splice(reports, 0, { band: 'decisions', task: stated, next_action: action, ...pullRequest })
      fixture.actions[row.id] = {
        ...action,
        choices: row.choices.map(([id, label, route]) => ({
          ...choice(id, label, `/v1/tasks/${row.id}/${route}`),
          capability: 'operate_gates',
        })),
        details: row.details ?? {},
      }
      fixture.activity[row.id] = {
        task: stated,
        events: [],
        jobs: [],
        work_orders: [],
        interventions: [],
        ...row.activity,
      }
    }
    // A recorded approval or merge takes the task out of the Inbox.
    const harness = await serve(page, fixture, (_request, path) => {
      const id = path.match(/^\/v1\/tasks\/([^/]+)\/(review|merge)$/)?.[1]
      fixture.items = fixture.items.filter((item) => !id || item.task?.id !== id)
      return undefined
    })
    await page.goto(`/w/demo/inbox?selected=${REPORT_A}`)
    const detail = reportDetail(page)
    await expect(detail.getByRole('button', { name: /Confirm the link/ })).toBeVisible()
    for (const key of ['c', 'r', 'd', 'Enter', 'Space', 'Delete', 'Backspace', 'x', 'a', 'm']) {
      await page.keyboard.press(key)
    }
    await expect(detail.locator('[data-shortcut]')).toHaveCount(0)
    // j and k still move the selection.
    await page.keyboard.press('j')
    await expect(detail.locator(`[data-report-card="${REPORT_B}"]`)).toBeVisible()
    await page.keyboard.press('k')
    await expect(detail.locator(`[data-report-card="${REPORT_A}"]`)).toBeVisible()
    expect(harness.posts).toHaveLength(0)

    // The same key on task decisions. The rows where it acts prove that a
    // press reaches the handler in the rows where it must do nothing.
    await watchActionKey(page)
    for (const row of rows) {
      await test.step(row.title, async () => {
        const decision = await select(page, row.title)
        await expect(decision).toHaveAttribute('data-inbox-item', row.id)
        await expect(decision).toBeVisible()
        await expect(decision).toContainText(row.loaded)
        for (const [, label] of row.choices) {
          const button = decision.getByRole('button', { name: label, exact: true })
          await expect(button).toBeVisible()
          await expect(button).toBeEnabled()
        }
        const bound = await keyedButtons(decision)
        const before = harness.posts.length
        const press = await pressActionKey(page)
        // A dialog the key must not open can need another read before it shows.
        if (press.clicks.join() !== row.press.clicks.join()) await expect(dialog).toBeVisible()
        expect(press, `${row.title}: what the key did`).toEqual(row.press)
        await row.finish()
        expect(
          harness.posts.slice(before).map((request) => `${request.method()} ${new URL(request.url()).pathname}`),
        ).toEqual(row.requests)
        const buttons = row.key === null ? [] : [row.key]
        expect(bound).toEqual({ keyed: buttons, hinted: buttons, mergeFooter: row.key === 'Merge' })
      })
    }
  })
})

// The order of events on the Inbox page for a selected report. The report
// follows the decisions: T-zeta, T-alpha, T-mid, report A, report B. Its next
// surviving neighbour in the order the person saw is report B; the
// stale-selection fallback is the first item, T-zeta; the selection a person
// makes meanwhile is T-alpha. Every act request waits until the `answer` step.
type OrderStep = 'send' | 'answer 200' | 'answer 409'
type OrderEnd = 'neighbour' | 'fallback'

// Two rows of the order of events: the first successful close and the close
// that someone else made first. Each row is its own test.
async function runOrderRow(page: Page, row: { steps: OrderStep[]; end: OrderEnd }) {
  const stream = await controlWorkspaceChanges(page)
  const fixture = reportsFixture()
  let answer: Record<string, unknown> | undefined
  const harness = await serve(page, fixture, () => answer)
  let release = () => {}
  harness.holdPosts = new Promise<void>((resolve) => {
    release = resolve
  })
  await page.goto(`/w/demo/inbox?selected=${REPORT_A}`)
  await expect(reportDetail(page).locator(`[data-report-card="${REPORT_A}"]`)).toBeVisible()
  await stream.ready()
  const left = () => !fixture.items.some((item) => (item.report as { id?: string } | undefined)?.id === REPORT_A)
  const removeA = () => {
    if (!left()) leaveInbox(fixture, REPORT_A, closedChange('Fixed.'))
  }
  const settle = async (body: Record<string, unknown>) => {
    answer = body
    release()
    await expect.poll(() => actsSent(harness).length).toBe(1)
  }
  for (const step of row.steps) {
    switch (step) {
      case 'send':
        await closeSelectedReport(page, 'Fixed.')
        await expect.poll(() => actsSent(harness).length).toBe(1)
        break
      case 'answer 200':
        removeA()
        await settle({ ...(fixture.reports?.[REPORT_A] as Record<string, unknown>) })
        break
      case 'answer 409':
        removeA()
        await settle({ status: 409, error: 'report_closed', message: 'The report is closed.' })
        break
    }
  }
  const title = decisionDetail(page).locator('[data-detail-title]')
  switch (row.end) {
    case 'neighbour':
      await expect(page).toHaveURL(new RegExp(`selected=${REPORT_B}`))
      await expect(title).toHaveText('Payment queue depth is above 10,000')
      break
    case 'fallback':
      await expect(reportRow(page, REPORT_A)).toHaveCount(0)
      await expect(title).toHaveText('Zeta plan everyone waits on')
      await expect(page).toHaveURL(new RegExp(`selected=${REPORT_A}`))
      break
  }
  // The page never sends an act again by itself.
  expect(actsSent(harness)).toHaveLength(1)
}

test.describe('the order of events for a selected report', () => {
  test('send, answer 200 → neighbour', async ({ page }) => {
    await runOrderRow(page, { steps: ['send', 'answer 200'], end: 'neighbour' })
  })

  test('send, answer 409 → fallback', async ({ page }) => {
    await runOrderRow(page, { steps: ['send', 'answer 409'], end: 'fallback' })
  })
})

// The rule for the selection after an act on a report, line by line (see
// `ReportHold` in web/src/pages/inbox.tsx). The list is T-zeta, T-alpha,
// T-mid, report A, report B unless a case says otherwise; report A is
// selected and closed.
test.describe('the selection rule after an act on a report', () => {
  type Setup = {
    stream: Awaited<ReturnType<typeof controlWorkspaceChanges>>
    fixture: Fixture
    harness: Harness
    // The served report the server answers an act with, by path.
    answer: Record<string, () => Record<string, unknown>>
  }
  const without = (fixture: Fixture, keys: string[]) => {
    fixture.items = fixture.items.filter((item) => {
      const key = (item.report as { id?: string } | undefined)?.id ?? item.task?.id ?? ''
      return (item.band !== 'decisions' && item.band !== 'feedback') || !keys.includes(key)
    })
  }
  async function start(page: Page, arrange?: (fixture: Fixture) => void): Promise<Setup> {
    const stream = await controlWorkspaceChanges(page)
    const fixture = reportsFixture()
    arrange?.(fixture)
    const answer: Setup['answer'] = {
      [`/v1/feedback-reports/${REPORT_A}/close`]: () => ({
        ...(fixture.reports?.[REPORT_A] as Record<string, unknown>),
        ...closedChange('Fixed.'),
      }),
    }
    const harness = await serve(page, fixture, (_request, path) => answer[path]?.())
    await page.goto(`/w/demo/inbox?selected=${REPORT_A}`)
    await expect(reportDetail(page).locator(`[data-report-card="${REPORT_A}"]`)).toBeVisible()
    // The stream's ready frame reads the Inbox once; wait for that read so it
    // answers before the case changes the fixture.
    const reads = harness.inboxRequests.length
    await stream.ready()
    await expect.poll(() => harness.inboxRequests.length).toBeGreaterThan(reads)
    await expect(reportRow(page, REPORT_A)).toHaveCount(1)
    return { stream, fixture, harness, answer }
  }
  // Sends the close and waits for its 200; the Inbox read the answer starts
  // answers from the fixture as `beforeRead` leaves it.
  async function close(page: Page, setup: Setup, beforeRead: (fixture: Fixture) => void) {
    const reads = setup.harness.inboxRequests.length
    beforeRead(setup.fixture)
    await closeSelectedReport(page, 'Fixed.')
    await expect.poll(() => actsSent(setup.harness).length).toBe(1)
    await expect.poll(() => setup.harness.inboxRequests.length).toBeGreaterThan(reads)
  }
  const title = (page: Page) => decisionDetail(page).locator('[data-detail-title]')
  const frame = async (setup: Setup) => {
    const before = setup.harness.inboxRequests.length
    await setup.stream.activity()
    await expect.poll(() => setup.harness.inboxRequests.length).toBeGreaterThan(before)
  }

  // Line 3, the reviewer's case: the answer comes before the refresh, and
  // the refresh lists neither the report nor the next item.
  test('line 3: the deciding read drops the report and the next item, so the next surviving item is selected', async ({
    page,
  }) => {
    const third = servedReport(REPORT_C, { summary: 'Search index is stale' })
    const setup = await start(page, (fixture) => {
      const last = fixture.items.findLastIndex((item) => item.band === 'feedback')
      fixture.items.splice(last + 1, 0, reportItem(third, '2026-11-27T11:45:00Z'))
      fixture.reports = { ...fixture.reports, [REPORT_C]: third }
    })
    await close(page, setup, (fixture) => without(fixture, [REPORT_A, REPORT_B]))
    await expect(page).toHaveURL(new RegExp(`selected=${REPORT_C}`))
    await expect(reportDetail(page).locator(`[data-report-card="${REPORT_C}"]`)).toBeVisible()
  })

  // Lines 2, 4 and 5: while the deciding read is on its way the report stays
  // selected and in view; a selection or a band chosen then stays.
  test('lines 2, 4 and 5: nothing moves until the deciding read, and a selection or band chosen meanwhile stays', async ({
    page,
  }) => {
    const setup = await start(page)
    let release = () => {}
    setup.harness.holdInbox = new Promise<void>((resolve) => {
      release = resolve
    })
    const reads = setup.harness.inboxRequests.length
    without(setup.fixture, [REPORT_A])
    await closeSelectedReport(page, 'Fixed.')
    await expect.poll(() => actsSent(setup.harness).length).toBe(1)
    await expect.poll(() => setup.harness.inboxRequests.length).toBeGreaterThan(reads)
    // The act has answered 200 and the read is on its way: the report stays.
    await expect(page).toHaveURL(new RegExp(`selected=${REPORT_A}`))
    await expect(reportDetail(page).locator(`[data-report-card="${REPORT_A}"]`)).toBeVisible()
    await select(page, 'Alpha agent question')
    setup.harness.holdInbox = undefined
    release()
    await expect(reportRow(page, REPORT_A)).toHaveCount(0)
    await expect(page).toHaveURL(/selected=T-alpha/)
    await expect(title(page)).toHaveText('Alpha agent question')

    // The same for a band chosen during the read, after an act on a report
    // and after an act on a task. The switch ends the rule: the first item of
    // the chosen band shows, and the address keeps the old selection.
    for (const row of [
      {
        selected: REPORT_B,
        act: () => closeSelectedReport(page, 'Fixed.'),
        band: 'decisions',
        shows: 'Zeta plan everyone waits on',
      },
      {
        selected: 'T-zeta',
        act: () => decisionDetail(page).getByRole('button', { name: 'Approve plan' }).click(),
        band: 'feedback',
        shows: 'Search index is stale',
      },
    ]) {
      const third = servedReport(REPORT_C, { summary: 'Search index is stale' })
      if (row.selected === 'T-zeta') {
        const last = setup.fixture.items.findLastIndex((item) => item.band === 'decisions')
        setup.fixture.items.splice(last + 1, 0, reportItem(third, '2026-11-27T11:45:00Z'))
        setup.fixture.reports = { ...setup.fixture.reports, [REPORT_C]: third }
      }
      await page.goto(`/w/demo/inbox?selected=${row.selected}`)
      await expect(reportRow(page, row.selected)).toHaveAttribute('aria-current', /.+/)
      setup.answer[`/v1/feedback-reports/${REPORT_B}/close`] = () => ({
        ...(setup.fixture.reports?.[REPORT_B] as Record<string, unknown>),
        ...closedChange('Fixed.'),
      })
      setup.harness.holdInbox = new Promise<void>((resolve) => {
        release = resolve
      })
      const [posts, before] = [setup.harness.posts.length, setup.harness.inboxRequests.length]
      without(setup.fixture, [row.selected])
      await row.act()
      await expect.poll(() => setup.harness.posts.length).toBe(posts + 1)
      await expect.poll(() => setup.harness.inboxRequests.length).toBeGreaterThan(before)
      await page.locator(`[data-band-chip="${row.band}"]`).click()
      await expect(title(page)).toHaveText(row.shows)
      setup.harness.holdInbox = undefined
      release()
      // The count of the band that lost its item shows that the read arrived.
      await expect(page.locator(`[data-band-chip="${row.band === 'feedback' ? 'decisions' : 'feedback'}"]`)).toHaveText(
        row.band === 'feedback' ? 'Decisions2' : 'Feedback0',
      )
      await expect(title(page)).toHaveText(row.shows)
      expect(new URL(page.url()).searchParams.get('selected')).toBe(row.selected)
    }
  })

  // Line 2: reads after the answer that still list the report keep it
  // selected, however many there are (the response memo can serve the same
  // list for a while); the first list that drops it decides. Each listed
  // read shows a new title for report B, so the case waits until the page
  // has applied that read.
  const retitleB = (fixture: Fixture, summary: string) => {
    fixture.items = fixture.items.map((item) =>
      (item.report as { id?: string } | undefined)?.id === REPORT_B
        ? { ...item, report: { ...(item.report as Record<string, unknown>), summary } }
        : item,
    )
  }
  // component-next-action v18 invariant 37: "An act on a feedback report
  // that the server answers with 200 counts as resolving, also when it
  // changed nothing because the same act was already recorded." The
  // reviewer's sequence: another tab confirms report A's possible link
  // first, the Inbox reads still list the report, this stale card sends the
  // same confirmation, and the server answers 200 with the served report as
  // already recorded. (A closed report refuses every act but reopening with
  // 409, so a repeated close is a refusal, not a 200.)
  test('an accepted act that changed nothing counts as resolving: the read that drops the report selects the next item, not the first item', async ({
    page,
  }) => {
    const possible = {
      id: `lnk-${REPORT_A}`,
      state: 'possible',
      task: { id: 'T-cause', title: 'Cause', crate: null },
      evidence: [],
    }
    const setup = await start(page, (fixture) =>
      replaceReport(fixture, { ...(fixture.reports?.[REPORT_A] as Record<string, unknown>), links: [possible] }),
    )
    const confirmedElsewhere = {
      ...(setup.fixture.reports?.[REPORT_A] as Record<string, unknown>),
      links: [{ ...possible, state: 'confirmed', confirmed_by: 'usr_other', confirmed_at: '2026-11-27T11:40:00Z' }],
    }
    setup.fixture.reports = { ...setup.fixture.reports, [REPORT_A]: confirmedElsewhere }
    setup.answer[`/v1/feedback-reports/${REPORT_A}/links`] = () => confirmedElsewhere
    // A new title for report B shows when the page has applied the read the
    // 200 starts, which still lists report A.
    retitleB(setup.fixture, 'Payment queue after the act')
    const reads = setup.harness.inboxRequests.length
    await reportDetail(page)
      .getByRole('button', { name: /Confirm the link/ })
      .click()
    await expect.poll(() => actsSent(setup.harness).length).toBe(1)
    expect(new URL(actsSent(setup.harness)[0].url()).pathname).toBe(`/v1/feedback-reports/${REPORT_A}/links`)
    await expect.poll(() => setup.harness.inboxRequests.length).toBeGreaterThan(reads)
    await expect(reportRow(page, REPORT_B).locator('[data-row-title]')).toHaveText('Payment queue after the act')
    await expect(reportRow(page, REPORT_A)).toHaveCount(1)
    await expect(page).toHaveURL(new RegExp(`selected=${REPORT_A}`))
    without(setup.fixture, [REPORT_A])
    await frame(setup)
    await expect(reportRow(page, REPORT_A)).toHaveCount(0)
    await expect(page).toHaveURL(new RegExp(`selected=${REPORT_B}`))
    await expect(title(page)).toHaveText('Payment queue after the act')
  })

  // The other half of invariant 37: a cancelled act sends nothing and
  // resolves nothing, so a report that then leaves through someone else's
  // act is a stale selection and the first item shows.
  test('a cancelled act resolves nothing: the report leaving afterwards falls back to the first item', async ({
    page,
  }) => {
    const setup = await start(page)
    const detail = reportDetail(page)
    await detail.getByRole('button', { name: 'Close report' }).click()
    await detail.getByLabel('Reason to close the report').fill('Fixed.')
    await detail.locator('form').getByRole('button', { name: 'Cancel' }).click()
    await expect(detail.getByLabel('Reason to close the report')).toHaveCount(0)
    expect(actsSent(setup.harness)).toHaveLength(0)
    leaveInbox(setup.fixture, REPORT_A, closedChange('Closed in another tab.'))
    await frame(setup)
    await expect(reportRow(page, REPORT_A)).toHaveCount(0)
    await expect(title(page)).toHaveText('Zeta plan everyone waits on')
    expect(actsSent(setup.harness)).toHaveLength(0)

    // A refresh that takes the last decision away keeps the focus on the
    // feedback row that a person reached by keyboard or click.
    await reportRow(page, REPORT_B).click()
    await expect(reportRow(page, REPORT_B)).toBeFocused()
    expect(await reviewHeadings(page)).toEqual(['Decisions 3', 'Feedback 1'])
    without(setup.fixture, ['T-zeta', 'T-alpha', 'T-mid'])
    await frame(setup)
    await expect.poll(() => reviewHeadings(page)).toEqual(['Feedback 1'])
    await expect(reportRow(page, REPORT_B)).toBeFocused()
  })
})

// The same rule for a task and a document proposal, case by case
// (component-next-action v19 invariant 37; req-operator-next-action AC-2.10).
// The page keeps it on an older path than `ReportHold`: the `acted` mark in
// web/src/pages/inbox.tsx. The decisions mix both kinds in an order that is
// not alphabetical. The first row, T-zeta, is the stale-selection fallback,
// which leaves the old address in the URL; a neighbour the rule selects is
// written into the URL. Each step runs on its own page over fresh mocked
// state.
const selectionTitles: Record<string, string> = {
  'T-zeta': 'Zeta plan everyone waits on',
  'requirement:req-omega:2': 'Omega requirement',
  'T-alpha': 'Alpha plan',
  'requirement:req-beta:1': 'Beta requirement',
  'T-mid': 'Mid plan',
  'requirement:req-kappa:3': 'Kappa requirement',
  'T-gamma': 'Gamma plan',
}

function selectionFixture(): Fixture {
  const items: Fixture['items'] = []
  const actions: Fixture['actions'] = {}
  const documents: NonNullable<Fixture['documents']> = {}
  for (const [key, title] of Object.entries(selectionTitles)) {
    const [tier, id, version] = key.split(':')
    if (!id) {
      items.push({
        band: 'decisions',
        task: task(key, title),
        next_action: {
          kind: 'plan_approval',
          label: 'Approve the plan',
          actor: 'operator',
          judgment: true,
          summary: 'The plan is ready.',
        },
      })
      actions[key] = {
        kind: 'plan_approval',
        label: 'Approve the plan',
        actor: 'operator',
        judgment: true,
        summary: 'The plan is ready.',
        choices: [
          choice('approve', 'Approve plan', `/v1/tasks/${key}/spec/review`),
          choice('reject', 'Reject plan', `/v1/tasks/${key}/spec/review`),
        ],
        deadline: null,
        details: { gate_kind: 'spec' },
      }
      continue
    }
    items.push({
      band: 'decisions',
      kind: 'document_proposal',
      label: 'Requirement proposal',
      proposal: {
        id,
        title,
        tier,
        version: Number(version),
        origin_type: 'operator',
        proposed_at: proposedAt,
        age_seconds: 3600,
      },
    })
    documents[`/v1/requirements/${id}`] = versionView('requirement', id, null, Number(version))
  }
  return { operatorDecisions: items.length, items, actions, documents }
}

const selectionKey = (item: Fixture['items'][number]) => {
  const proposal = item.proposal as { id: string; tier: string; version: number } | undefined
  return proposal ? `${proposal.tier}:${proposal.id}:${proposal.version}` : (item.task?.id ?? '')
}
const withoutDecisions = (fixture: Fixture, keys: string[]) => {
  fixture.items = fixture.items.filter((item) => !keys.includes(selectionKey(item)))
}

test('the selection rule after an act on a task or a document proposal', async ({ context }) => {
  test.setTimeout(240_000)
  // For each kind: the acted item, its next item, the step past a next item
  // that left elsewhere, the step back when every later item and the
  // previous one left elsewhere, the previous item when it is last, and a row
  // the person selects meanwhile. Each expected row differs from the first.
  const kinds = [
    {
      name: 'task',
      acted: 'T-mid',
      actPath: '/v1/tasks/T-mid/spec/review',
      // A refused choice shows the server's message.
      refused: 'The item changed before your act.',
      next: 'requirement:req-kappa:3',
      skip: { gone: ['requirement:req-kappa:3'], selects: 'T-gamma' },
      back: { gone: ['requirement:req-kappa:3', 'T-gamma', 'requirement:req-beta:1'], selects: 'T-alpha' },
      previous: 'requirement:req-beta:1',
      alternate: 'requirement:req-omega:2',
      act: (page: Page) => decisionDetail(page).getByRole('button', { name: 'Approve plan' }).click(),
      cancel: async (page: Page) => {
        await decisionDetail(page).getByRole('button', { name: 'Reject plan' }).click()
        const note = decisionDetail(page).getByRole('textbox', { name: 'Rejection note' })
        await note.fill('Not this one.')
        await decisionDetail(page).getByRole('button', { name: 'Cancel' }).click()
        await expect(note).toHaveCount(0)
      },
    },
    {
      name: 'proposal',
      acted: 'requirement:req-beta:1',
      actPath: '/v1/requirements/req-beta/versions/1/confirm',
      // A refused version confirm states its own conflict sentence.
      refused: 'This requirement changed while you were reviewing it.',
      next: 'T-mid',
      skip: { gone: ['T-mid'], selects: 'requirement:req-kappa:3' },
      back: { gone: ['T-mid', 'requirement:req-kappa:3', 'T-gamma', 'T-alpha'], selects: 'requirement:req-omega:2' },
      previous: 'T-alpha',
      alternate: 'T-gamma',
      act: (page: Page) =>
        decisionDetail(page).locator('[data-decision-footer]').getByRole('button', { name: 'Confirm' }).click(),
      cancel: async (page: Page) => {
        await decisionDetail(page).locator('[data-decision-footer]').getByRole('button', { name: 'Dismiss' }).click()
        const dialog = page.getByRole('dialog')
        await expect(dialog).toContainText('Dismiss version 1?')
        await dialog.getByRole('button', { name: 'Cancel' }).click()
        await expect(dialog).toHaveCount(0)
      },
    },
  ]
  const fallback = 'T-zeta'

  type Case = {
    page: Page
    fixture: Fixture
    harness: Harness
    acts: () => number
    // The next Inbox read waits until the returned release runs.
    hold: () => () => void
    // One stream frame and the Inbox read it starts.
    frame: () => Promise<void>
  }
  const address = (page: Page) => new URL(page.url()).searchParams.get('selected')
  const title = (page: Page) => decisionDetail(page).locator('[data-detail-title]')
  const row = (page: Page, key: string) => page.locator(`[data-inbox-row="${key}"]`)
  // The rule selected `key`: the URL names it, its row is current, and the
  // detail shows it.
  const expectSelected = async (page: Page, key: string) => {
    await expect.poll(() => address(page)).toBe(key)
    await expect(row(page, key)).toHaveAttribute('aria-current', /.+/)
    await expect(title(page)).toHaveText(selectionTitles[key])
  }
  // The item left without counting as resolved: the URL keeps its address and
  // the first row shows.
  const expectFallback = async (page: Page, acted: string) => {
    await expect(row(page, acted)).toHaveCount(0)
    await expect(row(page, fallback)).toHaveAttribute('aria-current', /.+/)
    await expect(title(page)).toHaveText(selectionTitles[fallback])
    expect(address(page)).toBe(acted)
  }
  // Runs one case on a new page with the acted item selected. `answer` is the
  // act's answer: `resolve` removes keys from the fixture before the read the
  // act starts, `refuse` answers 409.
  async function inCase(
    kind: (typeof kinds)[number],
    options: { arrange?: (fixture: Fixture) => void; answer?: { resolve: string[] } | 'refuse' },
    run: (setup: Case) => Promise<void>,
  ) {
    const page = await context.newPage()
    const releases: (() => void)[] = []
    try {
      await installBoundedDetail(page)
      const stream = await controlWorkspaceChanges(page)
      const fixture = selectionFixture()
      options.arrange?.(fixture)
      const harness = await serve(page, fixture, (_request, path) => {
        if (path !== kind.actPath) return undefined
        if (options.answer === 'refuse')
          return { status: 409, error: 'conflict', message: 'The item changed before your act.' }
        if (options.answer) withoutDecisions(fixture, options.answer.resolve)
        return undefined
      })
      await page.goto(`/w/demo/inbox?selected=${encodeURIComponent(kind.acted)}`)
      await expect(title(page)).toHaveText(selectionTitles[kind.acted])
      const reads = harness.inboxRequests.length
      await stream.ready()
      await expect.poll(() => harness.inboxRequests.length).toBeGreaterThan(reads)
      await expect(row(page, kind.acted)).toHaveAttribute('aria-current', /.+/)
      await run({
        page,
        fixture,
        harness,
        acts: () => harness.posts.filter((request) => new URL(request.url()).pathname === kind.actPath).length,
        hold: () => {
          let release = () => {}
          harness.holdInbox = new Promise<void>((resolve) => {
            release = () => {
              harness.holdInbox = undefined
              resolve()
            }
          })
          releases.push(release)
          return release
        },
        frame: async () => {
          const before = harness.inboxRequests.length
          await stream.activity()
          await expect.poll(() => harness.inboxRequests.length).toBeGreaterThan(before)
        },
      })
    } finally {
      for (const release of releases) release()
      await page.close()
    }
  }
  // Acts and waits for the act and the Inbox read it starts.
  const actAndRead = async (kind: (typeof kinds)[number], setup: Case) => {
    const reads = setup.harness.inboxRequests.length
    await kind.act(setup.page)
    await expect.poll(setup.acts).toBe(1)
    await expect.poll(() => setup.harness.inboxRequests.length).toBeGreaterThan(reads)
  }

  for (const kind of kinds) {
    const resolved = { resolve: [kind.acted] }
    await test.step(`${kind.name}: a resolved middle item selects the next item`, () =>
      inCase(kind, { answer: resolved }, async (setup) => {
        await actAndRead(kind, setup)
        await expectSelected(setup.page, kind.next)
        expect(setup.acts()).toBe(1)
      }))

    await test.step(`${kind.name}: a resolved last item selects the previous item`, () =>
      inCase(
        kind,
        {
          answer: resolved,
          arrange: (fixture) => {
            const order = fixture.items.map(selectionKey)
            withoutDecisions(fixture, order.slice(order.indexOf(kind.acted) + 1))
          },
        },
        async (setup) => {
          await actAndRead(kind, setup)
          await expectSelected(setup.page, kind.previous)
        },
      ))

    await test.step(`${kind.name}: reads that still list the item keep it, and the first read without it decides`, () =>
      inCase(kind, { answer: { resolve: [] } }, async (setup) => {
        // The read the act starts still lists the item and retitles T-zeta,
        // so the case knows when the page has applied it.
        setup.fixture.items = setup.fixture.items.map((item) =>
          item.task?.id === fallback ? { ...item, task: { ...item.task, title: 'Zeta plan, read again' } } : item,
        )
        await actAndRead(kind, setup)
        await expect(row(setup.page, fallback).locator('[data-row-title]')).toHaveText('Zeta plan, read again')
        await expect(row(setup.page, kind.acted)).toHaveCount(1)
        expect(address(setup.page)).toBe(kind.acted)
        await expect(title(setup.page)).toHaveText(selectionTitles[kind.acted])
        withoutDecisions(setup.fixture, [kind.acted])
        await setup.frame()
        await expectSelected(setup.page, kind.next)
      }))

    await test.step(`${kind.name}: when the next item left elsewhere, the next surviving item is selected`, () =>
      inCase(kind, { answer: { resolve: [kind.acted, ...kind.skip.gone] } }, async (setup) => {
        await actAndRead(kind, setup)
        await expectSelected(setup.page, kind.skip.selects)
      }))

    await test.step(`${kind.name}: when every later item left elsewhere, the nearest surviving earlier item is selected`, () =>
      inCase(kind, { answer: { resolve: [kind.acted, ...kind.back.gone] } }, async (setup) => {
        await actAndRead(kind, setup)
        await expectSelected(setup.page, kind.back.selects)
      }))

    await test.step(`${kind.name}: a row the person selects before the deciding read stays selected`, () =>
      inCase(kind, { answer: resolved }, async (setup) => {
        const release = setup.hold()
        await actAndRead(kind, setup)
        // The act answered 200 and its read waits: the item stays selected.
        expect(address(setup.page)).toBe(kind.acted)
        await expect(title(setup.page)).toHaveText(selectionTitles[kind.acted])
        await select(setup.page, selectionTitles[kind.alternate])
        release()
        await expect(row(setup.page, kind.acted)).toHaveCount(0)
        await expectSelected(setup.page, kind.alternate)
      }))

    await test.step(`${kind.name}: an item resolved elsewhere falls back without a neighbour`, () =>
      inCase(kind, {}, async (setup) => {
        withoutDecisions(setup.fixture, [kind.acted])
        await setup.frame()
        await expectFallback(setup.page, kind.acted)
        expect(setup.harness.posts).toHaveLength(0)
      }))

    await test.step(`${kind.name}: a refused act moves nothing, also when the item then leaves elsewhere`, () =>
      inCase(kind, { answer: 'refuse' }, async (setup) => {
        await kind.act(setup.page)
        await expect(decisionDetail(setup.page)).toContainText(kind.refused)
        expect(setup.acts()).toBe(1)
        expect(address(setup.page)).toBe(kind.acted)
        await expect(title(setup.page)).toHaveText(selectionTitles[kind.acted])
        withoutDecisions(setup.fixture, [kind.acted])
        await setup.frame()
        await expectFallback(setup.page, kind.acted)
        expect(setup.acts()).toBe(1)
      }))

    await test.step(`${kind.name}: a cancelled act sends nothing and moves nothing when the item then leaves`, () =>
      inCase(kind, { answer: resolved }, async (setup) => {
        await kind.cancel(setup.page)
        expect(setup.harness.posts).toHaveLength(0)
        withoutDecisions(setup.fixture, [kind.acted])
        await setup.frame()
        await expectFallback(setup.page, kind.acted)
        expect(setup.harness.posts).toHaveLength(0)
      }))

    await test.step(`${kind.name}: resolving the only decision shows the empty state`, () =>
      inCase(
        kind,
        {
          answer: resolved,
          arrange: (fixture) =>
            withoutDecisions(
              fixture,
              Object.keys(selectionTitles).filter((key) => key !== kind.acted),
            ),
        },
        async (setup) => {
          await actAndRead(kind, setup)
          await expect(setup.page.locator('[data-no-decisions]')).toContainText('No decisions or feedback are waiting.')
          expect(setup.acts()).toBe(1)
        },
      ))
  }
})

// Screenshots for the pull request: set CONVEYOR_REPORT_SCREENSHOTS to a
// directory outside the checkout to write them. They are never committed.
const reportScreenshotDir = process.env.CONVEYOR_REPORT_SCREENSHOTS
test.describe('screenshots of reports back in the Inbox', () => {
  test.skip(!reportScreenshotDir, 'CONVEYOR_REPORT_SCREENSHOTS is not set')
  for (const width of [375, 1280]) {
    test(`renders a reopened and a returned report at ${width} px`, async ({ page }) => {
      await page.clock.setFixedTime(new Date('2026-11-27T12:00:00Z'))
      await page.setViewportSize({ width, height: 1000 })
      const fixture = reportsFixture()
      backInInbox(fixture)
      await serve(page, fixture)
      await page.goto('/w/demo/inbox')
      await expect(reportRow(page, REPORT_B).locator('[data-row-reason]')).toBeVisible()
      await page.screenshot({ path: `${reportScreenshotDir}/inbox-rows-${width}.png`, fullPage: true })
      for (const [name, id] of [
        ['inbox-reopened', REPORT_A],
        ['inbox-returned', REPORT_B],
      ]) {
        await page.goto(`/w/demo/inbox?selected=${id}`)
        await expect(reportDetail(page).locator('[data-report-inbox-reason]')).toBeVisible()
        await page.screenshot({ path: `${reportScreenshotDir}/${name}-${width}.png`, fullPage: true })
      }
      // Each view of one band, and what each says when only the other band has
      // items.
      await page.goto('/w/demo/inbox?band=feedback')
      await expect(decisionRows(page)).toHaveCount(2)
      await page.screenshot({ path: `${reportScreenshotDir}/inbox-band-feedback-${width}.png`, fullPage: true })
      await page.goto('/w/demo/inbox?band=decisions')
      await expect(decisionRows(page)).toHaveCount(3)
      await page.screenshot({ path: `${reportScreenshotDir}/inbox-band-decisions-${width}.png`, fullPage: true })
      const items = fixture.items
      fixture.items = items.filter((item) => item.band === 'feedback')
      fixture.operatorDecisions = 2
      for (const [name, query] of [
        ['inbox-feedback-only', ''],
        ['inbox-decisions-empty', '?band=decisions'],
      ]) {
        await page.goto(`/w/demo/inbox${query}`)
        await expect(page.locator('[data-band-chip="decisions"]')).toHaveText('Decisions0')
        await page.screenshot({ path: `${reportScreenshotDir}/${name}-${width}.png`, fullPage: true })
      }
      fixture.items = items.filter((item) => item.band === 'decisions')
      fixture.operatorDecisions = 3
      await page.goto('/w/demo/inbox?band=feedback')
      await expect(page.locator('[data-no-decisions]')).toBeVisible()
      await page.screenshot({ path: `${reportScreenshotDir}/inbox-feedback-empty-${width}.png`, fullPage: true })
      fixture.items = []
      fixture.acts = []
      fixture.operatorDecisions = 0
      await page.goto('/w/demo/inbox')
      await expect(page.locator('[data-no-decisions]')).toBeVisible()
      await page.screenshot({ path: `${reportScreenshotDir}/inbox-all-empty-${width}.png`, fullPage: true })
    })
  }
})
