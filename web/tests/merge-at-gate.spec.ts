import { join } from 'node:path'
import { expect, type Page, type Route } from '@playwright/test'
import { generateLedger, test } from './helpers/bounded-detail'
import { callerIdentity } from './helpers/caller-identity'

// The merge approval gate after the pull request head moved past the reviewed
// head (req-review-gates-evidence AC-4.7; DEC-185(3)). The card says that
// Conveyor reviews the new commits and brings the card back, and a merge the
// server refuses on a moved head shows the same remedy. An enforcing task
// whose caller cannot complete the approvals shows the server's reason in
// place of the merge, beside the approval count. With
// CONVEYOR_SCREENSHOT_DIR set, the last test captures the task page, the
// refusal, and the Inbox detail at 375 px and at 1280 px.

const staleSummary = 'New commits need review. Conveyor will review them and bring this card back when they pass.'
const staleCard = 'New commits need review. Conveyor will review them and bring this card back when they pass.'
const staleRefusal =
  'Not merged: new commits need review. Conveyor will review them and bring this card back when they pass.'
const startedAnswer =
  'The pull request changed. Conveyor started reviewing the new commits. The merge card will return after review passes.'
const skippedAnswer =
  'The pull request changed. Conveyor updated the reviewed head without another review. Check the merge card again.'

const head = 'feedfacecafebeef00112233445566778899aabb'

function choice(task: string, id: string, label: string, path: string) {
  return {
    id,
    label,
    effect: `${label} effect`,
    method: 'POST',
    path: path.replace('{id}', task),
    capability: 'operate_gates',
    allowed: true,
  }
}

// An enforcing task's approvals of its reviewed head, as the task read serves
// them, for each caller of the approval table. Two of two approvals are
// required and one is recorded. A refusal is the server's answer for a caller
// whose approval cannot count, and it replaces both the merge and the approve
// choice. A case without a refusal is a caller whose approval completes the
// count, so the server offers both acts.
type ApprovalCase = {
  risk: Record<string, unknown>
  refusal?: string
}

function enforcedRisk(flags: Record<string, boolean>) {
  return {
    mode: 'enforce',
    tier: 'high',
    source: 'risk_agent',
    reason: 'The change edits the merge path.',
    head,
    required_agent_reviews: 1,
    required_human_approvals: 2,
    calculated_agent_reviews: 1,
    calculated_human_approvals: 2,
    recorded_approvals: 1,
    remaining_approvals: 1,
    approvals_satisfied: false,
    author_approval_needed: false,
    non_author_approval_needed: false,
    author_waiver_needed: false,
    untrusted_author: false,
    approval_head: head,
    ratings: [],
    ...flags,
  }
}

// Every author is trusted and a non-author approved. The caller is that
// non-author, whose approval already counts, so a trusted author must still
// approve.
const authorNeededRefusal =
  "Your approval of this head is already recorded. The merge still needs 1 more approval, including a trusted author's approval."
// One author is not trusted, so no author's approval counts. The caller is the
// trusted coauthor, and only a non-author's waiver meets the trusted author
// condition.
const waiverNeededRefusal =
  "Your approval does not count, because you are an author and another author is not trusted. The merge still needs 1 more approval, and a waiver of the trusted author's approval by a person who is not an author."

const approvalCases: Record<string, ApprovalCase> = {
  'gate-author-needed': { risk: enforcedRisk({ author_approval_needed: true }), refusal: authorNeededRefusal },
  'gate-waiver-needed': {
    risk: enforcedRisk({ author_waiver_needed: true, untrusted_author: true }),
    refusal: waiverNeededRefusal,
  },
  // The caller is a trusted author who has not approved, so the approval
  // completes the count and meets the author condition.
  'gate-author-permitted': { risk: enforcedRisk({ author_approval_needed: true }) },
}

