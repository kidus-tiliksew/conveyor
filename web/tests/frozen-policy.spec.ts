import { mkdirSync } from 'node:fs'
import { join } from 'node:path'
import { expect, type Page } from '@playwright/test'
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
    return route.fulfill({ json: [] })
  })
}

test('task detail FrozenPolicyCard renders frozen policy fields and seat floor breakdown', async ({ page }) => {
  const activity = makeTaskActivity({
    id: 'frozen-policy-delta',
    later_round_review: 'delta',
    advisory_polish_skip_review: true,
  })
  await mockTaskPage(page, activity)
  await page.goto('/w/demo/tasks/frozen-policy-delta')

  const card = page.getByLabel('Frozen policy')
  await expect(card).toBeVisible()
  const fieldValue = (label: string) =>
    card.locator('dl > div', { has: page.locator('dt', { hasText: label }) }).locator('dd')
  await expect(fieldValue('Later review rounds')).toHaveText('delta')
  await expect(fieldValue('Refresh review')).toHaveText('delta')
  await expect(fieldValue('Fail-fast review')).toHaveText('on')
  await expect(fieldValue('Max bounces')).toHaveText('3')
  await expect(fieldValue('Polish skip review')).toHaveText('on (200 lines)')
  await expect(fieldValue('Review seat floor')).toContainText('3 (risk)')
  await expect(fieldValue('Review seat floor')).toContainText('minimum 1, planned 2, risk 3')
})

test('task detail FrozenPolicyCard displays empty frozen later_round_review as full', async ({ page }) => {
  const activity = makeTaskActivity({ id: 'frozen-policy-legacy' })
  await mockTaskPage(page, activity)
  await page.goto('/w/demo/tasks/frozen-policy-legacy')

  const card = page.getByLabel('Frozen policy')
  await expect(card).toBeVisible()
  await expect(card.locator('dd').first()).toHaveText('full')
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

  await page.setViewportSize({ width: 1440, height: 900 })
  await page.goto('/w/demo/tasks/frozen-policy-visual')
  await expect(page.getByLabel('Frozen policy')).toBeVisible()
  await page.screenshot({ path: join(dir!, 'frozen-policy-desktop.png'), fullPage: true })

  await page.setViewportSize({ width: 375, height: 812 })
  await expect(page.getByLabel('Frozen policy')).toBeVisible()
  await page.screenshot({ path: join(dir!, 'frozen-policy-mobile.png'), fullPage: true })
})
