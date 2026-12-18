import { expect, type Locator, type Page, test } from '@playwright/test'
import { callerIdentity } from './helpers/caller-identity'

// The shared page header shows its description once at every width
// (component-web-dashboard; DEC-185(5) through the Inbox header). Below the xl
// breakpoint the title block takes the full row, the description wraps under
// the title and badge, and the actions take the next row; from xl the
// description sits inline and wraps. One test walks the nine other pages that
// pass a description, over stubbed APIs, at five widths. With
// CONVEYOR_SCREENSHOT_DIR set, each page is captured at 375 px and at 1280 px.

const widths = [375, 768, 1024, 1279, 1280]
const screenshotWidths = new Set([375, 1280])
const now = '2026-12-18T10:00:00Z'

// Every capability the pages read for their header actions: crate creation,
// a planning proposal, and the Forum's sub-forum and thread acts.
const capabilities = [
  'view_workspace',
  'claim_work',
  'request_changes',
  'propose_documents',
  'create_tasks',
  'set_assignee',
  'operate_gates',
  'recover_work',
  'manage_reference_documents',
  'confirm_documents',
  'manage_membership',
  'manage_workspace',
  'forum_participate',
]

const subforum = (id: string, slug: string, name: string) => ({
  id,
  slug,
  name,
  description: '',
  humans_only: false,
  max_agent_rounds: 3,
  archived_at: null,
  created_at: now,
  updated_at: now,
})

interface Caller {
  path: string
  title: string
  description: string
  // The badge beside the title, when the page passes one.
  badge?: string
  // The controls in the header's action row, by role and accessible name.
  actions: { role: 'button' | 'combobox'; name: string }[]
  // A header badge or chip in the action row, by its text.
  actionText?: string[]
}

const callers: Caller[] = [
  {
    path: 'blueprints',
    title: 'Blueprint history',
    description: 'Read-only records of legacy blueprints and the tasks they fanned out.',
    badge: '0',
    actions: [],
  },
  {
    path: 'crates',
    title: 'Crates',
    description: 'Groups of tasks that ship together.',
    badge: '0',
    actions: [{ role: 'button', name: 'New crate' }],
  },
  {
    path: 'decisions',
    title: 'Decisions',
    description: 'The choices that govern how this system works, and the ones that replaced them.',
    actions: [],
  },
  {
    path: 'forum',
    title: 'Forum',
    description: 'Forum posts are discussion. They do not change tasks or documents.',
    actions: [
      { role: 'button', name: 'Add sub-forum' },
      { role: 'button', name: 'New thread' },
    ],
  },
  {
    path: 'monitor',
    title: 'Repository monitor',
    description: 'Post-merge signals and out-of-pipeline drift entering the normal Conveyor intake.',
    actions: [],
    actionText: ['Enabled'],
  },
  {
    path: 'planning',
    title: 'Planning',
    description:
      'Explore freely or propose a delivery bundle. Requirement drafting lives beside the document in Requirements.',
    actions: [
      { role: 'combobox', name: 'Planning goal' },
      { role: 'button', name: 'New session' },
    ],
  },
  {
    path: 'requirements',
    title: 'Requirements',
    description: 'What this product should do, written down and confirmed.',
    actions: [],
  },
  {
    path: 'settings',
    title: 'Settings',
    description: 'Your access and connection settings.',
    actions: [],
  },
  {
    path: 'system-design',
    title: 'System Design',
    description: 'How this system works today, written down and confirmed.',
    actions: [],
  },
]

async function serve(page: Page) {
  await page.addInitScript(() => localStorage.setItem('conveyor-workspace', 'demo'))
  await page.route('**/v1/**', async (route) => {
    const request = route.request()
    const path = new URL(request.url()).pathname
    if (path === '/v1/workspaces') return route.fulfill({ json: [{ id: 'demo', name: 'Demo' }] })
    if (path === '/v1/me')
      return route.fulfill({
        json: callerIdentity(
          { id: 'usr_operator', display_name: 'Ada Operator', role: 'operator', capabilities },
          request,
        ),
      })
    if (path === '/v1/workspace') return route.fulfill({ json: { workspace: 'demo', repos: ['conveyor'] } })
    if (path === '/v1/pending-proposals')
      return route.fulfill({
        json: {
          items: [],
          attention: { task_count: 0, pending_proposal_count: 0, operator_decisions: 0, total: 0 },
        },
      })
    if (path === '/v1/monitor')
      return route.fulfill({
        json: {
          workspace_id: 'demo',
          enabled: true,
          observations: [],
          observations_total: 0,
          drift: [],
          drift_count: 0,
        },
      })
    if (path === '/v1/workspaces/demo/forum/subforums')
      return route.fulfill({
        json: {
          subforums: [
            subforum('default-product', 'product', 'Product'),
            subforum('default-architecture', 'architecture', 'Architecture'),
          ],
        },
      })
    if (path === '/v1/workspaces/demo/forum/threads')
      return route.fulfill({ json: { threads: [] }, headers: { 'X-Conveyor-Total': '0' } })
    if (path.endsWith('/events/stream')) return route.fulfill({ status: 204, body: '' })
    return route.fulfill({ json: [] })
  })
}

