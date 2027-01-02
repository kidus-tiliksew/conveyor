import { expect, type Page, type Route, test } from '@playwright/test'
import { callerIdentity } from './helpers/caller-identity'

const document = {
  workspace: 'demo',
  max_bounces: 3,
  work_order_queue_timeout: '24h',
  stage_timeouts: { spec: '30m', implement: '4h', review: '1h' },
  review: { seats: [{}, {}] },
  execution: {
    default_plan_state: 'needed' as 'needed' | 'not_required',
    merge_approval: true,
    implement_concurrency: 1,
    review_concurrency: 1,
    first_activity_timeout: '2m',
  },
  repos: [],
  monitor: { enabled: false, repositories: [], poll_interval: '1m', startup_window: '24h' },
}

// The workspace decision mode as the server serves it when nobody set one.
const askMode = {
  mode: null,
  effective_mode: 'ask',
  source: 'default',
  task_defaults: { plan_state: 'needed', merge_approval: true },
}

async function mockAPIs(page: Page, reject = false, served: typeof document = document) {
  let submitted: Record<string, unknown> | undefined
  const workerRequests: string[] = []
  await page.addInitScript(() => {
    localStorage.setItem('conveyor-workspace', 'demo')
  })
  await page.route('**/v1/**', async (route: Route) => {
    const path = new URL(route.request().url()).pathname
    if (path === '/v1/workspaces') return route.fulfill({ json: [{ id: 'demo', name: 'Demo' }] })
    if (path === '/v1/me')
      return route.fulfill({ json: callerIdentity({ id: 'usr_operator', role: 'operator' }, route.request()) })
    if (path === '/v1/workspace/config') {
      if (route.request().method() === 'PUT') {
        submitted = route.request().postDataJSON()
        if (reject)
          return route.fulfill({
            status: 422,
            json: {
              error: 'validation_failed',
              message: 'policy rejected',
              fields: [{ field: 'stage_timeouts.review', message: 'stage_timeouts.review must be positive' }],
            },
          })
        return route.fulfill({ json: { document: submitted!.document, version: 2, event_id: 42 } })
      }
      return route.fulfill({ json: { document: served, version: 1 } })
    }
    if (path === '/v1/workspaces/demo/decision-mode') return route.fulfill({ json: askMode })
    // The server serves no worker routes (DEC-97(1)); a read here is a regression.
    if (path.startsWith('/v1/workers')) {
      workerRequests.push(path)
      return route.fulfill({ status: 404, json: { error: 'not_found' } })
    }
    if (path === '/v1/workspace')
      return route.fulfill({ json: { workspace: 'demo', max_bounces: 3, database: 'postgres', repos: [] } })
    // The operator's General tab reads the Companion connections and roster.
    if (path === '/v1/workspaces/demo/companions') return route.fulfill({ json: { companions: [] } })
    if (path === '/v1/workspaces/demo/companions/agents') return route.fulfill({ json: { agents: [] } })
    return route.fulfill({ json: [] })
  })
  return Object.assign(() => submitted, { workerRequests: () => workerRequests })
}

// The page opens on General, so a test of a Policy control opens that tab
// first, including after each reload.
async function openPolicyTab(page: Page) {
  const policy = page.getByRole('tab', { name: 'Policy' })
  await policy.click()
  await expect(policy).toHaveAttribute('aria-selected', 'true')
}

// component-web-dashboard, Workspace page: the selected tab is page state.
// Every navigation opens on General, whatever `tab` query value the address
// carries, and choosing another tab never writes the address.
test('the workspace page opens on General for every address and never writes the tab', async ({ page }) => {
  await mockAPIs(page)
  for (const address of ['/w/demo/workspace', '/w/demo/workspace?tab=workers', '/w/demo/workspace?tab=policy']) {
    await page.goto(address)
    await expect(page.getByRole('tab', { name: 'General' })).toHaveAttribute('aria-selected', 'true')
    await expect(page.getByRole('tab', { name: 'Policy' })).toHaveAttribute('aria-selected', 'false')
    const search = new URL(address, 'http://localhost').search
    expect(new URL(page.url()).search).toBe(search)
    await openPolicyTab(page)
    expect(new URL(page.url()).search).toBe(search)
  }
})

test('the Policy tab shows its cards in order in one column and sends no retired execution detail', async ({
  page,
}) => {
  const submitted = await mockAPIs(page)
  await page.goto('/w/demo/workspace')

  await expect(page.getByRole('tab', { name: 'Policy' })).toBeVisible()
  // The decision mode card belongs to the Policy tab alone.
  await expect(page.getByRole('region', { name: 'Decision mode' })).toHaveCount(0)
  await openPolicyTab(page)
  await expect(page.getByRole('tab', { name: /Harness|Execution/ })).toHaveCount(0)
  const panel = page.getByRole('tabpanel')
  const titles = ['Decision mode', 'New tasks wait for', 'Review', 'Risk review', 'Time limits']
  await expect(panel.getByRole('heading')).toHaveText(titles)
  await expect(panel.getByText('Agents report progress every')).toBeVisible()
  await expect(page.getByText('Pipeline policy')).toHaveCount(0)
  for (const width of [320, 375, 1280]) {
    await page.setViewportSize({ width, height: 900 })
    // One column: every card starts at the same left edge.
    const lefts = await panel
      .locator(':scope > div > div')
      .evaluateAll((cards) => cards.map((card) => Math.round(card.getBoundingClientRect().left)))
    expect(lefts).toHaveLength(titles.length + 1)
    expect(new Set(lefts).size).toBe(1)
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width)
  }
  await page.setViewportSize({ width: 1280, height: 900 })
  await expect(page.getByLabel('Reviewers per round')).toHaveValue('2')
  await page.getByLabel('Reviewers per round').fill('3')
  await page.getByLabel('Review stage timeout').fill('90m')
  await page.getByRole('button', { name: 'Save changes' }).click()

  await expect(page.getByText(/Recorded config.updated event 42/)).toBeVisible()
  expect(submitted()?.document).toMatchObject({
    max_bounces: 3,
    stage_timeouts: { spec: '30m', implement: '4h', review: '90m' },
    review: { seats: [{}, {}, {}] },
  })
  const body = JSON.stringify(submitted())
  expect(body).not.toMatch(/setup|harness|model|argv/)
})

// req-review-gates-evidence AC-2.9: off by default and sent only once turned on.
test('each reviewer uses a different model is off by default and submits when enabled', async ({ page }) => {
  const submitted = await mockAPIs(page)
  await page.goto('/w/demo/workspace')
  await openPolicyTab(page)

  const distinct = page.getByRole('switch', { name: 'Each reviewer uses a different model' })
  await expect(distinct).not.toBeChecked()
  await expect(distinct).toHaveAccessibleDescription('Names are self-reported and never verified.')
  await distinct.click()
  await page.getByLabel('Reviewers per round').fill('3')
  await expect(distinct).toBeChecked()
  await page.getByRole('button', { name: 'Save changes' }).click()

  await expect(page.getByText(/Recorded config.updated event 42/)).toBeVisible()
  expect(submitted()?.document).toMatchObject({ review: { seats: [{}, {}, {}], distinct_models: true } })
})

