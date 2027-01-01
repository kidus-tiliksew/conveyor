// The decision on a change to approved checks, in the Inbox and on the task.
// The fake server states the next action that internal/nextaction writes and
// keeps one open change. It proves the page, not the server's comparison.
import { expect, type Page } from '@playwright/test'
import { test } from './helpers/bounded-detail'
import { callerIdentity } from './helpers/caller-identity'
import { captureWidths } from './helpers/visual-check'

// Each test walks a table of cases, and every case loads the page again.
test.describe.configure({ timeout: 90_000 })

const taskId = '270101-kitchg'
const route = `/v1/workspaces/demo/tasks/${taskId}/verification-kit-changes`
const binding = { base_sha: 'b'.repeat(40), head_sha: 'c'.repeat(40), change_digest: 'd'.repeat(64) }
const newer = { ...binding, head_sha: 'e'.repeat(40), change_digest: 'f'.repeat(64) }
const question = 'Approve the change to the approved checks in checkout, refund, or reject it with a reason?'
const wait = 'The task stays approved and unmerged until you decide.'
const mergeChoice = {
  id: 'merge',
  label: 'Merge',
  effect: 'Merges the approved head.',
  method: 'POST',
  path: `/v1/tasks/${taskId}/merge`,
  capability: 'operate_gates',
  allowed: true,
}

function kitAction(change: object | undefined, allowed = true) {
  return {
    kind: 'kit_change',
    label: 'Decide on changed checks',
    actor: 'operator',
    judgment: true,
    summary: 'The pull request changes or removes approved verification checks in these kits: checkout, refund.',
    question,
    if_ignored: wait,
    deadline: null,
    choices: [
      [
        'approve_kit_change',
        'Approve check change',
        'approval',
        'Accepts exactly this change and clears only this hold.',
      ],
      ['reject_kit_change', 'Reject check change…', 'rejection', 'Sends the task back to the agent with your reason.'],
    ].map(([id, label, path, effect]) => ({
      id,
      label,
      effect,
      method: 'POST',
      path: `${route}/${path}`,
      capability: 'operate_gates',
      allowed,
    })),
    details: change ? { kit_change: { kits: ['checkout', 'refund'], ...change } } : {},
  }
}

function plainAction(kind: 'merge_execution' | 'merging' | 'working') {
  const person = kind === 'merge_execution'
  return {
    kind,
    label: { merge_execution: 'Merge branch', merging: 'Merging', working: 'Working' }[kind],
    actor: person ? 'operator' : 'factory',
    judgment: person,
    summary: `The task is now ${kind}.`,
    deadline: null,
    choices: person ? [mergeChoice] : [],
    details: {},
  }
}

function comparison(change = binding, state = 'approval_required') {
  return {
    task_id: taskId,
    repository: 'conveyor',
    state,
    message: 'GitHub has no comparison of this change yet.',
    ...change,
    approval_ids: [],
    kits: [
      {
        kit_id: 'checkout',
        exercises: ['pay-by-card'],
        paths: ['kits/checkout/<b>pay</b>.sh'],
        changes: [{ kit_id: 'checkout', kind: 'file', name: 'pay.sh', change: 'modified' }],
      },
      { kit_id: 'refund', exercises: null, paths: null, changes: null },
    ],
  }
}

type Action = ReturnType<typeof kitAction> | ReturnType<typeof plainAction>

