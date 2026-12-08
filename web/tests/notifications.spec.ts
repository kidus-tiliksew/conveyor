import { mkdirSync } from 'node:fs'
import { join } from 'node:path'
import { expect, type Page, type Request, test } from '@playwright/test'
import { mockSettingsPage } from './helpers/settings'

// Smoke specs for the Notifications card on Settings
// (req-operator-notifications AC-4.1, AC-4.2; component-operator-notifications;
// component-testing-strategy). The mocks prove what the card shows and sends,
// not server authorization. Each test serves its own projections.

type Projection = Record<string, unknown>
type Reply = { status: number; json?: unknown }

const roleDefaults = {
  approvals: 'immediate',
  failures: 'immediate',
  proposals: 'digest',
  feedback: 'digest',
  completions: 'off',
}
const allOff = { approvals: 'off', failures: 'off', proposals: 'off', feedback: 'off', completions: 'off' }

function projection(overrides: Projection = {}): Projection {
  return {
    version: 0,
    saved: false,
    mail_configured: true,
    categories: roleDefaults,
    default_task_scope: 'all',
    digest: { cadence: 'daily', utc_hour: 9 },
    workspace_task_scopes: {},
    workspaces: [
      { id: 'alpha', name: 'Alpha', role: 'operator', effective_categories: roleDefaults },
      { id: 'beta', name: 'Beta', role: 'viewer', effective_categories: allOff },
    ],
    updated_at: null,
    ...overrides,
  }
}

function savedProjection(version: number, overrides: Projection = {}): Projection {
  return projection({ version, saved: true, updated_at: '2026-12-08T09:00:00Z', ...overrides })
}

/** A request held open until the test opens it, so in-flight states show without sleeps. */
function gate() {
  let open = () => {}
  const opened = new Promise<void>((resolve) => {
    open = resolve
  })
  return { opened, open }
}

/**
 * Serves /v1/me/notifications on top of the Settings mock. `gets` and `puts`
 * are queues of replies; an empty GET queue answers `current`. A reply can
 * wait on a gate. Every request is recorded.
 */
async function serveNotifications(page: Page, current: Projection) {
  const state = {
    current,
    gets: [] as Array<Reply & { wait?: Promise<void> }>,
    puts: [] as Array<Reply & { wait?: Promise<void> }>,
    getCount: 0,
    failReads: false,
    sent: [] as Request[],
  }
  await mockSettingsPage(page)
  await page.route('**/v1/me/notifications', async (route) => {
    const request = route.request()
    if (request.method() === 'GET') {
      state.getCount++
      if (state.failReads) return route.fulfill({ status: 500, json: { error: 'internal' } })
      const reply = state.gets.shift()
      await reply?.wait
      return route.fulfill(reply ? { status: reply.status, json: reply.json } : { json: state.current })
    }
    state.sent.push(request)
    const reply = state.puts.shift() ?? { status: 500, json: { error: 'unexpected' } }
    await reply.wait
    return route.fulfill({ status: reply.status, json: reply.json })
  })
  return state
}

const field = (page: Page, label: string) => page.getByLabel(label, { exact: true })
const saveButton = (page: Page) => page.getByRole('button', { name: /^Save (notification settings|reviewed changes)$/ })

