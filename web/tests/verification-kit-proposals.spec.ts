// The proposed checks on the Workspace page: the two texts a person reads, the
// one decision the browser sends, and what a reader without the permission
// sees. A fake server keeps the proposals in the shape that
// internal/httpapi/verification_kit_proposals.go writes. It proves the page,
// not the server or its permissions.
import { expect, type Page, test } from '@playwright/test'
import { callerIdentity } from './helpers/caller-identity'
import { captureWidths } from './helpers/visual-check'

type Proposal = Record<string, unknown> & { id: string; kit_digest: string; state: string }
type Post = { path: string; body: unknown; headers: Record<string, string> }

const scenario =
  'Sign in as a reader. Open the proposed check.\nRead both texts. <img src=x onerror="document.title=\'injected\'">'
const expected = 'You can read both texts. You see no approval buttons.'

function proposal(number: number, fields: Record<string, unknown> = {}): Proposal {
  return {
    id: `${'0'.repeat(60)}${String(number).padStart(4, '0')}`,
    workspace_id: 'demo',
    repository: 'conveyor',
    source_sha: 'a1b2c3d4'.repeat(5),
    kit_id: `reader-view-${number}`,
    kit_digest: String(number % 10).repeat(64),
    scenario,
    expected_result: expected,
    targets: [
      {
        kind: 'acceptance_criterion',
        document_id: 'req-verification-kits',
        version: 11,
        acceptance_criterion_id: 'AC-8.5',
        title: 'Verification kits',
        statement: 'A person approves each scenario before the kit counts as approved.',
      },
    ],
    proposed_by: 'usr_planner',
    created_at: '2027-01-01T09:00:00Z',
    state: 'pending',
    ...fields,
  }
}

const registryKit = {
  id: 'scripts-only',
  name: 'Scripts only',
  version: '1',
  description: 'Runs two scripts and has no page.',
  path: 'kits/scripts-only',
  digest: 'd'.repeat(64),
  stages: ['verify'],
  status: 'behind',
  pins: [
    { kind: 'requirement', document_id: 'req-verification-kits', version: 11, status: 'current', current_version: 11 },
    ...['AC-2.5', 'AC-8.5'].map((criterion) => ({
      kind: 'acceptance_criterion',
      document_id: 'req-verification-kits',
      version: 11,
      acceptance_criterion_id: criterion,
      status: 'unresolved',
      reason: criterion === 'AC-2.5' ? 'criterion_missing' : undefined,
    })),
  ],
  diagnostics: [],
  exercises: [],
}

