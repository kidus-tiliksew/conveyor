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
  forum: 'digest',
}
const allOff = {
  approvals: 'off',
  failures: 'off',
  proposals: 'off',
  feedback: 'off',
  completions: 'off',
  forum: 'off',
}
// A viewer's defaults: only Forum is on, as a digest (component-operator-notifications invariant 4).
const viewerDefaults = { ...allOff, forum: 'digest' }

function projection(overrides: Projection = {}): Projection {
  return {
    version: 0,
    saved: false,
    mail_configured: true,
    categories: roleDefaults,
    default_task_scope: 'subscribed',
    digest: { cadence: 'daily', utc_hour: 9 },
    workspace_task_scopes: {},
    workspaces: [
      { id: 'alpha', name: 'Alpha', role: 'operator', effective_categories: roleDefaults },
      { id: 'beta', name: 'Beta', role: 'viewer', effective_categories: viewerDefaults },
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
    served: 0,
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
      // A request that the page aborted cannot be fulfilled any more.
      await route
        .fulfill(reply ? { status: reply.status, json: reply.json } : { json: state.current })
        .catch(() => undefined)
      state.served++
      return
    }
    state.sent.push(request)
    const reply = state.puts.shift() ?? { status: 500, json: { error: 'unexpected' } }
    await reply.wait
    return route.fulfill({ status: reply.status, json: reply.json }).catch(() => undefined)
  })
  return state
}

const field = (page: Page, label: string) => page.getByLabel(label, { exact: true })
const saveButton = (page: Page) => page.getByRole('button', { name: /^Save (notification settings|reviewed changes)$/ })

/**
 * A background read: the read is stale after the dashboard's 5 s stale time,
 * and a visible-tab event refetches it. The fake clock moves time, so no
 * test sleeps.
 */
async function backgroundRead(page: Page) {
  await page.clock.fastForward(6000)
  await page.evaluate(() => window.dispatchEvent(new Event('visibilitychange')))
}

/**
 * Counts the card's save-settled events in the page: the card sends one after
 * each save's success or refusal handler has finished. Call it once after the
 * first page load. The count lasts through in-page navigation.
 */
async function watchSaveSettled(page: Page) {
  await page.evaluate(() => {
    const counted = window as unknown as { saveSettled: number }
    counted.saveSettled = 0
    window.addEventListener('conveyor:notification-save-settled', () => {
      counted.saveSettled++
    })
  })
}

const settledMarks = (page: Page) => page.evaluate(() => (window as unknown as { saveSettled: number }).saveSettled)

const primaryLink = (page: Page, name: string) =>
  page.getByRole('navigation', { name: 'Primary' }).getByRole('link', { name, exact: true })

const readErrorText =
  'Conveyor could not read your notification settings. The form shows the last settings that Conveyor read.'