// The Ask plan approval switch shows the served default plan state, and a save
// writes execution.default_plan_state and never execution.spec_approval.
test('the Ask plan approval switch shows the served plan state and saves only default_plan_state', async ({ page }) => {
  const submitted = await mockAPIs(page, false, {
    ...document,
    execution: { ...document.execution, default_plan_state: 'not_required' },
  })
  await page.goto('/w/demo/workspace')
  await openPolicyTab(page)

  const plan = page.getByRole('switch', { name: 'Plan approval in Ask', exact: true })
  await expect(plan).not.toBeChecked()
  await expect(page.getByRole('combobox', { name: 'Default plan state' })).toHaveCount(0)
  await expect(page.getByText('Pause for plan approval')).toHaveCount(0)
  await expect(page.getByText('Unsaved changes', { exact: true })).toHaveCount(0)

  await plan.click()
  await expect(plan).toBeChecked()
  await page.getByRole('button', { name: 'Save changes' }).click()
  await expect(page.getByText(/Recorded config.updated event 42/)).toBeVisible()
  const execution = (submitted()?.document as { execution: Record<string, unknown> } | undefined)?.execution ?? {}
  expect(execution.default_plan_state).toBe('needed')
  expect(execution).not.toHaveProperty('spec_approval')
  expect(JSON.stringify(submitted())).not.toContain('spec_approval')
})

// Auto and Product-only each have two switches that start off. Each one saves
// only its own key, a reverted switch leaves a clean draft, a reload reads the
// save back, and a refused save changes no other mode.
test('each Auto and Product-only approval is off by default and saves apart from every other mode', async ({
  page,
}, testInfo) => {
  const saved = await mockReviewScopeAPIs(page, document)
  await page.goto('/w/demo/workspace')
  await openPolicyTab(page)
  const toggle = (name: string) => page.getByRole('switch', { name, exact: true })
  const save = async (count: number) => {
    await page.getByRole('button', { name: 'Save changes' }).click()
    await expect.poll(() => saved().length).toBe(count)
    return (saved()[count - 1] as { execution: Record<string, unknown> }).execution
  }
  // The card draws one column for each mode, and the served mode stands out.
  const columns = page.getByRole('heading', { name: 'New tasks wait for' }).locator('xpath=..').locator('span')
  await expect(columns).toHaveText(['Ask', 'Auto', 'Product-only'])
  await expect(columns.nth(0)).toHaveClass(/text-foreground/)
  for (const index of [1, 2]) await expect(columns.nth(index)).toHaveClass(/text-faint/)
  await expect(page.getByRole('switch', { name: /^(Plan|Merge) approval in / })).toHaveCount(6)
  for (const name of ['Plan approval in Ask', 'Merge approval in Ask']) await expect(toggle(name)).toBeChecked()
  // The Playwright report carries both images for the reviewer.
  for (const width of [375, 1280]) {
    await page.setViewportSize({ width, height: 900 })
    await toggle('Merge approval in Product-only').scrollIntoViewIfNeeded()
    const dir = process.env.CONVEYOR_VISUAL_CHECK_DIR
    const name = `mode-approvals-${width}.png`
    const body = await page.screenshot({ animations: 'disabled', path: dir ? `${dir}/${name}` : undefined })
    await testInfo.attach(name, { body, contentType: 'image/png' })
  }
  let count = 0
  for (const [mode, prefix] of [
    ['Auto', 'auto'],
    ['Product-only', 'product_only'],
  ]) {
    const plan = toggle(`Plan approval in ${mode}`)
    const merge = toggle(`Merge approval in ${mode}`)
    await expect(plan).not.toBeChecked()
    await expect(merge).not.toBeChecked()
    // Turning a switch on and off again leaves nothing to save.
    await plan.click()
    await expect(page.getByText('Unsaved changes', { exact: true })).toBeVisible()
    await plan.click()
    await expect(page.getByText('Unsaved changes', { exact: true })).toHaveCount(0)

    await merge.click()
    expect(await save(++count), mode).toEqual({ ...document.execution, [`${prefix}_merge_approval`]: true })
    await page.reload()
    await openPolicyTab(page)
    await expect(merge).toBeChecked()
    await expect(plan).not.toBeChecked()
    await plan.click()
    await merge.click()
    expect(await save(++count), mode).toEqual({ ...document.execution, [`${prefix}_plan_approval`]: true })
    await plan.click()
    expect(await save(++count), mode).toEqual(document.execution)
  }
})

// A saved switch turned off and on again leaves nothing to save, with the key
// where the server serves it. A refused save of one mode's switch keeps the
// edit in the draft and sends every other mode's value unchanged.
test('a saved approval turned off and on reads unchanged, and a refused save changes no other mode', async ({
  page,
}) => {
  const { implement_concurrency, ...ask } = document.execution
  // The server writes a set Auto key before the concurrency fields.
  const served = { ...document, execution: { ...ask, auto_merge_approval: true, implement_concurrency } }
  const saved = await mockReviewScopeAPIs(page, served, {
    field: 'execution.auto_plan_approval',
    message: 'execution.auto_plan_approval cannot be saved',
  })
  await page.goto('/w/demo/workspace')
  await openPolicyTab(page)
  const unsaved = page.getByText('Unsaved changes', { exact: true })
  const merge = page.getByRole('switch', { name: 'Merge approval in Auto', exact: true })
  await expect(merge).toBeChecked()
  await merge.click()
  await expect(unsaved).toBeVisible()
  await merge.click()
  await expect(unsaved).toHaveCount(0)

  const plan = page.getByRole('switch', { name: 'Plan approval in Auto', exact: true })
  await plan.click()
  await page.getByRole('button', { name: 'Save changes' }).click()
  await expect.poll(() => saved().length).toBe(1)
  expect((saved()[0] as { execution: unknown }).execution).toEqual({ ...served.execution, auto_plan_approval: true })
  await expect(unsaved).toBeVisible()
  await expect(plan).toBeChecked()
  for (const name of ['Plan approval in Ask', 'Merge approval in Ask', 'Merge approval in Auto'])
    await expect(page.getByRole('switch', { name, exact: true })).toBeChecked()
  for (const name of ['Plan approval in Product-only', 'Merge approval in Product-only'])
    await expect(page.getByRole('switch', { name, exact: true })).not.toBeChecked()
})

test('a save after an unrelated edit keeps the served default plan state and sends no spec_approval', async ({
  page,
}) => {
  const submitted = await mockAPIs(page)
  await page.goto('/w/demo/workspace')
  await openPolicyTab(page)
  await expect(page.getByRole('switch', { name: 'Plan approval in Ask', exact: true })).toBeChecked()
  await page.getByLabel('Reviewers per round').fill('3')
  await page.getByRole('button', { name: 'Save changes' }).click()
  await expect(page.getByText(/Recorded config.updated event 42/)).toBeVisible()
  const execution = (submitted()?.document as { execution: Record<string, unknown> } | undefined)?.execution ?? {}
  expect(execution.default_plan_state).toBe('needed')
  expect(execution).not.toHaveProperty('spec_approval')
})

