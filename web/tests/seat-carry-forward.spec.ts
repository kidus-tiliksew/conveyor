import { mkdirSync } from 'node:fs'
import { join } from 'node:path'
import { expect, test, type Page } from '@playwright/test'
import { callerIdentity } from './helpers/caller-identity'

const createdAt = '2026-12-18T02:00:00Z'
const round2At = '2026-12-18T02:10:00Z'
const head1 = '1111111111111111111111111111111111111111'
const head2 = '2222222222222222222222222222222222222222'

const carryTask = {
  id: 'task-carry-1',
  workspace: 'demo',
  source: 'operator',
  title: 'Carried-forward seat approval round card',
  body: 'Round 2 carries Seat 1 forward and opens Seat 2.',
  class: 'feature',
  level: 'task',
  plan_state: 'not_required',
  merge_approval: true,
  policy_version: 1,
  repo: 'conveyor',
  base_branch: 'main',
  branch: 'conveyor/task-carry-1',
  state: 'running',
  next_stage: 'review',
  context: {},
  created_at: createdAt,
}

async function mockCarryForwardDetail(page: Page) {
  await page.addInitScript(() => {
    localStorage.setItem('conveyor-workspace', 'demo')
  })
  await page.route('**/v1/**', async (route) => {
    const url = new URL(route.request().url())
    const path = url.pathname
    if (path === '/v1/me') {
      return route.fulfill({ json: callerIdentity({ id: 'usr_operator', role: 'operator' }, route.request()) })
    }
    if (path === '/v1/workspaces') {
      return route.fulfill({ json: [{ id: 'demo', name: 'Demo', role: 'operator', is_default: true }] })
    }
    if (path === '/v1/tasks/task-carry-1/activity') {
      return route.fulfill({
        json: {
          task: carryTask,
          work_orders: [
            {
              id: 'task-carry-1-review-2-seat-2',
              task_id: 'task-carry-1',
              job_id: 'task-carry-1-review-2-seat-2',
              stage: 'review',
              state: 'claimed',
              review_round: 2,
              review_seat: 2,
              review_scope: 'delta',
              baseline_sha: head1,
              head_sha: head2,
              agent: 'codex',
              model: 'gpt-5.4',
              required_model: 'gpt-5.4',
              execution_timeout: '30m',
              created_at: round2At,
              updated_at: round2At,
            },
          ],
          jobs: [
            {
              id: 'task-carry-1-review-2-seat-2',
              task_id: 'task-carry-1',
              stage: 'review',
              state: 'running',
              model_tier: 'gpt-5.4',
              started_at: round2At,
            },
          ],
          events: [],
          event_page: { events: [], has_more: false },
          interventions: [],
          summaries: {
            review_round_seats: {
              by_round: {
                '2': {
                  review_round: 2,
                  seat_count: 2,
                  seat_count_source: 'minimum',
                  minimum_seat_count: 2,
                  review_scope: 'delta',
                  baseline_sha: head1,
                  carried_seats: [
                    {
                      seat_index: 1,
                      approved_head_sha: head1,
                      carried_from_round: 1,
                      review_work_order_id: 'task-carry-1-review-1-seat-1',
                      covered_paths: ['internal/a.go'],
                    },
                  ],
                },
              },
              by_order: {},
            },
            review_round: {
              review_round: 2,
              seat_count: 2,
              seat_count_source: 'minimum',
              minimum_seat_count: 2,
              review_scope: 'delta',
              baseline_sha: head1,
            },
          },
        },
      })
    }
    if (path === '/v1/tasks/task-carry-1/findings') {
      return route.fulfill({ json: { findings: [] } })
    }
    if (path === '/v1/next-actions') {
      return route.fulfill({ json: { items: [] } })
    }
    if (path === '/v1/tasks/task-carry-1/next-action') {
      return route.fulfill({
        json: { label: 'Reviewing', actor: 'agent', kind: 'running', summary: 'Review in progress.', choices: [] },
      })
    }
    return route.fulfill({ json: [] })
  })
}

test('renders carried-forward seat approval beside opened delta seat', async ({ page }) => {
  await mockCarryForwardDetail(page)
  await page.goto('/w/demo/tasks/task-carry-1/full')

  await expect(page.getByText('Carried from round 1')).toBeVisible()
  await expect(page.locator('[data-seat-carried]')).toContainText(head1.slice(0, 7))
  await expect(page.locator('[data-seat-verdict="carried"]')).toBeVisible()
  await expect(page.getByText(`delta ${head1.slice(0, 7)}..${head2.slice(0, 7)}`)).toBeVisible()
})

const screenshotDir = process.env.CONVEYOR_SCREENSHOT_DIR || process.env.CONVEYOR_VISUAL_CHECK_DIR || ''

test('visual check screenshots at 375px and desktop', async ({ page }) => {
  test.skip(!screenshotDir, 'CONVEYOR_SCREENSHOT_DIR not set')
  mkdirSync(screenshotDir, { recursive: true })
  await mockCarryForwardDetail(page)

  await page.setViewportSize({ width: 375, height: 812 })
  await page.goto('/w/demo/tasks/task-carry-1/full')
  await expect(page.getByText('Carried from round 1')).toBeVisible()
  await page.screenshot({ path: join(screenshotDir, 'seat-carry-forward-375px.png'), fullPage: true })

  await page.setViewportSize({ width: 1280, height: 800 })
  await page.goto('/w/demo/tasks/task-carry-1/full')
  await expect(page.getByText('Carried from round 1')).toBeVisible()
  await page.screenshot({ path: join(screenshotDir, 'seat-carry-forward-desktop.png'), fullPage: true })
})
