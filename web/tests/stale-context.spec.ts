import { expect, type Page, type Route } from '@playwright/test'
import { boardLaneNames, fulfillBoardLanes, isBoardLanePath } from './helpers/board-lanes'
import { generateLedger, test } from './helpers/bounded-detail'
import { callerIdentity } from './helpers/caller-identity'
import { captureWidths } from './helpers/visual-check'

// Stale context on the Board card and in the task view. A stale task shows a
// badge on its card and a notice that lists each changed document or decision. A person
// who may decide gates accepts the changes after a preview, and an older
// revision is refused and the notice reads the task again.

const taskId = 'stale-task'
const changes = [
  { kind: 'system_design', id: 'component-crates', pinned_version: 19, current_version: 20, reason: 'new_version' },
  { kind: 'decision', id: 'DEC-300', superseded_by: 'DEC-310', reason: 'superseded' },
]

type StaleServer = { stale: boolean; acks: string[]; refuse: boolean; planState?: string }

async function serve(page: Page, state: StaleServer, capabilities = ['operate_gates']) {
  await page.addInitScript(() => localStorage.setItem('conveyor-workspace', 'demo'))
  const { item } = generateLedger({ taskId, total: 40, reconciled: 20, human: 2, title: 'Show the crate branch' })
  await page.route('**/v1/**', async (route: Route) => {
    const request = route.request()
    const path = new URL(request.url()).pathname
    if (path === '/v1/workspaces') return route.fulfill({ json: [{ id: 'demo', name: 'Demo' }] })
    if (path === '/v1/me')
      return route.fulfill({ json: callerIdentity({ id: 'usr_operator', role: 'operator', capabilities }, request) })
    if (path === '/v1/workspace') return route.fulfill({ json: { workspace: 'demo', repos: ['widgets'] } })
    if (path.endsWith('/stream')) return route.fulfill({ status: 204, body: '' })
    if (path === '/v1/pending-proposals')
      return route.fulfill({ json: { items: [], attention: { total: 0, task_count: 0, pending_proposal_count: 0 } } })
    const stale = { revision: 'rev-2', policy: 'warn', changes }
    if (isBoardLanePath(path)) {
      const row = {
        task: { id: taskId, workspace: 'demo', title: 'Show the crate branch', repo: 'widgets', state: 'queued' },
        last_event_at: '2027-01-02T09:00:00Z',
        needs_attention: false,
        next_action: { label: 'Waiting for an agent', actor: 'agent', kind: 'waiting', judgment: false, summary: '' },
        ...(state.stale ? { stale_context: { revision: 'rev-2', policy: 'warn', change_count: 2 } } : {}),
      }
      return fulfillBoardLanes(
        route,
        Object.fromEntries(boardLaneNames.map((name) => [name, name === 'implement' ? [row] : []])),
      )
    }
    if (path === `/v1/tasks/${taskId}/activity`) {
      // The server offers a replacement plan for a stale task whose plan is
      // approved, and not for a clean one.
      const planned = state.planState
        ? {
            task: { ...item.task, plan_state: state.planState },
            plan_acts: { set_needed: false, set_not_required: false, attach: state.stale },
          }
        : {}
      return route.fulfill({ json: { ...item, ...planned, ...(state.stale ? { stale_context: stale } : {}) } })
    }
    if (path === `/v1/tasks/${taskId}/next-action`)
      return route.fulfill({
        json: {
          label: 'Waiting for an agent',
          actor: 'agent',
          kind: 'waiting',
          judgment: false,
          summary: '',
          choices: [],
          details: {},
        },
      })
    if (request.method() === 'POST' && path === `/v1/tasks/${taskId}/ack-stale`) {
      state.acks.push(request.postData() ?? '')
      if (state.refuse)
        return route.fulfill({
          status: 409,
          json: {
            error: 'stale_context_revision_changed',
            message: `The stale context of task ${taskId} changed after you read it.`,
            unchanged: 'Nothing changed. The task keeps its saved versions.',
          },
        })
      state.stale = false
      return route.fulfill({ json: { task_id: taskId, changed: true, cleared: changes } })
    }
    return route.fulfill({ json: [] })
  })
}

const notice = (page: Page) => page.getByRole('region', { name: 'Stale context' })

test('a stale task shows a badge on its card and lists each change in the task view', async ({ page }) => {
  await serve(page, { stale: true, acks: [], refuse: false })
  await page.goto('/')
  const card = page.getByRole('link', { name: /^Show the crate branch/ })
  await expect(card.getByText('Stale context')).toBeVisible()
  await captureWidths(page, 'stale-context-board', card)

  await page.goto(`/w/demo/tasks/${taskId}/full`)
  await expect(notice(page)).toBeVisible()
  await expect(notice(page)).toContainText('System Design component-crates moved from version 19 to version 20.')
  await expect(notice(page)).toContainText('Decision DEC-300 was replaced by DEC-310.')
  await expect(notice(page)).toContainText('A claim will still go ahead')
  await expect(page.getByText('Stale context', { exact: true }).first()).toBeVisible()
  await captureWidths(page, 'stale-context-task', notice(page))
})

test('a person who may decide gates accepts the changes after a preview', async ({ page }) => {
  const state = { stale: true, acks: [] as string[], refuse: false }
  await serve(page, state)
  await page.goto(`/w/demo/tasks/${taskId}/full`)
  await notice(page).getByRole('button', { name: 'Accept the changes' }).click()
  const dialog = page.getByRole('dialog', { name: 'Accept the changes' })
  await expect(dialog).toContainText('Decision DEC-300 was replaced by DEC-310.')
  await captureWidths(page, 'stale-context-accept', dialog)
  await dialog.getByRole('button', { name: 'Accept the changes' }).click()
  await expect(notice(page)).toHaveCount(0)
  expect(state.acks).toEqual(['{"revision":"rev-2"}'])
})

test('an older revision is refused, and a person without the gate right sees no accept button', async ({ page }) => {
  const state = { stale: true, acks: [] as string[], refuse: true }
  await serve(page, state)
  await page.goto(`/w/demo/tasks/${taskId}/full`)
  await notice(page).getByRole('button', { name: 'Accept the changes' }).click()
  const dialog = page.getByRole('dialog', { name: 'Accept the changes' })
  await dialog.getByRole('button', { name: 'Accept the changes' }).click()
  await expect(dialog).toContainText('changed after you read it')
  await expect(notice(page)).toContainText('component-crates')

  await page.unrouteAll({ behavior: 'ignoreErrors' })
  await serve(page, { stale: true, acks: [], refuse: false }, [])
  await page.goto(`/w/demo/tasks/${taskId}/full`)
  await expect(notice(page)).toContainText('A person who may decide gates can accept the changes.')
  await expect(notice(page).getByRole('button', { name: 'Accept the changes' })).toHaveCount(0)
})

test('a stale task with an approved plan offers a replacement plan, and a clean one does not', async ({ page }) => {
  await serve(page, { stale: true, acks: [], refuse: false, planState: 'completed' })
  await page.goto(`/w/demo/tasks/${taskId}/full`)
  await expect(notice(page)).toContainText('You can also attach a replacement plan.')
  await expect(page.getByRole('button', { name: 'Attach plan' })).toBeVisible()

  await page.unrouteAll({ behavior: 'ignoreErrors' })
  await serve(page, { stale: false, acks: [], refuse: false, planState: 'completed' })
  await page.goto(`/w/demo/tasks/${taskId}/full`)
  await expect(notice(page)).toHaveCount(0)
  await expect(page.getByRole('button', { name: 'Attach plan' })).toHaveCount(0)
})
