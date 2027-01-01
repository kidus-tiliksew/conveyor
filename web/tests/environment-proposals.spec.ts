// The proposed environment changes, the switch for automatic fixes, and the
// preview link of the Environments tab. A fake server answers in the shapes of
// internal/httpapi/environment_proposals.go and environment.go: a page object
// with items, total, limit, and offset, a decided proposal that holds `key` only
// for the first approval of a key, and refusals that name a code. Every value is
// synthetic. A mocked answer proves the page. The Go handler tests prove who can
// decide.
import { expect, type Locator, type Page, type Route, test } from '@playwright/test'
import type { EnvironmentProposal, EnvironmentRow } from '../src/lib/types'
import { callerIdentity } from './helpers/caller-identity'
import { installQueryClientProbe, withQueryClient } from './helpers/query-client'
import { captureWidths } from './helpers/visual-check'
import { controlWorkspaceChanges } from './helpers/workspace-changes'

const issuedValue = 'cv_env_synthetic-one-time-value-0123456789'
const at = '2026-12-30T09:00:00Z'

function environment(id: string, name: string, overrides: Partial<EnvironmentRow> = {}): EnvironmentRow {
  return {
    id,
    name,
    tracked_branches: { conveyor: 'main' },
    github_environments: [name],
    version_rule: null,
    timing_window_minutes: 60,
    archived: false,
    preview_url: '',
    auto_fix_enabled: false,
    created_by: 'user:usr_ada',
    created_at: at,
    keys: [],
    listening: true,
    last_signal_at: at,
    newest_unresolved: null,
    ...overrides,
  }
}

let serial = 0
function proposal(
  kind: string,
  payload: Record<string, unknown>,
  overrides: Partial<EnvironmentProposal> = {},
): EnvironmentProposal {
  serial++
  const id = `envp_${String(serial).padStart(32, '0')}`
  return {
    id,
    workspace_id: 'demo',
    kind,
    ...(kind === 'create_environment' ? {} : { environment_id: 'env-staging' }),
    payload,
    digest: String(serial).padStart(64, 'a'),
    proposed_by: 'user:usr_ada',
    created_at: at,
    state: 'pending',
    ...overrides,
  }
}

// One proposal of each kind. The create holds every default written out, as the
// server stores it, and the edit clears three fields.
const sixKinds = () => [
  proposal('create_environment', {
    name: 'preview',
    tracked_branches: { conveyor: 'develop' },
    github_environments: ['preview'],
    version_rule: { kind: 'tag_template', text: 'v{version}' },
    timing_window_minutes: 30,
    archived: false,
    preview_url: 'https://preview.example.test/app',
  }),
  proposal('update_environment', { github_environments: [], version_rule: null, preview_url: '' }),
  proposal('issue_key', { label: 'staging watcher' }),
  proposal('revoke_key', { key_id: 'envkey_old' }),
  proposal('deploy_pipeline', {
    repository: 'conveyor',
    pipeline: 'deploy staging',
    config_references: ['.github/workflows/deploy.yml', 'DEPLOY_TOKEN'],
  }),
  proposal('watcher_binding', { repository: 'conveyor', service: 'api' }),
]

type Reply = { status: number; json?: unknown } | 'abort' | undefined
interface Options {
  role?: 'viewer' | 'operator'
  proposals?: EnvironmentProposal[]
  active?: EnvironmentRow[]
}