// Each control of the Policy tab, one at a time: the act, then the exact
// change that its save sends. Every other key keeps the value the previous
// save sent, and an off switch that the server omits is sent without its key.
test('each Policy control saves its own key and value and changes nothing else', async ({ page }) => {
  test.setTimeout(90_000)
  type Doc = Record<string, unknown>
  // One section of the document, such as execution or review.
  const part = (doc: Doc, key: string) => doc[key] as Doc
  const saved = await mockReviewScopeAPIs(page, document)
  await page.goto('/w/demo/workspace')
  await openPolicyTab(page)
  const flip = (name: string) => () => page.getByRole('switch', { name, exact: true }).click()
  const fill = (name: string, value: string) => () => page.getByLabel(name, { exact: true }).fill(value)
  const radio = (group: string, name: string) => () =>
    page.getByRole('radiogroup', { name: group }).getByRole('radio', { name }).check()
  const withExecution = (change: Doc) => (doc: Doc) => ({ ...doc, execution: { ...part(doc, 'execution'), ...change } })
  const without = (section: string, key: string) => (doc: Doc) => {
    const { [key]: _omitted, ...rest } = part(doc, section)
    return { ...doc, [section]: rest }
  }
  const tiers = {
    low: { agent_reviews: 1, human_approvals: 0 },
    medium: { agent_reviews: 1, human_approvals: 1 },
    high: { agent_reviews: 2, human_approvals: 2 },
  }
  const steps: Array<[string, () => Promise<unknown>, (doc: Doc) => Doc]> = [
    ['plan approval off', flip('Plan approval in Ask'), withExecution({ default_plan_state: 'not_required' })],
    ['plan approval on', flip('Plan approval in Ask'), withExecution({ default_plan_state: 'needed' })],
    ['Auto plan on', flip('Plan approval in Auto'), withExecution({ auto_plan_approval: true })],
    ['Auto plan off', flip('Plan approval in Auto'), without('execution', 'auto_plan_approval')],
    [
      'Product-only plan on',
      flip('Plan approval in Product-only'),
      withExecution({ product_only_plan_approval: true }),
    ],
    [
      'Product-only plan off',
      flip('Plan approval in Product-only'),
      without('execution', 'product_only_plan_approval'),
    ],
    ['merge approval off', flip('Merge approval in Ask'), withExecution({ merge_approval: false })],
    ['Auto merge on', flip('Merge approval in Auto'), withExecution({ auto_merge_approval: true })],
    [
      'Product-only merge on',
      flip('Merge approval in Product-only'),
      withExecution({ product_only_merge_approval: true }),
    ],
    [
      'reviewers',
      fill('Reviewers per round', '3'),
      (doc) => ({ ...doc, review: { ...part(doc, 'review'), seats: [{}, {}, {}] } }),
    ],
    [
      'distinct on',
      flip('Each reviewer uses a different model'),
      (doc) => ({ ...doc, review: { ...part(doc, 'review'), distinct_models: true } }),
    ],
    ['distinct off', flip('Each reviewer uses a different model'), without('review', 'distinct_models')],
    [
      'fail fast on',
      flip('End the round at the first rejection'),
      (doc) => ({ ...doc, review: { ...part(doc, 'review'), fail_fast: true } }),
    ],
    [
      'fail fast off',
      flip('End the round at the first rejection'),
      (doc) => ({ ...doc, review: { ...part(doc, 'review'), fail_fast: false } }),
    ],
    ['rounds', fill('Rounds before a person steps in', '5'), (doc) => ({ ...doc, max_bounces: 5 })],
    [
      'later full',
      radio('After requested changes, review', 'Everything'),
      (doc) => ({ ...doc, later_round_review: 'full' }),
    ],
    [
      'later delta',
      radio('After requested changes, review', 'New changes'),
      (doc) => ({ ...doc, later_round_review: 'delta' }),
    ],
    [
      'refresh full',
      radio('If the branch moves after approval, review', 'Everything'),
      (doc) => ({ ...doc, refresh_review: 'full' }),
    ],
    ['polish on', flip('Minor fixes skip another review'), (doc) => ({ ...doc, advisory_polish_skip_review: true })],
    ['polish lines', fill('Largest minor fix in lines', '50'), (doc) => ({ ...doc, advisory_polish_max_lines: 50 })],
    ['polish off', flip('Minor fixes skip another review'), (doc) => ({ ...doc, advisory_polish_skip_review: false })],
    ['risk enforce', radio('Risk mode', 'Enforce'), (doc) => ({ ...doc, risk_policy: { mode: 'enforce', tiers } })],
    [
      'risk count',
      fill('Medium agent reviews', '2'),
      (doc) => ({
        ...doc,
        risk_policy: { mode: 'enforce', tiers: { ...tiers, medium: { agent_reviews: 2, human_approvals: 1 } } },
      }),
    ],
    [
      'risk off',
      radio('Risk mode', 'Off'),
      (doc) => ({ ...doc, risk_policy: { ...part(doc, 'risk_policy'), mode: 'off' } }),
    ],
    [
      'planning',
      fill('Plan stage timeout', '45m'),
      (doc) => ({ ...doc, stage_timeouts: { ...part(doc, 'stage_timeouts'), spec: '45m' } }),
    ],
    [
      'implementation',
      fill('Implementation stage timeout', '5h'),
      (doc) => ({ ...doc, stage_timeouts: { ...part(doc, 'stage_timeouts'), implement: '5h' } }),
    ],
    [
      'review',
      fill('Review stage timeout', '2h'),
      (doc) => ({ ...doc, stage_timeouts: { ...part(doc, 'stage_timeouts'), review: '2h' } }),
    ],
    ['progress', fill('Progress report interval', '15m'), withExecution({ progress_report_interval: '15m' })],
  ]
  // The configuration read fills these defaults, so the first save sends them.
  let expected: Doc = {
    ...structuredClone(document),
    review: { ...document.review, fail_fast: false },
    later_round_review: 'delta',
    refresh_review: 'delta',
  }
  for (const [index, [name, act, change]] of steps.entries()) {
    await act()
    await page.getByRole('button', { name: 'Save changes' }).click()
    await expect.poll(() => saved().length, { message: name }).toBe(index + 1)
    // The next act waits for this save's reply, which replaces the draft.
    await expect(page.getByText(`Recorded config.updated event 42 · version ${index + 2}`)).toBeVisible()
    expected = change(expected)
    expect(saved().at(-1), name).toEqual(expected)
    expect(JSON.stringify(saved().at(-1)), name).not.toContain('spec_approval')
  }
})

test('workspace surfaces named policy rejections verbatim', async ({ page }) => {
  await mockAPIs(page, true)
  await page.goto('/w/demo/workspace')
  await openPolicyTab(page)
  await page.getByLabel('Review stage timeout').fill('0s')
  await page.getByRole('button', { name: 'Save changes' }).click()
  await expect(page.getByText('stage_timeouts.review: stage_timeouts.review must be positive')).toBeVisible()
})

// A stateful mock for the review scope settings: a save replaces the served
// document, so a reload reads what was saved, and a listed refusal answers 422.
async function mockReviewScopeAPIs(
  page: Page,
  served: Record<string, unknown>,
  refusal?: { field: string; message: string },
  role = 'operator',
) {
  const saved: Array<Record<string, unknown>> = []
  let current = served
  let version = 1
  await page.addInitScript(() => {
    localStorage.setItem('conveyor-workspace', 'demo')
  })
  await page.route('**/v1/**', async (route: Route) => {
    const path = new URL(route.request().url()).pathname
    if (path === '/v1/workspaces') return route.fulfill({ json: [{ id: 'demo', name: 'Demo' }] })
    if (path === '/v1/me') return route.fulfill({ json: callerIdentity({ id: `usr_${role}`, role }, route.request()) })
    if (path === '/v1/workspace/config') {
      if (route.request().method() === 'PUT') {
        const body = route.request().postDataJSON() as { document: Record<string, unknown> }
        saved.push(body.document)
        if (refusal) return route.fulfill({ status: 422, json: { error: 'validation_failed', fields: [refusal] } })
        current = body.document
        version++
        return route.fulfill({ json: { document: current, version, event_id: 42 } })
      }
      return route.fulfill({ json: { document: current, version } })
    }
    if (path === '/v1/workspaces/demo/decision-mode') return route.fulfill({ json: askMode })
    if (path === '/v1/workspace')
      return route.fulfill({ json: { workspace: 'demo', max_bounces: 3, database: 'postgres', repos: [] } })
    // The operator's General tab reads the Companion connections and roster.
    if (path === '/v1/workspaces/demo/companions') return route.fulfill({ json: { companions: [] } })
    if (path === '/v1/workspaces/demo/companions/agents') return route.fulfill({ json: { agents: [] } })
    return route.fulfill({ json: [] })
  })
  return () => saved
}

