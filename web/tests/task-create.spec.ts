import { expect, type Locator, type Page, type Route } from '@playwright/test'
import { fulfillBoardLanes, isBoardLanePath } from './helpers/board-lanes'
import { test } from './helpers/bounded-detail'
import { callerIdentity } from './helpers/caller-identity'
import { waitForSheetSettled } from './helpers/sheet'

const createdAt = '2026-07-18T00:00:00Z'

// The description editor; the optional Plan field is the sheet's other
// textarea (component-web-task-surfaces invariant 63).
function descriptionEditor(page: Page) {
  return page.getByRole('dialog', { name: 'New task' }).getByRole('textbox', { name: 'Task description' })
}

const descriptionHint =
  'Explain what changes and why in plain words, in under 200 words. Leave technical detail for the plan. Conveyor writes the task title.'

async function mockTaskCreateAPIs(
  page: Page,
  options: {
    taskList?: 'success' | 'error' | 'delayed'
    createDependencyError?: boolean
    candidates?: Array<Record<string, unknown>>
    role?: 'viewer' | 'executor' | 'contributor' | 'maintainer' | 'operator'
    // The default plan state that the decision mode read serves; null fails
    // that read.
    defaultPlanState?: 'needed' | 'not_required' | null
    defaultMergeApproval?: boolean
    createRefusal?: { status: number; message: string }
    // Holds the answer to the create request until releaseCreate runs.
    holdCreate?: boolean
    capabilities?: string[]
  } = {},
) {
  let submitted = ''
  // The created task carries the description that the form sent.
  let createdBody = ''
  let taskListRequests = 0
  let taskListQuery = ''
  let workerRequests = 0
  let releaseTaskList = () => {}
  const taskListGate = new Promise<void>((resolve) => {
    releaseTaskList = resolve
  })
  let releaseCreate = () => {}
  const createGate = new Promise<void>((resolve) => {
    releaseCreate = resolve
  })
  await page.addInitScript(() => {
    localStorage.setItem('conveyor-workspace', 'demo')
  })
  await page.route('**/v1/**', async (route: Route) => {
    const url = new URL(route.request().url())
    if (url.pathname === '/v1/workspaces') {
      await route.fulfill({
        json: [{ id: 'demo', name: 'Demo', config_version: 1, created_at: '2026-07-18T00:00:00Z' }],
      })
      return
    }
    if (url.pathname === '/v1/me') {
      const role = options.role ?? 'operator'
      await route.fulfill({
        json: callerIdentity({ id: `usr_${role}`, role, capabilities: options.capabilities }, route.request()),
      })
      return
    }
    if (url.pathname === '/v1/workspace') {
      await route.fulfill({
        json: {
          workspace: 'demo',
          database: 'postgres',
          max_bounces: 2,
          repos: [
            { name: 'conveyor', base: 'main' },
            { name: 'api', base: 'develop' },
          ],
        },
      })
      return
    }
    if (url.pathname.endsWith('/decision-mode')) {
      if (options.defaultPlanState === null) return route.fulfill({ status: 500, body: 'internal server error' })
      await route.fulfill({
        json: {
          mode: null,
          effective_mode: 'ask',
          source: 'default',
          task_defaults: {
            plan_state: options.defaultPlanState ?? 'needed',
            merge_approval: options.defaultMergeApproval ?? true,
          },
        },
      })
      return
    }
    // The server serves no worker routes (DEC-97(1)); a read here is a regression.
    if (url.pathname.startsWith('/v1/workers')) {
      workerRequests++
      await route.fulfill({ status: 404, json: { error: 'not_found' } })
      return
    }
    if (url.pathname === '/v1/requirements') {
      expect(route.request().headers().authorization).toBeUndefined()
      await route.fulfill({
        json: [
          {
            requirement: { id: 'req-context', title: 'Confirmed product outcome', current_version: 1 },
            current_version: { requirement_id: 'req-context', version: 1, confirmed: true },
            pending_versions: [],
            serving_blueprints: [],
            planning_sessions: [],
            artifacts: [],
          },
          {
            requirement: { id: 'req-second', title: 'Operators can resume a stalled task', current_version: 3 },
            current_version: { requirement_id: 'req-second', version: 3, confirmed: true },
            pending_versions: [],
            serving_blueprints: [],
            planning_sessions: [],
            artifacts: [],
          },
          {
            // Never confirmed: it has no current version and must stay unselectable.
            requirement: { id: 'req-draft', title: 'Unconfirmed product outcome', current_version: 0 },
            current_version: null,
            pending_versions: [],
            serving_blueprints: [],
            planning_sessions: [],
            artifacts: [],
          },
        ],
      })
      return
    }
    if (url.pathname === '/v1/system-designs') {
      expect(route.request().headers().authorization).toBeUndefined()
      await route.fulfill({
        json: [
          {
            document: { id: 'design-context', title: 'Confirmed technical guidance', current_version: 2 },
            current_version: { document_id: 'design-context', version: 2, confirmed: true },
            pending_versions: [],
            versions: [],
            drift: [],
          },
          {
            document: { id: 'design-draft', title: 'Unconfirmed technical guidance', current_version: 0 },
            current_version: null,
            pending_versions: [],
            versions: [],
            drift: [],
          },
        ],
      })
      return
    }
    if (url.pathname === '/v1/tasks' && route.request().method() === 'POST') {
      submitted = route.request().postData() ?? ''
      createdBody = String(submittedTask(submitted).body)
      if (options.holdCreate) await createGate
      if (options.createRefusal) {
        await route.fulfill({ status: options.createRefusal.status, json: { error: options.createRefusal.message } })
        return
      }
      if (options.createDependencyError) {
        await route.fulfill({
          status: 400,
          contentType: 'application/json',
          json: { error: 'invalid_dependencies', message: 'The selected dependency creates a cycle.' },
        })
        return
      }
      await route.fulfill({
        status: 201,
        json: {
          id: 'generated',
          workspace: 'demo',
          title: 'Generated title',
          body: createdBody,
          repo: 'conveyor',
          state: 'queued',
          created_at: '2026-07-18T00:00:00Z',
        },
      })
      return
    }
    if (url.pathname === '/v1/tasks' && route.request().method() === 'GET') {
      taskListRequests++
      taskListQuery = url.search
      if (options.taskList === 'delayed') await taskListGate
      if (options.taskList === 'error') {
        await route.fulfill({ status: 401, body: 'unauthorized' })
        return
      }
      await route.fulfill({
        json: options.candidates ?? [
          {
            id: '260729-dependency',
            workspace: 'demo',
            title: 'Finish persistence first',
            body: '',
            repo: 'conveyor',
            state: 'running',
            created_at: createdAt,
          },
          {
            id: '260729-cross-repo',
            workspace: 'demo',
            title: 'Publish API contract',
            body: '',
            repo: 'api',
            state: 'running',
            created_at: createdAt,
          },
          {
            id: '260729-terminal',
            workspace: 'demo',
            title: 'Already merged',
            body: '',
            repo: 'conveyor',
            state: 'merged',
            created_at: createdAt,
          },
        ],
      })
      return
    }
    if (url.pathname === '/v1/tasks/generated/next-action') {
      await route.fulfill({
        json: {
          kind: 'queued',
          label: 'Queued',
          actor: 'agent',
          judgment: false,
          summary: 'The task is waiting for triage.',
          deadline: null,
          choices: [],
          details: {},
        },
      })
      return
    }
    if (url.pathname === '/v1/tasks/generated/activity') {
      await route.fulfill({
        json: {
          task: {
            id: 'generated',
            workspace: 'demo',
            title: 'Generated title',
            body: createdBody,
            repo: 'conveyor',
            state: 'queued',
            created_at: '2026-07-18T00:00:00Z',
          },
          jobs: [],
          events: [],
          interventions: [],
          work_orders: [],
          checkout_available: false,
          checkout_guidance: '',
          needs_attention: false,
        },
      })
      return
    }
    if (isBoardLanePath(url.pathname)) return fulfillBoardLanes(route)
    await route.fulfill({ json: [] })
  })
  return {
    submitted: () => submitted,
    taskListRequests: () => taskListRequests,
    taskListQuery: () => new URLSearchParams(taskListQuery),
    workerRequests: () => workerRequests,
    releaseTaskList,
    releaseCreate,
  }
}