// The header of the page whose level-one heading is `title`.
const headerOf = (page: Page, title: string) =>
  page.locator('header').filter({ has: page.getByRole('heading', { level: 1, name: title, exact: true }) })

type Box = { name: string; x: number; y: number; width: number; height: number }

async function boxOf(name: string, locator: Locator): Promise<Box> {
  const box = await locator.boundingBox()
  expect(box, `${name} has a box`).not.toBeNull()
  return { name, ...(box as { x: number; y: number; width: number; height: number }) }
}

function overlaps(a: Box, b: Box) {
  return (
    a.x < b.x + b.width - 0.5 && b.x < a.x + a.width - 0.5 && a.y < b.y + b.height - 0.5 && b.y < a.y + a.height - 0.5
  )
}

test('every other page header shows its description once, beside a title, badge, and actions that never overlap', async ({
  context,
}, testInfo) => {
  const dir = process.env.CONVEYOR_SCREENSHOT_DIR
  for (const caller of callers) {
    await test.step(caller.path, async () => {
      const page = await context.newPage()
      await serve(page)
      await page.setViewportSize({ width: widths[0], height: 900 })
      await page.goto(`/w/demo/${caller.path}`)
      const header = headerOf(page, caller.title)
      await expect(header).toHaveCount(1)
      const description = header.locator('[data-page-header-description]')
      for (const width of widths) {
        await page.setViewportSize({ width, height: 900 })
        const at = `${caller.path} at ${width} px`
        // One visible, whole description on the page: the Forum notice too.
        await expect(description, at).toHaveCount(1)
        await expect(description, at).toBeVisible()
        await expect(description, at).toHaveText(caller.description)
        await expect(page.getByText(caller.description, { exact: true }), at).toHaveCount(1)

        const title = header.getByRole('heading', { level: 1, name: caller.title, exact: true })
        await expect(title, at).toBeVisible()
        const parts = [await boxOf(`${at}: title`, title), await boxOf(`${at}: description`, description)]
        if (caller.badge) {
          const badge = header.getByText(caller.badge, { exact: true })
          await expect(badge, at).toBeVisible()
          parts.push(await boxOf(`${at}: badge`, badge))
        }
        for (const action of caller.actions) {
          const control = header.getByRole(action.role, { name: action.name, exact: true })
          await expect(control, at).toBeVisible()
          parts.push(await boxOf(`${at}: ${action.name}`, control))
        }
        for (const text of caller.actionText ?? []) {
          const chip = header.getByText(text, { exact: true })
          await expect(chip, at).toBeVisible()
          parts.push(await boxOf(`${at}: ${text}`, chip))
        }
        // Nothing overlaps, and everything stays inside the viewport.
        for (const [index, a] of parts.entries()) {
          expect(a.x, `${a.name} starts inside the viewport`).toBeGreaterThanOrEqual(-0.5)
          expect(a.x + a.width, `${a.name} ends inside the viewport`).toBeLessThanOrEqual(width + 0.5)
          for (const b of parts.slice(index + 1)) expect(overlaps(a, b), `${a.name} overlaps ${b.name}`).toBe(false)
        }
        // No text is clipped: the description and title show all of their
        // content, and neither the header nor the page scrolls sideways.
        const clipped = await header.evaluate((node) =>
          [node, ...node.querySelectorAll('h1, [data-page-header-description]')]
            .filter(
              (element) =>
                element.scrollWidth > element.clientWidth + 1 || element.scrollHeight > element.clientHeight + 1,
            )
            .map((element) => element.tagName),
        )
        expect(clipped, `${at}: clipped header parts`).toEqual([])
        const overflow = await page.evaluate(
          () => document.documentElement.scrollWidth - document.documentElement.clientWidth,
        )
        expect(overflow, `${at}: page overflow`).toBeLessThanOrEqual(0)

        if (dir && screenshotWidths.has(width)) {
          await page.waitForLoadState('networkidle')
          await page.evaluate(() => document.fonts.ready)
          const file = `page-header-${caller.path}-${width}.png`
          await testInfo.attach(file, {
            body: await page.screenshot({ path: `${dir}/${file}` }),
            contentType: 'image/png',
          })
        }
      }
      await page.close()
    })
  }
})
