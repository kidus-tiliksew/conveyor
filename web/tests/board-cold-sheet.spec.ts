import { expect, type Page, test } from '@playwright/test'
import { fulfillBoardLanes, isBoardLanePath } from './helpers/board-lanes'
import { callerIdentity } from './helpers/caller-identity'
import { installQueryClientProbe, withQueryClient } from './helpers/query-client'

// A link that opens a task sheet over a Board with nothing loaded reads the
// task first. The Board's own slow read waits until the task's detail answers
// or the sheet closes, in the kanban view and in the map view. A Board that
// already shows its columns keeps them while a sheet opens over it. Every "no
// request" check first finds the Board's query mounted and idle in the cache.

const at = '2026-12-01T09:00:00Z'
const task = {
  id: 'cold-task',
  workspace: 'demo',
  title: 'Cold task',
  repo: 'conveyor',
  branch: 'conveyor/cold-task',
  state: 'running',
  created_at: at,
}
const nextAction = {
  label: 'Working',
  actor: 'agent',
  kind: 'working',
  judgment: false,
  summary: 'An agent is working on the task.',
  deadline: null,
}
const detail = {
  task,
  last_event_at: at,
  needs_attention: false,
  next_action: nextAction,
  jobs: [],
  events: [],
  work_orders: [],
  reviews: [],
  interventions: [],
  attachments: [],
  plan: { state: 'approved', version: 1 },
}
const card = { task, latest_stage: 'implement', last_event_at: at, needs_attention: false }

type Server = { sent: string[]; holdDetail: () => void; releaseDetail: () => void }

async function mockServer(page: Page): Promise<Server> {
  const sent: string[] = []
  let held: Promise<void> = Promise.resolve()
  let release = () => {}
  await page.addInitScript(() => localStorage.setItem('conveyor-workspace', 'demo'))
  await page.route('**/v1/**', async (route) => {
    const path = new URL(route.request().url()).pathname
    sent.push(path)
    if (path === '/v1/workspaces') return route.fulfill({ json: [{ id: 'demo', name: 'Demo' }] })
    if (path === '/v1/me')
      return route.fulfill({
        json: callerIdentity({ id: 'operator', email: 'operator@example.test', role: 'operator' }, route.request()),
      })
    if (path === '/v1/workspace') return route.fulfill({ json: { workspace: 'demo', repos: [{ name: 'conveyor' }] } })
    if (path === '/v1/pending-proposals')
      return route.fulfill({ json: { items: [], attention: { total: 0, task_count: 0, pending_proposal_count: 0 } } })
    if (path === `/v1/tasks/${task.id}/activity`) {
      await held
      return route.fulfill({ json: detail })
    }
    if (path === `/v1/tasks/${task.id}/next-action`)
      return route.fulfill({ json: { ...nextAction, choices: [], details: {} } })
    if (isBoardLanePath(path)) return fulfillBoardLanes(route, { implement: [card] })
    if (path.endsWith('/stream')) return route.fulfill({ status: 204 })
    return route.fulfill({ json: [] })
  })
  return {
    sent,
    holdDetail: () => {
      held = new Promise((resolve) => {
        release = resolve
      })
    },
    releaseDetail: () => release(),
  }
}

// The Board query whose key starts with `prefix`, as the cache holds it.
async function boardQuery(page: Page, prefix: readonly string[]) {
  return withQueryClient(
    page,
    (client, keyPrefix) => {
      type Entry = {
        queryKey: readonly unknown[]
        getObserversCount(): number
        state: { status: string; fetchStatus: string }
      }
      const entries = client.getQueryCache().getAll() as unknown as Entry[]
      return entries
        .filter((entry) => keyPrefix.every((part, index) => entry.queryKey[index] === part))
        .map((entry) => ({
          mounted: entry.getObserversCount() > 0,
          status: entry.state.status,
          fetchStatus: entry.state.fetchStatus,
        }))
    },
    prefix,
  )
}

const lanesKey = ['activity', 'demo', 'board-lanes'] as const
const mapKey = ['task-map', 'demo'] as const
const heldQuery = [{ mounted: true, status: 'pending', fetchStatus: 'idle' }]

test('a cold task link reads the task before the Board behind it', async ({ page }) => {
  await installQueryClientProbe(page)
  const server = await mockServer(page)
  const reads = (path: (sent: string) => boolean) => server.sent.filter(path).length
  const lanes = (sent: string) => isBoardLanePath(sent)
  const map = (sent: string) => sent === '/v1/task-map'
  const sheet = page.getByRole('dialog', { name: 'Task detail' })
  const rows = [
    { name: 'kanban, the detail answers', search: '', key: lanesKey, read: lanes, end: 'answer' },
    { name: 'map, the detail answers', search: '?view=map', key: mapKey, read: map, end: 'answer' },
    { name: 'kanban, the sheet closes first', search: '', key: lanesKey, read: lanes, end: 'close' },
  ] as const
  for (const row of rows) {
    await test.step(row.name, async () => {
      server.sent.length = 0
      server.holdDetail()
      await page.goto(`/w/demo/tasks/${task.id}${row.search}`)
      await expect.poll(() => reads((sent) => sent === `/v1/tasks/${task.id}/activity`)).toBeGreaterThan(0)
      await expect.poll(() => boardQuery(page, row.key)).toEqual(heldQuery)
      expect(reads(row.read)).toBe(0)
      if (row.end === 'answer') {
        server.releaseDetail()
        await expect(sheet.getByRole('heading', { name: task.title })).toBeVisible()
      } else {
        await sheet.getByRole('button', { name: 'Close panel' }).click()
        await expect(sheet).toHaveCount(0)
      }
      await expect.poll(() => reads(row.read)).toBeGreaterThan(0)
      if (row.read === lanes) await expect(page.locator(`a[href$="/tasks/${task.id}"]`)).toHaveCount(1)
      server.releaseDetail()
    })
  }

  await test.step('a loaded Board keeps its columns while a sheet opens', async () => {
    server.sent.length = 0
    await page.goto('/w/demo/')
    const link = page.locator(`a[href$="/tasks/${task.id}"]`)
    await expect(link).toHaveCount(1)
    const loaded = reads(lanes)
    server.holdDetail()
    await link.click()
    await expect(sheet).toBeVisible()
    await expect(link).toHaveCount(1)
    expect(reads(lanes)).toBe(loaded)
    server.releaseDetail()
    await expect(sheet.getByRole('heading', { name: task.title })).toBeVisible()
  })
})
