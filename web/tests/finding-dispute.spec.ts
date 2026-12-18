import { mkdirSync } from 'node:fs'
import { join } from 'node:path'
import { expect, type Page } from '@playwright/test'
import { test } from './helpers/bounded-detail'
import { callerIdentity } from './helpers/caller-identity'

const createdAt = '2026-12-17T18:00:00Z'

const disputedTask = {
  id: 'task-dispute-1',
  workspace: 'demo',
  source: 'operator',
  title: 'Adjudicate disputed review findings',
  body: 'Review round 2 escalated a finding dispute.',
  class: 'feature',
  level: 'task',
  plan_state: 'not_required',
  merge_approval: true,
  policy_version: 1,
  repo: 'conveyor',
  base_branch: 'main',
  branch: 'conveyor/task-dispute-1',
  state: 'awaiting_human',
  next_stage: 'review',
  context: {},
  created_at: createdAt,
}

const disputeAction = {
  label: 'Resolve finding dispute',
  actor: 'operator',
  kind: 'finding_dispute',
  judgment: true,
  summary: 'Implementer disputed P1 finding F-2-1-1 in round 2.',
  deadline: null,
  question: 'Do you uphold, overrule, or mark the disputed findings as wont_fix?',
  choices: [
    {
      id: 'adjudicate_findings',
      label: 'Adjudicate findings…',
      effect:
        'Records your decision on each disputed finding and either approves or returns the task to implementation.',
      method: 'POST',
      path: '/v1/tasks/task-dispute-1/adjudicate-findings',
      capability: 'operate_gates',
      allowed: true,
    },
  ],
  details: {
    gate_kind: 'finding_dispute',
    reason_code: 'finding_dispute',
    finding_dispute: {
      head_sha: 'abc12345def67890',
      rationale: 'Implementer argues the error path is unreachable.',
      review_round: 2,
    },
  },
}

const disputedFindings = [
  {
    finding_id: 'F-2-1-1',
    task_id: 'task-dispute-1',
    review_work_order_id: 'wo-review-2',
    review_round: 2,
    review_seat: 1,
    severity: 'p1',
    location: 'internal/httpapi/server.go:542',
    ac_ref: 'AC-2.1',
    problem: 'Missing capability check on adjudicate-findings route.',
    requested_fix: 'Require CapabilityOperateGates on POST /tasks/{id}/adjudicate-findings.',
    status: 'disputed',
    disposition_status: 'disputed',
    disposition_reason: 'Route already inherits workspace role check.',
    created_at: createdAt,
    updated_at: createdAt,
  },
  {
    finding_id: 'F-2-1-2',
    task_id: 'task-dispute-1',
    review_work_order_id: 'wo-review-2',
    review_round: 2,
    review_seat: 1,
    severity: 'p2',
    location: 'web/src/components/inbox/choice-button.tsx:480',
    problem: 'Composer toggle should set aria-expanded.',
    requested_fix: 'Set aria-expanded when composer is open.',
    status: 'disputed',
    disposition_status: 'disputed',
    disposition_reason: 'Already handled for input choices.',
    created_at: createdAt,
    updated_at: createdAt,
  },
]

async function mockDisputeInbox(
  page: Page,
  onSubmit?: (body: Record<string, unknown>) => void,
  findings = disputedFindings,
) {
  await page.addInitScript(() => {
    localStorage.setItem('conveyor-workspace', 'demo')
  })
  await page.route('**/v1/**', async (route) => {
    const url = new URL(route.request().url())
    if (url.pathname === '/v1/me') {
      return route.fulfill({ json: callerIdentity({ id: 'usr_operator', role: 'operator' }, route.request()) })
    }
    if (url.pathname === '/v1/workspaces') {
      return route.fulfill({ json: [{ id: 'demo', name: 'Demo', role: 'operator', is_default: true }] })
    }
    if (url.pathname === '/v1/next-actions') {
      return route.fulfill({
        headers: {
          'X-Conveyor-Total': '1',
          'X-Conveyor-Limit': '50',
          'X-Conveyor-Offset': '0',
        },
        json: {
          items: [{ band: 'decisions', task: disputedTask, next_action: disputeAction }],
          acts: [],
        },
      })
    }
    if (url.pathname === `/v1/tasks/${disputedTask.id}/next-action`) {
      return route.fulfill({ json: disputeAction })
    }
    if (url.pathname === `/v1/tasks/${disputedTask.id}/activity`) {
      return route.fulfill({
        json: {
          task: disputedTask,
          events: [],
          work_orders: [],
          jobs: [],
          interventions: [],
          attachments: [],
          verification_evidence: [],
        },
      })
    }
    if (url.pathname === `/v1/tasks/${disputedTask.id}/findings`) {
      return route.fulfill({ json: { findings } })
    }
    if (url.pathname === `/v1/tasks/${disputedTask.id}/adjudicate-findings` && route.request().method() === 'POST') {
      const payload = route.request().postDataJSON() as Record<string, unknown>
      onSubmit?.(payload)
      return route.fulfill({ json: { task: disputedTask, findings } })
    }
    if (url.pathname === '/v1/events/stream') {
      return route.fulfill({ status: 200, contentType: 'text/event-stream', body: '' })
    }
    return route.fulfill({ json: {} })
  })
}

