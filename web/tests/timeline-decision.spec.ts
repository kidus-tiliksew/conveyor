import { expect, test, type Page } from '@playwright/test'
import { callerIdentity } from './helpers/caller-identity'
import { captureWidths } from './helpers/visual-check'

const taskId = 'task-decision-fold'
const at = '2027-01-02T09:00:00Z'

// Verification feedback arrives as separate lines: the summary, then each
// finding. The finding here is long enough to fill many lines on any width.
const summaryLine = 'Verification failed: 1 of 3 checks did not pass.'
const findingLine = `Finding: ${'The timeline card repeats the whole feedback and pushes later entries off the screen. '.repeat(20).trim()}`
const longComment = `${summaryLine}\n${findingLine}`
const shortComment = 'Please keep the old button label.'

const task = {
  id: taskId,
  workspace: 'demo',
  source: 'operator',
  title: 'Fold long decision feedback',
  body: 'A task whose timeline holds a long and a short decision comment.',
  class: 'feature',
  level: 'task',
  plan_state: 'not_required',
  merge_approval: false,
  policy_version: 1,
  repo: 'conveyor',
  base_branch: 'main',
  branch: `conveyor/${taskId}`,
  state: 'running',
  next_stage: 'implement',
  context: {},
  created_at: at,
}

async function mockDecisionTask(page: Page) {
  await page.addInitScript(() => {
    localStorage.setItem('conveyor-workspace', 'demo')
  })
  await page.route('**/v1/**', async (route) => {
    const path = new URL(route.request().url()).pathname
    if (path === '/v1/me') {
      return route.fulfill({ json: callerIdentity({ id: 'usr_operator', role: 'operator' }, route.request()) })
    }
    if (path === '/v1/workspaces') {
      return route.fulfill({ json: [{ id: 'demo', name: 'Demo', role: 'operator', is_default: true }] })
    }
    if (path === `/v1/tasks/${taskId}/activity`) {
      return route.fulfill({
        json: {
          task,
          work_orders: [],
          jobs: [],
          events: [],
          event_page: { events: [], has_more: false },
          interventions: [
            {
              id: 1,
              task_id: taskId,
              actor_id: 'conveyor',
              actor_role: 'system',
              action: 'redirect',
              reason_code: 'verification-failed',
              comment: longComment,
              at,
            },
            {
              id: 2,
              task_id: taskId,
              actor_id: 'user:usr_operator',
              actor_role: 'human',
              action: 'redirect',
              reason_code: 'changes-requested',
              comment: shortComment,
              at: '2027-01-02T09:05:00Z',
            },
          ],
        },
      })
    }
    if (path === `/v1/tasks/${taskId}/findings`) return route.fulfill({ json: { findings: [] } })
    if (path === '/v1/next-actions') return route.fulfill({ json: { items: [] } })
    if (path === `/v1/tasks/${taskId}/next-action`) {
      return route.fulfill({
        json: {
          label: 'Implementing',
          actor: 'agent',
          kind: 'running',
          summary: 'Implementation is running.',
          choices: [],
        },
      })
    }
    return route.fulfill({ json: [] })
  })
}

test('a long decision comment folds, opens and keeps its lines, and a short one shows whole', async ({ page }) => {
  await mockDecisionTask(page)
  await page.goto(`/w/demo/tasks/${taskId}/full`)
  const timeline = page.getByRole('region', { name: 'Execution event timeline' })
  const comments = timeline.locator('[data-decision-comment]')
  await expect(comments).toHaveCount(2)
  const long = comments.filter({ hasText: summaryLine })
  const short = comments.filter({ hasText: shortComment })
  const longText = long.locator('p')
  const viewport = long.locator('[id]').first()

  // Folded: about five lines show, and the whole text stays in the page.
  const toggle = long.getByRole('button', { name: 'Show full feedback' })
  await expect(toggle).toBeVisible()
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')
  await expect(toggle).toHaveAttribute('aria-controls', (await viewport.getAttribute('id')) ?? '')
  expect((await toggle.boundingBox())?.height).toBeGreaterThanOrEqual(32)
  await expect(longText).toHaveText(longComment)
  expect((await viewport.boundingBox())?.height).toBeLessThanOrEqual(121)
  expect((await longText.boundingBox())?.height).toBeGreaterThan(240)
  await captureWidths(page, 'timeline-decision-folded-light', long)

  // Open: the whole comment shows, and the finding starts its own line.
  await toggle.click()
  const less = long.getByRole('button', { name: 'Show less' })
  await expect(less).toHaveAttribute('aria-expanded', 'true')
  await expect.poll(async () => (await viewport.boundingBox())?.height).toBeGreaterThan(240)
  const lines = await longText.evaluate((element, summary) => {
    const text = element.firstChild as Text
    const range = document.createRange()
    const rect = (start: number) => {
      range.setStart(text, start)
      range.setEnd(text, start + 1)
      return range.getBoundingClientRect()
    }
    const last = rect(summary.length - 1)
    const first = rect(summary.length + 1)
    return {
      left: element.getBoundingClientRect().left,
      summaryTop: last.top,
      findingTop: first.top,
      findingLeft: first.left,
    }
  }, summaryLine)
  expect(lines.findingTop).toBeGreaterThan(lines.summaryTop)
  expect(Math.abs(lines.findingLeft - lines.left)).toBeLessThan(1)
  await captureWidths(page, 'timeline-decision-open-light', long)

  // Show less folds it again.
  await less.click()
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')
  await expect.poll(async () => (await viewport.boundingBox())?.height).toBeLessThanOrEqual(121)

  // A short comment shows whole, with no toggle.
  await expect(short.getByText(shortComment)).toBeVisible()
  await expect(short.getByRole('button')).toHaveCount(0)

  await page.emulateMedia({ colorScheme: 'dark' })
  await captureWidths(page, 'timeline-decision-folded-dark', long)
  await toggle.click()
  await expect(less).toBeVisible()
  await captureWidths(page, 'timeline-decision-open-dark', long)
})