async function open(
  page: Page,
  options: {
    proposals?: Proposal[]
    role?: string
    identityFails?: boolean
    nullItems?: boolean
    registry?: () => { status?: number; json: unknown }
    // Replaces the answer to a decision. 'lost' records it and drops the answer.
    decide?: (found: Proposal) => { status: number; json: unknown } | 'lost' | undefined
    workspaces?: string[]
  } = {},
) {
  const proposals = options.proposals ?? [proposal(1)]
  const posts: Post[] = []
  const reads: string[] = []
  const state = { listFails: false }
  const workspaces = options.workspaces ?? ['demo']
  await page.route('**/v1/**', async (route) => {
    const request = route.request()
    const url = new URL(request.url())
    const path = url.pathname
    if (request.method() === 'GET') reads.push(`${path}${url.search}`)
    if (path === '/v1/me') {
      if (options.identityFails && url.searchParams.get('workspace_id'))
        return route.fulfill({ status: 503, json: { error: 'unavailable' } })
      return route.fulfill({ json: callerIdentity({ id: 'usr_ada', role: options.role ?? 'maintainer' }, request) })
    }
    if (path === '/v1/workspaces') return route.fulfill({ json: workspaces.map((id) => ({ id, name: id })) })
    if (path === '/v1/workspace')
      return route.fulfill({
        json: { workspace: url.searchParams.get('workspace_id'), max_bounces: 3, database: 'postgres', repos: [] },
      })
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
            repos: [],
            monitor: { enabled: false, repositories: [], poll_interval: '1m', startup_window: '24h' },
          },
        },
      })
    const match = /^\/v1\/workspaces\/([^/]+)\/verification-kits(?:\/proposals(?:\/([^/]+))?(\/decision)?)?$/.exec(path)
    if (match && !path.includes('/proposals'))
      return route.fulfill(options.registry?.() ?? { json: { repositories: [] } })
    if (match) {
      const own = proposals.filter((item) => item.workspace_id === match[1])
      if (!match[2]) {
        if (state.listFails) return route.fulfill({ status: 503, json: { error: 'x', message: 'The list is away.' } })
        const limit = Number(url.searchParams.get('limit'))
        const offset = Number(url.searchParams.get('offset'))
        const waiting = own.filter((item) => item.state === url.searchParams.get('state'))
        const items = waiting.slice(offset, offset + limit)
        return route.fulfill({
          json: { items: options.nullItems && !items.length ? null : items, total: waiting.length, limit, offset },
        })
      }
      const found = own.find((item) => item.id === match[2])
      if (!found)
        return route.fulfill({ status: 404, json: { error: 'kit_proposal_not_found', message: 'Not found.' } })
      if (!match[3]) return route.fulfill({ json: found })
      const body = request.postDataJSON() as { decision: string; reason?: string }
      posts.push({ path, body, headers: request.headers() })
      const answer = options.decide?.(found)
      if (answer && answer !== 'lost') return route.fulfill(answer)
      found.state = body.decision === 'approve' ? 'approved' : 'rejected'
      Object.assign(found, { decided_by: 'usr_ada', decided_at: '2027-01-01T10:00:00Z', decision_reason: body.reason })
      return answer === 'lost' ? route.abort('failed') : route.fulfill({ json: found })
    }
    if (path === '/v1/pending-proposals')
      return route.fulfill({
        json: { items: [], attention: { total: 0, task_count: 0, pending_proposal_count: 0 } },
      })
    if (path.endsWith('/changes')) return route.fulfill({ contentType: 'text/event-stream', body: '' })
    if (path.endsWith('/companions')) return route.fulfill({ json: { companions: [] } })
    if (path.endsWith('/companions/agents')) return route.fulfill({ json: { agents: [] } })
    return route.fulfill({ json: [] })
  })
  await page.goto('/w/demo/workspace')
  const card = page.locator('[data-kit-proposals]')
  return {
    card,
    posts,
    proposals,
    reads,
    state,
    row: (number: number) => card.getByRole('button', { name: new RegExp(`^reader-view-${number} `) }),
    approve: card.getByRole('button', { name: 'Approve scenario' }),
    reject: card.getByRole('button', { name: 'Reject scenario' }),
    back: card.getByRole('button', { name: 'All proposed checks' }),
  }
}

// A page that is still open would read from the real address between two cases.
async function reset(page: Page) {
  await page.goto('about:blank')
  await page.unrouteAll({ behavior: 'ignoreErrors' })
}

test('a person pages through the proposals and reads the scenario apart from its result', async ({ page }) => {
  const { card, reads, row } = await open(page, {
    proposals: Array.from({ length: 27 }, (_, index) => proposal(index + 1)),
  })
  await expect(card.getByText('1 to 25 of 27')).toBeVisible()
  await captureWidths(page, 'proposed-checks-list', card)
  await card.getByRole('button', { name: 'Next' }).click()
  await expect(card.getByText('26 to 27 of 27')).toBeVisible()
  await expect(card.getByRole('button', { name: 'Next' })).toBeDisabled()
  const list = '/v1/workspaces/demo/verification-kits/proposals?state=pending&limit=25&offset='
  expect(reads).toEqual(expect.arrayContaining([`${list}0`, `${list}25`]))

  await row(27).click()
  await expect(card.getByRole('heading', { name: 'reader-view-27' })).toBeFocused()
  const shown = card.getByRole('region', { name: 'Scenario' })
  await expect(shown).toContainText('<img src=x onerror=')
  await expect(shown).not.toContainText(expected)
  await expect(card.getByRole('region', { name: 'Expected result' })).toContainText(expected)
  await expect(card.locator('img')).toHaveCount(0)
  await expect(card.getByText('A person approves each scenario before')).toBeVisible()
  for (const text of ['a1b2c3d4'.repeat(5), '7'.repeat(64), 'usr_planner', 'version 11'])
    await expect(card.getByText(text)).toBeVisible()
  await expect(card.getByRole('link', { name: 'req-verification-kits AC-8.5' })).toHaveAttribute(
    'href',
    /\/w\/demo\/requirements\?requirement=req-verification-kits/,
  )
  expect(await page.title()).not.toBe('injected')
  await captureWidths(page, 'proposed-check', card.getByRole('region', { name: 'Your decision' }))
  await card.getByRole('button', { name: 'All proposed checks' }).click()
  await expect(row(27)).toBeFocused()
})