test('adjudicate_findings composer lists disputed findings and posts adjudications', async ({ page }) => {
  let submitted: Record<string, unknown> | undefined
  await mockDisputeInbox(page, (body) => {
    submitted = body
  })

  await page.goto('/inbox')
  const trigger = page.locator('button[data-choice="adjudicate_findings"]')
  await expect(trigger).toBeVisible()
  await trigger.click()

  const list = page.locator('[data-adjudication-list]')
  await expect(list).toBeVisible()
  await expect(page.locator('[data-adjudication-entry="F-2-1-1"]')).toBeVisible()
  await expect(page.locator('[data-adjudication-entry="F-2-1-2"]')).toBeVisible()

  const submit = page.getByRole('button', { name: 'Adjudicate findings', exact: true })
  await expect(submit).toBeDisabled()

  const entry1 = page.locator('[data-adjudication-entry="F-2-1-1"]')
  await entry1.getByLabel('Upheld').check()
  await entry1.getByLabel('Rationale for F-2-1-1').fill('Capability check is required on every mutation route.')

  await expect(submit).toBeDisabled()

  const entry2 = page.locator('[data-adjudication-entry="F-2-1-2"]')
  await entry2.getByLabel('Overruled').check()
  await entry2.getByLabel('Rationale for F-2-1-2').fill('Handled via composer aria-expanded.')

  await list.getByLabel('Approve task if all blocking findings are cleared').check()
  await expect(submit).toBeEnabled()
  await submit.click()

  await expect
    .poll(() => submitted)
    .toEqual({
      adjudications: [
        {
          finding_id: 'F-2-1-1',
          resolution: 'upheld',
          rationale: 'Capability check is required on every mutation route.',
        },
        {
          finding_id: 'F-2-1-2',
          resolution: 'overruled',
          rationale: 'Handled via composer aria-expanded.',
        },
      ],
      approve_if_cleared: true,
    })
})

test('adjudicate_findings excludes historical operator_decided findings even when disposition_status is disputed', async ({
  page,
}) => {
  let submitted: Record<string, unknown> | undefined
  const historicalDisputedFinding = {
    ...disputedFindings[0],
    finding_id: 'F-1-1-1',
    review_round: 1,
    problem: 'Historical round 1 finding already decided by operator.',
    status: 'operator_decided',
    disposition_status: 'disputed',
    operator_resolution: 'upheld',
  }
  await mockDisputeInbox(
    page,
    (body) => {
      submitted = body
    },
    [historicalDisputedFinding, disputedFindings[0]],
  )

  await page.goto('/inbox')
  await page.locator('button[data-choice="adjudicate_findings"]').click()

  await expect(page.locator('[data-adjudication-entry="F-2-1-1"]')).toBeVisible()
  await expect(page.locator('[data-adjudication-entry="F-1-1-1"]')).toHaveCount(0)

  const entry = page.locator('[data-adjudication-entry="F-2-1-1"]')
  await entry.getByLabel('Upheld').check()
  await entry.getByLabel('Rationale for F-2-1-1').fill('Confirming round 2 finding.')

  const submit = page.getByRole('button', { name: 'Adjudicate findings', exact: true })
  await expect(submit).toBeEnabled()
  await submit.click()

  await expect
    .poll(() => submitted)
    .toEqual({
      adjudications: [
        {
          finding_id: 'F-2-1-1',
          resolution: 'upheld',
          rationale: 'Confirming round 2 finding.',
        },
      ],
      approve_if_cleared: false,
    })
})