async function mockServer(page: Page, options: Options = {}) {
  const role = options.role ?? 'operator'
  const state = {
    proposals: options.proposals ?? [],
    active: options.active ?? [
      environment('env-staging', 'staging', {
        keys: [
          { id: 'envkey_old', label: 'old watcher', created_by: 'user:usr_ada', created_at: at, last_used_at: null },
        ],
      }),
      environment('env-production', 'production', {
        auto_fix_enabled: true,
        preview_url: 'https://www.example.test',
      }),
    ],
    archived: [environment('env-legacy', 'legacy', { archived: true, auto_fix_enabled: true })],
    lists: [] as string[],
    writes: [] as Array<{ method: string; path: string; body: Record<string, unknown> }>,
    // Answers the next writes in place of the default.
    reply: undefined as (() => Promise<Reply> | Reply) | undefined,
    failList: false,
    // Answers the environment lists in place of the default.
    environments: undefined as (() => Promise<Reply> | Reply) | undefined,
  }
  await page.addInitScript(() => {
    localStorage.setItem('conveyor-workspace', 'demo')
    localStorage.setItem('conveyor-theme', 'light')
  })
  const repos = [
    { name: 'conveyor', url: 'https://github.com/acme/conveyor.git', github: 'acme/conveyor', base: 'main' },
  ]
  await page.route('**/v1/**', async (route: Route) => {
    const request = route.request()
    const url = new URL(request.url())
    const path = url.pathname
    if (request.method() !== 'GET') {
      const body = (request.postDataJSON() ?? {}) as Record<string, unknown>
      state.writes.push({ method: request.method(), path, body })
      const reply = await state.reply?.()
      if (reply === 'abort') return route.abort('connectionreset')
      if (reply) return route.fulfill(reply)
      const decision = path.match(/^\/v1\/environment-proposals\/([^/]+)\/decision$/)
      if (decision) {
        const found = state.proposals.find((item) => item.id === decision[1]) as EnvironmentProposal
        found.state = body.decision === 'approve' ? 'approved' : 'rejected'
        const answer = { ...found, decided_by: 'user:usr_operator', decided_at: at }
        if (found.kind !== 'issue_key' || found.state !== 'approved') return route.fulfill({ json: answer })
        const key = { id: 'envkey_new', label: 'staging watcher', created_by: 'user:usr_operator', created_at: at }
        state.active[0].keys?.push({ ...key, last_used_at: null })
        return route.fulfill({ json: { ...answer, key: { ...key, last_used_at: null, value: issuedValue } } })
      }
      const target = [...state.active, ...state.archived].find((row) => path.includes(row.id))
      Object.assign(target ?? {}, body)
      return route.fulfill({ json: target ?? {} })
    }
    if (path === '/v1/workspaces') return route.fulfill({ json: [{ id: 'demo', name: 'Demo' }] })
    if (path === '/v1/me') return route.fulfill({ json: callerIdentity({ id: `usr_${role}`, role }, request) })
    if (path === '/v1/workspace')
      return route.fulfill({ json: { workspace: 'demo', max_bounces: 3, database: 'postgres', repos } })
    if (path === '/v1/workspace/config')
      return route.fulfill({
        json: {
          version: 1,
          document: {
            workspace: 'demo',
            max_bounces: 3,
            work_order_queue_timeout: '24h',
            stage_timeouts: { spec: '30m', implement: '4h', review: '1h' },
            review: { seats: [{}] },
            execution: { default_plan_state: 'needed', merge_approval: true },
            repos,
            monitor: { enabled: false, repositories: [], poll_interval: '1m', startup_window: '24h' },
          },
        },
      })
    if (path === '/v1/workspaces/demo/members')
      return route.fulfill({
        json: [
          { workspace_id: 'demo', user_id: 'usr_ada', display_name: 'Ada Lovelace', role: 'operator', created_at: at },
        ],
      })
    if (path === '/v1/workspaces/demo/verification-kits') return route.fulfill({ json: { repositories: [] } })
    if (path === '/v1/workspaces/demo/verification-kits/proposals')
      return route.fulfill({ json: { items: [], total: 0, limit: 25, offset: 0 } })
    if (path === '/v1/workspaces/demo/companions') return route.fulfill({ json: { companions: [] } })
    if (path === '/v1/workspaces/demo/companions/agents') return route.fulfill({ json: { agents: [] } })
    if (path === '/v1/environment-proposals') {
      state.lists.push(url.search)
      if (state.failList)
        return route.fulfill({ status: 500, json: { error: 'internal', message: 'The store failed.' } })
      const limit = Number(url.searchParams.get('limit'))
      const offset = Number(url.searchParams.get('offset'))
      const waiting = state.proposals.filter((item) => item.state === url.searchParams.get('state'))
      return route.fulfill({
        json: { items: waiting.slice(offset, offset + limit), total: waiting.length, limit, offset },
      })
    }
    if (path.startsWith('/v1/environment-proposals/'))
      return route.fulfill({ json: state.proposals.find((item) => path.endsWith(item.id)) })
    if (path === '/v1/environments') {
      const reply = await state.environments?.()
      if (reply && reply !== 'abort') return route.fulfill(reply)
      return route.fulfill({ json: url.searchParams.get('archived') === 'true' ? state.archived : state.active })
    }
    if (path === '/v1/pending-proposals')
      return route.fulfill({ json: { items: [], attention: { total: 0, task_count: 0, pending_proposal_count: 0 } } })
    return route.fulfill({ json: [] })
  })
  return state
}