async function serve(
  page: Page,
  options: {
    mergeApproval?: boolean
    role?: string
    action?: Action
    comparison?: () => object
    taskReadFails?: boolean
  } = {},
) {
  const state = {
    action: (options.action ?? kitAction(binding)) as Action,
    comparison: options.comparison ?? (() => comparison()),
    // What the task read adds, such as the event of an open request.
    activity: {} as object,
    // Replaces the answer to the next decision.
    decide: undefined as undefined | (() => { status: number; json: unknown } | 'lost'),
  }
  const posts: { path: string; body: unknown; headers: Record<string, string> }[] = []
  const task = {
    id: taskId,
    workspace: 'demo',
    source: 'operator',
    title: 'Speed up the checkout checks',
    body: 'Make the checkout checks faster.',
    class: 'feature',
    level: 'task',
    plan_state: 'not_required',
    merge_approval: options.mergeApproval ?? true,
    policy_version: 1,
    repo: 'conveyor',
    base_branch: 'main',
    branch: 'conveyor/task',
    state: 'approved',
    next_stage: 'review',
    context: {},
    created_at: '2027-01-01T08:00:00Z',
  }
  await page.route('**/v1/**', async (target) => {
    const request = target.request()
    const url = new URL(request.url())
    const path = url.pathname
    if (path === '/v1/me')
      return target.fulfill({ json: callerIdentity({ id: 'usr_ada', role: options.role ?? 'operator' }, request) })
    if (path === '/v1/workspaces') return target.fulfill({ json: [{ id: 'demo', name: 'Demo' }] })
    if (path === '/v1/next-actions') {
      const items =
        state.action.actor === 'operator'
          ? [{ band: 'decisions', task, next_action: state.action, last_event_at: task.created_at }]
          : []
      return target.fulfill({ headers: { 'X-Conveyor-Total': String(items.length) }, json: { items, acts: [] } })
    }
    if (path === `/v1/tasks/${taskId}/next-action`) return target.fulfill({ json: state.action })
    if (path === `/v1/tasks/${taskId}/activity` && options.taskReadFails)
      return target.fulfill({ status: 503, json: { error: 'x', message: 'The task read is away.' } })
    if (path === `/v1/tasks/${taskId}/activity`)
      return target.fulfill({
        json: {
          task,
          events: [],
          work_orders: [],
          jobs: [],
          interventions: [],
          attachments: [],
          verification_evidence: [],
          at_merge_gate: options.mergeApproval ?? true,
          merge_readiness: { state: 'KIT_CHANGE_HELD', number: 42, head_sha: binding.head_sha },
          next_action: state.action,
          ...state.activity,
        },
      })
    if (request.method() === 'POST') {
      posts.push({ path, body: request.postDataJSON(), headers: request.headers() })
      const answer = state.decide?.()
      if (answer === 'lost') return target.abort('failed')
      if (answer) return target.fulfill(answer)
      if (path === `${route}/approval`) {
        state.action = plainAction(task.merge_approval ? 'merge_execution' : 'merging')
        return target.fulfill({ json: comparison(binding, 'approved') })
      }
      state.action = plainAction('working')
      return target.fulfill({ status: 202, json: { task: { ...task, state: 'queued' }, feedback: 'x' } })
    }
    if (path === route) return target.fulfill({ json: state.comparison() })
    if (path === '/v1/pending-proposals')
      return target.fulfill({ json: { items: [], attention: { total: 1, task_count: 1, pending_proposal_count: 0 } } })
    if (path.endsWith('/changes') || path.endsWith('/stream'))
      return target.fulfill({ contentType: 'text/event-stream', body: '' })
    return target.fulfill({ json: [] })
  })
  const surface = page.locator('main')
  return {
    posts,
    state,
    impact: surface.locator('[data-kit-change]'),
    approve: surface.locator('[data-choice="approve_kit_change"]'),
    reject: surface.locator('[data-choice="reject_kit_change"]'),
    confirm: surface.getByRole('button', { name: 'Reject check change', exact: true }),
    reason: surface.getByRole('textbox', { name: 'Reason' }),
  }
}

// The phone layout shows a decision only when the address selects it.
const inbox = `/w/demo/inbox?selected=${taskId}`
// A page that is still open would read from the real address between two cases.
async function reset(page: Page) {
  await page.goto('about:blank')
  await page.unrouteAll({ behavior: 'ignoreErrors' })
}

const full = `/w/demo/tasks/${taskId}/full`