// The server's statement at merge_approval: a STALE peek refuses the merge
// and names the factory's remedy; a MERGEABLE peek offers it.
function gateAction(task: string, stale: boolean) {
  const approve = choice(task, 'approve', 'Approve only', '/v1/tasks/{id}/review')
  const changes = choice(task, 'request_changes', 'Request changes…', '/v1/tasks/{id}/request-changes')
  const approval = approvalCases[task]
  if (approval?.refusal) {
    const refused = (id: string) => ({ choice: id, code: 'approval_not_possible', text: approval.refusal })
    return {
      kind: 'merge_approval',
      label: 'Approve merge',
      actor: 'operator',
      judgment: true,
      summary: 'The reviewed branch is waiting for merge approval.',
      question: '',
      deadline: null,
      choices: [changes],
      details: { refusals: [refused('merge'), refused('approve')] },
    }
  }
  if (approval)
    return {
      kind: 'merge_approval',
      label: 'Approve merge',
      actor: 'operator',
      judgment: true,
      summary: 'The reviewed branch is waiting for merge approval.',
      question: '',
      deadline: null,
      choices: [
        {
          ...choice(task, 'merge', 'Merge', '/v1/tasks/{id}/merge'),
          effect: 'Records your approval and merges the reviewed head. Your approval completes the required approvals.',
        },
        {
          ...approve,
          effect: 'Records your approval and approves the merge. Your approval completes the required approvals.',
        },
        changes,
      ],
      details: {},
    }
  return {
    kind: 'merge_approval',
    label: 'Approve merge',
    actor: 'operator',
    judgment: true,
    summary: stale ? staleSummary : 'The reviewed branch is waiting for merge approval.',
    question: '',
    deadline: null,
    choices: stale ? [approve, changes] : [choice(task, 'merge', 'Merge', '/v1/tasks/{id}/merge'), approve, changes],
    details: stale ? { refusals: [{ choice: 'merge', text: 'merge readiness STALE' }] } : {},
  }
}

function gateDetail(task: string, stale: boolean) {
  const { item } = generateLedger({
    taskId: task,
    total: 40,
    reconciled: 20,
    human: 2,
    title: 'Refresh the merge card',
  })
  const approval = approvalCases[task]
  return {
    ...item,
    ...(approval && { risk: approval.risk }),
    merge_readiness: { state: stale ? 'STALE' : 'MERGEABLE', head_sha: head, number: 4242 },
  }
}

// serve answers the task detail, the next action, the Inbox, and the merge
// act. mergeAnswer is the 409 body the merge act answers.
async function serve(page: Page, mergeAnswer: () => Record<string, unknown>) {
  await page.addInitScript(() => localStorage.setItem('conveyor-workspace', 'demo'))
  await page.route('**/v1/**', async (route: Route) => {
    const request = route.request()
    const path = new URL(request.url()).pathname
    if (path === '/v1/workspaces') return route.fulfill({ json: [{ id: 'demo', name: 'Demo' }] })
    if (path === '/v1/me')
      return route.fulfill({ json: callerIdentity({ id: 'usr_operator', role: 'operator' }, request) })
    if (path === '/v1/workspace') return route.fulfill({ json: { workspace: 'demo', repos: ['widgets'] } })
    if (path.endsWith('/events/stream')) return route.fulfill({ status: 204, body: '' })
    if (path === '/v1/next-actions') {
      const detail = gateDetail('gate-stale', true)
      const { label, actor, kind, judgment, summary, deadline } = gateAction('gate-stale', true)
      return route.fulfill({
        json: {
          items: [
            { band: 'decisions', task: detail.task, next_action: { label, actor, kind, judgment, summary, deadline } },
          ],
          acts: [],
        },
        headers: { 'X-Conveyor-Total': '1' },
      })
    }
    if (path === '/v1/pending-proposals')
      return route.fulfill({
        json: { items: [], attention: { task_count: 1, pending_proposal_count: 0, operator_decisions: 1, total: 1 } },
      })
    const nextAction = path.match(/^\/v1\/tasks\/([^/]+)\/next-action$/)
    if (nextAction) {
      const task = decodeURIComponent(nextAction[1])
      return route.fulfill({ json: gateAction(task, task === 'gate-stale') })
    }
    const activity = path.match(/^\/v1\/tasks\/([^/]+)\/activity$/)
    if (activity) {
      const task = decodeURIComponent(activity[1])
      return route.fulfill({ json: gateDetail(task, task === 'gate-stale') })
    }
    const subscription = path.match(/^\/v1\/tasks\/([^/]+)\/subscription$/)
    if (subscription)
      return route.fulfill({
        json: {
          task_id: decodeURIComponent(subscription[1]),
          state: null,
          effective_scope: 'subscribed',
          subscribed: false,
        },
      })
    if (request.method() === 'POST' && path.endsWith('/merge'))
      return route.fulfill({ status: 409, json: mergeAnswer() })
    return route.fulfill({ json: [] })
  })
}