test('changed review scope settings save and read back after a reload', async ({ page }) => {
  const saved = await mockReviewScopeAPIs(page, document)
  await page.goto('/w/demo/workspace')
  await openPolicyTab(page)

  const later = page.getByRole('radiogroup', { name: 'After requested changes, review' })
  const refresh = page.getByRole('radiogroup', { name: 'If the branch moves after approval, review' })
  await later.getByRole('radio', { name: 'Everything' }).check()
  await refresh.getByRole('radio', { name: 'Everything' }).check()
  await page.getByRole('button', { name: 'Save changes' }).click()
  await expect(page.getByText(/Recorded config.updated event 42/)).toBeVisible()
  expect(saved()).toHaveLength(1)
  expect(saved()[0]).toMatchObject({ later_round_review: 'full', refresh_review: 'full' })

  await page.reload()
  await openPolicyTab(page)
  await expect(later.getByRole('radio', { name: 'Everything' })).toBeChecked()
  await expect(refresh.getByRole('radio', { name: 'Everything' })).toBeChecked()
  await expect(refresh.getByRole('radio', { name: 'New changes' })).not.toBeChecked()
  await expect(page.getByText('Unsaved changes', { exact: true })).toHaveCount(0)
})

test('both review scopes default to New changes, and the largest minor fix shows only while its switch is on', async ({
  page,
}) => {
  const withoutLaterRound = { ...document }
  delete (withoutLaterRound as Record<string, unknown>).later_round_review
  await mockReviewScopeAPIs(page, withoutLaterRound)
  await page.goto('/w/demo/workspace')
  await openPolicyTab(page)

  for (const name of ['After requested changes, review', 'If the branch moves after approval, review']) {
    const group = page.getByRole('radiogroup', { name })
    await expect(group.getByRole('radio', { name: 'New changes' })).toBeChecked()
    await expect(group.getByRole('radio', { name: 'Everything' })).not.toBeChecked()
  }
  const polish = page.getByRole('switch', { name: 'Minor fixes skip another review' })
  const largest = page.getByRole('spinbutton', { name: 'Largest minor fix in lines' })
  await expect(polish).toHaveAccessibleDescription('Applies when the approved round has only P3 and P4 findings.')
  await expect(polish).not.toBeChecked()
  await expect(largest).toHaveCount(0)
  await polish.click()
  await expect(largest).toHaveValue('200')
  await polish.click()
  await expect(largest).toHaveCount(0)
  await expect(page.getByRole('switch', { name: 'Skip refresh review on polish' })).toHaveCount(0)
})

// req-delegated-execution AC-6.4; component-web-dashboard invariant 33: the
// Policy tab shows the served progress report interval, says that 0 turns it
// off, and saves the text under execution.progress_report_interval.
const servedInterval = { ...document, execution: { ...document.execution, progress_report_interval: '10m' } }

test('the progress report interval shows the served value and saves under its key', async ({ page }) => {
  const saved = await mockReviewScopeAPIs(page, servedInterval)
  await page.goto('/w/demo/workspace')
  await openPolicyTab(page)

  const interval = page.getByRole('textbox', { name: 'Progress report interval' })
  await expect(interval).toHaveValue('10m')
  await expect(interval).toHaveAccessibleDescription('1m to 60m, or 0 for off. Current tasks too.')
  await expect(page.getByText('Unsaved changes', { exact: true })).toHaveCount(0)

  await interval.fill('5m')
  await expect(page.getByText('Unsaved changes', { exact: true })).toBeVisible()
  await page.getByRole('button', { name: 'Save changes' }).click()
  await expect(page.getByText(/Recorded config.updated event 42/)).toBeVisible()
  expect(saved().at(-1)).toMatchObject({
    execution: { ...document.execution, progress_report_interval: '5m' },
  })

  await page.reload()
  await openPolicyTab(page)
  await expect(page.getByRole('textbox', { name: 'Progress report interval' })).toHaveValue('5m')

  await page.getByRole('textbox', { name: 'Progress report interval' }).fill('0')
  await page.getByRole('button', { name: 'Save changes' }).click()
  await expect(page.getByText(/Recorded config.updated event 42/)).toBeVisible()
  expect(saved().at(-1)).toMatchObject({ execution: { progress_report_interval: '0' } })
})

test('a refused progress report interval shows as a field error on the Policy tab', async ({ page }) => {
  const message = 'execution.progress_report_interval must be 0 or a duration from 1m to 60m'
  const saved = await mockReviewScopeAPIs(page, servedInterval, {
    field: 'execution.progress_report_interval',
    message,
  })
  await page.goto('/w/demo/workspace')
  await openPolicyTab(page)

  const interval = page.getByRole('textbox', { name: 'Progress report interval' })
  await interval.fill('2h')
  await page.getByRole('button', { name: 'Save changes' }).click()
  await expect(page.getByRole('tabpanel').getByRole('alert')).toHaveText(message)
  expect(saved().at(-1)).toMatchObject({ execution: { progress_report_interval: '2h' } })
  await expect(interval).toHaveAttribute('aria-invalid', 'true')
  await expect(page.getByRole('tab', { name: /Policy/ })).toHaveAttribute('aria-selected', 'true')
})

// req-risk-based-review AC-1.3, AC-1.4: turning the risk policy on shows the
// default tier table, and a save sends the chosen mode with every edited value.
test('turning the risk policy on saves the chosen mode and every edited tier value', async ({ page }) => {
  const submitted = await mockAPIs(page)
  await page.goto('/w/demo/workspace')
  await openPolicyTab(page)
  const mode = page.getByRole('radiogroup', { name: 'Risk mode' })
  const table = page.getByRole('table', { name: 'Risk tier requirements' })
  const notYet = page.getByText('These numbers do not change reviews or merges yet.')
  await expect(mode.getByRole('radio', { name: 'Off' })).toBeChecked()
  await expect(table).toHaveCount(0)
  await mode.getByRole('radio', { name: 'Enforce' }).check()
  await expect(table.getByRole('columnheader')).toHaveText(['Tier', 'Reviewers', 'Approvals', 'Verification'])
  await expect(table.getByRole('rowheader')).toHaveText(['Low', 'Medium', 'High'])
  await expect(notYet).toHaveCount(0)
  // A tier's verification scope starts unset, and Not set removes it again.
  await expect(page.getByLabel('Low verification scope')).toHaveValue('')
  await page.getByLabel('Low verification scope').selectOption('standard')
  await page.getByLabel('Low verification scope').selectOption('')
  await page.getByLabel('High verification scope').selectOption('full')
  await page.getByLabel('Medium agent reviews').fill('2')
  await page.getByLabel('High human approvals').fill('3')
  await mode.getByRole('radio', { name: 'Record' }).check()
  await expect(notYet).toBeVisible()
  await page.getByRole('button', { name: 'Save changes' }).click()

  await expect(page.getByText(/Recorded config.updated event 42/)).toBeVisible()
  expect(submitted()?.document).toMatchObject({
    risk_policy: {
      mode: 'record',
      tiers: {
        low: { agent_reviews: 1, human_approvals: 0 },
        medium: { agent_reviews: 2, human_approvals: 1 },
        high: { agent_reviews: 2, human_approvals: 3, verification_scope: 'full' },
      },
    },
  })
  const saved = submitted()?.document as { risk_policy: { tiers: Record<string, object> } }
  expect(saved.risk_policy.tiers.low).not.toHaveProperty('verification_scope')
  expect(saved.risk_policy.tiers.medium).not.toHaveProperty('verification_scope')
})

// component-web-dashboard v61 invariant 33; req-delivery-and-forge AC-8.1: the
// General tab's issue publication switch reads off when the key is absent, and
// a save writes issue_publication.enabled.
test('the General tab saves issue publication as issue_publication.enabled', async ({ page }) => {
  const submitted = await mockAPIs(page)
  await page.goto('/w/demo/workspace')
  await page.getByRole('tab', { name: 'General' }).click()
  const publish = page.getByRole('switch', { name: 'Publish GitHub issues for approved plans' })
  await expect(publish).not.toBeChecked()
  await publish.click()
  await expect(publish).toBeChecked()
  await page.getByRole('button', { name: 'Save changes' }).click()

  await expect(page.getByText(/Recorded config.updated event 42/)).toBeVisible()
  expect(submitted()?.document).toMatchObject({ issue_publication: { enabled: true } })
})