async function openTab(page: Page) {
  await page.goto('/w/demo/workspace')
  await page.getByRole('tab', { name: 'Environments' }).click()
  await expect(page.locator('[data-environment="env-staging"]')).toBeVisible()
}

const row = (page: Page, item: EnvironmentProposal) => page.locator(`[data-environment-proposal="${item.id}"]`)
const field = (scope: Locator, name: string) => scope.locator(`[data-proposal-field="${name}"]`)
const review = (page: Page) => page.getByRole('dialog', { name: 'Review a proposed change' })

test('each kind of proposal shows its exact fields, and an unknown kind or field offers no approval', async ({
  page,
}) => {
  const proposals = [
    ...sixKinds(),
    proposal('rename_workspace', { name: 'other' }),
    proposal('update_environment', { name: 'staging-2', region: 'eu' }),
    proposal('update_environment', { preview_url: 'https://ada:hunter2@staging.example.test' }),
  ]
  await mockServer(page, { proposals })
  await openTab(page)
  const [create, edit, issue, revoke, pipeline, watcher, unknown, foreign, unsafe] = proposals.map((item) =>
    row(page, item),
  )

  await expect(field(create, 'name')).toContainText('preview')
  await expect(field(create, 'tracked_branches')).toContainText('conveyor: develop')
  await expect(field(create, 'version_rule')).toContainText('Tag template: "v{version}"')
  await expect(field(create, 'timing_window_minutes')).toContainText('30 minutes')
  await expect(field(create, 'preview_url')).toContainText('https://preview.example.test/app')
  await expect(create.getByRole('link')).toHaveCount(0)
  await expect(create).toContainText('Proposed by')
  await expect(create).toContainText('Ada Lovelace')
  await expect(create.locator('time')).toHaveAttribute('datetime', at)
  // An edit names its target, only the fields it changes, and what it clears.
  await expect(edit).toContainText('staging')
  await expect(edit.locator('[data-proposal-field]')).toHaveCount(3)
  await expect(field(edit, 'github_environments')).toContainText('Clear all GitHub environment names')
  await expect(field(edit, 'version_rule')).toContainText('Clear the version rule')
  await expect(field(edit, 'preview_url')).toContainText('Clear the preview link')
  await expect(field(issue, 'label')).toContainText('staging watcher')
  await expect(field(revoke, 'key_id')).toContainText('old watcher envkey_old')
  await expect(field(pipeline, 'pipeline')).toContainText('deploy staging')
  await expect(field(pipeline, 'config_references')).toContainText('DEPLOY_TOKEN')
  await expect(field(watcher, 'service')).toContainText('api')

  // Consent runs nothing, and the window says so before the decision.
  await pipeline.getByRole('button', { name: /^Review/ }).click()
  await expect(review(page)).toContainText('Approval records your consent only. Conveyor starts no deploy')
  await review(page).getByRole('button', { name: 'Cancel' }).click()

  await expect(unknown).toContainText('This page does not know this kind of change')
  await expect(unknown.getByRole('button')).toHaveCount(0)
  // A person can dismiss what the page cannot show in full, but not approve it.
  for (const item of [foreign, unsafe]) {
    await item.getByRole('button', { name: /^Review/ }).click()
    await expect(review(page)).toContainText('you can only dismiss it here')
    await expect(review(page).getByRole('button', { name: 'Approve' })).toHaveCount(0)
    await expect(review(page).getByRole('button', { name: 'Dismiss' })).toBeEnabled()
    await review(page).getByRole('button', { name: 'Cancel' }).click()
  }
  expect(await page.content()).not.toContain('hunter2')
})