test('shows saved, never saved, mail off, and no workspace states', async ({ page }) => {
  const cases = [
    {
      name: 'never saved',
      json: projection(),
      check: async () => {
        await expect(page.getByText('Not saved yet')).toBeVisible()
        await expect(page.getByText('These settings apply across all workspaces.')).toBeVisible()
        const defaults = page.getByRole('region', { name: 'Defaults until you save' })
        await expect(defaults).toContainText(
          'Alpha' + 'Approvals: Immediate, Failures: Immediate, Proposals: Digest, Feedback: Digest, Completions: Off',
        )
        await expect(defaults).toContainText(
          'Beta' + 'Approvals: Off, Failures: Off, Proposals: Off, Feedback: Off, Completions: Off',
        )
        await expect(field(page, 'Approvals')).toHaveValue('immediate')
        await expect(field(page, 'Completions')).toHaveValue('off')
        await expect(field(page, 'Frequency')).toHaveValue('daily')
        await expect(field(page, 'Hour')).toHaveValue('9')
        await expect(field(page, 'Default')).toHaveValue('all')
        await expect(field(page, 'Alpha')).toHaveValue('')
        await expect(page.getByText('Conveyor does not send email on this server.')).toHaveCount(0)
        await expect(saveButton(page)).toBeDisabled()
      },
    },
    {
      name: 'saved',
      json: savedProjection(3, {
        categories: { ...roleDefaults, completions: 'digest' },
        default_task_scope: 'assigned_to_me',
        digest: { cadence: 'hourly', utc_hour: 14 },
        workspace_task_scopes: { beta: 'all' },
      }),
      check: async () => {
        await expect(page.getByText('Not saved yet')).toHaveCount(0)
        await expect(page.getByRole('region', { name: 'Defaults until you save' })).toHaveCount(0)
        await expect(field(page, 'Completions')).toHaveValue('digest')
        await expect(field(page, 'Frequency')).toHaveValue('hourly')
        await expect(field(page, 'Hour')).toHaveCount(0)
        await expect(field(page, 'Default')).toHaveValue('assigned_to_me')
        await expect(field(page, 'Alpha')).toHaveValue('')
        await expect(field(page, 'Beta')).toHaveValue('all')
      },
    },
    {
      name: 'mail not configured',
      json: savedProjection(2, { mail_configured: false }),
      check: async () => {
        await expect(
          page.getByText('Conveyor does not send email on this server. You can still save your notification settings.'),
        ).toBeVisible()
        // The notice disables nothing.
        await field(page, 'Feedback').selectOption('immediate')
        await expect(saveButton(page)).toBeEnabled()
      },
    },
    {
      name: 'no workspaces',
      json: projection({ categories: allOff, workspaces: [] }),
      check: async () => {
        await expect(page.getByText('You are not a member of any workspace.')).toBeVisible()
        await expect(field(page, 'Alpha')).toHaveCount(0)
        await expect(field(page, 'Approvals')).toHaveValue('off')
        await field(page, 'Approvals').selectOption('digest')
        await expect(saveButton(page)).toBeEnabled()
      },
    },
    {
      name: 'first read fails',
      json: projection(),
      // Every read fails until the test lets one through.
      failReads: true,
      check: async () => {
        const card = page.getByRole('region', { name: 'Notifications', exact: true })
        await expect(card.getByText('Conveyor could not read your notification settings. Try again.')).toBeVisible()
        await expect(field(page, 'Approvals')).toHaveCount(0)
        await expect(saveButton(page)).toHaveCount(0)
        state.failReads = false
        await card.getByRole('button', { name: 'Try again' }).click()
        await expect(field(page, 'Approvals')).toHaveValue('immediate')
      },
    },
  ]
  const state = await serveNotifications(page, projection())
  for (const item of cases) {
    await test.step(item.name, async () => {
      state.current = item.json
      state.failReads = item.failReads ?? false
      await page.goto('/w/demo/settings')
      await expect(page.getByRole('region', { name: 'Notifications', exact: true })).toBeVisible()
      await item.check()
    })
  }
  expect(state.sent).toHaveLength(0)
})