/** Signs out from the shell and signs in again with a password in the same page, then opens Settings. */
async function switchAccount(page: Page) {
  await page.getByRole('button', { name: 'Sign out' }).click()
  const signIn = page.getByRole('form', { name: 'Password sign-in' })
  await signIn.getByLabel('Email address').fill('next@example.test')
  await signIn.getByLabel('Password').fill('a synthetic password')
  await signIn.getByRole('button', { name: 'Sign in' }).click()
  await primaryLink(page, 'Settings').click()
}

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
          'Alpha' +
            'Approvals: Immediate, Failures: Immediate, Proposals: Digest, Feedback: Digest, Completions: Off, Forum: Digest',
        )
        await expect(defaults).toContainText(
          'Beta' + 'Approvals: Off, Failures: Off, Proposals: Off, Feedback: Off, Completions: Off, Forum: Digest',
        )
        await expect(field(page, 'Approvals')).toHaveValue('immediate')
        await expect(field(page, 'Completions')).toHaveValue('off')
        // Forum is the sixth category and the last row, with its own hint.
        const categories = page.getByRole('group', { name: 'Categories' }).getByRole('combobox')
        await expect(categories).toHaveCount(6)
        await expect(categories.last()).toHaveAccessibleName('Forum')
        await expect(field(page, 'Forum')).toHaveValue('digest')
        await expect(page.getByText('Replies to threads you follow and direct mentions.')).toBeVisible()
        await expect(
          page.getByText(
            'Task scope applies to approvals, failures, and completions. It does not apply to proposals, feedback, or Forum.',
          ),
        ).toBeVisible()
        await expect(field(page, 'Frequency')).toHaveValue('daily')
        await expect(field(page, 'Hour')).toHaveValue('9')
        await expect(field(page, 'Default')).toHaveValue('subscribed')
        await expect(field(page, 'Default').locator('option')).toHaveText(['All tasks', 'Subscribed tasks'])
        await expect(page.getByText('Subscribed tasks sends updates only for tasks you subscribe to.')).toBeVisible()
        await expect(
          page.getByText('All tasks sends updates for every task in the workspace unless you unsubscribe from it.'),
        ).toBeVisible()
        await expect(field(page, 'Alpha')).toHaveValue('')
        await expect(page.getByText('Conveyor does not send email on this server.')).toHaveCount(0)
        await expect(saveButton(page)).toBeDisabled()
      },
    },
    {
      name: 'saved',
      json: savedProjection(3, {
        categories: { ...roleDefaults, completions: 'digest', forum: 'off' },
        default_task_scope: 'all',
        digest: { cadence: 'hourly', utc_hour: 14 },
        workspace_task_scopes: { beta: 'subscribed' },
        workspaces: [
          { id: 'alpha', name: 'Alpha', role: 'operator', effective_categories: roleDefaults },
          { id: 'beta', name: 'Beta', role: 'viewer', effective_categories: allOff },
          // A workspace ID that names an inherited object property.
          { id: 'constructor', name: 'Constructor', role: 'viewer', effective_categories: allOff },
        ],
      }),
      check: async () => {
        await expect(page.getByText('Not saved yet')).toHaveCount(0)
        await expect(page.getByRole('region', { name: 'Defaults until you save' })).toHaveCount(0)
        await expect(field(page, 'Completions')).toHaveValue('digest')
        await expect(field(page, 'Forum')).toHaveValue('off')
        await expect(field(page, 'Frequency')).toHaveValue('hourly')
        await expect(field(page, 'Hour')).toHaveCount(0)
        await expect(field(page, 'Default')).toHaveValue('all')
        await expect(field(page, 'Alpha')).toHaveValue('')
        await expect(field(page, 'Beta')).toHaveValue('subscribed')
        // No override for "constructor" reads as Use default, so an edit
        // back to it is no edit.
        await expect(field(page, 'Constructor')).toHaveValue('')
        await field(page, 'Constructor').selectOption('all')
        await expect(page.getByRole('button', { name: 'Discard changes' })).toBeVisible()
        await field(page, 'Constructor').selectOption('')
        await expect(page.getByRole('button', { name: 'Discard changes' })).toHaveCount(0)
      },
    },
    {
      name: 'mail not configured',
      json: savedProjection(2, { mail_configured: false }),
      check: async () => {
        await expect(
          page.getByText('Conveyor does not send email on this server. You can still save your notification settings.'),
        ).toBeVisible()
        // The notice disables nothing, Forum included.
        await field(page, 'Forum').selectOption('immediate')
        await expect(saveButton(page)).toBeEnabled()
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
  await watchSaveSettled(page)
  await expect(field(page, 'Approvals')).toHaveValue('immediate')

  await field(page, 'Approvals').selectOption('digest')
  await field(page, 'Completions').selectOption('immediate')
  await field(page, 'Forum').selectOption('off')
  await field(page, 'Frequency').selectOption('hourly')
  await expect(field(page, 'Hour')).toHaveCount(0)
  await field(page, 'Default').selectOption('all')
  await field(page, 'Alpha').selectOption('all')
  await field(page, 'Beta').selectOption('subscribed')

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
  await expect(field(page, 'Beta team')).toHaveValue('subscribed')
  await expect(field(page, 'Approvals')).toHaveValue('digest')
  await expect(saveButton(page)).toBeEnabled()

  // The save in flight disables the form until its answer arrives.
  const held = gate()
  const savedOnce = savedProjection(1, {
    categories: { ...roleDefaults, approvals: 'digest', feedback: 'immediate', completions: 'immediate', forum: 'off' },
    default_task_scope: 'all',
    digest: { cadence: 'hourly', utc_hour: 9 },
    workspace_task_scopes: { alpha: 'all', beta: 'subscribed' },
  })
  state.puts.push({ status: 200, json: savedOnce, wait: held.opened })
  await saveButton(page).click()
  await expect(page.getByRole('button', { name: 'Saving…' })).toBeDisabled()
  await expect(field(page, 'Approvals')).toBeDisabled()
  // The mock records the PUT while its answer is held. Every save so far
  // sent the version that the person read.
  await expect.poll(() => state.sent.length).toBe(4)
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
      forum: 'off',
    },
    default_task_scope: 'all',
    // An hourly digest still sends the stored hour.
    digest: { cadence: 'hourly', utc_hour: 9 },
    workspace_task_scopes: { alpha: 'all', beta: 'subscribed' },
  })
  // Leaving Settings and returning while the save runs keeps it the only
  // save: the new card waits for it.
  await primaryLink(page, 'Inbox').click()
  await expect(field(page, 'Approvals')).toHaveCount(0)
  await primaryLink(page, 'Settings').click()
  await expect(page.getByRole('button', { name: 'Saving…' })).toBeDisabled()
  await expect(field(page, 'Approvals')).toBeDisabled()
  held.open()
  await expect(field(page, 'Approvals')).toBeEnabled()
  await expect(field(page, 'Approvals')).toHaveValue('digest')
  await expect(page.getByText('Not saved yet')).toHaveCount(0)
  await expect(page.getByRole('region', { name: 'Defaults until you save' })).toHaveCount(0)
  await expect(saveButton(page)).toBeDisabled()

  // "Use default" leaves the key out. With no override left the map is an
  // empty object, sent with the version that the save returned. A 428 on
  // this save needs a fresh read: an older answer keeps the lock, and an
  // answer at the current version lifts it.
  state.puts.push({ status: 428, json: { error: 'if_match_required', message: 'server text' } })
  await field(page, 'Alpha').selectOption('')
  await field(page, 'Beta').selectOption('')
  await saveButton(page).click()
  const missingVersion = page.getByText(
    'Conveyor needs the current version of your notification settings. Read them again, then save.',
  )
  await expect(missingVersion).toBeVisible()
  const heldOlder = gate()
  state.gets.push({ status: 200, json: projection(), wait: heldOlder.opened })
  await page.getByRole('button', { name: 'Read settings again' }).click()
  await expect(page.getByRole('button', { name: 'Read settings again' })).toBeDisabled()
  heldOlder.open()
  await expect(page.getByRole('button', { name: 'Read settings again' })).toBeEnabled()
  await expect(missingVersion).toBeVisible()
  await expect(saveButton(page)).toBeDisabled()
  await expect(page.getByText('Not saved yet')).toHaveCount(0)
  await expect(field(page, 'Approvals')).toHaveValue('digest')
  state.gets.push({ status: 200, json: savedOnce })
  await page.getByRole('button', { name: 'Read settings again' }).click()
  await expect(missingVersion).toHaveCount(0)
  await expect(saveButton(page)).toBeEnabled()
  state.puts.push({ status: 200, json: savedProjection(2, { workspace_task_scopes: {} }) })
  await saveButton(page).click()
  await expect(page.getByText('Your notification settings are saved.')).toBeVisible()
  expect(state.sent).toHaveLength(6)
  expect(state.sent[5].headers()['if-match']).toBe('"1"')
  expect(state.sent[5].postDataJSON()).toMatchObject({
    digest: { cadence: 'hourly', utc_hour: 9 },
    workspace_task_scopes: {},
  })

  // Discard after a 428 clears the refusal with the draft, so a new edit can
  // save without a read.
  const readsBefore = state.getCount
  state.puts.push({ status: 428, json: { error: 'if_match_required', message: 'server text' } })
  await field(page, 'Completions').selectOption('digest')
  await saveButton(page).click()
  await expect(missingVersion).toBeVisible()
  await page.getByRole('button', { name: 'Discard changes' }).click()
  await expect(missingVersion).toHaveCount(0)
  await expect(page.getByRole('button', { name: 'Read settings again' })).toHaveCount(0)
  await expect(field(page, 'Completions')).toHaveValue('off')
  await field(page, 'Completions').selectOption('digest')
  await expect(saveButton(page)).toBeEnabled()
  expect(state.getCount).toBe(readsBefore)

  // A failed read after a 428 is a read error, not a save refusal. Discard
  // changes clears the refusal and the draft, but the read error, its
  // control, and the Save lock stay until a usable read.
  state.puts.push({ status: 428, json: { error: 'if_match_required', message: 'server text' } })
  await saveButton(page).click()
  await expect(missingVersion).toBeVisible()
  state.gets.push({ status: 500 })
  await page.getByRole('button', { name: 'Read settings again' }).click()
  await expect(page.getByText(readErrorText)).toBeVisible()
  await page.getByRole('button', { name: 'Discard changes' }).click()
  await expect(missingVersion).toHaveCount(0)
  await expect(page.getByText(readErrorText)).toBeVisible()
  await field(page, 'Completions').selectOption('digest')
  await expect(saveButton(page)).toBeDisabled()
  state.gets.push({ status: 200, json: savedProjection(2, { workspace_task_scopes: {} }) })
  await page.getByRole('button', { name: 'Read settings again' }).click()
  await expect(page.getByText(readErrorText)).toHaveCount(0)
  await expect(saveButton(page)).toBeEnabled()
  await page.getByRole('button', { name: 'Discard changes' }).click()

  // A reply that started under one sign-in never enters the cache of the
  // next one. A held direct GET from account A, and then a held save from
  // account B, answer version 9 only after the next account signed in. The
  // next account's read at its own version still lifts a 428, so version 9
  // never reached its cache.
  const accountA = savedProjection(9, { categories: { ...roleDefaults, completions: 'immediate' } })
  const accountB = savedProjection(1, { categories: { ...roleDefaults, completions: 'digest' } })
  state.puts.push({ status: 428, json: { error: 'if_match_required', message: 'server text' } })
  await field(page, 'Completions').selectOption('immediate')
  await saveButton(page).click()
  await expect(missingVersion).toBeVisible()
  // Account A also has an unresolved read error. It ends with A's session.
  state.gets.push({ status: 500 })
  await page.getByRole('button', { name: 'Read settings again' }).click()
  await expect(page.getByText(readErrorText)).toBeVisible()
  const heldRead = gate()
  state.gets.push({ status: 200, json: accountA, wait: heldRead.opened })
  await page.getByRole('button', { name: 'Read settings again' }).click()
  state.current = accountB
  await switchAccount(page)
  await expect(field(page, 'Completions')).toHaveValue('digest')
  await expect(page.getByText(readErrorText)).toHaveCount(0)
  heldRead.open()
  const heldSave = gate()
  state.puts.push({ status: 200, json: accountA, wait: heldSave.opened })
  await field(page, 'Feedback').selectOption('off')
  await saveButton(page).click()
  await expect(page.getByRole('button', { name: 'Saving…' })).toBeDisabled()
  const accountC = savedProjection(3, { categories: { ...roleDefaults, completions: 'off', proposals: 'off' } })
  state.current = accountC
  await switchAccount(page)
  await expect(field(page, 'Proposals')).toHaveValue('off')
  await expect.poll(() => state.sent.at(-1)?.headers()['if-match']).toBe('"1"')
  // A completion barrier for B's save: the card marks each save after its
  // success or refusal handler has finished, so C is checked only after B's
  // handler ran.
  const settledBefore = await settledMarks(page)
  heldSave.open()
  await expect.poll(() => settledMarks(page)).toBe(settledBefore + 1)
  await expect(page.getByText('Your notification settings are saved.')).toHaveCount(0)
  await expect(field(page, 'Completions')).toHaveValue('off')
  state.puts.push({ status: 428, json: { error: 'if_match_required', message: 'server text' } })
  await field(page, 'Feedback').selectOption('off')
  await saveButton(page).click()
  await expect(missingVersion).toBeVisible()
  expect(state.sent.at(-1)?.headers()['if-match']).toBe('"3"')
  await page.getByRole('button', { name: 'Read settings again' }).click()
  await expect(missingVersion).toHaveCount(0)
  await expect(saveButton(page)).toBeEnabled()
  await expect(field(page, 'Proposals')).toHaveValue('off')
})