test('a decision sends the digest that the person read, and an emptied last page steps back', async ({ page }) => {
  const proposals = Array.from({ length: 26 }, (_, index) =>
    proposal('update_environment', { timing_window_minutes: index + 1 }),
  )
  const state = await mockServer(page, { proposals })
  await openTab(page)
  const section = page.getByRole('region', { name: 'Proposed changes' })
  await expect(section.locator('[data-environment-proposal]')).toHaveCount(25)
  await expect(section).toContainText('1 to 25 of 26')
  expect(state.lists[0]).toContain('state=pending&limit=25&offset=0')

  await section.getByRole('button', { name: 'Older' }).click()
  await expect(section.locator('[data-environment-proposal]')).toHaveCount(1)
  await row(page, proposals[25])
    .getByRole('button', { name: /^Review/ })
    .click()
  await review(page).getByLabel('Reason (optional)').fill('  Not needed now  ')
  await review(page).getByRole('button', { name: 'Dismiss' }).click()
  await expect(review(page)).toHaveCount(0)
  await expect(section.locator('[data-environment-proposal]')).toHaveCount(25)
  await expect(section.getByRole('button', { name: 'Older' })).toHaveCount(0)

  await row(page, proposals[0])
    .getByRole('button', { name: /^Review/ })
    .click()
  await review(page).getByRole('button', { name: 'Approve' }).click()
  await expect(row(page, proposals[0])).toHaveCount(0)
  expect(state.writes.map((write) => [write.path, write.body])).toEqual([
    [
      `/v1/environment-proposals/${proposals[25].id}/decision`,
      { decision: 'reject', digest: proposals[25].digest, reason: 'Not needed now' },
    ],
    [`/v1/environment-proposals/${proposals[0].id}/decision`, { decision: 'approve', digest: proposals[0].digest }],
  ])
})

test('the window names the target from a fresh read, always with its ID, before it offers approval', async ({
  page,
}) => {
  const stream = await controlWorkspaceChanges(page)
  const state = await mockServer(page)
  await openTab(page)
  await stream.ready()
  const target = review(page).locator('[data-proposal-target]')
  const approve = review(page).getByRole('button', { name: 'Approve' })

  // Another manager renames staging. The page still holds the old row when an
  // agent proposes a key for the renamed environment.
  state.active[0].name = 'live-eu'
  const item = proposal('issue_key', { label: 'live watcher' })
  let release: () => void = () => {}
  const held = new Promise<void>((resolve) => {
    release = resolve
  })
  state.environments = async () => {
    await held
    return undefined
  }
  state.proposals.push(item)
  await stream.activity()
  await expect(row(page, item).locator('[data-proposal-target]')).toContainText('env-staging')
  await row(page, item)
    .getByRole('button', { name: /^Review/ })
    .click()
  // No read answered yet, so the window shows the ID alone.
  await expect(target).toHaveText('env-staging')
  await expect(review(page)).toContainText('Conveyor reads the environment as it is now')
  await expect(approve).toBeDisabled()
  await expect(review(page).getByRole('button', { name: 'Dismiss' })).toBeEnabled()
  release()
  await expect(target).toHaveText('live-eu env-staging')
  await expect(approve).toBeEnabled()
  // The list reads its rows again beside the new proposal.
  await expect(row(page, item).locator('[data-proposal-target]')).toHaveText('live-eu env-staging')
  await review(page).getByRole('button', { name: 'Cancel' }).click()

  // A failed read shows no kept name and offers no approval until it answers.
  state.environments = () => ({ status: 500, json: { error: 'internal' } })
  await row(page, item)
    .getByRole('button', { name: /^Review/ })
    .click()
  await expect(review(page).locator('[data-proposal-target-unknown]')).toContainText('could not read this environment')
  await expect(target).toHaveText('env-staging')
  await expect(approve).toBeDisabled()
  await captureWidths(page, 'environment-proposal-target-unknown', review(page))
  state.environments = undefined
  await review(page).getByRole('button', { name: 'Try again' }).click()
  await expect(target).toHaveText('live-eu env-staging')
  await approve.click()
  await expect(review(page).locator('[data-environment-key-value]')).toHaveValue(issuedValue)
  expect(state.writes.at(-1)?.body).toEqual({ decision: 'approve', digest: item.digest })

  // An archived environment is a target too.
  const restore = proposal('update_environment', { archived: false }, { environment_id: 'env-legacy' })
  state.proposals.push(restore)
  await review(page).getByRole('button', { name: 'Done' }).click()
  await stream.activity()
  await row(page, restore)
    .getByRole('button', { name: /^Review/ })
    .click()
  await expect(target).toHaveText('legacy env-legacy')
  await expect(approve).toBeEnabled()
})