test('each decision sends the digest on screen once and shows what Conveyor recorded', async ({ page }) => {
  const { card, posts, proposals, reads, row, approve, reject, back } = await open(page, {
    proposals: Array.from({ length: 26 }, (_, index) => proposal(index + 1)),
    nullItems: true,
  })
  const registryReads = () => reads.filter((read) => read === '/v1/workspaces/demo/verification-kits').length
  await card.getByRole('button', { name: 'Next' }).click()
  await row(26).click()
  const before = registryReads()
  await approve.dblclick()
  await expect(card.locator('[data-kit-decision="approved"]')).toContainText('Approved by usr_ada')
  await expect(approve).toHaveCount(0)
  await expect.poll(registryReads).toBe(before + 1)
  expect(posts.map(({ path, body }) => ({ path, body }))).toEqual([
    {
      path: `/v1/workspaces/demo/verification-kits/proposals/${proposals[25].id}/decision`,
      body: { decision: 'approve', kit_digest: proposals[25].kit_digest },
    },
  ])
  expect(posts[0].headers['x-conveyor-csrf']).toBe('1')
  expect(posts[0].headers.authorization).toBeUndefined()
  expect(posts[0].headers['x-conveyor-client-token']).toBeUndefined()

  // The decision emptied the last page, so the list moves back to the first.
  await back.click()
  await expect(row(1)).toBeVisible()
  await row(1).click()
  const reason = card.getByLabel('Reason (optional)')
  await reason.fill('x'.repeat(1001))
  await expect(card.getByText('1 character over the limit of 1000')).toBeVisible()
  await expect(reject).toBeDisabled()
  await reason.fill('  The result names no screen.  ')
  await reject.click()
  await expect(card.locator('[data-kit-decision="rejected"]')).toContainText('The result names no screen.')
  expect(posts).toHaveLength(2)
  expect(posts[1].body).toEqual({
    decision: 'reject',
    kit_digest: proposals[0].kit_digest,
    reason: 'The result names no screen.',
  })
})

test('a person without the permission reads the texts and gets no choice', async ({ page }) => {
  for (const caller of [{ role: 'viewer' }, { role: 'contributor' }, { role: 'operator', identityFails: true }]) {
    await reset(page)
    const { card, posts, row, approve, reject } = await open(page, caller)
    await row(1).click()
    await expect(card.getByRole('region', { name: 'Expected result' })).toContainText(expected)
    await expect(card.getByText('This proposal waits for a person who can decide at gates.')).toBeVisible()
    await expect(approve).toHaveCount(0)
    await expect(reject).toHaveCount(0)
    expect(posts).toEqual([])
    if (caller.role === 'viewer') await captureWidths(page, 'proposed-check-reader', card)
  }
})

test('a refused or lost decision reads the record again and sends nothing by itself', async ({ page }) => {
  const message = 'This proposal already has another decision, and nothing changed. Read the proposal again.'
  await test.step('another person decided first', async () => {
    const { card, posts, row, approve } = await open(page, {
      decide: (found) => {
        Object.assign(found, { state: 'rejected', decided_by: 'usr_grace', decided_at: '2027-01-01T09:30:00Z' })
        return { status: 409, json: { error: 'kit_proposal_decided', message } }
      },
    })
    await row(1).click()
    await approve.click()
    await expect(card.getByRole('alert')).toHaveText(message)
    await expect(card.locator('[data-kit-decision="rejected"]')).toContainText('Rejected by usr_grace')
    await expect(approve).toHaveCount(0)
    expect(posts).toHaveLength(1)
  })
  await test.step('the record still waits after a refusal', async () => {
    await reset(page)
    const changed = 'The decision names a different kit than this proposal, and nothing changed.'
    const { card, posts, row, approve } = await open(page, {
      decide: () => ({ status: 409, json: { error: 'kit_proposal_changed', message: changed } }),
    })
    await row(1).click()
    await approve.click()
    await expect(card.getByRole('alert')).toHaveText(changed)
    await expect(approve).toBeEnabled()
    expect(posts).toHaveLength(1)
  })
  await test.step('the answer was lost', async () => {
    await reset(page)
    const { card, posts, row, approve } = await open(page, { decide: () => 'lost' })
    await row(1).click()
    await approve.click()
    await expect(card.getByRole('alert')).toContainText('Conveyor did not answer')
    await expect(card.locator('[data-kit-decision="approved"]')).toBeVisible()
    expect(posts).toHaveLength(1)
  })
})