test('saves the whole set with the read version and keeps the draft through refused saves', async ({ page }) => {
  const state = await serveNotifications(page, projection())
  await page.goto('/w/demo/settings')
  await expect(field(page, 'Approvals')).toHaveValue('immediate')

  await field(page, 'Approvals').selectOption('digest')
  await field(page, 'Completions').selectOption('immediate')
  await field(page, 'Frequency').selectOption('hourly')
  await expect(field(page, 'Hour')).toHaveCount(0)
  await field(page, 'Default').selectOption('assigned_to_me')
  await field(page, 'Alpha').selectOption('all')
  await field(page, 'Beta').selectOption('assigned_to_me')

  // 422: the notice comes from the status, and Save waits for an edit.
  state.puts.push({
    status: 422,
    json: { error: 'validation_failed', fields: [{ field: 'body', message: 'server text' }] },
  })
  await saveButton(page).click()
  const invalid = page.getByText('Conveyor did not save your notification settings. Check your choices and try again.')
  await expect(invalid).toBeVisible()
  await expect(page.getByText('server text')).toHaveCount(0)
  await expect(saveButton(page)).toBeDisabled()
  await field(page, 'Feedback').selectOption('immediate')
  await expect(invalid).toHaveCount(0)
  await expect(saveButton(page)).toBeEnabled()

  // Another failure keeps the draft and allows a deliberate retry.
  state.puts.push({ status: 500, json: { error: 'internal' } })
  await saveButton(page).click()
  await expect(
    page.getByText('Conveyor could not save your notification settings. Your changes are still here. Try again.'),
  ).toBeVisible()
  await expect(field(page, 'Approvals')).toHaveValue('digest')
  await expect(saveButton(page)).toBeEnabled()

  // 428: the draft stays, and Save waits for a fresh read. A same-version
  // read with a renamed workspace satisfies it and keeps every edit.
  state.puts.push({ status: 428, json: { error: 'if_match_required', message: 'server text' } })
  await saveButton(page).click()
  await expect(
    page.getByText('Conveyor needs the current version of your notification settings. Read them again, then save.'),
  ).toBeVisible()
  await expect(page.getByText('server text')).toHaveCount(0)
  await expect(saveButton(page)).toBeDisabled()
  state.current = projection({
    workspaces: [
      { id: 'alpha', name: 'Alpha', role: 'operator', effective_categories: roleDefaults },
      { id: 'beta', name: 'Beta team', role: 'viewer', effective_categories: allOff },
    ],
  })
  await page.getByRole('button', { name: 'Read settings again' }).click()
  await expect(field(page, 'Beta team')).toHaveValue('assigned_to_me')
  await expect(field(page, 'Approvals')).toHaveValue('digest')
  await expect(saveButton(page)).toBeEnabled()

  // The save in flight disables the form until its answer arrives.
  const held = gate()
  const savedOnce = savedProjection(1, {
    categories: { ...roleDefaults, approvals: 'digest', feedback: 'immediate', completions: 'immediate' },
    default_task_scope: 'assigned_to_me',
    digest: { cadence: 'hourly', utc_hour: 9 },
    workspace_task_scopes: { alpha: 'all', beta: 'assigned_to_me' },
  })
  state.puts.push({ status: 200, json: savedOnce, wait: held.opened })
  await saveButton(page).click()
  await expect(page.getByRole('button', { name: 'Saving…' })).toBeDisabled()
  await expect(field(page, 'Approvals')).toBeDisabled()
  // Every save so far sent the version that the person read.
  expect(state.sent.map((request) => request.headers()['if-match'])).toEqual(['"0"', '"0"', '"0"', '"0"'])
  const sent = state.sent[3]
  expect(sent.headers()['x-conveyor-csrf']).toBe('1')
  expect(sent.headers().authorization).toBeUndefined()
  expect(sent.postDataJSON()).toEqual({
    categories: {
      approvals: 'digest',
      failures: 'immediate',
      proposals: 'digest',
      feedback: 'immediate',
      completions: 'immediate',
    },
    default_task_scope: 'assigned_to_me',
    // An hourly digest still sends the stored hour.
    digest: { cadence: 'hourly', utc_hour: 9 },
    workspace_task_scopes: { alpha: 'all', beta: 'assigned_to_me' },
  })
  held.open()
  await expect(page.getByText('Your notification settings are saved.')).toBeVisible()
  await expect(page.getByText('Not saved yet')).toHaveCount(0)
  await expect(page.getByRole('region', { name: 'Defaults until you save' })).toHaveCount(0)
  await expect(field(page, 'Approvals')).toBeEnabled()

  // "Use default" leaves the key out. With no override left the map is an
  // empty object, sent with the version that the save returned.
  state.puts.push({ status: 200, json: savedProjection(2, { workspace_task_scopes: {} }) })
  await field(page, 'Alpha').selectOption('')
  await field(page, 'Beta').selectOption('')
  await saveButton(page).click()
  await expect(page.getByText('Your notification settings are saved.')).toBeVisible()
  expect(state.sent).toHaveLength(5)
  expect(state.sent[4].headers()['if-match']).toBe('"1"')
  expect(state.sent[4].postDataJSON()).toMatchObject({
    digest: { cadence: 'hourly', utc_hour: 9 },
    workspace_task_scopes: {},
  })
})