// req-crates AC-7.7; component-web-dashboard invariants 31 and 33: the
// General tab binds auto_crate_branch as an off-by-default switch, a save
// reads back after a reload, a refusal of the field shows on General, and
// the read-only summary states whether automatic crate branches are on.
test('the General tab saves auto_crate_branch, shows its refusal, and the summary states it', async ({ page }) => {
  const toggle = page.getByRole('switch', { name: 'Auto-generate crate branch' })
  const general = page.getByRole('tab', { name: /General/ })
  for (const { served, on } of [
    { served: document, on: false },
    { served: { ...document, auto_crate_branch: false }, on: false },
    { served: { ...document, auto_crate_branch: true }, on: true },
  ]) {
    await page.unrouteAll({ behavior: 'wait' })
    const saved = await mockReviewScopeAPIs(page, served)
    await page.goto('/w/demo/workspace')
    await general.click()
    await expect(toggle).toBeChecked({ checked: on })
    await expect(page.getByText('Unsaved changes', { exact: true })).toHaveCount(0)
    await toggle.click()
    await expect(page.getByText('Unsaved changes', { exact: true })).toBeVisible()
    await page.getByRole('button', { name: 'Save changes' }).click()
    await expect(page.getByText(/Recorded config.updated event 42/)).toBeVisible()
    expect(saved()).toHaveLength(1)
    expect(saved()[0].auto_crate_branch).toBe(!on)
    await page.reload()
    await general.click()
    await expect(toggle).toBeChecked({ checked: !on })

    await page.unrouteAll({ behavior: 'wait' })
    await mockReviewScopeAPIs(page, served, undefined, 'viewer')
    await page.goto('/w/demo/workspace')
    await expect(page.getByText('Automatic crate branches:')).toHaveText(
      `Automatic crate branches: ${on ? 'on' : 'off'}`,
    )
    await expect(toggle).toHaveCount(0)
  }

  const message = 'auto_crate_branch must be true or false'
  await page.unrouteAll({ behavior: 'wait' })
  await mockReviewScopeAPIs(page, document, { field: 'auto_crate_branch', message })
  await page.goto('/w/demo/workspace')
  await general.click()
  await toggle.click()
  await page.getByRole('tab', { name: /Policy/ }).click()
  await page.getByRole('button', { name: 'Save changes' }).click()
  await expect(general.getByTitle('Validation errors')).toBeVisible()
  await expect(page.getByRole('tab', { name: /Policy/ }).getByTitle('Validation errors')).toHaveCount(0)
  await general.click()
  await expect(page.getByRole('alert')).toHaveText(message)
})

type InstallTask = { id: string; state: string }
type ServedRepo = { name: string; url: string; base: string; install_task?: InstallTask }

// A stateful server for the Repositories card, with the answers that
// internal/httpapi/repository_install.go gives. A read attaches each
// repository's latest install task and waits while `heldRead` is set. A save files a task only for an entry that
// sends install_conveyor true. The install route records the encoded path,
// waits while `held` is set, answers from `answers` first, and otherwise files
// a queued task and answers 201 {install_task}.
async function mockRepositoryAPIs(page: Page, repos: ServedRepo[], role = 'operator', served = document) {
  const server = {
    document: { ...served, repos: repos.map(({ install_task: _task, ...repo }) => repo) } as Record<string, unknown> & {
      repos: ServedRepo[]
    },
    tasks: new Map(repos.flatMap((repo) => (repo.install_task ? [[repo.name, repo.install_task] as const] : []))),
    version: 1,
    reads: 0,
    failReads: false,
    saves: [] as Array<{ repos: Array<Record<string, unknown>> } & Record<string, unknown>>,
    installs: [] as string[],
    answers: [] as Array<{ status: number; json: Record<string, unknown> }>,
    held: undefined as Promise<void> | undefined,
    heldRead: undefined as Promise<void> | undefined,
    filed: 0,
  }
  const projected = () => ({
    ...server.document,
    repos: server.document.repos.map((repo) =>
      server.tasks.has(repo.name) ? { ...repo, install_task: server.tasks.get(repo.name) } : repo,
    ),
  })
  await page.addInitScript(() => {
    localStorage.setItem('conveyor-workspace', 'demo')
  })
  await page.route('**/v1/**', async (route: Route) => {
    const path = new URL(route.request().url()).pathname
    const method = route.request().method()
    if (path === '/v1/workspaces') return route.fulfill({ json: [{ id: 'demo', name: 'Demo' }] })
    if (path === '/v1/me') return route.fulfill({ json: callerIdentity({ id: `usr_${role}`, role }, route.request()) })
    if (path === '/v1/workspace/config') {
      if (method === 'PUT') {
        const body = route.request().postDataJSON() as { document: (typeof server.saves)[number] }
        server.saves.push(body.document)
        for (const repo of body.document.repos)
          if (repo.install_conveyor === true && !server.tasks.has(String(repo.name)))
            server.tasks.set(String(repo.name), { id: `task-${repo.name}-opt-in`, state: 'queued' })
        server.document = {
          ...body.document,
          repos: body.document.repos.map(
            ({ install_conveyor: _optIn, install_task: _task, ...repo }) => repo as unknown as ServedRepo,
          ),
        }
        server.version++
        return route.fulfill({ json: { document: projected(), version: server.version, event_id: 42 } })
      }
      server.reads++
      if (server.failReads) return route.fulfill({ status: 500, body: 'internal server error' })
      // The answer is the state when the read arrived, even when it is held.
      const answer = { document: projected(), version: server.version }
      if (server.heldRead) await server.heldRead
      return route.fulfill({ json: answer })
    }
    const install = /^\/v1\/workspace\/repositories\/(.+)\/install$/.exec(path)
    if (install && method === 'POST') {
      server.installs.push(install[1])
      if (server.held) await server.held
      const answer = server.answers.shift()
      if (answer) return route.fulfill(answer)
      const task = { id: `task-filed-${++server.filed}`, state: 'queued' }
      server.tasks.set(decodeURIComponent(install[1]), task)
      return route.fulfill({ status: 201, json: { install_task: task } })
    }
    if (path === '/v1/workspace')
      return route.fulfill({ json: { workspace: 'demo', max_bounces: 3, database: 'postgres', repos: [] } })
    // The operator's General tab reads the Companion connections and roster.
    if (path === '/v1/workspaces/demo/companions') return route.fulfill({ json: { companions: [] } })
    if (path === '/v1/workspaces/demo/companions/agents') return route.fulfill({ json: { agents: [] } })
    return route.fulfill({ json: [] })
  })
  return server
}

async function openGeneralTab(page: Page) {
  const general = page.getByRole('tab', { name: /General/ })
  await general.click()
  await expect(general).toHaveAttribute('aria-selected', 'true')
}

const repositoryRow = (page: Page, index: number) => page.getByTestId('repository-row').nth(index)
const repo = (name: string, install_task?: InstallTask): ServedRepo => ({
  name,
  url: `https://github.com/acme/${name.replace(' ', '-')}`,
  base: 'main',
  ...(install_task ? { install_task } : {}),
})
const installHint = "File a task to add agent instructions and Conveyor's skills as a pull request."
const saveFirst = "Save this repository's changes before you install Conveyor."

// Reads the configuration again the way the page does: when the tab is shown
// after the read's five-second freshness. The test installs the page clock.
async function readAgain(page: Page) {
  await page.clock.fastForward('00:06')
  await page.evaluate(() => window.document.dispatchEvent(new Event('visibilitychange', { bubbles: true })))
}