test('a version rule shows each space and each hidden character before approval', async ({ page }) => {
  const rules = ['build {commit}', 'build  {commit}', ' build {commit} ', 'build\u00a0{commit}', 'build\u200b{commit}']
  const shown = [
    '"build {commit}"',
    '"build  {commit}"',
    '" build {commit} "',
    '"build\\u{a0}{commit}"',
    '"build\\u{200b}{commit}"',
  ]
  const proposals = rules.map((text) =>
    proposal('update_environment', { version_rule: { kind: 'commit_pattern', text } }),
  )
  await mockServer(page, { proposals })
  await openTab(page)
  const widths: number[] = []
  for (const [index, item] of proposals.entries()) {
    await row(page, item)
      .getByRole('button', { name: /^Review/ })
      .click()
    const rule = field(review(page), 'version_rule').locator('[data-exact-text]')
    await expect(rule).toBeVisible()
    // The exact text, because toHaveText folds spaces.
    expect(await rule.evaluate((element) => element.textContent)).toBe(shown[index])
    widths.push((await rule.boundingBox())?.width ?? 0)
    if (index === 1) await captureWidths(page, 'environment-proposal-exact-rule', review(page))
    await review(page).getByRole('button', { name: 'Cancel' }).click()
  }
  // The second space takes room on the screen, so the two rules look different.
  expect(widths[1]).toBeGreaterThan(widths[0] + 3)
})

test('each refused or lost decision says what happened and is never sent again by the page', async ({ page }) => {
  const refused = (status: number, error: string, message = '') => ({ status, json: { error, message } })
  // What the server answers, the state it then holds, the words, and what stays.
  const cases: Array<{ reply: Reply; after?: string; text: string; approve: boolean; dismiss: boolean }> = [
    {
      reply: refused(409, 'environment_proposal_stale'),
      text: 'The environment changed after this proposal, so Conveyor applied nothing.',
      approve: false,
      dismiss: true,
    },
    {
      reply: refused(409, 'environment_proposal_changed'),
      text: 'is not the content that you read. Nothing changed.',
      approve: false,
      dismiss: false,
    },
    {
      reply: refused(409, 'environment_proposal_decided'),
      text: 'Another person already decided this proposal.',
      approve: false,
      dismiss: false,
    },
    {
      reply: refused(403, 'person_required', 'A work-order session cannot change an environment.'),
      text: 'A work-order session cannot change an environment. Nothing changed.',
      approve: false,
      dismiss: false,
    },
    {
      reply: refused(409, 'environment_conflict', 'environment "staging" already has this name'),
      text: 'environment "staging" already has this name. Nothing changed.',
      approve: true,
      dismiss: true,
    },
    { reply: 'abort', text: 'No answer arrived, and the proposal still waits.', approve: true, dismiss: true },
    {
      reply: refused(500, 'internal'),
      after: 'approved',
      text: 'Conveyor has recorded an approval of this proposal.',
      approve: false,
      dismiss: false,
    },
  ]
  const item = proposal('update_environment', { name: 'staging-2' })
  const state = await mockServer(page, { proposals: [item] })
  await openTab(page)
  for (const [index, entry] of cases.entries()) {
    await test.step(entry.text, async () => {
      state.reply = () => {
        if (entry.after) item.state = entry.after
        return entry.reply
      }
      await row(page, item)
        .getByRole('button', { name: /^Review/ })
        .click()
      await review(page).getByRole('button', { name: 'Approve' }).click()
      await expect(review(page).locator('[data-proposal-notice]')).toContainText(entry.text)
      await expect(review(page).getByRole('button', { name: 'Approve' })).toHaveCount(entry.approve ? 1 : 0)
      await expect(review(page).getByRole('button', { name: 'Dismiss' })).toHaveCount(entry.dismiss ? 1 : 0)
      expect(state.writes).toHaveLength(index + 1)
      await review(page)
        .getByRole('button', { name: entry.approve || entry.dismiss ? 'Cancel' : 'Close' })
        .click()
    })
  }
  // The list read again, so the proposal that another act decided is gone.
  await expect(row(page, item)).toHaveCount(0)
})