test('new task removes title input and submits description for AI title generation', async ({ page }) => {
  const { submitted } = await mockTaskCreateAPIs(page)
  await page.goto('/w/demo/new')

  await expect(page.getByPlaceholder('What should change?')).toHaveCount(0)
  await expect(page.getByText(descriptionHint, { exact: true })).toBeVisible()
  const create = page.getByRole('button', { name: 'Create task' })
  await expect(create).toBeDisabled()
  await descriptionEditor(page).fill('Generate this title from context')
  await expect(page.getByLabel(/setup/i)).toHaveCount(0)
  await expect(create).toBeEnabled()
  await create.click()

  await expect.poll(submitted).toContain('Generate this title from context')
  expect(submitted()).not.toContain('setup')
  await expect(page).toHaveURL(/\/tasks\/generated$/)
  expect(submitted()).not.toContain('"title"')
  // DEC-125(2), DEC-125(3): no execution-mode selector, and no hold is sent.
  expect(submitted()).not.toContain('"mode"')
  expect(submitted()).not.toContain('"hold"')
})

const longDescription = 'Your description has more than 200 words.'
const longSentence = 'At least one sentence has more than 25 words.'
const technicalDetail = 'This looks like technical detail, such as a file path or a route list. Leave it for the plan.'
const allAdvice = [longDescription, longSentence, technicalDetail]

const words = (count: number) => Array(count).fill('word').join(' ')
// 201 words in one sentence that also names a source line.
const combinedDescription = `${words(199)} Edit src/app.ts:42`

const adviceNote = (page: Page) => page.getByRole('note', { name: 'Task description advice' })

// Each description with exactly the advice lines it must show, in order.
const eightSentences = Array(8)
  .fill(`${words(25)}.`)
  .join(' ')