for (const [place, address] of Object.entries({ inbox, task: full }))
  test(`a person sees the change and sends one exact decision from the ${place}`, async ({ page }) => {
    for (const mergeApproval of [true, false])
      for (const decision of ['approve', 'reject'] as const)
        await test.step(`${place}, merge approval ${mergeApproval}, ${decision}`, async () => {
          await reset(page)
          const { posts, impact, approve, reject, confirm, reason } = await serve(page, { mergeApproval })
          await page.goto(address)
          await expect(impact).toHaveCount(1)
          for (const text of [question, wait, binding.base_sha, binding.head_sha, binding.change_digest])
            await expect(impact.getByText(text, { exact: true })).toBeVisible()
          await expect(impact.locator('[data-kit="checkout"]')).toContainText('kits/checkout/<b>pay</b>.sh')
          await expect(impact.locator('[data-kit="checkout"]')).toContainText('pay-by-card')
          await expect(impact.locator('[data-kit="refund"]')).toBeVisible()
          await expect(approve).toHaveCount(1)
          await expect(page.getByText('Accepts exactly this change and clears only this hold.')).toBeVisible()
          // No choice here merges the branch or asks for other changes.
          await expect(page.locator('[data-merge-at-gate], [data-choice="merge"]')).toHaveCount(0)
          await expect(page.getByRole('button', { name: /^Request changes/ })).toHaveCount(0)
          if (mergeApproval && decision === 'approve') await captureWidths(page, `kit-change-${place}`, impact)
          if (decision === 'approve') await approve.dblclick()
          else {
            await reject.click()
            await expect(confirm.last()).toBeDisabled()
            await reason.fill('   ')
            await expect(confirm.last()).toBeDisabled()
            await reason.fill('x'.repeat(1001))
            await expect(confirm.last()).toBeDisabled()
            await reason.fill('  Keep the card check.  ')
            if (mergeApproval) await captureWidths(page, `kit-change-${place}-reject`, reason)
            await confirm.last().click()
          }
          await expect(impact).toHaveCount(0)
          expect(posts.map(({ path, body }) => ({ path, body }))).toEqual([
            decision === 'approve'
              ? { path: `${route}/approval`, body: { decision: 'approve', ...binding } }
              : {
                  path: `${route}/rejection`,
                  body: { decision: 'reject', ...binding, reason: 'Keep the card check.' },
                },
          ])
          expect(posts[0].headers.authorization).toBeUndefined()
          expect(posts[0].headers['x-conveyor-client-token']).toBeUndefined()
        })
  })

test('the Flow view keeps the change and one set of choices on the card', async ({ page }) => {
  const { posts, impact, approve, reject } = await serve(page, { mergeApproval: false })
  await page.goto(full)
  await page.getByRole('tab', { name: 'Flow' }).click()
  await expect(page.getByRole('region', { name: 'Human gate' })).toHaveCount(0)
  await expect(impact).toHaveCount(1)
  await expect(reject).toHaveCount(1)
  await approve.click()
  await expect(impact).toHaveCount(0)
  expect(posts.map((post) => post.path)).toEqual([`${route}/approval`])
})

test('a stale or lost decision shows the refusal and the new change, and sends nothing by itself', async ({ page }) => {
  for (const address of [inbox, full]) {
    await reset(page)
    const { posts, state, impact, approve, reject, reason } = await serve(page)
    await page.goto(address)
    await reject.click()
    await reason.fill('A reason for the first change')
    state.decide = () => {
      state.action = kitAction(newer)
      state.comparison = () => comparison(newer)
      return {
        status: 409,
        json: {
          error: 'kit_change_stale',
          message: 'The kit change is not the one that you read.',
          unchanged: 'Conveyor rejected nothing, and the task stays as it was.',
          next_step: { actor: 'operator', text: 'Read the kit changes of the task again.' },
        },
      }
    }
    await page.getByRole('button', { name: 'Reject check change', exact: true }).last().click()
    const refusal = page.locator('[data-choice-refusal]')
    await expect(refusal).toHaveCount(1)
    await expect(refusal).toContainText(
      'The kit change is not the one that you read. Conveyor rejected nothing, and the task stays as it was. Read the kit changes of the task again.',
    )
    await expect(impact).toContainText(newer.change_digest)
    // The reason was for another change, so it does not carry over.
    await expect(reason).toHaveCount(0)
    await expect(approve).toBeEnabled()
    expect(posts).toHaveLength(1)
    state.decide = () => 'lost'
    await approve.click()
    await expect(refusal).toContainText('Conveyor did not answer')
    expect(posts).toHaveLength(2)
    expect(posts[1].body).toEqual({ decision: 'approve', ...newer })
    state.decide = undefined
    await approve.click()
    await expect(impact).toHaveCount(0)
  }
})

test('no decision is possible without the permission, the exact change, or its comparison', async ({ page }) => {
  const cases = {
    'no permission': { role: 'viewer', action: kitAction(binding, false) },
    // The server offered the choice, but the latest permission read does not.
    'permission lost': { role: 'contributor' },
    'no named change': { action: kitAction(undefined) },
    'another change': { comparison: () => comparison(newer) },
    'no comparison': { comparison: () => comparison(binding, 'unavailable') },
  }
  for (const [name, options] of Object.entries(cases))
    await test.step(name, async () => {
      await reset(page)
      const { posts, state, impact, approve, reject } = await serve(page, options)
      await page.goto(inbox)
      await expect(impact.or(page.getByRole('region', { name: 'Changed checks' })).first()).toBeVisible()
      await expect(approve).toBeDisabled()
      await expect(reject).toBeDisabled()
      await page.keyboard.press('c')
      if (name === 'another change' || name === 'no comparison') {
        await expect(page.locator('[data-kit-change-problem]')).toBeVisible()
        if (name === 'no comparison') {
          await expect(page.locator('[data-kit-change-problem]')).toContainText('GitHub has no comparison')
          await captureWidths(page, 'kit-change-unavailable', impact)
        }
        state.comparison = () => comparison()
        await page.locator('[data-kit-change-problem]').getByRole('button', { name: 'Refresh' }).click()
        await expect(approve).toBeEnabled()
      }
      expect(posts).toEqual([])
    })
  await reset(page)
  const { impact, approve } = await serve(page, cases['no permission'])
  await page.goto(full)
  await expect(impact).toBeVisible()
  await expect(approve).toHaveCount(0)
})