const humanGate = (page: Page) => page.getByRole('region', { name: 'Next action' })

async function refuseMerge(page: Page) {
  await humanGate(page).getByRole('button', { name: 'Merge', exact: true }).click()
  const dialog = page.getByRole('dialog', { name: 'Confirm merge' })
  const refused = page.waitForResponse(
    (response) => response.request().method() === 'POST' && new URL(response.url()).pathname.endsWith('/merge'),
  )
  await dialog.locator('[data-confirm-merge]').click()
  expect((await refused).status()).toBe(409)
  return dialog
}

// typed is the shared refusal body of the gate. For merge_review_updated it is
// the exact body that the server sends for the gate-moved task.
function typed(code: string, message: string, readiness: string) {
  const updated = code === 'merge_review_updated'
  return {
    error: code,
    message,
    unchanged: updated
      ? 'Conveyor recorded no approval and did not merge.'
      : 'Conveyor did not merge the pull request.',
    next_step: {
      actor: 'operator',
      text: 'There is no action to take here. Check the task status.',
      ...(updated && {
        tool: 'get_task_status({"task_id":"gate-moved"})',
        command: 'conveyor task status gate-moved',
      }),
    },
    readiness,
  }
}

test('a moved head names the factory review on the card and in the merge refusal', async ({ page }) => {
  let answer: Record<string, unknown> = { error: startedAnswer, readiness: 'STALE' }
  await serve(page, () => answer)
  await page.goto('/w/demo/tasks/gate-stale/full')
  const status = humanGate(page).locator('[data-merge-status="STALE"]')
  await expect(status).toBeVisible()
  await expect(status).toHaveText(staleCard)
  await expect(humanGate(page).getByRole('button', { name: 'Approve only' })).toBeEnabled()
  await expect(page.getByText("Can't merge.")).toHaveCount(0)
  await expect(page.getByText('moved since review')).toHaveCount(0)

  // The server refuses a merge that was offered at a cached MERGEABLE peek. A
  // typed refusal shows its own message before any readiness copy. An untyped
  // body with a readiness state shows that state's sentence, whatever text it
  // carries (DEC-255(2)).
  for (const [served, shown] of [
    [{ error: startedAnswer, readiness: 'STALE' }, staleRefusal],
    [typed('merge_review_updated', skippedAnswer, 'STALE'), skippedAnswer],
    [{ error: skippedAnswer, readiness: 'STALE' }, staleRefusal],
    [{ message: skippedAnswer, readiness: 'STALE' }, staleRefusal],
    [typed('merge_review_started', startedAnswer, 'STALE'), startedAnswer],
    [
      typed('merge_conflicting', 'The pull request has a merge conflict with its base branch.', 'CONFLICTING'),
      'The pull request has a merge conflict with its base branch.',
    ],
  ] as [Record<string, unknown>, string][]) {
    answer = served
    await page.goto('/w/demo/tasks/gate-moved/full')
    const dialog = await refuseMerge(page)
    await expect(dialog.getByText(shown, { exact: true })).toBeVisible()
    if (shown !== skippedAnswer) await expect(dialog.getByText(skippedAnswer)).toHaveCount(0)
    await expect(page.getByText('moved past the reviewed head')).toHaveCount(0)
  }
})