// req-repository-onboarding AC-3.2, AC-3.3, AC-3.4, AC-3.7;
// component-web-dashboard invariant 32: a saved row has no install switch. An
// open or merged task shows only its link and state, a closed task adds Retry
// install, and no task offers Install Conveyor. A row's own unsaved edits
// disable its action. A press files the task through the encoded route, and the
// row takes the returned task with no configuration read and no lost edit. A
// save sends no install field and files nothing.
test('saved repository rows show their install task and file one from the row', async ({ page }) => {
  const server = await mockRepositoryAPIs(page, [
    repo('api', { id: 'task-api-1', state: 'queued' }),
    repo('docs', { id: 'task-docs-1', state: 'merged' }),
    repo('web app'),
    repo('cli', { id: 'task-cli-1', state: 'closed' }),
    repo('tools', { id: 'task-tools-1', state: 'closed' }),
  ])
  const expectRows = async () => {
    for (const { index, task, action } of [
      { index: 0, task: ['task-api-1', 'queued'], action: '' },
      { index: 1, task: ['task-docs-1', 'merged'], action: '' },
      { index: 2, task: undefined, action: 'Install Conveyor' },
      { index: 3, task: ['task-cli-1', 'closed'], action: 'Retry install' },
      { index: 4, task: ['task-tools-1', 'closed'], action: 'Retry install' },
    ]) {
      const row = repositoryRow(page, index)
      await expect(row.getByRole('switch')).toHaveCount(0)
      await expect(row.getByRole('checkbox')).toHaveCount(0)
      await expect(row.getByRole('link')).toHaveText(task ? [task[0]] : [])
      if (task) await expect(row.getByText(task[1], { exact: true })).toBeVisible()
      for (const name of ['Install Conveyor', 'Retry install'])
        await expect(row.getByRole('button', { name })).toHaveCount(name === action ? 1 : 0)
      if (action) await expect(row.getByRole('button', { name: action })).toHaveAccessibleDescription(installHint)
    }
  }
  await page.goto('/w/demo/workspace')
  await openGeneralTab(page)
  await expectRows()

  // Unsaved edits on this tab and on another tab change no row control.
  await page.getByLabel('Work-order queue timeout').fill('12h')
  await openPolicyTab(page)
  await page.getByLabel('Reviewers per round').fill('3')
  await openGeneralTab(page)
  await expectRows()

  // A row's own name, URL, or base edit disables its action until it is saved.
  const webApp = repositoryRow(page, 2)
  const cli = repositoryRow(page, 3)
  const tools = repositoryRow(page, 4)
  for (const { row, field, edited, saved, action } of [
    { row: webApp, field: 'Name', edited: 'web-app', saved: 'web app', action: 'Install Conveyor' },
    {
      row: cli,
      field: 'URL',
      edited: 'https://github.com/acme/tool',
      saved: 'https://github.com/acme/cli',
      action: 'Retry install',
    },
    { row: cli, field: 'Base', edited: 'develop', saved: 'main', action: 'Retry install' },
  ]) {
    await row.getByLabel(field).fill(edited)
    await expect(row.getByRole('button', { name: action })).toBeDisabled()
    await expect(row.getByRole('button', { name: action })).toHaveAccessibleDescription(saveFirst)
    await row.getByLabel(field).fill(saved)
    await expect(row.getByRole('button', { name: action })).toBeEnabled()
  }
  // This edit stays until the save, across a visit to another tab.
  await tools.getByLabel('Base').fill('develop')
  await openPolicyTab(page)
  await openGeneralTab(page)
  await expect(tools.getByLabel('Base')).toHaveValue('develop')
  await expect(tools.getByRole('button', { name: 'Retry install' })).toBeDisabled()
  await expect(page.getByText('· General, Policy')).toBeVisible()

  // A press in flight disables its button, its row, and the save.
  const reads = server.reads
  let release = () => {}
  server.held = new Promise((resolve) => {
    release = resolve
  })
  await webApp.getByRole('button', { name: 'Install Conveyor' }).click()
  await expect(webApp.getByRole('button', { name: 'Install Conveyor' })).toBeDisabled()
  await expect(webApp.getByText('Conveyor is filing the install task.')).toBeVisible()
  await expect(webApp.getByLabel('Name', { exact: true })).toBeDisabled()
  await expect(page.getByRole('button', { name: 'Save changes' })).toBeDisabled()
  await expect(cli.getByRole('button', { name: 'Retry install' })).toBeEnabled()
  release()
  server.held = undefined
  await expect(webApp.getByRole('link')).toHaveText(['task-filed-1'])
  await expect(webApp.getByText('queued', { exact: true })).toBeVisible()
  await expect(webApp.getByRole('button', { name: /Install Conveyor|Retry install/ })).toHaveCount(0)
  await cli.getByRole('button', { name: 'Retry install' }).click()
  await expect(cli.getByRole('link')).toHaveText(['task-filed-2'])
  await expect(cli.getByRole('button', { name: 'Retry install' })).toHaveCount(0)
  expect(server.installs).toEqual(['web%20app', 'cli'])
  expect(server.reads).toBe(reads)
  await expect(page.getByLabel('Work-order queue timeout')).toHaveValue('12h')
  await expect(tools.getByLabel('Base')).toHaveValue('develop')
  await expect(page.getByText('· General, Policy')).toBeVisible()

  await page.getByRole('button', { name: 'Save changes' }).click()
  await expect(page.getByText(/Recorded config.updated event 42/)).toBeVisible()
  expect(server.saves).toHaveLength(1)
  expect(server.saves[0]).toMatchObject({ work_order_queue_timeout: '12h', review: { seats: [{}, {}, {}] } })
  expect(server.saves[0].repos[4]).toEqual({ name: 'tools', url: 'https://github.com/acme/tools', base: 'develop' })
  for (const entry of server.saves[0].repos) {
    expect(entry).not.toHaveProperty('install_task')
    expect(entry).not.toHaveProperty('install_conveyor')
  }
  // The receipt keeps each task, files nothing, and the saved edit frees the action.
  expect(server.installs).toHaveLength(2)
  for (const [index, id] of ['task-api-1', 'task-docs-1', 'task-filed-1', 'task-filed-2', 'task-tools-1'].entries())
    await expect(repositoryRow(page, index).getByRole('link')).toHaveText([id])
  await expect(tools.getByLabel('Base')).toHaveValue('develop')
  await expect(tools.getByRole('button', { name: 'Retry install' })).toBeEnabled()

  await page.reload()
  await openGeneralTab(page)
  await expect(repositoryRow(page, 2).getByRole('link')).toHaveText(['task-filed-1'])
  await expect(repositoryRow(page, 3).getByRole('link')).toHaveText(['task-filed-2'])
})