test('keeps edits through a version conflict and saves the reviewed merge on purpose', async ({ page }) => {
  await page.clock.install()
  const state = await serveNotifications(page, savedProjection(3))
  await page.goto('/w/demo/settings')
  await watchSaveSettled(page)
  await expect(field(page, 'Approvals')).toHaveValue('immediate')

  await field(page, 'Approvals').selectOption('digest')
  await field(page, 'Failures').selectOption('off')
  await field(page, 'Beta').selectOption('subscribed')

  // A save on version 3 waits while a background read publishes version 4.
  const heldSave = gate()
  state.puts.push({ status: 412, json: { error: 'version_conflict', message: 'server text' }, wait: heldSave.opened })
  await saveButton(page).click()
  await expect(page.getByRole('button', { name: 'Saving…' })).toBeDisabled()
  await expect.poll(() => state.sent.length).toBe(1)
  expect(state.sent[0].headers()['if-match']).toBe('"3"')
  state.current = savedProjection(4, { categories: { ...roleDefaults, proposals: 'off' } })
  await backgroundRead(page)
  await expect(field(page, 'Proposals')).toHaveValue('off')

  // The 412 starts one fresh read, which fails. The next read answers the
  // older version 2. Neither unlocks Save, though S is past the refused
  // version, and the older answer does not replace S.
  const heldStale = gate()
  state.gets.push({ status: 500 }, { status: 200, json: savedProjection(2), wait: heldStale.opened })
  const readsBefore = state.getCount
  heldSave.open()
  await expect(
    page.getByText('Your notification settings changed elsewhere. Review your changes, then save again.'),
  ).toBeVisible()
  await expect(
    page.getByText('Conveyor could not read your current settings. Your changes are still here.'),
  ).toBeVisible()
  expect(state.getCount - readsBefore).toBe(1)
  await expect(field(page, 'Approvals')).toHaveValue('digest')
  await expect(saveButton(page)).toBeDisabled()
  await page.getByRole('button', { name: 'Read settings again' }).click()
  await expect(page.getByText('Loading your current settings…')).toBeVisible()
  await expect(saveButton(page)).toBeDisabled()
  heldStale.open()
  await expect(
    page.getByText(
      'Conveyor did not get settings newer than the refused save. Read your settings again before you save.',
    ),
  ).toBeVisible()
  await expect(saveButton(page)).toBeDisabled()
  await expect(field(page, 'Proposals')).toHaveValue('off')
  await expect(field(page, 'Hour')).toHaveValue('9')

  // Elsewhere: failures changed too, the hour changed, and the person lost
  // Beta. A read past the refused version opens the review.
  const heldNewer = gate()
  state.gets.push({
    status: 200,
    json: savedProjection(5, {
      categories: { ...roleDefaults, failures: 'digest', proposals: 'off' },
      digest: { cadence: 'daily', utc_hour: 17 },
      workspaces: [{ id: 'alpha', name: 'Alpha', role: 'operator', effective_categories: roleDefaults }],
    }),
    wait: heldNewer.opened,
  })
  await page.getByRole('button', { name: 'Read settings again' }).click()
  await expect(page.getByText('Loading your current settings…')).toBeVisible()
  await expect(saveButton(page)).toBeDisabled()
  heldNewer.open()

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

  const saved = savedProjection(6, {
    categories: { ...roleDefaults, approvals: 'digest', failures: 'off', proposals: 'off' },
    digest: { cadence: 'daily', utc_hour: 17 },
    workspaces: [{ id: 'alpha', name: 'Alpha', role: 'operator', effective_categories: roleDefaults }],
  })
  state.puts.push({ status: 200, json: saved })
  await saveButton(page).click()
  await expect(page.getByText('Your notification settings are saved.')).toBeVisible()
  expect(state.sent).toHaveLength(2)
  expect(state.sent[1].headers()['if-match']).toBe('"5"')
  expect(state.sent[1].postDataJSON()).toEqual({
    categories: {
      approvals: 'digest',
      failures: 'off',
      proposals: 'off',
      feedback: 'digest',
      completions: 'off',
      forum: 'digest',
    },
    default_task_scope: 'subscribed',
    digest: { cadence: 'daily', utc_hour: 17 },
    workspace_task_scopes: {},
  })
  await expect(page.getByRole('list', { name: 'Your changes' })).toHaveCount(0)

  // A late read answers the older version 2. The query cache keeps version
  // 6, so the card shows it after it leaves Settings and mounts again, while
  // its own read of version 2 waits and after that read answers.
  // First a background read fails, so a read error locks Save. The late
  // read's older answer ends as a query success but is not a usable read, so
  // the error and the lock stay.
  state.failReads = true
  await backgroundRead(page)
  await expect(page.getByText(readErrorText)).toBeVisible()
  state.failReads = false
  await field(page, 'Completions').selectOption('digest')
  await expect(saveButton(page)).toBeDisabled()
  state.current = savedProjection(2)
  const servedBeforeLate = state.served
  await backgroundRead(page)
  await expect.poll(() => state.served).toBeGreaterThan(servedBeforeLate)
  await expect(field(page, 'Hour')).toHaveValue('17')
  await expect(page.getByText(readErrorText)).toBeVisible()
  await expect(saveButton(page)).toBeDisabled()
  // The person stays away longer than the five-minute retention of an unused
  // query entry, in the same sign-in session.
  await primaryLink(page, 'Inbox').click()
  await expect(field(page, 'Hour')).toHaveCount(0)
  await page.clock.fastForward(5 * 60_000 + 6000)
  const heldRemount = gate()
  state.gets.push({ status: 200, json: savedProjection(2), wait: heldRemount.opened })
  const readsBeforeRemount = state.getCount
  await primaryLink(page, 'Settings').click()
  await expect.poll(() => state.getCount).toBeGreaterThan(readsBeforeRemount)
  await expect(field(page, 'Hour')).toHaveValue('17')
  await expect(field(page, 'Approvals')).toHaveValue('digest')
  const servedBefore = state.served
  heldRemount.open()
  await expect.poll(() => state.served).toBeGreaterThan(servedBefore)
  await expect(field(page, 'Hour')).toHaveValue('17')
  await expect(field(page, 'Approvals')).toHaveValue('digest')
  await expect(saveButton(page)).toBeDisabled()
  // The read error, its control, and the Save lock came back with the card,
  // because no read since the failure was usable. A new edit cannot save
  // until a usable read lifts the lock.
  await expect(page.getByText(readErrorText)).toBeVisible()
  await field(page, 'Feedback').selectOption('off')
  await expect(saveButton(page)).toBeDisabled()
  expect(state.sent).toHaveLength(2)
  // Two answers at version 6 finish out of start order, in one clock tick.
  // The read is made stale first, then the clock stands still. The held
  // direct read starts first and answers without Beta. A background read
  // that starts later publishes Beta and its override at the same clock
  // value. The later publication's facts win by order, not by time, so
  // Beta's override is not lost.
  await page.clock.fastForward(6000)
  const frozenAt = await page.evaluate(() => Date.now())
  await page.clock.setFixedTime(frozenAt)
  const heldDirect = gate()
  state.gets.push({ status: 200, json: saved, wait: heldDirect.opened })
  await page.getByRole('button', { name: 'Read settings again' }).click()
  await expect(page.getByRole('button', { name: 'Read settings again' })).toBeDisabled()
  state.current = {
    ...saved,
    workspaces: [
      { id: 'alpha', name: 'Alpha', role: 'operator', effective_categories: roleDefaults },
      { id: 'beta', name: 'Beta', role: 'viewer', effective_categories: allOff },
    ],
    workspace_task_scopes: { beta: 'subscribed' },
  }
  const servedBeforeFocus = state.served
  await page.evaluate(() => window.dispatchEvent(new Event('visibilitychange')))
  await expect.poll(() => state.served).toBeGreaterThan(servedBeforeFocus)
  await expect(field(page, 'Beta')).toHaveValue('subscribed')
  expect(await page.evaluate(() => Date.now())).toBe(frozenAt)
  // The direct read is a required reload, so Save waits for it.
  await expect(saveButton(page)).toBeDisabled()
  heldDirect.open()
  // Save becomes enabled only when the direct read has finished.
  await expect(saveButton(page)).toBeEnabled()
  await expect(page.getByText(readErrorText)).toHaveCount(0)
  await expect(field(page, 'Beta')).toHaveValue('subscribed')
  await page.clock.setSystemTime(frozenAt + 1000)
  state.current = savedProjection(2)

  // A 412 whose fresh read fails, then Discard changes: the conflict and the
  // draft go, and the read error, its control, and the Save lock stay until
  // a usable read.
  state.puts.push({ status: 412, json: { error: 'version_conflict', message: 'server text' } })
  state.gets.push({ status: 500 })
  await field(page, 'Feedback').selectOption('off')
  await saveButton(page).click()
  await expect(
    page.getByText('Conveyor could not read your current settings. Your changes are still here.'),
  ).toBeVisible()
  // The save kept Beta's override from the later publication.
  expect(state.sent).toHaveLength(3)
  expect(state.sent[2].postDataJSON().workspace_task_scopes).toEqual({ beta: 'subscribed' })
  await page.getByRole('button', { name: 'Discard changes' }).click()
  await expect(page.getByRole('region', { name: 'Review your changes' })).toHaveCount(0)
  await expect(page.getByText(readErrorText)).toBeVisible()
  // The failed direct read also survives leaving Settings and returning.
  // The return's own read answers the older version 2, which is not usable.
  await primaryLink(page, 'Inbox').click()
  await expect(field(page, 'Hour')).toHaveCount(0)
  await page.clock.fastForward(5 * 60_000 + 6000)
  const servedBeforeReturn = state.served
  await primaryLink(page, 'Settings').click()
  await expect.poll(() => state.served).toBeGreaterThan(servedBeforeReturn)
  await expect(page.getByText(readErrorText)).toBeVisible()
  await field(page, 'Feedback').selectOption('off')
  await expect(saveButton(page)).toBeDisabled()
  state.gets.push({ status: 200, json: { ...saved, version: 7 } })
  await page.getByRole('button', { name: 'Read settings again' }).click()
  await expect(page.getByText(readErrorText)).toHaveCount(0)
  await expect(saveButton(page)).toBeEnabled()

  // A save refused after the person left Settings and came back: the
  // returned card takes back the draft, shows the conflict, reads the
  // current set, and saves the reviewed merge only on purpose.
  const heldRefusal = gate()
  state.puts.push({
    status: 412,
    json: { error: 'version_conflict', message: 'server text' },
    wait: heldRefusal.opened,
  })
  await saveButton(page).click()
  await expect(page.getByRole('button', { name: 'Saving…' })).toBeDisabled()
  await expect.poll(() => state.sent.length).toBe(4)
  expect(state.sent[3].headers()['if-match']).toBe('"7"')
  const elsewhere = {
    ...saved,
    version: 8,
    categories: { ...roleDefaults, approvals: 'digest', failures: 'off', proposals: 'off', completions: 'digest' },
  }
  state.current = elsewhere
  await primaryLink(page, 'Inbox').click()
  await expect(field(page, 'Hour')).toHaveCount(0)
  await primaryLink(page, 'Settings').click()
  await expect(page.getByRole('button', { name: 'Saving…' })).toBeDisabled()
  heldRefusal.open()
  await expect(
    page.getByText('Your notification settings changed elsewhere. Review your changes, then save again.'),
  ).toBeVisible()
  await expect(field(page, 'Feedback')).toHaveValue('off')
  await expect(field(page, 'Completions')).toHaveValue('digest')
  await expect(saveButton(page)).toHaveText('Save reviewed changes')
  await expect(saveButton(page)).toBeEnabled()
  const savedAgain = { ...elsewhere, version: 9, categories: { ...elsewhere.categories, feedback: 'off' } }
  state.puts.push({ status: 200, json: savedAgain })
  await saveButton(page).click()
  await expect(page.getByText('Your notification settings are saved.')).toBeVisible()
  expect(state.sent).toHaveLength(5)
  expect(state.sent[4].headers()['if-match']).toBe('"8"')
  expect(state.sent[4].postDataJSON().categories).toEqual({
    approvals: 'digest',
    failures: 'off',
    proposals: 'off',
    feedback: 'off',
    completions: 'digest',
    forum: 'digest',
  })

  // After a 422, removing the unavailable edit is an edit, so it ends the
  // 422 lock and the remaining change can save.
  state.current = {
    ...savedAgain,
    workspaces: [
      { id: 'alpha', name: 'Alpha', role: 'operator', effective_categories: roleDefaults },
      { id: 'beta', name: 'Beta', role: 'viewer', effective_categories: allOff },
    ],
  }
  await backgroundRead(page)
  await expect(field(page, 'Beta')).toHaveValue('')
  await field(page, 'Beta').selectOption('subscribed')
  await field(page, 'Completions').selectOption('off')
  state.puts.push({
    status: 422,
    json: { error: 'validation_failed', fields: [{ field: 'body', message: 'server text' }] },
  })
  await saveButton(page).click()
  const invalidNotice = page.getByText(
    'Conveyor did not save your notification settings. Check your choices and try again.',
  )
  await expect(invalidNotice).toBeVisible()
  await expect(saveButton(page)).toBeDisabled()
  state.current = savedAgain
  await backgroundRead(page)
  await expect(page.getByText('You can no longer view Beta.')).toBeVisible()
  await page.getByRole('button', { name: 'Remove unavailable edits' }).click()
  await expect(invalidNotice).toHaveCount(0)
  await expect(saveButton(page)).toBeEnabled()

  // A same-version save reply does not bring back a workspace that a later
  // read removed. Version 9 lists Beta with a saved override again. The save
  // of the remaining Completions edit commits version 10, and its held reply
  // still lists Beta, because the server took its workspace view before the
  // write. Meanwhile access to Beta ends, and a background read publishes
  // version 10 without Beta. When the reply arrives, the save completes, and
  // the later read's workspace facts stay.
  const withBeta = {
    workspaces: [
      { id: 'alpha', name: 'Alpha', role: 'operator', effective_categories: roleDefaults },
      { id: 'beta', name: 'Beta', role: 'viewer', effective_categories: allOff },
    ],
    workspace_task_scopes: { beta: 'subscribed' },
  }
  state.current = { ...savedAgain, ...withBeta }
  await backgroundRead(page)
  await expect(field(page, 'Beta')).toHaveValue('subscribed')
  const committed = { ...savedAgain, version: 10, categories: { ...savedAgain.categories, completions: 'off' } }
  const heldReply = gate()
  state.puts.push({ status: 200, json: { ...committed, ...withBeta }, wait: heldReply.opened })
  const marksBeforeSave = await settledMarks(page)
  await saveButton(page).click()
  await expect(page.getByRole('button', { name: 'Saving…' })).toBeDisabled()
  await expect.poll(() => state.sent.length).toBe(7)
  expect(state.sent[6].headers()['if-match']).toBe('"9"')
  expect(state.sent[6].postDataJSON().workspace_task_scopes).toEqual({ beta: 'subscribed' })
  state.current = { ...committed, workspace_task_scopes: {} }
  const servedBeforeLoss = state.served
  await backgroundRead(page)
  await expect.poll(() => state.served).toBeGreaterThan(servedBeforeLoss)
  await expect(field(page, 'Beta')).toHaveCount(0)
  heldReply.open()
  await expect.poll(() => settledMarks(page)).toBe(marksBeforeSave + 1)
  await expect(page.getByText('Your notification settings are saved.')).toBeVisible()
  await expect(page.getByRole('button', { name: 'Discard changes' })).toHaveCount(0)
  await expect(field(page, 'Beta')).toHaveCount(0)
  await expect(field(page, 'Completions')).toHaveValue('off')
  // The next unrelated edit sends version 10 and no override for Beta.
  state.puts.push({
    status: 200,
    json: { ...committed, version: 11, categories: { ...committed.categories, proposals: 'digest' } },
  })
  await field(page, 'Proposals').selectOption('digest')
  await saveButton(page).click()
  await expect.poll(() => state.sent.length).toBe(8)
  expect(state.sent[7].headers()['if-match']).toBe('"10"')
  expect(state.sent[7].postDataJSON().workspace_task_scopes).toEqual({})
  await expect(page.getByText('Your notification settings are saved.')).toBeVisible()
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
          effective_categories: viewerDefaults,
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