const sourceEndings = 'go ts tsx js jsx py sql yaml yml json md css html sh'.split(' ')
const adviceCases: Array<[description: string, lines: string[]]> = [
  // Words: 200 pass and 201 do not, wherever they stand.
  [eightSentences, []],
  [`${eightSentences} word`, [longDescription]],
  [`${eightSentences} 123 !!!`, []],
  [`${eightSentences} 猫`, [longDescription]],
  [`\`\`\`\n${words(201)}\n\`\`\``, [longDescription]],
  [`| Name | Value |\n| --- | --- |\n| ${words(199)} | 1 |`, [longDescription]],
  [`Links: ${words(200)}`, [longDescription]],
  // Sentences: 25 words pass and 26 do not.
  [words(25), []],
  [words(26), [longSentence]],
  [`${words(13)}\n${words(13)}`, [longSentence]],
  [`${words(13)} 1.2.3 ${words(13)}`, [longSentence]],
  [`${words(13)}. ${words(13)}? ${words(13)}! ${words(13)}`, []],
  [`${words(13)}\n\n${words(13)}`, []],
  [`${words(13)}\n# ${words(13)}\n${words(13)}`, []],
  [`${words(13)}\n===\n${words(13)}`, []],
  [`${words(13)}\n- ${words(13)}\n- ${words(13)}\n1. ${words(13)}`, []],
  [`${words(13)}\n***\n${words(13)}`, []],
  [`${words(13)}\n=\n${words(13)}`, [longSentence]],
  [`${words(13)}\n-\n${words(13)}`, []],
  [`\`\`\`\n${words(26)}\n\`\`\``, []],
  [`| ${words(26)} | Value |\n| --- | --- |\n| ${words(26)} | 1 |`, []],
  [`| Name | Value |\n| --- |\n${words(26)}`, [longSentence]],
  [`Name | Value\n--- | ---\n- ${words(26)}`, [longSentence]],
  [`Links: ${words(26)}`, []],
  // Unusual white space, read as the server reads it.
  [`~~~\n~~~\u00a0\n${words(26)}\n~~~`, []],
  [`\`\`\`\u2028x\n${words(26)}\n\`\`\``, []],
  [`${words(13)}\n\u0085\n${words(13)}`, []],
  [`${words(13)}\n\ufeff\n${words(13)}`, [longSentence]],
  [`\u0085Links: ${words(26)}`, []],
  [`Name | Value\n---\u0085| ---\n${words(26)}`, []],
  // Technical detail.
  ['src/app.ts:42', [technicalDetail]],
  ['AGENTS.md:78', [technicalDetail]],
  ['app.go#L7', [technicalDetail]],
  ['Edit app.ts', [technicalDetail]],
  ['Update saveTask()', [technicalDetail]],
  ['GET /tasks\nPOST /tasks', [technicalDetail]],
  ['rpc Read()\nrpc Write()', [technicalDetail]],
  ['CREATE TABLE tasks', [technicalDetail]],
  ['Column | Type\n--- | ---', [technicalDetail]],
  ['MAX_SIZE = 8', [technicalDetail]],
  ['threshold: 5', [technicalDetail]],
  ['src/app.ts', [technicalDetail]],
  ['docs/tasks.md', [technicalDetail]],
  ['src/(app)/page.tsx', [technicalDetail]],
  ['See https://demo.test/blob/app.go#L7', [technicalDetail]],
  ['- [ ] Agent: run tests\n- [x] Tell the team', [technicalDetail]],
  ['```\nsrc/app.ts\n```', [technicalDetail]],
  ['Links: DEC-292\nsrc/app.ts:42', [technicalDetail]],
  ...sourceEndings.flatMap(
    (ending): Array<[string, string[]]> => [
      [`See app.${ending}:7`, [technicalDetail]],
      [`See src/app.${ending} first`, [technicalDetail]],
      [`See app.${ending} first`, []],
    ],
  ),
  // Ordinary text that only looks technical.
  ['Version 1.2.3', []],
  ['Meet at 10:30.', []],
  ['https://demo.test:8080', []],
  ['https://demo.sh:8080', []],
  ['https://demo.test/src/app.ts', []],
  // A pasted no-break space is text to the server's patterns, and so here.
  ['Update\u00a0saveTask()', []],
  ['Use GET /tasks here.', []],
  ['GET /tasks', []],
  ['rpc Read()', []],
  ['The table shows names.', []],
  ['Name | Value\n--- | ---', []],
  ['Use `Conveyor`.', []],
  ['- [ ] Tell the team', []],
  ['- Tell the team\n- Thank the team', []],
  ['Links: req-short-documents REQ-6 AC-2.5 DEC-292', []],
  ['Links: req-short-documents DEC-292 src/app.ts:42', []],
  // All three lines, in their one order.
  [combinedDescription, allAdvice],
]