test('an approved key shows once in its window and stays in no cache, storage, or later read', async ({ page }) => {
  await installQueryClientProbe(page)
  const first = proposal('issue_key', { label: 'staging watcher' })
  const second = proposal('issue_key', { label: 'second watcher' })
  const state = await mockServer(page, { proposals: [first, second] })
  await openTab(page)
  await row(page, first)
    .getByRole('button', { name: /^Review/ })
    .click()
  await review(page).getByRole('button', { name: 'Approve' }).click()
  await expect(review(page).locator('[data-environment-key-value]')).toHaveValue(issuedValue)
  await expect(review(page)).toContainText('Conveyor will not show this key again.')
  const cached = await withQueryClient(
    page,
    (client) =>
      JSON.stringify([
        client
          .getQueryCache()
          .getAll()
          .map((query) => query.state.data),
        client
          .getMutationCache()
          .getAll()
          .map((mutation) => mutation.state),
      ]),
    null,
  )
  expect(cached).not.toContain(issuedValue)
  await review(page).getByRole('button', { name: 'Done' }).click()
  await expect(page.locator('[data-environment-key="envkey_new"]')).toContainText('staging watcher')
  expect(await page.content()).not.toContain(issuedValue)
  const stored = await page.evaluate(() => JSON.stringify([{ ...localStorage }, { ...sessionStorage }, location.href]))
  expect(stored).not.toContain(issuedValue)

  // A lost answer never brings the value back. It names the safe next step.
  state.reply = () => {
    second.state = 'approved'
    return 'abort'
  }
  await row(page, second)
    .getByRole('button', { name: /^Review/ })
    .click()
  await review(page).getByRole('button', { name: 'Approve' }).click()
  await expect(review(page).locator('[data-proposal-notice]')).toContainText('Revoke the new key first')
  await expect(review(page).getByRole('button', { name: 'Approve' })).toHaveCount(0)
  await page.reload()
  await page.getByRole('tab', { name: 'Environments' }).click()
  await expect(page.locator('[data-environment="env-staging"]')).toBeVisible()
  expect(await page.content()).not.toContain(issuedValue)
})

test('a viewer reads proposals and policies without controls, and a failed proposal read stays apart', async ({
  page,
}) => {
  const state = await mockServer(page, { role: 'viewer', proposals: sixKinds() })
  await page.goto('/w/demo/workspace')
  const section = page.getByRole('region', { name: 'Proposed changes' })
  await expect(section.locator('[data-environment-proposal]')).toHaveCount(6)
  await expect(section.getByRole('button')).toHaveCount(0)
  await expect(section).toContainText('until a workspace manager approves one')
  const production = page.locator('[data-environment="env-production"]')
  await expect(production.locator('[data-auto-fix]')).toHaveAttribute('data-auto-fix', 'on')
  await expect(production.getByRole('switch')).toHaveCount(0)

  state.failList = true
  await page.reload()
  await expect(page.getByRole('alert')).toContainText('Conveyor could not read the proposed changes.')
  await expect(production).toBeVisible()
  state.failList = false
  await page.getByRole('button', { name: 'Try again' }).click()
  await expect(section).toBeVisible()
  await expect(page.getByRole('alert')).toHaveCount(0)
})