// req-repository-onboarding AC-3.1, AC-3.2: an added row offers an unchecked
// opt-in. A read that changes only install tasks, a failed read, and a visit
// to another tab keep the row and its opt-in. A read that changes the
// configuration replaces the draft, as before. A save sends install_conveyor
// true only for a checked added row, and the saved row then shows no opt-in.
test('a new repository row offers an unchecked install opt-in that a save sends once', async ({ page }) => {
  await page.clock.install()
  const server = await mockRepositoryAPIs(page, [repo('api', { id: 'task-api-1', state: 'queued' })])
  await page.goto('/w/demo/workspace')
  await openGeneralTab(page)
  const api = repositoryRow(page, 0)
  const addRow = async (index: number, name: string) => {
    await page.getByRole('button', { name: 'Add repository' }).click()
    const row = repositoryRow(page, index)
    const optIn = row.getByRole('checkbox', { name: 'Install Conveyor' })
    await expect(optIn).not.toBeChecked()
    await expect(optIn).toHaveAccessibleDescription(installHint)
    await expect(row.getByRole('button', { name: /Install Conveyor|Retry install/ })).toHaveCount(0)
    await row.getByLabel('Name', { exact: true }).fill(name)
    await row.getByLabel('URL').fill(`https://github.com/acme/${name}`)
    return { row, optIn }
  }
  for (const [index, { name, checked }] of [
    { name: 'tools', checked: false },
    { name: 'site', checked: true },
  ].entries()) {
    let { row, optIn } = await addRow(index + 1, name)
    if (checked) {
      await optIn.check()
      await openPolicyTab(page)
      await page.getByLabel('Reviewers per round').fill('3')
      await openGeneralTab(page)
      await expect(row.getByLabel('Name', { exact: true })).toHaveValue(name)
      await expect(optIn).toBeChecked()

      server.tasks.set('api', { id: 'task-api-1', state: 'merged' })
      await readAgain(page)
      await expect(api.getByText('merged', { exact: true })).toBeVisible()
      await expect(row.getByLabel('Name', { exact: true })).toHaveValue(name)
      await expect(optIn).toBeChecked()

      server.failReads = true
      await readAgain(page)
      await expect(page.getByText(/This page keeps your unsaved edits\./)).toBeVisible()
      await expect(row.getByLabel('Name', { exact: true })).toHaveValue(name)
      await expect(optIn).toBeChecked()
      await expect(api.getByRole('link')).toHaveText(['task-api-1'])
      await expect(api.getByText('merged', { exact: true })).toBeVisible()
      server.failReads = false
      await page.getByRole('button', { name: 'Try again' }).click()
      await expect(page.getByText(/This page keeps your unsaved edits\./)).toHaveCount(0)
      await expect(optIn).toBeChecked()
    } else {
      server.document.work_order_queue_timeout = '12h'
      await readAgain(page)
      await expect(page.getByLabel('Work-order queue timeout')).toHaveValue('12h')
      await expect(page.getByTestId('repository-row')).toHaveCount(1)
      ;({ row, optIn } = await addRow(index + 1, name))
    }
    await page.getByRole('button', { name: 'Save changes' }).click()
    await expect(page.getByText(/Recorded config.updated event 42/)).toBeVisible()

    const sent = server.saves.at(-1)!.repos
    expect(sent).toHaveLength(index + 2)
    expect(sent.at(-1)).toEqual({
      name,
      url: `https://github.com/acme/${name}`,
      base: 'main',
      ...(checked ? { install_conveyor: true } : {}),
    })
    for (const entry of sent.slice(0, -1)) {
      expect(entry).not.toHaveProperty('install_conveyor')
      expect(entry).not.toHaveProperty('install_task')
    }
    await expect(row.getByRole('checkbox')).toHaveCount(0)
    await expect(row.getByRole('link')).toHaveText(checked ? [`task-${name}-opt-in`] : [])
    await expect(row.getByRole('button', { name: 'Install Conveyor' })).toHaveCount(checked ? 0 : 1)
  }
})

// req-repository-onboarding AC-3.3, AC-3.4, AC-3.7; component-web-dashboard
// invariant 32: a refusal stays in its row, a failed read keeps the page, a
// 409 shows the task that exists, a configuration read waits for an install
// request in flight, a press cancels a read already in flight, a read that
// changes only install tasks keeps every edit and reaches a renamed row by its
// saved name, a read that changes the configuration replaces the draft, and a
// member who cannot manage the workspace sees task links with no control.
test('repository install refusals, reads, and read-only rows keep the row and the draft right', async ({ page }) => {
  await page.clock.install()
  const server = await mockRepositoryAPIs(page, [
    repo('web'),
    repo('cli', { id: 'task-cli-1', state: 'closed' }),
    repo('docs'),
    repo('site'),
    repo('tools', { id: 'task-tools-1', state: 'closed' }),
  ])
  await page.goto('/w/demo/workspace')
  await openPolicyTab(page)
  await page.getByLabel('Reviewers per round').fill('3')
  await openGeneralTab(page)
  const [web, cli, docs, site, tools] = [0, 1, 2, 3, 4].map((index) => repositoryRow(page, index))

  for (const { row, action, status, json, message } of [
    {
      row: cli,
      action: 'Retry install',
      status: 404,
      json: { error: 'repository_not_found', message: 'The repository is not registered in this workspace.' },
      message: 'The repository is not registered in this workspace.',
    },
    {
      row: web,
      action: 'Install Conveyor',
      status: 422,
      json: { error: 'validation_failed', fields: [{ field: 'name', message: 'repository install key is too long' }] },
      message: 'repository install key is too long',
    },
  ]) {
    server.answers.push({ status, json })
    await row.getByRole('button', { name: action }).click()
    await expect(row.getByRole('alert')).toHaveText(message)
    await expect(row.getByRole('button', { name: action })).toBeEnabled()
    await expect(cli.getByRole('link')).toHaveText(['task-cli-1'])
    await expect(tools.getByRole('link')).toHaveText(['task-tools-1'])
    await expect(page.getByText('· Policy')).toBeVisible()
  }

  // A failed read keeps the last configuration, each row's controls, and the edits.
  await site.getByLabel('Name', { exact: true }).fill('site-renamed')
  server.failReads = true
  await readAgain(page)
  await expect(page.getByText(/This page keeps your unsaved edits\./)).toBeVisible()
  await expect(cli.getByRole('link')).toHaveText(['task-cli-1'])
  await expect(cli.getByRole('button', { name: 'Retry install' })).toBeEnabled()
  await expect(web.getByRole('button', { name: 'Install Conveyor' })).toBeEnabled()
  await expect(site.getByLabel('Name', { exact: true })).toHaveValue('site-renamed')
  await expect(site.getByRole('button', { name: 'Install Conveyor' })).toBeDisabled()
  await expect(page.getByText('· General, Policy')).toBeVisible()
  server.failReads = false
  await page.getByRole('button', { name: 'Try again' }).click()
  await expect(page.getByText(/This page keeps your unsaved edits\./)).toHaveCount(0)
  await expect(site.getByLabel('Name', { exact: true })).toHaveValue('site-renamed')

  // A 409 shows the open task that blocks another one, from no task or a closed task.
  for (const { row, name, action, task } of [
    { row: web, name: 'web', action: 'Install Conveyor', task: { id: 'task-web-open', state: 'queued' } },
    { row: tools, name: 'tools', action: 'Retry install', task: { id: 'task-tools-2', state: 'queued' } },
  ]) {
    server.tasks.set(name, task)
    server.answers.push({
      status: 409,
      json: {
        error: 'repository_install_exists',
        message: 'An install task for this repository is open or merged.',
        install_task: task,
      },
    })
    await row.getByRole('button', { name: action }).click()
    await expect(row.getByRole('link')).toHaveText([task.id])
    await expect(row.getByRole('status')).toHaveText('An install task for this repository is open or merged.')
    await expect(row.getByRole('alert')).toHaveCount(0)
    await expect(row.getByRole('button', { name: /Install Conveyor|Retry install/ })).toHaveCount(0)
  }
  // A refusal in another row leaves an open task's row as it is.
  server.answers.push({
    status: 404,
    json: { error: 'repository_not_found', message: 'The repository is not registered in this workspace.' },
  })
  await docs.getByRole('button', { name: 'Install Conveyor' }).click()
  await expect(docs.getByRole('alert')).toHaveText('The repository is not registered in this workspace.')
  await expect(web.getByRole('link')).toHaveText(['task-web-open'])
  await expect(web.getByText('queued', { exact: true })).toBeVisible()
  await expect(web.getByRole('status')).toHaveText('An install task for this repository is open or merged.')

  // A read that starts while the request is in flight waits for it.
  let release = () => {}
  server.held = new Promise((resolve) => {
    release = resolve
  })
  await cli.getByRole('button', { name: 'Retry install' }).click()
  await expect(cli.getByRole('button', { name: 'Retry install' })).toBeDisabled()
  await expect(cli.getByText('Conveyor is filing the install task.')).toBeVisible()
  await expect(cli.getByRole('link')).toHaveText(['task-cli-1'])
  await expect(cli.getByLabel('Name', { exact: true })).toBeDisabled()
  await expect(cli.getByRole('button', { name: 'Remove repository cli' })).toBeDisabled()
  await expect(web.getByLabel('Name', { exact: true })).toBeEnabled()
  await expect(page.getByRole('button', { name: 'Save changes' })).toBeDisabled()
  const reads = server.reads
  await readAgain(page)
  await page.waitForTimeout(500)
  expect(server.reads).toBe(reads)
  release()
  server.held = undefined
  await expect(cli.getByRole('link')).toHaveText(['task-filed-1'])
  await expect.poll(() => server.reads).toBe(reads + 1)
  await expect(cli.getByRole('link')).toHaveText(['task-filed-1'])
  await expect(page.getByRole('button', { name: 'Save changes' })).toBeEnabled()
  await expect(site.getByLabel('Name', { exact: true })).toHaveValue('site-renamed')

  // A press cancels a read already in flight, so its older answer cannot
  // remove the task the press filed.
  let releaseRead = () => {}
  server.heldRead = new Promise((resolve) => {
    releaseRead = resolve
  })
  const readsBeforeHeld = server.reads
  await readAgain(page)
  await expect.poll(() => server.reads).toBe(readsBeforeHeld + 1)
  await docs.getByRole('button', { name: 'Install Conveyor' }).click()
  await expect(docs.getByRole('link')).toHaveText(['task-filed-2'])
  releaseRead()
  server.heldRead = undefined
  await page.waitForTimeout(500)
  await expect(docs.getByRole('link')).toHaveText(['task-filed-2'])

  // A read that changes only install tasks keeps every edit, and a renamed
  // row takes the task of its saved name.
  server.tasks.set('cli', { id: 'task-filed-1', state: 'merged' })
  server.tasks.set('site', { id: 'task-site-elsewhere', state: 'queued' })
  await readAgain(page)
  await expect(cli.getByText('merged', { exact: true })).toBeVisible()
  await expect(site.getByRole('link')).toHaveText(['task-site-elsewhere'])
  await expect(site.getByLabel('Name', { exact: true })).toHaveValue('site-renamed')
  await expect(site.getByRole('button', { name: 'Install Conveyor' })).toHaveCount(0)
  await expect(page.getByText('· General, Policy')).toBeVisible()

  // A read that changes the configuration replaces the draft, as before.
  server.document.work_order_queue_timeout = '12h'
  await readAgain(page)
  await expect(page.getByLabel('Work-order queue timeout')).toHaveValue('12h')
  await expect(site.getByLabel('Name', { exact: true })).toHaveValue('site')
  await expect(page.getByText('Unsaved changes', { exact: true })).toHaveCount(0)

  // A member who cannot manage the workspace reads links and states only.
  await page.unrouteAll({ behavior: 'wait' })
  const viewer = await mockRepositoryAPIs(
    page,
    [
      repo('web', { id: 'task-web-open', state: 'queued' }),
      repo('cli', { id: 'task-cli-1', state: 'closed' }),
      repo('docs'),
    ],
    'viewer',
  )
  await page.goto('/w/demo/workspace')
  const list = page.getByRole('list', { name: 'Repositories' })
  await expect(list.getByRole('listitem')).toHaveText([
    /^web\s*Install task\s*task-web-open\s*queued$/,
    /^cli.*closed$/,
    'docs',
  ])
  await expect(page.getByRole('button', { name: /Install Conveyor|Retry install|Save changes/ })).toHaveCount(0)
  await expect(page.getByRole('checkbox')).toHaveCount(0)
  await expect(page.getByRole('tab')).toHaveCount(0)
  viewer.tasks.set('docs', { id: 'task-docs-1', state: 'queued' })
  await readAgain(page)
  await expect(list.getByRole('listitem').nth(2)).toHaveText(/^docs\s*Install task\s*task-docs-1\s*queued$/)
  viewer.failReads = true
  await readAgain(page)
  await expect(page.getByText(/This page shows the last configuration it read\./)).toBeVisible()
  await expect(list.getByRole('link')).toHaveText(['task-web-open', 'task-cli-1', 'task-docs-1'])
})