test('description advice never blocks task creation', async ({ page }) => {
  const { submitted, releaseCreate } = await mockTaskCreateAPIs(page, { holdCreate: true })
  await page.goto('/w/demo/new')
  const sheet = page.getByRole('dialog', { name: 'New task' })
  const editor = descriptionEditor(page)
  const hint = sheet.getByText(descriptionHint, { exact: true })
  const note = adviceNote(page)
  const lines = note.locator('p')
  const create = sheet.getByRole('button', { name: 'Create task' })
  await expect(hint).toBeVisible()
  await expect(note).toHaveCount(0)
  await expect(create).toBeDisabled()

  // The region is there before its first note. The log counts each change a
  // screen reader would hear.
  const region = sheet.locator('[aria-live="polite"][aria-atomic="true"]')
  await expect(region).toHaveCount(1)
  await region.evaluate((element) => {
    const heard: MutationRecord[] = []
    const observer = new MutationObserver((records) => heard.push(...records))
    observer.observe(element, { attributes: true, characterData: true, childList: true, subtree: true })
    Object.assign(window, { adviceHeard: () => heard.push(...observer.takeRecords()) })
  })
  const heard = () => page.evaluate(() => (window as unknown as { adviceHeard: () => number }).adviceHeard())
  await editor.fill(combinedDescription)
  await expect(region.getByRole('note').locator('p')).toHaveText(allAdvice)
  const afterFirstNote = await heard()
  expect(afterFirstNote).toBeGreaterThan(0)

  // A keystroke that keeps the same lines says nothing again and leaves the
  // person in the editor.
  await editor.press('ControlOrMeta+Home')
  await page.keyboard.type('a')
  await expect(editor).toHaveValue(`a${combinedDescription}`)
  await twoFrames(page)
  await expect(lines).toHaveText(allAdvice)
  expect(await heard()).toBe(afterFirstNote)
  await expect(editor).toBeFocused()

  // The quiet style of a pending document's size note, between the editor and
  // the hint, inside the sheet at phone width.
  await expect(note).toHaveClass(/(^| )text-muted( |$)/)
  await page.setViewportSize({ width: 375, height: 1000 })
  await waitForSheetSettled(sheet)
  const [editorBox, noteBox, hintBox] = await Promise.all([editor, note, hint].map((part) => part.boundingBox()))
  expect(noteBox!.y).toBeGreaterThanOrEqual(editorBox!.y + editorBox!.height)
  expect(hintBox!.y).toBeGreaterThanOrEqual(noteBox!.y + noteBox!.height)
  for (const part of [note, sheet])
    expect(await part.evaluate((element) => element.scrollWidth <= element.clientWidth)).toBe(true)
  await create.scrollIntoViewIfNeeded()
  await expect(create).toBeInViewport()
  await page.setViewportSize({ width: 1280, height: 720 })

  // Each case starts from the opposite state, so its result is a change that
  // this description made.
  for (const [description, expected] of adviceCases) {
    const name = JSON.stringify(description.replace(/word(?: word)+/g, (run) => `(${run.split(' ').length} words)`))
    await editor.fill(expected.length ? 'Explain the change.' : combinedDescription)
    await expect(lines, `before ${name}`).toHaveText(expected.length ? [] : allAdvice)
    await editor.fill(description)
    await expect(editor).toHaveValue(description)
    await expect(hint).toBeVisible()
    await expect(lines, name).toHaveText(expected)
    await expect(note, name).toHaveCount(expected.length ? 1 : 0)
    await expect(create, name).toBeEnabled()
  }

  // A closed draft takes its advice with it.
  await expect(lines).toHaveText(allAdvice)
  await sheet.getByRole('button', { name: 'Close' }).click()
  await expect(sheet).toHaveCount(0)
  await page.getByRole('link', { name: 'New task' }).click()
  await expect(editor).toHaveValue('')
  await expect(hint).toBeVisible()
  await expect(note).toHaveCount(0)
  await expect(create).toBeDisabled()

  // The advice stays while the request runs, and the request carries the whole
  // description and nothing about the advice.
  await editor.fill(combinedDescription)
  await expect(lines).toHaveText(allAdvice)
  await create.click()
  await expect.poll(submitted).not.toBe('')
  await expect(sheet.getByRole('button', { name: 'Creating…' })).toBeDisabled()
  await expect(lines).toHaveText(allAdvice)
  expect(submittedTask(submitted())).toEqual({ body: combinedDescription, repo: 'conveyor', source: 'dashboard' })
  releaseCreate()

  // The task's own page shows the description without the advice.
  await expect(page).toHaveURL(/\/tasks\/generated$/)
  await expect(page.getByRole('heading', { name: 'Generated title' })).toBeVisible()
  await expect(page.getByText(/word Edit src\/app\.ts:42/)).toBeVisible()
  await expect(note).toHaveCount(0)
})

type Point = { x: number; y: number }
type PointerReport = Point & { type: string; id: number; row: number }

// Logs what the browser reports about the pointer. A check that the choice
// stayed put is worth nothing unless the browser had sent the hover event for
// another row, and only this log shows that it did.
async function logPointer(page: Page) {
  await page.evaluate(async () => {
    await document.fonts.ready
    const reports: PointerReport[] = []
    Object.assign(window, { pointerReports: reports })
    for (const type of ['pointermove', 'mouseover']) {
      const report = (event: Event) => {
        const { clientX: x, clientY: y, pointerId: id } = event as PointerEvent
        const row = event.target instanceof Element ? event.target.closest('[role="option"]') : null
        reports.push({ type, x, y, id, row: row ? [...document.querySelectorAll('[role="option"]')].indexOf(row) : -1 })
      }
      document.addEventListener(type, report, true)
    }
  })
}

const twoFrames = (page: Page) =>
  page.evaluate(() => new Promise<void>((done) => requestAnimationFrame(() => requestAnimationFrame(() => done()))))

// Moves the real pointer and waits until the page has received the movement.
async function movePointer(page: Page, to: Point) {
  await page.mouse.move(to.x, to.y)
  await page.waitForFunction(({ x, y }) => {
    const { pointerReports } = window as unknown as { pointerReports: PointerReport[] }
    const last = pointerReports.filter((report) => report.type === 'pointermove').at(-1)
    return last?.x === x && last.y === y
  }, to)
  await twoFrames(page)
}

// The middle of each open row, in whole pixels as mouse events report them.
const rowCenters = (page: Page) =>
  page.locator('[role="option"]').evaluateAll((rows) =>
    rows.map((row) => {
      const { left, top, width, height } = row.getBoundingClientRect()
      return { x: Math.round(left + width / 2), y: Math.round(top + height / 2) }
    }),
  )

