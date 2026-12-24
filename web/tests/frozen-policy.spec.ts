import { mkdirSync } from 'node:fs'
import { join } from 'node:path'
import { expect, type Page } from '@playwright/test'
import { fulfillBoardLanes, isBoardLanePath } from './helpers/board-lanes'
import { boundedView, type CompleteActivity, test } from './helpers/bounded-detail'
import { callerIdentity } from './helpers/caller-identity'
import { serveNextActionsFromActivity } from './helpers/next-action-stub'

const createdAt = '2026-07-15T12:00:00Z'

function makeTaskActivity(overrides: {
  id: string
  later_round_review?: 'full' | 'delta'
  advisory_polish_skip_review?: boolean
}): CompleteActivity {
  return {
    task: {
      id: overrides.id,
      workspace: 'demo',
      source: 'operator',
      title: `Task ${overrides.id}`,
      body: 'Body',
      class: 'feature',
      level: 'task',
      plan_state: 'not_required',
      merge_approval: true,
      policy_version: 1,
      policy_contract: {
        max_bounces: 3,
        stage_timeouts: { spec: '30m', implement: '4h', review: '1h' },
        review: { seats: [{}], fail_fast: true },
        refresh_review: 'delta',
        ...(overrides.later_round_review ? { later_round_review: overrides.later_round_review } : {}),
        ...(overrides.advisory_polish_skip_review !== undefined
          ? { advisory_polish_skip_review: overrides.advisory_polish_skip_review }
          : {}),
      },
      repo: 'conveyor',
      base_branch: 'main',
      branch: `conveyor/${overrides.id}`,
      state: 'running',
      next_stage: 'review',
      context: {},
      created_at: createdAt,
    },
    events: [],
    work_orders: [],
    jobs: [],
    interventions: [],
    attachments: [],
    verification_evidence: [],
    summaries: {
      review_seat_policy: {
        minimum_seat_count: 1,
        planned_seat_count: 2,
        risk_seat_count: 3,
        floor_seat_count: 3,
        floor_source: 'risk',
      },
    },
  }
}

async function mockTaskPage(page: Page, activity: CompleteActivity) {
  await serveNextActionsFromActivity(page)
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
    if (url.pathname === `/v1/tasks/${activity.task.id}/activity`) {
      const view = boundedView(activity)
      return route.fulfill({
        json: {
          ...view,
          summaries: {
            ...view.summaries,
            review_seat_policy: {
              minimum_seat_count: 1,
              planned_seat_count: 2,
              risk_seat_count: 3,
              floor_seat_count: 3,
              floor_source: 'risk',
            },
          },
        },
      })
    }
    if (url.pathname === '/v1/tasks') {
      return route.fulfill({ json: [activity.task] })
    }
    if (url.pathname.endsWith('/events/stream')) {
      return route.fulfill({ status: 204 })
    }
    if (url.pathname.match(/^\/v1\/tasks\/[^/]+\/subscription$/)) {
      return route.fulfill({ json: { task_id: activity.task.id, status: 'subscribed' } })
    }
    if (isBoardLanePath(url.pathname)) return fulfillBoardLanes(route)
    return route.fulfill({ json: [] })
  })
}

// The frozen policy and review seat floor open from the Policy control in the
// task header's status row, and no policy card renders
// (component-web-task-surfaces invariant 76; DEC-192).
const policyPanel = (page: Page) => page.getByRole('dialog', { name: 'Frozen policy' })

async function openPolicy(page: Page) {
  const control = page.getByRole('button', { name: 'Policy', exact: true })
  await expect(control).toHaveAttribute('aria-expanded', 'false')
  await control.click()
  await expect(control).toHaveAttribute('aria-expanded', 'true')
  await expect(policyPanel(page)).toBeVisible()
  return control
}

test('the Policy control opens the frozen policy above the task sheet, and Escape closes it', async ({ page }) => {
  const activity = makeTaskActivity({
    id: 'frozen-policy-delta',
    later_round_review: 'delta',
    advisory_polish_skip_review: true,
  })
  await mockTaskPage(page, activity)
  await page.goto('/w/demo/tasks/frozen-policy-delta')
  const sheet = page.getByRole('dialog', { name: 'Task detail' })
  await expect(sheet.getByRole('heading', { name: 'Task frozen-policy-delta' })).toBeVisible()
  // No policy card renders on either route.
  await expect(page.getByLabel('Frozen policy')).toHaveCount(0)

  const control = await openPolicy(page)
  const panel = policyPanel(page)
  const fieldValue = (label: string) =>
    panel.locator('dl > div', { has: page.locator('dt', { hasText: label }) }).locator('dd')
  await expect(fieldValue('Later review rounds')).toHaveText('delta')
  await expect(fieldValue('Refresh review')).toHaveText('delta')
  await expect(fieldValue('Fail-fast review')).toHaveText('on')
  await expect(fieldValue('Max bounces')).toHaveText('3')
  await expect(fieldValue('Polish skip review')).toHaveText('on (200 lines)')
  await expect(fieldValue('Review seat floor')).toContainText('3 (risk)')
  await expect(fieldValue('Review seat floor')).toContainText('minimum 1, planned 2, risk 3')
  // The popover is the topmost layer at its own centre, above the z-40 sheet.
  expect(
    await panel.evaluate((element) => {
      const box = element.getBoundingClientRect()
      const top = document.elementFromPoint(box.left + box.width / 2, box.top + box.height / 2)
      return top !== null && element.contains(top)
    }),
  ).toBe(true)

  // Escape closes the popover alone, returns focus to the control, and keeps
  // the sheet open.
  await page.keyboard.press('Escape')
  await expect(panel).toHaveCount(0)
  await expect(control).toBeFocused()
  await expect(control).toHaveAttribute('aria-expanded', 'false')
  await expect(sheet).toBeVisible()
})

test('the Policy popover reads an empty frozen later_round_review as full', async ({ page }) => {
  const activity = makeTaskActivity({ id: 'frozen-policy-legacy' })
  await mockTaskPage(page, activity)
  await page.goto('/w/demo/tasks/frozen-policy-legacy/full')

  await openPolicy(page)
  await expect(policyPanel(page).locator('dd').first()).toHaveText('full')
  await expect(policyPanel(page).locator('dl > div', { hasText: 'Polish skip review' }).locator('dd')).toHaveText('off')
})

test('frozen policy visual check screenshots', async ({ page }) => {
  const dir = process.env.CONVEYOR_VISUAL_CHECK_DIR
  test.skip(!dir, 'visual check screenshots run only when CONVEYOR_VISUAL_CHECK_DIR is set')
  mkdirSync(dir!, { recursive: true })

  const activity = makeTaskActivity({
    id: 'frozen-policy-visual',
    later_round_review: 'delta',
    advisory_polish_skip_review: true,
  })
  await mockTaskPage(page, activity)

  for (const [width, height, name] of [
    [1440, 900, 'desktop'],
    [375, 812, 'mobile'],
  ] as const) {
    await page.setViewportSize({ width, height })
    await page.goto('/w/demo/tasks/frozen-policy-visual')
    await openPolicy(page)
    await page.screenshot({ path: join(dir!, `frozen-policy-${name}.png`) })
  }
})