test('an enforced gate replaces the merge with the reason no approval can complete it', async ({ page }) => {
  await serve(page, () => ({}))
  const authorNeeded = "1 of 2 human approvals recorded. 1 more needed, including a trusted author's."
  const waiverNeeded =
    "1 of 2 human approvals recorded. 1 more needed. A person who is not an author must waive the trusted author's approval."
  for (const [task, approvals, refusal] of [
    ['gate-author-needed', authorNeeded, authorNeededRefusal],
    ['gate-waiver-needed', waiverNeeded, waiverNeededRefusal],
    ['gate-author-permitted', authorNeeded, undefined],
  ] as [string, string, string | undefined][]) {
    await page.goto(`/w/demo/tasks/${task}/full`)
    const gate = humanGate(page)
    await expect(gate.getByRole('button', { name: 'Request changes…' })).toBeVisible()
    // The count waits for the task read, so it shows once the served risk loaded.
    await expect(gate.locator('[data-approval-count]'), task).toHaveText(approvals)
    if (refusal) {
      await expect(gate.locator('[data-approval-refusal]'), task).toHaveText(refusal)
      await expect(gate.getByRole('button', { name: 'Merge', exact: true }), task).toHaveCount(0)
      await expect(gate.getByRole('button', { name: 'Approve only' }), task).toHaveCount(0)
      await expect(page.getByRole('dialog', { name: 'Confirm merge' }), task).toHaveCount(0)
    } else {
      await expect(gate.locator('[data-approval-refusal]'), task).toHaveCount(0)
      await expect(gate.getByRole('button', { name: 'Merge', exact: true }), task).toBeEnabled()
      await expect(gate.getByRole('button', { name: 'Approve only' }), task).toBeEnabled()
    }
    // A waiver is a condition, never an approval, so the recorded count stays
    // at one of two in every case.
    await expect(gate.getByText('2 of 2 human approvals recorded')).toHaveCount(0)
  }
})

test('the moved-head card, refusal, and Inbox detail render at phone and desktop widths', async ({ page }) => {
  const dir = process.env.CONVEYOR_SCREENSHOT_DIR
  test.skip(!dir, 'captures screenshots only when CONVEYOR_SCREENSHOT_DIR is set')
  // The served refusal is the shared refusal body the gate answers.
  await serve(page, () => typed('merge_review_updated', skippedAnswer, 'STALE'))
  for (const width of [375, 1280]) {
    await page.setViewportSize({ width, height: 900 })
    await page.goto('/w/demo/tasks/gate-stale/full')
    const status = humanGate(page).locator('[data-merge-status="STALE"]')
    await expect(status).toHaveText(staleCard)
    await humanGate(page).scrollIntoViewIfNeeded()
    await page.screenshot({ path: join(dir as string, `merge-gate-stale-task-${width}.png`), fullPage: false })

    await page.goto('/w/demo/tasks/gate-moved/full')
    const dialog = await refuseMerge(page)
    await expect(dialog.getByText(skippedAnswer, { exact: true })).toBeVisible()
    await expect(dialog.getByText('started reviewing')).toHaveCount(0)
    await page.screenshot({ path: join(dir as string, `merge-gate-stale-refusal-${width}.png`) })

    await page.goto('/w/demo/inbox')
    const detail = page.locator('[data-inbox-detail] [data-inbox-item]')
    // A phone shows the list first; the row opens the detail.
    if (width < 768) await page.locator('[data-inbox-row-item]').filter({ hasText: 'Refresh the merge card' }).click()
    await expect(detail.locator('[data-merge-status="STALE"]')).toHaveText(staleCard)
    await expect(detail.locator('[data-merge-status="STALE"]')).toBeVisible()
    await page.screenshot({ path: join(dir as string, `merge-gate-stale-inbox-${width}.png`) })
  }
})