// Waits until the browser has sent the hover event for the row that is now
// under the resting pointer, then reads the picker once. Rows count from 0. A
// movement inside a row sends no new hover event, so that caller names the
// point where the pointer entered the row.
async function readUnderPointer(field: Locator, at: Point, enteredAt = at) {
  const page = field.page()
  await twoFrames(page)
  await page.waitForFunction(
    ({ at, enteredAt }) => {
      const { pointerReports } = window as unknown as { pointerReports: PointerReport[] }
      const hover = pointerReports.filter((report) => report.type === 'mouseover').at(-1)
      const row = document.elementFromPoint(at.x, at.y)?.closest('[role="option"]')
      if (!row?.matches(':hover') || hover?.x !== enteredAt.x || hover.y !== enteredAt.y) return false
      return document.querySelectorAll('[role="option"]')[hover.row] === row
    },
    { at, enteredAt },
    { timeout: 5_000 },
  )
  await twoFrames(page)
  return field.evaluate((element, { x, y }) => {
    const rows = [...document.querySelectorAll('[role="option"]')]
    const under = document.elementFromPoint(x, y)?.closest('[role="option"]')
    return {
      active: rows.findIndex((row) => row.id === element.getAttribute('aria-activedescendant')),
      under: under ? rows.indexOf(under) : -1,
      scrollTop: rows[0].closest('.overflow-y-auto')?.scrollTop ?? 0,
    }
  }, at)
}

// Sends the pointermove again with the coordinates that it already had.
const repeatPointerMove = (page: Page, at: Point) =>
  page.evaluate(({ x, y }) => {
    const { pointerReports } = window as unknown as { pointerReports: PointerReport[] }
    const pointerId = pointerReports.filter((report) => report.type === 'pointermove').at(-1)?.id
    document
      .elementFromPoint(x, y)
      ?.dispatchEvent(
        new PointerEvent('pointermove', { bubbles: true, clientX: x, clientY: y, pointerId, pointerType: 'mouse' }),
      )
  }, at)

// Scrolls the page part that holds the field. The open list follows its field.
const scrollAround = (field: Locator, by: number) =>
  field.evaluate((element, distance) => {
    let part = element.parentElement
    while (part && !(part.scrollHeight > part.clientHeight && getComputedStyle(part).overflowY === 'auto')) {
      part = part.parentElement
    }
    part?.scrollBy({ top: distance, behavior: 'instant' })
  }, by)

test('intake attaches confirmed product and design context with authenticated reads', async ({ page }) => {
  // A pointer that rests over the list never changes the choice, and one that
  // moves does. Each case has its own page, so a failed case hides no other.
  const openCase = async (setupMove = true) => {
    const casePage = await page.context().newPage()
    await mockTaskCreateAPIs(casePage)
    await casePage.goto('/w/demo/new')
    const field = casePage.getByRole('combobox', { name: 'Search context' })
    await logPointer(casePage)
    if (setupMove) await movePointer(casePage, { x: 1, y: 1 })
    await field.focus()
    const rows = casePage.getByRole('listbox', { name: 'Context' }).getByRole('option')
    await expect(rows).toHaveCount(3)
    await twoFrames(casePage)
    return { casePage, field, rows }
  }

  const attachedIn = (casePage: Page) =>
    casePage
      .getByRole('button', { name: /^Remove context/ })
      .evaluateAll((chips) => chips.map((chip) => chip.getAttribute('title')?.split(' · ').at(-1)))

  // The list opens under a resting pointer. The first opening only measures
  // where the first row will be.
  const opening = await openCase()
  const [resting] = await rowCenters(opening.casePage)
  await opening.casePage.keyboard.press('Escape')
  await opening.casePage.keyboard.press('Shift+Tab')
  await expect(opening.rows).toHaveCount(0)
  await movePointer(opening.casePage, resting)
  await opening.casePage.keyboard.press('Tab')
  await expect(opening.field).toBeFocused()
  const opened = await readUnderPointer(opening.field, resting)
  expect(opened.under).toBe(0)
  expect.soft(opened.active, 'the list opens with no row chosen').toBe(-1)
  await opening.casePage.keyboard.press('ArrowDown')
  await opening.casePage.keyboard.press('Enter')
  await twoFrames(opening.casePage)
  expect
    .soft(await attachedIn(opening.casePage), 'ArrowDown and Enter attach the first document')
    .toEqual(['req-context'])
  await opening.casePage.close()

  // The pointer moves onto a row, and then inside that row after a key press.
  const moving = await openCase()
  // The sheet's footer covers the end of the list until the sheet scrolls.
  await scrollAround(moving.field, 160)
  await twoFrames(moving.casePage)
  const [, second, third] = await rowCenters(moving.casePage)
  await movePointer(moving.casePage, second)
  const entered = await readUnderPointer(moving.field, second)
  await moving.casePage.keyboard.press('ArrowUp')
  await repeatPointerMove(moving.casePage, second)
  const still = await readUnderPointer(moving.field, second)
  const inside = { x: second.x + 6, y: second.y }
  await movePointer(moving.casePage, inside)
  const moved = await readUnderPointer(moving.field, inside, second)
  expect([entered.under, still.under, moved.under]).toEqual([1, 1, 1])
  expect.soft(entered.active, 'a movement onto a row chooses it').toBe(1)
  expect.soft([still.active, moved.active], 'only a movement inside the row takes the choice back').toEqual([0, 1])
  // The sheet scrolls, and the list moves with its field under the pointer.
  await scrollAround(moving.field, third.y - second.y)
  const shifted = await readUnderPointer(moving.field, inside)
  expect(shifted.under).toBe(2)
  expect.soft(shifted.active, 'a list that moves keeps its choice').toBe(moved.active)
  await moving.casePage.close()

  // The first movement on a page goes directly onto a row.
  const first = await openCase(false)
  await scrollAround(first.field, 160)
  await first.casePage.keyboard.press('ArrowDown')
  await expect(first.field).toHaveAttribute('aria-activedescendant', /-option-0$/)
  await twoFrames(first.casePage)
  const [, target] = await rowCenters(first.casePage)
  await movePointer(first.casePage, target)
  const movedOver = await first.casePage.evaluate(() =>
    (window as unknown as { pointerReports: PointerReport[] }).pointerReports
      .filter((report) => report.type === 'pointermove')
      .map((report) => report.row),
  )
  expect(movedOver, 'the pointer moved once, onto the second row').toEqual([1])
  await first.casePage.keyboard.press('Enter')
  await twoFrames(first.casePage)
  expect.soft(await attachedIn(first.casePage), 'the first movement on a page chooses its row').toEqual(['req-second'])
  await first.casePage.close()

  const { submitted } = await mockTaskCreateAPIs(page)
  await page.goto('/w/demo/new')
  await descriptionEditor(page).fill('Implement the attached desired state')

  // One Context control now, not a checkbox list per document tier.
  const search = page.getByRole('combobox', { name: 'Search context' })
  await expect(page.getByRole('listbox', { name: 'Context' })).toHaveCount(0)
  await search.click()
  const list = page.getByRole('listbox', { name: 'Context' })
  await expect(list).toBeVisible()
  await expect(list.getByRole('group', { name: 'Requirements' })).toBeVisible()
  await expect(list.getByRole('group', { name: 'System Design' })).toBeVisible()
  await list.getByRole('option', { name: /Confirmed product outcome/ }).click()
  await list.getByRole('option', { name: /Confirmed technical guidance/ }).click()
  await expect(list.getByRole('option', { name: /Confirmed product outcome/ })).toHaveAttribute('aria-selected', 'true')

  await page.getByRole('button', { name: 'Create task' }).click()
  await expect.poll(submitted).toContain('"requirement_ids":["req-context"]')
  await expect.poll(submitted).toContain('"system_design_ids":["design-context"]')
})