test('a workspace change drops the open proposal and reads only the new workspace', async ({ page }) => {
  const { card, reads, row } = await open(page, {
    proposals: [proposal(1), proposal(2, { workspace_id: 'other', scenario: 'Open the other workspace.' })],
    workspaces: ['demo', 'other'],
  })
  await row(1).click()
  await card.getByLabel('Reason (optional)').fill('Only for the first workspace')
  const start = reads.length
  await page.getByRole('navigation', { name: 'Workspaces' }).getByRole('button', { name: 'Switch to other' }).click()
  await expect(page).toHaveURL(/\/w\/other\//)
  if (!page.url().includes('/workspace')) await page.goto('/w/other/workspace')
  await expect(row(2)).toBeVisible()
  await expect(row(1)).toHaveCount(0)
  await row(2).click()
  await expect(card.getByText('Open the other workspace.')).toBeVisible()
  await expect(card.getByLabel('Reason (optional)')).toHaveValue('')
  expect(reads.slice(start).filter((read) => read.startsWith('/v1/workspaces/demo/verification-kits'))).toEqual([])
})

test('the list works without the registry, and says when it is empty or away', async ({ page }) => {
  const { card, proposals, row, state } = await open(page, {
    nullItems: true,
    role: 'operator',
    registry: () => ({ status: 500, json: { error: 'x', message: 'The registry is away.' } }),
  })
  await page.getByRole('tab', { name: 'Verification' }).click()
  await expect(page.getByText('The registry is away.')).toBeVisible()
  await expect(row(1)).toBeVisible()
  proposals.length = 0
  await card.getByRole('button', { name: 'Refresh proposed checks' }).click()
  await expect(card.getByText('No proposed checks wait for a decision.')).toBeVisible()
  state.listFails = true
  await card.getByRole('button', { name: 'Refresh proposed checks' }).click()
  await expect(card.getByRole('alert')).toContainText('The list is away.')
  state.listFails = false
  await card.getByRole('button', { name: 'Try again' }).click()
  await expect(card.getByRole('alert')).toHaveCount(0)
})

test('a kit row names its criterion pins and keeps its approval apart from its status', async ({ page }) => {
  const approved = proposal(1, { state: 'approved' })
  await open(page, {
    proposals: [approved],
    registry: () => ({
      json: {
        repositories: [
          {
            repository: 'conveyor',
            base: 'main',
            commit_sha: 'c'.repeat(40),
            state: 'ok',
            diagnostics: [],
            kits: [
              { ...registryKit, approval: { state: 'approved', proposal_id: approved.id } },
              { ...registryKit, id: 'new', name: 'New kit', approval: { state: 'not_approved' } },
              { ...registryKit, id: 'old', name: 'Old server kit' },
            ],
          },
        ],
      },
    }),
  })
  const kits = page.getByRole('region', { name: 'conveyor' })
  const row = kits.getByRole('button', { name: 'Scripts only 1' })
  await expect(row).toContainText('Behind')
  await expect(row).toContainText('Scenario approved')
  await expect(kits.getByRole('button', { name: 'New kit 1' })).toContainText('Scenario not approved')
  await expect(kits.getByRole('button', { name: 'Old server kit 1' })).not.toContainText('Scenario')
  await row.click()
  await expect(kits.getByText('Runs two scripts and has no page.').last()).toBeVisible()
  for (const criterion of ['AC-2.5', 'AC-8.5'])
    await expect(kits.getByRole('link', { name: `req-verification-kits ${criterion}` })).toHaveAttribute(
      'href',
      /\/requirements\?requirement=req-verification-kits/,
    )
  await expect(kits.getByText('criterion not found')).toBeVisible()
  await kits.getByRole('button', { name: 'Approved scenario' }).click()
  await expect(kits.getByRole('region', { name: 'Expected result' })).toContainText(expected)
  await captureWidths(page, 'kit-registry-approval', kits)
})