test('visual check: adjudicate_findings composer at desktop and 375px', async ({ page }) => {
  const dir = process.env.CONVEYOR_VISUAL_CHECK_DIR
  test.skip(!dir, 'Set CONVEYOR_VISUAL_CHECK_DIR to capture visual check screenshots')
  if (!dir) return
  mkdirSync(dir, { recursive: true })

  await mockDisputeInbox(page)
  await page.setViewportSize({ width: 1280, height: 800 })
  await page.goto('/inbox')
  await page.locator('button[data-choice="adjudicate_findings"]').click()
  await expect(page.locator('[data-adjudication-entry="F-2-1-1"]')).toBeVisible()
  await page.screenshot({ path: join(dir, 'adjudicate-findings-desktop.png'), fullPage: true })

  await page.setViewportSize({ width: 375, height: 812 })
  await page.goto('/inbox')
  await page.getByText('Adjudicate disputed review findings').first().click()
  await page.locator('button[data-choice="adjudicate_findings"]').click()
  await expect(page.locator('[data-adjudication-entry="F-2-1-1"]')).toBeVisible()
  await page.screenshot({ path: join(dir, 'adjudicate-findings-mobile.png'), fullPage: true })
})

test('adjudicate_findings allows retrying approval when all findings are already operator_decided', async ({
  page,
}) => {
  let submitted: Record<string, unknown> | undefined
  const decidedFindings = [
    {
      ...disputedFindings[0],
      status: 'operator_decided',
      operator_resolution: 'overruled',
      operator_rationale: 'Already overruled.',
    },
    {
      ...disputedFindings[1],
      status: 'operator_decided',
      operator_resolution: 'wont_fix',
      operator_rationale: 'Deferred.',
    },
  ]
  await mockDisputeInbox(
    page,
    (body) => {
      submitted = body
    },
    decidedFindings,
  )

  await page.goto('/inbox')
  await page.locator('button[data-choice="adjudicate_findings"]').click()

  const list = page.locator('[data-adjudication-list]')
  await expect(list).toContainText('All disputed findings are already decided. Submit to finish approving this task.')

  const submit = page.getByRole('button', { name: 'Adjudicate findings', exact: true })
  await expect(submit).toBeEnabled()
  await submit.click()

  await expect
    .poll(() => submitted)
    .toEqual({
      adjudications: [],
      approve_if_cleared: true,
    })
})

test('adjudicate_findings shows error on failed findings read and recovers on retry', async ({ page }) => {
  let shouldFailFindings = true
  await page.addInitScript(() => {
    localStorage.setItem('conveyor-workspace', 'demo')
  })
  await page.route('**/v1/**', async (route) => {
    const url = new URL(route.request().url())
    if (url.pathname === '/v1/me') {
      return route.fulfill({ json: callerIdentity({ id: 'usr_operator', role: 'operator' }, route.request()) })
    }
    if (url.pathname === '/v1/workspaces') {
      return route.fulfill({ json: [{ id: 'demo', name: 'Demo', role: 'operator', is_default: true }] })
    }
    if (url.pathname === '/v1/next-actions') {
      return route.fulfill({
        headers: { 'X-Conveyor-Total': '1', 'X-Conveyor-Limit': '50', 'X-Conveyor-Offset': '0' },
        json: {
          items: [{ band: 'decisions', task: disputedTask, next_action: disputeAction }],
          acts: [],
        },
      })
    }
    if (url.pathname === `/v1/tasks/${disputedTask.id}/next-action`) {
      return route.fulfill({ json: disputeAction })
    }
    if (url.pathname === `/v1/tasks/${disputedTask.id}/activity`) {
      return route.fulfill({
        json: {
          task: disputedTask,
          events: [],
          work_orders: [],
          jobs: [],
          interventions: [],
          attachments: [],
          verification_evidence: [],
        },
      })
    }
    if (url.pathname === `/v1/tasks/${disputedTask.id}/findings`) {
      if (shouldFailFindings) {
        return route.fulfill({ status: 500, body: 'internal server error' })
      }
      return route.fulfill({ json: { findings: [] } })
    }
    if (url.pathname === '/v1/events/stream') {
      return route.fulfill({ status: 200, contentType: 'text/event-stream', body: '' })
    }
    return route.fulfill({ json: {} })
  })

  await page.goto('/inbox')
  await page.locator('button[data-choice="adjudicate_findings"]').click()

  const list = page.locator('[data-adjudication-list]')
  await expect(list).toContainText('Could not load disputed findings.')
  const submit = page.getByRole('button', { name: 'Adjudicate findings', exact: true })
  await expect(submit).toBeDisabled()

  shouldFailFindings = false
  await list.getByRole('button', { name: 'Retry' }).click()
  await expect(list).toContainText('No disputed findings to adjudicate.')
  await expect(submit).toBeDisabled()
})