// The visual check (AGENTS.md): set CONVEYOR_SCREENSHOT_DIR to a directory
// outside the checkout to save the page as it opens on General, the General
// tab with the Crates card, and the Repositories card, at 375 px and at a
// desktop width.
test('workspace General tab screenshots', async ({ page }) => {
  const shots = process.env.CONVEYOR_SCREENSHOT_DIR
  test.skip(!shots, 'CONVEYOR_SCREENSHOT_DIR is not set')
  await mockReviewScopeAPIs(page, { ...document, auto_crate_branch: true })
  for (const width of [375, 1280]) {
    await page.setViewportSize({ width, height: 900 })
    await page.goto('/w/demo/workspace')
    await expect(page.getByRole('tab', { name: 'General' })).toHaveAttribute('aria-selected', 'true')
    await page.evaluate(() => document.fonts.ready)
    await page.screenshot({ path: `${shots}/workspace-opens-general-${width}.png` })
    // The card's last line, so the whole Crates card is in view.
    await page.getByText('Existing crates keep their branch.').scrollIntoViewIfNeeded()
    await page.evaluate(() => document.fonts.ready)
    await page.screenshot({ path: `${shots}/workspace-general-crates-${width}.png` })
  }

  // The Repositories card with an open, a no-task, a closed, and a new row.
  await page.unrouteAll({ behavior: 'wait' })
  await mockRepositoryAPIs(page, [
    repo('api', { id: 'task-api-1', state: 'queued' }),
    repo('web app'),
    repo('cli', { id: 'task-cli-1', state: 'closed' }),
  ])
  // The viewport holds the whole General tab, so the card is drawn in full and
  // the save bar sits below the content instead of over the new row.
  for (const width of [375, 1280]) {
    await page.setViewportSize({ width, height: width === 375 ? 3600 : 2000 })
    await page.goto('/w/demo/workspace')
    await openGeneralTab(page)
    await page.getByRole('button', { name: 'Add repository' }).click()
    const card = page
      .getByRole('heading', { name: 'Repositories', exact: true })
      .locator('xpath=ancestor::div[contains(concat(" ", normalize-space(@class), " "), " rounded-lg ")][1]')
    await card.scrollIntoViewIfNeeded()
    await page.evaluate(() => document.fonts.ready)
    await card.screenshot({ path: `${shots}/workspace-repositories-${width}.png` })
  }
})

// The visual check (AGENTS.md): set CONVEYOR_SCREENSHOT_DIR to capture the
// Risk review card with a verification scope column at 375 and 1280 px. CI
// leaves it unset, so the test skips.
test('visual check: risk review card with verification scopes', async ({ page }) => {
  const shots = process.env.CONVEYOR_SCREENSHOT_DIR
  test.skip(!shots, 'CONVEYOR_SCREENSHOT_DIR is not set')
  await mockAPIs(page)
  for (const width of [375, 1280]) {
    // The viewport holds the whole Policy tab, so the save bar sits below the
    // card instead of over it.
    await page.setViewportSize({ width, height: width === 375 ? 3600 : 2000 })
    await page.goto('/w/demo/workspace')
    await openPolicyTab(page)
    await page.getByRole('radiogroup', { name: 'Risk mode' }).getByRole('radio', { name: 'Enforce' }).check()
    await page.getByLabel('Low verification scope').selectOption('narrow')
    await page.getByLabel('High verification scope').selectOption('full')
    const card = page
      .getByRole('heading', { name: 'Risk review', exact: true })
      .locator('xpath=ancestor::div[contains(concat(" ", normalize-space(@class), " "), " rounded-lg ")][1]')
    await card.scrollIntoViewIfNeeded()
    await page.evaluate(() => document.fonts.ready)
    await card.screenshot({ path: `${shots}/risk-review-scopes-${width}.png` })
  }
})