test('dependency candidates load lazily and selected cross-repository chips survive repository changes', async ({
  page,
}) => {
  const { submitted, taskListRequests, taskListQuery } = await mockTaskCreateAPIs(page)
  await page.goto('/w/demo/new')
  expect(taskListRequests()).toBe(0)
  await descriptionEditor(page).fill('Implement the dependent task')
  await page.getByText('Advanced options').click()
  await expect.poll(taskListRequests).toBe(1)
  // One bounded read of open tasks, never the workspace's whole history
  // (component-http-api, Task list read).
  expect(taskListQuery().getAll('state')).toEqual([
    'claiming',
    'queued',
    'running',
    'awaiting_human',
    'approved',
    'parked',
  ])
  expect(taskListQuery().get('limit')).toBe('200')
  await expect(page.getByText('2 matching open tasks.')).toBeVisible()
  // The empty query proves terminal tasks are filtered independently of search.
  await expect(page.getByText('Already merged')).toHaveCount(0)
  await page.getByText('Finish persistence first').click()
  await page.getByText('Publish API contract').click()
  // Exact, so the intake select never matches another Repository control behind
  // the sheet.
  await page.getByLabel('Repository', { exact: true }).selectOption('api')
  await expect(page.getByRole('button', { name: 'Remove dependency Finish persistence first' })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Remove dependency Publish API contract' })).toBeVisible()
  await page.getByRole('button', { name: 'Remove dependency Finish persistence first' }).click()
  await page.getByRole('button', { name: 'Create task' }).click()
  await expect.poll(submitted).toContain('"depends_on":["260729-cross-repo"]')
  await expect.poll(submitted).toContain('"repo":"api"')
})

test('structured dependency validation opens Advanced options and renders the error once', async ({ page }) => {
  await mockTaskCreateAPIs(page, { createDependencyError: true })
  await page.goto('/w/demo/new')
  await descriptionEditor(page).fill('Create a cyclic dependency')
  await page.getByText('Advanced options').click()
  await page.getByText('Finish persistence first').click()
  await page.getByText('Advanced options').click()
  await expect(page.getByLabel('Search dependency tasks')).not.toBeVisible()
  await page.getByRole('button', { name: 'Create task' }).click()
  await expect(page.getByLabel('Search dependency tasks')).toBeVisible()
  await expect(page.getByText('The selected dependency creates a cycle.')).toHaveCount(1)
})

// ---- Intake plan fields (component-web-task-surfaces invariant 63;
// req-task-plan-state AC-2.1 to AC-2.6) ----

// The task object the multipart intake request carries in its `task` part.
function submittedTask(raw: string): Record<string, unknown> {
  const match = /name="task"\r\n\r\n([\s\S]*?)\r\n--/.exec(raw)
  if (!match) throw new Error(`no task part in ${raw}`)
  return JSON.parse(match[1]) as Record<string, unknown>
}
// A plan opens with What changes, for the person who approves it
// (req-readable-agent-text AC-2.4).
const intakePlan =
  '## What changes\nThe reader shows each part on its own.\n\n## Approach\nSplit the reader.\n\n## Files touched\n- web/src/reader.ts\n\n## Ordering\n1. Split.\n\n## Risks\n- None.\n\n## Done criteria\n- The reader is split.'

test('an unchanged plan state select shows the served default and sends no plan_state', async ({ page }) => {
  const { submitted } = await mockTaskCreateAPIs(page, { defaultPlanState: 'not_required' })
  await page.goto('/w/demo/new')
  const sheet = page.getByRole('dialog', { name: 'New task' })

  // No plan approval toggle remains (invariant 63).
  await expect(sheet.getByText(/Plan approval gate/)).toHaveCount(0)
  await expect(sheet.getByText(/Auto-approve/)).toHaveCount(0)
  const select = sheet.getByRole('combobox', { name: 'Plan state' })
  await expect(select).toHaveValue('')
  await expect(select.locator('option')).toHaveText([
    'Default · No plan required',
    'Planning needed',
    'No plan required',
  ])
  await expect(sheet.locator('[data-resulting-plan-state]')).toHaveText('This task will start at: No plan required.')
  await descriptionEditor(page).fill('Leave the default alone')
  await sheet.getByRole('button', { name: 'Create task' }).click()

  await expect.poll(submitted).toContain('Leave the default alone')
  const task = submittedTask(submitted())
  expect(task).not.toHaveProperty('plan_state')
  expect(task).not.toHaveProperty('plan')
  expect(task).not.toHaveProperty('plan_approved')
  expect(task).not.toHaveProperty('spec_approval')
})

test('the defaults follow the target, and only a stated choice is sent', async ({ page }, testInfo) => {
  const defaults = { plan_state: 'not_required', merge_approval: false }
  const { submitted } = await mockTaskCreateAPIs(page)
  await page.route('**/v1/crates/crate-1', (route) =>
    route.fulfill({ json: { id: 'crate-1', name: 'Quick fixes', state: 'open', requirements: [], tasks: [] } }),
  )
  await page.route('**/v1/crates/crate-1/decision-mode*', (route) =>
    route.fulfill({
      json: { mode: 'product_only', effective_mode: 'product_only', source: 'crate', task_defaults: defaults },
    }),
  )
  await page.goto('/w/demo/?create=true&crate=crate-1')
  const sheet = page.getByRole('dialog', { name: 'New task' })
  const plan = sheet.getByRole('combobox', { name: 'Plan state' })
  const merge = sheet.getByRole('combobox', { name: 'Merge approval gate' })
  await expect(plan.locator('option').first()).toHaveText('Default · No plan required')
  await expect(merge.locator('option').first()).toHaveText('Default · Auto-merge on green')
  // The Playwright report carries both images for the reviewer.
  for (const width of [375, 1280]) {
    await page.setViewportSize({ width, height: 900 })
    await merge.scrollIntoViewIfNeeded()
    const dir = process.env.CONVEYOR_VISUAL_CHECK_DIR
    const name = `new-task-defaults-${width}.png`
    const body = await page.screenshot({ animations: 'disabled', path: dir ? `${dir}/${name}` : undefined })
    await testInfo.attach(name, { body, contentType: 'image/png' })
  }
  // This choice matches the workspace default below, and it still counts.
  await plan.selectOption('needed')
  await sheet.getByRole('button', { name: 'Create this task outside the crate' }).click()
  await expect(plan.locator('option').first()).toHaveText('Default · Planning needed')
  await expect(merge.locator('option').first()).toHaveText('Default · Human approval on')
  await expect(plan).toHaveValue('needed')
  await descriptionEditor(page).fill('Keep my choice')
  await sheet.getByRole('button', { name: 'Create task' }).click()
  await expect.poll(submitted).toContain('Keep my choice')
  const task = submittedTask(submitted())
  expect(task.plan_state).toBe('needed')
  expect(task).not.toHaveProperty('merge_approval')
})

test('a plan disables the plan state select and is sent without plan_state', async ({ page }) => {
  const { submitted } = await mockTaskCreateAPIs(page, { defaultPlanState: 'needed' })
  await page.goto('/w/demo/new')
  const sheet = page.getByRole('dialog', { name: 'New task' })
  const select = sheet.getByRole('combobox', { name: 'Plan state' })
  await select.selectOption('not_required')
  await expect(sheet.getByRole('textbox', { name: 'Base commit' })).toBeDisabled()

  await sheet.getByRole('textbox', { name: 'Plan' }).fill(intakePlan)
  await expect(select).toBeDisabled()
  await expect(sheet.getByRole('textbox', { name: 'Base commit' })).toBeEnabled()
  await expect(sheet.locator('[data-resulting-plan-state]')).toHaveText(
    'This task will start at: Plan awaiting approval.',
  )
  await descriptionEditor(page).fill('File the plan with the task')
  await sheet.getByRole('button', { name: 'Create task' }).click()

  await expect.poll(submitted).toContain('File the plan with the task')
  const task = submittedTask(submitted())
  expect(task.plan).toBe(intakePlan)
  expect(task).not.toHaveProperty('plan_state')
  expect(task).not.toHaveProperty('plan_base_commit')
  expect(task).not.toHaveProperty('plan_approved')
})

test('Approve this plan shows only with a plan for operate_gates and sends plan_approved', async ({ page }) => {
  const { submitted } = await mockTaskCreateAPIs(page, { role: 'operator' })
  await page.goto('/w/demo/new')
  const sheet = page.getByRole('dialog', { name: 'New task' })
  const approve = sheet.getByRole('checkbox', { name: 'Approve this plan' })
  await expect(approve).toHaveCount(0)
  await sheet.getByRole('textbox', { name: 'Plan' }).fill(intakePlan)
  await expect(approve).toBeVisible()
  await approve.check()
  await expect(sheet.locator('[data-resulting-plan-state]')).toHaveText('This task will start at: Planning completed.')
  // Clearing the plan hides the control and sends no approval.
  await sheet.getByRole('textbox', { name: 'Plan' }).fill('')
  await expect(approve).toHaveCount(0)
  await sheet.getByRole('textbox', { name: 'Plan' }).fill(intakePlan)
  await expect(approve).toBeChecked()
  await descriptionEditor(page).fill('Filed and approved together')
  await sheet.getByRole('button', { name: 'Create task' }).click()

  await expect.poll(submitted).toContain('Filed and approved together')
  expect(submittedTask(submitted())).toMatchObject({ plan: intakePlan, plan_approved: true })
  expect(submittedTask(submitted())).not.toHaveProperty('plan_state')
})

test('Approve this plan is hidden without operate_gates', async ({ page }) => {
  const { submitted } = await mockTaskCreateAPIs(page, {
    role: 'maintainer',
    capabilities: ['view_workspace', 'create_tasks'],
  })
  await page.goto('/w/demo/new')
  const sheet = page.getByRole('dialog', { name: 'New task' })
  await sheet.getByRole('textbox', { name: 'Plan' }).fill(intakePlan)
  await expect(sheet.getByRole('textbox', { name: 'Base commit' })).toBeEnabled()
  await expect(sheet.getByRole('checkbox', { name: 'Approve this plan' })).toHaveCount(0)
  await expect(sheet.locator('[data-resulting-plan-state]')).toHaveText(
    'This task will start at: Plan awaiting approval.',
  )
  await descriptionEditor(page).fill('Filed by a creator who cannot approve')
  await sheet.getByRole('button', { name: 'Create task' }).click()
  await expect.poll(submitted).toContain('Filed by a creator who cannot approve')
  expect(submittedTask(submitted())).not.toHaveProperty('plan_approved')
})

// The server's refusal of a plan without its opening What changes section.
const whatChangesRefusal =
  'invalid plan: plan requires a recognizable What changes heading as its first heading: start the plan with "## What changes" and say what will be different when the task is done'

test('a refused plan shows the server message', async ({ page }) => {
  await mockTaskCreateAPIs(page, {
    createRefusal: { status: 400, message: whatChangesRefusal },
  })
  await page.goto('/w/demo/new')
  const sheet = page.getByRole('dialog', { name: 'New task' })
  await descriptionEditor(page).fill('A plan the server refuses')
  // The plan field's example starts with the What changes heading.
  await expect(sheet.getByRole('textbox', { name: 'Plan' })).toHaveAttribute('placeholder', /^## What changes/)
  await sheet.getByRole('textbox', { name: 'Plan' }).fill(intakePlan.replace(/^## What changes\n.*\n\n/, ''))
  await sheet.getByRole('button', { name: 'Create task' }).click()
  await expect(sheet.getByText(whatChangesRefusal)).toBeVisible()
  // Nothing was created: the sheet stays open on the same input.
  await expect(sheet).toBeVisible()
  await expect(page).not.toHaveURL(/\/tasks\//)
})

// Screenshots of the new-task form for the pull request: the empty form, the
// description advice, the Plan field's example, and the refusal of a plan
// without What changes. Set
// CONVEYOR_VISUAL_CHECK_DIR to a directory outside the checkout to write them.
// They are never committed.
const visualCheckDir = process.env.CONVEYOR_VISUAL_CHECK_DIR
test('the new-task form shows the What changes example and refusal at 375 px and 1280 px', async ({ page }) => {
  test.skip(!visualCheckDir, 'set CONVEYOR_VISUAL_CHECK_DIR to capture the visual check')
  await mockTaskCreateAPIs(page, { createRefusal: { status: 400, message: whatChangesRefusal } })
  for (const width of [375, 1280]) {
    await page.setViewportSize({ width, height: 1000 })
    await page.goto('/w/demo/new')
    const sheet = page.getByRole('dialog', { name: 'New task' })
    await expect(sheet.getByText(descriptionHint, { exact: true })).toBeVisible()
    await expect(adviceNote(page)).toHaveCount(0)
    await waitForSheetSettled(sheet)
    await page.screenshot({ path: `${visualCheckDir}/task-create-empty-${width}.png` })
    await descriptionEditor(page).fill(combinedDescription)
    await expect(adviceNote(page).locator('p')).toHaveText(allAdvice)
    await adviceNote(page).scrollIntoViewIfNeeded()
    await page.screenshot({ path: `${visualCheckDir}/task-create-advice-${width}.png` })
    await descriptionEditor(page).fill('')
    await expect(adviceNote(page)).toHaveCount(0)
    await expect(sheet.getByRole('textbox', { name: 'Plan' })).toHaveAttribute('placeholder', /^## What changes/)
    await sheet.getByRole('textbox', { name: 'Plan' }).scrollIntoViewIfNeeded()
    await page.screenshot({ path: `${visualCheckDir}/task-create-plan-${width}.png` })
    await descriptionEditor(page).fill('A plan the server refuses')
    await sheet.getByRole('textbox', { name: 'Plan' }).fill(intakePlan.replace(/^## What changes\n.*\n\n/, ''))
    await sheet.getByRole('button', { name: 'Create task' }).click()
    await expect(sheet.getByText(whatChangesRefusal)).toBeVisible()
    await sheet.getByText(whatChangesRefusal).scrollIntoViewIfNeeded()
    // The long refusal wraps inside the sheet at every width.
    expect(await sheet.evaluate((element) => element.scrollWidth <= element.clientWidth)).toBe(true)
    await page.screenshot({ path: `${visualCheckDir}/task-create-refusal-${width}.png` })
  }
})