test('the automatic fixes switch starts off, moves only after the answer, and is absent on an archived row', async ({
  page,
}) => {
  const state = await mockServer(page)
  await openTab(page)
  const staging = page.getByRole('switch', { name: 'Automatic fixes for staging' })
  const production = page.getByRole('switch', { name: 'Automatic fixes for production' })
  await expect(staging).toHaveAttribute('aria-checked', 'false')
  await expect(production).toHaveAttribute('aria-checked', 'true')

  let release: () => void = () => {}
  const held = new Promise<void>((resolve) => {
    release = resolve
  })
  state.reply = async () => {
    await held
    return undefined
  }
  await staging.click()
  await expect(staging).toBeDisabled()
  await expect(staging).toHaveAttribute('aria-checked', 'false')
  release()
  await expect(staging).toHaveAttribute('aria-checked', 'true')
  await production.click()
  await expect(production).toHaveAttribute('aria-checked', 'false')
  expect(state.writes).toEqual([
    { method: 'PATCH', path: '/v1/environments/env-staging/auto-fix', body: { auto_fix_enabled: true } },
    { method: 'PATCH', path: '/v1/environments/env-production/auto-fix', body: { auto_fix_enabled: false } },
  ])

  state.reply = () => ({ status: 403, json: { error: 'person_required', message: 'Send one credential.' } })
  await production.click()
  await expect(page.locator('[data-environment="env-production"]').getByRole('alert')).toHaveText(
    'Send one credential. Nothing changed.',
  )
  await expect(production).toHaveAttribute('aria-checked', 'false')
  expect(state.writes).toHaveLength(3)

  await page.getByRole('button', { name: 'Show archived environments' }).click()
  const legacy = page.locator('[data-environment="env-legacy"]')
  await expect(legacy.locator('[data-auto-fix]')).toHaveAttribute('data-auto-fix', 'on')
  await expect(legacy.getByRole('switch')).toHaveCount(0)
})

test('the preview link is sent only when it changes, clears when emptied, and shows a refusal beside it', async ({
  page,
}) => {
  const state = await mockServer(page)
  await openTab(page)
  const card = page.locator('[data-environment="env-production"]')
  const form = page.getByRole('form', { name: 'Edit environment' })
  const link = card.locator('[data-preview-link]')
  await expect(link).toHaveAttribute('href', 'https://www.example.test')
  await expect(link).toHaveAttribute('rel', 'noopener noreferrer')

  await card.getByRole('button', { name: 'Edit production' }).click()
  await form.getByRole('button', { name: 'Save environment' }).click()
  await expect(form).toHaveCount(0)
  expect(state.writes[0].body).not.toHaveProperty('preview_url')
  expect(state.writes[0].body).not.toHaveProperty('auto_fix_enabled')

  await card.getByRole('button', { name: 'Edit production' }).click()
  await form.getByLabel('Preview link').fill('')
  await form.getByRole('button', { name: 'Save environment' }).click()
  await expect(link).toHaveCount(0)
  expect(state.writes[1].body.preview_url).toBe('')

  state.reply = () => ({
    status: 400,
    json: { error: 'invalid_environment', field: 'preview_url', message: 'preview_url must hold no query' },
  })
  await card.getByRole('button', { name: 'Edit production' }).click()
  await form.getByLabel('Preview link').fill('https://www.example.test/?a')
  await form.getByRole('button', { name: 'Save environment' }).click()
  await expect(form.getByRole('alert')).toHaveText('preview_url must hold no query')
  await expect(form.getByLabel('Preview link')).toHaveValue('https://www.example.test/?a')
})

// The visual check of each changed state. No picture holds a key value.
test('proposals, the switch, and the preview link fit a phone and a desktop', async ({ page }) => {
  const proposals = [...sixKinds(), proposal('rename_workspace', { name: 'other' })]
  const state = await mockServer(page, { proposals })
  await openTab(page)
  const section = page.locator('[data-environment-proposals]')
  await expect(section).toBeVisible()
  await captureWidths(page, 'environment-proposals', section, 2400)
  await row(page, proposals[0])
    .getByRole('button', { name: /^Review/ })
    .click()
  await captureWidths(page, 'environment-proposal-review', review(page))
  state.reply = () => ({ status: 409, json: { error: 'environment_proposal_stale' } })
  await review(page).getByRole('button', { name: 'Approve' }).click()
  await expect(review(page).locator('[data-proposal-notice]')).toBeVisible()
  await captureWidths(page, 'environment-proposal-stale', review(page))
  await review(page).getByRole('button', { name: 'Cancel' }).click()
  const production = page.locator('[data-environment="env-production"]')
  state.reply = () => ({ status: 403, json: { error: 'person_required', message: 'Send one credential.' } })
  await production.getByRole('switch').click()
  await expect(production.getByRole('alert')).toBeVisible()
  await captureWidths(page, 'environment-auto-fix-refused', production)
  await production.getByRole('button', { name: 'Edit production' }).click()
  const form = page.getByRole('form', { name: 'Edit environment' })
  await captureWidths(page, 'environment-form-preview-link', form.getByLabel('Preview link'))
})