// case: req-verification-kits AC-12.1
test('no Inbox key rejects a change to approved checks', async ({ page }) => {
  const both = kitAction(binding)
  const rejectOnly = { ...both, choices: both.choices.filter((choice) => choice.id === 'reject_kit_change') }
  const approveDenied = {
    ...both,
    choices: both.choices.map((choice) => ({ ...choice, allowed: choice.id === 'reject_kit_change' })),
  }
  const rejectFirst = { ...both, choices: [...both.choices].reverse() }
  for (const [name, action] of Object.entries({ rejectOnly, approveDenied, rejectFirst, both }))
    await test.step(name, async () => {
      await reset(page)
      const { posts, reject, reason } = await serve(page, { action })
      await page.goto(inbox)
      await expect(reject).toBeEnabled()
      await expect(reject).not.toHaveAttribute('data-shortcut')
      for (const key of ['r', 'd', 'x', 'Enter', 'c']) await page.keyboard.press(key)
      if (name === 'rejectFirst' || name === 'both') {
        // The key takes the one choice that is not a refusal.
        await expect.poll(() => posts.map((post) => post.path)).toEqual([`${route}/approval`])
      } else {
        await expect(reason).toHaveCount(0)
        expect(posts).toEqual([])
      }
    })
})

test('the Inbox shows the change without the task read, so no choice is offered blind', async ({ page }) => {
  const { impact, approve } = await serve(page, { taskReadFails: true })
  await page.goto(inbox)
  await expect(approve).toBeEnabled()
  await expect(impact.locator('[data-kit="checkout"]')).toContainText('pay-by-card')
})

test('an open Inbox decision follows a change that another commit makes', async ({ page }) => {
  const { posts, state, impact, approve } = await serve(page)
  const { promise: pushed, resolve: push } = Promise.withResolvers<void>()
  await page.route(`**/v1/tasks/${taskId}/events/stream**`, async (target) => {
    await pushed
    await target.fulfill({ contentType: 'text/event-stream', body: 'event: activity\ndata: {}\n\n' })
  })
  await page.goto(inbox)
  await expect(approve).toBeEnabled()
  state.action = kitAction(newer)
  state.comparison = () => comparison(newer)
  push()
  await expect(impact).toContainText(newer.change_digest)
  await approve.click()
  await expect.poll(() => posts.map((post) => post.body)).toEqual([{ decision: 'approve', ...newer }])
})

test('a lost rejection stays readable when the agent then asks to change the plan', async ({ page }) => {
  const { state, reject, reason, confirm } = await serve(page)
  await page.goto(full)
  await reject.click()
  await reason.fill('Keep the card check.')
  state.decide = () => {
    state.action = { ...plainAction('merge_execution'), kind: 'plan_revision', label: 'Plan revision', choices: [] }
    const payload = { rationale: 'The plan names a removed file.', plan_version: 1 }
    const kind = 'work_order.plan_revision_requested'
    state.activity = { events: [{ id: '9', task_id: taskId, kind, payload, at: '2027-01-01T10:00:00Z' }] }
    return 'lost'
  }
  await confirm.last().click()
  await expect(
    page.getByRole('region', { name: 'Human gate' }).getByText('The plan names a removed file.'),
  ).toBeVisible()
  await expect(page.locator('[data-choice-refusal]')).toHaveCount(1)
  await expect(page.locator('[data-choice-refusal]')).toContainText('Conveyor did not answer')
})

test('a task without a flagged change gets no such decision and keeps its merge', async ({ page }) => {
  for (const address of [inbox, full]) {
    await reset(page)
    const { impact, approve } = await serve(page, { action: plainAction('merge_execution') })
    await page.goto(address)
    await expect(page.locator('[data-merge-at-gate]')).toBeEnabled()
    await expect(impact).toHaveCount(0)
    await expect(approve).toHaveCount(0)
  }
})