test('keeps edits through a version conflict and saves the reviewed merge on purpose', async ({ page }) => {
  const read = savedProjection(3)
  const state = await serveNotifications(page, read)
  await page.goto('/w/demo/settings')
  await expect(field(page, 'Approvals')).toHaveValue('immediate')

  await field(page, 'Approvals').selectOption('digest')
  await field(page, 'Failures').selectOption('off')
  await field(page, 'Beta').selectOption('assigned_to_me')

  // Elsewhere: failures changed too, proposals and the hour changed, and
  // the person lost Beta.
  const newer = savedProjection(4, {
    categories: { ...roleDefaults, failures: 'digest', proposals: 'off' },
    digest: { cadence: 'daily', utc_hour: 17 },
    workspaces: [{ id: 'alpha', name: 'Alpha', role: 'operator', effective_categories: roleDefaults }],
  })
  // The first read after the refusal fails, retry included. The next one
  // waits on a gate.
  const held = gate()
  state.puts.push({ status: 412, json: { error: 'version_conflict', message: 'server text' } })
  state.gets.push({ status: 500 }, { status: 500 }, { status: 200, json: newer, wait: held.opened })
  const readsBefore = state.getCount
  await saveButton(page).click()
  await expect(
    page.getByText('Your notification settings changed elsewhere. Review your changes, then save again.'),
  ).toBeVisible()
  await expect(
    page.getByText('Conveyor could not read your current settings. Your changes are still here.'),
  ).toBeVisible()
  expect(state.getCount - readsBefore).toBe(2)
  await expect(field(page, 'Approvals')).toHaveValue('digest')
  await expect(saveButton(page)).toBeDisabled()

  await page.getByRole('button', { name: 'Read settings again' }).click()
  await expect(page.getByText('Loading your current settings…')).toBeVisible()
  await expect(saveButton(page)).toBeDisabled()
  held.open()

  const changes = page.getByRole('list', { name: 'Your changes' })
  await expect(changes.getByRole('listitem')).toHaveText([
    'ApprovalsCurrent setting: Immediate. Your change: Digest.',
    'FailuresChanged in both placesCurrent setting: Digest. Your change: Off.',
  ])
  // The form holds the new values from elsewhere with the person's edits.
  await expect(field(page, 'Proposals')).toHaveValue('off')
  await expect(field(page, 'Hour')).toHaveValue('17')
  await expect(field(page, 'Failures')).toHaveValue('off')
  await expect(page.getByText('You can no longer view Beta.')).toBeVisible()
  await expect(saveButton(page)).toBeDisabled()
  await page.getByRole('button', { name: 'Remove unavailable edits' }).click()
  await expect(saveButton(page)).toHaveText('Save reviewed changes')
  await expect(saveButton(page)).toBeEnabled()
  // Nothing retried the refused save.
  expect(state.sent).toHaveLength(1)

  state.puts.push({ status: 200, json: savedProjection(5) })
  await saveButton(page).click()
  await expect(page.getByText('Your notification settings are saved.')).toBeVisible()
  expect(state.sent).toHaveLength(2)
  expect(state.sent[1].headers()['if-match']).toBe('"4"')
  expect(state.sent[1].postDataJSON()).toEqual({
    categories: { approvals: 'digest', failures: 'off', proposals: 'off', feedback: 'digest', completions: 'off' },
    default_task_scope: 'all',
    digest: { cadence: 'daily', utc_hour: 17 },
    workspace_task_scopes: {},
  })
  await expect(page.getByRole('list', { name: 'Your changes' })).toHaveCount(0)
})

// The visual check of the changed Settings screen at 375 px and a desktop
// width (AGENTS.md, UI changes). It runs only when CONVEYOR_VISUAL_CHECK_DIR
// names a directory outside the checkout, so CI skips it and no screenshot
// reaches the repository.
test('visual check: Notifications card at 375 and 1280 px', async ({ page }) => {
  const outputDir = process.env.CONVEYOR_VISUAL_CHECK_DIR
  test.skip(!outputDir, 'set CONVEYOR_VISUAL_CHECK_DIR to capture the visual check')
  await serveNotifications(
    page,
    projection({
      mail_configured: false,
      workspaces: [
        { id: 'alpha', name: 'Alpha', role: 'operator', effective_categories: roleDefaults },
        {
          id: 'research',
          name: 'Research and platform engineering workspace',
          role: 'viewer',
          effective_categories: allOff,
        },
      ],
    }),
  )
  mkdirSync(outputDir as string, { recursive: true })
  for (const width of [375, 1280]) {
    await page.setViewportSize({ width, height: 3200 })
    await page.goto('/w/demo/settings')
    const card = page.getByRole('region', { name: 'Notifications', exact: true })
    await expect(card.getByText('Conveyor does not send email on this server.', { exact: false })).toBeVisible()
    await card.scrollIntoViewIfNeeded()
    await card.screenshot({ path: join(outputDir as string, `notifications-${width}.png`) })
  }
})
